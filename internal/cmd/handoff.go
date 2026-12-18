package cmd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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
	if err := checkHandoffBranch(ctx, root, branch, cfg); err != nil {
		return "", err
	}
	var path string
	err := runGuardedWorktreeOperation(ctx, root, func(mainPath string, _ []models.Project) error {
		manager := worktree.New(git.NewOffline(ctx, mainPath, credentials.ProtectedNames(cfg)), cfg)
		created, err := manager.Create(ctx, worktree.CreateOptions{Branch: branch, HandoffBase: b.Base})
		if err != nil {
			return handoffCreateError(created, err)
		}
		if err := installHandoff(ctx, mainPath, created, b); err != nil {
			return err
		}
		path = created.Path
		return nil
	})
	return path, err
}

func checkHandoffBranch(ctx context.Context, root, branch string, cfg *models.Config) error {
	checked, err := git.NewOffline(ctx, root, credentials.ProtectedNames(cfg)).RunCommand("check-ref-format", "--branch", branch)
	if err != nil || strings.TrimSuffix(checked, "\n") != branch {
		return errors.New("invalid handoff branch name")
	}
	return nil
}

func installHandoff(ctx context.Context, root string, created shared.CreateResult, b *worktree.Handoff) error {
	err := applyHandoff(ctx, root, created, b)
	if err != nil {
		return rollbackMaterialization(ctx, created, fmt.Errorf("handoff import at %s failed: %w", created.Path, err))
	}
	return nil
}

func applyHandoff(ctx context.Context, root string, created shared.CreateResult, b *worktree.Handoff) error {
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
}

func handoffCreateError(created shared.CreateResult, err error) error {
	if created.Path == "" {
		return err
	}
	return fmt.Errorf("handoff checkout preserved at %s; inspect registry ownership, then use kwt remove before retrying: %w", created.Path, err)
}

func forkCheckpoint(ctx context.Context, manager *worktree.Manager, root, branch, path string, b *worktree.Handoff, trusted bool, expected *worktree.CheckpointDelta) (shared.CreateResult, error) {
	var copies []string
	if trusted {
		var err error
		copies, err = manager.CheckCopyOverlap(ctx, b.Base, expected.Paths())
		if err != nil {
			return shared.CreateResult{}, err
		}
	}
	opts := worktree.CreateOptions{Branch: branch, Path: path, RetainFailed: true, RequireGeneration: true, SkipSetup: true}
	if trusted {
		opts.Base, opts.NewBranch = b.Base, true
	} else {
		opts.HandoffBase = b.Base
	}
	created, err := manager.Create(ctx, opts)
	if err != nil {
		return created, rollbackFork(ctx, created, b.Base, err)
	}
	verify := func() error { return b.Verify(ctx, created.Path, expected) }
	if err = applyHandoff(ctx, root, created, b); err == nil {
		err = verify()
	}
	if err == nil && trusted {
		err = manager.RunCheckpointSetup(ctx, branch, created.Path, copies, verify)
	}
	if err != nil {
		return created, rollbackFork(ctx, created, b.Base, err)
	}
	return created, nil
}
func shellQuoteFork(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
func rollbackFork(ctx context.Context, created shared.CreateResult, base string, cause error) error {
	if created.Path == "" && created.OwnedBranch == "" {
		return cause
	}
	reason := "identity was not established"
	if errors.Is(cause, worktree.ErrRegistryOwnershipChanged) {
		reason = "registry ownership changed"
	} else if created.IdentityValue != "" {
		// Cleanup must outlive cancellation that interrupted creation or apply.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		remaining, err := created.Rollback(cleanup, managed.RollbackUnchanged)
		if err == nil && remaining.Path == "" && remaining.Branch == "" && !remaining.Unverified {
			reg, e := registry.New()
			if e == nil {
				_, e = reg.UnregisterIfGeneration(created.Path, created.IdentityValue)
			}
			return errors.Join(cause, e)
		}
		reason = fmt.Sprintf("cleanup refused or could not complete: %v", err)
	}
	path := shellQuoteFork(created.Path)
	branch := shellQuoteFork(created.OwnedBranch)
	guidance := fmt.Sprintf("branch %s kept; inspect commits with git log %s..%s; after removing its checkout, git branch -d %s deletes a merged branch", branch, shellQuoteFork(base), branch, branch)
	registryNote := "registry state could not be determined"
	if reg, err := registry.New(); err == nil {
		if entry, ok := reg.Get(created.Path); ok {
			registryNote = "registry still lists this fork"
			if entry.UnreviewedRemoteSource {
				registryNote += "; kwt open will request review"
			}
		} else {
			registryNote = "registry does not list this fork"
		}
	}
	_, err := os.Lstat(created.Path)
	if created.Path != "" && !errors.Is(err, fs.ErrNotExist) {
		remove := "kwt remove " + path
		if created.IdentityValue != "" {
			remove = "kwt remove --if-generation " + shellQuoteFork(created.IdentityValue) + " " + path
		} else {
			guidance += "; generation could not be established"
		}
		guidance = fmt.Sprintf("worktree %s kept; inspect with git -C %s status and git -C %s diff; %s refuses changed checkouts; forcing is your decision after inspection; %s. %s", path, path, path, remove, registryNote, guidance)
	}
	return errors.Join(cause, fmt.Errorf("checkpoint fork retained (%s): %s", reason, guidance))
}
