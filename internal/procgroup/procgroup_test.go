package procgroup

import (
	"os/exec"
	"slices"
	"testing"
	"time"
)

func TestConfigureNilNoOp(_ *testing.T) {
	Configure(nil, 0)
}

func TestConfigureSetsCancelAndWaitDelay(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "sh")
	Configure(cmd, 0)
	if cmd.Cancel == nil {
		t.Fatal("expected non-nil Cancel handler")
	}
	if cmd.SysProcAttr == nil {
		t.Fatal("expected non-nil SysProcAttr")
	}
	if cmd.WaitDelay != DefaultWaitDelay {
		t.Fatalf("WaitDelay = %s, want %s", cmd.WaitDelay, DefaultWaitDelay)
	}

	custom := exec.CommandContext(t.Context(), "sh")
	Configure(custom, 750*time.Millisecond)
	if custom.WaitDelay != 750*time.Millisecond {
		t.Fatalf("WaitDelay = %s, want 750ms", custom.WaitDelay)
	}
}

func TestCollectDescendantPIDs(t *testing.T) {
	entries := []procParent{
		{PID: 1, ParentPID: 0},
		{PID: 10, ParentPID: 1},
		{PID: 99, ParentPID: 1},  // sibling of root
		{PID: 20, ParentPID: 10}, // child
		{PID: 21, ParentPID: 10}, // child
		{PID: 30, ParentPID: 20}, // grandchild
		{PID: 40, ParentPID: 30}, // great-grandchild
		{PID: 20, ParentPID: 40}, // cycle back to descendant
		{PID: 10, ParentPID: 30}, // cycle back to root
		{PID: 50, ParentPID: 99}, // sibling's child
		{PID: 0, ParentPID: 10},  // ignored zero pid
	}

	got := collectDescendantPIDs(10, entries)
	slices.Sort(got)
	want := []uint32{20, 21, 30, 40}
	if !slices.Equal(got, want) {
		t.Fatalf("collectDescendantPIDs(10) = %v, want %v", got, want)
	}
	if empty := collectDescendantPIDs(0, entries); len(empty) != 0 {
		t.Fatalf("collectDescendantPIDs(0) = %v, want empty", empty)
	}
}
