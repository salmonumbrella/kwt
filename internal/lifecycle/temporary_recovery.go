package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/shirou/gopsutil/v4/process"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kwt/internal/git"
	appworktree "go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

type TemporaryDecision struct {
	Lease                 appworktree.TemporaryLease
	File, Reason, Message string
}

func temporarySkip(d TemporaryDecision, reason, message string) TemporaryDecision {
	d.Reason, d.Message = reason, message
	return d
}

func temporaryProcessAlive(ctx context.Context, pid int32, identity daemon.ProcessIdentity) (bool, error) {
	record := daemon.RuntimeRecord{PID: int(pid), ProcessIdentityV2: identity}
	switch daemon.RuntimeProcessScope(record) {
	case daemon.ProcessScopeGone:
		return false, nil
	case daemon.ProcessScopeLocal:
		exists, err := process.PidExistsWithContext(ctx, pid)
		if err != nil || !exists {
			return false, err
		}
		switch daemon.CompareProcessIdentity(int(pid), identity) {
		case daemon.ProcessIdentityMatch:
			return true, nil
		case daemon.ProcessIdentityMismatch:
			return false, nil
		}
	}
	return false, errors.New("process identity is unavailable")
}

func temporaryReason(err error) (string, string) {
	var te *temporaryError
	var lock *shared.LockWaitError
	var inUse *worktreeProcessConditionError
	var inaccessible *worktreeProcessInspectionError
	var cond *shared.ConditionError
	switch {
	case errors.As(err, &te):
		return te.reason, te.message
	case errors.As(err, &lock), errors.Is(err, context.DeadlineExceeded), errors.Is(err, shared.ErrCreationInProgress):
		return "worktree_in_use", "another kwt command holds this repository or is creating a worktree; retry"
	case errors.As(err, &inUse):
		return "worktree_in_use", "processes use this checkout (PIDs " + strings.Join(processIDStrings(inUse.pids), ", ") + "); stop them and retry"
	case errors.As(err, &inaccessible):
		return "worktree_in_use", "process working directories cannot be inspected (PIDs " + strings.Join(processIDStrings(inaccessible.pids), ", ") + "); stop them and retry"
	case service.IsCode(err, service.ProtectedSessionLive):
		return "protected_session_live", err.Error()
	case service.IsCode(err, service.ProtectedEndpointInventoryIncomplete):
		return "protected_endpoint_inventory_incomplete", err.Error()
	case errors.As(err, &cond):
		if cond.Reason == shared.ReasonBacklinkChanged {
			return "registration_changed", err.Error()
		}
		if cond.Reason == shared.ReasonBranchChanged {
			return "temporary_checkout_attached", "temporary checkout is now attached to a branch"
		}
		return string(cond.Reason), temporaryConditionMessage(cond)
	case errors.Is(err, shared.ErrWorktreeNotFound):
		return "generation_changed", err.Error()
	default:
		return "path_unavailable", err.Error()
	}
}

func temporaryConditionMessage(cond *shared.ConditionError) string {
	if cond.Reason == shared.ReasonDirty {
		return "temporary checkout has uncommitted or ignored files; save or remove them by hand"
	}
	return cond.Error()
}

func temporaryRequest(l appworktree.TemporaryLease) shared.RemovalRequest {
	return shared.RemovalRequest{Path: l.Path, Authority: shared.MatchingIdentity, Identity: shared.IdentityPolicy{FileName: appworktree.TemporaryIdentityFile, Value: l.RunID}, Conditions: &shared.RemovalConditions{Head: l.Head, RequireClean: true, IncludeIgnored: true, RequireDetached: true}}
}

func temporaryOwnership(ctx context.Context, l appworktree.TemporaryLease) error {
	if l.State != "running" && l.State != "exited" {
		return nil
	}
	if l.ChildPID == 0 {
		return &temporaryError{"worktree_in_use", "the child identity is unknown; inspect the checkout manually"}
	}
	alive, err := temporaryProcessAlive(ctx, l.ChildPID, l.ChildIdentity)
	if err != nil || alive {
		return &temporaryError{"worktree_in_use", "the recorded child is alive or cannot be inspected; stop it and retry"}
	}
	if l.RunnerPGID != 0 {
		groupAlive, err := temporaryGroupAlive(l.RunnerPGID)
		if err != nil || groupAlive {
			return &temporaryError{"worktree_in_use", fmt.Sprintf("process group %d is still alive or cannot be inspected; it may include the invoking shell; stop its processes and retry", l.RunnerPGID)}
		}
	}
	return nil
}

func temporaryDirectoryUnchanged(l appworktree.TemporaryLease) error {
	id, err := appworktree.TemporaryDirectoryID(l.Path)
	if err != nil || id == "" || id != l.DirectoryID {
		return errors.New("checkout directory identity changed or is unavailable")
	}
	return nil
}

// temporaryCheckoutUnchanged also refuses index flags, which hide tracked edits from Git status.
func temporaryCheckoutUnchanged(ctx context.Context, l appworktree.TemporaryLease) error {
	if err := temporaryDirectoryUnchanged(l); err != nil {
		return err
	}
	out, err := git.NewWithContext(ctx, l.Path).RunWithContext(ctx, "ls-files", "-v", "-z")
	if err != nil {
		return err
	}
	for record := range strings.SplitSeq(out, "\x00") {
		if record != "" && record[0] != 'H' {
			return &shared.ConditionError{Reason: shared.ReasonDirty, Path: l.Path}
		}
	}
	return nil
}

// temporaryGuards checks the recorded run's processes and prepares Core cleanup.
func temporaryGuards(ctx context.Context, l appworktree.TemporaryLease, cfg *models.Config, checkProcesses func(context.Context, string) error) (func() error, error) {
	if err := temporaryOwnership(ctx, l); err != nil {
		return nil, err
	}
	if err := checkProcesses(ctx, l.Path); err != nil {
		return nil, err
	}
	return PrepareCoreWorkspaceRemoval(ctx, cfg, l.Path, l.RunID)
}

// temporaryChecks previews removal; the removal claim relies on Scope.Remove's own inspection.
func temporaryChecks(ctx context.Context, l appworktree.TemporaryLease, inspect func(shared.RemovalRequest) (shared.RemovalCheck, error), cfg *models.Config, checkProcesses func(context.Context, string) error) (func() error, error) {
	if err := temporaryCheckoutUnchanged(ctx, l); err != nil {
		return nil, err
	}
	check, err := inspect(temporaryRequest(l))
	if err != nil {
		return nil, err
	}
	if check.Dirty {
		return nil, &shared.ConditionError{Reason: shared.ReasonDirty, Path: l.Path}
	}
	return temporaryGuards(ctx, l, cfg, checkProcesses)
}

// temporaryPartialRemoval cleans Core after Git dropped the registration but files remain.
func temporaryPartialRemoval(cleanup func() error, err error) error {
	return &temporaryError{"cleanup_incomplete", errors.Join(err, cleanup()).Error()}
}

// temporaryClaim rechecks the checkout and processes under the removal claim.
func temporaryClaim(ctx context.Context, l appworktree.TemporaryLease, cfg *models.Config, cleanup *func() error, checkProcesses func(context.Context, string) error) func(context.Context, func() error, func() (shared.RemovalResult, error)) (bool, error) {
	return func(_ context.Context, _ func() error, removeWorktree func() (shared.RemovalResult, error)) (bool, error) {
		if err := temporaryCheckoutUnchanged(ctx, l); err != nil {
			return false, err
		}
		var err error
		if *cleanup, err = temporaryGuards(ctx, l, cfg, checkProcesses); err != nil {
			return false, err
		}
		result, err := removeWorktree()
		if err != nil && result.RegistrationRemoved {
			err = temporaryPartialRemoval(*cleanup, err)
		}
		return err == nil, err
	}
}

// removeTemporaryCheckout removes the checkout under a claim that rechecks it.
func removeTemporaryCheckout(ctx context.Context, s *shared.Scope, l appworktree.TemporaryLease, cfg *models.Config, checkProcesses func(context.Context, string) error) (func() error, error) {
	var cleanup func() error
	req := temporaryRequest(l)
	req.Claim = temporaryClaim(ctx, l, cfg, &cleanup, checkProcesses)
	_, err := s.Remove(ctx, req)
	return cleanup, err
}

type temporaryError struct{ reason, message string }

func (e *temporaryError) Error() string { return e.message }

// TemporaryReviewer shares an advisory process snapshot across lease inspections.
// It must be used sequentially; removal always rechecks processes under the claim.
type TemporaryReviewer struct {
	snapshot *worktreeProcessSnapshot
	// scan replaces the system process scan so tests do not depend on the host's processes.
	scan func(context.Context) (worktreeProcessSnapshot, error)
}

func (r *TemporaryReviewer) freshSnapshot(ctx context.Context) (worktreeProcessSnapshot, error) {
	if r.scan != nil {
		return r.scan(ctx)
	}
	return systemWorktreeProcessSnapshot(ctx)
}

// claimProcesses always scans afresh: the removal claim must not trust an advisory snapshot.
func (r *TemporaryReviewer) claimProcesses(ctx context.Context, path string) error {
	snapshot, err := r.freshSnapshot(ctx)
	if err != nil {
		return err
	}
	return snapshot.reject(path)
}

func (r *TemporaryReviewer) checkProcesses(ctx context.Context, path string) error {
	if r.snapshot != nil && r.snapshot.reject(path) == nil {
		return nil
	}
	// A rejection from a cached snapshot may be stale, so confirm it with a fresh scan.
	snapshot, err := r.freshSnapshot(ctx)
	if err != nil {
		return err
	}
	r.snapshot = &snapshot
	return snapshot.reject(path)
}

// ReviewTemporaryRun classifies a lease and, only when requested, removes its verified artifacts.
func (r *TemporaryReviewer) ReviewTemporaryRun(ctx context.Context, cfg *models.Config, file string, remove bool) TemporaryDecision {
	d := TemporaryDecision{File: file}
	l, err := appworktree.ReadTemporaryLease(file)
	if err != nil {
		return temporarySkip(d, "path_unavailable", fmt.Sprintf("temporary lease: %v", err))
	}
	d.Lease = l
	alive, err := temporaryProcessAlive(ctx, l.RunnerPID, l.RunnerIdentity)
	if err != nil {
		return temporarySkip(d, "worktree_in_use", "runner identity cannot be inspected")
	}
	if alive {
		return temporarySkip(d, "temporary_run_active", "temporary run is still active")
	}
	repo, err := git.NewWithContext(ctx, l.CommonDir).WorktreeRepository(ctx, nil)
	if err != nil {
		return temporarySkip(d, "path_unavailable", err.Error())
	}
	observed, err := repo.ObserveRegistration(ctx, l.Path, appworktree.TemporaryIdentityFile)
	if err != nil {
		return temporarySkip(d, "path_unavailable", err.Error())
	}
	if l.Retained && (observed.Exists || observed.GitDir != "") {
		return temporarySkip(d, "temporary_run_retained", "temporary checkout was retained")
	}
	if observed.Symlink {
		return temporarySkip(d, "registration_changed", "checkout path is a symlink")
	}
	if observed.GitDir != "" && observed.Identity != l.RunID {
		if l.State == "creating" {
			return temporarySkip(d, "temporary_creation_incomplete", "creation did not establish a matching identity; inspect the registration manually")
		}
		return temporarySkip(d, "generation_changed", "worktree generation changed")
	}
	if observed.Exists && observed.GitDir == "" {
		return temporarySkip(d, "registration_changed", "checkout exists without its registration")
	}
	if observed.Exists && l.State == "creating" {
		return temporarySkip(d, "temporary_creation_incomplete", "temporary checkout creation was interrupted")
	}
	if !observed.Exists {
		if observed.Locked {
			return temporarySkip(d, "locked_worktree", "worktree registration is locked")
		}
		if err = temporaryOwnership(ctx, l); err == nil {
			_, err = PrepareCoreWorkspaceRemoval(ctx, cfg, l.Path, l.RunID)
		}
	} else {
		_, err = temporaryChecks(ctx, l, func(req shared.RemovalRequest) (shared.RemovalCheck, error) { return repo.InspectRemoval(ctx, req) }, cfg, r.checkProcesses)
	}
	if err != nil {
		reason, msg := temporaryReason(err)
		return temporarySkip(d, reason, msg)
	}
	if !remove {
		return temporarySkip(d, "would_remove", "temporary checkout can be recovered")
	}
	err = repo.WithLock(ctx, func(s *shared.Scope) error {
		state, err := s.InspectRegistration(ctx, l.Path)
		if err != nil {
			return err
		}
		if state.Symlink || state.Exists != observed.Exists || (state.GitDir == "") != (observed.GitDir == "") {
			return &temporaryError{"registration_changed", "checkout or registration changed after inspection"}
		}
		var cleanup func() error
		if !state.Exists {
			if err := temporaryOwnership(ctx, l); err != nil {
				return err
			}
			cleanup, err = PrepareCoreWorkspaceRemoval(ctx, cfg, l.Path, l.RunID)
			if err != nil {
				return err
			}
			if state.GitDir != "" {
				marker, readErr := s.ReadIdentity(ctx, l.Path, appworktree.TemporaryIdentityFile)
				if readErr != nil || marker != l.RunID {
					return &temporaryError{"generation_changed", "worktree generation changed"}
				}
				if _, err = s.PruneRegistration(ctx, l.Path); err != nil {
					return err
				}
			}
		} else if cleanup, err = removeTemporaryCheckout(ctx, s, l, cfg, r.claimProcesses); err != nil {
			return err
		}
		if err := cleanup(); err != nil {
			return &temporaryError{"cleanup_incomplete", err.Error()}
		}
		if err := os.Remove(filepath.Dir(l.Path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return &temporaryError{"cleanup_incomplete", err.Error()}
		}
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return &temporaryError{"cleanup_incomplete", err.Error()}
		}
		return nil
	})
	if err != nil {
		reason, msg := temporaryReason(err)
		return temporarySkip(d, reason, msg)
	}
	return temporarySkip(d, "removed", "temporary checkout recovered")
}
