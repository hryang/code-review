package statefs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

var tempSeq atomic.Uint64

// pathRoot opens an os.Root anchored at the nearest existing directory strictly
// containing target and returns the root together with target's path relative
// to that root.
func pathRoot(target string) (*os.Root, string, error) {
	abs, err := cleanAbsPath(target)
	if err != nil {
		return nil, "", fmt.Errorf("resolve path %q: %w", target, err)
	}
	cur := filepath.Dir(abs)
	if cur == abs {
		return nil, "", fmt.Errorf("path %s has no containing directory", abs)
	}
	for {
		info, statErr := os.Stat(cur)
		if statErr == nil {
			if !info.IsDir() {
				return nil, "", fmt.Errorf("path parent %s is not a directory", cur)
			}
			root, openErr := os.OpenRoot(cur)
			if openErr != nil {
				return nil, "", fmt.Errorf("open root %s: %w", cur, openErr)
			}
			rel, relErr := filepath.Rel(cur, abs)
			if relErr != nil {
				_ = root.Close()
				return nil, "", fmt.Errorf("resolve %s relative to %s: %w", abs, cur, relErr)
			}
			return root, rel, nil
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return nil, "", fmt.Errorf("stat %s: %w", cur, statErr)
		}
		next := filepath.Dir(cur)
		if next == cur {
			return nil, "", fmt.Errorf("no existing ancestor directory for %s", abs)
		}
		cur = next
	}
}

// MkdirAllPath creates path and any missing parents, confined to the nearest
// existing ancestor directory via *os.Root.
func MkdirAllPath(path string, perm os.FileMode) error {
	root, rel, err := pathRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if mkErr := root.MkdirAll(rel, perm); mkErr != nil {
		return fmt.Errorf("mkdir %s: %w", path, mkErr)
	}
	return nil
}

// RemovePath deletes path (or a symlink at path without following it), confined
// to the nearest existing ancestor directory via *os.Root.
func RemovePath(path string) error {
	root, rel, err := pathRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if rmErr := root.Remove(rel); rmErr != nil {
		return fmt.Errorf("remove %s: %w", path, rmErr)
	}
	return nil
}

// RemoveAllPath recursively removes path, confined to the nearest existing
// ancestor directory via *os.Root. Missing paths are ignored like os.RemoveAll.
func RemoveAllPath(path string) error {
	root, rel, err := pathRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if rmErr := root.RemoveAll(rel); rmErr != nil {
		return fmt.Errorf("remove all %s: %w", path, rmErr)
	}
	return nil
}

// WriteFilePath writes data to path with perm without creating missing parent
// directories. It intentionally uses os.WriteFile at this statefs boundary:
// os.Root.OpenFile adds O_NOFOLLOW on Unix, and concurrent creation of the same
// new path via O_NOFOLLOW|O_CREAT can return ENOENT on Darwin.
func WriteFilePath(path string, data []byte, perm os.FileMode) error {
	clean, err := cleanAbsPath(path)
	if err != nil {
		return fmt.Errorf("resolve write path %q: %w", path, err)
	}
	if writeErr := os.WriteFile(clean, data, perm); writeErr != nil {
		return fmt.Errorf("write %s: %w", clean, writeErr)
	}
	return nil
}

// WriteFileAtomicPath writes data to a temporary sibling of path and atomically
// renames it into place, confined to the nearest existing ancestor directory via
// *os.Root. Missing parent directories are not created.
func WriteFileAtomicPath(path string, data []byte, perm os.FileMode) error {
	root, rel, err := pathRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	dir := filepath.Dir(rel)
	base := filepath.Base(rel)
	tmpRel := filepath.Join(dir, fmt.Sprintf(".%s.tmp-%d-%d-%d", base, os.Getpid(), time.Now().UnixNano(), tempSeq.Add(1)))
	tmpFile, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", path, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpRel)
		}
	}()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp file for %s: %w", path, err)
	}
	if err := tmpFile.Chmod(perm); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod temp file for %s: %w", path, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file for %s: %w", path, err)
	}
	if err := root.Rename(tmpRel, rel); err != nil {
		return fmt.Errorf("rename temp file into %s: %w", path, err)
	}
	cleanup = false
	return nil
}

// WriteFileWithModTimePath writes data to path with perm and then sets its
// modification time (best-effort, matching prior snapshot behavior).
func WriteFileWithModTimePath(path string, data []byte, perm os.FileMode, modTime time.Time) error {
	root, rel, err := pathRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if writeErr := root.WriteFile(rel, data, perm); writeErr != nil {
		return fmt.Errorf("write %s: %w", path, writeErr)
	}
	_ = root.Chtimes(rel, modTime, modTime)
	return nil
}

// SymlinkPath creates linkPath as a symbolic link to target, confined to the
// nearest existing ancestor directory of linkPath via *os.Root.
func SymlinkPath(target, linkPath string) error {
	root, rel, err := pathRoot(linkPath)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if linkErr := root.Symlink(target, rel); linkErr != nil {
		return fmt.Errorf("symlink %s -> %s: %w", linkPath, target, linkErr)
	}
	return nil
}

// TempDir creates a temporary directory under os.TempDir().
func TempDir(pattern string) (string, error) {
	return os.MkdirTemp("", pattern)
}

// TempFile creates a temporary file under os.TempDir(), writes content when
// non-empty, and returns its path plus a cleanup function that removes it.
func TempFile(pattern, content string) (path string, cleanup func(), err error) {
	tmp, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", nil, fmt.Errorf("create temp file %s: %w", pattern, err)
	}
	path = tmp.Name()
	cleanup = func() {
		_ = os.Remove(path)
	}
	if content != "" {
		if _, err := tmp.WriteString(content); err != nil {
			_ = tmp.Close()
			cleanup()
			return "", nil, fmt.Errorf("write temp file %s: %w", path, err)
		}
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("close temp file %s: %w", path, err)
	}
	return path, cleanup, nil
}
