//go:build windows

package procgroup

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestProcgroupHelperProcess(t *testing.T) {
	role := os.Getenv("GO_WANT_PROCGROUP_HELPER")
	if role == "" {
		return
	}
	if role == "child" {
		gc := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestProcgroupHelperProcess$") //nolint:gosec // self-execs current test binary with fixed test filter
		gc.Env = append(os.Environ(), "GO_WANT_PROCGROUP_HELPER=grandchild")
		if err := gc.Start(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "start grandchild: %v\n", err)
			os.Exit(2)
		}
		_, _ = fmt.Fprintf(os.Stdout, "%d\n", gc.Process.Pid)
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	if role == "grandchild" {
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
}

func TestConfigureKillsChildAndGrandchildOnCancelWindows(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProcgroupHelperProcess$") //nolint:gosec // self-execs current test binary with fixed test filter
	cmd.Env = append(os.Environ(), "GO_WANT_PROCGROUP_HELPER=child")
	Configure(cmd, 0)
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&syscall.CREATE_NEW_PROCESS_GROUP == 0 {
		t.Fatalf("expected CREATE_NEW_PROCESS_GROUP, got %+v", cmd.SysProcAttr)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if startErr := cmd.Start(); startErr != nil {
		t.Fatalf("start child helper: %v", startErr)
	}

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		cancel()
		_ = cmd.Wait()
		t.Fatalf("read grandchild pid: %v", err)
	}
	grandchildPID, err := strconv.ParseUint(strings.TrimSpace(line), 10, 32)
	if err != nil || grandchildPID == 0 {
		cancel()
		_ = cmd.Wait()
		t.Fatalf("invalid grandchild pid %q: %v", line, err)
	}
	gcPID := uint32(grandchildPID)

	cancelStart := time.Now()
	cancel()

	if waitErr := cmd.Wait(); waitErr == nil {
		t.Fatal("expected non-nil error after cancellation")
	}
	if elapsed := time.Since(cancelStart); elapsed >= 3*time.Second {
		t.Fatalf("cmd.Wait() took %s, want < 3s", elapsed)
	}

	deadline := time.Now().Add(1 * time.Second)
	for {
		h, openErr := syscall.OpenProcess(processQueryInformation, false, gcPID)
		if openErr != nil {
			break
		}
		var code uint32
		gcErr := syscall.GetExitCodeProcess(h, &code)
		_ = syscall.CloseHandle(h)
		if gcErr == nil && code != 259 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("grandchild pid %d still alive after cancellation", grandchildPID)
		}
		time.Sleep(15 * time.Millisecond)
	}
}
