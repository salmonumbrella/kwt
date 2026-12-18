package worktree

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kwt/internal/git"
)

// ApplyPreview describes a merge against a pinned local target.
type ApplyPreview struct {
	ID                   string   `json:"id"`
	Status               string   `json:"status"`
	Reason               string   `json:"reason,omitempty"`
	Message              string   `json:"message,omitempty"`
	Digest               string   `json:"digest"`
	Base                 string   `json:"base"`
	Target               string   `json:"target,omitempty"`
	Tree                 string   `json:"tree,omitempty"`
	Result               string   `json:"result,omitempty"`
	Conflicts            []string `json:"conflicts,omitempty"`
	ConflictPathEncoding string   `json:"conflict_path_encoding,omitempty"`
	Untracked            int      `json:"untracked"`
	ChangedPaths         *int     `json:"changed_paths,omitempty"`
	handoff              *Handoff
	delta                *CheckpointDelta
}

func (p *ApplyPreview) unable(ctx context.Context, reason string, err error) (*ApplyPreview, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	p.Status, p.Reason, p.Message = "unable", reason, err.Error()
	p.Result = ""
	return p, nil
}

// Fork returns the verified delta for a clean preview.
func (p *ApplyPreview) Fork() (*Handoff, *CheckpointDelta, error) {
	if p.Status != "clean" {
		return nil, nil, fmt.Errorf("checkpoint merge is %s: %s %v", p.Status, p.Message, p.Conflicts)
	}
	if p.handoff == nil || p.delta == nil {
		return nil, nil, errors.New("missing verified checkpoint delta")
	}
	return p.handoff, p.delta, nil
}

func exitCode(err error) int {
	var e *exec.ExitError
	if errors.As(err, &e) {
		return e.ExitCode()
	}
	return -1
}

// PreviewApply computes a merge without writing objects to the source repository.
func PreviewApply(ctx context.Context, root string, cp *Checkpoint, onto string) (*ApplyPreview, error) {
	p := &ApplyPreview{ID: cp.ID, Digest: cp.Digest(), Base: cp.Base, Untracked: cp.Untracked}
	if err := git.RequireVersionContext(ctx, 2, 45); err != nil {
		return p.unable(ctx, "unsupported_git", err)
	}
	if err := cp.Handoff.Check(ctx, root); err != nil {
		return p.unable(ctx, "checkpoint_unusable", err)
	}
	g := git.NewCapture(ctx, root)
	target, err := g.RunCommand("rev-parse", "--verify", "--end-of-options", onto)
	if err != nil {
		return p.unable(ctx, "target_unavailable", err)
	}
	target = strings.TrimSpace(target)
	config, err := mergeConfig(g)
	if err != nil {
		var unsupported *unsupportedConfig
		if errors.As(err, &unsupported) {
			return p.unable(ctx, "unsupported_merge_config", err)
		}
		return p.unable(ctx, "merge_failed", err)
	}
	format, err := g.RunCommand("rev-parse", "--show-object-format")
	if err != nil {
		return p.unable(ctx, "merge_failed", err)
	}
	objects, err := gitPath(g, root, "objects")
	if err != nil {
		return p.unable(ctx, "merge_failed", err)
	}
	dir, err := os.MkdirTemp("", "kwt-apply-")
	if err != nil {
		return p.unable(ctx, "merge_failed", err)
	}
	defer os.RemoveAll(dir)
	env := map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_SYSTEM": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1", "GIT_ATTR_NOSYSTEM": "1"}
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "PROGRAMDATA"} {
		env[k] = dir
	}
	private := filepath.Join(dir, "repo.git")
	if _, err = g.RunBytesWithEnvironment(env, "init", "--bare", "--template=", "--object-format="+strings.TrimSpace(format), private); err != nil {
		return p.unable(ctx, "merge_failed", err)
	}
	env["GIT_DIR"] = private
	env["GIT_OBJECT_DIRECTORY"] = filepath.Join(private, "objects")
	env["GIT_ALTERNATE_OBJECT_DIRECTORIES"] = quoteAlternate(objects)
	env["GIT_INDEX_FILE"] = filepath.Join(dir, "index")
	output, err := g.RunBytesWithEnvironment(env, "rev-parse", "--verify", target+"^{commit}")
	if err != nil {
		return p.unable(ctx, "target_unavailable", err)
	}
	p.Target = strings.TrimSpace(string(output))
	if _, err = g.RunBytesWithEnvironment(env, "read-tree", cp.Base); err != nil {
		return p.unable(ctx, "merge_failed", err)
	}
	if err = cp.apply(g, env, "--cached"); err != nil {
		return p.unable(ctx, "merge_failed", err)
	}
	output, err = g.RunBytesWithEnvironment(env, "write-tree")
	if err != nil {
		return p.unable(ctx, "merge_failed", err)
	}
	p.Tree = strings.TrimSpace(string(output))
	if err = checkMergeAttributes(ctx, g, env, cp.Base, p.Target, p.Tree); err != nil {
		var unsupported *unsupportedAttributes
		if errors.As(err, &unsupported) {
			return p.unable(ctx, "unsupported_merge_attributes", err)
		}
		return p.unable(ctx, "merge_failed", err)
	}
	args := append([]string{}, config.flags...)
	args = append(args, "--attr-source="+p.Target, "merge-tree", "--write-tree", "--name-only", "-z", "--merge-base="+cp.Base)
	args = append(args, config.options...)
	args = append(args, p.Target, p.Tree)
	var result patchBuffer
	err = g.RunWithStreams(nil, &result, env, args...)
	if errors.Is(err, errHandoffLimit) {
		return p.unable(ctx, "merge_failed", err)
	}
	code := 0
	if err != nil {
		code = exitCode(err)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if code != 0 && code != 1 {
		return p.unable(ctx, "merge_failed", fmt.Errorf("merge-tree exited with class %d: %w", code, err))
	}
	records := bytes.Split(result.buf.Bytes(), []byte{0})
	if len(records) < 2 || len(records[len(records)-1]) != 0 || len(records[0]) != len(p.Target) {
		return p.unable(ctx, "merge_failed", errors.New("malformed merge-tree output"))
	}
	if _, err = hex.DecodeString(string(records[0])); err != nil {
		return p.unable(ctx, "merge_failed", errors.New("invalid merge tree ID"))
	}
	if code == 0 && len(records) != 2 {
		return p.unable(ctx, "merge_failed", errors.New("malformed clean merge output"))
	}
	if code == 1 {
		p.Status = "conflicted"
		separator := -1
		for i := 1; i < len(records)-1; i++ {
			if len(records[i]) == 0 {
				separator = i
				break
			}
		}
		if separator < 0 {
			return p.unable(ctx, "merge_failed", errors.New("missing merge message separator"))
		}
		p.Conflicts, p.ConflictPathEncoding, err = parseConflictPaths(records[1:separator])
		if err != nil {
			return p.unable(ctx, "merge_failed", err)
		}
		p.Message, err = parseMergeMessages(records[separator+1 : len(records)-1])
		if err != nil {
			return p.unable(ctx, "merge_failed", err)
		}
		return p, nil
	}
	p.Result = string(records[0])
	patch, err := handoffDiff(ctx, g, p.Target, p.Result, env)
	if err != nil {
		return p.unable(ctx, "merge_failed", err)
	}
	b := &Handoff{Version: 1, Project: cp.Project, Label: cp.Label, Base: p.Target, Size: len(patch), patch: patch}
	delta := &CheckpointDelta{}
	if len(patch) != 0 {
		delta, err = b.CheckFork(ctx, root)
		if err != nil {
			return p.unable(ctx, "merge_failed", err)
		}
	}
	p.handoff, p.delta = b, delta
	count := len(delta.Paths())
	p.ChangedPaths = &count
	p.Status = "clean"
	return p, nil
}

func parseMergeMessages(records [][]byte) (string, error) {
	var messages []string
	for len(records) > 0 {
		n, err := strconv.Atoi(string(records[0]))
		if err != nil || n < 0 || n > len(records)-3 {
			return "", errors.New("malformed merge message")
		}
		message := string(records[n+2])
		unsafe := !utf8.ValidString(message) || strings.IndexFunc(message, func(r rune) bool {
			return unicode.IsControl(r) && r != '\n' && r != '\t'
		}) >= 0
		if unsafe {
			message = strconv.QuoteToASCII(message)
		} else {
			message = strings.TrimSuffix(message, "\n")
		}
		messages = append(messages, message)
		records = records[n+3:]
	}
	return strings.Join(messages, "\n"), nil
}

// Quote every path if any path is not UTF-8, so the encoding is unambiguous.
func parseConflictPaths(records [][]byte) ([]string, string, error) {
	seen := map[string]bool{}
	quoted := false
	for _, name := range records {
		if len(name) == 0 {
			return nil, "", errors.New("invalid conflict path")
		}
		quoted = quoted || !utf8.Valid(name)
		seen[string(name)] = true
	}
	paths := make([]string, 0, len(seen))
	for name := range seen {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	if quoted {
		for i, name := range paths {
			paths[i] = strconv.QuoteToASCII(name)
		}
		return paths, "go-quoted", nil
	}
	return paths, "", nil
}

type mergeSettings struct{ flags, options []string }
type unsupportedConfig struct{ key string }

func (e *unsupportedConfig) Error() string { return "unsupported merge configuration: " + e.key }

func mergeConfig(g *git.Git) (mergeSettings, error) {
	var s mergeSettings
	raw, err := g.RunBytesWithEnvironment(nil, "config", "-z", "--get-regexp", `^(merge\..+\..+|merge\.(renormalize|default|renames|directoryrenames|renamelimit|conflictstyle)|diff\.(renames|renamelimit|algorithm))$`)
	if err != nil {
		if exitCode(err) == 1 {
			return s, nil
		}
		return s, err
	}
	for _, record := range bytes.Split(raw, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		key, value, has := strings.Cut(string(record), "\n")
		lower := strings.ToLower(key)
		if lower == "merge.renormalize" || (strings.HasPrefix(lower, "merge.") && strings.Count(key, ".") >= 2) {
			return s, &unsupportedConfig{key}
		}
		if lower == "diff.algorithm" {
			s.options = append(s.options, "-Xdiff-algorithm="+value)
			continue
		}
		arg := key
		if has {
			arg += "=" + value
		}
		s.flags = append(s.flags, "-c", arg)
	}
	return s, nil
}

type unsupportedAttributes struct{ path string }

func (e *unsupportedAttributes) Error() string {
	return fmt.Sprintf("unsupported merge attributes for %q", e.path)
}

// A merge driver runs only where both sides changed a path, so the target side
// contributes only added paths (which cover rename destinations) and the
// checkpoint side contributes every changed path.
func checkMergeAttributes(ctx context.Context, g *git.Git, env map[string]string, base, target, tree string) error {
	names := map[string]bool{}
	for _, side := range []struct{ rev, filter string }{{target, "--diff-filter=A"}, {tree, "--diff-filter=ACDMRTUXB"}} {
		raw, err := handoffOutput(ctx, g, nil, env, "diff-tree", "-r", "-z", "--name-only", "--no-renames", side.filter, base, side.rev)
		if err != nil {
			return err
		}
		if len(raw) > 0 && raw[len(raw)-1] != 0 {
			return errors.New("malformed diff-tree output")
		}
		for _, name := range bytes.Split(raw, []byte{0}) {
			if len(name) > 0 {
				names[string(name)] = true
			}
		}
	}
	if len(names) == 0 {
		return nil
	}
	paths := make([]string, 0, len(names))
	for name := range names {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	if err := checkLocalMergeAttributes(ctx, g, env, target, paths); err != nil {
		return err
	}
	input := []byte(strings.Join(paths, "\x00") + "\x00")
	args := []string{"--attr-source=" + target, "check-attr", "-z", "--stdin", "merge"}
	private, err := handoffOutput(ctx, g, bytes.NewReader(input), env, args...)
	if err != nil {
		return err
	}
	actual, err := handoffOutput(ctx, g, bytes.NewReader(input), nil, args...)
	if err != nil {
		return err
	}
	parse := func(raw []byte) (map[string]string, error) {
		parts := bytes.Split(raw, []byte{0})
		if len(parts) != len(paths)*3+1 || len(parts[len(parts)-1]) != 0 {
			return nil, errors.New("malformed check-attr output")
		}
		values := map[string]string{}
		for i := 0; i < len(parts)-1; i += 3 {
			name := string(parts[i])
			if !names[name] || string(parts[i+1]) != "merge" {
				return nil, errors.New("malformed check-attr record")
			}
			if _, ok := values[name]; ok {
				return nil, errors.New("duplicate check-attr record")
			}
			values[name] = string(parts[i+2])
		}
		return values, nil
	}
	a, err := parse(private)
	if err != nil {
		return err
	}
	b, err := parse(actual)
	if err != nil {
		return err
	}
	for _, name := range paths {
		v := a[name]
		if v != b[name] || (v != "unspecified" && v != "set" && v != "unset" && v != "text" && v != "binary" && v != "union") {
			return &unsupportedAttributes{name}
		}
	}
	return nil
}

// Git's attribute lookup can silently ignore a missing promisor blob. Verify
// the target's relevant attribute blobs before interpreting its answers.
func checkLocalMergeAttributes(ctx context.Context, g *git.Git, env map[string]string, target string, paths []string) error {
	wanted := map[string]bool{".gitattributes": true}
	for _, name := range paths {
		for i := strings.IndexByte(name, '/'); i >= 0; {
			wanted[name[:i]+"/.gitattributes"] = true
			next := strings.IndexByte(name[i+1:], '/')
			if next < 0 {
				break
			}
			i += next + 1
		}
	}
	pathsWanted := make([]string, 0, len(wanted))
	for name := range wanted {
		pathsWanted = append(pathsWanted, name)
	}
	sort.Strings(pathsWanted)
	var ids []string
	for start := 0; start < len(pathsWanted); {
		end, size := start, 0
		for end < len(pathsWanted) && (end == start || (end-start < 128 && size+len(pathsWanted[end])+1 <= 12000)) {
			size += len(pathsWanted[end]) + 1
			end++
		}
		args := []string{"--literal-pathspecs", "ls-tree", "-z", "--full-tree", target, "--"}
		args = append(args, pathsWanted[start:end]...)
		raw, err := handoffOutput(ctx, g, nil, env, args...)
		if err != nil {
			return err
		}
		if len(raw) > 0 && raw[len(raw)-1] != 0 {
			return errors.New("malformed attribute tree listing")
		}
		for _, record := range bytes.Split(raw, []byte{0}) {
			if len(record) == 0 {
				continue
			}
			meta, name, ok := bytes.Cut(record, []byte{'\t'})
			fields := strings.Fields(string(meta))
			if !ok || len(fields) != 3 {
				return errors.New("malformed attribute tree record")
			}
			if wanted[string(name)] && fields[1] == "blob" && (fields[0] == "100644" || fields[0] == "100755") {
				ids = append(ids, fields[2])
			}
		}
		start = end
	}
	if len(ids) == 0 {
		return nil
	}
	checked, err := handoffOutput(ctx, g, strings.NewReader(strings.Join(ids, "\n")+"\n"), env, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return err
	}
	lines := strings.Split(string(checked), "\n")
	if len(lines) != len(ids)+1 || lines[len(lines)-1] != "" {
		return errors.New("malformed attribute object listing")
	}
	for i, id := range ids {
		if lines[i] != id+" blob" {
			return errors.New("target merge attributes are not available locally")
		}
	}
	return nil
}
