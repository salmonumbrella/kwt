package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
)

func TestReviewTemporaryRunsIgnoresStagingFiles(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	dir, err := worktree.TemporaryLeaseDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0700))
	for _, name := range []string{".abc.json.tmp-123", "notes.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("broken"), 0600))
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "folder.json"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "broken.json"), []byte("broken"), 0600))
	results, err := reviewTemporaryRuns(t.Context(), &models.Config{}, false)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, "path_unavailable", results[0].Reason)
	require.Equal(t, filepath.Join(dir, "broken.json"), results[0].File)
}

func TestPruneTemporaryPublishesAfterRemoval(t *testing.T) {
	repo := newTUITestRepo(t)
	for _, mode := range []string{"dry-run", "skipped", "removed", "cleanup-incomplete"} {
		t.Run(mode, func(t *testing.T) {
			resetPruneMergedCommand(t)
			t.Setenv("KWT_HOME", t.TempDir())
			tmp := newShortTUITestRoot(t)
			t.Setenv("TMPDIR", tmp)
			t.Setenv("TMP", tmp)
			t.Setenv("TEMP", tmp)
			checkout, err := worktree.CreateTemporary(t.Context(), git.NewWithContext(t.Context(), repo), "HEAD", false)
			require.NoError(t, err)
			dir, err := worktree.TemporaryLeaseDir()
			require.NoError(t, err)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			file := filepath.Join(dir, entries[0].Name())
			lease, err := worktree.ReadTemporaryLease(file)
			require.NoError(t, err)
			child := exec.CommandContext(t.Context(), "git", "--version")
			require.NoError(t, child.Start())
			identity, ok := daemon.ReadProcessIdentity(child.Process.Pid)
			require.True(t, ok)
			require.NoError(t, child.Wait())
			lease.RunnerPID = 2147483647
			lease.ChildPID = int32(child.Process.Pid)
			lease.ChildIdentity = identity
			lease.State = "exited"
			require.NoError(t, lease.Write(dir))
			if mode == "skipped" {
				require.NoError(t, os.WriteFile(filepath.Join(checkout.Path(), "unsaved"), []byte("keep"), 0600))
			}
			if mode == "cleanup-incomplete" {
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(checkout.Path()), "other"), []byte("keep"), 0600))
			}
			pruneDryRun = mode == "dry-run"
			pruneJSON = true
			publications := 0
			publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) { publications++ }
			cmd, _, _ := fleetTestCommand()
			err = runPruneTemporary(cmd)
			if mode == "skipped" || mode == "cleanup-incomplete" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if mode == "removed" || mode == "cleanup-incomplete" {
				require.NoDirExists(t, checkout.Path())
				require.Equal(t, 1, publications)
			} else {
				require.Zero(t, publications)
			}
		})
	}
}

func TestPruneTemporaryMultipleRunsRetry(t *testing.T) {
	repo := newTUITestRepo(t)
	resetPruneMergedCommand(t)
	t.Setenv("KWT_HOME", t.TempDir())
	tmp := newShortTUITestRoot(t)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	dir, err := worktree.TemporaryLeaseDir()
	require.NoError(t, err)
	var paths []string
	for range 2 {
		checkout, err := worktree.CreateTemporary(t.Context(), git.NewWithContext(t.Context(), repo), "HEAD", false)
		require.NoError(t, err)
		paths = append(paths, checkout.Path())
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	child := exec.CommandContext(t.Context(), "git", "--version")
	require.NoError(t, child.Start())
	identity, ok := daemon.ReadProcessIdentity(child.Process.Pid)
	require.True(t, ok)
	require.NoError(t, child.Wait())
	for _, entry := range entries {
		file := filepath.Join(dir, entry.Name())
		lease, err := worktree.ReadTemporaryLease(file)
		require.NoError(t, err)
		lease.RunnerPID = 2147483647
		lease.ChildPID = int32(child.Process.Pid)
		lease.ChildIdentity = identity
		lease.State = "exited"
		require.NoError(t, lease.Write(dir))
	}
	dirty := filepath.Join(paths[1], "unsaved")
	require.NoError(t, os.WriteFile(dirty, []byte("keep"), 0600))
	pruneJSON = true
	publications := 0
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) { publications++ }
	cmd, _, _ := fleetTestCommand()
	pruneDryRun = true
	require.Error(t, runPruneTemporary(cmd))
	require.DirExists(t, paths[0])
	require.DirExists(t, paths[1])
	require.Zero(t, publications)
	pruneDryRun = false
	require.Error(t, runPruneTemporary(cmd))
	require.NoDirExists(t, paths[0])
	require.DirExists(t, paths[1])
	require.Equal(t, 1, publications)
	require.NoError(t, os.Remove(dirty))
	require.NoError(t, runPruneTemporary(cmd))
	require.NoDirExists(t, paths[1])
	require.Equal(t, 2, publications)
	entries, err = os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestTemporaryUnavailableLeaseRemediation(t *testing.T) {
	file := filepath.Join(t.TempDir(), "unreadable.json")
	d := lifecycle.TemporaryDecision{File: file, Reason: "path_unavailable", Message: "unreadable temporary lease"}
	o := temporaryOutcome(d)
	require.Equal(t, file, o.Evidence["lease_file"])
	require.Contains(t, o.Remediation, file)
	require.Contains(t, o.Remediation, "delete")
}

func TestTemporaryDoctorUnreadableLeaseRemediation(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	dir, err := worktree.TemporaryLeaseDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0700))
	file := filepath.Join(dir, "unreadable.json")
	require.NoError(t, os.WriteFile(file, []byte("broken"), 0600))
	findings, err := temporaryDoctorFindings(t.Context(), &models.Config{})
	require.NoError(t, err)
	require.Len(t, findings[""], 1)
	finding := findings[""][0]
	require.Equal(t, file, finding.Evidence["lease_file"])
	require.Contains(t, finding.Remediation, file)
	require.Contains(t, finding.Remediation, "delete")
	require.NotContains(t, finding.Message, ": unreadable")
}
