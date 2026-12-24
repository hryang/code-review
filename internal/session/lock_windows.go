//go:build windows

package session

import (
	"errors"
	"fmt"
	"math"
	"os"
	"syscall"
	"unsafe"
)

const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
	errLockViolation        = syscall.Errno(33)
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

func lockExclusiveNB(f *os.File) error {
	fd := f.Fd()
	if fd > uintptr(math.MaxInt) {
		return errors.New("lock file handle overflow")
	}
	var overlapped syscall.Overlapped
	r1, _, callErr := procLockFileEx.Call(
		fd,
		lockfileExclusiveLock|lockfileFailImmediately,
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&overlapped)),
	)
	if r1 != 0 {
		return nil
	}
	if errors.Is(callErr, errLockViolation) {
		return ErrLocked
	}
	if errors.Is(callErr, syscall.Errno(0)) {
		callErr = syscall.EINVAL
	}
	return fmt.Errorf("LockFileEx: %w", callErr)
}

func unlockFile(f *os.File) error {
	fd := f.Fd()
	if fd > uintptr(math.MaxInt) {
		return nil
	}
	var overlapped syscall.Overlapped
	r1, _, callErr := procUnlockFileEx.Call(
		fd,
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&overlapped)),
	)
	if r1 != 0 {
		return nil
	}
	if errors.Is(callErr, syscall.Errno(0)) {
		callErr = syscall.EINVAL
	}
	return fmt.Errorf("UnlockFileEx: %w", callErr)
}
