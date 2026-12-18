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

// interruptedTemporaryRun creates a temporary checkout whose runner and child have exited.
// With missing set the checkout files are gone, so recovery never inspects processes.
func interruptedTemporaryRun(t *testing.T, repo string, missing bool) string {
	t.Helper()
	checkout, err := worktree.CreateTemporary(t.Context(), git.NewWithContext(t.Context(), repo), "HEAD", false)
	require.NoError(t, err)
	dir, err := worktree.TemporaryLeaseDir()
	require.NoError(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	child := exec.CommandContext(t.Context(), "git", "--version")
	require.NoError(t, child.Start())
	identity, ok := daemon.ReadProcessIdentity(child.Process.Pid)
	require.True(t, ok)
	require.NoError(t, child.Wait())
	for _, entry := range entries {
		lease, err := worktree.ReadTemporaryLease(filepath.Join(dir, entry.Name()))
		require.NoError(t, err)
		if lease.Path != checkout.Path() {
			continue
		}
		lease.RunnerPID = 2147483647
		lease.ChildPID = int32(child.Process.Pid)
		lease.ChildIdentity = identity
		lease.State = "exited"
		require.NoError(t, lease.Write(dir))
		if missing {
			require.NoError(t, os.RemoveAll(lease.Path))
		}
		return lease.Path
	}
	require.Fail(t, "lease for the new checkout not found")
	return ""
}

func newTemporaryPruneTest(t *testing.T) (repo string, publications *int) {
	t.Helper()
	repo = newTUITestRepo(t)
	resetFleetCommandDeps(t)
	resetPruneCommandFlags(t)
	initCommandTestConfig(t, t.TempDir())
	t.Setenv("KWT_HOME", t.TempDir())
	tmp := newShortTUITestRoot(t)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	pruneJSON, pruneDryRun = true, false
	publications = new(int)
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) { *publications++ }
	return repo, publications
}

func TestPruneTemporaryPublishesAfterRemoval(t *testing.T) {
	for _, mode := range []string{"skipped", "cleanup-incomplete"} {
		t.Run(mode, func(t *testing.T) {
			repo, publications := newTemporaryPruneTest(t)
			path := interruptedTemporaryRun(t, repo, mode == "cleanup-incomplete")
			if mode == "skipped" {
				require.NoError(t, os.WriteFile(filepath.Join(path, "unsaved"), []byte("keep"), 0600))
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "other"), []byte("keep"), 0600))
			}
			cmd, _, _ := fleetTestCommand()
			require.Error(t, runPruneTemporary(cmd))
			if mode == "skipped" {
				require.Zero(t, *publications)
			} else {
				require.Equal(t, 1, *publications)
			}
		})
	}
}

func TestPruneTemporaryMultipleRunsRetry(t *testing.T) {
	repo, publications := newTemporaryPruneTest(t)
	dir, err := worktree.TemporaryLeaseDir()
	require.NoError(t, err)
	removable := interruptedTemporaryRun(t, repo, true)
	blocked := interruptedTemporaryRun(t, repo, true)
	extra := filepath.Join(filepath.Dir(blocked), "other")
	require.NoError(t, os.WriteFile(extra, []byte("keep"), 0600))
	cmd, _, _ := fleetTestCommand()
	pruneDryRun = true
	require.NoError(t, runPruneTemporary(cmd))
	require.DirExists(t, filepath.Dir(removable))
	require.Zero(t, *publications)
	pruneDryRun = false
	require.Error(t, runPruneTemporary(cmd))
	require.NoDirExists(t, filepath.Dir(removable))
	require.Equal(t, 1, *publications)
	require.NoError(t, os.Remove(extra))
	require.NoError(t, runPruneTemporary(cmd))
	require.NoDirExists(t, filepath.Dir(blocked))
	require.Equal(t, 2, *publications)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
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
	require.Contains(t, finding.Remediation, "lease file is corrupt")
	require.NotContains(t, finding.Remediation, "lease is unreadable")
	require.NotContains(t, finding.Message, ": unreadable")
}

func TestTemporaryDoctorIgnoresRetainedLeaseAfterUserRemoval(t *testing.T) {
	repo, _ := newTemporaryPruneTest(t)
	path := interruptedTemporaryRun(t, repo, false)
	dir, err := worktree.TemporaryLeaseDir()
	require.NoError(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	lease, err := worktree.ReadTemporaryLease(filepath.Join(dir, entries[0].Name()))
	require.NoError(t, err)
	lease.Retained = true
	require.NoError(t, lease.Write(dir))
	remove := exec.CommandContext(t.Context(), "git", "-C", repo, "worktree", "remove", path)
	out, err := remove.CombinedOutput()
	require.NoError(t, err, string(out))

	findings, err := temporaryDoctorFindings(t.Context(), &models.Config{})
	require.NoError(t, err)
	require.Empty(t, findings)

	decisions, err := reviewTemporaryRuns(t.Context(), &models.Config{}, false)
	require.NoError(t, err)
	require.Len(t, decisions, 1)
	require.Equal(t, "would_remove", decisions[0].Reason, decisions[0].Message)
}
