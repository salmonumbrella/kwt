package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/safefileio"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/worktree"
)

func init() { rootCmd.AddCommand(newCheckpointCommand()) }

func checkpointDir() (string, error) {
	home, err := config.EnsureHome()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, "checkpoints")
	if err := safefileio.EnsurePrivateDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

var newCheckpointInspector = func(cmd *cobra.Command) kwt.Inspector {
	return kwt.NewInspectionService(kwt.InspectionServiceOptions{Inventory: changesCLIInventory{stderr: cmd.ErrOrStderr()}, CaptureEnvironment: true})
}

func newCheckpointCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "checkpoint", Short: "Save named local copies of tracked edits", PersistentPreRunE: globalOnlyPreRun}
	var jsonOutput bool
	cmd.PersistentFlags().BoolVar(&jsonOutput, "json", false, "Output JSON")
	output := func(cmd *cobra.Command, value any) error { return json.NewEncoder(cmd.OutOrStdout()).Encode(value) }
	var label string
	save := &cobra.Command{Use: "save", Short: "Save tracked regular-file edits", Long: "Save tracked regular-file edits. Symlink and submodule edits are rejected.", Args: cobra.NoArgs, RunE: withGracefulSignals(func(cmd *cobra.Command, _ []string) error {
		ctx := commandContext(cmd)
		root, err := handoffRoot(ctx)
		if err != nil {
			return err
		}
		inspector := newCheckpointInspector(cmd)
		observed, err := inspector.Inspect(ctx, kwt.InspectionRequest{Path: root})
		if err != nil {
			return err
		}
		dir, err := checkpointDir()
		if err != nil {
			return err
		}
		item, err := worktree.SaveCheckpoint(ctx, root, dir, label, func(base string) (bool, string, error) {
			_, err := inspector.Inspect(ctx, kwt.InspectionRequest{Path: root, ExpectedGeneration: observed.Worktree.Generation})
			if err != nil {
				return false, "", err
			}
			local, reason := checkpointTrust(ctx, root, observed.Worktree.Generation, base)
			return local, reason, nil
		})
		if err != nil {
			return err
		}
		item.Note = "Staged and unstaged edits are saved together as unstaged edits. Keep the file private."
		if jsonOutput {
			return output(cmd, item)
		}
		printCheckpoint(cmd, *item)
		_, err = fmt.Fprintln(cmd.OutOrStdout(), item.Note)
		return err
	})}
	save.Flags().StringVar(&label, "label", "", "Name this checkpoint")
	_ = save.MarkFlagRequired("label")
	list := &cobra.Command{Use: "list", Short: "List checkpoints", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		dir, err := checkpointDir()
		if err != nil {
			return err
		}
		items, err := worktree.ListCheckpoints(dir)
		if err != nil {
			return err
		}
		if jsonOutput {
			return output(cmd, items)
		}
		for _, item := range items {
			printCheckpoint(cmd, item)
		}
		return nil
	}}
	show := &cobra.Command{Use: "show ID", Short: "Check a checkpoint against this checkout", Args: cobra.ExactArgs(1), RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
		dir, err := checkpointDir()
		if err != nil {
			return err
		}
		item, err := worktree.OpenCheckpoint(dir, args[0])
		if err != nil {
			return err
		}
		root, checkErr := handoffRoot(commandContext(cmd))
		if checkErr == nil {
			checkErr = item.Handoff.Check(commandContext(cmd), root)
		}
		item.Origin = "unreviewed"
		if checkErr == nil {
			if local, reason := item.Trust(commandContext(cmd), root); local {
				item.Origin = "local"
			} else {
				item.OriginReason = reason
			}
		} else {
			item.OriginReason = "cannot verify checkpoint base"
		}
		item.Check = "ok"
		if checkErr != nil {
			item.Check = checkErr.Error()
		}
		if jsonOutput {
			if err := output(cmd, item); err != nil {
				return err
			}
		} else {
			printCheckpoint(cmd, *item)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Path: %s\nCheck: %s\n", item.Path, item.Check)
		}
		return nil
	})}
	drop := &cobra.Command{Use: "drop ID", Short: "Delete a checkpoint", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		dir, err := checkpointDir()
		if err != nil {
			return err
		}
		if err := worktree.DropCheckpoint(dir, args[0]); err != nil {
			return err
		}
		if jsonOutput {
			return output(cmd, map[string]any{"id": args[0], "dropped": true})
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Dropped checkpoint %s.\n", args[0])
		return err
	}}
	cmd.AddCommand(save, list, show, drop, newCheckpointApplyCommand(&jsonOutput))
	return cmd
}
func printCheckpoint(cmd *cobra.Command, item worktree.Checkpoint) {
	if item.Corrupt {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s corrupt\n", item.ID)
		return
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s %q %q %s %s %d bytes, %d untracked omitted\n", item.ID, item.Project, item.Label, item.Base, item.Time.Format("2006-01-02T15:04:05Z07:00"), item.Size, item.Untracked)
	if item.Origin != "" {
		if item.OriginReason != "" {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Origin: %s (%s)\n", item.Origin, item.OriginReason)
		} else {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Origin: %s\n", item.Origin)
		}
	}
}

func checkpointTrust(ctx context.Context, root, generation, base string) (bool, string) {
	if err := rejectProtectedWorkspaceOpen(ctx, root, generation); err != nil {
		return false, err.Error()
	}
	if ok, reason := worktree.SourceLocalAtGeneration(ctx, root, generation); !ok {
		return false, reason
	}
	return worktree.BaseInDefaultHistory(ctx, root, base)
}
