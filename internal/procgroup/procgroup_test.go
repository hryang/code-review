//go:build unix

package procgroup

import (
	"bufio"
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestConfigureNilNoOp(_ *testing.T) {
	Configure(nil, 0)
}

func TestConfigureKillsChildAndGrandchildOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 30 & echo $!; wait")
	Configure(cmd, 0)
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("expected Setpgid=true, got %+v", cmd.SysProcAttr)
	}
	if cmd.WaitDelay != DefaultWaitDelay {
		t.Fatalf("WaitDelay = %s, want %s", cmd.WaitDelay, DefaultWaitDelay)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if startErr := cmd.Start(); startErr != nil {
		t.Fatalf("start command: %v", startErr)
	}

	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	if err != nil {
		cancel()
		_ = cmd.Wait()
		t.Fatalf("read grandchild pid: %v", err)
	}
	grandchildPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || grandchildPID <= 0 {
		cancel()
		_ = cmd.Wait()
		t.Fatalf("invalid grandchild pid %q: %v", line, err)
	}

	cancelStart := time.Now()
	cancel()

	waitErr := cmd.Wait()
	if waitErr == nil {
		t.Fatalf("expected non-nil error after cancellation")
	}
	if elapsed := time.Since(cancelStart); elapsed >= 2*time.Second {
		t.Fatalf("cmd.Wait() took %s, want < 2s", elapsed)
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		killErr := syscall.Kill(grandchildPID, 0)
		if errors.Is(killErr, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
			t.Fatalf("grandchild pid %d still alive after cancellation (err=%v)", grandchildPID, killErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
