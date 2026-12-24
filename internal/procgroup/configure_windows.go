//go:build windows

package procgroup

import (
	"errors"
	"math"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

const processQueryInformation = 0x0400

func configurePlatform(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
	cmd.Cancel = func() error {
		return terminateProcessTree(cmd.Process)
	}
}

func terminateProcessTree(proc *os.Process) error {
	if proc == nil || proc.Pid <= 0 || uint64(proc.Pid) > math.MaxUint32 {
		return os.ErrProcessDone
	}
	rootPID := uint32(proc.Pid)

	rootHandle, hasQuery := openProcessForKill(rootPID)
	if rootHandle == 0 {
		if err := proc.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
		return os.ErrProcessDone
	}
	defer func() { _ = syscall.CloseHandle(rootHandle) }()

	var rootCreated syscall.Filetime
	var hasRootTime bool
	if hasQuery {
		var exitTime, kernelTime, userTime syscall.Filetime
		if err := syscall.GetProcessTimes(rootHandle, &rootCreated, &exitTime, &kernelTime, &userTime); err == nil {
			hasRootTime = true
		}
	}

	preHandles := pinDescendantHandles(rootPID, rootCreated, hasRootTime)
	rootErr := syscall.TerminateProcess(rootHandle, 1)
	terminateAndCloseHandles(preHandles)

	postHandles := pinDescendantHandles(rootPID, rootCreated, hasRootTime)
	terminateAndCloseHandles(postHandles)

	if rootErr != nil {
		var exitCode uint32
		if err := syscall.GetExitCodeProcess(rootHandle, &exitCode); err == nil && exitCode != 259 {
			return os.ErrProcessDone
		}
		return rootErr
	}
	return nil
}

func openProcessForKill(pid uint32) (handle syscall.Handle, hasQuery bool) {
	h, err := syscall.OpenProcess(syscall.PROCESS_TERMINATE|processQueryInformation, false, pid)
	if err == nil {
		return h, true
	}
	h, err = syscall.OpenProcess(syscall.PROCESS_TERMINATE, false, pid)
	if err == nil {
		return h, false
	}
	return 0, false
}

func pinDescendantHandles(rootPID uint32, rootCreated syscall.Filetime, hasRootTime bool) []syscall.Handle {
	entries, err := snapshotProcessParents()
	if err != nil {
		return nil
	}
	pids := collectDescendantPIDs(rootPID, entries)
	handles := make([]syscall.Handle, 0, len(pids))
	for _, pid := range pids {
		h, hasQuery := openProcessForKill(pid)
		if h == 0 {
			continue
		}
		if hasRootTime && hasQuery {
			var childCreated, exitTime, kernelTime, userTime syscall.Filetime
			if tErr := syscall.GetProcessTimes(h, &childCreated, &exitTime, &kernelTime, &userTime); tErr == nil {
				if compareFiletime(childCreated, rootCreated) < 0 {
					_ = syscall.CloseHandle(h)
					continue
				}
			}
		}
		handles = append(handles, h)
	}
	return handles
}

func terminateAndCloseHandles(handles []syscall.Handle) {
	for _, h := range handles {
		_ = syscall.TerminateProcess(h, 1)
		_ = syscall.CloseHandle(h)
	}
}

func snapshotProcessParents() ([]procParent, error) {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = syscall.CloseHandle(snap) }()

	var entry syscall.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := syscall.Process32First(snap, &entry); err != nil {
		return nil, err
	}

	var out []procParent
	for {
		out = append(out, procParent{PID: entry.ProcessID, ParentPID: entry.ParentProcessID})
		if err := syscall.Process32Next(snap, &entry); err != nil {
			break
		}
	}
	return out, nil
}

func compareFiletime(a, b syscall.Filetime) int {
	if a.HighDateTime != b.HighDateTime {
		if a.HighDateTime < b.HighDateTime {
			return -1
		}
		return 1
	}
	if a.LowDateTime != b.LowDateTime {
		if a.LowDateTime < b.LowDateTime {
			return -1
		}
		return 1
	}
	return 0
}
