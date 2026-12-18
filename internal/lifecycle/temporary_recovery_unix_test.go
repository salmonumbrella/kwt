//go:build unix

package lifecycle

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/pkg/models"
)

func TestTemporaryRecoveryLiveGroupOutsideCheckout(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	l.State = "running"
	l.RunnerPGID = syscall.Getpgrp()
	require.NotZero(t, l.ChildPID)
	require.NoError(t, l.Write(filepath.Dir(file)))
	got := ReviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "worktree_in_use", got.Reason, got.Message)
	require.Contains(t, got.Message, "process group")
	require.DirExists(t, l.Path)
	require.FileExists(t, file)
}

func TestTemporaryRecoveryLiveGroupNamesGroup(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	l.State = "running"
	l.RunnerPGID = syscall.Getpgrp()
	require.NoError(t, l.Write(filepath.Dir(file)))
	got := ReviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "worktree_in_use", got.Reason, got.Message)
	require.Contains(t, got.Message, "process group "+strconv.Itoa(l.RunnerPGID))
	require.Contains(t, got.Message, "invoking shell")
}

func TestTemporaryRecoveryMissingCheckoutLiveChild(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	child := exec.CommandContext(t.Context(), "sleep", "60")
	require.NoError(t, child.Start())
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	l.State = "running"
	l.ChildPID = int32(child.Process.Pid)
	identity, ok := daemon.ReadProcessIdentity(child.Process.Pid)
	require.True(t, ok)
	l.ChildIdentity = identity
	require.NoError(t, l.Write(filepath.Dir(file)))
	require.NoError(t, os.RemoveAll(l.Path))
	for _, remove := range []bool{false, true} {
		got := ReviewTemporaryRun(t.Context(), &models.Config{}, file, remove)
		require.Equal(t, "worktree_in_use", got.Reason, got.Message)
		require.Contains(t, got.Message, "recorded child is alive")
		require.FileExists(t, file)
	}
}

func TestTemporaryRecoveryMissingCheckoutLiveGroup(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	l.State = "running"
	l.RunnerPGID = syscall.Getpgrp()
	require.NotZero(t, l.ChildPID)
	require.NoError(t, l.Write(filepath.Dir(file)))
	require.NoError(t, os.RemoveAll(l.Path))
	for _, remove := range []bool{false, true} {
		got := ReviewTemporaryRun(t.Context(), &models.Config{}, file, remove)
		require.Equal(t, "worktree_in_use", got.Reason, got.Message)
		require.Contains(t, got.Message, "process group")
		require.FileExists(t, file)
	}
}

func TestTemporaryRecoveryRechecksProcessesUnderClaim(t *testing.T) {
	file, lease, _ := temporaryRecoveryFixture(t)
	// This advisory snapshot predates the process starting in the checkout.
	reviewer := TemporaryReviewer{snapshot: &worktreeProcessSnapshot{}}
	child := exec.CommandContext(t.Context(), "sleep", "60")
	child.Dir = lease.Path
	require.NoError(t, child.Start())
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})

	got := reviewer.ReviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "worktree_in_use", got.Reason, got.Message)
	require.Contains(t, got.Message, strconv.Itoa(child.Process.Pid))
	require.DirExists(t, lease.Path)
	require.FileExists(t, file)
}

func TestTemporaryReviewerRefreshesRejectedSnapshot(t *testing.T) {
	file, lease, _ := temporaryRecoveryFixture(t)
	reviewer := TemporaryReviewer{snapshot: &worktreeProcessSnapshot{uninspectablePIDs: []int32{2147483647}}}
	got := reviewer.ReviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "removed", got.Reason, got.Message)
	require.NoDirExists(t, lease.Path)
}

func TestTemporaryRecoveryPartialRemovalCleansCore(t *testing.T) {
	fake := herdrcore.StartFakeCore(t)
	file, lease, _ := temporaryRecoveryFixture(t)
	core := herdrcore.NewCore(fake.Socket(), nil)
	terminal, err := core.Establish(t.Context(), herdrcore.Workspace{Directory: lease.Path, Generation: lease.RunID, Identifier: "kwt-wt"}, "")
	require.NoError(t, err)
	fake.Finish(terminal.Address)

	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	bin := t.TempDir()
	wrapper := `#!/bin/sh
previous=
removing=
for arg in "$@"; do
  if [ "$previous" = worktree ] && [ "$arg" = remove ]; then removing=yes; fi
  previous="$arg"
done
"$KWT_FIXTURE_REAL_GIT" "$@"
result=$?
if [ "$removing" = yes ] && [ "$result" -eq 0 ]; then
  /bin/mkdir "$KWT_FIXTURE_CHECKOUT"
  printf residue > "$KWT_FIXTURE_CHECKOUT/keep"
  exit 1
fi
exit "$result"
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0700))
	t.Setenv("KWT_FIXTURE_REAL_GIT", realGit)
	t.Setenv("KWT_FIXTURE_CHECKOUT", lease.Path)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := &models.Config{}
	cfg.Workspace.CoreSocket = fake.Socket()
	decision := ReviewTemporaryRun(t.Context(), cfg, file, true)
	t.Logf("recovery: %s: %s", decision.Reason, decision.Message)
	require.FileExists(t, filepath.Join(lease.Path, "keep"))
	require.FileExists(t, file)
	cmd := exec.CommandContext(t.Context(), realGit, "-C", lease.CommonDir, "worktree", "list", "--porcelain")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.NotContains(t, string(out), lease.Path, "fixture must remove the registration")
	if decision.Reason != "cleanup_incomplete" || !strings.Contains(decision.Message, "files remain") {
		t.Errorf("partial removal should report remaining files: %s: %s", decision.Reason, decision.Message)
	}
	for _, remaining := range fake.Terminals() {
		if remaining.Address == terminal.Address {
			t.Errorf("finished Core record remained after its registration was removed")
		}
	}
}
