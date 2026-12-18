package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	managed "go.kenn.io/kit/git/managed"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

func init() { rootCmd.AddCommand(newHandoffCommand()) }

func newHandoffCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use: "handoff", Short: "Carry tracked edits between machines without pushing",
		Long:              "Transfer a private bundle yourself. The checksum detects damage but does not authenticate the sender. Import only from trusted sources. Staged and unstaged changes become unstaged edits.",
		PersistentPreRunE: globalOnlyPreRun,
	}
	var dryRun bool
	export := &cobra.Command{
		Use: "export FILE", Short: "Save tracked changes against HEAD to a new private file",
		Args: cobra.ExactArgs(1), PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
			ctx := commandContext(cmd)
			root, err := handoffRoot(ctx)
			if err != nil {
				return err
			}
			bundle, omitted, err := worktree.ExportHandoff(ctx, root, args[0])
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Exported %s at %s. Import restores unstaged edits. Keep the bundle private.\n", bundle.Project, bundle.Base)
			for _, name := range omitted {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Omitted untracked file %q\n", name)
			}
			return nil
		}),
	}
	load := &cobra.Command{
		Use: "import FILE [NEW-BRANCH]", Short: "Check a bundle or restore it in a fresh unreviewed worktree",
		Args: func(cmd *cobra.Command, args []string) error {
			if dryRun {
				return cobra.ExactArgs(1)(cmd, args)
			}
			if len(args) != 2 {
				return errors.New("provide FILE and a new branch, or use --dry-run FILE")
			}
			return nil
		},
		RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
			ctx := commandContext(cmd)
			root, err := handoffRoot(ctx)
			if err != nil {
				return err
			}
			bundle, err := worktree.ReadHandoff(ctx, root, args[0])
			if err != nil {
				return err
			}
			if dryRun {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Verified %s at %s. Import will restore unstaged edits in a new worktree. The checksum does not authenticate the sender.\n", bundle.Project, bundle.Base)
				return nil
			}
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			path, err := materializeHandoff(ctx, root, args[1], bundle, cfg)
			if err != nil {
				return err
			}
			publishFleetBestEffortForCommand(cmd, cfg)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Restored unstaged edits in %s. Review this worktree before running setup.\n", path)
			return nil
		}),
	}
	load.Flags().BoolVar(&dryRun, "dry-run", false, "Verify the bundle and local base without creating a worktree")
	cmd.AddCommand(export, load)
	return cmd
}

func handoffRoot(ctx context.Context) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return git.NewOffline(ctx, cwd, nil).GetRepositoryPath()
}

func materializeHandoff(ctx context.Context, root, branch string, b *worktree.Handoff, cfg *models.Config) (string, error) {
	if os.Getenv("KWT_CREATION_HOOK") == "1" {
		return "", shared.ErrCreationInProgress
	}
	g := git.NewOffline(ctx, root, credentials.ProtectedNames(cfg))
	checked, err := g.RunCommand("check-ref-format", "--branch", branch)
	if err != nil || strings.TrimSuffix(checked, "\n") != branch {
		return "", errors.New("invalid handoff branch name")
	}
	var path string
	err = runGuardedWorktreeOperation(ctx, root, func(mainPath string, _ []models.Project) error {
		manager := worktree.New(git.NewOffline(ctx, mainPath, credentials.ProtectedNames(cfg)), cfg)
		created, err := createHandoff(ctx, manager, mainPath, branch, "", b)
		if err != nil {
			return err
		}
		path = created.Path
		return nil
	})
	return path, err
}

func createHandoff(ctx context.Context, manager *worktree.Manager, root, branch, path string, b *worktree.Handoff) (shared.CreateResult, error) {
	var created shared.CreateResult
	err := retryCheckpointReservation(ctx, func() error {
		var err error
		created, err = manager.Create(ctx, worktree.CreateOptions{Branch: branch, Path: path, HandoffBase: b.Base, PreserveOnError: true})
		return err
	})
	if err != nil {
		return created, handoffCreateError(created, err)
	}
	return created, installHandoff(ctx, root, created, b)
}

func createCheckpointFork(ctx context.Context, manager *worktree.Manager, root, branch, path string, b *worktree.Handoff) (shared.CreateResult, error) {
	// Keep derived paths local to this fork, including for concurrent callers.
	copy := *b
	b = &copy
	if err := b.Check(ctx, root); err != nil {
		return shared.CreateResult{}, err
	}
	return createValidatedCheckpointFork(ctx, manager, root, branch, path, b)
}

// The caller validated this immutable payload before any creation side effects.
func createValidatedCheckpointFork(ctx context.Context, manager *worktree.Manager, root, branch, path string, b *worktree.Handoff) (shared.CreateResult, error) {
	if !b.Local {
		return createHandoff(ctx, manager, root, branch, path, b)
	}
	if err := manager.CheckCheckpointCopyPaths(b.RestoredPaths()); err != nil {
		return shared.CreateResult{}, err
	}
	opts := worktree.CreateOptions{Branch: branch, Path: path, NewBranch: true, LocalBase: b.Base, RequireGeneration: true, SkipSetup: true, PreserveOnError: true}
	var created shared.CreateResult
	err := retryCheckpointReservation(ctx, func() error {
		var err error
		created, err = manager.Create(ctx, opts)
		return err
	})
	if err != nil {
		return created, handoffCreateError(created, err)
	}
	if err := installHandoff(ctx, root, created, b); err != nil {
		return created, err
	}
	if err := manager.RunCheckpointSetup(ctx, branch, created.Path, b.RestoredPaths()); err != nil {
		return created, rollbackHandoff(ctx, created, err)
	}
	return created, nil
}

func installHandoff(ctx context.Context, root string, created shared.CreateResult, b *worktree.Handoff) error {
	err := retryCheckpointReservation(ctx, func() error {
		return withCurrentWorktreeIdentity(ctx, root, created.Path, created.IdentityValue, func() error {
			got, match, err := materializedHead(git.NewOffline(ctx, created.Path, nil), b.Base)
			if err != nil {
				return err
			}
			if !match {
				return fmt.Errorf("handoff checkout at %s instead of %s", got, b.Base)
			}
			return b.Apply(ctx, created.Path)
		})
	})
	if err != nil {
		return rollbackHandoff(ctx, created, fmt.Errorf("handoff import at %s failed: %w", created.Path, err))
	}
	return nil
}

func retryCheckpointReservation(ctx context.Context, operation func() error) error {
	for {
		err := operation()
		if !errors.Is(err, shared.ErrCreationInProgress) || os.Getenv("KWT_CREATION_HOOK") == "1" {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Cleanup must outlive a canceled import, but never remove changed artifacts.
func rollbackHandoff(ctx context.Context, created shared.CreateResult, cause error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := created.Rollback(cleanup, managed.RollbackUnchanged); err != nil {
		return handoffCreateError(created, errors.Join(cause, err))
	}
	reg, err := registry.New()
	if err == nil {
		_, err = reg.UnregisterIfGeneration(created.Path, created.IdentityValue)
	}
	if err != nil {
		return errors.Join(cause, fmt.Errorf("worktree removed, but registry cleanup failed: %w", err))
	}
	return cause
}

func handoffCreateError(created shared.CreateResult, err error) error {
	if created.Path == "" {
		if created.OwnedBranch != "" {
			branch := "'" + strings.ReplaceAll(created.OwnedBranch, "'", "'\\''") + "'"
			return fmt.Errorf("branch %s may remain; inspect it, then discard it with git branch -D -- %s: %w", created.OwnedBranch, branch, err)
		}
		return err
	}
	quoted := "'" + strings.ReplaceAll(created.Path, "'", "'\\''") + "'"
	return fmt.Errorf("handoff checkout preserved at %s; inspect it, then discard it with kwt remove -f -b --force-delete-branch %s: %w", created.Path, quoted, err)
}
