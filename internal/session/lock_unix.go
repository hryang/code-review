//go:build unix

package session

import (
	"errors"
	"math"
	"os"
	"syscall"
)

func lockExclusiveNB(f *os.File) error {
	fd := f.Fd()
	if fd > math.MaxInt {
		return errors.New("lock file descriptor overflow")
	}
	if err := syscall.Flock(int(fd), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return ErrLocked
		}
		return err
	}
	return nil
}

func unlockFile(f *os.File) error {
	fd := f.Fd()
	if fd > math.MaxInt {
		return nil
	}
	return syscall.Flock(int(fd), syscall.LOCK_UN)
}
