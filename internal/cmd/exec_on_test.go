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
	local, err := parseExecArgs(execCmd, []string{"-g", "p:b", "--", "echo"})
	require.NoError(t, err)
	require.True(t, local.global)
}

func TestExecOnRejectsConfigInitFailure(t *testing.T) {
	fake := &fakeSSHLeaseControl{}
	stubShortSSHLease(t, fake)
	oldErr, oldClient := configInitErr, runSSHClientProcess
	t.Cleanup(func() { configInitErr, runSSHClientProcess = oldErr, oldClient })
	configInitErr = errors.New("synthetic config failure")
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
	paths := []string{filepath.Join(t.TempDir(), "checkout"), filepath.Join(t.TempDir(), "missing\ncheckout"), filepath.Join(t.TempDir(), `third "checkout"`)}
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

func TestExecOnLease(t *testing.T) {
	fake := &fakeSSHLeaseControl{}
	stubShortSSHLease(t, fake)
	orig := runSSHClientProcess
	t.Cleanup(func() { runSSHClientProcess = orig })
	calls := 0
	runSSHClientProcess = func(_ context.Context, executable string, args []string, _ string, _ []string, _ io.Reader, _ io.Writer, _ io.Writer) (int, bool, error) {
		calls++
		require.Equal(t, "ssh", executable)
		require.Equal(t, []string{"-S", "/private/control", "box"}, args[:3])
		require.Len(t, args, 4)
		require.True(t, strings.HasPrefix(args[3], "kwt _exec-on "))
		req, err := decodeExecOnRequest(strings.TrimPrefix(args[3], "kwt _exec-on "))
		require.NoError(t, err)
		require.Equal(t, "p", req.Project)
		require.Equal(t, "b", req.Branch)
		require.Equal(t, [][]byte{[]byte("true")}, req.Argv)
		return 127, true, errors.New("missing helper")
	}
	cmd, _, _ := sshResolveTestCommand()
	cmd.SetContext(t.Context())
	err := runExec(cmd, []string{"--on", "box", "p:b", "--", "true"})
	var code *sshClientExitError
	require.ErrorAs(t, err, &code)
	require.Equal(t, 127, code.ExitCode())
	require.Equal(t, 1, calls)
	require.EqualValues(t, 1, fake.releases.Load())
}

func TestExecOnInvalidRequest(t *testing.T) {
	const valid = `{"version":1,"project":"widget","branch":"feature","argv":["Y2F0"]}`
	for _, raw := range []string{
		strings.Replace(valid, "1", "2", 1), strings.Replace(valid, "Y2F0", "", 1),
		strings.Replace(valid, "Y2F0", "YwB0", 1), strings.Replace(valid, `"Y2F0"`, "", 1),
		strings.Replace(valid, "widget", "", 1), strings.Replace(valid, "feature", `bad\u0000ref`, 1),
		strings.Replace(valid, "{", `{"extra":0,`, 1), valid + " {}",
	} {
		token := base64.RawURLEncoding.EncodeToString([]byte(raw))
		_, err := decodeExecOnRequest(token)
		require.Error(t, err)
		require.NotContains(t, err.Error(), token)
	}
	oversized := strings.Replace(valid, "Y2F0", strings.Repeat("Y2F0", 4097), 1)
	var request execOnRequest
	require.NoError(t, json.Unmarshal([]byte(oversized), &request))
	require.NoError(t, request.validate())
	token := base64.RawURLEncoding.EncodeToString([]byte(oversized))
	require.Greater(t, len(token), execOnMaxToken)
	_, err := decodeExecOnRequest(token)
	require.Error(t, err)
	require.NotContains(t, err.Error(), token)
	cmd, _, _ := sshResolveTestCommand()
	cmd.SetContext(t.Context())
	err = runExec(cmd, []string{"--on", "box", "widget:feature", "--", "echo", strings.Repeat("x", 16385)})
	require.ErrorContains(t, err, "16 KiB")
	_, err = decodeExecOnRequest("!invalid")
	require.Error(t, err)
}

func TestExecOnTarget(t *testing.T) {
	binary := cachedTestToolBinary(t, "./cmd/kwt", "kwt")
	primary, checkout := newChangesSubprocessWorktrees(t)
	generation := ensureTestGeneration(t, primary, checkout)
	for _, tc := range []string{"reviewed", "no project", "empty project path", "relative project path", "empty worktree path", "relative worktree path", "duplicate project", "missing", "unreviewed", "wrong generation", "no generation", "wrong branch", "detached", "provisional", "other clone", "expired", "wrong name", "prefix only", "missing repository", "local identity", "case match", "case duplicate", "protected"} {
		t.Run(tc, func(t *testing.T) {
			home := newChangesSubprocessHome(t, primary)
			entry := registry.WorktreeEntry{Repository: "github.com/acme/widget", Branch: "feature", Path: checkout, Generation: generation}
			reg, err := registry.NewAt(home)
			require.NoError(t, err)
			switch tc {
			case "empty project path", "relative project path":
				path := ""
				if tc == "relative project path" {
					path = "."
				}
				home = newChangesSubprocessHome(t, path)
				reg, err = registry.NewAt(home)
				require.NoError(t, err)
			case "empty worktree path":
				entry.Path = ""
			case "relative worktree path":
				entry.Path, err = filepath.Rel(primary, checkout)
				require.NoError(t, err)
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
			cmd.Env = append(os.Environ(), "KWT_HOME="+home)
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
			want := map[string]string{
				"missing": "missing matching repository and branch", "unreviewed": "unreviewed remote checkout",
				"wrong generation": "generation_changed", "other clone": "generation_changed",
				"wrong branch": "no longer on branch", "detached": "no longer on branch",
				"provisional": "creation is provisional", "expired": "registration has expired",
				"wrong name": "missing matching repository and branch", "prefix only": "missing matching repository and branch",
				"duplicate project": "ambiguous registered project name",
			}
			if message, ok := want[tc]; ok {
				require.Contains(t, stderr.String(), message)
			}
			switch tc {
			case "empty project path", "relative project path":
				require.Contains(t, stderr.String(), "project path")
				require.Contains(t, stderr.String(), "kwt projects add")
			case "empty worktree path", "relative worktree path":
				require.Contains(t, stderr.String(), "worktree path")
				require.Contains(t, stderr.String(), "kwt add --expires")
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

func TestExecOnStartRechecks(t *testing.T) {
	for _, tc := range []string{"review", "duplicate", "expiry"} {
		t.Run(tc, func(t *testing.T) {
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
			target, err := resolveExecOnTarget(snapshot, "widget", "feature")
			require.NoError(t, err)
			want := ""
			switch tc {
			case "review":
				entry.UnreviewedRemoteSource = true
				want = "registry entry changed"
			case "duplicate":
				entry.Path = t.TempDir()
				entry.Repository = "github.com/ACME/Widget"
				want = "ambiguous"
			case "expiry":
				past := time.Now().Add(-time.Hour)
				target.entry.ExpiresAt = &past
				entry = target.entry
				want = "expired"
			}
			require.NoError(t, reg.Register(&entry))
			err = target.start(t.Context(), func(string) error { t.Fatal("started after registry changed"); return nil })
			require.ErrorContains(t, err, want)
		})
	}
}
