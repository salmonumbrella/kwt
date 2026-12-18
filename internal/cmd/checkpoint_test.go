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
	"os/exec"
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
	"go.kenn.io/kwt/internal/pullrequest"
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
	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	require.NoError(t, reg.AcknowledgeRemoteSource(remoteSource))
	out, diag, err = runInventoryCommand(t, binary, home, remoteSource, "checkpoint", "--json", "save", "--label", "acknowledged")
	require.NoError(t, err, "%s %s", out, diag)
	var acknowledged struct {
		ID    string
		Local bool
	}
	require.NoError(t, json.Unmarshal(out, &acknowledged))
	require.False(t, acknowledged.Local)
	run("drop", acknowledged.ID)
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
	entry, ok := reg.Get(remote.Path)
	require.True(t, ok)
	require.True(t, entry.RemoteOrigin)
}

func TestCheckpointForkCanceledSetupReportsRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup uses POSIX shell")
	}
	source, _ := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved edit\n"), 0600))
	item, err := worktree.SaveCheckpoint(t.Context(), source, t.TempDir(), "saved", nil, true)
	require.NoError(t, err)
	manager := worktree.New(git.NewWithContext(t.Context(), source), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", SetupCommands: []string{"exec sleep 10"}}}})
	dest := filepath.Join(t.TempDir(), "fork")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, err = createCheckpointFork(ctx, manager, source, "canceled-setup", dest, item.Handoff)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, dest)
	require.ErrorContains(t, err, "kwt remove")
	data, err := os.ReadFile(filepath.Join(dest, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "saved edit\n", string(data))
}

func TestCheckpointExpirationFailureReportsRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup uses POSIX shell")
	}
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	require.NoError(t, os.WriteFile(filepath.Join(root, "README.md"), []byte("saved edit\n"), 0600))
	out, diag, err := runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "save", "--label", "failure")
	require.NoError(t, err, "%s %s", out, diag)
	var item struct{ ID string }
	require.NoError(t, json.Unmarshal(out, &item))
	f, err := os.OpenFile(filepath.Join(home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = fmt.Fprintln(f, "\n[[repository_settings]]\nrepository = '**'\nsetup_commands = ['rm -f \"$KWT_HOME/registry.json\"; mkdir \"$KWT_HOME/registry.json\"']")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	dest := filepath.Join(t.TempDir(), "fork")
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "registry-failure", dest, "--checkpoint", item.ID, "--expires", "1d", "--no-launch")
	require.Error(t, err, "%s %s", out, diag)
	require.Contains(t, string(out)+string(diag), dest)
	require.Contains(t, string(out)+string(diag), "kwt remove")
	data, err := os.ReadFile(filepath.Join(dest, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "saved edit\n", string(data))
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
	dest := filepath.Join(t.TempDir(), "fork")
	created, err := createCheckpointFork(t.Context(), manager, source, "overlap", dest, item.Handoff)
	require.ErrorContains(t, err, "conflicts with restored path")
	require.Empty(t, created.Path)
	require.NoDirExists(t, dest)
	require.False(t, tuiTestBranchExists(t, source, "overlap"))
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

func requireNoCheckpointRegistryEntry(t *testing.T, home, path string) {
	t.Helper()
	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	_, ok := reg.Get(path)
	require.False(t, ok)
}

func TestCheckpointForkSubprocessPreflightAndLinkedSource(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX setup command")
	}
	binary, cleanup := buildDaemonTestBinaries(t)
	root, linked := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	f, err := os.OpenFile(filepath.Join(home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString("\n[[repository_settings]]\nrepository = \"**\"\ncopy_files = [\"local-config\"]\nsetup_commands = [\"touch setup-ran\"]\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, os.WriteFile(filepath.Join(root, "local-config"), []byte("config"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(linked, "README.md"), []byte("linked edit\n"), 0600))
	out, diag, err := runInventoryCommand(t, binary, home, linked, "checkpoint", "--json", "save", "--label", "linked")
	require.NoError(t, err, "%s %s", out, diag)
	var saved struct {
		ID, Base, Path string
		Local          bool
	}
	require.NoError(t, json.Unmarshal(out, &saved))
	require.True(t, saved.Local)
	runTUITestGit(t, root, "worktree", "remove", "--force", linked)
	parent := t.TempDir()
	dest := filepath.Join(parent, "fork")
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "linked-fork", dest, "--checkpoint", saved.ID, "--no-launch")
	require.NoError(t, err, "%s %s", out, diag)
	data, err := os.ReadFile(filepath.Join(dest, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "linked edit\n", string(data))
	require.Equal(t, saved.Base, strings.TrimSpace(runTUITestGitOutput(t, dest, "rev-parse", "HEAD")))
	require.FileExists(t, filepath.Join(dest, "local-config"))
	require.FileExists(t, filepath.Join(dest, "setup-ran"))
	for _, kind := range []string{"empty", "nonempty", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(parent, kind)
			if kind == "symlink" {
				require.NoError(t, os.Symlink(filepath.Join(parent, "missing"), path))
			} else {
				require.NoError(t, os.Mkdir(path, 0700))
				if kind == "nonempty" {
					require.NoError(t, os.WriteFile(filepath.Join(path, "keep"), []byte("keep"), 0600))
				}
			}
			out, diag, err := runInventoryCommand(t, binary, home, root, "add", "-b", "existing-"+kind, path, "--checkpoint", saved.ID, "--no-launch")
			require.Error(t, err, "%s %s", out, diag)
			require.False(t, tuiTestBranchExists(t, root, "existing-"+kind))
			requireNoCheckpointRegistryEntry(t, home, path)
			if kind == "symlink" {
				info, e := os.Lstat(path)
				require.NoError(t, e)
				require.NotZero(t, info.Mode()&os.ModeSymlink)
			} else if kind == "nonempty" {
				data, e := os.ReadFile(filepath.Join(path, "keep"))
				require.NoError(t, e)
				require.Equal(t, "keep", string(data))
			}
			require.NoFileExists(t, filepath.Join(path, "setup-ran"))
		})
	}
	// A bad base must fail before a branch or destination is reserved.
	payload, err := os.ReadFile(saved.Path)
	require.NoError(t, err)
	missing := strings.Repeat("a", len(saved.Base))
	payload = bytes.Replace(payload, []byte(saved.Base), []byte(missing), 1)
	sum := sha256.Sum256(payload[:len(payload)-sha256.Size])
	copy(payload[len(payload)-sha256.Size:], sum[:])
	require.NoError(t, os.WriteFile(saved.Path, payload, 0600))
	path := filepath.Join(parent, "missing-base")
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "missing-base", path, "--checkpoint", saved.ID, "--no-launch")
	require.Error(t, err)
	require.Contains(t, string(out)+string(diag), missing)
	require.NoDirExists(t, path)
	require.False(t, tuiTestBranchExists(t, root, "missing-base"))
	requireNoCheckpointRegistryEntry(t, home, path)
	require.NoFileExists(t, filepath.Join(root, ".git", "kwt-worktree-create.path"))
}

func TestCheckpointSubprocessRegistryProvenance(t *testing.T) {
	binary, cleanup := buildDaemonTestBinaries(t)
	root, linked := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	require.NoError(t, os.WriteFile(filepath.Join(linked, "README.md"), []byte("edit\n"), 0600))
	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	trees, err := openSharedWorktrees(t, git.New(root)).List(t.Context(), shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	var generation string
	for _, tree := range trees {
		if tree.Path == linked {
			generation = tree.Generation
		}
	}
	require.NotEmpty(t, generation)
	for _, tc := range []struct{ name, path, generation string }{{"legacy", linked, ""}, {"moved", filepath.Join(t.TempDir(), "old"), generation}} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, reg.Register(&registry.WorktreeEntry{Path: tc.path, Generation: tc.generation}))
			out, diag, err := runInventoryCommand(t, binary, home, linked, "checkpoint", "--json", "save", "--label", tc.name)
			require.NoError(t, err, "%s %s", out, diag)
			var item struct {
				ID    string
				Local bool
			}
			require.NoError(t, json.Unmarshal(out, &item))
			require.False(t, item.Local)
			dest := filepath.Join(t.TempDir(), "fork")
			out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "fork-"+tc.name, dest, "--checkpoint", item.ID, "--no-launch")
			require.NoError(t, err, "%s %s", out, diag)
			require.Contains(t, string(out), "Review")
			require.NoError(t, reg.Unregister(tc.path))
		})
	}
}

func TestCheckpointSubprocessInvalidInputs(t *testing.T) {
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	require.NoError(t, os.WriteFile(filepath.Join(root, "README.md"), []byte("edit\n"), 0600))
	save := func() (string, string) {
		t.Helper()
		out, diag, err := runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "save", "--label", "invalid-test")
		require.NoError(t, err, "%s %s", out, diag)
		var item struct{ ID, Path string }
		require.NoError(t, json.Unmarshal(out, &item))
		return item.ID, item.Path
	}
	dropped, _ := save()
	out, diag, err := runInventoryCommand(t, binary, home, root, "checkpoint", "drop", dropped)
	require.NoError(t, err, "%s %s", out, diag)
	corrupted, path := save()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	data[len(data)-1] ^= 1
	require.NoError(t, os.WriteFile(path, data, 0600))
	foreign, _ := save()
	other, _ := newChangesSubprocessWorktrees(t)
	for _, tc := range []struct{ name, id, directory string }{{"unknown", "unknown", root}, {"dropped", dropped, root}, {"corrupt", corrupted, root}, {"foreign", foreign, other}} {
		t.Run(tc.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "fork")
			out, diag, err := runInventoryCommand(t, binary, home, tc.directory, "add", "-b", "invalid-"+tc.name, dest, "--checkpoint", tc.id, "--no-launch")
			require.Error(t, err, "%s %s", out, diag)
			if tc.name == "foreign" {
				require.Contains(t, string(out)+string(diag), "different project")
			}
			require.NoDirExists(t, dest)
			require.False(t, tuiTestBranchExists(t, tc.directory, "invalid-"+tc.name))
			requireNoCheckpointRegistryEntry(t, home, dest)
			require.NoFileExists(t, filepath.Join(dest, "setup-ran"))
		})
	}
}

func TestCheckpointSubprocessCopyConflicts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink and setup command")
	}
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	require.NoError(t, os.Mkdir(filepath.Join(root, "real"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "real", "file"), []byte("base\n"), 0600))
	require.NoError(t, os.Symlink("real", filepath.Join(root, "alias")))
	runTUITestGit(t, root, "add", ".")
	runTUITestGit(t, root, "commit", "-m", "copy fixture")
	require.NoError(t, os.WriteFile(filepath.Join(root, "real", "file"), []byte("saved\n"), 0600))
	out, diag, err := runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "save", "--label", "copy")
	require.NoError(t, err, "%s %s", out, diag)
	var item struct{ ID string }
	require.NoError(t, json.Unmarshal(out, &item))
	original, err := os.ReadFile(filepath.Join(home, "config.toml"))
	require.NoError(t, err)
	configure := func(pattern string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), append(append([]byte(nil), original...), []byte(fmt.Sprintf("\n[[repository_settings]]\nrepository = \"**\"\ncopy_files = [%q]\nsetup_commands = [\"touch setup-ran\"]\n", pattern))...), 0600))
	}
	dir := t.TempDir()
	dest := filepath.Join(dir, "lexical")
	configure("real/file")
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "copy-conflict", dest, "--checkpoint", item.ID, "--no-launch")
	require.Error(t, err)
	require.Contains(t, string(out)+string(diag), "conflicts with restored path")
	require.NoDirExists(t, dest)
	require.False(t, tuiTestBranchExists(t, root, "copy-conflict"))
	requireNoCheckpointRegistryEntry(t, home, dest)
	configure("alias/file")
	dest = filepath.Join(dir, "resolved")
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "resolved-conflict", dest, "--checkpoint", item.ID, "--no-launch")
	require.Error(t, err)
	require.Contains(t, string(out)+string(diag), "kwt remove -f -b --force-delete-branch")
	require.FileExists(t, filepath.Join(dest, "real", "file"))
	require.NoFileExists(t, filepath.Join(dest, "setup-ran"))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), original, 0600))
	dest = filepath.Join(dir, "retry")
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "copy-conflict", dest, "--checkpoint", item.ID, "--no-launch")
	require.NoError(t, err, "%s %s", out, diag)
}

func TestCheckpointSubprocessPRProtectionAndExpiration(t *testing.T) {
	binary, cleanup := buildDaemonTestBinaries(t)
	root, linked := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	t.Setenv("KWT_HOME", home)
	trees, err := openSharedWorktrees(t, git.New(root)).List(t.Context(), shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	var generation string
	for _, tree := range trees {
		if tree.Path == linked {
			generation = tree.Generation
		}
	}
	require.NotEmpty(t, generation)
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
		records["record"] = pullrequest.Provenance{Workspace: pullrequest.Workspace{Path: linked, Generation: generation}}
		return nil
	}))
	require.NoError(t, os.WriteFile(filepath.Join(linked, "README.md"), []byte("edit\n"), 0600))
	out, diag, err := runInventoryCommand(t, binary, home, linked, "checkpoint", "--json", "save", "--label", "pr")
	require.NoError(t, err, "%s %s", out, diag)
	var item struct {
		ID    string
		Local bool
	}
	require.NoError(t, json.Unmarshal(out, &item))
	require.False(t, item.Local)
	prID := item.ID
	refused := filepath.Join(t.TempDir(), "layout-refused")
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "layout-refused", refused, "--checkpoint", prID, "--layout", "default")
	require.Error(t, err)
	require.Contains(t, string(out)+string(diag), "unreviewed checkpoint")
	require.NoDirExists(t, refused)
	dest := filepath.Join(t.TempDir(), "expires")
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "expiring", dest, "--expires", "1d", "--no-launch")
	require.NoError(t, err, "%s %s", out, diag)
	require.NoError(t, os.WriteFile(filepath.Join(dest, "README.md"), []byte("expiring edit\n"), 0600))
	out, diag, err = runInventoryCommand(t, binary, home, dest, "checkpoint", "--json", "save", "--label", "expires")
	require.NoError(t, err, "%s %s", out, diag)
	require.NoError(t, json.Unmarshal(out, &item))
	require.False(t, item.Local)
	if runtime.GOOS != "windows" {
		f, err := os.OpenFile(filepath.Join(home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteString("\n[[repository_settings]]\nrepository = \"**\"\nsetup_commands = [\"touch setup-ran\"]\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())
		for _, tc := range []struct{ name, id string }{{"pr", prID}, {"expires", item.ID}} {
			fork := filepath.Join(t.TempDir(), "fork")
			out, diag, err := runInventoryCommand(t, binary, home, root, "add", "-b", "unreviewed-"+tc.name, fork, "--checkpoint", tc.id)
			require.NoError(t, err, "%s %s", out, diag)
			require.Contains(t, string(out), "Review")
			require.NoFileExists(t, filepath.Join(fork, "setup-ran"))
		}
	}
}

func TestCheckpointSubprocessInterruptedCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX checkout hook and signals")
	}
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	require.NoError(t, os.WriteFile(filepath.Join(root, "README.md"), []byte("saved\n"), 0600))
	out, diag, err := runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "save", "--label", "interrupt")
	require.NoError(t, err, "%s %s", out, diag)
	var item struct{ ID string }
	require.NoError(t, json.Unmarshal(out, &item))
	f, err := os.OpenFile(filepath.Join(home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString("\n[[repository_settings]]\nrepository = \"**\"\nsetup_commands = [\"touch setup-ran\"]\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	parent := t.TempDir()
	entered, release := filepath.Join(parent, "entered"), filepath.Join(parent, "release")
	hooks := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\ntouch %q\nwhile test ! -e %q; do sleep 0.1; done\n", entered, release)
	require.NoError(t, os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte(script), 0700))
	runTUITestGit(t, root, "config", "core.hooksPath", hooks)
	dest := filepath.Join(parent, "fork")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "add", "-b", "interrupted", dest, "--checkpoint", item.ID, "--no-launch")
	command.Dir = root
	command.Env = append(os.Environ(), "KWT_HOME="+home)
	var output bytes.Buffer
	command.Stdout = &output
	command.Stderr = &output
	require.NoError(t, command.Start())
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0600); _ = command.Process.Kill() })
	require.Eventually(t, func() bool { _, err := os.Stat(entered); return err == nil }, 10*time.Second, 20*time.Millisecond)
	require.NoError(t, command.Process.Signal(os.Interrupt))
	require.NoError(t, os.WriteFile(release, nil, 0600))
	err = command.Wait()
	require.Error(t, err)
	require.Contains(t, output.String(), "kwt remove -f -b --force-delete-branch")
	require.NoFileExists(t, filepath.Join(dest, "setup-ran"))
	out, diag, err = runInventoryCommand(t, binary, home, root, "remove", "-f", "-b", "--force-delete-branch", dest)
	require.NoError(t, err, "%s %s", out, diag)
	runTUITestGit(t, root, "config", "--unset", "core.hooksPath")
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "interrupted", dest, "--checkpoint", item.ID, "--no-launch")
	require.NoError(t, err, "%s %s", out, diag)
}

func TestCheckpointSubprocessPrunedBase(t *testing.T) {
	binary, cleanup := buildDaemonTestBinaries(t)
	root, linked := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	require.NoError(t, os.WriteFile(filepath.Join(linked, "README.md"), []byte("unique base\n"), 0600))
	runTUITestGit(t, linked, "add", "README.md")
	runTUITestGit(t, linked, "commit", "-m", "unique base")
	require.NoError(t, os.WriteFile(filepath.Join(linked, "README.md"), []byte("saved\n"), 0600))
	out, diag, err := runInventoryCommand(t, binary, home, linked, "checkpoint", "--json", "save", "--label", "unreachable")
	require.NoError(t, err, "%s %s", out, diag)
	var item struct{ ID, Base string }
	require.NoError(t, json.Unmarshal(out, &item))
	runTUITestGit(t, root, "worktree", "remove", "--force", linked)
	runTUITestGit(t, root, "branch", "-D", "feature")
	runTUITestGit(t, root, "reflog", "expire", "--expire=now", "--all")
	runTUITestGit(t, root, "gc", "--prune=now")
	dest := filepath.Join(t.TempDir(), "fork")
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "pruned", dest, "--checkpoint", item.ID, "--no-launch")
	require.Error(t, err)
	require.Contains(t, string(out)+string(diag), item.Base)
	require.NoDirExists(t, dest)
	require.False(t, tuiTestBranchExists(t, root, "pruned"))
	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	_, ok := reg.Get(dest)
	require.False(t, ok)
}
