//go:build !windows

package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/registry"
)

func TestExecOnPeer(t *testing.T) {
	primary, checkout := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, primary)
	configFile, err := os.OpenFile(filepath.Join(home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = configFile.WriteString("\n[fleet]\ntoken_env = 'CUSTOM_FLEET'\n")
	require.NoError(t, err)
	require.NoError(t, configFile.Close())
	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Repository: "github.com/acme/widget", Branch: "feature", Path: checkout,
		Generation: ensureTestGeneration(t, primary, checkout),
	}))
	bin := t.TempDir()
	require.NoError(t, os.Symlink(cachedTestToolBinary(t, "./cmd/kwt", "kwt"), filepath.Join(bin, "kwt")))
	control := &fakeSSHLeaseControl{}
	stubShortSSHLease(t, control)
	orig := runSSHClientProcess
	t.Cleanup(func() { runSSHClientProcess = orig })
	runSSHClientProcess = func(ctx context.Context, exe string, args []string, _ string, _ []string, stdin io.Reader, stdout, stderr io.Writer) (int, bool, error) {
		require.Equal(t, "ssh", exe)
		require.Equal(t, []string{"-S", "/private/control", "devbox"}, args[:3])
		// OpenSSH joins all words after the destination for the login shell.
		peer := exec.CommandContext(ctx, "/bin/sh", "-c", strings.Join(args[3:], " "))
		peer.Dir = primary
		peer.Env = append(os.Environ(), "KWT_HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"),
			"KWT_GITHUB_TOKEN=synthetic-github", "KWT_FLEET_TOKEN=synthetic-fleet",
			"CUSTOM_FLEET=synthetic-custom", "ORDINARY_FIXTURE=preserved",
			"GIT_DIR="+filepath.Join(primary, ".git"), "GIT_WORK_TREE="+primary)
		peer.Stdin, peer.Stdout, peer.Stderr = stdin, stdout, stderr
		err := peer.Run()
		if peer.ProcessState == nil {
			return -1, false, err
		}
		return peer.ProcessState.ExitCode(), peer.Process != nil, err
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd, stdout, stderr := sshResolveTestCommand()
	cmd.SetContext(ctx)
	data := []byte{0, 1, 255, '\n'}
	cmd.SetIn(bytes.NewReader(data))
	argv := []string{"", "a b", "'quote\"", "$(id)", ";|&", "\xff"}
	args := []string{"--on", "devbox", "widget:feature", "--", "sh", "-c", `cat >stdin.bin; printf '%s|%s|%s|%s|%s|%s' "${KWT_GITHUB_TOKEN-unset}" "${KWT_FLEET_TOKEN-unset}" "${CUSTOM_FLEET-unset}" "${GIT_DIR-unset}" "${GIT_WORK_TREE-unset}" "$ORDINARY_FIXTURE" >env.txt; printf '%s\0' "$@"; exit 17`, "sh"}
	err = runExec(cmd, append(args, argv...))
	var status *sshClientExitError
	require.ErrorAs(t, err, &status, stderr.String())
	require.Equal(t, 17, status.ExitCode(), stderr.String())
	require.Equal(t, strings.Join(argv, "\x00")+"\x00", stdout.String())
	saved, err := os.ReadFile(filepath.Join(checkout, "stdin.bin"))
	require.NoError(t, err)
	require.Equal(t, data, saved)
	env, err := os.ReadFile(filepath.Join(checkout, "env.txt"))
	require.NoError(t, err)
	require.Equal(t, "unset|unset|unset|unset|unset|preserved", string(env))
	require.EqualValues(t, 1, control.releases.Load())

	cmd, _, stderr = sshResolveTestCommand()
	cmd.SetContext(ctx)
	err = runExec(cmd, []string{"--on", "devbox", "widget:feature", "--", "sh", "-c", "kill -TERM $$"})
	require.ErrorAs(t, err, &status, stderr.String())
	require.Equal(t, 143, status.ExitCode(), stderr.String())
	require.EqualValues(t, 2, control.releases.Load())
}
