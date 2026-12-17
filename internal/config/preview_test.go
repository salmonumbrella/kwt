package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestMergeCwdLocalWithoutPrompt(t *testing.T) {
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
