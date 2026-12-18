package worktree

import (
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
	repo, cp := applyFixture(t)
	file := filepath.Join(repo.Path, "README.md")
	require.NoError(t, repo.run("checkout", "-b", "saved-edits", cp.Base))
	require.NoError(t, os.WriteFile(file, []byte("ONE\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"), 0600))
	require.NoError(t, repo.run("commit", "-am", "saved"))
	require.NoError(t, repo.run("checkout", "-"))
	preview, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "clean", preview.Status, preview.Message)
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

func TestCheckpointApplyConflicts(t *testing.T) {
	requireApplyGit(t)
	// An empty side means the file is absent from that commit.
	for _, tc := range []struct{ name, base, saved, target string }{
		{name: "overlap", base: "base\n", saved: "saved\n", target: "target\n"},
		{name: "binary", base: "base\n", saved: "saved\x00\n", target: "target\x00\n"},
		{name: "add-add", saved: "saved\n", target: "target\n"},
		{name: "modify-delete", base: "base\n", saved: "saved\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateApplyGit(t)
			repo, dir := checkpointFixture(t)
			require.NoError(t, repo.run("checkout", "--", "README.md"))
			file := filepath.Join(repo.Path, "candidate")
			if tc.base != "" {
				require.NoError(t, os.WriteFile(file, []byte(tc.base), 0600))
				require.NoError(t, repo.run("add", "candidate"))
				require.NoError(t, repo.run("commit", "-m", "base"))
			}
			require.NoError(t, os.WriteFile(file, []byte(tc.saved), 0600))
			require.NoError(t, repo.run("add", "candidate"))
			saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
			require.NoError(t, err)
			cp, err := OpenCheckpoint(dir, saved.ID)
			require.NoError(t, err)
			require.NoError(t, repo.run("checkout", "-b", "saved-edits"))
			require.NoError(t, repo.run("commit", "-m", "saved"))
			require.NoError(t, repo.run("checkout", "-"))
			if tc.target == "" {
				require.NoError(t, repo.run("rm", "candidate"))
			} else {
				require.NoError(t, os.WriteFile(file, []byte(tc.target), 0600))
				require.NoError(t, repo.run("add", "candidate"))
			}
			require.NoError(t, repo.run("commit", "-m", "target"))
			index, err := os.ReadFile(filepath.Join(repo.Path, ".git", "index"))
			require.NoError(t, err)
			g := git.NewCapture(t.Context(), repo.Path)
			refs, err := g.RunCommand("for-each-ref")
			require.NoError(t, err)
			worktrees, err := g.RunCommand("worktree", "list", "--porcelain")
			require.NoError(t, err)
			objects := checkpointObjectInventory(t, repo.Path)
			scratch := t.TempDir()
			// os.MkdirTemp reads TMP and TEMP on Windows.
			for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
				t.Setenv(name, scratch)
			}
			p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
			require.NoError(t, err)
			require.Equal(t, "conflicted", p.Status, "%s", p.Message)
			require.Equal(t, []string{"candidate"}, p.Conflicts)
			_, _, err = p.Fork()
			require.ErrorContains(t, err, "checkpoint merge is conflicted")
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
			require.Error(t, repo.run("merge", "--no-commit", "--no-ff", "saved-edits"))
			manual, err := g.RunCommand("diff", "--name-only", "--diff-filter=U")
			require.NoError(t, err)
			require.Equal(t, strings.Join(p.Conflicts, "\n"), strings.TrimSpace(manual))
			require.NoError(t, repo.run("merge", "--abort"))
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

func TestCheckpointApplyEmpty(t *testing.T) {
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
	g := git.NewCapture(t.Context(), repo.Path)
	tree, err := g.RunCommand("rev-parse", "HEAD^{tree}")
	require.NoError(t, err)
	require.Equal(t, strings.TrimSpace(tree), p.Result)
	handoff, delta, err := p.Fork()
	require.NoError(t, err)
	require.Empty(t, delta.Paths())
	require.NoError(t, handoff.Apply(t.Context(), repo.Path))
	status, err := g.RunCommand("status", "--porcelain=v1")
	require.NoError(t, err)
	require.Empty(t, status)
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
