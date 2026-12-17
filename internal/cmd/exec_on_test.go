package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/service"
)

func TestExecOnArgs(t *testing.T) {
	for _, args := range [][]string{
		{"--on"}, {"--on=", "p:b"}, {"--on=-x", "p:b"}, {"--on", "box"}, {"--on", "box", "p:b", "extra"},
		{"", "--on", "box", "p:b"}, {"--on", "box", "--on=other", "p:b"},
		{"--on", "box", "p"}, {"--on", "box", "p:"}, {"--on", "box", ":b"}, {"--on", "box", "a:b:c"},
		{"--on", "box", "p:b", "--stay"}, {"--temp", "--on=box", "p:b"}, {"--on=box", "-g", "p:b"},
		{"--relative", "--on=box", "p:b"}, {"--on=box", "p:b", "--rev=HEAD"}, {"--on=box", "p:b", "--keep"},
	} {
		_, err := parseExecArgs(execCmd, append(args, "--", "true"))
		require.Error(t, err, "%q", args)
	}
	parsed, err := parseExecArgs(execCmd, []string{"--on=box", "p:feature/one", "--", "echo", "--on"})
	require.NoError(t, err)
	require.Equal(t, []string{"echo", "--on"}, parsed.commandArgs)
	local, err := parseExecArgs(execCmd, []string{"-g", "p:b", "--", "echo", "--on=box"})
	require.NoError(t, err)
	require.True(t, local.global)
	require.Equal(t, []string{"echo", "--on=box"}, local.commandArgs)
}

func TestExecOnRejectsConfigInitFailure(t *testing.T) {
	fake := &fakeSSHLeaseControl{}
	stubShortSSHLease(t, fake)
	oldErr, oldClient, oldMerge := configInitErr, runSSHClientProcess, mergeCwdLocal
	t.Cleanup(func() { configInitErr, runSSHClientProcess, mergeCwdLocal = oldErr, oldClient, oldMerge })
	configInitErr = errors.New("synthetic config failure")
	mergeCwdLocal = func() error { t.Fatal("read cwd-local config"); return nil }
	calls := 0
	runSSHClientProcess = func(context.Context, string, []string, string, []string, io.Reader, io.Writer, io.Writer) (int, bool, error) {
		calls++
		return 0, true, nil
	}
	cmd, _, _ := sshResolveTestCommand()
	cmd.SetContext(t.Context())
	err := runExec(cmd, []string{"--on", "box", "p:b", "--", "true"})
	require.ErrorIs(t, err, configInitErr)
	require.Zero(t, calls)
}

func TestExecOnAmbiguityListsAllPaths(t *testing.T) {
	reg, err := registry.NewAt(t.TempDir())
	require.NoError(t, err)
	paths := []string{filepath.Join(t.TempDir(), "live"), filepath.Join(t.TempDir(), "missing\ncheckout"), filepath.Join(t.TempDir(), `third "checkout"`)}
	require.NoError(t, os.Mkdir(paths[0], 0700))
	for _, path := range paths {
		require.NoError(t, reg.Register(&registry.WorktreeEntry{Repository: "github.com/acme/widget", Branch: "feature", Path: path}))
	}
	_, err = selectExecOnEntry(reg, "github.com/acme/widget", "feature")
	require.ErrorContains(t, err, "ambiguous")
	for _, path := range paths {
		require.Contains(t, err.Error(), fmt.Sprintf("%q", path))
	}
	require.Contains(t, err.Error(), "kwt doctor")
	require.Contains(t, err.Error(), "stale")
}

type disconnectedExecLease struct{ *fakeSSHLeaseControl }

func (c disconnectedExecLease) Hold(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func TestExecOnLease(t *testing.T) {
	for _, tc := range []string{"cancel", "disconnect", "missing helper"} {
		t.Run(tc, func(t *testing.T) {
			fake := &fakeSSHLeaseControl{}
			var lease sshLeaseControl = fake
			if tc == "disconnect" {
				lease = disconnectedExecLease{fake}
			}
			stubShortSSHLease(t, lease)
			orig := runSSHClientProcess
			t.Cleanup(func() { runSSHClientProcess = orig })
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			calls := 0
			runSSHClientProcess = func(process context.Context, _ string, _ []string, _ string, _ []string, _ io.Reader, _ io.Writer, _ io.Writer) (int, bool, error) {
				calls++
				switch tc {
				case "missing helper":
					return 127, true, errors.New("missing helper")
				case "cancel":
					cancel()
				}
				<-process.Done()
				return -1, true, process.Err()
			}
			cmd, _, _ := sshResolveTestCommand()
			cmd.SetContext(ctx)
			err := runExec(cmd, []string{"--on", "box", "p:b", "--", "true"})
			require.Error(t, err)
			require.Equal(t, 1, calls)
			require.EqualValues(t, 1, fake.releases.Load())
			if tc == "missing helper" {
				var code *sshClientExitError
				require.ErrorAs(t, err, &code)
				require.Equal(t, 127, code.ExitCode())
			}
			if tc == "disconnect" {
				require.True(t, service.IsCode(err, service.SSHConnectionChanged), "%v", err)
			}
		})
	}
}

func TestExecOnInvalidRequest(t *testing.T) {
	const valid = `{"version":1,"project":"widget","branch":"feature","argv":["Y2F0"]}`
	for _, raw := range []string{
		strings.Replace(valid, "1", "2", 1), strings.Replace(valid, "Y2F0", "", 1),
		strings.Replace(valid, "Y2F0", "YwB0", 1), strings.Replace(valid, `"Y2F0"`, "", 1),
		strings.Replace(valid, "widget", "", 1), strings.Replace(valid, "feature", `bad\u0000ref`, 1),
		strings.Replace(valid, "{", `{"extra":0,`, 1), valid + " {}", strings.Repeat("x", 16385),
	} {
		token := base64.RawURLEncoding.EncodeToString([]byte(raw))
		_, err := decodeExecOnRequest(token)
		require.Error(t, err)
		require.NotContains(t, err.Error(), token)
	}
	cmd, _, _ := sshResolveTestCommand()
	cmd.SetContext(t.Context())
	err := runExec(cmd, []string{"--on", "box", "widget:feature", "--", "echo", strings.Repeat("x", 16385)})
	require.ErrorContains(t, err, "16 KiB")
	_, err = decodeExecOnRequest("!invalid")
	require.Error(t, err)
}

func TestExecOnTarget(t *testing.T) {
	binary := cachedTestToolBinary(t, "./cmd/kwt", "kwt")
	primary, checkout := newChangesSubprocessWorktrees(t)
	generation := ensureTestGeneration(t, primary, checkout)
	for _, tc := range []string{"reviewed", "no project", "duplicate project", "missing", "unreviewed", "wrong generation", "no generation", "duplicate checkout", "wrong branch", "detached", "provisional", "other clone", "expired", "wrong name", "prefix only", "missing repository", "local identity", "case match", "case duplicate", "protected"} {
		t.Run(tc, func(t *testing.T) {
			home := newChangesSubprocessHome(t, primary)
			entry := registry.WorktreeEntry{Repository: "github.com/acme/widget", Branch: "feature", Path: checkout, Generation: generation}
			reg, err := registry.NewAt(home)
			require.NoError(t, err)
			switch tc {
			case "local identity":
				configPath := filepath.Join(home, "config.toml")
				data, err := os.ReadFile(configPath)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(configPath, bytes.ReplaceAll(data, []byte("github.com/acme/widget"), []byte("local/widget")), 0600))
			case "case match":
				entry.Repository = "github.com/ACME/Widget"
			case "case duplicate":
				other := entry
				other.Repository = "github.com/ACME/Widget"
				other.Path = t.TempDir()
				require.NoError(t, reg.Register(&other))
			case "protected":
				require.NoError(t, pullrequest.NewFileStore(filepath.Join(home, "pull-requests.json")).Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
					records["record"] = pullrequest.Provenance{Workspace: pullrequest.Workspace{Path: checkout, Generation: generation}}
					return nil
				}))
			case "no project":
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(validDaemonConfig), 0600))
			case "duplicate project":
				home = newDaemonTestHome(t, validDaemonConfig+fmt.Sprintf(`
[[projects]]
repository="github.com/acme/widget"
name="widget"
path=%q
[[projects]]
repository="github.com/acme/other"
name="widget"
path=%q
`, primary, t.TempDir()))
				reg, err = registry.NewAt(home)
				require.NoError(t, err)
			case "unreviewed":
				entry.UnreviewedRemoteSource = true
			case "wrong generation":
				entry.Generation = strings.Repeat("b", 32)
			case "no generation":
				entry.Generation = ""
			case "duplicate checkout":
				other := entry
				other.Path = t.TempDir()
				require.NoError(t, reg.Register(&other))
			case "wrong branch", "detached":
				runTUITestGit(t, checkout, "switch", "--detach")
				if tc == "wrong branch" {
					runTUITestGit(t, checkout, "switch", "-c", "feature-2")
				}
				defer runTUITestGit(t, checkout, "switch", "feature")
			case "expired":
				past := time.Now().Add(-time.Hour)
				entry.ExpiresAt = &past
			case "wrong name":
				entry.Repository = "github.com/acme/widget-2"
			case "missing repository":
				entry.Repository = ""
			case "prefix only":
				entry.Branch = "feature-2"
			case "provisional":
				entry.CreationToken = "pending"
			case "other clone":
				_, entry.Path = newChangesSubprocessWorktrees(t)
				entry.Generation = tuiTestPersistedGeneration(t, entry.Path, entry.Path)
			}
			if tc != "missing" {
				require.NoError(t, reg.Register(&entry))
			}
			request := execOnRequest{Version: 1, Project: "widget", Branch: "feature", Argv: [][]byte{[]byte("git"), []byte("rev-parse"), []byte("--show-toplevel")}}
			raw, err := json.Marshal(request)
			require.NoError(t, err)
			token := base64.RawURLEncoding.EncodeToString(raw)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, binary, "_exec-on", token)
			cmd.Env = append(os.Environ(), "KWT_HOME="+home, "GIT_DIR="+filepath.Join(primary, ".git"), "GIT_WORK_TREE="+primary)
			cmd.Dir = primary
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			require.NotContains(t, stderr.String(), token)
			if tc == "reviewed" || tc == "case match" {
				require.NoError(t, err, stderr.String())
				require.Equal(t, checkout, filepath.FromSlash(strings.TrimSpace(string(out))))
				return
			}
			require.Error(t, err)
			require.Empty(t, out)
			require.NotEmpty(t, stderr.String())
			switch tc {
			case "local identity":
				require.Contains(t, stderr.String(), "remote")
				require.Contains(t, stderr.String(), "kwt projects add")
				require.Contains(t, stderr.String(), "kwt add --expires")
			case "protected":
				require.Contains(t, stderr.String(), "kwt pr attach")
			case "case duplicate":
				require.Contains(t, stderr.String(), "ambiguous")
			case "no generation":
				require.Contains(t, stderr.String(), "generation")
				require.Contains(t, stderr.String(), "kwt add --expires")
			case "no project":
				require.Contains(t, stderr.String(), "kwt projects add")
			case "missing repository":
				require.Contains(t, stderr.String(), "repository")
				require.Contains(t, stderr.String(), "kwt add --expires")
			}
		})
	}
}

func TestExecOnRechecksRegistryAtStart(t *testing.T) {
	primary, checkout := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, primary)
	t.Setenv("KWT_HOME", home)
	snapshot, err := config.LoadGlobalSnapshot()
	require.NoError(t, err)
	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	entry := registry.WorktreeEntry{Repository: "github.com/acme/widget", Branch: "feature", Path: checkout, Generation: ensureTestGeneration(t, primary, checkout)}
	require.NoError(t, reg.Register(&entry))
	target, err := resolveExecOnTarget(snapshot.Config, "widget", "feature")
	require.NoError(t, err)
	entry.UnreviewedRemoteSource = true
	require.NoError(t, reg.Register(&entry))
	err = target.start(t.Context(), func(string) error { t.Fatal("started after review status changed"); return nil })
	require.ErrorContains(t, err, "registry entry changed")
}

func TestExecOnRejectsDuplicateAtStart(t *testing.T) {
	primary, checkout := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, primary)
	t.Setenv("KWT_HOME", home)
	snapshot, err := config.LoadGlobalSnapshot()
	require.NoError(t, err)
	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	entry := registry.WorktreeEntry{Repository: "github.com/acme/widget", Branch: "feature", Path: checkout, Generation: ensureTestGeneration(t, primary, checkout)}
	require.NoError(t, reg.Register(&entry))
	target, err := resolveExecOnTarget(snapshot.Config, "widget", "feature")
	require.NoError(t, err)
	entry.Path = t.TempDir()
	entry.Repository = "github.com/ACME/Widget"
	entry.UnreviewedRemoteSource = true
	require.NoError(t, reg.Register(&entry))
	err = target.start(t.Context(), func(string) error { t.Fatal("started with ambiguous selection"); return nil })
	require.ErrorContains(t, err, "ambiguous")
}

func TestExecOnRejectsExpiryAtStart(t *testing.T) {
	primary, checkout := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, primary)
	t.Setenv("KWT_HOME", home)
	snapshot, err := config.LoadGlobalSnapshot()
	require.NoError(t, err)
	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	expiry := time.Now().Add(time.Hour)
	entry := registry.WorktreeEntry{Repository: "github.com/acme/widget", Branch: "feature", Path: checkout, Generation: ensureTestGeneration(t, primary, checkout), ExpiresAt: &expiry}
	require.NoError(t, reg.Register(&entry))
	target, err := resolveExecOnTarget(snapshot.Config, "widget", "feature")
	require.NoError(t, err)
	// Advance the fixture's deadline without waiting for wall-clock time.
	past := time.Now().Add(-time.Hour)
	target.entry.ExpiresAt = &past
	require.NoError(t, reg.Register(&target.entry))
	err = target.start(t.Context(), func(string) error { t.Fatal("started after expiry"); return nil })
	require.ErrorContains(t, err, "expired")
}
