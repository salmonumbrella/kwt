package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

func TestCheckpointSubprocess(t *testing.T) {
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	runTUITestGit(t, root, "remote", "add", "origin", "https://github.com/acme/widget.git")
	registerDaemonCleanup(t, cleanup, home)
	run := func(args ...string) []byte {
		t.Helper()
		out, diag, err := runInventoryCommand(t, binary, home, root, append([]string{"checkpoint", "--json"}, args...)...)
		require.NoError(t, err, "%s %s", out, diag)
		require.NotContains(t, string(out)+string(diag), "SENSITIVE")
		return out
	}
	write := func(name, data string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(data), 0o644))
	}
	write("binary", "a\x00b")
	write("deleted", "before")
	write("tool", "script")
	write(".gitignore", "ignored\n")
	runTUITestGit(t, root, "add", ".")
	runTUITestGit(t, root, "commit", "-m", "base")
	base := strings.TrimSpace(runTUITestGitOutput(t, root, "rev-parse", "HEAD"))
	write("README.md", "staged\n")
	runTUITestGit(t, root, "add", "README.md")
	write("README.md", "SENSITIVE on disk\n")
	write("binary", "c\x00d")
	require.NoError(t, os.Remove(filepath.Join(root, "deleted")))
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(filepath.Join(root, "tool"), 0o755))
	}
	write("untracked", "SENSITIVE untracked")
	write("ignored", "SENSITIVE ignored")
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, name))
		require.NoError(t, err)
		return b
	}
	index, head := read(".git/index"), read(".git/HEAD")
	saved := run("save", "--label", "../failing-parser")
	var result struct {
		ID, Label, Base, Project string
		Omitted                  int `json:"untracked"`
		Local                    bool
	}
	require.NoError(t, json.Unmarshal(saved, &result))
	require.Len(t, result.ID, 26)
	require.Equal(t, "../failing-parser", result.Label)
	require.Equal(t, base, result.Base)
	require.Equal(t, 1, result.Omitted)
	require.Equal(t, "github.com/acme/widget", result.Project)
	require.True(t, result.Local)
	require.Equal(t, index, read(".git/index"))
	require.Equal(t, head, read(".git/HEAD"))
	require.Equal(t, "SENSITIVE on disk\n", string(read("README.md")))
	require.Equal(t, "c\x00d", string(read("binary")))
	require.NoFileExists(t, filepath.Join(root, "deleted"))
	write("README.md", "later\n")
	destinations := t.TempDir()
	out, diag, err := runInventoryCommand(t, binary, home, root, "add", "-b", "checkpoint-fork", filepath.Join(destinations, "fork"), "--checkpoint", result.ID, "--no-launch")
	require.NoError(t, err, "%s %s", out, diag)
	require.Contains(t, string(out), "1 untracked file(s) were not saved")
	listing := runTUITestGitOutput(t, root, "worktree", "list", "--porcelain")
	var fork string
	for _, record := range strings.Split(listing, "\n\n") {
		if strings.Contains(record, "branch refs/heads/checkpoint-fork") {
			fork = strings.TrimPrefix(strings.Split(record, "\n")[0], "worktree ")
		}
	}
	require.NotEmpty(t, fork)
	forkContent, err := os.ReadFile(filepath.Join(fork, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "SENSITIVE on disk\n", string(forkContent))
	require.Empty(t, runTUITestGitOutput(t, fork, "diff", "--cached", "--name-only"))
	runTUITestGit(t, root, "branch", "remote-source")
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "remote-source", filepath.Join(destinations, "source"), "--no-launch")
	require.NoError(t, err, "%s %s", out, diag)
	listing = runTUITestGitOutput(t, root, "worktree", "list", "--porcelain")
	var remoteSource string
	for _, record := range strings.Split(listing, "\n\n") {
		if strings.Contains(record, "branch refs/heads/remote-source") {
			remoteSource = strings.TrimPrefix(strings.Split(record, "\n")[0], "worktree ")
		}
	}
	require.NotEmpty(t, remoteSource)
	require.NoError(t, os.WriteFile(filepath.Join(remoteSource, "README.md"), []byte("remote edit\n"), 0644))
	out, diag, err = runInventoryCommand(t, binary, home, remoteSource, "checkpoint", "--json", "save", "--label", "remote")
	require.NoError(t, err, "%s %s", out, diag)
	var remoteCheckpoint struct {
		ID    string
		Local bool
	}
	require.NoError(t, json.Unmarshal(out, &remoteCheckpoint))
	require.False(t, remoteCheckpoint.Local)
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "remote-fork", filepath.Join(destinations, "remote-fork"), "--checkpoint", remoteCheckpoint.ID, "--no-launch")
	require.NoError(t, err, "%s %s", out, diag)
	require.Contains(t, string(out), "Review")
	run("drop", remoteCheckpoint.ID)
	var shown map[string]any
	require.NoError(t, json.Unmarshal(run("show", result.ID), &shown))
	require.Equal(t, "ok", shown["check"])
	outside := t.TempDir()
	out, diag, err = runInventoryCommand(t, binary, home, outside, "checkpoint", "--json", "show", result.ID)
	require.NoError(t, err, "%s %s", out, diag)
	var outsideShown map[string]any
	require.NoError(t, json.Unmarshal(out, &outsideShown))
	require.Equal(t, result.ID, outsideShown["id"])
	require.Contains(t, outsideShown["check"], "failed to get repository root")
	second := run("save", "--label", "../failing-parser")
	var list []json.RawMessage
	require.NoError(t, json.Unmarshal(run("list"), &list))
	require.Len(t, list, 2)
	run("drop", result.ID)
	var secondItem, listedItem map[string]any
	require.NoError(t, json.Unmarshal(second, &secondItem))
	require.NoError(t, json.Unmarshal(run("list"), &list))
	require.NoError(t, json.Unmarshal(list[0], &listedItem))
	require.NotEmpty(t, secondItem["note"])
	delete(secondItem, "note")
	require.Equal(t, secondItem, listedItem)
	out, _, err = runInventoryCommand(t, binary, home, root, "checkpoint", "show", result.ID)
	require.Error(t, err)
	require.Empty(t, out)
	out, diag, err = runInventoryCommand(t, binary, home, root, "checkpoint", "save", "--label", "text")
	require.NoError(t, err, "%s %s", out, diag)
	require.Contains(t, string(out), "Staged and unstaged edits are saved together as unstaged edits. Keep the file private.")
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(home, "checkpoints"))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0700), info.Mode().Perm())
	}
	runTUITestGit(t, root, "remote", "remove", "origin")
	var local struct{ ID, Project string }
	require.NoError(t, json.Unmarshal(run("save", "--label", "local"), &local))
	require.True(t, strings.HasPrefix(local.Project, "local/"))
	var localShown map[string]any
	require.NoError(t, json.Unmarshal(run("show", local.ID), &localShown))
	require.Equal(t, "ok", localShown["check"])
}

func TestCheckpointMaterialize(t *testing.T) {
	source, _ := handoffFixture(t)
	write := func(name, value string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(source, name), []byte(value), 0644))
	}
	write("binary", "old\x00")
	write("deleted", "old")
	write("tool", "script\n")
	runTUITestGit(t, source, "add", ".")
	runTUITestGit(t, source, "commit", "-m", "fixture")
	write("README.md", "staged\n")
	runTUITestGit(t, source, "add", "README.md")
	write("README.md", "saved\n")
	write("binary", "saved\x00")
	require.NoError(t, os.Remove(filepath.Join(source, "deleted")))
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(filepath.Join(source, "tool"), 0755))
	}
	dir := t.TempDir()
	item, err := worktree.SaveCheckpoint(t.Context(), source, dir, "snapshot", nil)
	require.NoError(t, err)
	write("README.md", "later\n")
	bundle, err := worktree.ReadHandoff(t.Context(), source, item.Path)
	require.NoError(t, err)
	cfg, err := config.Load()
	require.NoError(t, err)
	dest, err := materializeHandoff(t.Context(), source, "checkpoint-agent", bundle, cfg)
	require.NoError(t, err)
	for name, want := range map[string]string{"README.md": "saved\n", "binary": "saved\x00"} {
		b, err := os.ReadFile(filepath.Join(dest, name))
		require.NoError(t, err)
		require.Equal(t, want, string(b))
	}
	require.NoFileExists(t, filepath.Join(dest, "deleted"))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dest, "tool"))
		require.NoError(t, err)
		require.NotZero(t, info.Mode()&0111)
	}
	require.Empty(t, runTUITestGitOutput(t, dest, "diff", "--cached", "--name-only"))
}

func TestCheckpointGenerationChange(t *testing.T) {
	source, _ := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("edited"), 0644))
	old := newCheckpointInspector
	defer func() { newCheckpointInspector = old }()
	calls := 0
	newCheckpointInspector = func(*cobra.Command) kwt.Inspector {
		return changesInspectorFunc(func(_ context.Context, request kwt.InspectionRequest) (kwt.InspectionResult, error) {
			calls++
			if calls == 2 {
				require.Equal(t, changesTestGeneration, request.ExpectedGeneration)
				return kwt.InspectionResult{}, errors.New("generation changed")
			}
			return kwt.InspectionResult{Worktree: kwt.WorktreeIdentity{Generation: changesTestGeneration}}, nil
		})
	}
	cmd := newCheckpointCommand()
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"save", "--label", "draft"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := cmd.Execute()
	require.ErrorContains(t, err, "generation changed")
	require.Equal(t, 2, calls)
}

func TestCheckpointTextShowsProject(t *testing.T) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	printCheckpoint(cmd, worktree.Checkpoint{ID: "one", Handoff: &worktree.Handoff{Label: "same", Project: "github.com/a/one"}})
	printCheckpoint(cmd, worktree.Checkpoint{ID: "two", Handoff: &worktree.Handoff{Label: "same", Project: "github.com/a/two"}})
	require.Contains(t, out.String(), "github.com/a/one")
	require.Contains(t, out.String(), "github.com/a/two")
}

func TestCheckpointMissingBaseDryRun(t *testing.T) {
	source, file := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("edited"), 0644))
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	base := strings.TrimSpace(runTUITestGitOutput(t, source, "rev-parse", "HEAD"))
	missing := strings.Repeat("a", len(base))
	data = bytes.Replace(data, []byte(base), []byte(missing), 1)
	sum := sha256.Sum256(data[:len(data)-sha256.Size])
	copy(data[len(data)-sha256.Size:], sum[:])
	require.NoError(t, os.WriteFile(file, data, 0600))
	_, err = handoffCLI(t, "import", "--dry-run", file)
	require.ErrorContains(t, err, missing)
}

func TestCheckpointInspectionFiltersEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	write := func(name, data string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(data), 0644))
	}
	write("leak.txt", "original\n")
	write("filtered.txt", "content\n")
	write(".gitattributes", "filtered.txt filter=sideeffect\n")
	runTUITestGit(t, root, "add", ".")
	runTUITestGit(t, root, "commit", "-m", "filter fixture")
	runTUITestGit(t, root, "config", "filter.sideeffect.clean", `sh -c 'cat; if test -n "$XDG_ACCESS_TOKEN"; then printf "%s" "$XDG_ACCESS_TOKEN" > leak.txt; fi'`)
	t.Setenv("XDG_ACCESS_TOKEN", "fixture-secret")
	dirty := func() {
		t.Helper()
		when := time.Now().Add(2 * time.Hour)
		require.NoError(t, os.Chtimes(filepath.Join(root, "filtered.txt"), when, when))
	}
	dirty()
	out, diag, err := runInventoryCommand(t, binary, home, root, "changes")
	require.NoError(t, err, "%s %s", out, diag)
	contents, err := os.ReadFile(filepath.Join(root, "leak.txt"))
	require.NoError(t, err)
	require.Equal(t, "fixture-secret", string(contents))
	write("leak.txt", "original\n")
	write("README.md", "edited\n")
	dirty()
	out, diag, err = runInventoryCommand(t, binary, home, root, "checkpoint", "save", "--label", "safe", "--json")
	require.NoError(t, err, "%s %s", out, diag)
	contents, err = os.ReadFile(filepath.Join(root, "leak.txt"))
	require.NoError(t, err)
	require.Equal(t, "original\n", string(contents))
	var item struct {
		Path string `json:"path"`
	}
	require.NoError(t, json.Unmarshal(out, &item))
	data, err := os.ReadFile(item.Path)
	require.NoError(t, err)
	require.NotContains(t, string(data), "fixture-secret")
}

func TestCheckpointForkPreservesCreationIdentityFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX checkout hook")
	}
	source, _ := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0600))
	dir := t.TempDir()
	item, err := worktree.SaveCheckpoint(t.Context(), source, dir, "saved", nil, true)
	require.NoError(t, err)
	require.NoError(t, item.Handoff.Check(t.Context(), source))
	hooks := t.TempDir()
	runTUITestGit(t, source, "config", "core.hooksPath", hooks)
	require.NoError(t, os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte("#!/bin/sh\nmkdir \"$(git rev-parse --git-dir)/kwt-generation\"\necho keep > foreign\n"), 0755))
	cfg, err := config.Load()
	require.NoError(t, err)
	manager := worktree.New(git.NewWithContext(t.Context(), source), cfg)
	dest := filepath.Join(t.TempDir(), "fork")
	created, err := createCheckpointFork(t.Context(), manager, source, "identity-fails", dest, item.Handoff)
	require.Error(t, err)
	require.Equal(t, dest, created.Path)
	require.ErrorContains(t, err, "kwt remove -f -b --force-delete-branch")
	require.FileExists(t, filepath.Join(dest, "foreign"))
}

func TestCheckpointForkSetupDependsOnOrigin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX setup command")
	}
	source, _ := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(source, "local-config"), []byte("config"), 0600))
	item, err := worktree.SaveCheckpoint(t.Context(), source, t.TempDir(), "saved", nil, true)
	require.NoError(t, err)
	require.NoError(t, item.Handoff.Check(t.Context(), source))
	cfg, err := config.Load()
	require.NoError(t, err)
	cfg.RepositorySettings = []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"local-config"}, SetupCommands: []string{"touch setup-ran"}, SetupUnreviewedCheckouts: true}}
	manager := worktree.New(git.NewWithContext(t.Context(), source), cfg)
	local, err := createCheckpointFork(t.Context(), manager, source, "local-fork", filepath.Join(t.TempDir(), "local"), item.Handoff)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(local.Path, "local-config"))
	require.FileExists(t, filepath.Join(local.Path, "setup-ran"))
	item.Local = false
	remote, err := createCheckpointFork(t.Context(), manager, source, "unreviewed-fork", filepath.Join(t.TempDir(), "remote"), item.Handoff)
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(remote.Path, "local-config"))
	require.NoFileExists(t, filepath.Join(remote.Path, "setup-ran"))
	reg, err := registry.New()
	require.NoError(t, err)
	require.True(t, reg.IsUnreviewedRemoteSource(remote.Path))
	require.True(t, reg.HasRemoteOrigin(remote.Path))
}

func TestCheckpointForkAfterDropIsIndependent(t *testing.T) {
	source, _ := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0600))
	dir := t.TempDir()
	saved, err := worktree.SaveCheckpoint(t.Context(), source, dir, "saved", nil, true)
	require.NoError(t, err)
	opened, err := worktree.OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	require.NoError(t, opened.Handoff.Check(t.Context(), source))
	require.NoError(t, worktree.DropCheckpoint(dir, saved.ID))
	cfg, err := config.Load()
	require.NoError(t, err)
	manager := worktree.New(git.NewWithContext(t.Context(), source), cfg)
	root := t.TempDir()
	type outcome struct {
		path string
		err  error
	}
	results := make(chan outcome, 2)
	for _, branch := range []string{"first-fork", "second-fork"} {
		go func() {
			created, err := createCheckpointFork(t.Context(), manager, source, branch, filepath.Join(root, branch), opened.Handoff)
			results <- outcome{created.Path, err}
		}()
	}
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.NoError(t, os.WriteFile(filepath.Join(first.path, "README.md"), []byte("changed\n"), 0600))
	content, err := os.ReadFile(filepath.Join(second.path, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "saved\n", string(content))
}

func TestCheckpointConcurrentSameBranchKeepsWinner(t *testing.T) {
	source, _ := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0600))
	item, err := worktree.SaveCheckpoint(t.Context(), source, t.TempDir(), "saved", nil, true)
	require.NoError(t, err)
	require.NoError(t, item.Handoff.Check(t.Context(), source))
	cfg, err := config.Load()
	require.NoError(t, err)
	manager := worktree.New(git.NewWithContext(t.Context(), source), cfg)
	dest := filepath.Join(t.TempDir(), "fork")
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := createCheckpointFork(t.Context(), manager, source, "same-fork", dest, item.Handoff)
			results <- err
		}()
	}
	first, second := <-results, <-results
	require.True(t, (first == nil) != (second == nil), "errors: %v, %v", first, second)
	content, err := os.ReadFile(filepath.Join(dest, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "saved\n", string(content))
	require.True(t, tuiTestBranchExists(t, source, "same-fork"))
}

func TestCheckpointForkChecksRestoredPathsWithoutPriorCheck(t *testing.T) {
	source, _ := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0600))
	item, err := worktree.SaveCheckpoint(t.Context(), source, t.TempDir(), "saved", nil, true)
	require.NoError(t, err)
	cfg, err := config.Load()
	require.NoError(t, err)
	cfg.RepositorySettings = []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"README.md"}}}
	manager := worktree.New(git.NewWithContext(t.Context(), source), cfg)
	created, err := createCheckpointFork(t.Context(), manager, source, "overlap", filepath.Join(t.TempDir(), "fork"), item.Handoff)
	require.ErrorContains(t, err, "conflicts with restored path")
	data, readErr := os.ReadFile(filepath.Join(created.Path, "README.md"))
	require.NoError(t, readErr)
	require.Equal(t, "saved\n", string(data))
}

func TestCheckpointReservationReentrantHookDoesNotWait(t *testing.T) {
	t.Setenv("KWT_CREATION_HOOK", "1")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err := retryCheckpointReservation(ctx, func() error { return shared.ErrCreationInProgress })
	require.ErrorIs(t, err, shared.ErrCreationInProgress)
}

func TestHandoffFromCreationHookFailsBeforeProjectClaim(t *testing.T) {
	t.Setenv("KWT_CREATION_HOOK", "1")
	_, err := materializeHandoff(t.Context(), "/missing", "fork", &worktree.Handoff{}, &models.Config{})
	require.ErrorIs(t, err, shared.ErrCreationInProgress)
}

func TestCheckpointFromCreationHookFailsBeforeProjectClaim(t *testing.T) {
	t.Setenv("KWT_CREATION_HOOK", "1")
	old := addCheckpoint
	addCheckpoint = "checkpoint-id"
	t.Cleanup(func() { addCheckpoint = old })
	require.ErrorIs(t, runAdd(addCmd, nil), shared.ErrCreationInProgress)
}

func TestCheckpointReservationWaitHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	attempts := 0
	err := retryCheckpointReservation(ctx, func() error {
		attempts++
		cancel()
		return shared.ErrCreationInProgress
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, attempts)
}

func TestCheckpointForkConcurrentProcessesWithReentrantSlowHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX checkout hook")
	}
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	runTUITestGit(t, root, "remote", "add", "origin", "https://github.com/acme/widget.git")
	require.NoError(t, os.WriteFile(filepath.Join(root, "README.md"), []byte("checkpoint edit\n"), 0644))
	out, diag, err := runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "save", "--label", "race")
	require.NoError(t, err, "%s %s", out, diag)
	var saved struct{ ID string }
	require.NoError(t, json.Unmarshal(out, &saved))
	dest := t.TempDir()
	hooks := t.TempDir()
	entered, nested := filepath.Join(dest, "entered"), filepath.Join(dest, "nested-result")
	script := fmt.Sprintf("#!/bin/sh\nif mkdir %q 2>/dev/null; then\n (cd %q; unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE; %q add -b nested %q --checkpoint %q --no-launch >%q 2>&1; echo $? >>%q)\n sleep 6\nfi\n", entered, root, binary, filepath.Join(dest, "nested"), saved.ID, nested, nested)
	require.NoError(t, os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte(script), 0700))
	runTUITestGit(t, root, "config", "core.hooksPath", hooks)
	type result struct {
		out, diag []byte
		err       error
	}
	first := make(chan result, 1)
	go func() {
		o, d, e := runInventoryCommand(t, binary, home, root, "add", "-b", "first", filepath.Join(dest, "first"), "--checkpoint", saved.ID, "--no-launch")
		first <- result{o, d, e}
	}()
	require.Eventually(t, func() bool { _, e := os.Stat(entered); return e == nil }, 10*time.Second, 20*time.Millisecond)
	secondOut, secondDiag, secondErr := runInventoryCommand(t, binary, home, root, "add", "-b", "second", filepath.Join(dest, "second"), "--checkpoint", saved.ID, "--no-launch")
	firstResult := <-first
	require.NoError(t, firstResult.err, "%s %s", firstResult.out, firstResult.diag)
	require.NoError(t, secondErr, "%s %s", secondOut, secondDiag)
	message, err := os.ReadFile(nested)
	require.NoError(t, err)
	require.Contains(t, string(message), "worktree creation in progress")
	for _, branch := range []string{"first", "second"} {
		data, err := os.ReadFile(filepath.Join(dest, branch, "README.md"))
		require.NoError(t, err)
		require.Equal(t, "checkpoint edit\n", string(data))
	}
	results := make(chan result, 2)
	for _, path := range []string{"same-one", "same-two"} {
		go func() {
			o, d, e := runInventoryCommand(t, binary, home, root, "add", "-b", "same-branch", filepath.Join(dest, path), "--checkpoint", saved.ID, "--no-launch")
			results <- result{o, d, e}
		}()
	}
	a, b := <-results, <-results
	require.NotEqual(t, a.err == nil, b.err == nil, "first: %s %s; second: %s %s", a.out, a.diag, b.out, b.diag)
}
