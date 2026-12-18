package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/herdrcore"
	appworktree "go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

func reviewTemporaryRun(ctx context.Context, cfg *models.Config, file string, remove bool) TemporaryDecision {
	return (&TemporaryReviewer{}).ReviewTemporaryRun(ctx, cfg, file, remove)
}

func temporaryRecoveryFixture(t *testing.T) (string, appworktree.TemporaryLease, string) {
	t.Helper()
	repo, _ := removalRepository(t, "existing")
	home, tmp := t.TempDir(), t.TempDir()
	t.Setenv("KWT_HOME", home)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	checkout, err := appworktree.CreateTemporary(t.Context(), git.NewWithContext(t.Context(), repo), "HEAD", false)
	require.NoError(t, err)
	dir, err := appworktree.TemporaryLeaseDir()
	require.NoError(t, err)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	file := filepath.Join(dir, files[0].Name())
	lease, err := appworktree.ReadTemporaryLease(file)
	require.NoError(t, err)
	lease.RunnerPID = 2147483647
	lease.State = "exited"
	child := exec.CommandContext(t.Context(), "true")
	require.NoError(t, child.Start())
	childPID := int32(child.Process.Pid)
	childIdentity, ok := daemon.ReadProcessIdentity(int(childPID))
	require.True(t, ok)
	require.NoError(t, child.Wait())
	lease.ChildPID = childPID
	lease.ChildIdentity = childIdentity
	require.NoError(t, lease.Write(dir))
	require.Equal(t, checkout.Path(), lease.Path)
	return file, lease, repo
}

func TestTemporaryRecoveryRefusals(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"dirty", "dirty_worktree"}, {"ignored", "dirty_worktree"}, {"attached", "temporary_checkout_attached"}, {"head", "head_changed"}, {"locked", "locked_worktree"}, {"retained", "temporary_run_retained"}, {"identity", "path_unavailable"}, {"creating", "temporary_creation_incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, l, repo := temporaryRecoveryFixture(t)
			switch tc.name {
			case "dirty":
				require.NoError(t, os.WriteFile(filepath.Join(l.Path, "unsaved"), []byte("keep"), 0600))
			case "ignored":
				require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "info", "exclude"), []byte("output\n"), 0600))
				require.NoError(t, os.WriteFile(filepath.Join(l.Path, "output"), []byte("keep"), 0600))
			case "attached":
				runRemovalGit(t, l.Path, "switch", "-c", "saved")
			case "head":
				runRemovalGit(t, l.Path, "commit", "--allow-empty", "-m", "saved")
			case "locked":
				runRemovalGit(t, repo, "worktree", "lock", l.Path)
			case "retained":
				l.Retained = true
				require.NoError(t, l.Write(filepath.Dir(file)))
			case "identity":
				l.DirectoryID = "different"
				require.NoError(t, l.Write(filepath.Dir(file)))
			case "creating":
				l.State = "creating"
				require.NoError(t, l.Write(filepath.Dir(file)))
				repoGit := git.NewWithContext(t.Context(), repo)
				sharedRepo, err := repoGit.WorktreeRepository(t.Context(), nil)
				require.NoError(t, err)
				state, err := sharedRepo.ObserveRegistration(t.Context(), l.Path, appworktree.TemporaryIdentityFile)
				require.NoError(t, err)
				require.NoError(t, os.Remove(filepath.Join(state.GitDir, appworktree.TemporaryIdentityFile)))
			}
			got := reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
			require.Equal(t, tc.reason, got.Reason, got.Message)
			require.DirExists(t, l.Path)
			require.FileExists(t, file)
		})
	}
}

func TestTemporaryRecoveryMissingLockedCheckout(t *testing.T) {
	file, lease, repo := temporaryRecoveryFixture(t)
	runRemovalGit(t, repo, "worktree", "lock", lease.Path)
	require.NoError(t, os.RemoveAll(lease.Path))
	for _, remove := range []bool{false, true} {
		got := reviewTemporaryRun(t.Context(), &models.Config{}, file, remove)
		require.Equal(t, "locked_worktree", got.Reason, got.Message)
		require.FileExists(t, file)
	}
}

func TestTemporaryRecoveryMissingCheckoutRetry(t *testing.T) {
	file, l, repo := temporaryRecoveryFixture(t)
	require.NoError(t, os.RemoveAll(l.Path))
	cfg := &models.Config{}
	cfg.Workspace.CoreSocket = filepath.Join(t.TempDir(), "missing.sock")
	got := reviewTemporaryRun(t.Context(), cfg, file, true)
	require.Equal(t, "protected_endpoint_inventory_incomplete", got.Reason, got.Message)
	sharedRepo, err := git.NewWithContext(t.Context(), repo).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	state, err := sharedRepo.ObserveRegistration(t.Context(), l.Path, appworktree.TemporaryIdentityFile)
	require.NoError(t, err)
	require.NotEmpty(t, state.GitDir)
	require.FileExists(t, file)
	got = reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "removed", got.Reason, got.Message)
	require.NoFileExists(t, file)
	require.NoDirExists(t, filepath.Dir(l.Path))
}

func TestTemporaryRecoveryAbsentParentRetry(t *testing.T) {
	file, l, repo := temporaryRecoveryFixture(t)
	require.NoError(t, os.RemoveAll(l.Path))
	runRemovalGit(t, repo, "worktree", "prune")
	require.NoError(t, os.Remove(filepath.Dir(l.Path)))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "removed", got.Reason, got.Message)
	require.NoFileExists(t, file)
}

func TestTemporaryRecoveryMissingCheckoutLiveCore(t *testing.T) {
	fake := herdrcore.StartFakeCore(t)
	file, l, repo := temporaryRecoveryFixture(t)
	core := herdrcore.NewCore(fake.Socket(), nil)
	_, err := core.Establish(t.Context(), herdrcore.Workspace{Directory: l.Path, Generation: l.RunID, Identifier: "temporary-test"}, "")
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(l.Path))
	cfg := &models.Config{}
	cfg.Workspace.CoreSocket = fake.Socket()
	for _, remove := range []bool{false, true} {
		got := reviewTemporaryRun(t.Context(), cfg, file, remove)
		require.Equal(t, "protected_session_live", got.Reason, got.Message)
		sharedRepo, err := git.NewWithContext(t.Context(), repo).WorktreeRepository(t.Context(), nil)
		require.NoError(t, err)
		state, err := sharedRepo.ObserveRegistration(t.Context(), l.Path, appworktree.TemporaryIdentityFile)
		require.NoError(t, err)
		require.NotEmpty(t, state.GitDir)
		require.DirExists(t, filepath.Dir(l.Path))
		require.FileExists(t, file)
	}
}

func TestTemporaryRecoveryNonemptyParentRetry(t *testing.T) {
	file, l, repo := temporaryRecoveryFixture(t)
	require.NoError(t, os.RemoveAll(l.Path))
	runRemovalGit(t, repo, "worktree", "prune")
	extra := filepath.Join(filepath.Dir(l.Path), "important")
	require.NoError(t, os.WriteFile(extra, []byte("preserve"), 0600))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "cleanup_incomplete", got.Reason, got.Message)
	require.FileExists(t, file)
	require.FileExists(t, extra)
	require.NoError(t, os.Remove(extra))
	got = reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "removed", got.Reason, got.Message)
	require.NoFileExists(t, file)
}

func TestTemporaryRecoveryProcessIdentity(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(l.Path, "unsaved"), []byte("keep"), 0600))
	l.RunnerPID = int32(os.Getpid())
	require.NoError(t, l.Write(filepath.Dir(file)))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, false)
	require.Equal(t, "temporary_run_active", got.Reason, got.Message)
	// Change only the creation component, preserving the identity's scope.
	identity := string(l.RunnerIdentity)
	var prefix, number string
	if i := strings.LastIndex(identity, ":"); i >= 0 {
		prefix, number = identity[:i+1], identity[i+1:]
	} else {
		number = identity
	}
	n, err := strconv.ParseUint(number, 10, 64)
	require.NoError(t, err)
	l.RunnerIdentity = daemon.ProcessIdentity(prefix + strconv.FormatUint(n+1, 10))
	require.NoError(t, l.Write(filepath.Dir(file)))
	got = reviewTemporaryRun(t.Context(), &models.Config{}, file, false)
	require.Equal(t, "dirty_worktree", got.Reason, got.Message)
}

func TestTemporaryRecoveryPreviewPreservesArtifacts(t *testing.T) {
	file, l, repo := temporaryRecoveryFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(l.Path, "unsaved"), []byte("keep"), 0600))
	before, err := os.ReadFile(file)
	require.NoError(t, err)
	sharedRepo, err := git.NewWithContext(t.Context(), repo).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	registration, err := sharedRepo.ObserveRegistration(t.Context(), l.Path, appworktree.TemporaryIdentityFile)
	require.NoError(t, err)
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, false)
	require.Equal(t, "dirty_worktree", got.Reason, got.Message)
	after, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, before, after)
	again, err := sharedRepo.ObserveRegistration(t.Context(), l.Path, appworktree.TemporaryIdentityFile)
	require.NoError(t, err)
	require.Equal(t, registration, again)
	data, err := os.ReadFile(filepath.Join(l.Path, "unsaved"))
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
}

func TestTemporaryRecoveryBusyRepository(t *testing.T) {
	file, l, repo := temporaryRecoveryFixture(t)
	sharedRepo, err := git.NewWithContext(t.Context(), repo).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- sharedRepo.WithLock(t.Context(), func(*shared.Scope) error { close(held); <-release; return nil })
	}()
	<-held
	defer func() { close(release); require.NoError(t, <-done) }()
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	got := reviewTemporaryRun(ctx, &models.Config{}, file, false)
	require.Equal(t, "worktree_in_use", got.Reason, got.Message)
	require.Contains(t, got.Message, "another kwt command")
	require.DirExists(t, l.Path)
	require.FileExists(t, file)
}

func TestTemporaryRecoveryGenerationChangedAfterPreview(t *testing.T) {
	file, l, repo := temporaryRecoveryFixture(t)
	// Dirty output causes a stable, non-mutating preview on hosts with unrelated processes.
	require.NoError(t, os.WriteFile(filepath.Join(l.Path, "output"), []byte("keep"), 0600))
	preview := reviewTemporaryRun(t.Context(), &models.Config{}, file, false)
	require.Equal(t, "dirty_worktree", preview.Reason, preview.Message)
	require.NoError(t, os.Remove(filepath.Join(l.Path, "output")))
	sharedRepo, err := git.NewWithContext(t.Context(), repo).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	state, err := sharedRepo.ObserveRegistration(t.Context(), l.Path, appworktree.TemporaryIdentityFile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(state.GitDir, appworktree.TemporaryIdentityFile), []byte("00000000000000000000000000000000\n"), 0600))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "generation_changed", got.Reason, got.Message)
	require.DirExists(t, l.Path)
	require.FileExists(t, file)
	require.DirExists(t, state.GitDir)
}

func TestTemporaryRecoveryInvalidLeasePreservesCheckout(t *testing.T) {
	file, l, repo := temporaryRecoveryFixture(t)
	sharedRepo, err := git.NewWithContext(t.Context(), repo).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	before, err := sharedRepo.ObserveRegistration(t.Context(), l.Path, appworktree.TemporaryIdentityFile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, []byte("{broken"), 0600))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "path_unavailable", got.Reason, got.Message)
	require.Equal(t, file, got.File)
	require.DirExists(t, l.Path)
	require.FileExists(t, file)
	after, err := sharedRepo.ObserveRegistration(t.Context(), l.Path, appworktree.TemporaryIdentityFile)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestTemporaryRecoveryStaleRegistrationChangedMarker(t *testing.T) {
	file, l, repo := temporaryRecoveryFixture(t)
	sharedRepo, err := git.NewWithContext(t.Context(), repo).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	registration, err := sharedRepo.ObserveRegistration(t.Context(), l.Path, appworktree.TemporaryIdentityFile)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(l.Path))
	require.NoError(t, os.WriteFile(filepath.Join(registration.GitDir, appworktree.TemporaryIdentityFile), []byte("00000000000000000000000000000000\n"), 0600))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "generation_changed", got.Reason, got.Message)
	require.DirExists(t, registration.GitDir)
	require.DirExists(t, filepath.Dir(l.Path))
	require.FileExists(t, file)
}

func TestTemporaryRecoveryUnknownChild(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	l.State, l.RunnerPGID, l.ChildPID = "running", 0, 0
	require.NoError(t, l.Write(filepath.Dir(file)))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "worktree_in_use", got.Reason, got.Message)
	require.DirExists(t, l.Path)
	require.FileExists(t, file)
}

func TestTemporaryRecoveryReplacedDirectory(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	require.NoError(t, os.Rename(l.Path, l.Path+".original"))
	require.NoError(t, os.Mkdir(l.Path, 0700))
	require.NoError(t, os.Rename(filepath.Join(l.Path+".original", ".git"), filepath.Join(l.Path, ".git")))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "path_unavailable", got.Reason, got.Message)
	require.DirExists(t, l.Path)
	require.DirExists(t, l.Path+".original")
	require.FileExists(t, file)
}

func TestTemporaryRecoveryUnknownProcessIdentity(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	l.RunnerPID = int32(os.Getpid())
	l.RunnerIdentity = "unrecognizable"
	require.NoError(t, l.Write(filepath.Dir(file)))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "worktree_in_use", got.Reason, got.Message)
	require.DirExists(t, l.Path)
	require.FileExists(t, file)
}

func TestTemporaryRecoveryUnknownChildWithoutGroup(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	l.State, l.RunnerPGID, l.ChildPID = "running", 0, 0
	require.NoError(t, l.Write(filepath.Dir(file)))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, false)
	require.Equal(t, "worktree_in_use", got.Reason, got.Message)
	require.Contains(t, got.Message, "child identity is unknown")
}

func TestTemporaryReasonDoesNotMatchUnrelatedErrorText(t *testing.T) {
	reason, _ := temporaryReason(fmt.Errorf("wrapped: %w", shared.ErrCreationInProgress))
	require.Equal(t, "worktree_in_use", reason)
	reason, _ = temporaryReason(errors.New("unrelated: worktree creation in progress"))
	require.Equal(t, "path_unavailable", reason)
}

func TestTemporaryRecoveryUnknownChildRunning(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	l.State = "running"
	l.ChildPID = 0
	l.ChildIdentity = ""
	l.RunnerPGID = 0
	require.NoError(t, l.Write(filepath.Dir(file)))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "worktree_in_use", got.Reason, got.Message)
	require.Contains(t, got.Message, "child identity is unknown")
	require.DirExists(t, l.Path)
	require.FileExists(t, file)
}

func TestTemporaryRecoveryUnknownChildExited(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	l.State = "exited"
	l.ChildPID = 0
	l.ChildIdentity = ""
	l.RunnerPGID = 0
	require.NoError(t, l.Write(filepath.Dir(file)))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "worktree_in_use", got.Reason, got.Message)
	require.Contains(t, got.Message, "child identity is unknown")
	require.DirExists(t, l.Path)
	require.FileExists(t, file)
}

func TestTemporaryRecoveryMissingCheckoutUnknownChild(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	l.State = "running"
	l.ChildPID = 0
	l.ChildIdentity = ""
	l.RunnerPGID = 0
	require.NoError(t, l.Write(filepath.Dir(file)))
	require.NoError(t, os.RemoveAll(l.Path))
	for _, remove := range []bool{false, true} {
		got := reviewTemporaryRun(t.Context(), &models.Config{}, file, remove)
		require.Equal(t, "worktree_in_use", got.Reason, got.Message)
		require.Contains(t, got.Message, "child identity is unknown")
		require.DirExists(t, filepath.Dir(l.Path))
		require.FileExists(t, file)
	}
}

func TestTemporaryRecoveryKeepBeforeCreation(t *testing.T) {
	repo, _ := removalRepository(t, "existing")
	home, tmp := t.TempDir(), t.TempDir()
	t.Setenv("KWT_HOME", home)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	checkout, err := appworktree.CreateTemporary(t.Context(), git.NewWithContext(t.Context(), repo), "HEAD", true)
	require.NoError(t, err)
	dir, err := appworktree.TemporaryLeaseDir()
	require.NoError(t, err)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	file := filepath.Join(dir, files[0].Name())
	lease, err := appworktree.ReadTemporaryLease(file)
	require.NoError(t, err)
	require.True(t, lease.Retained)
	lease.RunnerPID = 2147483647
	lease.State = "exited"
	child := exec.CommandContext(t.Context(), "true")
	require.NoError(t, child.Start())
	childPID := int32(child.Process.Pid)
	childIdentity, ok := daemon.ReadProcessIdentity(int(childPID))
	require.True(t, ok)
	require.NoError(t, child.Wait())
	lease.ChildPID = childPID
	lease.ChildIdentity = childIdentity
	require.NoError(t, lease.Write(dir))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, false)
	require.Equal(t, "temporary_run_retained", got.Reason, got.Message)
	require.DirExists(t, checkout.Path())
	require.FileExists(t, file)
}

func TestTemporaryRecoveryDeadChildDeadGroupRecovers(t *testing.T) {
	file, l, _ := temporaryRecoveryFixture(t)
	l.State = "exited"
	l.RunnerPGID = 0
	require.NotZero(t, l.ChildPID)
	require.NoError(t, l.Write(filepath.Dir(file)))
	got := reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	require.Equal(t, "removed", got.Reason, got.Message)
	require.NoFileExists(t, file)
}

func TestTemporaryRecoveryPreservesMaskedTrackedEdits(t *testing.T) {
	testTemporaryRecoveryMaskedEdits(t, false, "--skip-worktree")
}

func TestTemporaryRecoveryPreservesAssumeUnchangedEdits(t *testing.T) {
	testTemporaryRecoveryMaskedEdits(t, false, "--assume-unchanged")
}

func TestTemporaryRecoveryPreservesEditsAfterSourceReplacement(t *testing.T) {
	testTemporaryRecoveryMaskedEdits(t, true, "--skip-worktree")
}

func testTemporaryRecoveryMaskedEdits(t *testing.T, replaceSource bool, flag string) {
	t.Helper()
	file, lease, _ := temporaryRecoveryFixture(t)
	changed := filepath.Join(lease.Path, "README.md")
	contents := []byte("existing valuable unsaved change\n")
	require.NoError(t, os.WriteFile(changed, contents, 0600))
	status := func() string {
		cmd := exec.CommandContext(t.Context(), "git", "status", "--porcelain", "--ignored")
		cmd.Dir = lease.Path
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return string(out)
	}
	require.Contains(t, status(), "README.md")
	if replaceSource {
		original := lease.CommonDir + ".original"
		require.NoError(t, os.Rename(lease.CommonDir, original))
		cp := exec.CommandContext(t.Context(), "cp", "-R", original, lease.CommonDir)
		out, err := cp.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	runRemovalGit(t, lease.Path, "update-index", flag, "README.md")
	require.Empty(t, status(), "fixture must hide the modification from Git status")
	id, err := appworktree.TemporaryDirectoryID(lease.Path)
	require.NoError(t, err)
	require.Equal(t, lease.DirectoryID, id)
	preview := reviewTemporaryRun(t.Context(), &models.Config{}, file, false)
	result := reviewTemporaryRun(t.Context(), &models.Config{}, file, true)
	if preview.Reason == "would_remove" || result.Reason == "removed" {
		t.Errorf("modified checkout must be skipped: preview=%s removal=%s", preview.Reason, result.Reason)
	}
	got, err := os.ReadFile(changed)
	if err != nil {
		t.Errorf("modified file must be preserved: %v", err)
	} else if string(got) != string(contents) {
		t.Errorf("modified file content changed: %q", got)
	}
}
