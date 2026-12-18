package worktree

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/url"
)

const maxHandoffPatch = 64 << 20

// Handoff keeps the validated bytes in memory. Import never reopens the bundle.
type Handoff struct {
	Version   int    `json:"version"`
	Project   string `json:"project"`
	Base      string `json:"base"`
	Size      int    `json:"size"`
	Label     string `json:"label,omitempty"`
	Untracked int    `json:"untracked,omitempty"`
	Local     bool   `json:"local,omitempty"`
	patch     []byte
	paths     []string
}

func handoffProject(g *git.Git) (string, error) {
	info, err := RepositoryInfoFromGit(g)
	if err != nil {
		return "", err
	}
	return info.FullPath, nil
}

func (b *Handoff) write(name string) error {
	out, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = errors.Join(b.writeTo(out), out.Close())
	if err != nil {
		_ = os.Remove(name)
	}
	return err
}

func (b *Handoff) writeTo(out io.Writer) error {
	b.Size = len(b.patch)
	header, err := json.Marshal(b)
	if err != nil {
		return err
	}
	if len(header) >= 4096 {
		return errors.New("handoff manifest too long")
	}
	digest := sha256.New()
	content := io.MultiWriter(out, digest)
	if _, err = content.Write(append(header, '\n')); err != nil {
		return err
	}
	if _, err = content.Write(b.patch); err != nil {
		return err
	}
	_, err = out.Write(digest.Sum(nil))
	return err
}

func readBundle(r io.Reader) (*Handoff, error) {
	reader := bufio.NewReaderSize(r, 4096)
	line, err := reader.ReadSlice('\n')
	if err != nil {
		return nil, errors.New("invalid handoff manifest")
	}
	var b Handoff
	if err := validateHandoffHeader(line, &b); err != nil {
		return nil, err
	}
	canonical, err := json.Marshal(&b)
	if err != nil || !bytes.Equal(line[:len(line)-1], canonical) {
		return nil, errors.New("invalid handoff metadata")
	}
	digest := sha256.New()
	digest.Write(line)
	b.patch = make([]byte, b.Size)
	if _, err := io.ReadFull(io.TeeReader(reader, digest), b.patch); err != nil {
		return nil, errors.New("truncated handoff patch")
	}
	var want [sha256.Size]byte
	if _, err := io.ReadFull(reader, want[:]); err != nil || !bytes.Equal(want[:], digest.Sum(nil)) {
		return nil, errors.New("handoff checksum mismatch")
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		return nil, errors.New("trailing handoff bytes")
	}
	return &b, nil
}

func validateHandoffHeader(line []byte, b *Handoff) error {
	if json.Unmarshal(line, b) != nil {
		return errors.New("invalid handoff manifest")
	}
	if b.Version != 1 && b.Version != 2 {
		return fmt.Errorf("unsupported handoff version %d", b.Version)
	}
	if b.Version == 1 && b.Local {
		return errors.New("local provenance requires handoff version 2")
	}
	if b.Size <= 0 || b.Size > maxHandoffPatch {
		return errors.New("invalid handoff patch length")
	}
	return nil
}

func sameHandoffProject(project, input string) bool {
	if url.IsLocalFallbackIdentity(input) {
		return project == input
	}
	if strings.IndexFunc(input, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return false
	}
	canonical, ok := url.CanonicalRepositoryIdentity(input)
	return ok && canonical == input && url.FoldRepositoryIdentity(project) == url.FoldRepositoryIdentity(input)
}

var errHandoffLimit = errors.New("handoff output exceeds 64 MiB")

type patchBuffer struct{ buf bytes.Buffer }

func (b *patchBuffer) Write(p []byte) (int, error) {
	if len(p) > maxHandoffPatch-b.buf.Len() {
		return 0, errHandoffLimit
	}
	return b.buf.Write(p)
}

func handoffDiff(ctx context.Context, g *git.Git, base string, env map[string]string, extra ...string) ([]byte, error) {
	args := []string{"-c", "core.quotePath=true", "diff", "--binary", "--full-index", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", "--ignore-submodules=none"}
	var dst patchBuffer
	if err := g.RunToWriterWithEnvironment(&dst, env, append(append(args, extra...), base, "--")...); err != nil {
		return nil, handoffCommandError(ctx, err, "cannot generate handoff patch")
	}
	return dst.buf.Bytes(), nil
}

// ExportHandoff captures the net tracked delta. Untracked paths are reported
// to the sender only, never included in the bundle.
func ExportHandoff(ctx context.Context, root, name string) (*Handoff, []string, error) {
	b, names, err := captureHandoff(ctx, root)
	if err != nil {
		return nil, nil, err
	}
	if url.IsLocalFallbackIdentity(b.Project) {
		return nil, nil, errors.New("handoff requires an origin remote with a stable project identity")
	}
	if err := b.write(name); err != nil {
		return nil, nil, err
	}
	return b, names, nil
}

func captureHandoff(ctx context.Context, root string) (*Handoff, []string, error) {
	g := git.NewCapture(ctx, root)
	project, err := handoffProject(g)
	if err != nil {
		return nil, nil, err
	}
	head, err := g.RunCommand("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, nil, errors.New("a local HEAD commit is required")
	}
	b := &Handoff{Version: 1, Project: project, Base: strings.TrimSpace(head)}
	unmerged, err := g.RunBytesWithEnvironment(nil, "ls-files", "-u", "-z")
	if err != nil || len(unmerged) > 0 {
		return nil, nil, errors.New("capture requires a readable index without unmerged entries")
	}
	// Git diff may silently omit disk changes for entries with these flags.
	var flags patchBuffer
	if err := g.RunToWriterWithEnvironment(&flags, nil, "ls-files", "-v", "-z"); err != nil {
		return nil, nil, handoffCommandError(ctx, err, "cannot inspect index flags")
	}
	for _, entry := range bytes.Split(flags.buf.Bytes(), []byte{0}) {
		if len(entry) >= 3 && (entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z') {
			return nil, nil, fmt.Errorf("capture cannot include an assume-unchanged or skip-worktree entry (including sparse checkout): %q", entry[2:])
		}
	}
	omitted, err := handoffOutput(ctx, g, nil, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, nil, handoffCommandError(ctx, err, "cannot enumerate omitted files")
	}
	raw, err := handoffOutput(ctx, g, nil, nil, "diff", "--raw", "-z", "--no-renames", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none", b.Base, "--")
	if err != nil {
		return nil, nil, handoffCommandError(ctx, err, "cannot inspect tracked edits")
	}
	if err := checkHandoffPaths(raw); err != nil {
		return nil, nil, err
	}
	b.patch, err = handoffDiff(ctx, g, b.Base, nil)
	if err != nil {
		return nil, nil, err
	}
	if len(b.patch) == 0 {
		return nil, nil, errors.New("capture requires tracked changes")
	}
	names := strings.Split(string(omitted), "\x00")
	return b, names[:len(names)-1], nil
}

// Inspect Git's NUL-separated raw diff, not a list of paths from the sender.
func checkHandoffPaths(raw []byte) error {
	paths := make(map[string]bool)
	for len(raw) > 0 {
		meta, rest, ok := bytes.Cut(raw, []byte{0})
		name, tail, found := bytes.Cut(rest, []byte{0})
		p := string(name)
		fields := strings.Fields(strings.TrimPrefix(string(meta), ":"))
		if !ok || !found || len(fields) != 5 || p == "." || path.Clean(p) != p || !filepath.IsLocal(p) || strings.ContainsAny(p, "\\:") {
			return errors.New("invalid handoff path")
		}
		for _, part := range strings.Split(p, "/") {
			if strings.EqualFold(part, ".git") {
				return errors.New("handoff cannot modify Git metadata")
			}
		}
		for _, mode := range fields[:2] {
			if mode != "000000" && mode != "100644" && mode != "100755" {
				return errors.New("symlink and submodule changes are not supported")
			}
		}
		if paths[p] || (fields[4] != "A" && fields[4] != "M" && fields[4] != "D") {
			return errors.New("invalid or duplicate handoff record")
		}
		paths[p] = true
		raw = tail
	}
	return nil
}

// handoffOutput bounds all Git listings without exposing their contents in errors.
func handoffOutput(ctx context.Context, g *git.Git, input io.Reader, env map[string]string, args ...string) ([]byte, error) {
	var dst patchBuffer
	if err := g.RunWithStreams(input, &dst, env, args...); err != nil {
		return nil, handoffCommandError(ctx, err, "cannot read handoff output")
	}
	return dst.buf.Bytes(), nil
}

func handoffCommandError(ctx context.Context, err error, message string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, errHandoffLimit) {
		return errHandoffLimit
	}
	return errors.New(message)
}

// ReadHandoff validates against an isolated index even when the caller is dirty.
func ReadHandoff(ctx context.Context, root, name string) (*Handoff, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := readBundle(f)
	if err != nil {
		return nil, err
	}
	return validateHandoff(ctx, root, b)
}

// Check verifies the already decoded bundle against a checkout.
func (b *Handoff) Check(ctx context.Context, root string) error {
	_, err := validateHandoff(ctx, root, b)
	return err
}

func validateHandoff(ctx context.Context, root string, b *Handoff) (*Handoff, error) {
	g := git.NewOffline(ctx, root, nil)
	project, err := handoffProject(g)
	if err != nil || !sameHandoffProject(project, b.Project) {
		return nil, errors.New("handoff belongs to a different project")
	}
	if _, err := hex.DecodeString(b.Base); err != nil || (len(b.Base) != 40 && len(b.Base) != 64) {
		return nil, errors.New("invalid handoff base")
	}
	head, err := g.RunCommand("rev-parse", "--verify", b.Base+"^{commit}")
	if err != nil || strings.TrimSpace(head) != b.Base {
		return nil, fmt.Errorf("base commit %s is not available locally", b.Base)
	}
	env, cleanup, err := expectedIndex(ctx, g, root, b)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	raw, err := handoffOutput(ctx, g, nil, env, "diff-index", "--cached", "--raw", "-z", "--no-renames", b.Base, "--")
	if err != nil {
		return nil, handoffCommandError(ctx, err, "cannot inspect handoff edits")
	}
	if err := checkHandoffPaths(raw); err != nil {
		return nil, err
	}
	b.paths = nil
	records := bytes.Split(raw, []byte{0})
	for i := 1; i < len(records); i += 2 {
		b.paths = append(b.paths, string(records[i]))
	}

	return b, nil
}

func expectedIndex(ctx context.Context, g *git.Git, root string, b *Handoff) (map[string]string, func(), error) {
	dir, err := os.MkdirTemp("", "kwt-handoff-")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	success := false
	defer func() {
		if !success {
			cleanup()
		}
	}()
	objects, err := g.RunCommand("rev-parse", "--git-path", "objects")
	if err != nil {
		return nil, nil, err
	}
	objects = strings.TrimSuffix(objects, "\n")
	if !filepath.IsAbs(objects) {
		objects = filepath.Join(root, objects)
	}
	private := filepath.Join(dir, "objects")
	if err := os.Mkdir(private, 0700); err != nil {
		return nil, nil, err
	}
	env := map[string]string{"GIT_INDEX_FILE": filepath.Join(dir, "index"), "GIT_OBJECT_DIRECTORY": private, "GIT_ALTERNATE_OBJECT_DIRECTORIES": quoteAlternate(objects)}
	if _, err := g.RunBytesWithEnvironment(env, "-c", "core.hooksPath="+filepath.Join(dir, "no-hooks"), "read-tree", b.Base); err != nil {
		return nil, nil, handoffCommandError(ctx, err, "cannot read handoff base locally")
	}
	if err := b.apply(g, env, "--cached"); err != nil {
		return nil, nil, err
	}
	success = true
	return env, cleanup, nil
}

// ErrHandoffMismatch indicates the checkout differs from the captured delta.
var ErrHandoffMismatch = errors.New("applied handoff differs from saved edits")

func (b *Handoff) RestoredPaths() []string { return append([]string(nil), b.paths...) }

func (b *Handoff) verifyApplied(ctx context.Context, dir string) error {
	g := git.NewCapture(ctx, dir)
	env, cleanup, err := expectedIndex(ctx, g, dir, b)
	if err != nil {
		return err
	}
	defer cleanup()
	expected, err := handoffDiff(ctx, g, b.Base, env, "--cached")
	if err != nil {
		return err
	}
	actual, err := handoffDiff(ctx, g, b.Base, nil)
	if err != nil {
		return err
	}
	staged, err := handoffOutput(ctx, g, nil, nil, "diff", "--cached", "--raw", "-z", "--no-renames", "--ignore-submodules=none", "--")
	if err != nil {
		return err
	}
	if !bytes.Equal(expected, actual) || len(staged) != 0 {
		return ErrHandoffMismatch
	}
	return nil
}

func (b *Handoff) apply(g *git.Git, env map[string]string, extra ...string) error {
	args := append([]string{"-c", "core.hooksPath=/dev/null", "apply", "--whitespace=nowarn"}, extra...)
	if err := g.RunWithStreams(bytes.NewReader(b.patch), io.Discard, env, args...); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return errContext(err)
		}
		return errors.New("handoff patch cannot be applied cleanly")
	}
	return nil
}

func errContext(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return context.Canceled
}

// Apply writes unstaged changes only after the caller verifies the checkout.
func (b *Handoff) Apply(ctx context.Context, dir string) error {
	if err := b.apply(git.NewCapture(ctx, dir), nil, "--intent-to-add"); err != nil {
		return err
	}
	return b.verifyApplied(ctx, dir)
}
