package worktree

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
)

func TestCheckpointApplySeparateLines(t *testing.T) {
	requireApplyGit(t)
	repo, dir := checkpointFixture(t)
	file := filepath.Join(repo.Path, "README.md")
	base := "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"
	require.NoError(t, os.WriteFile(file, []byte(base), 0600))
	require.NoError(t, repo.run("add", "README.md"))
	require.NoError(t, repo.run("commit", "-m", "base"))
	require.NoError(t, os.WriteFile(file, []byte("ONE\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"), 0600))
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "edit", nil)
	require.NoError(t, err)
	cp, err := OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	require.NoError(t, repo.run("checkout", "-b", "saved-edits"))
	require.NoError(t, repo.run("commit", "-am", "saved"))
	require.NoError(t, repo.run("checkout", "-"))
	require.NoError(t, os.WriteFile(file, []byte("one\ntwo\nthree\nfour\nfive\nsix\nseven\nEIGHT\n"), 0600))
	require.NoError(t, repo.run("commit", "-am", "target"))
	objects := checkpointObjectInventory(t, repo.Path)
	g := git.NewCapture(t.Context(), repo.Path)
	refs, err := g.RunCommand("for-each-ref")
	require.NoError(t, err)
	worktrees, err := g.RunCommand("worktree", "list", "--porcelain")
	require.NoError(t, err)
	index, err := os.ReadFile(filepath.Join(repo.Path, ".git", "index"))
	require.NoError(t, err)
	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	preview, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "clean", preview.Status)
	require.Equal(t, objects, checkpointObjectInventory(t, repo.Path))
	afterRefs, err := g.RunCommand("for-each-ref")
	require.NoError(t, err)
	require.Equal(t, refs, afterRefs)
	afterWorktrees, err := g.RunCommand("worktree", "list", "--porcelain")
	require.NoError(t, err)
	require.Equal(t, worktrees, afterWorktrees)
	afterIndex, err := os.ReadFile(filepath.Join(repo.Path, ".git", "index"))
	require.NoError(t, err)
	require.Equal(t, index, afterIndex)
	remaining, err := os.ReadDir(scratch)
	require.NoError(t, err)
	require.Empty(t, remaining)
	require.NoError(t, repo.run("merge", "--no-commit", "--no-ff", "saved-edits"))
	manual, err := git.NewCapture(t.Context(), repo.Path).RunCommand("write-tree")
	require.NoError(t, err)
	require.Equal(t, strings.TrimSpace(manual), preview.Result)
	require.NoError(t, repo.run("merge", "--abort"))
	handoff, delta, err := preview.Fork()
	require.NoError(t, err)
	require.NotNil(t, delta)
	require.NoError(t, handoff.Apply(t.Context(), repo.Path))
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "ONE\ntwo\nthree\nfour\nfive\nsix\nseven\nEIGHT\n", string(data))
}

func TestCheckpointApplyConflictAndRefusals(t *testing.T) {
	requireApplyGit(t)
	for _, tc := range []struct{ name, saved, target, config, attributes, status, reason string }{
		{name: "overlap", saved: "saved\n", target: "target\n", status: "conflicted"},
		{name: "binary", saved: "saved\x00\n", target: "target\x00\n", status: "conflicted"},
		{name: "driver", saved: "saved\n", target: "target\n", config: "merge.union.name", status: "unable", reason: "unsupported_merge_config"},
		{name: "renormalize", saved: "saved\n", target: "target\n", config: "merge.renormalize", status: "unable", reason: "unsupported_merge_config"},
		{name: "external attributes", saved: "saved\n", target: "target\n", attributes: "README.md merge=union\n", status: "unable", reason: "unsupported_merge_attributes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, dir := checkpointFixture(t)
			file := filepath.Join(repo.Path, "README.md")
			require.NoError(t, os.WriteFile(file, []byte("base\n"), 0600))
			require.NoError(t, repo.run("add", "README.md"))
			require.NoError(t, repo.run("commit", "-m", "base"))
			require.NoError(t, os.WriteFile(file, []byte(tc.saved), 0600))
			saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
			require.NoError(t, err)
			cp, err := OpenCheckpoint(dir, saved.ID)
			require.NoError(t, err)
			require.NoError(t, repo.run("checkout", "-b", "saved-edits"))
			require.NoError(t, repo.run("commit", "-am", "saved"))
			require.NoError(t, repo.run("checkout", "-"))
			require.NoError(t, os.WriteFile(file, []byte(tc.target), 0600))
			require.NoError(t, repo.run("commit", "-am", "target"))
			if tc.config != "" {
				require.NoError(t, repo.run("config", tc.config, "false"))
			}
			if tc.attributes != "" {
				require.NoError(t, os.WriteFile(filepath.Join(repo.Path, ".git", "info", "attributes"), []byte(tc.attributes), 0600))
			}
			index, err := os.ReadFile(filepath.Join(repo.Path, ".git", "index"))
			require.NoError(t, err)
			g := git.NewCapture(t.Context(), repo.Path)
			refs, err := g.RunCommand("for-each-ref")
			require.NoError(t, err)
			worktrees, err := g.RunCommand("worktree", "list", "--porcelain")
			require.NoError(t, err)
			objects := checkpointObjectInventory(t, repo.Path)
			scratch := t.TempDir()
			t.Setenv("TMPDIR", scratch)
			p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
			require.NoError(t, err)
			require.Equal(t, tc.status, p.Status, "%s", p.Message)
			require.Equal(t, tc.reason, p.Reason)
			if tc.status == "conflicted" {
				require.Equal(t, []string{"README.md"}, p.Conflicts)
			}
			if tc.reason == "unsupported_merge_attributes" {
				require.Contains(t, p.Message, "README.md")
			}
			_, _, err = p.Fork()
			require.Error(t, err)
			after, err := os.ReadFile(filepath.Join(repo.Path, ".git", "index"))
			require.NoError(t, err)
			require.Equal(t, index, after)
			afterRefs, err := g.RunCommand("for-each-ref")
			require.NoError(t, err)
			require.Equal(t, refs, afterRefs)
			afterWorktrees, err := g.RunCommand("worktree", "list", "--porcelain")
			require.NoError(t, err)
			require.Equal(t, worktrees, afterWorktrees)
			require.Equal(t, objects, checkpointObjectInventory(t, repo.Path))
			remaining, err := os.ReadDir(scratch)
			require.NoError(t, err)
			require.Empty(t, remaining)
			if tc.status == "conflicted" {
				require.Error(t, repo.run("merge", "--no-commit", "--no-ff", "saved-edits"))
				manual, err := g.RunCommand("diff", "--name-only", "--diff-filter=U")
				require.NoError(t, err)
				require.Equal(t, strings.Join(p.Conflicts, "\n"), strings.TrimSpace(manual))
				require.NoError(t, repo.run("merge", "--abort"))
			}
		})
	}
}

func checkpointObjectInventory(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	objects := filepath.Join(root, ".git", "objects")
	err := filepath.WalkDir(objects, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			rel, err := filepath.Rel(objects, path)
			if err != nil {
				return err
			}
			paths = append(paths, rel)
		}
		return nil
	})
	require.NoError(t, err)
	return paths
}

func TestCheckpointApplyEmptyAndCancelled(t *testing.T) {
	requireApplyGit(t)
	repo, dir := checkpointFixture(t)
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
	require.NoError(t, err)
	cp, err := OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	require.NoError(t, repo.run("commit", "-am", "apply edits"))
	p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "clean", p.Status)
	tree, err := git.NewCapture(t.Context(), repo.Path).RunCommand("rev-parse", "HEAD^{tree}")
	require.NoError(t, err)
	require.Equal(t, strings.TrimSpace(tree), p.Result)
	_, delta, err := p.Fork()
	require.NoError(t, err)
	require.Empty(t, delta.Paths())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = PreviewApply(ctx, repo.Path, cp, "HEAD")
	require.ErrorIs(t, err, context.Canceled)
}

func requireApplyGit(t *testing.T) {
	t.Helper()
	if err := git.RequireVersionContext(t.Context(), 2, 45); err != nil {
		t.Skip(err)
	}
}

func TestCheckpointApplyVersionGate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	repo, dir := checkpointFixture(t)
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
	require.NoError(t, err)
	cp, err := OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	stub := t.TempDir()
	log := filepath.Join(stub, "calls")
	t.Setenv("PATH", stub+string(os.PathListSeparator)+os.Getenv("PATH"))
	// NewCapture intentionally filters test-only variables; embed the log path instead.
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + log + "'\nprintf 'git version 2.44.4\\n'\n"
	require.NoError(t, os.WriteFile(filepath.Join(stub, "git"), []byte(script), 0700))
	p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "unable", p.Status)
	require.Equal(t, "unsupported_git", p.Reason)
	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	require.Equal(t, "version\n", string(calls))
}

func TestCheckpointApplyMatchesManualConflict(t *testing.T) {
	requireApplyGit(t)
	for _, kind := range []string{"add-add", "modify-delete"} {
		t.Run(kind, func(t *testing.T) {
			repo, dir := checkpointFixture(t)
			require.NoError(t, repo.run("checkout", "--", "README.md"))
			file := filepath.Join(repo.Path, "candidate")
			if kind == "modify-delete" {
				require.NoError(t, os.WriteFile(file, []byte("base\n"), 0600))
				require.NoError(t, repo.run("add", "candidate"))
				require.NoError(t, repo.run("commit", "-m", "base"))
			}
			require.NoError(t, os.WriteFile(file, []byte("saved\n"), 0600))
			require.NoError(t, repo.run("add", "candidate"))
			saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
			require.NoError(t, err)
			cp, err := OpenCheckpoint(dir, saved.ID)
			require.NoError(t, err)
			require.NoError(t, repo.run("checkout", "-b", "saved-edits"))
			require.NoError(t, repo.run("commit", "-am", "saved"))
			require.NoError(t, repo.run("checkout", "-"))
			if kind == "add-add" {
				require.NoError(t, os.WriteFile(file, []byte("target\n"), 0600))
				require.NoError(t, repo.run("add", "candidate"))
			} else {
				require.NoError(t, repo.run("rm", "candidate"))
			}
			require.NoError(t, repo.run("commit", "-m", "target"))
			p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
			require.NoError(t, err)
			require.Equal(t, "conflicted", p.Status, "%s", p.Message)
			require.Error(t, repo.run("merge", "--no-commit", "--no-ff", "saved-edits"))
			conflicts, err := git.NewCapture(t.Context(), repo.Path).RunCommand("diff", "--name-only", "--diff-filter=U")
			require.NoError(t, err)
			require.Equal(t, strings.Join(p.Conflicts, "\n"), strings.TrimSpace(conflicts))
			require.NoError(t, repo.run("merge", "--abort"))
		})
	}
}

func TestCheckpointApplyCommittedUnion(t *testing.T) {
	requireApplyGit(t)
	repo, dir := checkpointFixture(t)
	file := filepath.Join(repo.Path, "README.md")
	require.NoError(t, os.WriteFile(file, []byte("base\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, ".gitattributes"), []byte("README.md merge=union\n"), 0600))
	require.NoError(t, repo.run("add", "README.md", ".gitattributes"))
	require.NoError(t, repo.run("commit", "-m", "base"))
	require.NoError(t, os.WriteFile(file, []byte("saved\n"), 0600))
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
	require.NoError(t, err)
	cp, err := OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, []byte("target\n"), 0600))
	require.NoError(t, repo.run("commit", "-am", "target"))
	p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "clean", p.Status, "%s", p.Message)
}

func TestCheckpointApplyMissingTargetBlob(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local promisor fixture uses a file URL")
	}
	requireApplyGit(t)
	repo, dir := checkpointFixture(t)
	// A local, absent promisor keeps the fixture independent of external services.
	require.NoError(t, repo.run("remote", "set-url", "origin", "file://"+filepath.ToSlash(filepath.Join(t.TempDir(), "missing.git"))))
	file := filepath.Join(repo.Path, "README.md")
	require.NoError(t, os.WriteFile(file, []byte("base\nsecond\nthird\nfourth\nfifth\nsixth\nseventh\nlast\n"), 0600))
	require.NoError(t, repo.run("add", "README.md"))
	require.NoError(t, repo.run("commit", "-m", "base"))
	require.NoError(t, os.WriteFile(file, []byte("saved\nsecond\nthird\nfourth\nfifth\nsixth\nseventh\nlast\n"), 0600))
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
	require.NoError(t, err)
	cp, err := OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, []byte("base\nsecond\nthird\nfourth\nfifth\nsixth\nseventh\ntarget\n"), 0600))
	require.NoError(t, repo.run("commit", "-am", "target"))
	g := git.NewCapture(t.Context(), repo.Path)
	blob, err := g.RunCommand("rev-parse", "HEAD:README.md")
	require.NoError(t, err)
	blob = strings.TrimSpace(blob)
	require.NoError(t, repo.run("config", "remote.origin.promisor", "true"))
	require.NoError(t, os.Remove(filepath.Join(repo.Path, ".git", "objects", blob[:2], blob[2:])))
	before := checkpointObjectInventory(t, repo.Path)
	p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "unable", p.Status)
	require.Equal(t, before, checkpointObjectInventory(t, repo.Path))
}
