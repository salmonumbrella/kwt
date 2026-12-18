package worktree

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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
	ID           string    `json:"id"`
	Path         string    `json:"path,omitempty"`
	Time         time.Time `json:"time"`
	Untracked    int       `json:"untracked"`
	Corrupt      bool      `json:"corrupt,omitempty"`
	Check        string    `json:"check,omitempty"`
	Note         string    `json:"note,omitempty"`
	Origin       string    `json:"origin,omitempty"`
	OriginReason string    `json:"origin_reason,omitempty"`
	*Handoff
}

func SaveCheckpoint(ctx context.Context, root, dir, label string, verify func(string) (bool, string, error)) (*Checkpoint, error) {
	return saveCheckpoint(ctx, root, dir, label, verify, nil)
}
func saveCheckpoint(ctx context.Context, root, dir, label string, verify func(string) (bool, string, error), between func()) (*Checkpoint, error) {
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
	local, reason := false, "checkpoint has no local origin record"
	if verify != nil {
		local, reason, err = verify(b.Base)
		if err != nil {
			return nil, err
		}
	}
	b.Label, b.Untracked = label, len(omitted)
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
		var checked *Handoff
		checked, err = readBundle(f)
		if err == nil {
			b.digest = checked.digest
		}
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return nil, err
	}
	id := strings.ToLower(rand.Text())
	target := filepath.Join(dir, id+".kwt")
	sweepOrigins(dir)
	record := filepath.Join(dir, id+".origin")
	published := false
	defer func() {
		if !published {
			_ = os.Remove(record)
		}
	}()
	if local {
		key, e := originKey(dir, true)
		if e == nil {
			e = writeOrigin(dir, record, originMAC(key, id, b.digest))
		}
		if e == nil {
			var current []byte
			current, e = originKey(dir, false)
			if e == nil && !validOrigin(current, id, b.digest, record) {
				e = errors.New("origin proof verification failed")
			}
		}
		if e != nil {
			_ = os.Remove(record)
			local = false
			reason = fmt.Sprintf("checkpoint origin key %s or record: %v", filepath.Join(dir, ".origin-key"), e)
		}
	}
	b.Local = local
	if err := os.Rename(tmp, target); err != nil {
		return nil, err
	}
	published = true
	info, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	origin := "unreviewed"
	if local {
		origin = "local"
	}
	return &Checkpoint{ID: id, Path: target, Time: info.ModTime().UTC(), Untracked: b.Untracked, Origin: origin, OriginReason: reason, Handoff: b}, nil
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
	return openCheckpoint(dir, id, nil)
}

func openCheckpoint(dir, id string, between func()) (*Checkpoint, error) {
	root, name, err := openCheckpointRoot(dir, id)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	record, recordErr := root.Open(id + ".origin")
	if recordErr == nil {
		defer record.Close()
	}
	if between != nil {
		between()
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("checkpoint not found: %w", err)
	}
	defer f.Close()
	b, err := readBundle(f)
	if err != nil {
		return nil, err
	}
	if recordErr == nil {
		contents, e := io.ReadAll(io.LimitReader(record, 65))
		key, ke := originKey(dir, false)
		if e == nil && ke == nil {
			decoded, de := hex.DecodeString(string(contents))
			b.Local = de == nil && hmac.Equal(decoded, originMAC(key, id, b.digest))
		}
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
	_ = root.Remove(id + ".origin")
	return nil
}

func originMAC(key []byte, id string, digest [sha256.Size]byte) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte("kwt-checkpoint-origin\x00" + id + "\x00"))
	_, _ = h.Write(digest[:])
	return h.Sum(nil)
}
func originKey(dir string, create bool) ([]byte, error) {
	name := filepath.Join(dir, ".origin-key")
	read := func() ([]byte, error) {
		b, e := os.ReadFile(name)
		if e == nil && len(b) != 32 {
			e = fmt.Errorf("invalid checkpoint key %s", name)
		}
		return b, e
	}
	key, err := read()
	if err == nil || !create || !errors.Is(err, os.ErrNotExist) {
		return key, err
	}
	f, err := safefileio.CreatePrivateTemp(dir, "origin-key-*.tmp")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	key = make([]byte, 32)
	if _, err = rand.Read(key); err == nil {
		_, err = f.Write(key)
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return nil, err
	}
	if err = os.Link(f.Name(), name); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return read()
}
func writeOrigin(dir, name string, mac []byte) error {
	f, err := safefileio.CreatePrivateTemp(dir, "origin-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(hex.EncodeToString(mac))
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), name)
}
func validOrigin(key []byte, id string, digest [sha256.Size]byte, name string) bool {
	b, err := os.ReadFile(name)
	if err != nil {
		return false
	}
	mac, err := hex.DecodeString(string(b))
	return err == nil && hmac.Equal(mac, originMAC(key, id, digest))
}
func sweepOrigins(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".origin") {
			continue
		}
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < time.Minute {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".origin")
		if _, err := os.Stat(filepath.Join(dir, id+".kwt")); errors.Is(err, os.ErrNotExist) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
func (c *Checkpoint) Trust(ctx context.Context, root string) (bool, string) {
	if ok, reason := BaseInDefaultHistory(ctx, root, c.Base); !ok || c.Local {
		return ok, reason
	}
	return false, "checkpoint has no valid local origin record"
}
