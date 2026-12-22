// Package session manages Review Session locking, atomic persistence,
// Finding ID assignment, and lifecycle transitions.
package session

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"syscall"

	"github.com/hryang/code-review/internal/config"
)

const (
	reviewDirName   = ".review"
	sessionsDirName = "sessions"
	lockFileName    = "workspace.lock"
)

// ErrLocked is returned when another cr process already holds workspace.lock.
var ErrLocked = errors.New("another cr session operation is already running")

// Lock represents an exclusive non-blocking flock held on .review/sessions/workspace.lock.
type Lock struct {
	file *os.File
	path string
}

// AcquireLock ensures .review/.gitignore exists and acquires a non-blocking
// exclusive flock on .review/sessions/workspace.lock.
func AcquireLock(repoRoot string) (*Lock, error) {
	if repoRoot == "" {
		return nil, errors.New("repo root is required to acquire workspace lock")
	}
	root := filepath.Clean(repoRoot)
	if err := config.EnsureLocalGitignore(root); err != nil {
		return nil, fmt.Errorf("ensure local gitignore: %w", err)
	}

	sessionsDir := filepath.Join(root, reviewDirName, sessionsDirName)
	if err := os.MkdirAll(sessionsDir, 0o750); err != nil {
		return nil, fmt.Errorf("create sessions dir %s: %w", sessionsDir, err)
	}

	lockPath := filepath.Clean(filepath.Join(sessionsDir, lockFileName))
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open workspace lock %s: %w", lockPath, err)
	}

	fd := f.Fd()
	if fd > math.MaxInt {
		_ = f.Close()
		return nil, fmt.Errorf("lock file descriptor overflow for %s", lockPath)
	}

	if err := syscall.Flock(int(fd), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("%w (%s)", ErrLocked, lockPath)
		}
		return nil, fmt.Errorf("acquire workspace lock %s: %w", lockPath, err)
	}

	return &Lock{file: f, path: lockPath}, nil
}

// Release releases the held workspace flock and closes the underlying file descriptor.
func (l *Lock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil

	var unlockErr error
	fd := f.Fd()
	if fd <= math.MaxInt {
		unlockErr = syscall.Flock(int(fd), syscall.LOCK_UN)
	}
	closeErr := f.Close()
	if unlockErr != nil {
		return fmt.Errorf("unlock %s: %w", l.path, unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close lock %s: %w", l.path, closeErr)
	}
	return nil
}
