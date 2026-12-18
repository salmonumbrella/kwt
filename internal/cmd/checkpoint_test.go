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
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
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
	require.NoDirExists(t, canceledDst, "%v", err)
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
	require.NoDirExists(t, canceledDst, "%v", err)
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
	moved := strings.TrimSpace(runTUITestGitOutput(t, root, "rev-parse", "HEAD"))
	_, diag, err = runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "apply", saved.ID, "--onto", "HEAD", "--new-branch", "try-edit", "--expect-target", preview.Target, "--expect-digest", preview.Digest)
	require.ErrorContains(t, err, "exit status")
	require.Contains(t, string(diag), preview.Target)
	require.Contains(t, string(diag), moved)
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

func TestCheckpointApplyCreatesUnstagedTrackedAndAddedEdits(t *testing.T) {
	if err := git.RequireVersionContext(t.Context(), 2, 45); err != nil {
		t.Skip(err)
	}
	resetFleetCommandDeps(t)
	source, _ := handoffFixture(t)
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {}
	file := filepath.Join(source, "README.md")
	added := "ignored[one].txt"
	require.NoError(t, os.WriteFile(file, []byte("one\n2\n3\n4\n5\n6\n7\neight\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(source, ".gitignore"), []byte("ignored*\n"), 0644))
	runTUITestGit(t, source, "add", "README.md", ".gitignore")
	runTUITestGit(t, source, "commit", "-m", "base")
	require.NoError(t, os.WriteFile(file, []byte("ONE\n2\n3\n4\n5\n6\n7\neight\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(source, added), []byte("new tracked content\n"), 0644))
	runTUITestGit(t, source, "--literal-pathspecs", "add", "-f", "--", added)
	require.NoError(t, os.WriteFile(filepath.Join(source, "omitted.txt"), []byte("not saved\n"), 0644))
	dir, err := checkpointDir()
	require.NoError(t, err)
	saved, err := worktree.SaveCheckpoint(t.Context(), source, dir, "edit", nil)
	require.NoError(t, err)
	require.Equal(t, 1, saved.Untracked)
	runTUITestGit(t, source, "reset", "--hard", "HEAD")
	require.NoError(t, os.WriteFile(file, []byte("one\n2\n3\n4\n5\n6\n7\nEIGHT\n"), 0644))
	runTUITestGit(t, source, "commit", "-am", "target")
	beforeHead := runTUITestGitOutput(t, source, "rev-parse", "HEAD")
	beforeStatus := runTUITestGitOutput(t, source, "status", "--porcelain=v1")
	run := func(args ...string) (string, error) {
		t.Helper()
		cmd := newCheckpointCommand()
		cmd.SetContext(t.Context())
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}
	raw, err := run("--json", "apply", saved.ID, "--onto", "HEAD", "--check")
	require.NoError(t, err, raw)
	var preview struct{ Status, Target, Digest string }
	require.NoError(t, json.Unmarshal([]byte(raw), &preview))
	require.Equal(t, "clean", preview.Status)
	result, err := run("--json", "apply", saved.ID, "--onto", "HEAD", "--new-branch", "git-version-fork", "--expect-target", preview.Target, "--expect-digest", preview.Digest)
	require.NoError(t, err, result)
	var created struct{ Path, Origin string }
	require.NoError(t, json.Unmarshal([]byte(result), &created))
	require.Equal(t, "unreviewed", created.Origin)
	require.Equal(t, beforeHead, runTUITestGitOutput(t, created.Path, "rev-parse", "HEAD"))
	require.Equal(t, runTUITestGitOutput(t, source, "rev-parse", "HEAD:README.md"), runTUITestGitOutput(t, created.Path, "rev-parse", ":README.md"))
	require.Empty(t, runTUITestGitOutput(t, created.Path, "diff", "--cached", "--name-only"))
	content, err := os.ReadFile(filepath.Join(created.Path, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "ONE\n2\n3\n4\n5\n6\n7\nEIGHT\n", string(content))
	content, err = os.ReadFile(filepath.Join(created.Path, added))
	require.NoError(t, err)
	require.Equal(t, "new tracked content\n", string(content))
	require.NoFileExists(t, filepath.Join(created.Path, "omitted.txt"))
	require.Contains(t, runTUITestGitOutput(t, created.Path, "--literal-pathspecs", "diff", "--name-only", "--", added), added)
	require.Equal(t, beforeHead, runTUITestGitOutput(t, source, "rev-parse", "HEAD"))
	require.Equal(t, beforeStatus, runTUITestGitOutput(t, source, "status", "--porcelain=v1"))
}

func TestCheckpointApplyCLIVersionGate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper")
	}
	binary, cleanup := buildDaemonTestBinaries(t)
	root, _ := newChangesSubprocessWorktrees(t)
	home := newChangesSubprocessHome(t, root)
	registerDaemonCleanup(t, cleanup, home)
	installInventoryTmuxFixture(t)
	privateHome := t.TempDir()
	t.Setenv("HOME", privateHome)
	t.Setenv("XDG_CONFIG_HOME", privateHome)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	require.NoError(t, os.WriteFile(filepath.Join(root, "README.md"), []byte("saved\n"), 0644))
	out, diag, err := runInventoryCommand(t, binary, home, root, "checkpoint", "--json", "save", "--label", "edit")
	require.NoError(t, err, "%s %s", out, diag)
	var saved struct{ ID string }
	require.NoError(t, json.Unmarshal(out, &saved))
	cp, err := worktree.OpenCheckpoint(filepath.Join(home, "checkpoints"), saved.ID)
	require.NoError(t, err)
	real, err := exec.LookPath("git")
	require.NoError(t, err)
	stub := t.TempDir()
	log := filepath.Join(stub, "calls")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> '%s'\nif [ \"$1\" = version ]; then printf 'git version 2.44.4\\n'; exit 0; fi\nexec '%s' \"$@\"\n", log, real)
	require.NoError(t, os.WriteFile(filepath.Join(stub, "git"), []byte(script), 0700))
	t.Setenv("PATH", stub+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, flags := range [][]string{{"--check"}, {"--new-branch", "gated", "--expect-target", "old", "--expect-digest", cp.Digest()}} {
		args := append([]string{"checkpoint", "--json", "apply", saved.ID, "--onto", "HEAD"}, flags...)
		out, diag, err = runInventoryCommand(t, binary, home, root, args...)
		if flags[0] == "--check" {
			require.NoError(t, err, "%s %s", out, diag)
			var p struct{ Status, Reason string }
			require.NoError(t, json.Unmarshal(out, &p))
			require.Equal(t, "unable", p.Status)
			require.Equal(t, "unsupported_git", p.Reason)
		} else {
			require.Error(t, err)
		}
		calls, e := os.ReadFile(log)
		require.NoError(t, e)
		require.Contains(t, string(calls), "version\n")
		for _, line := range strings.Split(string(calls), "\n") {
			fields := strings.Fields(line)
			for _, f := range fields {
				require.NotContains(t, []string{"cat-file", "config", "init", "read-tree", "apply", "write-tree", "merge-tree", "check-attr", "diff-tree", "diff", "--verify"}, f, "pre-gate Git call %q", line)
			}
		}
		require.NoError(t, os.Remove(log))
	}
	require.False(t, tuiTestBranchExists(t, root, "gated"))
}

func TestCheckpointApplyPublishesUnreviewedWithoutSetup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup command uses a shell")
	}
	if err := git.RequireVersionContext(t.Context(), 2, 45); err != nil {
		t.Skip(err)
	}
	resetFleetCommandDeps(t)
	source, _ := handoffFixture(t)
	viper.Set("repository_settings", []models.RepositorySetting{{Repository: "**", SetupUnreviewedCheckouts: true, SetupCommands: []string{"touch SETUP"}}})
	file := filepath.Join(source, "README.md")
	require.NoError(t, os.WriteFile(file, []byte("one\n2\n3\n4\n5\n6\n7\neight\n"), 0644))
	runTUITestGit(t, source, "add", "README.md")
	runTUITestGit(t, source, "commit", "-m", "base")
	require.NoError(t, os.WriteFile(file, []byte("ONE\n2\n3\n4\n5\n6\n7\neight\n"), 0644))
	dir, err := checkpointDir()
	require.NoError(t, err)
	saved, err := worktree.SaveCheckpoint(t.Context(), source, dir, "edit", nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, []byte("one\n2\n3\n4\n5\n6\n7\nEIGHT\n"), 0644))
	runTUITestGit(t, source, "commit", "-am", "target")
	cp, err := worktree.OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	preview, err := worktree.PreviewApply(t.Context(), source, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "clean", preview.Status, preview.Message)
	regBefore, err := registry.New()
	require.NoError(t, err)
	initialEntries := regBefore.List()
	initialWorktrees := runTUITestGitOutput(t, source, "worktree", "list", "--porcelain")
	calls := 0
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) { calls++ }
	run := func(branch, target, digest string) (string, error) {
		t.Helper()
		cmd := newCheckpointCommand()
		cmd.SetContext(t.Context())
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"--json", "apply", saved.ID, "--onto", "HEAD", "--new-branch", branch, "--expect-target", target, "--expect-digest", digest})
		err := cmd.Execute()
		return out.String(), err
	}
	_, err = run("wrong-target", "bad", preview.Digest)
	require.ErrorContains(t, err, preview.Target)
	require.Zero(t, calls)
	require.False(t, tuiTestBranchExists(t, source, "wrong-target"))
	original, err := os.ReadFile(saved.Path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, []byte("replacement\n"), 0644))
	replacement, err := worktree.SaveCheckpoint(t.Context(), source, dir, "replacement", nil)
	require.NoError(t, err)
	runTUITestGit(t, source, "checkout", "--", "README.md")
	data, err := os.ReadFile(replacement.Path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(saved.Path, data, 0600))
	_, err = run("replaced", preview.Target, preview.Digest)
	require.ErrorContains(t, err, "checkpoint digest changed")
	require.Zero(t, calls)
	require.False(t, tuiTestBranchExists(t, source, "replaced"))
	require.NoError(t, os.WriteFile(saved.Path, original, 0600))
	current := strings.TrimSpace(runTUITestGitOutput(t, source, "branch", "--show-current"))
	snapshot := func() []string {
		return []string{
			runTUITestGitOutput(t, source, "rev-parse", "HEAD"),
			runTUITestGitOutput(t, source, "branch", "--show-current"),
			runTUITestGitOutput(t, source, "show-ref", "--heads"),
			runTUITestGitOutput(t, source, "status", "--porcelain=v1"),
			runTUITestGitOutput(t, source, "diff", "HEAD"),
			runTUITestGitOutput(t, source, "diff", "--cached"),
			runTUITestGitOutput(t, source, "worktree", "list", "--porcelain"),
		}
	}
	beforeRefusal := snapshot()
	_, err = run(current, preview.Target, preview.Digest)
	require.Error(t, err)
	require.Zero(t, calls)
	require.Equal(t, beforeRefusal, snapshot())
	merged, _, err := preview.Fork()
	require.NoError(t, err)
	require.NoError(t, merged.Apply(t.Context(), source))
	runTUITestGit(t, source, "commit", "-am", "already applied")
	empty, err := worktree.PreviewApply(t.Context(), source, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "clean", empty.Status)
	runTUITestGit(t, source, "reset", "--hard", preview.Target)
	runTUITestGit(t, source, "checkout", "-b", "conflict-target", cp.Base)
	require.NoError(t, os.WriteFile(file, []byte("CONFLICT\n2\n3\n4\n5\n6\n7\neight\n"), 0644))
	runTUITestGit(t, source, "commit", "-am", "conflict")
	conflict, err := worktree.PreviewApply(t.Context(), source, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "conflicted", conflict.Status)
	_, err = run("conflict-fork", conflict.Target, preview.Digest)
	require.ErrorContains(t, err, "conflicted")
	require.Zero(t, calls)
	require.False(t, tuiTestBranchExists(t, source, "conflict-fork"))
	runTUITestGit(t, source, "checkout", current)
	regAfter, err := registry.New()
	require.NoError(t, err)
	require.Equal(t, initialEntries, regAfter.List())
	require.Equal(t, initialWorktrees, runTUITestGitOutput(t, source, "worktree", "list", "--porcelain"))
	output, err := run("apply-check", preview.Target, preview.Digest)
	require.NoError(t, err, output)
	require.Equal(t, 1, calls)
	var created struct{ Path, Origin string }
	require.NoError(t, json.Unmarshal([]byte(output), &created))
	require.Equal(t, "unreviewed", created.Origin)
	require.NoFileExists(t, filepath.Join(created.Path, "SETUP"))
	require.Equal(t, preview.Target, strings.TrimSpace(runTUITestGitOutput(t, created.Path, "rev-parse", "HEAD")))
	require.Empty(t, runTUITestGitOutput(t, created.Path, "diff", "--cached", "--name-only"))
	content, err := os.ReadFile(filepath.Join(created.Path, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "ONE\n2\n3\n4\n5\n6\n7\nEIGHT\n", string(content))
	reg, err := registry.New()
	require.NoError(t, err)
	entry, ok := reg.Get(created.Path)
	require.True(t, ok)
	require.True(t, entry.UnreviewedRemoteSource)
}

func TestCheckpointApplyCheckoutFailureRetainsWithoutIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("missing loose object fixture")
	}
	if err := git.RequireVersionContext(t.Context(), 2, 45); err != nil {
		t.Skip(err)
	}
	source, _ := handoffFixture(t)
	runTUITestGit(t, source, "remote", "set-url", "origin", "https://example.invalid/org/app.git")
	file := filepath.Join(source, "README.md")
	require.NoError(t, os.WriteFile(file, []byte("one\n2\n3\n4\n5\n6\n7\neight\n"), 0644))
	runTUITestGit(t, source, "add", "README.md")
	runTUITestGit(t, source, "commit", "-m", "base")
	require.NoError(t, os.WriteFile(file, []byte("ONE\n2\n3\n4\n5\n6\n7\neight\n"), 0644))
	dir, err := checkpointDir()
	require.NoError(t, err)
	saved, err := worktree.SaveCheckpoint(t.Context(), source, dir, "edit", nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, []byte("one\n2\n3\n4\n5\n6\n7\nEIGHT\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(source, "missing"), []byte("target-only content"), 0644))
	runTUITestGit(t, source, "add", "README.md", "missing")
	runTUITestGit(t, source, "commit", "-m", "target")
	blob := strings.TrimSpace(runTUITestGitOutput(t, source, "rev-parse", "HEAD:missing"))
	runTUITestGit(t, source, "config", "remote.origin.promisor", "true")
	require.NoError(t, os.Remove(filepath.Join(source, ".git", "objects", blob[:2], blob[2:])))
	cp, err := worktree.OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	preview, err := worktree.PreviewApply(t.Context(), source, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "clean", preview.Status, preview.Message)
	cfg, err := config.Load()
	require.NoError(t, err)
	before := runTUITestGitOutput(t, source, "worktree", "list", "--porcelain")
	_, err = applyCheckpoint(t.Context(), source, dir, saved.ID, "HEAD", "missing-checkout", preview.Target, preview.Digest, cfg)
	require.Error(t, err)
	require.ErrorContains(t, err, "checkpoint fork retained (identity was not established)")
	require.ErrorContains(t, err, "kwt remove")
	require.True(t, tuiTestBranchExists(t, source, "missing-checkout"))
	require.NotEqual(t, before, runTUITestGitOutput(t, source, "worktree", "list", "--porcelain"))
	require.Equal(t, preview.Target, strings.TrimSpace(runTUITestGitOutput(t, source, "rev-parse", "HEAD")))
	data, err := os.ReadFile(filepath.Join(source, "missing"))
	require.NoError(t, err)
	require.Equal(t, "target-only content", string(data))
}

func TestCheckpointApplyCLICancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper")
	}
	if err := git.RequireVersionContext(t.Context(), 2, 45); err != nil {
		t.Skip(err)
	}
	source, _ := handoffFixture(t)
	dir, err := checkpointDir()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("saved\n"), 0644))
	saved, err := worktree.SaveCheckpoint(t.Context(), source, dir, "edit", nil)
	require.NoError(t, err)
	real, err := exec.LookPath("git")
	require.NoError(t, err)
	stub := t.TempDir()
	marker := filepath.Join(stub, "blocked")
	script := fmt.Sprintf("#!/bin/sh\nfor arg in \"$@\"; do if [ \"$arg\" = read-tree ]; then : > '%s'; exec sleep 60; fi; done\nexec '%s' \"$@\"\n", marker, real)
	require.NoError(t, os.WriteFile(filepath.Join(stub, "git"), []byte(script), 0700))
	t.Setenv("PATH", stub+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := newCheckpointCommand()
	cmd.SetContext(ctx)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--json", "apply", saved.ID, "--onto", "HEAD", "--check"})
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()
	require.Eventually(t, func() bool { _, err := os.Stat(marker); return err == nil }, 10*time.Second, 20*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.NotContains(t, out.String(), `"status":"unable"`)
	case <-time.After(5 * time.Second):
		t.Fatal("command did not stop after cancellation")
	}
}

func TestCheckpointApplyReportsOmissionsAndActionableHints(t *testing.T) {
	if err := git.RequireVersionContext(t.Context(), 2, 45); err != nil {
		t.Skip(err)
	}
	resetFleetCommandDeps(t)
	source, _ := handoffFixture(t)
	if runtime.GOOS != "windows" {
		viper.Set("repository_settings", []models.RepositorySetting{{Repository: "**", SetupUnreviewedCheckouts: true, SetupCommands: []string{"touch SETUP"}}})
	}
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {}
	file := filepath.Join(source, "README.md")
	require.NoError(t, os.WriteFile(file, []byte("base\n"), 0644))
	runTUITestGit(t, source, "add", "README.md")
	runTUITestGit(t, source, "commit", "-m", "base")
	require.NoError(t, os.WriteFile(file, []byte("saved\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(source, "untracked"), []byte("not saved"), 0644))
	dir, err := checkpointDir()
	require.NoError(t, err)
	saved, err := worktree.SaveCheckpoint(t.Context(), source, dir, "edit", nil)
	require.NoError(t, err)
	runTUITestGit(t, source, "checkout", "--", "README.md")
	run := func(args ...string) (string, error) {
		t.Helper()
		c := newCheckpointCommand()
		c.SetContext(t.Context())
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&out)
		c.SetArgs(args)
		err := c.Execute()
		return out.String(), err
	}
	text, err := run("apply", saved.ID, "--onto", "HEAD", "--check")
	require.NoError(t, err)
	require.Contains(t, text, "1 untracked file(s) were not saved")
	require.Contains(t, text, "To create a fork:")
	raw, err := run("--json", "apply", saved.ID, "--onto", "HEAD", "--check")
	require.NoError(t, err)
	var p struct {
		Target, Digest string
		Untracked      int `json:"untracked"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &p))
	require.Equal(t, 1, p.Untracked)
	created, err := run("--json", "apply", saved.ID, "--onto", "HEAD", "--new-branch", "omission-json", "--expect-target", p.Target, "--expect-digest", p.Digest)
	require.NoError(t, err, created)
	var result struct {
		Untracked int `json:"untracked"`
	}
	require.NoError(t, json.Unmarshal([]byte(created), &result))
	require.Equal(t, 1, result.Untracked)
	created, err = run("apply", saved.ID, "--onto", "HEAD", "--new-branch", "omission-text", "--expect-target", p.Target, "--expect-digest", p.Digest)
	require.NoError(t, err, created)
	require.Contains(t, created, "1 untracked file(s) were not saved")
	text, err = run("apply", saved.ID, "--onto", "missing-revision", "--check")
	require.NoError(t, err)
	require.Contains(t, text, "Status: unable")
	require.NotContains(t, text, "Target: ")
	require.NotContains(t, text, "Result: ")
	require.NotContains(t, text, "To create a fork:")
	require.NoError(t, os.WriteFile(file, []byte("target\n"), 0644))
	runTUITestGit(t, source, "commit", "-am", "conflict")
	text, err = run("apply", saved.ID, "--onto", "HEAD", "--check")
	require.NoError(t, err)
	require.Contains(t, text, "Status: conflicted")
	require.Contains(t, text, "CONFLICT")
	require.NotContains(t, text, "Result: ")
	require.NotContains(t, text, "To create a fork:")
	require.NoError(t, os.WriteFile(file, []byte("saved\n"), 0644))
	runTUITestGit(t, source, "commit", "-am", "already saved")
	text, err = run("apply", saved.ID, "--onto", "HEAD", "--check")
	require.NoError(t, err)
	require.Contains(t, text, "Status: clean")
	require.Contains(t, text, "Changed paths: 0")
	require.Contains(t, text, "To create a fork:")
	raw, err = run("--json", "apply", saved.ID, "--onto", "HEAD", "--check")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(raw), &p))
	beforeHead := runTUITestGitOutput(t, source, "rev-parse", "HEAD")
	beforeStatus := runTUITestGitOutput(t, source, "status", "--porcelain=v1")
	created, err = run("--json", "apply", saved.ID, "--onto", "HEAD", "--new-branch", "already-present", "--expect-target", p.Target, "--expect-digest", p.Digest)
	require.NoError(t, err, created)
	var emptyResult struct {
		Path, Origin string
		ChangedPaths *int `json:"changed_paths"`
	}
	require.NoError(t, json.Unmarshal([]byte(created), &emptyResult))
	require.Equal(t, "unreviewed", emptyResult.Origin)
	require.NotNil(t, emptyResult.ChangedPaths)
	require.Zero(t, *emptyResult.ChangedPaths)
	require.Equal(t, beforeHead, runTUITestGitOutput(t, emptyResult.Path, "rev-parse", "HEAD"))
	require.Empty(t, runTUITestGitOutput(t, emptyResult.Path, "status", "--porcelain=v1"))
	require.Equal(t, beforeHead, runTUITestGitOutput(t, source, "rev-parse", "HEAD"))
	require.Equal(t, beforeStatus, runTUITestGitOutput(t, source, "status", "--porcelain=v1"))
	require.NoFileExists(t, filepath.Join(emptyResult.Path, "SETUP"))
	created, err = run("apply", saved.ID, "--onto", "HEAD", "--new-branch", "already-present-text", "--expect-target", p.Target, "--expect-digest", p.Digest)
	require.NoError(t, err, created)
	require.Contains(t, created, "No changes to apply")
}

func TestCheckpointApplyConflictPathLabels(t *testing.T) {
	require.Equal(t, `Conflict (go-quoted): "bad-\xff"`, formatConflictPath(`"bad-\xff"`, "go-quoted"))
	require.Equal(t, "Conflict: plain", formatConflictPath("plain", ""))
}
