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
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Status: %s\nBase: %s\nTarget: %s\nCheckpoint tree: %s\nResult: %s\nDigest: %s\n", p.Status, p.Base, p.Target, p.Tree, p.Result, p.Digest)
			if err != nil {
				return err
			}
			if p.Reason != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", p.Reason, p.Message)
			}
			for _, name := range p.Conflicts {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Conflict: %s\n", name)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "To create a fork: kwt checkpoint apply %s --onto %s --new-branch NAME --expect-target %s --expect-digest %s\n", shellQuoteFork(args[0]), shellQuoteFork(onto), shellQuoteFork(p.Target), shellQuoteFork(p.Digest))
			return err
		}
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		path, err := applyCheckpoint(ctx, root, dir, args[0], onto, branch, target, digest, cfg)
		if err != nil {
			return err
		}
		publishFleetBestEffortForCommand(cmd, cfg)
		if *jsonOutput {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"status": "created", "path": path, "branch": branch, "origin": "unreviewed"})
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Created %s on %s (origin: unreviewed). Run setup yourself after review.\n", path, branch)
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

func applyCheckpoint(ctx context.Context, root, dir, id, onto, branch, target, digest string, cfg *models.Config) (string, error) {
	if err := checkHandoffBranch(ctx, root, branch, cfg); err != nil {
		return "", err
	}
	var path string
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
			return fmt.Errorf("target changed or unavailable since preview: %s %s", p.Reason, p.Message)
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
		path = created.Path
		return nil
	})
	return path, err
}
