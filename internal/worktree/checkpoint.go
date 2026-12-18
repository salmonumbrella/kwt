package worktree

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kit/safefileio"
)

type Checkpoint struct {
	ID        string    `json:"id"`
	Path      string    `json:"path,omitempty"`
	Time      time.Time `json:"time"`
	Untracked int       `json:"untracked"`
	Corrupt   bool      `json:"corrupt,omitempty"`
	Check     string    `json:"check,omitempty"`
	Note      string    `json:"note,omitempty"`
	*Handoff
}

func SaveCheckpoint(ctx context.Context, root, dir, label string, verify func() error, local ...bool) (*Checkpoint, error) {
	trusted := len(local) > 0 && local[0]
	return saveCheckpointLocal(ctx, root, dir, label, verify, nil, trusted)
}
func saveCheckpoint(ctx context.Context, root, dir, label string, verify func() error, between func()) (*Checkpoint, error) {
	return saveCheckpointLocal(ctx, root, dir, label, verify, between, false)
}
func saveCheckpointLocal(ctx context.Context, root, dir, label string, verify func() error, between func(), local bool) (*Checkpoint, error) {
	if len(label) == 0 || len(label) > 128 || !utf8.ValidString(label) || strings.IndexFunc(label, unicode.IsControl) >= 0 {
		return nil, errors.New("checkpoint label must be 1 to 128 bytes of valid UTF-8 without control characters")
	}
	b, omitted, err := captureHandoff(ctx, root)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if between != nil {
		between()
	}
	second, _, err := captureHandoff(ctx, root)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || b.Project != second.Project || b.Base != second.Base || !bytes.Equal(b.patch, second.patch) {
		return nil, errors.New("checkout changed during save; nothing saved")
	}
	if verify != nil {
		if err := verify(); err != nil {
			return nil, err
		}
	}
	b.Label, b.Untracked, b.Local = label, len(omitted), local
	if local {
		b.Version = 2
	}
	f, err := safefileio.CreatePrivateTemp(dir, "save-*.tmp")
	if err != nil {
		return nil, err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	err = b.writeTo(f)
	if err == nil {
		_, err = f.Seek(0, 0)
	}
	if err == nil {
		_, err = readBundle(f)
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return nil, err
	}
	id := strings.ToLower(rand.Text())
	target := filepath.Join(dir, id+".kwt")
	if err := os.Rename(tmp, target); err != nil {
		return nil, err
	}
	info, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	return &Checkpoint{ID: id, Path: target, Time: info.ModTime().UTC(), Untracked: b.Untracked, Handoff: b}, nil
}

func ListCheckpoints(dir string) ([]Checkpoint, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	result := []Checkpoint{}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".kwt") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".kwt")
		item, err := OpenCheckpoint(dir, id)
		if err != nil {
			item = &Checkpoint{ID: id, Corrupt: true}
			if info, e := entry.Info(); e == nil {
				item.Time = info.ModTime().UTC()
			}
		}
		result = append(result, item.withoutPatch())
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Time.Equal(result[j].Time) {
			return result[i].ID < result[j].ID
		}
		return result[i].Time.After(result[j].Time)
	})
	return result, nil
}

// withoutPatch drops the patch bytes, which listing never reads, so a list does
// not hold every checkpoint's patch in memory.
func (c *Checkpoint) withoutPatch() Checkpoint {
	if c.Handoff != nil {
		c.patch = nil
	}
	return *c
}

// openCheckpointRoot opens the store and names the bundle for id, which must be
// one plain file name so it cannot reach a file in a nested directory.
func openCheckpointRoot(dir, id string) (*os.Root, string, error) {
	if id == "" || filepath.Base(id) != id {
		return nil, "", fmt.Errorf("invalid checkpoint ID %q", id)
	}
	root, err := os.OpenRoot(dir)
	return root, id + ".kwt", err
}

func OpenCheckpoint(dir, id string) (*Checkpoint, error) {
	root, name, err := openCheckpointRoot(dir, id)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("checkpoint not found: %w", err)
	}
	defer f.Close()
	b, err := readBundle(f)
	if err != nil {
		return nil, err
	}
	if safefileio.ValidatePrivateCurrentUserFile(f) != nil {
		b.Local = false
	}
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return &Checkpoint{ID: id, Path: filepath.Join(dir, name), Time: info.ModTime().UTC(), Untracked: b.Untracked, Handoff: b}, nil
}
func DropCheckpoint(dir, id string) error {
	root, name, err := openCheckpointRoot(dir, id)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Remove(name); err != nil {
		return fmt.Errorf("checkpoint not found: %w", err)
	}
	return nil
}
