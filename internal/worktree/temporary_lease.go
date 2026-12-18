package worktree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kwt/internal/config"
	shared "go.kenn.io/kwt/worktree"
)

const TemporaryIdentityFile = "kwt-generation"

type TemporaryLease struct {
	Version        int                    `json:"version"`
	RunID          string                 `json:"run_id"`
	State          string                 `json:"state"`
	Retained       bool                   `json:"retained,omitempty"`
	CommonDir      string                 `json:"common_dir"`
	Path           string                 `json:"path"`
	Head           string                 `json:"head"`
	DirectoryID    string                 `json:"directory_id,omitempty"`
	StartedAt      time.Time              `json:"started_at"`
	RunnerPID      int32                  `json:"runner_pid"`
	RunnerIdentity daemon.ProcessIdentity `json:"runner_identity"`
	RunnerPGID     int                    `json:"runner_pgid,omitempty"`
	ChildPID       int32                  `json:"child_pid,omitempty"`
	ChildIdentity  daemon.ProcessIdentity `json:"child_identity,omitempty"`
}

func TemporaryLeaseDir() (string, error) {
	home, err := config.EnsureHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "temporary-runs"), nil
}

func (l TemporaryLease) Validate() error {
	if l.Version > 1 {
		return fmt.Errorf("unsupported temporary lease version %d; this kwt reads version 1, upgrade kwt", l.Version)
	}
	if l.malformed() {
		return errors.New("invalid temporary run lease")
	}
	return l.validateState()
}

func (l TemporaryLease) malformed() bool {
	return l.Version != 1 || shared.ValidateWorktreeGeneration(l.RunID) != nil || !filepath.IsAbs(l.CommonDir) || !filepath.IsAbs(l.Path) || filepath.Base(l.Path) != "checkout" || !strings.HasPrefix(filepath.Base(filepath.Dir(l.Path)), "kwt-exec-") || l.Head == "" || l.RunnerPID <= 0 || l.RunnerIdentity == ""
}

func (l TemporaryLease) validateState() error {
	switch l.State {
	case "creating", "ready", "running", "exited":
		return nil
	}
	return errors.New("invalid temporary run state")
}

func (l TemporaryLease) Write(dir string) error {
	if err := l.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	data, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(filepath.Join(dir, l.RunID+".json"), data, atomicfile.WithPrivate())
}

func ReadTemporaryLease(path string) (TemporaryLease, error) {
	var l TemporaryLease
	data, err := os.ReadFile(path)
	if err != nil {
		return l, err
	}
	if err = json.Unmarshal(data, &l); err != nil {
		return l, err
	}
	if err = l.Validate(); err != nil {
		return l, err
	}
	if filepath.Base(path) != l.RunID+".json" {
		return l, errors.New("temporary lease filename does not match run ID")
	}
	return l, nil
}

func NewTemporaryLease(ctx context.Context, common, path, head string) (TemporaryLease, error) {
	runID, err := randomHex16()
	if err != nil {
		return TemporaryLease{}, fmt.Errorf("generate temporary run ID: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return TemporaryLease{}, err
	}
	identity, ok := daemon.ReadProcessIdentity(os.Getpid())
	if !ok {
		return TemporaryLease{}, errors.New("runner identity is unavailable")
	}
	return TemporaryLease{Version: 1, RunID: runID, State: "creating", CommonDir: common, Path: path, Head: head, StartedAt: time.Now().UTC(), RunnerPID: int32(os.Getpid()), RunnerIdentity: identity}, nil
}
