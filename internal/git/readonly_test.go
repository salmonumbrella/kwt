package git

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadOnlyEnvironment(t *testing.T) {
	t.Setenv("GIT_DIR", "routing-dir")
	t.Setenv("GIT_WORK_TREE", "routing-tree")
	t.Setenv("GIT_NO_REPLACE_OBJECTS", "")
	g := NewReadOnly(t.Context(), t.TempDir())
	values := map[string]string{}
	for _, entry := range g.environment {
		name, value, ok := strings.Cut(entry, "=")
		if ok {
			values[name] = value
		}
	}
	require.Equal(t, "routing-dir", values["GIT_DIR"])
	require.Equal(t, "routing-tree", values["GIT_WORK_TREE"])
	require.Equal(t, "1", values["GIT_NO_LAZY_FETCH"])
	require.Equal(t, "", values["GIT_ALLOW_PROTOCOL"])
	require.Equal(t, "0", values["GIT_OPTIONAL_LOCKS"])
	require.Equal(t, "0", values["GIT_TERMINAL_PROMPT"])
	require.Equal(t, os.Getenv("GIT_NO_REPLACE_OBJECTS"), values["GIT_NO_REPLACE_OBJECTS"])
}

func TestReadOnlyHonorsRepositoryRouting(t *testing.T) {
	a, b := NewTestRepository(t), NewTestRepository(t)
	require.NoError(t, b.run("commit", "--allow-empty", "-m", "distinct"))
	first, err := New(a.Path).RunCommand("rev-parse", "HEAD")
	require.NoError(t, err)
	second, err := New(b.Path).RunCommand("rev-parse", "HEAD")
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	t.Setenv("GIT_DIR", filepath.Join(a.Path, ".git"))
	t.Setenv("GIT_WORK_TREE", a.Path)
	routed, err := NewReadOnly(t.Context(), b.Path).RunCommand("rev-parse", "HEAD")
	require.NoError(t, err)
	ordinary, err := New(b.Path).RunCommand("rev-parse", "HEAD")
	require.NoError(t, err)
	isolated, err := NewForInventory(t.Context(), b.Path, nil).RunCommand("rev-parse", "HEAD")
	require.NoError(t, err)
	require.Equal(t, first, routed)
	require.Equal(t, first, ordinary)
	require.Equal(t, second, isolated)
}
