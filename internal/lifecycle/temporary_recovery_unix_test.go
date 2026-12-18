//go:build unix

package lifecycle

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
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
	require.DirExists(t, l.Path)
	require.FileExists(t, file)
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

func TestTemporaryRecoveryDeadChildLiveGroupBlocks(t *testing.T) {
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
