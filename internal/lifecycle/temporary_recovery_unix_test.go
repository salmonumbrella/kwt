//go:build unix

package lifecycle

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/pkg/models"
)

func TestTemporaryRecoveryLiveGroupOutsideCheckout(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	l.State = "running"
	l.RunnerPGID = syscall.Getpgrp()
	require.NoError(t, l.Write(filepath.Dir(file)))
	got := ReviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "worktree_in_use", got.Reason, got.Message)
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
