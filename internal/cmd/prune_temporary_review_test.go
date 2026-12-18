package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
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
