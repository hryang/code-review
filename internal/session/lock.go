// Package session manages Review Session locking, atomic persistence,
// Finding ID assignment, and lifecycle transitions.
package session

import (
	"errors"
	"fmt"
	"math"
	"os"
	"syscall"

	"github.com/hryang/code-review/internal/statefs"
)

const (
	sessionsDirName = "sessions"
	lockFileName    = "workspace.lock"
)

// ErrLocked is returned when another cr process already holds workspace.lock.
var ErrLocked = errors.New("another cr session operation is already running")

// Lock represents an exclusive non-blocking flock held on
// worktrees/<wt-hash8>/workspace.lock inside CR_HOME.
type Lock struct {
	file *os.File
	path string
}

// AcquireLock acquires a non-blocking exclusive flock on
// worktrees/<wt-hash8>/workspace.lock via statefs.RepoRoot.
func AcquireLock(root *statefs.RepoRoot) (*Lock, error) {
	if root == nil {
		return nil, errors.New("statefs repo root is required to acquire workspace lock")
	}
	wtRel := root.WorktreeRel()
	if err := root.MkdirAll(wtRel, 0o700); err != nil {
		return nil, fmt.Errorf("create worktree state dir %s: %w", wtRel, err)
	}

	lockRel := root.WorktreeRel(lockFileName)
	f, err := root.OpenLockFile(lockRel, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open workspace lock %s: %w", lockRel, err)
	}

	fd := f.Fd()
	if fd > math.MaxInt {
		_ = f.Close()
		return nil, fmt.Errorf("lock file descriptor overflow for %s", lockRel)
	}

	if err := syscall.Flock(int(fd), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("%w (%s)", ErrLocked, lockRel)
		}
		return nil, fmt.Errorf("acquire workspace lock %s: %w", lockRel, err)
	}

	return &Lock{file: f, path: lockRel}, nil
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
