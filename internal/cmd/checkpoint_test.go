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
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/git"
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
	}
	require.NoError(t, json.Unmarshal(saved, &result))
	require.Len(t, result.ID, 26)
	require.Equal(t, "../failing-parser", result.Label)
	require.Equal(t, base, result.Base)
	require.Equal(t, 1, result.Omitted)
	require.Equal(t, "github.com/acme/widget", result.Project)
	require.Equal(t, index, read(".git/index"))
	require.Equal(t, head, read(".git/HEAD"))
	require.Equal(t, "SENSITIVE on disk\n", string(read("README.md")))
	require.Equal(t, "c\x00d", string(read("binary")))
	require.NoFileExists(t, filepath.Join(root, "deleted"))
	write("README.md", "later\n")
	var shown map[string]any
	require.NoError(t, json.Unmarshal(run("show", result.ID), &shown))
	require.Equal(t, "ok", shown["check"])
	require.Equal(t, "local", shown["origin"])
	outside := t.TempDir()
	out, diag, err := runInventoryCommand(t, binary, home, outside, "checkpoint", "--json", "show", result.ID)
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
	delete(secondItem, "origin")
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

func TestCheckpointForkPreservesCapturedEdits(t *testing.T) {
	source, _ := handoffFixture(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0644))
	item, err := worktree.SaveCheckpoint(t.Context(), source, dir, "snapshot", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), source)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("later\n"), 0644))
	cfg := &models.Config{Worktree: models.WorktreeConfig{BaseDir: t.TempDir(), AutoMkdir: true}}
	manager := worktree.New(git.NewWithContext(t.Context(), source), cfg)
	for _, branch := range []string{"fork-one", "fork-two"} {
		target := filepath.Join(t.TempDir(), branch)
		result, err := forkCheckpoint(t.Context(), manager, source, branch, target, item.Handoff, false, expected)
		require.NoError(t, err)
		data, err := os.ReadFile(filepath.Join(result.Path, "README.md"))
		require.NoError(t, err)
		require.Equal(t, "saved\n", string(data))
		require.Empty(t, runTUITestGitOutput(t, result.Path, "diff", "--cached", "--name-only"))
	}
}

func TestCheckpointForkPreservesIndexAndAddedFile(t *testing.T) {
	source, _ := handoffFixture(t)
	file := filepath.Join(source, "README.md")
	added := "ignored[one].txt"
	require.NoError(t, os.WriteFile(filepath.Join(source, ".gitignore"), []byte("ignored*\n"), 0644))
	runTUITestGit(t, source, "add", ".gitignore")
	runTUITestGit(t, source, "commit", "-m", "ignore fixture")
	require.NoError(t, os.WriteFile(file, []byte("saved tracked edit\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(source, added), []byte("saved added file\n"), 0644))
	runTUITestGit(t, source, "--literal-pathspecs", "add", "-f", "--", added)
	require.NoError(t, os.WriteFile(filepath.Join(source, "omitted.txt"), []byte("not saved\n"), 0644))
	item, err := worktree.SaveCheckpoint(t.Context(), source, t.TempDir(), "snapshot", nil)
	require.NoError(t, err)
	require.Equal(t, 1, item.Untracked)
	expected, err := item.CheckFork(t.Context(), source)
	require.NoError(t, err)
	baseBlob := runTUITestGitOutput(t, source, "rev-parse", "HEAD:README.md")
	manager := worktree.New(git.NewWithContext(t.Context(), source), &models.Config{})
	dst := filepath.Join(t.TempDir(), "fork")
	created, err := forkCheckpoint(t.Context(), manager, source, "git-version-fork", dst, item.Handoff, false, expected)
	require.NoError(t, err)
	require.Equal(t, baseBlob, runTUITestGitOutput(t, created.Path, "rev-parse", ":README.md"))
	require.Empty(t, runTUITestGitOutput(t, created.Path, "diff", "--cached", "--name-only"))
	data, err := os.ReadFile(filepath.Join(created.Path, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "saved tracked edit\n", string(data))
	data, err = os.ReadFile(filepath.Join(created.Path, added))
	require.NoError(t, err)
	require.Equal(t, "saved added file\n", string(data))
	require.Contains(t, runTUITestGitOutput(t, created.Path, "--literal-pathspecs", "diff", "--name-only", "--", added), added)
	require.NoFileExists(t, filepath.Join(created.Path, "omitted.txt"))
}

func TestCheckpointForkCLI(t *testing.T) {
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	require.NoError(t, os.WriteFile(filepath.Join(root, "README.md"), []byte("captured\n"), 0644))
	out, diag, err := runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "save", "--label", "repro")
	require.NoError(t, err, "%s %s", out, diag)
	var saved struct{ ID string }
	require.NoError(t, json.Unmarshal(out, &saved))
	require.NoError(t, os.WriteFile(filepath.Join(root, "README.md"), []byte("later\n"), 0644))
	dst := filepath.Join(t.TempDir(), "fork")
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "--checkpoint", saved.ID, "--no-launch", "fork-cli", dst)
	require.NoError(t, err, "%s %s", out, diag)
	data, err := os.ReadFile(filepath.Join(dst, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "captured\n", string(data))
	require.Empty(t, runTUITestGitOutput(t, dst, "diff", "--cached", "--name-only"))
}

func TestCheckpointForkCLIReportsOmittedUntrackedFiles(t *testing.T) {
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	require.NoError(t, os.WriteFile(filepath.Join(root, "README.md"), []byte("captured\n"), 0644))
	for _, name := range []string{"new-one", "new-two"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("untracked\n"), 0644))
	}
	out, diag, err := runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "save", "--label", "repro")
	require.NoError(t, err, "%s %s", out, diag)
	var saved struct {
		ID        string
		Untracked int `json:"untracked"`
	}
	require.NoError(t, json.Unmarshal(out, &saved))
	require.Equal(t, 2, saved.Untracked)
	dst := filepath.Join(t.TempDir(), "fork")
	out, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "--checkpoint", saved.ID, "--no-launch", "fork-omitted", dst)
	require.NoError(t, err, "%s %s", out, diag)
	data, err := os.ReadFile(filepath.Join(dst, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "captured\n", string(data))
	require.Empty(t, runTUITestGitOutput(t, dst, "diff", "--cached", "--name-only"))
	for _, name := range []string{"new-one", "new-two"} {
		require.FileExists(t, filepath.Join(root, name))
		require.NoFileExists(t, filepath.Join(dst, name))
	}
	if !strings.Contains(string(out), "Restored unstaged tracked edits") {
		t.Errorf("fork output does not identify restored edits as tracked: %s", out)
	}
	if !strings.Contains(string(out), "2 untracked file(s) were not saved") {
		t.Errorf("fork output does not report omitted untracked files: %s", out)
	}
}

func TestCheckpointForkKeepsEditsWhenSetupFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	source, _ := handoffFixture(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0644))
	item, err := worktree.SaveCheckpoint(t.Context(), source, dir, "snapshot", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), source)
	require.NoError(t, err)
	dst := filepath.Join(t.TempDir(), "fork")
	cfg := &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", SetupCommands: []string{"echo fixture > SETUP; exit 1"}}}}
	manager := worktree.New(git.NewWithContext(t.Context(), source), cfg)
	_, err = forkCheckpoint(t.Context(), manager, source, "kept", dst, item.Handoff, true, expected)
	require.Error(t, err)
	require.Contains(t, err.Error(), dst)
	require.Contains(t, err.Error(), "kwt remove --if-generation")
	require.NotContains(t, err.Error(), "--force-delete-branch")
	data, readErr := os.ReadFile(filepath.Join(dst, "README.md"))
	require.NoError(t, readErr)
	require.Equal(t, "saved\n", string(data))
	require.FileExists(t, filepath.Join(dst, "SETUP"))
}

func TestCheckpointForkCopyConflictAndUnreviewedSetup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	source, _ := handoffFixture(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0644))
	item, err := worktree.SaveCheckpoint(t.Context(), source, dir, "snapshot", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), source)
	require.NoError(t, err)
	cfg := &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"README.md"}, SetupUnreviewedCheckouts: true, SetupCommands: []string{"touch SETUP"}}}}
	manager := worktree.New(git.NewWithContext(t.Context(), source), cfg)
	dst := filepath.Join(t.TempDir(), "blocked")
	_, err = forkCheckpoint(t.Context(), manager, source, "blocked", dst, item.Handoff, true, expected)
	require.ErrorContains(t, err, "copy_files")
	require.NoDirExists(t, dst)
	dst = filepath.Join(t.TempDir(), "unreviewed")
	_, err = forkCheckpoint(t.Context(), manager, source, "unreviewed", dst, item.Handoff, false, expected)
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(dst, "SETUP"))
	data, err := os.ReadFile(filepath.Join(dst, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "saved\n", string(data))
}

func TestCheckpointForkCLIRefusesReplacementBeforeCreation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh hooks")
	}
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	require.NoError(t, os.WriteFile(filepath.Join(root, "node"), []byte("base\n"), 0644))
	runTUITestGit(t, root, "add", "node")
	runTUITestGit(t, root, "commit", "-m", "node file")
	runTUITestGit(t, root, "rm", "node")
	require.NoError(t, os.Mkdir(filepath.Join(root, "node"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "node", "child"), []byte("replacement\n"), 0644))
	runTUITestGit(t, root, "add", "node/child")
	out, diag, err := runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "save", "--label", "replace")
	require.NoError(t, err, "%s %s", out, diag)
	var saved struct{ ID string }
	require.NoError(t, json.Unmarshal(out, &saved))
	marker := filepath.Join(t.TempDir(), "created")
	hook := "#!/bin/sh\ntouch '" + marker + "'\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "hooks", "post-checkout"), []byte(hook), 0755))
	dst := filepath.Join(t.TempDir(), "fork")
	_, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "--checkpoint", saved.ID, "--no-launch", "fork-replace", dst)
	require.Error(t, err)
	require.Contains(t, string(diag), "handoff cannot restore file/directory replacements as unstaged edits")
	require.NoDirExists(t, dst)
	require.NoFileExists(t, marker)
	require.Empty(t, runTUITestGitOutput(t, root, "branch", "--list", "fork-replace"))
}

func TestCheckpointForkCLIRejectsEmptyID(t *testing.T) {
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	dst := filepath.Join(t.TempDir(), "fork")
	_, diag, err := runInventoryCommand(t, binary, home, root, "add", "-b", "--checkpoint=", "--no-launch", "empty", dst)
	require.Error(t, err)
	require.Contains(t, string(diag), "non-empty ID")
	require.NoDirExists(t, dst)
}

func TestCheckpointForkConcurrentBranches(t *testing.T) {
	source, _ := handoffFixture(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0644))
	item, err := worktree.SaveCheckpoint(t.Context(), source, dir, "snapshot", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), source)
	require.NoError(t, err)
	cfg := &models.Config{}
	root := t.TempDir()
	type outcome struct {
		result shared.CreateResult
		err    error
	}
	runPair := func(branches [2]string) [2]outcome {
		var out [2]outcome
		var wg sync.WaitGroup
		wg.Add(2)
		for i := range 2 {
			go func() {
				defer wg.Done()
				out[i].err = runGuardedWorktreeOperation(t.Context(), source, func(main string, _ []models.Project) error {
					manager := worktree.New(git.NewWithContext(t.Context(), main), cfg)
					var e error
					out[i].result, e = forkCheckpoint(t.Context(), manager, main, branches[i], filepath.Join(root, fmt.Sprintf("%s-%d", branches[i], i)), item.Handoff, false, expected)
					return e
				})
			}()
		}
		wg.Wait()
		return out
	}
	pair := runPair([2]string{"parallel-one", "parallel-two"})
	for _, result := range pair {
		require.NoError(t, result.err)
		b, e := os.ReadFile(filepath.Join(result.result.Path, "README.md"))
		require.NoError(t, e)
		require.Equal(t, "saved\n", string(b))
	}
	require.NoError(t, os.WriteFile(filepath.Join(pair[0].result.Path, "README.md"), []byte("changed"), 0644))
	data, err := os.ReadFile(filepath.Join(pair[1].result.Path, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "saved\n", string(data))
	pair = runPair([2]string{"same", "same"})
	require.NotEqual(t, pair[0].err == nil, pair[1].err == nil)
	loser, winner := pair[0], pair[1]
	if loser.err == nil {
		loser, winner = winner, loser
	}
	require.NotContains(t, loser.err.Error(), winner.result.Path)
	require.NotContains(t, loser.err.Error(), "kwt remove")
	require.Empty(t, loser.result.Path)
}

func TestCheckpointTrustedForkCopiesFiles(t *testing.T) {
	source, _ := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(source, ".env"), []byte("fixture config"), 0600))
	item, err := worktree.SaveCheckpoint(t.Context(), source, t.TempDir(), "snapshot", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), source)
	require.NoError(t, err)
	cfg := &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{".env"}}}}
	manager := worktree.New(git.NewWithContext(t.Context(), source), cfg)
	dst := filepath.Join(t.TempDir(), "fork")
	_, err = forkCheckpoint(t.Context(), manager, source, "overlap", dst, item.Handoff, true, expected)
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(dst, ".env"))
	require.NoError(t, err)
	require.Equal(t, "fixture config", string(data))
}

func TestCheckpointTrustedConcurrentForks(t *testing.T) {
	source, _ := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0644))
	item, err := worktree.SaveCheckpoint(t.Context(), source, t.TempDir(), "snapshot", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), source)
	require.NoError(t, err)
	root := t.TempDir()
	var wg sync.WaitGroup
	var results [2]error
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = runGuardedWorktreeOperation(t.Context(), source, func(main string, _ []models.Project) error {
				manager := worktree.New(git.NewWithContext(t.Context(), main), &models.Config{})
				branch := fmt.Sprintf("trusted-%d", i)
				_, e := forkCheckpoint(t.Context(), manager, main, branch, filepath.Join(root, branch), item.Handoff, true, expected)
				return e
			})
		}()
	}
	wg.Wait()
	for i, err := range results {
		require.NoError(t, err)
		data, err := os.ReadFile(filepath.Join(root, fmt.Sprintf("trusted-%d", i), "README.md"))
		require.NoError(t, err)
		require.Equal(t, "saved\n", string(data))
	}
}

func TestCheckpointForkPreservesExistingDestinationAndCanceledFork(t *testing.T) {
	source, _ := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0644))
	item, err := worktree.SaveCheckpoint(t.Context(), source, t.TempDir(), "snapshot", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), source)
	require.NoError(t, err)
	manager := worktree.New(git.NewWithContext(t.Context(), source), &models.Config{})
	dst := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dst, "keep"), []byte("existing"), 0600))
	_, err = forkCheckpoint(t.Context(), manager, source, "existing-fork", dst, item.Handoff, true, expected)
	require.Error(t, err)
	data, err := os.ReadFile(filepath.Join(dst, "keep"))
	require.NoError(t, err)
	require.Equal(t, "existing", string(data))
	require.False(t, tuiTestBranchExists(t, source, "existing-fork"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	canceledDst := filepath.Join(t.TempDir(), "canceled")
	_, err = forkCheckpoint(ctx, manager, source, "canceled-fork", canceledDst, item.Handoff, true, expected)
	require.Error(t, err)
	require.NoDirExists(t, canceledDst)
	require.False(t, tuiTestBranchExists(t, source, "canceled-fork"))
	if runtime.GOOS == "windows" {
		return // The setup synchronization below uses a POSIX shell.
	}
	// Reset the restored edit before signaling so rollback can remove the clean fork.
	marker := filepath.Join(t.TempDir(), "setup-started")
	cfg := &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", SetupCommands: []string{"git checkout -- README.md && touch " + shellQuoteFork(marker) + " && exec sleep 30"}}}}
	manager = worktree.New(git.NewWithContext(t.Context(), source), cfg)
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	canceledDst = filepath.Join(t.TempDir(), "canceled-after-create")
	done := make(chan error, 1)
	go func() {
		_, forkErr := forkCheckpoint(ctx, manager, source, "canceled-after-create", canceledDst, item.Handoff, true, expected)
		done <- forkErr
	}()
	started := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, statErr := os.Stat(marker); statErr == nil {
			started = true
			break
		}
	}
	cancel()
	err = <-done
	require.True(t, started, "setup did not start: %v", err)
	require.Error(t, err)
	require.NoDirExists(t, canceledDst)
	require.False(t, tuiTestBranchExists(t, source, "canceled-after-create"))
}

func TestCheckpointRollbackRemovesOnlyUnchangedFork(t *testing.T) {
	source, _ := handoffFixture(t)
	manager := worktree.New(git.NewWithContext(t.Context(), source), &models.Config{})
	base := strings.TrimSpace(runTUITestGitOutput(t, source, "rev-parse", "HEAD"))
	dst := filepath.Join(t.TempDir(), "fork")
	created, err := manager.Create(t.Context(), worktree.CreateOptions{Branch: "cleanup-fork", Path: dst, Base: base, NewBranch: true, RequireGeneration: true, SkipSetup: true, RetainFailed: true})
	require.NoError(t, err)
	failure := errors.New("fixture failure")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = rollbackFork(ctx, created, base, failure)
	require.ErrorIs(t, err, failure)
	require.NotContains(t, err.Error(), "retained")
	require.NoDirExists(t, dst)
	require.False(t, tuiTestBranchExists(t, source, "cleanup-fork"))
}

func TestCheckpointRollbackReportsUnreviewedRegistry(t *testing.T) {
	source, _ := handoffFixture(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0644))
	item, err := worktree.SaveCheckpoint(t.Context(), source, dir, "snapshot", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), source)
	require.NoError(t, err)
	manager := worktree.New(git.NewWithContext(t.Context(), source), &models.Config{})
	result, err := forkCheckpoint(t.Context(), manager, source, "registry-fork", filepath.Join(t.TempDir(), "fork"), item.Handoff, false, expected)
	require.NoError(t, err)
	err = rollbackFork(t.Context(), result, item.Base, errors.New("fixture"))
	require.ErrorContains(t, err, "registry still lists")
	require.ErrorContains(t, err, "kwt open will request review")
	require.DirExists(t, result.Path)
}

func TestCheckpointUnreviewedCannotRequestLayout(t *testing.T) {
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	require.NoError(t, os.WriteFile(filepath.Join(root, "README.md"), []byte("saved\n"), 0644))
	out, diag, err := runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "save", "--label", "repro")
	require.NoError(t, err, "%s %s", out, diag)
	var saved struct{ ID string }
	require.NoError(t, json.Unmarshal(out, &saved))
	require.NoError(t, os.Remove(filepath.Join(home, "checkpoints", saved.ID+".origin")))
	dst := filepath.Join(t.TempDir(), "fork")
	_, diag, err = runInventoryCommand(t, binary, home, root, "add", "-b", "--checkpoint", saved.ID, "--layout", "none", "unreviewed", dst)
	require.Error(t, err)
	require.Contains(t, string(diag), "unreviewed")
	require.Contains(t, string(diag), "cannot be launched")
	require.NoDirExists(t, dst)
}

func TestCheckpointTrustRequiresObservedLinkedGeneration(t *testing.T) {
	source, _ := handoffFixture(t)
	manager := worktree.New(git.NewWithContext(t.Context(), source), &models.Config{})
	base := strings.TrimSpace(runTUITestGitOutput(t, source, "rev-parse", "HEAD"))
	dst := filepath.Join(t.TempDir(), "linked")
	created, err := manager.Create(t.Context(), worktree.CreateOptions{Branch: "linked-local", Path: dst, NewBranch: true, Base: base, RequireGeneration: true, SkipSetup: true})
	require.NoError(t, err)
	wrong := strings.Repeat("a", len(created.IdentityValue))
	if wrong == created.IdentityValue {
		wrong = strings.Repeat("b", len(created.IdentityValue))
	}
	trusted, reason := checkpointTrust(t.Context(), dst, wrong, base)
	require.False(t, trusted, reason)
	trusted, reason = checkpointTrust(t.Context(), dst, created.IdentityValue, base)
	require.True(t, trusted, reason)
}

func TestCheckpointRollbackWithoutIdentityKeepsFiles(t *testing.T) {
	isolateCommandTestHome(t)
	dst := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dst, "file"), []byte("keep"), 0600))
	created := shared.CreateResult{Path: dst, OwnedBranch: "keep-branch"}
	err := rollbackFork(t.Context(), created, "base", errors.New("fixture"))
	require.ErrorContains(t, err, "generation could not be established")
	require.Contains(t, err.Error(), "kwt remove '")
	require.NotContains(t, err.Error(), "--if-generation")
	data, readErr := os.ReadFile(filepath.Join(dst, "file"))
	require.NoError(t, readErr)
	require.Equal(t, "keep", string(data))
}
func TestCheckpointRollbackBranchOnlyDoesNotSuggestRemove(t *testing.T) {
	isolateCommandTestHome(t)
	dst := filepath.Join(t.TempDir(), "absent")
	created := shared.CreateResult{Path: dst, OwnedBranch: "keep-branch"}
	err := rollbackFork(t.Context(), created, "base", errors.New("fixture"))
	require.ErrorContains(t, err, "git branch -d")
	require.NotContains(t, err.Error(), "kwt remove")
}

func TestCheckpointRollbackPreservesOnRegistryOwnershipChange(t *testing.T) {
	source, _ := handoffFixture(t)
	manager := worktree.New(git.NewWithContext(t.Context(), source), &models.Config{})
	base := strings.TrimSpace(runTUITestGitOutput(t, source, "rev-parse", "HEAD"))
	dst := filepath.Join(t.TempDir(), "fork")
	created, err := manager.Create(t.Context(), worktree.CreateOptions{Branch: "preserve-fork", Path: dst, Base: base, NewBranch: true, RequireGeneration: true, SkipSetup: true, RetainFailed: true})
	require.NoError(t, err)
	err = rollbackFork(t.Context(), created, base, worktree.ErrRegistryOwnershipChanged)
	require.ErrorIs(t, err, worktree.ErrRegistryOwnershipChanged)
	require.DirExists(t, dst)
	require.True(t, tuiTestBranchExists(t, source, "preserve-fork"))
}

func TestCheckpointSetupRejectsChangedSavedDelta(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	source, _ := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0644))
	item, err := worktree.SaveCheckpoint(t.Context(), source, t.TempDir(), "snapshot", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), source)
	require.NoError(t, err)
	cfg := &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", SetupCommands: []string{"printf 'setup changed\\n' > README.md"}}}}
	manager := worktree.New(git.NewWithContext(t.Context(), source), cfg)
	dst := filepath.Join(t.TempDir(), "fork")
	_, err = forkCheckpoint(t.Context(), manager, source, "setup-change", dst, item.Handoff, true, expected)
	require.ErrorContains(t, err, "checkpoint worktree differs from saved edits")
	require.ErrorContains(t, err, dst)
	require.ErrorContains(t, err, "kwt remove --if-generation")
	data, err := os.ReadFile(filepath.Join(dst, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "setup changed\n", string(data))
}

func TestCheckpointSetupMayChangeUnrelatedTrackedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	source, _ := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "lock.json"), []byte("base\n"), 0644))
	runTUITestGit(t, source, "add", "lock.json")
	runTUITestGit(t, source, "commit", "-m", "lockfile")
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0644))
	item, err := worktree.SaveCheckpoint(t.Context(), source, t.TempDir(), "snapshot", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), source)
	require.NoError(t, err)
	cfg := &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", SetupCommands: []string{"printf 'rewritten\\n' > lock.json && git add lock.json"}}}}
	manager := worktree.New(git.NewWithContext(t.Context(), source), cfg)
	dst := filepath.Join(t.TempDir(), "fork")
	_, err = forkCheckpoint(t.Context(), manager, source, "setup-lock", dst, item.Handoff, true, expected)
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(dst, "lock.json"))
	require.NoError(t, err)
	require.Equal(t, "rewritten\n", string(data))
}

func TestCheckpointForkAfterSourceAttributesChange(t *testing.T) {
	source, _ := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, ".gitattributes"), []byte("*.txt diff\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(source, "example.txt"), []byte("base\n"), 0644))
	runTUITestGit(t, source, "add", ".gitattributes", "example.txt")
	runTUITestGit(t, source, "commit", "-m", "attribute fixture")
	require.NoError(t, os.WriteFile(filepath.Join(source, "example.txt"), []byte("saved\n"), 0644))
	item, err := worktree.SaveCheckpoint(t.Context(), source, t.TempDir(), "snapshot", nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(source, ".gitattributes"), []byte("*.txt -diff\n"), 0644))
	expected, err := item.CheckFork(t.Context(), source)
	require.NoError(t, err)
	manager := worktree.New(git.NewWithContext(t.Context(), source), &models.Config{})
	dst := filepath.Join(t.TempDir(), "fork")
	_, err = forkCheckpoint(t.Context(), manager, source, "attribute-fork", dst, item.Handoff, false, expected)
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(dst, "example.txt"))
	require.NoError(t, err)
	require.Equal(t, "saved\n", string(data))
	require.Empty(t, runTUITestGitOutput(t, dst, "diff", "--cached", "--name-only"))
}

func TestCheckpointApplyCLI(t *testing.T) {
	if err := git.RequireVersionContext(t.Context(), 2, 45); err != nil {
		t.Skip(err)
	}
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	file := filepath.Join(root, "README.md")
	require.NoError(t, os.WriteFile(file, []byte("first\n2\n3\n4\n5\n6\n7\nlast\n"), 0644))
	runTUITestGit(t, root, "add", "README.md")
	runTUITestGit(t, root, "commit", "-m", "base")
	require.NoError(t, os.WriteFile(file, []byte("FIRST\n2\n3\n4\n5\n6\n7\nlast\n"), 0644))
	out, diag, err := runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "save", "--label", "edit")
	require.NoError(t, err, "%s %s", out, diag)
	var saved struct{ ID string }
	require.NoError(t, json.Unmarshal(out, &saved))
	for _, flags := range [][]string{
		{"--onto", "HEAD"},
		{"--onto", "HEAD", "--check", "--new-branch", "bad"},
		{"--onto", "HEAD", "--new-branch", "bad"},
		{"--onto", "HEAD", "--check", "--expect-target", "bad"},
		{"--onto", "", "--check"},
	} {
		args := append([]string{"checkpoint", "apply", saved.ID}, flags...)
		_, _, err = runInventoryCommand(t, binary, home, root, args...)
		require.Error(t, err)
	}
	require.NoError(t, os.WriteFile(file, []byte("first\n2\n3\n4\n5\n6\n7\nLAST\n"), 0644))
	runTUITestGit(t, root, "commit", "-am", "target")
	out, diag, err = runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "apply", saved.ID, "--onto", "HEAD", "--check")
	require.NoError(t, err, "%s %s", out, diag)
	var preview struct{ Status, Target, Digest string }
	require.NoError(t, json.Unmarshal(out, &preview))
	require.Equal(t, "clean", preview.Status)
	runTUITestGit(t, root, "commit", "--allow-empty", "-m", "move target")
	_, _, err = runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "apply", saved.ID, "--onto", "HEAD", "--new-branch", "try-edit", "--expect-target", preview.Target, "--expect-digest", preview.Digest)
	require.ErrorContains(t, err, "exit status")
	require.Empty(t, runTUITestGitOutput(t, root, "branch", "--list", "try-edit"))
	runTUITestGit(t, root, "reset", "--hard", preview.Target)
	for _, expectations := range [][]string{{"wrong", preview.Digest}, {preview.Target, "wrong"}} {
		_, _, err = runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "apply", saved.ID, "--onto", "HEAD", "--new-branch", "try-edit", "--expect-target", expectations[0], "--expect-digest", expectations[1])
		require.Error(t, err)
		require.Empty(t, runTUITestGitOutput(t, root, "branch", "--list", "try-edit"))
	}
	out, diag, err = runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "apply", saved.ID, "--onto", "HEAD", "--new-branch", "try-edit", "--expect-target", preview.Target, "--expect-digest", preview.Digest)
	require.NoError(t, err, "%s %s", out, diag)
	var created struct{ Status, Path, Origin string }
	require.NoError(t, json.Unmarshal(out, &created))
	require.Equal(t, "created", created.Status)
	require.Equal(t, "unreviewed", created.Origin)
	data, err := os.ReadFile(filepath.Join(created.Path, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "FIRST\n2\n3\n4\n5\n6\n7\nLAST\n", string(data))
	require.Empty(t, runTUITestGitOutput(t, created.Path, "diff", "--cached", "--name-only"))
}
