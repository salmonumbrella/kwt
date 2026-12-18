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
	"slices"
	"strings"
	"time"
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
	Local     bool   `json:"-"`
	digest    [sha256.Size]byte
	patch     []byte
	expected  *CheckpointDelta
}

// Digest identifies the verified checkpoint bytes.
func (b *Handoff) Digest() string { return hex.EncodeToString(b.digest[:]) }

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
	b.digest = want
	return &b, nil
}

func validateHandoffHeader(line []byte, b *Handoff) error {
	if json.Unmarshal(line, b) != nil {
		return errors.New("invalid handoff manifest")
	}
	if b.Version != 1 {
		return fmt.Errorf("unsupported handoff version %d", b.Version)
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

func handoffDiff(ctx context.Context, g *git.Git, base, target string, env map[string]string) ([]byte, error) {
	args := []string{"-c", "core.quotePath=true", "diff", "--binary", "--full-index", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", "--ignore-submodules=none"}
	var dst patchBuffer
	args = append(args, base)
	if target != "" {
		args = append(args, target)
	}
	if err := g.RunToWriterWithEnvironment(&dst, env, append(args, "--")...); err != nil {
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
	b.patch, err = handoffDiff(ctx, g, b.Base, "", nil)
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

// gitPath resolves one of the checkout's Git paths to an absolute path.
func gitPath(g *git.Git, root, name string) (string, error) {
	value, err := g.RunCommand("rev-parse", "--git-path", name)
	if err != nil {
		return "", err
	}
	value = strings.TrimSuffix(value, "\n")
	if !filepath.IsAbs(value) {
		value = filepath.Join(root, value)
	}
	return value, nil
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
	dir, err := os.MkdirTemp("", "kwt-handoff-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	objects, err := gitPath(g, root, "objects")
	if err != nil {
		return nil, err
	}
	private := filepath.Join(dir, "objects")
	if err := os.Mkdir(private, 0700); err != nil {
		return nil, err
	}
	env := map[string]string{"GIT_INDEX_FILE": filepath.Join(dir, "index"), "GIT_OBJECT_DIRECTORY": private, "GIT_ALTERNATE_OBJECT_DIRECTORIES": quoteAlternate(objects)}
	if _, err := g.RunBytesWithEnvironment(env, "-c", "core.hooksPath="+filepath.Join(dir, "no-hooks"), "read-tree", b.Base); err != nil {
		return nil, errors.New("cannot read handoff base locally")
	}
	if err := b.apply(g, env, "--cached"); err != nil {
		return nil, err
	}
	raw, err := handoffOutput(ctx, g, nil, env, "diff-index", "--cached", "--raw", "-z", "--no-renames", "--no-abbrev", b.Base, "--")
	if err != nil {
		return nil, handoffCommandError(ctx, err, "cannot inspect handoff edits")
	}
	if err := checkHandoffPaths(raw); err != nil {
		return nil, err
	}
	if err := checkHandoffReplacements(ctx, g, b.Base, raw); err != nil {
		return nil, err
	}
	b.expected = &CheckpointDelta{raw: raw}
	return b, nil
}

type CheckpointDelta struct{ raw []byte }

func (b *Handoff) CheckFork(ctx context.Context, root string) (*CheckpointDelta, error) {
	_, err := validateHandoff(ctx, root, b)
	if err != nil {
		return nil, err
	}
	return b.expected, nil
}

func (b *Handoff) Verify(ctx context.Context, root string, expected *CheckpointDelta) error {
	if expected == nil {
		return errors.New("missing expected checkpoint delta")
	}
	g := git.NewOffline(ctx, root, nil)
	head, err := g.RunCommand("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || strings.TrimSpace(head) != b.Base {
		return errors.New("checkpoint checkout HEAD changed")
	}
	// Setup may touch other tracked files; only restored paths are checked.
	paths := map[string]bool{}
	for _, name := range expected.Paths() {
		paths[name] = true
	}
	flags, err := handoffOutput(ctx, g, nil, nil, "ls-files", "-v", "-z")
	if err != nil {
		return err
	}
	for _, entry := range bytes.Split(flags, []byte{0}) {
		if len(entry) >= 3 && (entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z') && paths[string(entry[2:])] {
			return errors.New("checkpoint index has hidden entries")
		}
	}
	raw, err := handoffOutput(ctx, g, nil, nil, "diff-index", "--cached", "--raw", "-z", "--no-renames", "--no-abbrev", b.Base, "--")
	if err != nil {
		return err
	}
	raw = scopeRaw(raw, paths)
	added := map[string]string{}
	for rest := expected.raw; len(rest) > 0; {
		meta, tail, ok := bytes.Cut(rest, []byte{0})
		name, next, found := bytes.Cut(tail, []byte{0})
		if !ok || !found {
			return errors.New("invalid expected delta")
		}
		fields := strings.Fields(strings.TrimPrefix(string(meta), ":"))
		if len(fields) == 5 && fields[4] == "A" {
			added[string(name)] = fields[1]
		}
		rest = next
	}
	empty, err := handoffOutput(ctx, g, bytes.NewReader(nil), nil, "hash-object", "-t", "blob", "--stdin")
	if err != nil {
		return err
	}
	emptyID := strings.TrimSpace(string(empty))
	for rest := raw; len(rest) > 0; {
		meta, tail, ok := bytes.Cut(rest, []byte{0})
		name, next, found := bytes.Cut(tail, []byte{0})
		fields := strings.Fields(strings.TrimPrefix(string(meta), ":"))
		if !ok || !found || len(fields) != 5 || fields[4] != "A" || strings.Trim(fields[2], "0") != "" || fields[3] != emptyID || added[string(name)] != fields[1] {
			return errors.New("checkpoint index contains staged changes")
		}
		rest = next
	}
	actual, err := b.stagedDelta(ctx, g, root)
	if err != nil {
		return err
	}
	if !bytes.Equal(scopeRaw(actual, paths), expected.raw) {
		return errors.New("checkpoint worktree differs from saved edits")
	}
	return nil
}

// stagedDelta reports the checkout's tracked delta from an isolated copy of the
// index.
func (b *Handoff) stagedDelta(ctx context.Context, g *git.Git, root string) ([]byte, error) {
	// Retain intent-to-add entries without changing the checkout's index or
	// writing blobs into its object store.
	dir, err := os.MkdirTemp("", "kwt-verify-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	index, err := gitPath(g, root, "index")
	if err != nil {
		return nil, err
	}
	privateIndex := filepath.Join(dir, "index")
	if err := copyRacyIndex(index, privateIndex); err != nil {
		return nil, err
	}
	objects, err := gitPath(g, root, "objects")
	if err != nil {
		return nil, err
	}
	privateObjects := filepath.Join(dir, "objects")
	if err := os.Mkdir(privateObjects, 0700); err != nil {
		return nil, err
	}
	env := map[string]string{"GIT_INDEX_FILE": privateIndex, "GIT_OBJECT_DIRECTORY": privateObjects, "GIT_ALTERNATE_OBJECT_DIRECTORIES": quoteAlternate(objects)}
	if _, err := g.RunBytesWithEnvironment(env, "add", "-u", "--"); err != nil {
		return nil, handoffCommandError(ctx, err, "cannot inspect checkpoint worktree")
	}
	return handoffOutput(ctx, g, nil, env, "diff-index", "--cached", "--raw", "-z", "--no-renames", "--no-abbrev", b.Base, "--")
}

// copyRacyIndex copies an index so that Git rehashes every entry. Git trusts an
// entry whose size and mtime seconds match the file, unless the entry is not
// older than the index file. An edit that keeps its size within the second of
// the checkout would otherwise pass for unchanged, so the copy gets the oldest
// mtime Git honors: a timestamp of zero turns the check off.
func copyRacyIndex(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, data, 0600); err != nil {
		return err
	}
	epoch := time.Unix(1, 0)
	return os.Chtimes(dst, epoch, epoch)
}

// scopeRaw keeps the raw records for the named paths. An empty set keeps
// nothing, unlike an empty Git pathspec. A malformed tail is kept so that
// callers reject it.
func scopeRaw(raw []byte, paths map[string]bool) []byte {
	var kept []byte
	for rest := raw; len(rest) > 0; {
		_, tail, ok := bytes.Cut(rest, []byte{0})
		name, next, found := bytes.Cut(tail, []byte{0})
		if !ok || !found {
			return append(kept, rest...)
		}
		if paths[string(name)] {
			kept = append(kept, rest[:len(rest)-len(next)]...)
		}
		rest = next
	}
	return kept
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
	if len(b.patch) == 0 {
		return ctx.Err()
	}
	g := git.NewOffline(ctx, dir, nil)
	if b.expected == nil {
		return b.apply(g, nil, "--intent-to-add")
	}
	if err := checkHandoffPaths(b.expected.raw); err != nil {
		return err
	}
	added, executable := handoffAdditions(b.expected.raw)
	// Git 2.45's apply --intent-to-add also changes tracked index entries.
	// Apply to the worktree first, then mark only validated additions as intent.
	if err := b.apply(g, nil); err != nil {
		return err
	}
	if err := markHandoffAdditions(ctx, g, added); err != nil {
		return err
	}
	// The saved mode decides, since core.filemode=false ignores the file's bit.
	return markHandoffAdditions(ctx, g, executable, "--chmod=+x")
}

// handoffAdditions splits validated additions by their saved executable bit.
func handoffAdditions(raw []byte) (added, executable []string) {
	for rest := raw; len(rest) > 0; {
		meta, tail, _ := bytes.Cut(rest, []byte{0})
		name, next, _ := bytes.Cut(tail, []byte{0})
		fields := strings.Fields(strings.TrimPrefix(string(meta), ":"))
		switch {
		case fields[4] != "A":
		case fields[1] == "100755":
			executable = append(executable, string(name))
		default:
			added = append(added, string(name))
		}
		rest = next
	}
	return added, executable
}

// checkHandoffReplacements refuses additions that would displace a tracked
// ancestor or descendant of the base tree: git add -N would stage that entry's
// deletion.
func checkHandoffReplacements(ctx context.Context, g *git.Git, base string, raw []byte) error {
	added := slices.Concat(handoffAdditions(raw))
	if len(added) == 0 {
		return nil
	}
	tree, err := handoffOutput(ctx, g, nil, nil, "ls-tree", "-r", "-z", "--name-only", base)
	if err != nil {
		return handoffCommandError(ctx, err, "cannot inspect handoff base")
	}
	files, dirs := map[string]bool{}, map[string]bool{}
	for name := range strings.SplitSeq(string(tree), "\x00") {
		files[name] = true
		for dir := path.Dir(name); dir != "." && !dirs[dir]; dir = path.Dir(dir) {
			dirs[dir] = true
		}
	}
	for _, name := range added {
		if dirs[name] {
			return errHandoffReplacement
		}
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if files[dir] {
				return errHandoffReplacement
			}
		}
	}
	return nil
}

var errHandoffReplacement = errors.New("handoff cannot restore file/directory replacements as unstaged edits")

// markHandoffAdditions records paths as intent-to-add in bounded batches.
func markHandoffAdditions(ctx context.Context, g *git.Git, paths []string, extra ...string) error {
	for start := 0; start < len(paths); {
		end, size := start, 0
		for end < len(paths) && (end == start || (end-start < 128 && size+len(paths[end])+1 <= 12000)) {
			size += len(paths[end]) + 1
			end++
		}
		args := append([]string{"--literal-pathspecs", "add", "--intent-to-add", "--force"}, extra...)
		args = append(append(args, "--"), paths[start:end]...)
		if err := g.RunWithStreams(nil, io.Discard, nil, args...); err != nil {
			return handoffCommandError(ctx, err, "cannot mark checkpoint additions")
		}
		start = end
	}
	return nil
}

// Paths reports the validated paths in this delta.
func (d *CheckpointDelta) Paths() []string {
	var paths []string
	for raw := d.raw; len(raw) > 0; {
		_, rest, ok := bytes.Cut(raw, []byte{0})
		name, tail, found := bytes.Cut(rest, []byte{0})
		if !ok || !found {
			break
		}
		paths = append(paths, string(name))
		raw = tail
	}
	return paths
}
