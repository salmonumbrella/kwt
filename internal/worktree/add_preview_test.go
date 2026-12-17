package worktree

import (
	"fmt"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/filesystem"
	gitadapter "go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/template"
	"go.kenn.io/kwt/pkg/models"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAddPreviewSwappedLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require privileges")
	}
	src, dst, out := t.TempDir(), t.TempDir(), t.TempDir()
	name := "local.env"
	require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte("local"), 0600))
	require.NoError(t, os.Symlink(filepath.Join(out, name), filepath.Join(dst, name)))
	errs := writeCopies(src, dst, planCopies(filesystem.NewStandardFileSystem(), src, []string{"*.env"}, map[string]string{}))
	require.NotEmpty(t, errs)
	require.NoFileExists(t, filepath.Join(out, name))
}

func TestCopyPlannedSwap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require privileges")
	}
	src, dst, out := t.TempDir(), t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(src, "config"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "config", "local.env"), []byte("local"), 0600))
	decisions := planCopies(filesystem.NewStandardFileSystem(), src, []string{"config/*.env"}, map[string]string{})
	require.NoError(t, os.Symlink(out, filepath.Join(dst, "config")))
	require.NotEmpty(t, writeCopies(src, dst, decisions))
	require.NoFileExists(t, filepath.Join(out, "local.env"))
}

func TestPlanCopiesTrackedDestinations(t *testing.T) {
	src := t.TempDir()
	for _, name := range []string{"plain", "tracked", "link/item", "parent/item", "dir", "sub/item", "submodule"} {
		full := filepath.Join(src, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0755))
		require.NoError(t, os.WriteFile(full, []byte("x"), 0600))
	}
	tracked := map[string]string{"tracked": "100644", "link": "120000", "parent": "100644", "dir": "040000", "sub": "160000", "submodule": "160000"}
	decisions := planCopies(filesystem.NewStandardFileSystem(), src, []string{"**", "plain", "missing*", "["}, tracked)
	got := map[string]string{}
	for _, d := range decisions {
		if d.Path != "" && d.Reason != "duplicate" {
			got[d.Path] = d.Reason
		}
	}
	require.Equal(t, map[string]string{"plain": "new_file", "tracked": "tracked_destination", "link/item": "symlink_destination", "parent/item": "parent_is_file", "dir": "destination_is_directory", "sub/item": "submodule_destination", "submodule": "submodule_destination"}, got)
	require.Equal(t, "duplicate", decisions[len(decisions)-3].Reason)
	require.Equal(t, "unmatched", decisions[len(decisions)-2].Reason)
	require.Equal(t, "invalid_glob", decisions[len(decisions)-1].Reason)
	require.Equal(t, "base_unknown", planCopies(filesystem.NewStandardFileSystem(), src, []string{"plain"}, nil)[0].Reason)
}

func TestReadCheckoutTreeRequiresCheckoutRoot(t *testing.T) {
	repo := NewTestRepository(t)
	linked := filepath.Join(t.TempDir(), "linked")
	gitOutput(t, repo.Path, "worktree", "add", "-b", "preview-test", linked)
	tree, err := readCheckoutTree(t.Context(), linked)
	require.NoError(t, err)
	require.NotEmpty(t, tree)
	sub := filepath.Join(linked, "sub")
	require.NoError(t, os.Mkdir(sub, 0755))
	_, err = readCheckoutTree(t.Context(), sub)
	require.ErrorContains(t, err, "destination is not a checkout root")
	unborn := filepath.Join(t.TempDir(), "unborn")
	require.NoError(t, os.Mkdir(unborn, 0755))
	gitOutput(t, unborn, "init")
	_, err = readCheckoutTree(t.Context(), unborn)
	require.Error(t, err)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "local.env"), []byte("x"), 0600))
	manager := New(gitadapter.NewWithContext(t.Context(), repo.Path), &models.Config{})
	require.NotEmpty(t, manager.copyFilesInCheckout(t.Context(), src, unborn, []string{"*.env"}))
	require.NoFileExists(t, filepath.Join(unborn, "local.env"))
	require.NotEmpty(t, manager.copyFilesInCheckout(t.Context(), src, sub, []string{"*.env"}))
	require.NoFileExists(t, filepath.Join(sub, "local.env"))
}

func TestRenderedSetupCountsRunnableCommands(t *testing.T) {
	commands := []string{" ", "{{if .Branch}}  {{end}}", " echo hello ", "echo {{.Missing}}"}
	run, failed := renderedSetup(commands, &template.TemplateData{Branch: "x"})
	require.Equal(t, []string{"echo hello"}, run)
	require.Len(t, failed, 1)
}

func TestPreviewUnknownBase(t *testing.T) {
	repo := NewTestRepository(t)
	gitOutput(t, repo.Path, "checkout", "--detach")
	gitOutput(t, repo.Path, "branch", "-D", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "local.env"), []byte("x"), 0600))
	cfg := &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"*.env"}}}}
	manager := New(gitadapter.NewReadOnly(t.Context(), repo.Path), cfg)
	preview, err := manager.Preview(t.Context(), CreateOptions{Branch: "spike", Path: filepath.Join(t.TempDir(), "dest"), NewBranch: true}, "local.env")
	require.NoError(t, err)
	require.True(t, preview.Provisional)
	require.Equal(t, "unknown", preview.Base)
	require.Equal(t, "base_unknown", preview.Explanation.Reason)
	preview, err = manager.Preview(t.Context(), CreateOptions{Branch: "spike", Path: filepath.Join(t.TempDir(), "dest"), NewBranch: true}, ".")
	require.NoError(t, err)
	require.Equal(t, "escapes_repository", preview.Explanation.Reason)
}

func TestPreviewMatchesCreatedCopies(t *testing.T) {
	repo := NewTestRepository(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "local.env"), []byte("local"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "README.md"), []byte("local readme"), 0600))
	cfg := &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"*.env", "local.env", "README.md", "missing*", "["}, SetupCommands: []string{"echo ok", "echo PRIVATE_SENTINEL {{", "echo PRIVATE_SENTINEL {{.Nope}}"}}}}
	dst := filepath.Join(t.TempDir(), "new")
	opts := CreateOptions{Branch: "preview-created", Path: dst, NewBranch: true}
	preview, err := New(gitadapter.NewReadOnly(t.Context(), repo.Path), cfg).Preview(t.Context(), opts, "local.env")
	require.NoError(t, err)
	require.Equal(t, []PreviewRule{
		{Rule: 1, Matches: 1, Paths: map[string]int{"new_file": 1}},
		{Rule: 2, Matches: 1, Paths: map[string]int{"duplicate": 1}},
		{Rule: 3, Matches: 1, Paths: map[string]int{"tracked_destination": 1}},
		{Rule: 4, Reason: "unmatched", Paths: map[string]int{}},
		{Rule: 5, Reason: "invalid_glob", Paths: map[string]int{}},
	}, preview.Rules)
	require.Equal(t, 2, preview.Copies)
	require.Equal(t, 1, preview.SetupCommands)
	require.Equal(t, 2, preview.SetupTemplateErrors)
	require.Equal(t, "copy", preview.Explanation.Action)
	_, err = New(gitadapter.NewWithContext(t.Context(), repo.Path), cfg).Create(t.Context(), opts)
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(dst, "local.env"))
	require.NoError(t, err)
	require.Equal(t, "local", string(data))
	data, err = os.ReadFile(filepath.Join(dst, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "local readme", string(data))
	gitOutput(t, repo.Path, "branch", "existing-test")
	dst2 := filepath.Join(t.TempDir(), "existing")
	_, err = New(gitadapter.NewWithContext(t.Context(), repo.Path), cfg).Create(t.Context(), CreateOptions{Branch: "existing-test", Path: dst2})
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(dst2, "local.env"))
}

func TestPreviewHonorsReplacementTree(t *testing.T) {
	repo := NewTestRepository(t)
	original := strings.TrimSpace(gitOutput(t, repo.Path, "rev-parse", "HEAD"))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "local.env"), []byte("base"), 0600))
	gitOutput(t, repo.Path, "add", "local.env")
	gitOutput(t, repo.Path, "commit", "-m", "replacement")
	replacement := strings.TrimSpace(gitOutput(t, repo.Path, "rev-parse", "HEAD"))
	gitOutput(t, repo.Path, "reset", "--hard", original)
	gitOutput(t, repo.Path, "replace", original, replacement)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "local.env"), []byte("local"), 0600))
	cfg := &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"*.env"}}}}
	preview, err := New(gitadapter.NewReadOnly(t.Context(), repo.Path), cfg).Preview(t.Context(), CreateOptions{Branch: "spike", Path: filepath.Join(t.TempDir(), "dest"), NewBranch: true}, "local.env")
	require.NoError(t, err)
	require.Equal(t, "tracked_destination", preview.Explanation.Reason)
}

type failingSourceStat struct {
	filesystem.FileSystemInterface
	calls int
}

func (f *failingSourceStat) Stat(name string) (os.FileInfo, error) {
	f.calls++
	if f.calls == 1 {
		return nil, os.ErrPermission
	}
	return f.FileSystemInterface.Stat(name)
}

func TestPlanCopiesFailedFirstClaimIsNotRetried(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "local.env"), []byte("x"), 0600))
	fs := &failingSourceStat{FileSystemInterface: filesystem.NewStandardFileSystem()}
	decisions := planCopies(fs, src, []string{"*.env", "local.env"}, map[string]string{})
	require.Len(t, decisions, 2)
	require.Equal(t, "source_error", decisions[0].Reason)
	require.Equal(t, "duplicate", decisions[1].Reason)
}

func TestPreviewRejectsExistingNewBranch(t *testing.T) {
	repo := NewTestRepository(t)
	gitOutput(t, repo.Path, "branch", "taken")
	m := New(gitadapter.NewReadOnly(t.Context(), repo.Path), &models.Config{})
	_, err := m.Preview(t.Context(), CreateOptions{Branch: "taken", Path: filepath.Join(t.TempDir(), "dst"), NewBranch: true}, "")
	require.ErrorContains(t, err, "branch already exists: taken")
}

func TestCopySourceConfinement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require privileges")
	}
	src, dst, outside := t.TempDir(), t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "inside"), []byte("inside"), 0600))
	require.NoError(t, os.Symlink(filepath.Join(outside, "secret"), filepath.Join(src, "escape.env")))
	require.NoError(t, os.Symlink("inside", filepath.Join(src, "internal.env")))
	decisions := planCopies(filesystem.NewStandardFileSystem(), src, []string{"*.env"}, map[string]string{})
	require.Equal(t, CopyReasonEscapesRepository, decisions[0].Reason)
	require.Equal(t, "copy", decisions[1].Action)
	require.Empty(t, writeCopies(src, dst, decisions[1:]))
	data, err := os.ReadFile(filepath.Join(dst, "internal.env"))
	require.NoError(t, err)
	require.Equal(t, "inside", string(data))
	require.NoError(t, os.Remove(filepath.Join(src, "internal.env")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "secret"), filepath.Join(src, "internal.env")))
	require.NotEmpty(t, writeCopies(src, dst, decisions[1:]))
	data, err = os.ReadFile(filepath.Join(dst, "internal.env"))
	require.NoError(t, err)
	require.Equal(t, "inside", string(data))
}

func TestTreeEntriesLarge(t *testing.T) {
	repo := NewTestRepository(t)
	blob := strings.TrimSpace(gitOutput(t, repo.Path, "rev-parse", "HEAD:README.md"))
	var input strings.Builder
	for i := 0; i < 16000; i++ {
		fmt.Fprintf(&input, "100644 blob %s\tfile-%05d-%s\n", blob, i, strings.Repeat("x", 32))
	}
	cmd := exec.CommandContext(t.Context(), "git", "mktree")
	cmd.Dir = repo.Path
	cmd.Stdin = strings.NewReader(input.String())
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	entries, err := treeEntries(gitadapter.NewReadOnly(t.Context(), repo.Path), strings.TrimSpace(string(out)))
	require.NoError(t, err)
	require.Len(t, entries, 16000)
}

func TestCopyTrackedInternalSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require privileges")
	}
	src, dst := t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(src, "link"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "link", "item"), []byte("replacement"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "config.env"), []byte("replacement"), 0600))
	require.NoError(t, os.MkdirAll(filepath.Join(dst, "shared"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dst, "shared", "item"), []byte("original item"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dst, "tracked.txt"), []byte("original file"), 0600))
	require.NoError(t, os.Symlink("shared", filepath.Join(dst, "link")))
	require.NoError(t, os.Symlink("tracked.txt", filepath.Join(dst, "config.env")))
	d := planCopies(filesystem.NewStandardFileSystem(), src, []string{"link/item", "config.env"}, map[string]string{"link": "120000", "config.env": "120000"})
	require.Len(t, d, 2)
	for _, decision := range d {
		require.Equal(t, "blocked", decision.Action)
		require.Equal(t, CopyReasonSymlinkDestination, decision.Reason)
		require.NotEmpty(t, writeCopies(src, dst, []CopyDecision{decision}))
	}
	for name, want := range map[string]string{"shared/item": "original item", "tracked.txt": "original file"} {
		data, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(name)))
		require.NoError(t, err)
		require.Equal(t, []byte(want), data)
	}
}

func TestPreviewRejectsMissingLocalBranch(t *testing.T) {
	repo := NewTestRepository(t)
	m := New(gitadapter.NewReadOnly(t.Context(), repo.Path), &models.Config{})
	opts := CreateOptions{Branch: "missing", Path: filepath.Join(t.TempDir(), "dst")}
	_, err := m.Preview(t.Context(), opts, "")
	require.ErrorContains(t, err, "branch does not exist: missing")
	opts.Source = "origin/missing"
	preview, err := m.Preview(t.Context(), opts, "")
	require.NoError(t, err)
	require.Equal(t, "unknown", preview.Base)
}

func TestPreviewReportsUnsafeSetupSkips(t *testing.T) {
	repo := NewTestRepository(t)
	gitOutput(t, repo.Path, "remote", "add", "origin", "https://example.com/owner/repo.git")
	for _, tc := range []struct{ branch, command, reason string }{
		{"bad'branch", "echo {{.Branch}}", "unsafe_branch"},
		{"safe-branch", "echo first\necho {{.Path}}", "value_after_first_line"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			gitOutput(t, repo.Path, "branch", tc.branch)
			cfg := &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", SetupUnreviewedCheckouts: true, SetupCommands: []string{tc.command}}}}
			m := New(gitadapter.NewReadOnly(t.Context(), repo.Path), cfg)
			p, err := m.Preview(t.Context(), CreateOptions{Branch: tc.branch, Path: filepath.Join(t.TempDir(), "dst")}, "")
			require.NoError(t, err)
			require.Zero(t, p.SetupCommands)
			require.Contains(t, p.Skipped, PreviewSkip{"setup_commands", tc.reason})
		})
	}
}

func TestInvalidCopyPatterns(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	for _, pattern := range []string{"../secrets", "/tmp/*.env"} {
		d := planCopies(filesystem.NewStandardFileSystem(), src, []string{pattern}, map[string]string{})
		require.Equal(t, "blocked", d[0].Action)
		require.Equal(t, CopyReasonEscapesRepository, d[0].Reason)
		require.NotEmpty(t, writeCopies(src, dst, d))
	}
}

func TestReviewPreviewConstraints(t *testing.T) {
	repo := NewTestRepository(t)
	m := New(gitadapter.NewReadOnly(t.Context(), repo.Path), &models.Config{})
	gitOutput(t, repo.Path, "branch", "feature")
	gitOutput(t, repo.Path, "branch", "occupied")
	gitOutput(t, repo.Path, "worktree", "add", filepath.Join(t.TempDir(), "other"), "occupied")
	gitOutput(t, repo.Path, "update-ref", "refs/remotes/origin/topic", "HEAD")
	gitOutput(t, repo.Path, "branch", "topic")
	gitOutput(t, repo.Path, "remote", "add", "origin", "https://example.com/repo.git")
	gitOutput(t, repo.Path, "branch", "--track", "diverged", "origin/topic")
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "change"), []byte("change"), 0600))
	gitOutput(t, repo.Path, "add", "change")
	gitOutput(t, repo.Path, "commit", "-m", "advance")
	gitOutput(t, repo.Path, "update-ref", "refs/remotes/origin/topic", "HEAD")
	for _, tc := range []struct {
		name    string
		opts    CreateOptions
		message string
	}{
		{"invalid", CreateOptions{Branch: "bad..name", NewBranch: true}, "invalid branch name"},
		{"ref conflict", CreateOptions{Branch: "feature/child", NewBranch: true}, "conflicts with refs/heads/feature"},
		{"checked out", CreateOptions{Branch: "occupied"}, "already checked out"},
		{"different upstream", CreateOptions{Branch: "topic", Source: "origin/topic"}, "different upstream"},
		{"different commit", CreateOptions{Branch: "diverged", Source: "origin/topic"}, "different commit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.Path = filepath.Join(t.TempDir(), "dst")
			_, err := m.Preview(t.Context(), tc.opts, "")
			require.ErrorContains(t, err, tc.message)
		})
	}
	dst := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dst, "occupied"), []byte("x"), 0600))
	_, err := m.Preview(t.Context(), CreateOptions{Branch: "fresh", NewBranch: true, Path: dst}, "")
	require.ErrorContains(t, err, "directory is not empty")
}
