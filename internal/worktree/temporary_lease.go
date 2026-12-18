package worktree

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kwt/internal/config"
	shared "go.kenn.io/kwt/worktree"
)

const TemporaryIdentityFile = "kwt-generation"

type TemporaryLease struct {
	Version        int       `json:"version"`
	RunID          string    `json:"run_id"`
	Generation     string    `json:"generation"`
	State          string    `json:"state"`
	Retained       bool      `json:"retained,omitempty"`
	CommonDir      string    `json:"common_dir"`
	Path           string    `json:"path"`
	Head           string    `json:"head"`
	DirectoryID    string    `json:"directory_id,omitempty"`
	StartedAt      time.Time `json:"started_at"`
	RunnerPID      int32     `json:"runner_pid"`
	RunnerCreateMS int64     `json:"runner_create_ms"`
	RunnerPGID     int       `json:"runner_pgid,omitempty"`
	ChildPID       int32     `json:"child_pid,omitempty"`
	ChildCreateMS  int64     `json:"child_create_ms,omitempty"`
}

func TemporaryLeaseDir() (string, error) {
	home, err := config.EnsureHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "temporary-runs"), nil
}

func (l TemporaryLease) Validate() error {
	if l.Version != 1 || shared.ValidateWorktreeGeneration(l.RunID) != nil || l.Generation != l.RunID || !filepath.IsAbs(l.CommonDir) || !filepath.IsAbs(l.Path) || filepath.Base(l.Path) != "checkout" || !strings.HasPrefix(filepath.Base(filepath.Dir(l.Path)), "kwt-exec-") || l.Head == "" || l.RunnerPID <= 0 || l.RunnerCreateMS <= 0 {
		return errors.New("invalid temporary run lease")
	}
	switch l.State {
	case "creating", "ready", "running", "exited":
	default:
		return errors.New("invalid temporary run state")
	}
	return nil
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
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return TemporaryLease{}, err
	}
	p, err := process.NewProcessWithContext(ctx, int32(os.Getpid()))
	if err != nil {
		return TemporaryLease{}, err
	}
	started, err := p.CreateTimeWithContext(ctx)
	if err != nil {
		return TemporaryLease{}, fmt.Errorf("inspect runner identity: %w", err)
	}
	if started <= 0 {
		return TemporaryLease{}, errors.New("runner creation time is unavailable")
	}
	s := hex.EncodeToString(id[:])
	return TemporaryLease{Version: 1, RunID: s, Generation: s, State: "creating", CommonDir: common, Path: path, Head: head, StartedAt: time.Now().UTC(), RunnerPID: int32(os.Getpid()), RunnerCreateMS: started}, nil
}
