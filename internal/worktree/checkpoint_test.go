package worktree

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	shared "go.kenn.io/kwt/worktree"
)

func checkpointFixture(t *testing.T) (*TestRepository, string) {
	t.Helper()
	repo := NewTestRepository(t)
	require.NoError(t, repo.run("remote", "add", "origin", "https://github.com/example/app.git"))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "README.md"), []byte("sensitive edits\n"), 0600))
	return repo, t.TempDir()
}

func TestCheckpointRejectsDrift(t *testing.T) {
	for _, change := range []string{"commit-all", "commit-some", "delta", "project", "remove-origin", "cancel", "verify"} {
		t.Run(change, func(t *testing.T) {
			repo, dir := checkpointFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			verify := func() error {
				if change == "verify" {
					return os.ErrPermission
				}
				return nil
			}
			_, err := saveCheckpoint(ctx, repo.Path, dir, "draft", verify, func() {
				switch change {
				case "commit-all":
					require.NoError(t, repo.run("commit", "-am", "consume"))
				case "commit-some":
					require.NoError(t, repo.run("commit", "--allow-empty", "-m", "move"))
				case "delta":
					require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "README.md"), []byte("second edit"), 0600))
				case "project":
					require.NoError(t, repo.run("remote", "set-url", "origin", "https://github.com/example/other.git"))
				case "remove-origin":
					require.NoError(t, repo.run("remote", "remove", "origin"))
				case "cancel":
					cancel()
				}
			})
			require.Error(t, err)
			if change == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			} else if change == "verify" {
				require.ErrorIs(t, err, os.ErrPermission)
			} else {
				require.ErrorContains(t, err, "checkout changed during save; nothing saved")
			}
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
	repo, dir := checkpointFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := SaveCheckpoint(ctx, repo.Path, dir, "draft", nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestCheckpointRejectsSymlinkEdits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require privileges on Windows")
	}
	repo, dir := checkpointFixture(t)
	require.NoError(t, os.Symlink("README.md", filepath.Join(repo.Path, "link")))
	require.NoError(t, repo.run("add", "link"))
	require.NoError(t, repo.run("commit", "-m", "add link"))
	require.NoError(t, os.Remove(filepath.Join(repo.Path, "link")))
	require.NoError(t, os.Symlink("other", filepath.Join(repo.Path, "link")))
	_, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
	require.ErrorContains(t, err, "symlink and submodule changes are not supported")
}

func TestCheckpointLabelValidity(t *testing.T) {
	for _, label := range []string{strings.Repeat("x", 129), "", "bad\nlabel", string([]byte{0xff})} {
		_, err := SaveCheckpoint(t.Context(), "/missing", t.TempDir(), label, nil)
		require.ErrorContains(t, err, "checkpoint label")
	}
}

func TestCheckpointListOrder(t *testing.T) {
	repo, dir := checkpointFixture(t)
	first, err := SaveCheckpoint(t.Context(), repo.Path, dir, "same", nil)
	require.NoError(t, err)
	second, err := SaveCheckpoint(t.Context(), repo.Path, dir, "same", nil)
	require.NoError(t, err)
	if first.ID < second.ID {
		first, second = second, first
	}
	older := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(first.Path, older, older))
	items, err := ListCheckpoints(dir)
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Equal(t, []string{second.ID, first.ID}, []string{items[0].ID, items[1].ID})
	require.NoError(t, os.Chtimes(second.Path, older, older))
	items, err = ListCheckpoints(dir)
	require.NoError(t, err)
	require.Equal(t, []string{second.ID, first.ID}, []string{items[0].ID, items[1].ID})
	for _, item := range items {
		require.NotZero(t, item.Size)
		require.Empty(t, item.patch, "listing must not retain patch payloads")
	}
	data, err := json.Marshal(first)
	require.NoError(t, err)
	require.Contains(t, string(data), `"untracked":0`)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(first.Path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	}
}

func TestCheckpointIntegrity(t *testing.T) {
	repo, dir := checkpointFixture(t)
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
	require.NoError(t, err)
	name := saved.Path
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "README.md"), []byte("later"), 0600))
	got, err := ReadHandoff(t.Context(), repo.Path, name)
	require.NoError(t, err)
	require.Contains(t, string(got.patch), "sensitive edits")
	require.NotContains(t, string(got.patch), "later")
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	data[len(data)-1] ^= 1
	require.NoError(t, os.WriteFile(name, data, 0600))
	_, err = ReadHandoff(t.Context(), repo.Path, name)
	require.ErrorContains(t, err, "checksum")
	list, err := ListCheckpoints(dir)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.True(t, list[0].Corrupt)
	_, err = OpenCheckpoint(dir, "../x")
	require.Error(t, err)
}

func TestHandoffHeaderOmissionsAndMissingBase(t *testing.T) {
	repo, dir := checkpointFixture(t)
	export := filepath.Join(dir, "export")
	b, _, err := ExportHandoff(t.Context(), repo.Path, export)
	require.NoError(t, err)
	data, err := os.ReadFile(export)
	require.NoError(t, err)
	require.NotContains(t, string(data[:bytes.IndexByte(data, '\n')]), "label")
	require.NotContains(t, string(data[:bytes.IndexByte(data, '\n')]), "untracked")
	b.Base = strings.Repeat("a", 40)
	missing := filepath.Join(dir, "missing")
	require.NoError(t, b.write(missing))
	_, err = ReadHandoff(t.Context(), repo.Path, missing)
	require.ErrorContains(t, err, b.Base)
}

func TestCheckpointRoundTrip(t *testing.T) {
	repo, dir := checkpointFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, ".gitignore"), []byte("ignored\n"), 0600))
	require.NoError(t, repo.run("add", ".gitignore"))
	require.NoError(t, repo.run("commit", "-m", "ignore fixture"))
	require.NoError(t, repo.run("add", "README.md"))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "README.md"), []byte("saved unstaged"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "untracked"), []byte("private"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "ignored"), []byte("private"), 0600))
	g := git.NewOffline(t.Context(), repo.Path, nil)
	index, err := g.RunCommand("ls-files", "-s")
	require.NoError(t, err)
	head, err := g.RunCommand("rev-parse", "HEAD")
	require.NoError(t, err)
	branch, err := g.RunCommand("branch", "--show-current")
	require.NoError(t, err)
	item, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
	require.NoError(t, err)
	require.Equal(t, 1, item.Untracked) // ignored is excluded
	after, err := g.RunCommand("ls-files", "-s")
	require.NoError(t, err)
	require.Equal(t, index, after)
	after, err = g.RunCommand("rev-parse", "HEAD")
	require.NoError(t, err)
	require.Equal(t, head, after)
	after, err = g.RunCommand("branch", "--show-current")
	require.NoError(t, err)
	require.Equal(t, branch, after)
	contents, err := os.ReadFile(filepath.Join(repo.Path, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "saved unstaged", string(contents))
	target := filepath.Join(t.TempDir(), "target")
	require.NoError(t, repo.run("worktree", "add", "-b", "checkpoint-target", target))
	bundle, err := ReadHandoff(t.Context(), repo.Path, item.Path)
	require.NoError(t, err)
	require.NoError(t, bundle.Apply(t.Context(), target))
	contents, err = os.ReadFile(filepath.Join(target, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "saved unstaged", string(contents))
}

func TestCheckpointBundleVersion(t *testing.T) {
	repo, dir := checkpointFixture(t)
	item, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
	require.NoError(t, err)
	f, err := os.Open(item.Path)
	require.NoError(t, err)
	b, err := readBundle(f)
	require.NoError(t, f.Close())
	require.NoError(t, err)
	require.Equal(t, 1, b.Version)
	b.Version = 2
	legacy := filepath.Join(dir, "legacy")
	require.NoError(t, b.write(legacy))
	_, err = ReadHandoff(t.Context(), repo.Path, legacy)
	require.ErrorContains(t, err, "unsupported handoff version")
}

func TestCheckpointCheckUsesReadBundle(t *testing.T) {
	repo, dir := checkpointFixture(t)
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
	require.NoError(t, err)
	item, err := OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(item.Path, []byte("replaced"), 0600))
	require.NoError(t, item.Handoff.Check(t.Context(), repo.Path))
	_, err = OpenCheckpoint(dir, saved.ID)
	require.Error(t, err)
}

func TestCheckpointCaptureFiltersEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	repo, dir := checkpointFixture(t)
	t.Setenv("XDG_ACCESS_TOKEN", "fixture-secret")
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, ".gitattributes"), []byte("README.md filter=fixture\n"), 0600))
	require.NoError(t, repo.run("config", "filter.fixture.clean", `sh -c 'cat; printf "filter-ran-%s" "$XDG_ACCESS_TOKEN"'`))
	item, err := SaveCheckpoint(t.Context(), repo.Path, dir, "filter", nil)
	require.NoError(t, err)
	data, err := os.ReadFile(item.Path)
	require.NoError(t, err)
	require.NotContains(t, string(data), "fixture-secret")
	require.Contains(t, string(item.patch), "sensitive edits")
	require.Contains(t, string(item.patch), "filter-ran-")
}

func TestCheckpointLocalOriginIdentity(t *testing.T) {
	t.Run("no origin", func(t *testing.T) {
		repo, dir := checkpointFixture(t)
		moved := filepath.Join(t.TempDir(), "repository with space")
		require.NoError(t, os.Rename(repo.Path, moved))
		repo.Path = moved
		require.NoError(t, repo.run("remote", "remove", "origin"))
		item, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(item.Project, "local/"))
		require.NoError(t, item.Handoff.Check(t.Context(), repo.Path))
		_, _, err = ExportHandoff(t.Context(), repo.Path, filepath.Join(dir, "export"))
		require.ErrorContains(t, err, "stable project identity")
	})
	t.Run("local origin changes", func(t *testing.T) {
		repo, dir := checkpointFixture(t)
		require.NoError(t, repo.run("remote", "set-url", "origin", filepath.Join(t.TempDir(), "local origin")))
		item, err := saveCheckpoint(t.Context(), repo.Path, dir, "local", nil, func() {
			require.NoError(t, repo.run("remote", "set-url", "origin", filepath.Join(t.TempDir(), "other")))
		})
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(item.Project, "local/"))
		require.NoError(t, item.Handoff.Check(t.Context(), repo.Path))
		other := NewTestRepository(t)
		require.ErrorContains(t, item.Handoff.Check(t.Context(), other.Path), "different project")
	})
}

func TestCheckpointRejectsNestedAndEmptyIDs(t *testing.T) {
	repo, dir := checkpointFixture(t)
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
	require.NoError(t, err)
	data, err := os.ReadFile(saved.Path)
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "nested"), 0700))
	for _, id := range []string{"", "nested/item"} {
		t.Run(id, func(t *testing.T) {
			name := filepath.Join(dir, id+".kwt")
			require.NoError(t, os.WriteFile(name, data, 0600))
			_, err := OpenCheckpoint(dir, id)
			if err == nil {
				t.Error("open accepted an invalid ID")
			}
			if err := DropCheckpoint(dir, id); err == nil {
				t.Error("drop accepted an invalid ID")
			}
			if _, err := os.Stat(name); err != nil {
				t.Errorf("invalid ID changed the file: %v", err)
			}
		})
	}
}

func TestCheckpointSourceLocalRequiresStructuralPrimaryOrMarker(t *testing.T) {
	repo, _ := checkpointFixture(t)
	local, reason := SourceLocal(t.Context(), repo.Path)
	require.True(t, local, reason)
	linked := filepath.Join(t.TempDir(), "linked")
	require.NoError(t, repo.run("worktree", "add", "-b", "external", linked))
	local, reason = SourceLocal(t.Context(), linked)
	require.False(t, local)
	require.NotEmpty(t, reason)
	g := git.NewOffline(t.Context(), repo.Path, nil)
	worktrees, err := g.WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	generation, err := worktrees.EnsureIdentity(t.Context(), linked, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	require.NoError(t, markLocalOrigin(t.Context(), worktrees, linked, generation))
	local, reason = SourceLocal(t.Context(), linked)
	require.True(t, local, reason)
	require.False(t, LocalOrigin(t.Context(), worktrees, linked, strings.Repeat("a", 32)))
}
