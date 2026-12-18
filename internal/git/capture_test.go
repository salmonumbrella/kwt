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
	t.Setenv("GIT_NO_LAZY_FETCH", "0")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "merge.union.driver")
	t.Setenv("GIT_CONFIG_VALUE_0", "fixture")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'merge.union.driver=fixture'")
	g := NewCapture(t.Context(), t.TempDir())
	joined := strings.Join(g.environment, "\n")
	require.Contains(t, joined, "lc_messages=fixture-locale")
	require.Contains(t, g.environment, "GIT_NO_LAZY_FETCH=1")
	for _, name := range []string{"XDG_ACCESS_TOKEN=", "LC_TOKEN=", "GIT_TOKEN=", "GIT_NO_LAZY_FETCH=0", "GIT_CONFIG_COUNT=", "GIT_CONFIG_KEY_0=", "GIT_CONFIG_VALUE_0=", "GIT_CONFIG_PARAMETERS="} {
		require.NotContains(t, joined, name)
	}
}
