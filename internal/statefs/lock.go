package statefs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const lockPollInterval = 100 * time.Millisecond

// AcquireDirLock creates an exclusive lock directory and returns a release
// function. It is portable across platforms and serializes concurrent processes
// sharing a CR_HOME cache without touching the reviewed repository.
func AcquireDirLock(ctx context.Context, lockPath string) (func(), error) {
	abs, err := cleanAbsPath(lockPath)
	if err != nil {
		return nil, fmt.Errorf("resolve lock path %q: %w", lockPath, err)
	}
	if err := MkdirAllPath(filepath.Dir(abs), 0o750); err != nil {
		return nil, err
	}
	for {
		mkErr := os.Mkdir(abs, 0o700)
		if mkErr == nil {
			return func() { _ = RemovePath(abs) }, nil
		}
		if !errors.Is(mkErr, os.ErrExist) {
			return nil, fmt.Errorf("acquire lock %s: %w", abs, mkErr)
		}
		timer := time.NewTimer(lockPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("wait for lock %s: %w", abs, ctx.Err())
		case <-timer.C:
		}
	}
}
