package worktree

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/pkg/models"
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
			verify := func(string) (bool, string, error) {
				if change == "verify" {
					return false, "", os.ErrPermission
				}
				return false, "", nil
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
			switch change {
			case "cancel":
				require.ErrorIs(t, err, context.Canceled)
			case "verify":
				require.ErrorIs(t, err, os.ErrPermission)
			default:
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
	wrong := strings.Repeat("a", len(generation))
	if wrong == generation {
		wrong = strings.Repeat("b", len(generation))
	}
	require.False(t, LocalOrigin(t.Context(), worktrees, linked, wrong))
	local, reason = SourceLocalAtGeneration(t.Context(), linked, wrong)
	require.False(t, local, reason)
	local, reason = SourceLocalAtGeneration(t.Context(), linked, generation)
	require.True(t, local, reason)
}

func TestCheckpointBaseMustBeInLocalDefaultHistory(t *testing.T) {
	repo, _ := checkpointFixture(t)
	g := git.NewOffline(t.Context(), repo.Path, nil)
	base, err := g.RunCommand("rev-parse", "HEAD")
	require.NoError(t, err)
	base = strings.TrimSpace(base)
	require.NoError(t, repo.run("update-ref", "refs/kwt/origin/default", base))
	trusted, reason := BaseInDefaultHistory(t.Context(), repo.Path, base)
	require.True(t, trusted, reason)
	require.NoError(t, repo.run("commit", "--allow-empty", "-m", "ahead"))
	ahead, err := g.RunCommand("rev-parse", "HEAD")
	require.NoError(t, err)
	trusted, reason = BaseInDefaultHistory(t.Context(), repo.Path, strings.TrimSpace(ahead))
	require.False(t, trusted)
	require.NotEmpty(t, reason)
}

func TestCheckpointStoreOriginProof(t *testing.T) {
	repo, dir := checkpointFixture(t)
	local := func(base string) (bool, string, error) { return true, "", nil }
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "trusted", local)
	require.NoError(t, err)
	opened, err := OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	require.True(t, opened.Local)
	raw, err := ReadHandoff(t.Context(), repo.Path, saved.Path)
	require.NoError(t, err)
	require.False(t, raw.Local)
	require.NoError(t, os.WriteFile(filepath.Join(dir, saved.ID+".origin"), []byte(strings.Repeat("0", 64)), 0600))
	opened, err = OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	require.False(t, opened.Local)
}

func TestCheckpointVerifyRejectsStagedEdits(t *testing.T) {
	repo, dir := checkpointFixture(t)
	item, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), repo.Path)
	require.NoError(t, err)
	target := filepath.Join(t.TempDir(), "target")
	require.NoError(t, repo.run("worktree", "add", "-b", "verify-target", target))
	require.NoError(t, item.Apply(t.Context(), target))
	require.NoError(t, item.Verify(t.Context(), target, expected))
	g := git.NewOffline(t.Context(), target, nil)
	_, err = g.RunCommand("add", "README.md")
	require.NoError(t, err)
	require.ErrorContains(t, item.Verify(t.Context(), target, expected), "staged changes")
}

func TestCheckpointVerifyScopedToRestoredPaths(t *testing.T) {
	repo, dir := checkpointFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "lock.json"), []byte("base\n"), 0600))
	require.NoError(t, repo.run("add", "lock.json"))
	require.NoError(t, repo.run("commit", "-m", "lockfile"))
	item, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), repo.Path)
	require.NoError(t, err)
	target := filepath.Join(t.TempDir(), "target")
	require.NoError(t, repo.run("worktree", "add", "-b", "scoped-target", target))
	require.NoError(t, item.Apply(t.Context(), target))
	g := git.NewOffline(t.Context(), target, nil)
	require.NoError(t, os.WriteFile(filepath.Join(target, "lock.json"), []byte("rewritten\n"), 0600))
	require.NoError(t, item.Verify(t.Context(), target, expected))
	_, err = g.RunCommand("add", "lock.json")
	require.NoError(t, err)
	require.NoError(t, item.Verify(t.Context(), target, expected))
	_, err = g.RunCommand("update-index", "--assume-unchanged", "lock.json")
	require.NoError(t, err)
	require.NoError(t, item.Verify(t.Context(), target, expected))
	require.NoError(t, os.Remove(filepath.Join(target, "README.md")))
	require.ErrorContains(t, item.Verify(t.Context(), target, expected), "differs")
	_, err = g.RunCommand("checkout", "--", "README.md")
	require.NoError(t, err)
	require.ErrorContains(t, item.Verify(t.Context(), target, expected), "differs")
}

func TestCheckpointCopiesDoNotOverwrite(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "config"), []byte("source"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dst, "config"), []byte("keep"), 0600))
	require.NotEmpty(t, copyFileMatchesInRoot(src, dst, []string{"config"}, true))
	data, err := os.ReadFile(filepath.Join(dst, "config"))
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
}

func TestCheckpointCopyRejectsSymlinkDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires symlinks")
	}
	src, dst := t.TempDir(), t.TempDir()
	inside := filepath.Join(dst, "real")
	require.NoError(t, os.Mkdir(inside, 0700))
	require.NoError(t, os.Mkdir(filepath.Join(src, "dir"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(src, "dir", "config"), []byte("source"), 0600))
	require.NoError(t, os.Symlink("real", filepath.Join(dst, "dir")))
	require.NotEmpty(t, copyFileMatchesInRoot(src, dst, []string{filepath.Join("dir", "config")}, true))
	require.NoFileExists(t, filepath.Join(inside, "config"))
}

func TestCheckpointCopyOverlapSkipsTrackedFiles(t *testing.T) {
	repo, _ := checkpointFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "local-config"), []byte("local"), 0600))
	m := New(git.NewWithContext(t.Context(), repo.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"README.md", "local-config"}}}})
	matches, err := m.CheckCopyOverlap(t.Context(), "HEAD", nil)
	require.NoError(t, err)
	require.Equal(t, []string{"local-config"}, matches)
}

func TestCheckpointCopyOverlappingPatternsCopiesOnce(t *testing.T) {
	repo, _ := checkpointFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, ".env"), []byte("fixture config"), 0600))
	m := New(git.NewWithContext(t.Context(), repo.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{".env", ".env*"}}}})
	matches, err := m.CheckCopyOverlap(t.Context(), "HEAD", nil)
	require.NoError(t, err)
	require.Equal(t, []string{".env"}, matches)
	dst := t.TempDir()
	require.NoError(t, m.RunCheckpointSetup(t.Context(), "fixture", dst, matches, func() error { return nil }))
	data, err := os.ReadFile(filepath.Join(dst, ".env"))
	require.NoError(t, err)
	require.Equal(t, "fixture config", string(data))
}

func TestCheckpointLocalAheadReportsDefaultHistoryReason(t *testing.T) {
	repo, dir := checkpointFixture(t)
	g := git.NewOffline(t.Context(), repo.Path, nil)
	base, err := g.RunCommand("rev-parse", "HEAD")
	require.NoError(t, err)
	require.NoError(t, repo.run("update-ref", "refs/kwt/origin/default", strings.TrimSpace(base)))
	require.NoError(t, repo.run("commit", "--allow-empty", "-m", "local ahead"))
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "ahead", func(base string) (bool, string, error) {
		ok, why := BaseInDefaultHistory(t.Context(), repo.Path, base)
		return ok, why, nil
	})
	require.NoError(t, err)
	require.Contains(t, saved.OriginReason, "default history")
	opened, err := OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	trusted, reason := opened.Trust(t.Context(), repo.Path)
	require.False(t, trusted)
	require.Contains(t, reason, "default history")
}

func TestCheckpointCopyOverlapRejectsRestoredFiles(t *testing.T) {
	repo, _ := checkpointFixture(t)
	m := New(git.NewWithContext(t.Context(), repo.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"README.md"}}}})
	_, err := m.CheckCopyOverlap(t.Context(), "HEAD", []string{"readme.MD"})
	require.ErrorContains(t, err, "README.md")
}

func TestCheckpointSetupStopsAfterFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	repo, _ := checkpointFixture(t)
	dst := t.TempDir()
	m := New(git.NewWithContext(t.Context(), repo.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", SetupCommands: []string{"exit 1", "touch SECOND"}}}})
	err := m.RunCheckpointSetup(t.Context(), "test", dst, nil, func() error { return nil })
	require.Error(t, err)
	require.NoFileExists(t, filepath.Join(dst, "SECOND"))
}

func TestCheckpointVerifyIntentToAddAndHiddenEntries(t *testing.T) {
	repo, dir := checkpointFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "new"), []byte("new content\n"), 0600))
	require.NoError(t, repo.run("add", "new"))
	item, err := SaveCheckpoint(t.Context(), repo.Path, dir, "draft", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), repo.Path)
	require.NoError(t, err)
	dst := filepath.Join(t.TempDir(), "fork")
	require.NoError(t, repo.run("worktree", "add", "-b", "newfile", dst))
	require.NoError(t, item.Apply(t.Context(), dst))
	require.NoError(t, item.Verify(t.Context(), dst, expected))
	g := git.NewOffline(t.Context(), dst, nil)
	_, err = g.RunCommand("update-index", "--assume-unchanged", "README.md")
	require.NoError(t, err)
	require.ErrorContains(t, item.Verify(t.Context(), dst, expected), "hidden")
}

func TestCheckpointConcurrentOriginKeys(t *testing.T) {
	repo, dir := checkpointFixture(t)
	const n = 6
	results := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "parallel", func(string) (bool, string, error) { return true, "", nil })
			if err == nil {
				var item *Checkpoint
				item, err = OpenCheckpoint(dir, saved.ID)
				if err == nil && !item.Local {
					err = errors.New("origin record not verified")
				}
			}
			results <- err
		}()
	}
	for i := 0; i < n; i++ {
		require.NoError(t, <-results)
	}
	key, err := os.ReadFile(filepath.Join(dir, ".origin-key"))
	require.NoError(t, err)
	require.Len(t, key, 32)
}
func TestCheckpointInvalidOriginKeyIsNotReplaced(t *testing.T) {
	repo, dir := checkpointFixture(t)
	key := filepath.Join(dir, ".origin-key")
	require.NoError(t, os.WriteFile(key, nil, 0600))
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "bad key", func(string) (bool, string, error) { return true, "", nil })
	require.NoError(t, err)
	require.False(t, saved.Local)
	require.Contains(t, saved.OriginReason, ".origin-key")
	contents, err := os.ReadFile(key)
	require.NoError(t, err)
	require.Empty(t, contents)
}

func TestCheckpointSetupRejectsInvalidTemplate(t *testing.T) {
	repo, _ := checkpointFixture(t)
	m := New(git.NewWithContext(t.Context(), repo.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", SetupCommands: []string{"echo {{.Unknown}}"}}}})
	err := m.RunCheckpointSetup(t.Context(), "test", t.TempDir(), nil, func() error { return nil })
	require.ErrorContains(t, err, "setup command template")
}

func TestCheckpointTrustRechecksDefaultHistory(t *testing.T) {
	repo, dir := checkpointFixture(t)
	g := git.NewOffline(t.Context(), repo.Path, nil)
	base, err := g.RunCommand("rev-parse", "HEAD")
	require.NoError(t, err)
	base = strings.TrimSpace(base)
	require.NoError(t, repo.run("update-ref", "refs/kwt/origin/default", base))
	item, err := SaveCheckpoint(t.Context(), repo.Path, dir, "snapshot", func(string) (bool, string, error) { return true, "", nil })
	require.NoError(t, err)
	opened, err := OpenCheckpoint(dir, item.ID)
	require.NoError(t, err)
	trusted, reason := opened.Trust(t.Context(), repo.Path)
	require.True(t, trusted, reason)
	require.NoError(t, repo.run("checkout", "--orphan", "other-history"))
	require.NoError(t, repo.run("commit", "--allow-empty", "-m", "unrelated"))
	unrelated, err := g.RunCommand("rev-parse", "HEAD")
	require.NoError(t, err)
	require.NoError(t, repo.run("update-ref", "refs/kwt/origin/default", strings.TrimSpace(unrelated)))
	trusted, reason = opened.Trust(t.Context(), repo.Path)
	require.False(t, trusted)
	require.Contains(t, reason, "default history")
}

func TestCheckpointVerifyAddedFileSHA256(t *testing.T) {
	root := t.TempDir()
	g := git.NewOffline(t.Context(), root, nil)
	if _, err := g.RunCommand("init", "--object-format=sha256", "-b", "main"); err != nil {
		t.Skip("Git lacks SHA-256 repository support")
	}
	_, err := g.RunCommand("config", "user.name", "Fixture")
	require.NoError(t, err)
	_, err = g.RunCommand("config", "user.email", "fixture@example.invalid")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "base"), []byte("base"), 0600))
	_, err = g.RunCommand("add", "base")
	require.NoError(t, err)
	_, err = g.RunCommand("commit", "-m", "fixture")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "added"), []byte("saved"), 0600))
	_, err = g.RunCommand("add", "added")
	require.NoError(t, err)
	item, err := SaveCheckpoint(t.Context(), root, t.TempDir(), "sha256", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), root)
	require.NoError(t, err)
	dst := filepath.Join(t.TempDir(), "fork")
	_, err = g.RunCommand("worktree", "add", "-b", "fork", dst)
	require.NoError(t, err)
	require.NoError(t, item.Apply(t.Context(), dst))
	require.NoError(t, item.Verify(t.Context(), dst, expected))
}

func TestCheckpointDropInterleavedWithOpen(t *testing.T) {
	repo, dir := checkpointFixture(t)
	item, err := SaveCheckpoint(t.Context(), repo.Path, dir, "snapshot", func(string) (bool, string, error) { return true, "", nil })
	require.NoError(t, err)
	// Windows cannot delete a file another handle holds open, so only other
	// systems check that an earlier reader keeps the dropped bundle's contents.
	var held *os.File
	if runtime.GOOS != "windows" {
		held, err = os.Open(item.Path)
		require.NoError(t, err)
		defer held.Close()
	}
	_, err = openCheckpoint(dir, item.ID, func() { require.NoError(t, DropCheckpoint(dir, item.ID)) })
	require.ErrorContains(t, err, "checkpoint not found")
	if held == nil {
		return
	}
	b, err := readBundle(held)
	require.NoError(t, err)
	require.Equal(t, item.digest, b.digest)
	require.Equal(t, item.patch, b.patch)
}

func TestCheckpointOriginRecordsCannotBeTransferred(t *testing.T) {
	repo, dir := checkpointFixture(t)
	local := func(string) (bool, string, error) { return true, "", nil }
	first, err := SaveCheckpoint(t.Context(), repo.Path, dir, "same", local)
	require.NoError(t, err)
	second, err := SaveCheckpoint(t.Context(), repo.Path, dir, "same", local)
	require.NoError(t, err)
	proof, err := os.ReadFile(filepath.Join(dir, first.ID+".origin"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, second.ID+".origin"), proof, 0600))
	got, err := OpenCheckpoint(dir, second.ID)
	require.NoError(t, err)
	require.False(t, got.Local)
	other := t.TempDir()
	data, err := os.ReadFile(first.Path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(other, first.ID+".kwt"), data, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(other, first.ID+".origin"), proof, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(other, ".origin-key"), bytes.Repeat([]byte{1}, 32), 0600))
	got, err = OpenCheckpoint(other, first.ID)
	require.NoError(t, err)
	require.False(t, got.Local)
}
func TestCheckpointSweepsOnlyOldOrphanRecords(t *testing.T) {
	repo, dir := checkpointFixture(t)
	old, recent := filepath.Join(dir, "old.origin"), filepath.Join(dir, "recent.origin")
	require.NoError(t, os.WriteFile(old, []byte("old"), 0600))
	require.NoError(t, os.WriteFile(recent, []byte("new"), 0600))
	when := time.Unix(1, 0)
	require.NoError(t, os.Chtimes(old, when, when))
	future := time.Now().Add(24 * time.Hour)
	require.NoError(t, os.Chtimes(recent, future, future))
	_, err := SaveCheckpoint(t.Context(), repo.Path, dir, "snapshot", nil)
	require.NoError(t, err)
	require.NoFileExists(t, old)
	require.FileExists(t, recent)
}

func TestCheckpointVerifyCRLF(t *testing.T) {
	repo, dir := checkpointFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, ".gitattributes"), []byte("* text=auto eol=crlf\n"), 0600))
	require.NoError(t, repo.run("add", ".gitattributes"))
	require.NoError(t, repo.run("commit", "-m", "attributes"))
	saved := []byte("first\r\nsecond\r\n")
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "README.md"), saved, 0600))
	item, err := SaveCheckpoint(t.Context(), repo.Path, dir, "crlf", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), repo.Path)
	require.NoError(t, err)
	dst := filepath.Join(t.TempDir(), "fork")
	require.NoError(t, repo.run("worktree", "add", "-b", "crlf-fork", dst))
	require.NoError(t, item.Apply(t.Context(), dst))
	require.NoError(t, item.Verify(t.Context(), dst, expected))
	got, err := os.ReadFile(filepath.Join(dst, "README.md"))
	require.NoError(t, err)
	require.Equal(t, saved, got)
}

func TestCheckpointVerifySeesEditWithUnchangedStat(t *testing.T) {
	repo, dir := checkpointFixture(t)
	// Ignore the stat fields that an apply cannot keep identical.
	require.NoError(t, repo.run("config", "core.checkStat", "minimal"))
	require.NoError(t, repo.run("config", "core.trustCtime", "false"))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "README.md"), []byte("# Test Repositorz\n"), 0o644))
	item, err := SaveCheckpoint(t.Context(), repo.Path, dir, "same-size", nil)
	require.NoError(t, err)
	expected, err := item.CheckFork(t.Context(), repo.Path)
	require.NoError(t, err)
	target := filepath.Join(t.TempDir(), "target")
	require.NoError(t, repo.run("worktree", "add", "-b", "same-stat-target", target))
	// Give the checkout an old mtime recorded in its index, as one made in an
	// earlier second would have. A same-size edit that keeps that mtime then
	// matches Git's cached stat, as it does where files have no inode.
	readme := filepath.Join(target, "README.md")
	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(readme, old, old))
	_, err = git.NewOffline(t.Context(), target, nil).RunCommand("update-index", "--refresh")
	require.NoError(t, err)
	require.NoError(t, item.Apply(t.Context(), target))
	require.NoError(t, os.Chtimes(readme, old, old))
	require.NoError(t, item.Verify(t.Context(), target, expected))
}
