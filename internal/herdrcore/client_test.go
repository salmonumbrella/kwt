package herdrcore

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestConnectHCCloseOversizedReply(t *testing.T) {
	if os.Getenv("KWT_FAKE_HC") == "1" {
		signal.Ignore(syscall.SIGPIPE)
		input := bufio.NewReader(os.Stdin)
		_, _ = input.ReadString('\n')
		fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":1,"result":{"generation":1}}`)
		_, _ = input.ReadString('\n')
		fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":2,"result":{"address":"t7","labels":{"kwt.managed":"true"}}}`)
		_, _ = input.ReadString('\n')
		chunk := strings.Repeat("x", 64*1024)
		for range 512 {
			if _, err := os.Stdout.WriteString(chunk); err != nil {
				if errors.Is(err, syscall.EPIPE) {
					_ = os.WriteFile(os.Getenv("KWT_PIPE_MARKER"), []byte("closed"), 0o600)
				}
				os.Exit(0)
			}
		}
		os.Exit(0)
	}
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a shell executable")
	}
	dir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec " + strconv.Quote(executable) + " -test.run=^TestConnectHCCloseOversizedReply$\n"
	if err := os.WriteFile(filepath.Join(dir, "hc"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("KWT_FAKE_HC", "1")
	marker := filepath.Join(dir, "pipe-closed")
	t.Setenv("KWT_PIPE_MARKER", marker)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	session, err := connectHC(ctx, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	_, err = session.get(ctx, "t7")
	if err != nil {
		_ = session.close()
		t.Fatal(err)
	}
	_, err = session.read(ctx, "t7", 1000000)
	closeErr := session.close()
	if err == nil || !strings.Contains(err.Error(), "token too long") {
		t.Fatalf("oversized reply error = %v, want scanner token too long", err)
	}
	if closeErr != nil {
		t.Fatalf("close hc connect: %v", closeErr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("child did not report a closed output pipe: %v", err)
	}
}

// standaloneClient talks to fake through the same session code hc connect uses.
func standaloneClient(t *testing.T, fake *FakeCore) (*Client, *[]string) {
	var attached []string
	return &Client{
		connect: func(ctx context.Context, _ []string) (*session, error) {
			connection, err := (&net.Dialer{}).DialContext(ctx, "unix", fake.Socket())
			if err != nil {
				return nil, err
			}
			stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
			return newSession(ctx, connection, connection, func() error {
				stop()
				return connection.Close()
			})
		},
		attach: func(_ context.Context, _ []string, address string) error {
			attached = append(attached, address)
			return nil
		},
	}, &attached
}

// await fails the test unless ch delivers within two seconds.
func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("timed out")
		panic("unreachable")
	}
}

func TestWatchListsAgainOnChange(t *testing.T) {
	fake := StartFakeCore(t)
	managed := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}})
	client, _ := standaloneClient(t, fake)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listings := make(chan []Terminal, 4)
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(ctx, false, false, func(terminals []Terminal) error {
			listings <- terminals
			return nil
		})
	}()
	if got := await(t, listings); len(got) != 1 || got[0].Address != managed.Address || got[0].Status != nil {
		t.Fatalf("initial listing: %+v", got)
	}
	fake.Update(managed.Address, func(terminal *Terminal) { terminal.Status = &Status{State: "blocked"} })
	fake.Emit("event", map[string]any{"type": "status", "terminal": managed.Address})
	if got := await(t, listings); got[0].Status == nil || got[0].Status.State != "blocked" {
		t.Fatalf("changed listing: %+v", got)
	}
	fake.Emit("event", map[string]any{"type": "status", "terminal": "work/t7"})
	fake.Emit("event", map[string]any{"type": "size", "terminal": managed.Address})
	fake.Emit("event", map[string]any{"type": "foreground", "terminal": managed.Address})
	fake.Emit("heartbeat", map[string]any{"seq": 2})
	select {
	case got := <-listings:
		t.Fatalf("unexpected listing after ignored notifications: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
	fake.Emit("missed", map[string]any{"seq": 3})
	await(t, listings)
	cancel()
	if err := await(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Watch error = %v, want context canceled", err)
	}
}

func TestWatchCoalescesChanges(t *testing.T) {
	fake := StartFakeCore(t)
	managed := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}})
	client, _ := standaloneClient(t, fake)
	notifications := make(chan struct{}, 64)
	client.onNotification = func() { notifications <- struct{}{} }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listed, release := make(chan int, 4), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		calls := 0
		done <- client.Watch(ctx, false, false, func([]Terminal) error {
			calls++
			listed <- calls
			if calls == 2 {
				<-release
			}
			return nil
		})
	}()
	await(t, listed)
	fake.Emit("event", map[string]any{"terminal": managed.Address})
	await(t, notifications)
	await(t, listed)
	for range 50 {
		fake.Emit("event", map[string]any{"terminal": managed.Address})
	}
	for range 50 {
		await(t, notifications)
	}
	close(release)
	await(t, listed)
	cancel()
	if err := await(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Watch error = %v, want context canceled", err)
	}
	if got := fake.Calls("terminal.list"); got != 3 {
		t.Fatalf("terminal.list calls = %d, want 3", got)
	}
}

func TestWatchEndsWhenCoreGoes(t *testing.T) {
	fake := StartFakeCore(t)
	client, _ := standaloneClient(t, fake)
	listed := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(t.Context(), false, false, func([]Terminal) error {
			listed <- struct{}{}
			return nil
		})
	}()
	await(t, listed)
	fake.Stop()
	if err := await(t, done); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("Watch error = %v, want Core disconnect", err)
	}
}

func TestWatchUnblocksBlockedRelistWhenEventsDisconnect(t *testing.T) {
	fake := StartFakeCore(t)
	managed := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}})
	client, _ := standaloneClient(t, fake)
	secondListStarted := make(chan struct{})
	unblockList := make(chan struct{})
	defer close(unblockList)
	fake.BeforeList(func(call int) {
		if call == 2 {
			close(secondListStarted)
			<-unblockList
		}
	})
	listed := make(chan struct{}, 2)
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(t.Context(), false, false, func([]Terminal) error {
			listed <- struct{}{}
			return nil
		})
	}()
	await(t, listed)
	fake.Emit("event", map[string]any{"type": "status", "terminal": managed.Address})
	await(t, secondListStarted)
	// Drop only the event stream while the second terminal.list is still blocked.
	fake.CloseSubscribers()
	if err := await(t, done); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("Watch error = %v, want event-stream disconnect", err)
	}
}

func TestWatchUnblocksSecondConnectWhenEventsDisconnect(t *testing.T) {
	fake := StartFakeCore(t)
	secondDialStarted := make(chan struct{})
	connects := 0
	client := &Client{
		connect: func(ctx context.Context, _ []string) (*session, error) {
			connects++
			if connects == 2 {
				close(secondDialStarted)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			connection, err := (&net.Dialer{}).DialContext(ctx, "unix", fake.Socket())
			if err != nil {
				return nil, err
			}
			stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
			return newSession(ctx, connection, connection, func() error {
				stop()
				return connection.Close()
			})
		},
	}
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(t.Context(), false, false, func([]Terminal) error { return nil })
	}()
	await(t, secondDialStarted)
	fake.CloseSubscribers()
	if err := await(t, done); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("Watch error = %v, want event-stream disconnect", err)
	}
}

func TestWatchReturnsListErrorWhileEventsStayOpen(t *testing.T) {
	fake := StartFakeCore(t)
	fake.Fail("terminal.list", &RPCError{Message: "list boom", Kind: "internal"})
	connects := 0
	client := &Client{
		connect: func(ctx context.Context, _ []string) (*session, error) {
			connects++
			waitForCancel := connects == 2
			connection, err := (&net.Dialer{}).DialContext(ctx, "unix", fake.Socket())
			if err != nil {
				return nil, err
			}
			stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
			return newSession(ctx, connection, connection, func() error {
				if waitForCancel {
					// Model hc connect blocking Wait until watchCtx cancels it.
					<-ctx.Done()
				}
				stop()
				return connection.Close()
			})
		},
	}
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(t.Context(), false, false, func([]Terminal) error { return nil })
	}()
	if err := await(t, done); err == nil || !strings.Contains(err.Error(), "list boom") {
		t.Fatalf("Watch error = %v, want list boom", err)
	}
}

func TestRunLaunchesCommandThroughCredentialHelper(t *testing.T) {
	fake := StartFakeCore(t)
	client, _ := standaloneClient(t, fake)
	terminal, err := client.Run(t.Context(), RunOptions{Executable: "/opt/kwt", Directory: "/repo with spaces", Identifier: "auth", Context: "build", Command: "npm run dev", ProtectedNames: []string{"CUSTOM_TOKEN"}})
	if err != nil {
		t.Fatal(err)
	}
	stored := fake.Terminals()
	if len(stored) != 1 || stored[0].Address != terminal.Address {
		t.Fatalf("launched %+v, Core holds %+v", terminal, stored)
	}
	want := []string{"/opt/kwt", "herdr", "_run-command", "--strip", "CUSTOM_TOKEN", "--", "npm run dev"}
	if !slices.Equal(stored[0].Argv, want) || stored[0].Directory != "/repo with spaces" {
		t.Fatalf("argv %q cwd %q", stored[0].Argv, stored[0].Directory)
	}
	if stored[0].Identifier() != "auth" || stored[0].Context() != "build" || stored[0].Labels[labelManaged] != "true" {
		t.Fatalf("labels %v", stored[0].Labels)
	}
}

// A standalone terminal labeled as a workspace would block worktree removal
// and could be mistaken for a workspace.
func TestRunRefusesWorkspaceContexts(t *testing.T) {
	fake := StartFakeCore(t)
	client, _ := standaloneClient(t, fake)
	for _, context := range []string{ContextWorkspace, ContextProtectedWorkspace} {
		if _, err := client.Run(t.Context(), RunOptions{Executable: "/opt/kwt", Directory: "/repo", Context: context, Command: "true"}); err == nil {
			t.Fatalf("context %q accepted", context)
		}
	}
	if fake.Calls("terminal.run") != 0 {
		t.Fatal("reserved context reached Core")
	}
}

func TestTerminalUnmarshalsCoreListPayload(t *testing.T) {
	const payload = `{
		"address": "t7",
		"labels": {},
		"argv": [],
		"cwd": "/repo",
		"state": "live",
		"created_ms": 1,
		"screen": "exact",
		"cols": 80,
		"rows": 24,
		"title": "Claude Code",
		"turn": 3,
		"status": {"state": "blocked", "kind": "permission", "msg": "Allow access?", "title": "Permission required"},
		"records": {"kwt": {"state": "working", "app": "claude", "kind": null}}
	}`

	var terminal Terminal
	if err := json.Unmarshal([]byte(payload), &terminal); err != nil {
		t.Fatal(err)
	}
	if terminal.Title != "Claude Code" || terminal.Turn != 3 {
		t.Fatalf("terminal title/turn = %q/%d", terminal.Title, terminal.Turn)
	}
	if terminal.Status == nil {
		t.Fatal("terminal status is nil")
	}
	if got := *terminal.Status; got.State != "blocked" || got.Kind != "permission" || got.Msg != "Allow access?" || got.Title != "Permission required" {
		t.Fatalf("terminal status = %+v", got)
	}
	record, ok := terminal.Records["kwt"]
	if !ok {
		t.Fatal("kwt record missing")
	}
	if record.State != "working" || record.App != "claude" || record.Kind != "" {
		t.Fatalf("kwt record = %+v", record)
	}
}

func TestListReturnsManagedAndUnmanagedTerminals(t *testing.T) {
	fake := StartFakeCore(t)
	managed := map[string]string{labelManaged: "true"}
	live := fake.Add(Terminal{Labels: managed})
	finished := fake.Add(Terminal{Labels: managed, State: "finished"})
	fake.Add(Terminal{Labels: map[string]string{"owner": "someone-else"}})
	fake.Add(Terminal{Address: "work/t7", Labels: managed})
	client, _ := standaloneClient(t, fake)

	current, err := client.List(t.Context(), false, false)
	if err != nil || len(current) != 1 || current[0].Address != live.Address {
		t.Fatalf("live list %+v: %v", current, err)
	}
	all, err := client.List(t.Context(), true, false)
	if err != nil || len(all) != 2 || all[1].Address != finished.Address {
		t.Fatalf("full list %+v: %v", all, err)
	}
	unmanaged, err := client.List(t.Context(), false, true)
	if err != nil || len(unmanaged) != 2 || unmanaged[1].Address != "t3" {
		t.Fatalf("unmanaged list %+v: %v", unmanaged, err)
	}
	if !slices.Equal(fake.ListAllArgs(), []bool{false, true, false}) {
		t.Fatalf("terminal.list all flags = %v, want [false true false]", fake.ListAllArgs())
	}
}

func TestResolveCoreAddresses(t *testing.T) {
	for _, address := range []string{"t7", "t1b", "t25m1", "t9z"} {
		terminals := []Terminal{{Address: "t42", Labels: map[string]string{labelIdentifier: "build-" + address + "0"}}}
		if got, err := Resolve(terminals, address, false); got != nil || err == nil || err.Error() != fmt.Sprintf("no matching Core terminal at %q; use --pattern to search labels and names", address) {
			t.Errorf("stale address %q: %+v, %v", address, got, err)
		}
		terminals = append(terminals, Terminal{Address: address})
		if got, err := Resolve(terminals, address, false); err != nil || got.Address != address {
			t.Errorf("exact address %q: %+v, %v", address, got, err)
		}
	}
	for _, text := range []string{"test", "t007", "t1a", "t2l", "t7-dev"} {
		if got, err := Resolve([]Terminal{{Address: "t42", Name: "my-" + text}}, text, false); err != nil || got.Address != "t42" {
			t.Errorf("ordinary pattern %q: %+v, %v", text, got, err)
		}
	}
}

func TestAttachRefusesProtectedWorkspace(t *testing.T) {
	fake := StartFakeCore(t)
	terminal := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true", labelContext: ContextProtectedWorkspace}})
	client, attached := standaloneClient(t, fake)
	if err := client.Attach(t.Context(), terminal.Address); err == nil || len(*attached) != 0 {
		t.Fatalf("attached to protected workspace: %v %v", err, *attached)
	}
}

func TestAttachRefusesMissingAddress(t *testing.T) {
	fake := StartFakeCore(t)
	client, attached := standaloneClient(t, fake)
	err := client.Attach(t.Context(), "t7")
	if err == nil || !strings.Contains(err.Error(), `no matching Core terminal at "t7"; use --pattern to search labels and names`) || !IsKind(err, "not_found") {
		t.Fatalf("missing address error = %v", err)
	}
	if len(*attached) != 0 || fake.Calls("terminal.get") != 1 {
		t.Fatalf("missing address attached = %v; terminal.get calls = %d", *attached, fake.Calls("terminal.get"))
	}
	for _, tc := range []struct {
		address string
		failure *RPCError
	}{
		{address: "t7", failure: &RPCError{Kind: "unavailable", Message: "unavailable"}},
		{address: "not-an-address", failure: &RPCError{Kind: "not_found", Message: "missing"}},
	} {
		fake.Fail("terminal.get", tc.failure)
		err := client.Attach(t.Context(), tc.address)
		if err == nil || !IsKind(err, tc.failure.Kind) || strings.Contains(err.Error(), "--pattern") || len(*attached) != 0 {
			t.Errorf("attach %q with %s = %v, attached %v", tc.address, tc.failure.Kind, err, *attached)
		}
	}
}

func TestResolveExactAddressWinsAndAmbiguityFails(t *testing.T) {
	terminals := []Terminal{{Address: "t1", Labels: map[string]string{labelIdentifier: "auth"}}, {Address: "t2", Labels: map[string]string{labelIdentifier: "auth-tests"}}}
	got, err := Resolve(terminals, "t1", false)
	if err != nil || got.Address != "t1" {
		t.Fatal(got, err)
	}
	for _, patternOnly := range []bool{false, true} {
		if _, err := Resolve(terminals, "auth", patternOnly); err == nil || err.Error() != "multiple Core terminals match \"auth\"; narrow the pattern or use an exact address from 'kwt herdr list' without --pattern" {
			t.Errorf("ambiguous pattern (patternOnly=%t): %v", patternOnly, err)
		}
	}
	if got, err := Resolve(terminals, "TESTS", false); err != nil || got.Address != "t2" {
		t.Fatalf("case-insensitive match: %v %v", got, err)
	}
	if _, err := Resolve(terminals, "missing", false); err == nil {
		t.Fatal("unmatched pattern resolved")
	}
}

func TestPendingLaunch(t *testing.T) {
	for _, next := range []string{"live", "exited"} {
		t.Run(next, func(t *testing.T) {
			fake := StartFakeCore(t)
			terminal := fake.Add(Terminal{Address: "t7", Labels: map[string]string{labelManaged: "true", labelIdentifier: "build"}})
			client, attached := standaloneClient(t, fake)
			list, err := client.List(t.Context(), false, false)
			if err != nil {
				t.Fatal(err)
			}
			selected, err := Resolve(list, "build", false)
			if err != nil {
				t.Fatal(err)
			}
			fake.Update(terminal.Address, func(t *Terminal) { t.State, t.Reason = "finished", "spawn_pending" })
			for _, action := range []func(context.Context, string) error{client.Attach, client.Kill, client.Remove, func(ctx context.Context, address string) error { _, _, err := client.Stop(ctx, address); return err }, func(ctx context.Context, address string) error { _, err := client.Read(ctx, address, 0); return err }} {
				err := action(t.Context(), selected.Address)
				if err == nil || !strings.Contains(err.Error(), "pending") || !strings.Contains(err.Error(), "hc get t7") || strings.Contains(err.Error(), "finished") {
					t.Errorf("pending launch: %v", err)
				}
			}
			if len(*attached) != 0 || fake.Calls("terminal.kill") != 0 || fake.Calls("terminal.rm") != 0 || fake.Calls("terminal.run") != 0 || fake.Calls("terminal.read") != 0 {
				t.Fatal("acted on pending terminal")
			}
			if next == "live" {
				fake.Update(terminal.Address, func(t *Terminal) { t.State, t.Reason = "live", "" })
				if err := client.Attach(t.Context(), terminal.Address); err != nil || !slices.Equal(*attached, []string{"t7"}) {
					t.Fatalf("live attach: %v %v", err, *attached)
				}
			} else {
				fake.Finish(terminal.Address)
				if err := client.Attach(t.Context(), terminal.Address); err == nil || !strings.Contains(err.Error(), "finished") || len(*attached) != 0 {
					t.Fatalf("finished attach: %v %v", err, *attached)
				}
			}
			if err := client.Kill(t.Context(), terminal.Address); err != nil {
				t.Fatal(err)
			}
			wantStops := 0
			if next == "live" {
				wantStops = 1
			}
			if fake.Calls("terminal.kill") != wantStops || fake.Calls("terminal.rm") != 1 || len(fake.Terminals()) != 0 {
				t.Fatalf("stops %d removals %d", fake.Calls("terminal.kill"), fake.Calls("terminal.rm"))
			}
		})
	}
}

func TestKillLostReply(t *testing.T) {
	for _, action := range []string{"kill", "stop"} {
		t.Run(action, func(t *testing.T) {
			fake := StartFakeCore(t)
			terminal := fake.Add(Terminal{Address: "t7", Labels: map[string]string{labelManaged: "true"}})
			fake.dropKill.Store(true)
			client, _ := standaloneClient(t, fake)
			var err error
			if action == "kill" {
				err = client.Kill(t.Context(), terminal.Address)
			} else {
				_, _, err = client.Stop(t.Context(), terminal.Address)
			}
			if err == nil || !strings.Contains(err.Error(), terminal.Address) || !strings.Contains(err.Error(), "inspect before retrying") || fake.Calls("terminal.kill") != 1 || fake.Calls("terminal.rm") != 0 {
				t.Fatalf("lost stop reply: %v, stops %d removals %d", err, fake.Calls("terminal.kill"), fake.Calls("terminal.rm"))
			}
		})
	}
}

func TestKillNotFound(t *testing.T) {
	for _, method := range []string{"terminal.kill", "terminal.rm"} {
		t.Run(method, func(t *testing.T) {
			fake := StartFakeCore(t)
			terminal := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}})
			fake.Fail(method, &RPCError{Kind: "not_found"})
			client, _ := standaloneClient(t, fake)
			err := client.Kill(t.Context(), terminal.Address)
			if method == "terminal.kill" {
				if !IsKind(err, "not_found") || fake.Calls("terminal.rm") != 0 {
					t.Fatalf("missing stop target: %v", err)
				}
			} else if err != nil || fake.Calls("terminal.rm") != 1 {
				t.Fatalf("automatic removal: %v", err)
			}
		})
	}
}

func TestKillStopsAndRemovesRecords(t *testing.T) {
	fake := StartFakeCore(t)
	managed := map[string]string{labelManaged: "true"}
	live := fake.Add(Terminal{Labels: managed})
	finished := fake.Add(Terminal{Labels: managed, State: "finished"})
	client, _ := standaloneClient(t, fake)
	for _, terminal := range []Terminal{live, finished} {
		if err := client.Kill(t.Context(), terminal.Address); err != nil {
			t.Fatalf("kill %s: %v", terminal.Address, err)
		}
	}
	if left := fake.Terminals(); len(left) != 0 || fake.Calls("terminal.kill") != 1 || fake.Calls("terminal.rm") != 2 {
		t.Fatalf("records %+v kills %d", left, fake.Calls("terminal.kill"))
	}
}

func TestKillRefusesUnmanagedTerminal(t *testing.T) {
	fake := StartFakeCore(t)
	other := fake.Add(Terminal{})
	client, _ := standaloneClient(t, fake)
	if err := client.Kill(t.Context(), other.Address); err == nil {
		t.Fatal("killed a terminal kwt does not manage")
	}
	if fake.Calls("terminal.kill") != 0 || len(fake.Terminals()) != 1 {
		t.Fatal("unmanaged terminal changed")
	}
}

func TestActionsRefuseTerminalThatLostManagement(t *testing.T) {
	for _, action := range []string{"attach", "rename", "kill", "read", "stop", "remove"} {
		t.Run(action, func(t *testing.T) {
			fake := StartFakeCore(t)
			terminal := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}})
			client, attached := standaloneClient(t, fake)
			terminals, err := client.List(t.Context(), false, false)
			if err != nil {
				t.Fatal(err)
			}
			selected, err := Resolve(terminals, terminal.Address, false)
			if err != nil || selected.Address != terminal.Address {
				t.Fatalf("select terminal: %v, %v", selected, err)
			}
			fake.Update(terminal.Address, func(terminal *Terminal) { delete(terminal.Labels, labelManaged) })
			switch action {
			case "attach":
				err = client.Attach(t.Context(), selected.Address)
			case "rename":
				err = client.Rename(t.Context(), selected.Address, "new")
			case "kill":
				err = client.Kill(t.Context(), selected.Address)
			case "read":
				_, err = client.Read(t.Context(), selected.Address, 0)
			case "stop":
				_, _, err = client.Stop(t.Context(), selected.Address)
			case "remove":
				err = client.Remove(t.Context(), selected.Address)
			}
			if err == nil || !strings.Contains(err.Error(), "not a kwt-managed terminal") {
				t.Fatalf("%s error = %v, want unmanaged refusal", action, err)
			}
			if len(*attached) != 0 {
				t.Fatalf("unexpected attaches: %v", *attached)
			}
			for _, method := range []string{"terminal.label", "terminal.kill", "terminal.rm", "terminal.read"} {
				if calls := fake.Calls(method); calls != 0 {
					t.Errorf("%s calls = %d, want 0", method, calls)
				}
			}
		})
	}
}

func TestRenameSetsIdentifierLabel(t *testing.T) {
	fake := StartFakeCore(t)
	managed := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true", labelIdentifier: "build"}})
	client, _ := standaloneClient(t, fake)
	if err := client.Rename(t.Context(), managed.Address, "api"); err != nil {
		t.Fatal(err)
	}
	stored := fake.Terminals()[0]
	if stored.Identifier() != "api" {
		t.Fatalf("labels changed incorrectly: %v", stored.Labels)
	}
	if fake.Calls("terminal.label") != 1 {
		t.Fatalf("terminal.label calls: %d", fake.Calls("terminal.label"))
	}
}

func TestRenameRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		labels  map[string]string
		value   string
		wantErr string
	}{
		{name: "unmanaged", labels: map[string]string{}, value: "api", wantErr: "not a kwt-managed terminal"},
		{name: "workspace", labels: map[string]string{labelManaged: "true", labelContext: ContextWorkspace}, value: "api", wantErr: "workspace terminals cannot be renamed"},
		{name: "protected workspace", labels: map[string]string{labelManaged: "true", labelContext: ContextProtectedWorkspace}, value: "api", wantErr: "workspace terminals cannot be renamed"},
		{name: "blank", labels: map[string]string{labelManaged: "true"}, value: "  ", wantErr: "a non-empty identifier is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := StartFakeCore(t)
			terminal := fake.Add(Terminal{Labels: tc.labels})
			client, _ := standaloneClient(t, fake)
			err := client.Rename(t.Context(), terminal.Address, tc.value)
			if err == nil {
				t.Fatal("Rename succeeded")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Rename error %q does not contain %q", err, tc.wantErr)
			}
			if fake.Calls("terminal.label") != 0 {
				t.Fatalf("rejected rename reached Core: %d calls", fake.Calls("terminal.label"))
			}
		})
	}
}

func TestReadMissingAddressHint(t *testing.T) {
	fake := StartFakeCore(t)
	client, _ := standaloneClient(t, fake)
	for _, method := range []string{"terminal.get", "terminal.read"} {
		t.Run(method, func(t *testing.T) {
			if method == "terminal.read" {
				fake.Add(Terminal{Address: "t7", Labels: map[string]string{labelManaged: "true"}})
				fake.Fail(method, &RPCError{Kind: "not_found", Message: "gone"})
			}
			got, err := client.Read(t.Context(), "t7", 0)
			if got != nil || !IsKind(err, "not_found") || !strings.Contains(err.Error(), "no matching Core terminal") || !strings.Contains(err.Error(), "kwt herdr list --all") || !strings.Contains(err.Error(), "exact address") || strings.Contains(err.Error(), "--pattern") || !strings.Contains(err.Error(), "--auto-cleanup") {
				t.Fatalf("read = %+v, %v", got, err)
			}
		})
	}
}

func TestReadSafetyAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name, address, stored, context, wantErr string
	}{
		{"workspace", "t7", "t7", ContextWorkspace, "workspace terminals cannot be read"},
		{"protected", "t7", "t7", ContextProtectedWorkspace, "workspace terminals cannot be read"},
		{"alias", "t9", "t7", "run", `returned terminal "t7" for "t9"`},
		{"stale", "t7", "t70", "run", "no matching Core terminal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := StartFakeCore(t)
			fake.Add(Terminal{Address: tc.stored, State: "finished", Labels: map[string]string{labelManaged: "true", labelContext: tc.context, labelIdentifier: "build-t70"}})
			if tc.name == "alias" {
				fake.Alias(tc.address, tc.stored)
			}
			client, _ := standaloneClient(t, fake)
			got, err := client.Read(t.Context(), tc.address, 0)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || got != nil || fake.Calls("terminal.read") != 0 {
				t.Fatalf("read = %+v, %v; calls %d", got, err, fake.Calls("terminal.read"))
			}
			if tc.name == "stale" && !IsKind(err, "not_found") {
				t.Fatalf("not_found lost: %v", err)
			}
		})
	}
	fake := StartFakeCore(t)
	fake.Add(Terminal{Address: "t7", State: "live", Labels: map[string]string{labelManaged: "true"}})
	fake.SetRead("t7", Read{Text: "\x1b\rraw", How: "partial", Why: "missing", Complete: false})
	client, _ := standaloneClient(t, fake)
	for _, lines := range []int{0, 80} {
		got, err := client.Read(t.Context(), "t7", lines)
		if err != nil || got.Address != "t7" || got.Text != "\x1b\rraw" || got.How != "partial" || got.Why != "missing" || got.Complete {
			t.Fatalf("read = %+v, %v", got, err)
		}
	}
	if !slices.Equal(fake.ReadLines(), []int{0, 80}) {
		t.Fatalf("lines = %v", fake.ReadLines())
	}
	before := fake.Calls("hello")
	for _, arg := range []struct {
		address string
		lines   int
	}{{"dev", 0}, {"machine/t7", 0}, {"t7", -1}} {
		if got, err := client.Read(t.Context(), arg.address, arg.lines); err == nil || got != nil {
			t.Fatalf("invalid read = %+v, %v", got, err)
		}
	}
	if fake.Calls("hello") != before {
		t.Fatal("invalid input connected to Core")
	}
	fake.Fail("terminal.read", &RPCError{Message: "unavailable", Kind: "unavailable"})
	if got, err := client.Read(t.Context(), "t7", 0); got != nil || !IsKind(err, "unavailable") || !strings.Contains(err.Error(), "read Core terminal t7:") {
		t.Fatalf("read failure = %+v, %v", got, err)
	}
	fake.Fail("terminal.read", nil)
	fake.Update("t7", func(terminal *Terminal) { terminal.State = "finished" })
	fake.SetRead("t7", Read{Text: "failure\n", How: "screen", Complete: true})
	if got, err := client.Read(t.Context(), "t7", 0); err != nil || got == nil || got.Address != "t7" || got.Text != "failure\n" || !got.Complete {
		t.Fatalf("finished read = %+v, %v", got, err)
	}
	fake.dropRead.Store(true)
	if got, err := client.Read(t.Context(), "t7", 0); got != nil || err == nil || !strings.Contains(err.Error(), "terminal.read: connection closed") || fake.Calls("terminal.read") != 5 {
		t.Fatalf("lost reply = %+v, %v", got, err)
	}
}

func TestAttachFinishedReadHint(t *testing.T) {
	for _, tc := range []struct{ context, hint string }{{"run", "kwt herdr read t7"}, {ContextWorkspace, "hc read t7"}, {ContextProtectedWorkspace, "hc read t7"}} {
		t.Run(tc.context, func(t *testing.T) {
			fake := StartFakeCore(t)
			fake.Add(Terminal{Address: "t7", State: "finished", Labels: map[string]string{labelManaged: "true", labelContext: tc.context}})
			client, attached := standaloneClient(t, fake)
			if err := client.Attach(t.Context(), "t7"); err == nil || !strings.Contains(err.Error(), tc.hint) || len(*attached) != 0 {
				t.Fatalf("hint: %v, attached: %v", err, *attached)
			}
		})
	}
}

func TestStrippedEnvironmentRemovesCredentials(t *testing.T) {
	t.Setenv("KWT_GITHUB_TOKEN", "synthetic-builtin")
	t.Setenv("CUSTOM_TOKEN", "synthetic-custom")
	for _, entry := range strippedEnvironment([]string{"CUSTOM_TOKEN"}) {
		name, _, _ := strings.Cut(entry, "=")
		if name == "CUSTOM_TOKEN" || name == "KWT_GITHUB_TOKEN" {
			t.Fatalf("protected variable inherited: %s", name)
		}
	}
}

func TestStopRemoveLifecycle(t *testing.T) {
	fake := StartFakeCore(t)
	terminal := fake.Add(Terminal{Address: "t7", Labels: map[string]string{labelManaged: "true"}})
	client, _ := standaloneClient(t, fake)
	if err := client.Remove(t.Context(), terminal.Address); err == nil || !strings.Contains(err.Error(), "kwt herdr stop t7") {
		t.Fatalf("remove live: %v", err)
	}
	stopped, already, err := client.Stop(t.Context(), terminal.Address)
	if err != nil || already || stopped.State != "finished" || stopped.Reason != "killed" {
		t.Fatalf("stop: %+v, %v, %v", stopped, already, err)
	}
	_, already, err = client.Stop(t.Context(), terminal.Address)
	if err != nil || !already || fake.Calls("terminal.kill") != 1 || fake.Calls("terminal.rm") != 0 {
		t.Fatalf("repeat stop: %v, %v", already, err)
	}
	if err := client.Remove(t.Context(), terminal.Address); err != nil || fake.Calls("terminal.rm") != 1 || len(fake.Terminals()) != 0 {
		t.Fatalf("remove finished: %v", err)
	}
}

func TestStopRemoveGuards(t *testing.T) {
	for _, tc := range []struct {
		name, address, context string
	}{
		{"alias", "dev", ""}, {"remote", "machine/t7", ""},
		{"workspace", "t7", ContextWorkspace}, {"protected", "t7", ContextProtectedWorkspace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := StartFakeCore(t)
			labels := map[string]string{labelContext: tc.context, labelManaged: "true"}
			fake.Add(Terminal{Address: "t7", Labels: labels, State: "live"})
			client, _ := standaloneClient(t, fake)
			if _, _, err := client.Stop(t.Context(), tc.address); err == nil {
				t.Error("stop accepted target")
			}
			fake.Finish("t7")
			if err := client.Remove(t.Context(), tc.address); err == nil {
				t.Error("remove accepted target")
			}
			if fake.Calls("terminal.kill") != 0 || fake.Calls("terminal.rm") != 0 {
				t.Fatal("guard allowed mutation")
			}
			if (tc.name == "alias" || tc.name == "remote") && fake.Calls("hello") != 0 {
				t.Fatal("invalid address connected")
			}
		})
	}
}

func TestStopRemoveErrors(t *testing.T) {
	for _, kind := range []string{"live", "not_found"} {
		t.Run(kind, func(t *testing.T) {
			fake := StartFakeCore(t)
			fake.Add(Terminal{Address: "t7", State: "finished", Labels: map[string]string{labelManaged: "true"}})
			fake.Fail("terminal.rm", &RPCError{Kind: kind})
			client, _ := standaloneClient(t, fake)
			err := client.Remove(t.Context(), "t7")
			if !IsKind(err, kind) || fake.Calls("terminal.rm") != 1 || fake.Calls("terminal.kill") != 0 {
				t.Fatalf("remove: %v", err)
			}
			if kind == "not_found" && !strings.Contains(err.Error(), "kwt herdr list --all") {
				t.Fatal(err)
			}
		})
	}
}

func TestStopInvalidKillReplies(t *testing.T) {
	for _, reply := range []string{"null", "wrong", "malformed"} {
		t.Run(reply, func(t *testing.T) {
			fake := StartFakeCore(t)
			fake.mu.Lock()
			fake.killReply = reply
			fake.mu.Unlock()
			fake.Add(Terminal{Address: "t7", Labels: map[string]string{labelManaged: "true"}})
			client, _ := standaloneClient(t, fake)
			_, _, err := client.Stop(t.Context(), "t7")
			if err == nil || !strings.Contains(err.Error(), "inspect before retrying") || fake.Calls("terminal.kill") != 1 || fake.Calls("terminal.rm") != 0 {
				t.Fatalf("stop: %v", err)
			}
		})
	}
}

func TestStopRemoveCanceled(t *testing.T) {
	fake := StartFakeCore(t)
	client, _ := standaloneClient(t, fake)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := client.Stop(ctx, "t7"); !errors.Is(err, context.Canceled) {
		t.Fatalf("stop: %v", err)
	}
	if err := client.Remove(ctx, "t7"); !errors.Is(err, context.Canceled) {
		t.Fatalf("remove: %v", err)
	}
	if fake.Calls("terminal.kill") != 0 || fake.Calls("terminal.rm") != 0 {
		t.Fatal("canceled mutation")
	}
}

func TestGetManagedExact(t *testing.T) {
	fake := StartFakeCore(t)
	fake.Add(Terminal{Address: "t7", Labels: map[string]string{labelManaged: "true"}})
	fake.Add(Terminal{Address: "t8"})
	client, _ := standaloneClient(t, fake)
	terminal, err := client.Get(t.Context(), "t7")
	if err != nil || terminal.Address != "t7" || fake.Calls("terminal.list") != 0 {
		t.Fatalf("get: %+v %v", terminal, err)
	}
	for _, tc := range []struct{ address, want string }{{"bad", "address"}, {"t9", "no Core terminal"}, {"t8", "not a kwt-managed"}} {
		_, err := client.Get(t.Context(), tc.address)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("get %s: %v", tc.address, err)
		}
	}
	fake.Fail("terminal.get", &RPCError{Kind: "failure", Message: "fixture failure"})
	if _, err := client.Get(t.Context(), "t7"); err == nil || !strings.Contains(err.Error(), "fixture failure") {
		t.Errorf("get failure: %v", err)
	}
}

func TestSendGuardedRPC(t *testing.T) {
	for _, tc := range []struct {
		name, kind, want string
		lost             bool
	}{
		{name: "success"},
		{name: "changed", kind: "status_mismatch", want: "status_mismatch"},
		{name: "lost", lost: true, want: "inspect the terminal before retrying"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := StartFakeCore(t)
			terminal := Terminal{Address: "t7", State: "live", Labels: map[string]string{labelManaged: "true"}, Status: &Status{State: "idle"}, Records: map[string]Status{"child": {State: "idle"}}}
			fake.Add(terminal)
			fake.sendReply = map[string]any{"turn": 4, "status": "idle", "started": nil}
			if tc.kind != "" {
				fake.Fail("terminal.send", &RPCError{Kind: tc.kind, Message: "-secret"})
			}
			fake.dropSend.Store(tc.lost)
			client, _ := standaloneClient(t, fake)
			result, err := client.Send(t.Context(), "t7", "idle", "-secret")
			fake.mu.Lock()
			params := slices.Clone(fake.sendParams)
			fake.mu.Unlock()
			if len(params) != 1 {
				t.Fatalf("send requests: %d", len(params))
			}
			var request map[string]any
			if err := json.Unmarshal(params[0], &request); err != nil {
				t.Fatal(err)
			}
			if request["terminal"] != "t7" || request["if"] != "idle" || request["text"] != "-secret" || request["force"] != nil || len(request) != 3 {
				t.Fatalf("request: %#v", request)
			}
			if tc.want == "" {
				if err != nil || result.Address != "t7" || result.Turn != 4 || result.Status == nil || *result.Status != "idle" || result.Started != nil {
					t.Fatalf("result: %+v, %v", result, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "-secret") {
				t.Fatalf("error: %v", err)
			}
		})
	}
}

func TestSendRejectsUnsafeTargets(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		terminal                   Terminal
		address, expected, message string
	}{
		{"unmanaged", Terminal{State: "live"}, "t7", "idle", "hello"},
		{"workspace", Terminal{State: "live", Labels: map[string]string{labelManaged: "true", labelContext: ContextWorkspace}}, "t7", "idle", "hello"},
		{"protected", Terminal{State: "live", Labels: map[string]string{labelManaged: "true", labelContext: ContextProtectedWorkspace}}, "t7", "idle", "hello"},
		{"pending", Terminal{State: "finished", Reason: "spawn_pending", Labels: map[string]string{labelManaged: "true"}}, "t7", "idle", "hello"},
		{"finished", Terminal{State: "finished", Labels: map[string]string{labelManaged: "true"}}, "t7", "idle", "hello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := StartFakeCore(t)
			tc.terminal.Address = "t7"
			fake.Add(tc.terminal)
			client, _ := standaloneClient(t, fake)
			if _, err := client.Send(t.Context(), tc.address, tc.expected, tc.message); err == nil {
				t.Fatal("expected refusal")
			}
			if fake.Calls("terminal.send") != 0 {
				t.Fatal("sent to unsafe target")
			}
		})
	}
}

func TestSendRejectsGuardBeforeConnecting(t *testing.T) {
	for _, tc := range []struct{ name, address, guard, message string }{
		{"missing guard", "t7", "", "secret"},
		{"done", "t7", "done", "secret"},
		{"working", "t7", "working", "secret"},
		{"remote", "host/t7", "idle", "secret"},
		{"empty message", "t7", "idle", ""},
		{"control", "t7", "idle", "secret\x1b[1m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &Client{connect: func(context.Context, []string) (*session, error) { t.Fatal("connected to Core"); return nil, nil }}
			_, err := client.Send(t.Context(), tc.address, tc.guard, tc.message)
			if err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("error: %v", err)
			}
			if tc.guard == "done" && !strings.Contains(err.Error(), "--if done is not supported") {
				t.Fatalf("error: %v", err)
			}
		})
	}
}

func TestSendRejectsBlockedChild(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  Status
		allowed bool
	}{
		{"blocked", Status{State: "blocked", Kind: "question"}, false},
		{"permission kind", Status{State: "waiting", Kind: "permission"}, false},
		{"waiting question", Status{State: "waiting", Kind: "question"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := StartFakeCore(t)
			fake.Add(Terminal{Address: "t7", State: "live", Labels: map[string]string{labelManaged: "true"}, Status: &Status{State: "idle"}, Records: map[string]Status{"other": {State: "idle"}, "child": tc.status}})
			client, _ := standaloneClient(t, fake)
			_, err := client.Send(t.Context(), "t7", "idle", "hello")
			if tc.allowed {
				if err != nil || fake.Calls("terminal.send") != 1 {
					t.Fatalf("expected delivery, got %v with %d sends", err, fake.Calls("terminal.send"))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "child") || !strings.Contains(err.Error(), "blocked") {
				t.Fatalf("expected clear child refusal, got %v", err)
			}
			if fake.Calls("terminal.send") != 0 {
				t.Fatal("sent despite blocked child")
			}
		})
	}
}

func TestInterruptOutcomesAndDisconnect(t *testing.T) {
	for _, outcome := range []string{"stopped", "exited", "still_working", "unknown", "disconnected"} {
		t.Run(outcome, func(t *testing.T) {
			fake := StartFakeCore(t)
			fake.Add(Terminal{Address: "t7", State: "live", Labels: map[string]string{labelManaged: "true"}})
			fake.interruptReply = map[string]any{"key": "esc", "outcome": outcome}
			fake.dropInterrupt.Store(outcome == "disconnected")
			client, _ := standaloneClient(t, fake)
			result, err := client.Interrupt(t.Context(), "t7", 5)
			if outcome == "disconnected" {
				if result != nil || err == nil || !strings.Contains(err.Error(), "interrupt outcome unknown; inspect the terminal before retrying") {
					t.Fatalf("disconnect: %+v, %v", result, err)
				}
			} else if err != nil || result.Address != "t7" || result.Key != "esc" || result.Outcome != outcome {
				t.Fatalf("result %+v, %v", result, err)
			}
			fake.mu.Lock()
			params := slices.Clone(fake.interruptParams)
			fake.mu.Unlock()
			if len(params) != 1 || string(params[0]) != `{"terminal":"t7","timeout":5}` {
				t.Fatalf("params %s", params)
			}
			if fake.Calls("terminal.kill") != 0 || fake.Calls("terminal.rm") != 0 {
				t.Fatal("interrupt escalated")
			}
		})
	}
}

func TestInterruptReplyValidation(t *testing.T) {
	for _, tc := range []struct {
		name, key, outcome string
		valid              bool
	}{
		{"control c", "ctrl+c", "exited", true},
		{"unknown key", "future_key", "stopped", false},
		{"unknown outcome", "esc", "future_outcome", false},
		{"empty key", "", "stopped", false},
		{"empty outcome", "esc", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := StartFakeCore(t)
			fake.Add(Terminal{Address: "t7", State: "live", Labels: map[string]string{labelManaged: "true"}})
			fake.interruptReply = map[string]any{"key": tc.key, "outcome": tc.outcome}
			client, _ := standaloneClient(t, fake)
			result, err := client.Interrupt(t.Context(), "t7", 5)
			if tc.valid {
				if err != nil || result == nil || result.Key != tc.key || result.Outcome != tc.outcome {
					t.Fatalf("result %+v, %v", result, err)
				}
			} else if result != nil || err == nil || !strings.Contains(err.Error(), "interrupt outcome unknown; inspect the terminal before retrying") {
				t.Fatalf("expected uncertain outcome, got %+v, %v", result, err)
			}
			if fake.Calls("terminal.interrupt") != 1 {
				t.Fatal("expected exactly one interrupt")
			}
		})
	}
}

func TestInterruptRejectsUnsafeTargets(t *testing.T) {
	for _, tc := range []struct {
		name, address string
		terminal      Terminal
	}{
		{"name", "build", Terminal{}}, {"remote", "host/t7", Terminal{}},
		{"unmanaged", "t7", Terminal{Address: "t7", State: "live"}},
		{"workspace", "t7", Terminal{Address: "t7", State: "live", Labels: map[string]string{labelManaged: "true", labelContext: ContextWorkspace}}},
		{"protected", "t7", Terminal{Address: "t7", State: "live", Labels: map[string]string{labelManaged: "true", labelContext: ContextProtectedWorkspace}}},
		{"pending", "t7", Terminal{Address: "t7", State: "finished", Reason: "spawn_pending", Labels: map[string]string{labelManaged: "true"}}},
		{"finished", "t7", Terminal{Address: "t7", State: "finished", Labels: map[string]string{labelManaged: "true"}}},
		{"alias", "t7", Terminal{Address: "t8", State: "live", Labels: map[string]string{labelManaged: "true"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := StartFakeCore(t)
			fake.Add(tc.terminal)
			if tc.name == "alias" {
				fake.Alias("t7", "t8")
			}
			client, _ := standaloneClient(t, fake)
			if _, err := client.Interrupt(t.Context(), tc.address, 5); err == nil {
				t.Fatal("expected refusal")
			} else if tc.name == "pending" && !strings.Contains(err.Error(), "launch pending") {
				t.Fatalf("expected launch pending error, got %v", err)
			}
			if (tc.name == "name" || tc.name == "remote") && fake.Calls("hello") != 0 {
				t.Fatal("invalid address connected")
			}
			if fake.Calls("terminal.interrupt") != 0 || fake.Calls("terminal.kill") != 0 || fake.Calls("terminal.rm") != 0 {
				t.Fatal("unsafe mutation")
			}
		})
	}
}

func TestInterruptErrors(t *testing.T) {
	fake := StartFakeCore(t)
	fake.Add(Terminal{Address: "t7", State: "live", Labels: map[string]string{labelManaged: "true"}})
	client, _ := standaloneClient(t, fake)
	invalidClient := &Client{connect: func(context.Context, []string) (*session, error) {
		t.Fatal("invalid timeout connected")
		return nil, nil
	}}
	for _, timeout := range []float64{-1, math.Inf(1), math.NaN(), 1e300, 9223372032} {
		if _, err := invalidClient.Interrupt(t.Context(), "t7", timeout); err == nil {
			t.Fatalf("accepted timeout %v", timeout)
		}
	}
	if fake.Calls("hello") != 0 {
		t.Fatal("invalid timeout connected")
	}
	fake.Fail("terminal.interrupt", &RPCError{Code: -32601, Message: "method not found"})
	if _, err := client.Interrupt(t.Context(), "t7", 9223372031); err == nil || !strings.Contains(err.Error(), "does not support terminal.interrupt") {
		t.Fatalf("missing method: %v", err)
	}
	fake.Fail("terminal.interrupt", &RPCError{Kind: "not_found", Message: "terminal missing"})
	if _, err := client.Interrupt(t.Context(), "t7", 5); err == nil || !IsKind(err, "not_found") || strings.Contains(err.Error(), "unknown") {
		t.Fatalf("RPC failure: %v", err)
	}
	if fake.Calls("terminal.interrupt") != 2 || fake.Calls("terminal.kill") != 0 || fake.Calls("terminal.rm") != 0 {
		t.Fatal("unexpected mutation")
	}
}
