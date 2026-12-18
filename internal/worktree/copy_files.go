package worktree

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"go.kenn.io/kwt/internal/filesystem"
)

// CopyFilesWithGlob copies files from srcRoot to dstRoot, supporting glob patterns and preserving directory structure.
// Errors are returned for each failed copy, but copying continues for all files.
func CopyFilesWithGlob(fs filesystem.FileSystemInterface, srcRoot, dstRoot string, patterns []string) []error {
	var errs []error
	for _, pattern := range patterns {
		patternErrs := copyFilesForPattern(fs, srcRoot, dstRoot, pattern)
		errs = append(errs, patternErrs...)
	}
	return errs
}

func copyFileMatches(srcRoot, pattern string) ([]string, error) {
	return doublestar.Glob(os.DirFS(srcRoot), pattern)
}

// copyFilesForPattern processes a single glob pattern and copies matching files.
func copyFilesForPattern(fs filesystem.FileSystemInterface, srcRoot, dstRoot, pattern string) []error {
	// matches are relative paths from srcRoot
	matches, err := copyFileMatches(srcRoot, pattern)
	if err != nil {
		return []error{fmt.Errorf("invalid glob pattern %q: %w", pattern, err)}
	}

	return copyFileMatchesTo(fs, srcRoot, dstRoot, matches)
}

func copyFileMatchesTo(fs filesystem.FileSystemInterface, srcRoot, dstRoot string, matches []string) []error {
	var errs []error
	for _, relPath := range matches {
		srcPath := filepath.Join(srcRoot, relPath)
		info, err := fs.Stat(srcPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("stat %q: %w", srcPath, err))
			continue
		}
		if info.IsDir() {
			continue
		}

		if err := copySingleFile(fs, srcRoot, dstRoot, srcPath); err != nil {
			errs = append(errs, err)
		}
	}

	return errs
}

// copyFileMatchesInRoot confines copies even if a destination symlink changes after preflight.
// Exclusive copies also never overwrite, follow a destination symlink, or open
// non-regular sources.
func copyFileMatchesInRoot(srcRoot, dstRoot string, matches []string, exclusive bool) []error {
	root, err := os.OpenRoot(dstRoot)
	if err != nil {
		return []error{fmt.Errorf("open copy destination %q: %w", dstRoot, err)}
	}
	defer root.Close()
	var errs []error
	for _, relPath := range matches {
		srcPath := filepath.Join(srcRoot, relPath)
		info, err := os.Stat(srcPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("stat %q: %w", srcPath, err))
			continue
		}
		if info.IsDir() || exclusive && !info.Mode().IsRegular() {
			continue
		}
		if err := copyFileInRoot(root, srcPath, relPath, exclusive); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func copyFileInRoot(root *os.Root, srcPath, relPath string, exclusive bool) error {
	if err := mkdirInRoot(root, filepath.Dir(relPath), exclusive); err != nil {
		return fmt.Errorf("create directory for %q: %w", relPath, err)
	}
	return copyFileStream(srcPath, relPath,
		func() (io.ReadCloser, error) { return os.Open(srcPath) },
		func() (io.WriteCloser, error) {
			return root.OpenFile(relPath, rootCopyFlags(exclusive), 0666)
		})
}

func rootCopyFlags(exclusive bool) int {
	if exclusive {
		return os.O_WRONLY | os.O_CREATE | os.O_EXCL
	}
	return os.O_WRONLY | os.O_CREATE | os.O_TRUNC
}

// mkdirInRoot creates dir. Exclusive copies refuse an existing non-directory
// component because MkdirAll would follow an in-root symlink.
func mkdirInRoot(root *os.Root, dir string, exclusive bool) error {
	if !exclusive {
		return root.MkdirAll(dir, 0755)
	}
	current := "."
	for _, part := range strings.Split(dir, string(filepath.Separator)) {
		if part == "." {
			continue
		}
		current = filepath.Join(current, part)
		fi, err := root.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			err = root.Mkdir(current, 0755)
		} else if err == nil && !fi.IsDir() {
			err = fmt.Errorf("copy destination component %q is not a directory", current)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// copySingleFile copies a single file from srcPath to the corresponding path under dstRoot.
func copySingleFile(fs filesystem.FileSystemInterface, srcRoot, dstRoot, srcPath string) error {
	relPath, err := filepath.Rel(srcRoot, srcPath)
	if err != nil {
		return fmt.Errorf("compute relative path for %q: %w", srcPath, err)
	}

	dstPath := filepath.Join(dstRoot, relPath)
	if err := fs.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
		return fmt.Errorf("create directory for %q: %w", dstPath, err)
	}
	return copyFileStream(srcPath, dstPath,
		func() (io.ReadCloser, error) { return fs.Open(srcPath) },
		func() (io.WriteCloser, error) { return fs.Create(dstPath) })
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
