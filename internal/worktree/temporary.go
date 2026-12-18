package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	managed "go.kenn.io/kit/git/managed"
	"go.kenn.io/kwt/internal/git"
	shared "go.kenn.io/kwt/worktree"
)

// TemporaryCheckout retains the evidence needed to discard disposable writes.
type TemporaryCheckout struct {
	repo     *shared.Repository
	result   shared.CreateResult
	oid      string
	parent   string
	lease    TemporaryLease
	leaseDir string
}

func (c *TemporaryCheckout) Path() string { return c.result.Path }

// CreateTemporary acquires a detached checkout without project setup or a session.
func CreateTemporary(ctx context.Context, g *git.Git, revision string) (*TemporaryCheckout, error) {
	oid, err := g.RunWithContext(ctx, "rev-parse", "--verify", revision+"^{commit}")
	if err != nil {
		return nil, err
	}
	// Serialize acquisition; isolated checkout suppresses tree-selected programs.
	opts, err := g.WorktreeExecution(nil, nil)
	if err != nil {
		return nil, err
	}
	repo, err := git.OpenWorktrees(ctx, opts)
	if err != nil {
		return nil, err
	}
	parent, err := os.MkdirTemp("", "kwt-exec-")
	if err != nil {
		return nil, err
	}
	physical, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, errors.Join(err, os.Remove(parent))
	}
	leaseDir, err := TemporaryLeaseDir()
	if err != nil {
		return nil, errors.Join(err, os.Remove(physical))
	}
	common, err := g.GetCommonDir()
	if err != nil {
		return nil, errors.Join(err, os.Remove(physical))
	}
	lease, err := NewTemporaryLease(ctx, common, filepath.Join(physical, "checkout"), strings.TrimSpace(oid))
	if err != nil {
		return nil, errors.Join(err, os.Remove(physical))
	}
	if err := lease.Write(leaseDir); err != nil {
		return nil, errors.Join(err, os.Remove(physical))
	}
	c := &TemporaryCheckout{repo: repo, oid: strings.TrimSpace(oid), parent: physical, lease: lease, leaseDir: leaseDir}
	c.result, err = repo.Create(ctx, shared.CreateRequest{
		Identity: shared.IdentityPolicy{FileName: TemporaryIdentityFile, Value: lease.Generation},
		Git: managed.CreateWorktreeOptions{
			Path: filepath.Join(physical, "checkout"), Mode: managed.CheckoutDetached, BaseRef: c.oid, Checkout: managed.CheckoutIsolated,
		},
	})
	if err != nil {
		if c.result.Path != "" {
			// Interrupted acquisition still needs to release the checkout it owns.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if _, rollbackErr := c.result.Rollback(cleanup, managed.RollbackFreshOwned); rollbackErr != nil {
				return nil, errors.Join(err, fmt.Errorf("left temporary checkout: %s: %w", c.Path(), rollbackErr))
			}
		}
		if removeErr := os.Remove(physical); removeErr != nil {
			return nil, errors.Join(err, fmt.Errorf("left temporary directory: %s: %w", physical, removeErr))
		}
		return nil, errors.Join(err, os.Remove(filepath.Join(leaseDir, lease.RunID+".json")))
	}
	c.lease.DirectoryID, err = TemporaryDirectoryID(c.Path())
	if err == nil {
		c.lease.State = "ready"
		err = c.lease.Write(c.leaseDir)
	}
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if rollbackErr := c.Discard(cleanup); rollbackErr != nil {
			return nil, errors.Join(err, rollbackErr)
		}
		return nil, err
	}
	return c, nil
}

// Discard permits dirty files, but never a change of checkout or HEAD.
func (c *TemporaryCheckout) Discard(ctx context.Context) error {
	err := c.repo.WithLock(ctx, func(s *shared.Scope) error {
		check, err := s.InspectRemoval(ctx, shared.RemovalRequest{
			Path: c.Path(), Force: true,
			Conditions: &shared.RemovalConditions{Head: c.oid},
		})
		if err != nil {
			return err
		}
		if !check.Entry.Detached {
			return errors.New("HEAD is no longer detached")
		}
		_, err = s.Rollback(ctx, c.result, managed.RollbackFreshOwned)
		return err
	})
	if err != nil {
		return fmt.Errorf("left temporary checkout: %s: %w", c.Path(), err)
	}
	if err := os.Remove(c.parent); err != nil {
		return fmt.Errorf("left temporary directory: %s: %w", c.parent, err)
	}
	if err := os.Remove(filepath.Join(c.leaseDir, c.lease.RunID+".json")); err != nil {
		return fmt.Errorf("remove temporary lease: %w", err)
	}
	return nil
}

// SetState persists a lifecycle transition before the associated work begins.
func (c *TemporaryCheckout) SetState(state string, pgid int) error {
	previous := c.lease
	c.lease.State, c.lease.RunnerPGID = state, pgid
	if err := c.lease.Write(c.leaseDir); err != nil {
		c.lease = previous
		return err
	}
	return nil
}

func (c *TemporaryCheckout) SetChild(ctx context.Context, pid int32) error {
	p, err := process.NewProcessWithContext(ctx, pid)
	if err != nil {
		return err
	}
	created, err := p.CreateTimeWithContext(ctx)
	if err != nil {
		return fmt.Errorf("inspect child identity: %w", err)
	}
	if created <= 0 {
		return errors.New("child creation time is unavailable")
	}
	c.lease.ChildPID, c.lease.ChildCreateMS = pid, created
	return c.lease.Write(c.leaseDir)
}

func (c *TemporaryCheckout) MarkRetained() error {
	c.lease.Retained = true
	return c.lease.Write(c.leaseDir)
}
