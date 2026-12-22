// Package procgroup configures external subprocesses to run in isolated
// process groups so cancellation terminates the full child process tree.
package procgroup

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// DefaultWaitDelay is the default grace period after killing a process group
// before Go closes lingering stdio pipes.
const DefaultWaitDelay = 3 * time.Second

// Configure places cmd in its own process group, installs a Cancel handler
// that sends SIGKILL to the entire process group (-pid), and sets WaitDelay.
func Configure(cmd *exec.Cmd, waitDelay time.Duration) {
	if cmd == nil {
		return
	}
	if waitDelay <= 0 {
		waitDelay = DefaultWaitDelay
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		proc := cmd.Process
		if proc == nil || proc.Pid <= 0 {
			return os.ErrProcessDone
		}
		if err := syscall.Kill(-proc.Pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	cmd.WaitDelay = waitDelay
}
