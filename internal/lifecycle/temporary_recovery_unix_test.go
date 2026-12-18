//go:build unix

package lifecycle

import (
	"path/filepath"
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
