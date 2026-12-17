package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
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
	"go.kenn.io/kwt/internal/worktree"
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
	outside := t.TempDir()
	out, diag, err := runInventoryCommand(t, binary, home, outside, "checkpoint", "--json", "show", result.ID)
	require.NoError(t, err, "%s %s", out, diag)
	var outsideShown map[string]any
	require.NoError(t, json.Unmarshal(out, &outsideShown))
	require.Equal(t, result.ID, outsideShown["id"])
	require.NotEqual(t, "ok", outsideShown["check"])
	second := run("save", "--label", "../failing-parser")
	require.NotEqual(t, string(saved), string(second))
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
	for _, id := range []string{result.ID, "../config.toml"} {
		out, _, err := runInventoryCommand(t, binary, home, root, "checkpoint", "show", id)
		require.Error(t, err)
		require.Empty(t, out)
	}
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
	files, err := os.ReadDir(filepath.Join(os.Getenv("KWT_HOME"), "checkpoints"))
	require.NoError(t, err)
	require.Empty(t, files)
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
