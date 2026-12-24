// Package session manages Review Session locking, atomic persistence,
// Finding ID assignment, and lifecycle transitions.
package session

import (
	"errors"
	"fmt"
	"os"

	"github.com/hryang/code-review/internal/statefs"
)

const (
	sessionsDirName = "sessions"
	lockFileName    = "workspace.lock"
)

// ErrLocked is returned when another cr process already holds workspace.lock.
var ErrLocked = errors.New("another cr session operation is already running")

// Lock represents an exclusive non-blocking OS file lock held on
// worktrees/<wt-hash8>/workspace.lock inside CR_HOME.
type Lock struct {
	file *os.File
	path string
}

// AcquireLock acquires a non-blocking exclusive lock on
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

	if err := lockExclusiveNB(f); err != nil {
		_ = f.Close()
		if errors.Is(err, ErrLocked) {
			return nil, fmt.Errorf("%w (%s)", ErrLocked, lockRel)
		}
		return nil, fmt.Errorf("acquire workspace lock %s: %w", lockRel, err)
	}

	return &Lock{file: f, path: lockRel}, nil
}

// Release releases the held workspace lock and closes the underlying file descriptor.
func (l *Lock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil

	unlockErr := unlockFile(f)
	closeErr := f.Close()
	if unlockErr != nil {
		return fmt.Errorf("unlock %s: %w", l.path, unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close lock %s: %w", l.path, closeErr)
	}
	return nil
}
