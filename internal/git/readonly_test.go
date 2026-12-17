package git

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadOnlyEnvironment(t *testing.T) {
	g := NewReadOnly(t.Context(), t.TempDir())
	values := map[string]string{}
	for _, entry := range g.environment {
		name, value, ok := strings.Cut(entry, "=")
		if ok {
			values[name] = value
		}
	}
	for name, want := range map[string]string{"GIT_NO_LAZY_FETCH": "1", "GIT_ALLOW_PROTOCOL": "", "GIT_OPTIONAL_LOCKS": "0", "GIT_TERMINAL_PROMPT": "0"} {
		got, ok := values[name]
		require.True(t, ok, "missing %s", name)
		require.Equal(t, want, got, name)
	}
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
