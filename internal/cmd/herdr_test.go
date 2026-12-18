package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/herdrcore"
)

type fakeHerdrClient struct {
	sessions         []herdrcore.Terminal
	opts             herdrcore.RunOptions
	listUnmanaged    bool
	attached         string
	attachErr        error
	killed           []string
	stopped          []string
	gets             []string
	recordCalls      []string
	removed          []string
	renameAddress    string
	renameID         string
	err              error
	watch            func(context.Context, bool, bool, func([]herdrcore.Terminal) error) error
	readResult       *herdrcore.Read
	readCalls        int
	readLines        int
	interruptAddress string
	interruptTimeout float64
	sendCalls        [][3]string
	sendResult       *herdrcore.SendResult
}

func (f *fakeHerdrClient) Interrupt(_ context.Context, address string, timeout float64) (*herdrcore.InterruptResult, error) {
	f.interruptAddress, f.interruptTimeout = address, timeout
	if f.err != nil {
		return nil, f.err
	}
	return &herdrcore.InterruptResult{Address: address, Key: "esc", Outcome: "still_working"}, nil
}

func (f *fakeHerdrClient) Send(_ context.Context, address, expected, message string) (*herdrcore.SendResult, error) {
	f.sendCalls = append(f.sendCalls, [3]string{address, expected, message})
	if f.sendResult != nil {
		return f.sendResult, f.err
	}
	return &herdrcore.SendResult{Address: address}, f.err
}

func (f *fakeHerdrClient) Read(_ context.Context, _ string, lines int) (*herdrcore.Read, error) {
	f.readCalls++
	f.readLines = lines
	return f.readResult, f.err
}

func TestHerdrRead(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, tc := range []struct {
		name       string
		args       []string
		result     *herdrcore.Read
		failure    error
		out        string
		wantStderr string
		calls      int
		wantLines  int
		json       bool
	}{
		{name: "plain", args: []string{"read", "t7", "--lines", "80"}, result: &herdrcore.Read{Address: "t7", Text: "\x1b\rhi\n", How: "part\x1b", Why: "lost\r"}, out: `\x1b\x0dhi` + "\n", wantStderr: `Warning: partial terminal read (part\x1b): lost\x0d` + "\n", calls: 1, wantLines: 80},
		{name: "no newline", args: []string{"read", "t7"}, result: &herdrcore.Read{Text: "failure", Complete: true}, out: "failure\n", calls: 1},
		{name: "empty", args: []string{"read", "t7"}, result: &herdrcore.Read{Complete: true}, calls: 1},
		{name: "partial without reason", args: []string{"read", "t7"}, result: &herdrcore.Read{How: "screen"}, wantStderr: "Warning: partial terminal read (screen)\n", calls: 1},
		{name: "json", args: []string{"read", "t7", "--json"}, result: &herdrcore.Read{Address: "t7", Text: "\x1b\r", How: "screen", Complete: false, Why: "lost"}, out: `{"address":"t7","text":"\u001b\r","how":"screen","complete":false,"why":"lost"}`, wantStderr: "Warning: partial terminal read (screen): lost\n", calls: 1, json: true},
		{name: "error", args: []string{"read", "t7"}, failure: errors.New("gone"), calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeHerdrClient{readResult: tc.result, err: tc.failure}
			cmd := newHerdrCommand(f)
			var out, stderr bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&stderr)
			cmd.SetContext(t.Context())
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			if tc.failure != nil {
				require.ErrorIs(t, err, tc.failure)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.calls, f.readCalls)
			assert.Equal(t, tc.wantLines, f.readLines)
			if tc.json {
				assert.JSONEq(t, tc.out, out.String())
			} else {
				assert.Equal(t, tc.out, out.String())
			}
			assert.Equal(t, tc.wantStderr, stderr.String())
		})
	}
}

func (f *fakeHerdrClient) Run(ctx context.Context, opts herdrcore.RunOptions) (*herdrcore.Terminal, error) {
	f.opts = opts
	return &herdrcore.Terminal{Address: "t1", State: "live"}, f.err
}
func (f *fakeHerdrClient) List(_ context.Context, _, unmanaged bool) ([]herdrcore.Terminal, error) {
	f.listUnmanaged = unmanaged
	return f.sessions, f.err
}

func (f *fakeHerdrClient) Get(_ context.Context, address string) (*herdrcore.Terminal, error) {
	f.gets = append(f.gets, address)
	f.recordCalls = append(f.recordCalls, "get")
	if f.err != nil {
		return nil, f.err
	}
	for i := range f.sessions {
		if f.sessions[i].Address == address {
			return &f.sessions[i], nil
		}
	}
	return nil, fmt.Errorf("no Core terminal at %q; run kwt herdr list --all", address)
}

func (f *fakeHerdrClient) Watch(ctx context.Context, all, unmanaged bool, changed func([]herdrcore.Terminal) error) error {
	return f.watch(ctx, all, unmanaged, changed)
}

func (f *fakeHerdrClient) Attach(ctx context.Context, address string) error {
	if f.err != nil {
		return f.err
	}
	f.attached = address
	return f.attachErr
}
func (f *fakeHerdrClient) Kill(ctx context.Context, address string) error {
	f.killed = append(f.killed, address)
	return f.err
}
func (f *fakeHerdrClient) Stop(ctx context.Context, address string) (*herdrcore.Terminal, bool, error) {
	f.stopped = append(f.stopped, address)
	f.recordCalls = append(f.recordCalls, "stop")
	terminal, err := f.Get(ctx, address)
	if err != nil {
		return nil, false, err
	}
	if terminal.Finished() {
		return terminal, true, nil
	}
	stopped := *terminal
	stopped.State, stopped.Reason = "finished", "killed"
	return &stopped, false, f.err
}
func (f *fakeHerdrClient) Remove(ctx context.Context, address string) error {
	f.removed = append(f.removed, address)
	f.recordCalls = append(f.recordCalls, "remove")
	terminal, err := f.Get(ctx, address)
	if err != nil {
		return err
	}
	if !terminal.Finished() {
		return errors.New("use kwt herdr stop " + address)
	}
	return f.err
}
func (f *fakeHerdrClient) Rename(ctx context.Context, address, identifier string) error {
	f.renameAddress, f.renameID = address, identifier
	return f.err
}

func TestHerdrTerminalSelectors(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, action := range []string{"attach", "rename", "kill"} {
		for _, tc := range []struct {
			name  string
			exact bool
			args  []string
			want  string
		}{
			{"stale", false, []string{"t7"}, ""},
			{"exact", true, []string{"t7"}, "t7"},
			{"pattern", true, []string{"--pattern", "t7"}, "t42"},
		} {
			t.Run(action+"/"+tc.name, func(t *testing.T) {
				f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t42", Labels: map[string]string{"kwt.identifier": "build-t70"}}}}
				if tc.exact {
					f.sessions = append(f.sessions, herdrcore.Terminal{Address: "t7"})
				}
				if action == "attach" && !tc.exact {
					f.attachErr = errors.New("terminal not found")
				}
				args := append([]string{action}, tc.args...)
				switch action {
				case "rename":
					args = append(args, "--", "new")
				case "kill":
					args = append(args, "--force")
				}
				cmd := newHerdrCommand(f)
				cmd.SetContext(t.Context())
				cmd.SetArgs(args)
				err := cmd.Execute()
				if f.attachErr != nil {
					require.ErrorIs(t, err, f.attachErr)
					assert.Equal(t, "t7", f.attached)
					return
				}
				if tc.want == "" {
					assert.EqualError(t, err, `no matching Core terminal at "t7"; use --pattern to search labels and names`)
					assert.Empty(t, f.attached)
					assert.Empty(t, f.renameAddress)
					assert.Empty(t, f.killed)
					return
				}
				require.NoError(t, err)
				switch action {
				case "attach":
					assert.Equal(t, tc.want, f.attached)
				case "rename":
					assert.Equal(t, tc.want, f.renameAddress)
				case "kill":
					assert.Equal(t, []string{tc.want}, f.killed)
				}
			})
		}
	}
}

func TestHerdrRename(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t1", Labels: map[string]string{"kwt.identifier": "auth"}}, {Address: "t2", Labels: map[string]string{"kwt.identifier": "auth-test"}}}}
	cmd := newHerdrCommand(f)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"rename", "auth-test", "--", "-api"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "t2", f.renameAddress)
	assert.Equal(t, "-api", f.renameID)
	assert.Contains(t, out.String(), "Renamed Core terminal t2 to -api")

	f = &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t1"}}}
	cmd = newHerdrCommand(f)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"rename", "t1"})
	assert.Error(t, cmd.Execute())
	assert.Empty(t, f.renameAddress)
}

func TestHerdrRunWorktreeAndDetach(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	directory := t.TempDir()
	f := &fakeHerdrClient{}
	cmd := newHerdrCommand(f)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"run", "-w", directory, "--id", "tests", "--context", "build", "--no-detach", "--", "printf hi"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, directory, f.opts.Directory)
	assert.Equal(t, "printf hi", f.opts.Command)
	assert.Equal(t, "tests", f.opts.Identifier)
	assert.Contains(t, f.opts.ProtectedNames, "KWT_GITHUB_TOKEN")
	assert.NotEmpty(t, f.opts.Executable)
	assert.Equal(t, "t1", f.attached)
	assert.Contains(t, out.String(), "t1")
}

func TestHerdrDetachedRunReportsAddressOnlyInAttachHint(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	client := &fakeHerdrClient{}
	cmd := newHerdrCommand(client)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"run", "--id", "fixture", "--", "echo hello"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, out.String(), "Created Core terminal: fixture\n")
	assert.Equal(t, 1, strings.Count(out.String(), "t1"))
	assert.Empty(t, client.attached)
}

func TestHerdrListJSONIsEmptyArray(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{}
	cmd := newHerdrCommand(f)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"list", "--json"})
	require.NoError(t, cmd.Execute())
	assert.JSONEq(t, `[]`, out.String())
}

func TestHerdrListIncludeUnmanagedJSON(t *testing.T) {
	for _, tc := range []struct {
		name          string
		args          []string
		wantUnmanaged bool
		wantJSON      string
	}{
		{
			name:          "json output",
			args:          []string{"list", "--json"},
			wantUnmanaged: false,
			wantJSON: `[{"address":"t3","title":"Claude","turn":3,"labels":{},"cwd":"","state":"live","keep":false,"reason":"","created_ms":0,
				"status":{"state":"blocked","kind":"permission","msg":"Approve access","title":"Waiting"},
				"records":{"kwt":{"app":"claude","state":"working","kind":"task","msg":"Running","title":"Build"}}}]`,
		},
		{
			name:          "include unmanaged flag",
			args:          []string{"list", "--include-unmanaged", "--json"},
			wantUnmanaged: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initCommandTestConfig(t, t.TempDir())
			f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{
				Address: "t3", Title: "Claude", Turn: 3, Labels: map[string]string{}, State: "live",
				Status:  &herdrcore.Status{State: "blocked", Kind: "permission", Msg: "Approve access", Title: "Waiting"},
				Records: map[string]herdrcore.Status{"kwt": {App: "claude", State: "working", Kind: "task", Msg: "Running", Title: "Build"}},
			}}}
			cmd := newHerdrCommand(f)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetContext(t.Context())
			cmd.SetArgs(tc.args)
			require.NoError(t, cmd.Execute())
			assert.Equal(t, tc.wantUnmanaged, f.listUnmanaged)
			if tc.wantJSON != "" {
				assert.JSONEq(t, tc.wantJSON, out.String())
			}
		})
	}
}

func TestHerdrKillConfirmationAndAmbiguity(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, tc := range []struct {
		name      string
		args      []string
		input     string
		wantErr   bool
		wantKills int
	}{
		{"cancel", []string{"kill", "t1"}, "n\n", false, 0},
		{"confirm", []string{"kill", "t1"}, "yes\n", false, 1},
		{"ambiguous", []string{"kill", "auth", "--force"}, "", true, 0},
		{"all", []string{"kill", "--all", "--force"}, "", false, 2},
		{"all with pattern", []string{"kill", "--all", "--pattern", "--force"}, "", true, 0},
		{"missing", []string{"kill", "--force"}, "", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t1", Labels: map[string]string{"kwt.identifier": "auth"}}, {Address: "t2", Labels: map[string]string{"kwt.identifier": "auth-test"}}}}
			cmd := newHerdrCommand(f)
			cmd.SetContext(t.Context())
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetIn(strings.NewReader(tc.input))
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Len(t, f.killed, tc.wantKills)
			if tc.name == "all" {
				assert.False(t, f.listUnmanaged)
			}
		})
	}
}

func TestHerdrAttachPendingOutsideLiveList(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{attachErr: errors.New("launch pending; inspect with hc get t7")}
	cmd := newHerdrCommand(f)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"attach", "t7"})
	require.ErrorIs(t, cmd.Execute(), f.attachErr)
	assert.Equal(t, "t7", f.attached)
}

func TestHerdrAttachPropagatesFailure(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{err: errors.New("core unavailable")}
	cmd := newHerdrCommand(f)
	cmd.SetContext(t.Context())
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"attach", "t1"})
	require.ErrorContains(t, cmd.Execute(), "core unavailable")
	assert.Empty(t, f.attached)
}

func TestHerdrHelperStripsBeforeShell(t *testing.T) {
	t.Setenv("KWT_GITHUB_TOKEN", "fixture-token")
	t.Setenv("CuStOm_ToKeN", "fixture-custom")
	command := herdrShellCommand(t.Context(), "echo fixture", []string{"KWT_GITHUB_TOKEN", "CUSTOM_TOKEN"})
	for _, entry := range command.Env {
		name, _, _ := strings.Cut(entry, "=")
		assert.NotEqual(t, "KWT_GITHUB_TOKEN", strings.ToUpper(name))
		assert.NotEqual(t, "CUSTOM_TOKEN", strings.ToUpper(name))
	}
	output, err := command.Output()
	require.NoError(t, err)
	assert.Equal(t, "fixture", strings.TrimSpace(string(output)))
}

func TestHerdrHelperBypassesConfiguration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	if os.Getenv("KWT_HELPER_TEST_CHILD") == "1" {
		args := []string{"herdr", "_run-command", "--", `printf ran > "$KWT_HELPER_MARKER"`}
		os.Args = append([]string{os.Args[0]}, args...)
		rootCmd.SetArgs(args)
		Execute()
		return
	}
	home := t.TempDir()
	marker := filepath.Join(home, "marker")
	t.Setenv("KWT_HOME", home)
	t.Setenv("KWT_HELPER_MARKER", marker)
	t.Setenv("KWT_HELPER_TEST_CHILD", "1")
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHerdrHelperBypassesConfiguration$")
	output, err := child.CombinedOutput()
	require.NoError(t, err, "%s", output)
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "ran", string(data))
	_, err = os.Stat(filepath.Join(home, "config.toml"))
	assert.True(t, os.IsNotExist(err), "helper initialized config: %v", err)
}

func TestHerdrListRejectsConflictingFormats(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	cmd := newHerdrCommand(&fakeHerdrClient{})
	cmd.SetContext(t.Context())
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"list", "--json", "--csv"})
	require.Error(t, cmd.Execute())
}

func TestHerdrListWatchPrintsOnlyChanges(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := []herdrcore.Terminal{{Address: "t1", Labels: map[string]string{"kwt.identifier": "one"}, State: "live"}}
	second := []herdrcore.Terminal{{Address: "t1", Labels: map[string]string{"kwt.identifier": "two"}, State: "live"}}
	listed := make(chan struct{})
	f := &fakeHerdrClient{watch: func(ctx context.Context, all, unmanaged bool, changed func([]herdrcore.Terminal) error) error {
		if !all || !unmanaged {
			t.Errorf("Watch flags = %v, %v", all, unmanaged)
		}
		for _, listing := range [][]herdrcore.Terminal{first, first, second} {
			if err := changed(listing); err != nil {
				return err
			}
		}
		close(listed)
		<-ctx.Done()
		return ctx.Err()
	}}
	cmd := newHerdrCommand(f)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SilenceUsage = true
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{"list", "--watch", "--json", "--all", "--include-unmanaged"})
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()
	select {
	case <-listed:
	case err := <-done:
		t.Fatalf("watch exited early: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watch listing")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watch cancellation")
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], `"kwt.identifier":"one"`)
	assert.Contains(t, lines[1], `"kwt.identifier":"two"`)
}

func TestHerdrRunDoesNotAttachOnUnknownOutcome(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{err: errors.New("outcome unknown")}
	cmd := newHerdrCommand(f)
	cmd.SetContext(t.Context())
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"run", "--no-detach", "echo hi"})
	require.ErrorContains(t, cmd.Execute(), "outcome unknown")
	assert.Empty(t, f.attached)
}

func TestHerdrAttachRefusesProtectedWorkspace(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t91", State: "live", Labels: map[string]string{"kwt.managed": "true", "kwt.context": "protected-workspace"}}}}
	cmd := newHerdrCommand(f)
	cmd.SetContext(t.Context())
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"attach", "protected-workspace"})
	require.ErrorContains(t, cmd.Execute(), "pr attach")
	assert.Empty(t, f.attached)
}

func TestHerdrStopRemove(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, tc := range []struct {
		name                        string
		args                        []string
		input, state, want, wantErr string
		stops, removes              int
	}{
		{"stop cancel", []string{"stop", "t7"}, "n\n", "live", "Operation cancelled", "", 0, 0},
		{"stop confirm", []string{"stop", "t7"}, "yes\n", "live", "Stopped Core terminal t7 (finished: killed)", "", 1, 0},
		{"stop force", []string{"stop", "t7", "--force"}, "", "live", "--auto-cleanup", "", 1, 0},
		{"stop finished", []string{"stop", "t7", "--force"}, "", "finished", "already finished", "", 1, 0},
		{"remove cancel", []string{"rm", "t7"}, "n\n", "finished", "Operation cancelled", "", 0, 0},
		{"remove confirm", []string{"rm", "t7"}, "y\n", "finished", "Removed Core terminal record: t7", "", 0, 1},
		{"remove force", []string{"rm", "t7", "--force"}, "", "finished", "Removed Core terminal record: t7", "", 0, 1},
		{"remove live", []string{"rm", "t7", "--force"}, "", "live", "", "error", 0, 1},
		{"missing", []string{"rm", "t8", "--force"}, "", "live", "", "error", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t9", State: "live"}, {Address: "t7", State: tc.state, Labels: map[string]string{"kwt.identifier": "fixture"}}}}
			cmd := newHerdrCommand(f)
			var out bytes.Buffer
			cmd.SetContext(t.Context())
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetIn(strings.NewReader(tc.input))
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.NotContains(t, err.Error(), "--pattern")
			} else {
				require.NoError(t, err)
				assert.Contains(t, out.String(), tc.want)
			}
			require.NotEmpty(t, f.gets)
			assert.Equal(t, tc.args[1], f.gets[0])
			assert.Equal(t, "get", f.recordCalls[0])
			if tc.stops == 1 {
				assert.Equal(t, []string{"t7"}, f.stopped)
			} else {
				assert.Empty(t, f.stopped)
			}
			if tc.removes == 1 {
				assert.Equal(t, []string{"t7"}, f.removed)
			} else {
				assert.Empty(t, f.removed)
			}
		})
	}
}

type failingHerdrWriter struct{}

func (failingHerdrWriter) Write([]byte) (int, error) { return 0, errors.New("output failed") }

func TestHerdrRecordOutputError(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, action := range []string{"stop", "rm"} {
		t.Run(action, func(t *testing.T) {
			state := "live"
			if action == "rm" {
				state = "finished"
			}
			f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t7", State: "live"}, {Address: "t8", State: state}}}
			cmd := newHerdrCommand(f)
			cmd.SetContext(t.Context())
			cmd.SetOut(failingHerdrWriter{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			cmd.SetArgs([]string{action, "t8", "--force"})
			err := cmd.Execute()
			require.ErrorContains(t, err, "output failed")
		})
	}
}

func TestHerdrSendArguments(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, args := range [][]string{
		{"send", "t7", "--if", "idle"},
		{"send", "t7", "--if", "idle", "hello"},
		{"send", "t7", "t8", "--if", "idle", "--", "hello"},
		{"send", "t7", "--if", "idle", "--", "hello", "extra"},
	} {
		fake := &fakeHerdrClient{}
		cmd := newHerdrCommand(fake)
		cmd.SetContext(t.Context())
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs(args)
		require.Error(t, cmd.Execute(), "%q", args)
		assert.Empty(t, fake.sendCalls, "%q", args)
	}
	fake := &fakeHerdrClient{}
	cmd := newHerdrCommand(fake)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetContext(t.Context())
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"send", "t7", "--if", "idle", "--", "-hello"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, [][3]string{{"t7", "idle", "-hello"}}, fake.sendCalls)
}

func TestHerdrSendOutput(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, jsonOutput := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%t", jsonOutput), func(t *testing.T) {
			status, started := "idle", true
			cmd := newHerdrCommand(&fakeHerdrClient{sendResult: &herdrcore.SendResult{Address: "t7", Turn: 4, Status: &status, Started: &started}})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetContext(t.Context())
			args := []string{"send", "t7", "--if", "idle"}
			if jsonOutput {
				args = append(args, "--json")
			}
			cmd.SetArgs(append(args, "--", "hello"))
			require.NoError(t, cmd.Execute())
			if jsonOutput {
				assert.JSONEq(t, `{"address":"t7","turn":4,"status":"idle","started":true}`, out.String())
			} else {
				assert.Equal(t, "Sent to Core terminal t7 (turn 4); delivery does not confirm work started\n", out.String())
			}
		})
	}
}

type sendFailWriter struct{ err error }

func (w sendFailWriter) Write([]byte) (int, error) { return 0, w.err }

func TestHerdrSendOutputFailure(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, jsonOutput := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%t", jsonOutput), func(t *testing.T) {
			failure := errors.New("output failed")
			cmd := newHerdrCommand(&fakeHerdrClient{})
			cmd.SetOut(sendFailWriter{err: failure})
			cmd.SetContext(t.Context())
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			args := []string{"send", "t7", "--if", "idle"}
			if jsonOutput {
				args = append(args, "--json")
			}
			cmd.SetArgs(append(args, "--", "hello"))
			err := cmd.Execute()
			require.ErrorIs(t, err, failure)
			assert.Contains(t, err.Error(), "delivery succeeded")
			assert.Contains(t, err.Error(), "inspect the terminal before retrying")
		})
	}
}

func TestHerdrInterrupt(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{}
	cmd := newHerdrCommand(f)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"interrupt", "t7", "--timeout", "5", "--json"})
	require.NoError(t, cmd.Execute())
	assert.JSONEq(t, `{"address":"t7","key":"esc","outcome":"still_working"}`, out.String())
	assert.Equal(t, "t7", f.interruptAddress)
	assert.Equal(t, float64(5), f.interruptTimeout)
}

func TestHerdrInterruptText(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{}
	cmd := newHerdrCommand(f)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"interrupt", "t7"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "Core terminal t7: still_working (esc)\n", out.String())
	assert.Equal(t, "t7", f.interruptAddress)
	assert.Equal(t, float64(10), f.interruptTimeout)
}

func TestHerdrInterruptError(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	failure := errors.New("Core unavailable")
	f := &fakeHerdrClient{err: failure}
	cmd := newHerdrCommand(f)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"interrupt", "t7"})
	require.ErrorIs(t, cmd.Execute(), failure)
	assert.Empty(t, out.String())
	assert.Equal(t, "t7", f.interruptAddress)
}

func TestHerdrInterruptOutputFailure(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, jsonOutput := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%t", jsonOutput), func(t *testing.T) {
			failure := errors.New("output failed")
			cmd := newHerdrCommand(&fakeHerdrClient{})
			cmd.SetOut(sendFailWriter{err: failure})
			cmd.SetContext(t.Context())
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			args := []string{"interrupt", "t7"}
			if jsonOutput {
				args = append(args, "--json")
			}
			cmd.SetArgs(args)
			err := cmd.Execute()
			require.ErrorIs(t, err, failure)
			assert.Contains(t, err.Error(), "interrupt completed, but displaying the result failed")
			assert.Contains(t, err.Error(), "inspect the terminal before retrying")
		})
	}
}
