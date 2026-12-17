package worktree

import (
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"

	"github.com/bmatcuk/doublestar/v4"
	"go.kenn.io/kwt/internal/filesystem"
)

// Copy outcome reasons describe how a rule affects a path.
const (
	CopyReasonSymlinkDestination     = "symlink_destination"
	CopyReasonInvalidGlob            = "invalid_glob"
	CopyReasonUnmatched              = "unmatched"
	CopyReasonNewFile                = "new_file"
	CopyReasonTrackedDestination     = "tracked_destination"
	CopyReasonBaseUnknown            = "base_unknown"
	CopyReasonDuplicate              = "duplicate"
	CopyReasonParentIsFile           = "parent_is_file"
	CopyReasonDestinationIsDirectory = "destination_is_directory"
	CopyReasonSubmoduleDestination   = "submodule_destination"
	CopyReasonSourceError            = "source_error"
	CopyReasonNoRule                 = "no_rule"
	CopyReasonEscapesRepository      = "escapes_repository"
	CopyReasonUnreviewed             = "unreviewed"
)

// CopyDecision records the first rule's decision for a source path.
type CopyDecision struct {
	Rule   int    `json:"rule"`
	Path   string `json:"path,omitempty"`
	Action string `json:"action"`
	Reason string `json:"reason"`
}

// CopyFilesWithGlob copies files into a directory. fs is used for source stat;
// confined destination writes use the operating system filesystem.
func CopyFilesWithGlob(fs filesystem.FileSystemInterface, srcRoot, dstRoot string, patterns []string) []error {
	return writeCopies(srcRoot, dstRoot, planCopies(fs, srcRoot, patterns, map[string]string{}))
}

func copyFileMatches(srcRoot, pattern string) ([]string, error) {
	return doublestar.Glob(os.DirFS(srcRoot), pattern)
}

func planCopies(fs filesystem.FileSystemInterface, srcRoot string, patterns []string, tracked map[string]string) []CopyDecision {
	var decisions []CopyDecision
	source, rootErr := os.OpenRoot(srcRoot)
	if rootErr == nil {
		defer source.Close()
	}
	seen := map[string]bool{}
	for i, pattern := range patterns {
		if !filepath.IsLocal(filepath.FromSlash(pattern)) {
			decisions = append(decisions, CopyDecision{Rule: i + 1, Action: "blocked", Reason: CopyReasonEscapesRepository})
			continue
		}
		matches, err := copyFileMatches(srcRoot, pattern)
		if err != nil {
			decisions = append(decisions, CopyDecision{Rule: i + 1, Action: "skip", Reason: CopyReasonInvalidGlob})
			continue
		}
		if len(matches) == 0 {
			decisions = append(decisions, CopyDecision{Rule: i + 1, Action: "skip", Reason: CopyReasonUnmatched})
			continue
		}
		for _, name := range matches {
			if seen[name] {
				decisions = append(decisions, CopyDecision{Rule: i + 1, Path: name, Action: "skip", Reason: CopyReasonDuplicate})
				continue
			}
			info, err := fs.Stat(filepath.Join(srcRoot, filepath.FromSlash(name)))
			if err != nil {
				seen[name] = true
				decisions = append(decisions, CopyDecision{Rule: i + 1, Path: name, Action: "blocked", Reason: CopyReasonSourceError})
				continue
			}
			if rootErr != nil {
				seen[name] = true
				decisions = append(decisions, CopyDecision{Rule: i + 1, Path: name, Action: "blocked", Reason: CopyReasonSourceError})
				continue
			}
			info, err = source.Stat(filepath.FromSlash(name))
			if err != nil {
				seen[name] = true
				decisions = append(decisions, CopyDecision{Rule: i + 1, Path: name, Action: "blocked", Reason: CopyReasonEscapesRepository})
				continue
			}
			if info.IsDir() {
				continue
			}
			d := CopyDecision{Rule: i + 1, Path: name, Action: "copy", Reason: CopyReasonNewFile}
			seen[name] = true
			if tracked == nil {
				d.Reason = CopyReasonBaseUnknown
			}
			for ancestor := name; ancestor != "."; ancestor = path.Dir(ancestor) {
				mode, ok := tracked[ancestor]
				if !ok {
					continue
				}
				switch {
				case mode == "120000":
					d.Action, d.Reason = "blocked", CopyReasonSymlinkDestination
				case mode == "160000":
					d.Action, d.Reason = "blocked", CopyReasonSubmoduleDestination
				case ancestor == name && mode == "040000":
					d.Action, d.Reason = "blocked", CopyReasonDestinationIsDirectory
				case ancestor != name && mode != "040000":
					d.Action, d.Reason = "blocked", CopyReasonParentIsFile
				case ancestor == name:
					d.Reason = CopyReasonTrackedDestination
				}
				if d.Action == "blocked" {
					break
				}
			}
			decisions = append(decisions, d)
		}
	}
	return decisions
}

func writeCopies(srcRoot, dstRoot string, decisions []CopyDecision) []error {
	var paths []string
	var errs []error
	for _, d := range decisions {
		if d.Action == "copy" {
			paths = append(paths, filepath.FromSlash(d.Path))
		}
		if d.Action == "blocked" || d.Reason == CopyReasonInvalidGlob {
			errs = append(errs, fmt.Errorf("copy rule %d %q: %s", d.Rule, d.Path, d.Reason))
		}
	}
	if len(paths) > 0 {
		errs = append(errs, copyFileMatchesInRootPolicy(srcRoot, dstRoot, paths, true)...)
	}
	return errs
}

// copyFileMatchesInRoot confines source and destination access after planning.
func copyFileMatchesInRoot(srcRoot, dstRoot string, matches []string) []error {
	return copyFileMatchesInRootPolicy(srcRoot, dstRoot, matches, false)
}

func copyFileMatchesInRootPolicy(srcRoot, dstRoot string, matches []string, refuseLinks bool) []error {
	root, err := os.OpenRoot(dstRoot)
	if err != nil {
		return []error{fmt.Errorf("open copy destination %q: %w", dstRoot, err)}
	}
	defer root.Close()
	source, err := os.OpenRoot(srcRoot)
	if err != nil {
		return []error{fmt.Errorf("open copy source %q: %w", srcRoot, err)}
	}
	defer source.Close()
	var errs []error
	for _, relPath := range matches {
		srcPath := filepath.Join(srcRoot, relPath)
		info, err := source.Stat(relPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("stat %q: %w", srcPath, err))
			continue
		}
		if info.IsDir() {
			continue
		}
		if err := copyFileInRoot(source, root, srcPath, relPath, refuseLinks); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func copyFileInRoot(source, root *os.Root, srcPath, relPath string, refuseLinks bool) error {
	for part := relPath; part != "."; part = filepath.Dir(part) {
		info, err := root.Lstat(part)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("inspect destination %q: %w", part, err)
		}
		if refuseLinks && err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("destination %q is a symlink", part)
		}
	}
	if err := root.MkdirAll(filepath.Dir(relPath), 0755); err != nil {
		return fmt.Errorf("create directory for %q: %w", relPath, err)
	}
	return copyFileStream(srcPath, relPath,
		func() (io.ReadCloser, error) { return source.Open(relPath) },
		func() (io.WriteCloser, error) {
			return root.OpenFile(relPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0666)
		})
}

func copyFileStream(srcPath, dstPath string, openSrc func() (io.ReadCloser, error), openDst func() (io.WriteCloser, error)) (retErr error) {
	src, err := openSrc()
	if err != nil {
		return fmt.Errorf("open source file %q: %w", srcPath, err)
	}
	defer func() {
		if err := src.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("close source file %q: %w", srcPath, err)
		}
	}()
	dst, err := openDst()
	if err != nil {
		return fmt.Errorf("create destination file %q: %w", dstPath, err)
	}
	defer func() {
		if err := dst.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("close destination file %q: %w", dstPath, err)
		}
	}()
	if _, err := io.Copy(dst, src); err != nil {
		return fmt.Errorf("copy %q to %q: %w", srcPath, dstPath, err)
	}
	return nil
}
