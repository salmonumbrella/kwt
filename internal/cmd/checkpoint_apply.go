package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
)

func newCheckpointApplyCommand(jsonOutput *bool) *cobra.Command {
	var onto, branch, target, digest string
	var check bool
	cmd := &cobra.Command{Use: "apply ID", Short: "Preview or fork checkpoint edits onto a local commit", Args: cobra.ExactArgs(1), RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(onto) == "" {
			return errors.New("--onto must not be empty")
		}
		if check && (cmd.Flags().Changed("expect-target") || cmd.Flags().Changed("expect-digest")) {
			return errors.New("--check cannot be combined with expectations")
		}
		ctx := commandContext(cmd)
		root, err := handoffRoot(ctx)
		if err != nil {
			return err
		}
		dir, err := checkpointDir()
		if err != nil {
			return err
		}
		if check {
			cp, err := worktree.OpenCheckpoint(dir, args[0])
			if err != nil {
				return err
			}
			p, err := worktree.PreviewApply(ctx, root, cp, onto)
			if err != nil {
				return err
			}
			if *jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(p)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Status: %s\nBase: %s\nDigest: %s\n", p.Status, p.Base, p.Digest)
			if err != nil {
				return err
			}
			if p.Target != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Target: %s\n", p.Target)
			}
			if p.Status == "clean" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Checkpoint tree: %s\nResult: %s\nChanged paths: %d\n", p.Tree, p.Result, *p.ChangedPaths)
			}
			if p.Reason != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", p.Reason, p.Message)
			} else if p.Message != "" {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), p.Message)
			}
			for _, name := range p.Conflicts {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), formatConflictPath(name, p.ConflictPathEncoding))
			}
			if p.Untracked > 0 {
				if _, err = fmt.Fprintf(cmd.OutOrStdout(), "%d untracked file(s) were not saved.\n", p.Untracked); err != nil {
					return err
				}
			}
			if _, _, forkErr := p.Fork(); forkErr == nil {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "To create a fork: kwt checkpoint apply %s --onto %s --new-branch NAME --expect-target %s --expect-digest %s\n", shellQuoteFork(args[0]), shellQuoteFork(onto), shellQuoteFork(p.Target), shellQuoteFork(p.Digest))
			}
			return err
		}
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		result, err := applyCheckpoint(ctx, root, dir, args[0], onto, branch, target, digest, cfg)
		if err != nil {
			return err
		}
		publishFleetBestEffortForCommand(cmd, cfg)
		if *jsonOutput {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"status": "created", "path": result.Path, "branch": branch, "origin": "unreviewed", "untracked": result.Untracked, "changed_paths": result.ChangedPaths})
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Created %s on %s (origin: unreviewed). Run setup yourself after review.\n", result.Path, branch)
		if err == nil && result.ChangedPaths == 0 {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "No changes to apply; the target already contains these edits.")
		}
		if err == nil && result.Untracked > 0 {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%d untracked file(s) were not saved.\n", result.Untracked)
		}
		return err
	})}
	cmd.Flags().StringVar(&onto, "onto", "", "Local target revision")
	cmd.Flags().BoolVar(&check, "check", false, "Preview without creating a worktree")
	cmd.Flags().StringVar(&branch, "new-branch", "", "Create a fresh branch and worktree")
	cmd.Flags().StringVar(&target, "expect-target", "", "Target commit printed by the preview")
	cmd.Flags().StringVar(&digest, "expect-digest", "", "Checkpoint digest printed by the preview")
	_ = cmd.MarkFlagRequired("onto")
	cmd.MarkFlagsOneRequired("check", "new-branch")
	cmd.MarkFlagsMutuallyExclusive("check", "new-branch")
	cmd.MarkFlagsRequiredTogether("new-branch", "expect-target", "expect-digest")
	return cmd
}

func formatConflictPath(name, encoding string) string {
	if encoding != "" {
		return fmt.Sprintf("Conflict (%s): %s", encoding, name)
	}
	return "Conflict: " + name
}

type checkpointApplyResult struct {
	Path         string
	Untracked    int
	ChangedPaths int
}

func applyCheckpoint(ctx context.Context, root, dir, id, onto, branch, target, digest string, cfg *models.Config) (checkpointApplyResult, error) {
	if err := checkHandoffBranch(ctx, root, branch, cfg); err != nil {
		return checkpointApplyResult{}, err
	}
	var result checkpointApplyResult
	err := runGuardedWorktreeOperation(ctx, root, func(mainPath string, _ []models.Project) error {
		cp, err := worktree.OpenCheckpoint(dir, id)
		if err != nil {
			return err
		}
		if cp.Digest() != digest {
			return errors.New("checkpoint digest changed since preview")
		}
		p, err := worktree.PreviewApply(ctx, root, cp, onto)
		if err != nil {
			return err
		}
		if p.Target != target {
			if p.Target == "" {
				return fmt.Errorf("cannot verify target since preview: %s: %s", p.Reason, p.Message)
			}
			return fmt.Errorf("target changed since preview: expected %s, now %s", target, p.Target)
		}
		b, delta, err := p.Fork()
		if err != nil {
			return err
		}
		manager := worktree.New(git.NewOffline(ctx, mainPath, credentials.ProtectedNames(cfg)), cfg)
		created, err := forkCheckpoint(ctx, manager, mainPath, branch, "", b, false, delta)
		if err != nil {
			return err
		}
		result = checkpointApplyResult{Path: created.Path, Untracked: cp.Untracked, ChangedPaths: len(delta.Paths())}
		return nil
	})
	return result, err
}
