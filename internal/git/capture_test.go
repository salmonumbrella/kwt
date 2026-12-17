package git

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCaptureEnvironmentAllowlist(t *testing.T) {
	t.Setenv("XDG_ACCESS_TOKEN", "fixture")
	t.Setenv("LC_TOKEN", "fixture")
	t.Setenv("GIT_TOKEN", "fixture")
	t.Setenv("lc_messages", "fixture-locale")
	g := NewCapture(t.Context(), t.TempDir())
	joined := strings.Join(g.environment, "\n")
	require.Contains(t, joined, "lc_messages=fixture-locale")
	for _, name := range []string{"XDG_ACCESS_TOKEN=", "LC_TOKEN=", "GIT_TOKEN="} {
		require.NotContains(t, joined, name)
	}
}
