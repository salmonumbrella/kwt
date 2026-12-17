//go:build darwin || linux

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/creack/pty"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestMergeCwdLocalWithoutPrompt(t *testing.T) {
	master, terminal, err := pty.Open()
	require.NoError(t, err)
	t.Cleanup(func() { _ = master.Close(); _ = terminal.Close() })
	previousStdin := os.Stdin
	os.Stdin = terminal
	t.Cleanup(func() { os.Stdin = previousStdin })
	_, err = master.Write([]byte("yes\n"))
	require.NoError(t, err)
	require.True(t, isStdinInteractive())
	viper.Reset()
	t.Cleanup(viper.Reset)
	home, dir := t.TempDir(), t.TempDir()
	t.Setenv("KWT_HOME", home)
	t.Chdir(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kwt.toml"), []byte("[layouts]\ndefault='PRIVATE_SENTINEL'\n"), 0600))
	store := DefaultTrustStorePath()
	require.NoError(t, os.WriteFile(store, []byte("{}"), 0600))
	before, err := os.ReadFile(store)
	require.NoError(t, err)
	require.NoError(t, MergeCwdLocalWithoutPrompt())
	require.Empty(t, viper.GetString("layouts.default"))
	after, err := os.ReadFile(store)
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, err = TrustTargetConfig(store, dir, nil)
	require.NoError(t, err)
	require.NoError(t, MergeCwdLocalWithoutPrompt())
	require.Equal(t, "PRIVATE_SENTINEL", viper.GetString("layouts.default"))
}
