// Package procgroup configures external subprocesses to run in isolated
// process groups so cancellation terminates the full child process tree.
package procgroup

import (
	"os/exec"
	"time"
)

// DefaultWaitDelay is the default grace period after killing a process group
// before Go closes lingering stdio pipes.
const DefaultWaitDelay = 3 * time.Second

// Configure places cmd in an isolated process group/tree, installs a Cancel
// handler that terminates the process and its descendants, and sets WaitDelay.
func Configure(cmd *exec.Cmd, waitDelay time.Duration) {
	if cmd == nil {
		return
	}
	if waitDelay <= 0 {
		waitDelay = DefaultWaitDelay
	}
	configurePlatform(cmd)
	cmd.WaitDelay = waitDelay
}

type procParent struct {
	PID       uint32
	ParentPID uint32
}

func collectDescendantPIDs(rootPID uint32, entries []procParent) []uint32 {
	if rootPID == 0 {
		return nil
	}
	children := make(map[uint32][]uint32, len(entries))
	for _, e := range entries {
		if e.PID == 0 || e.PID == rootPID || e.ParentPID == 0 {
			continue
		}
		children[e.ParentPID] = append(children[e.ParentPID], e.PID)
	}
	visited := map[uint32]bool{rootPID: true}
	queue := []uint32{rootPID}
	var descendants []uint32
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range children[cur] {
			if visited[child] {
				continue
			}
			visited[child] = true
			descendants = append(descendants, child)
			queue = append(queue, child)
		}
	}
	return descendants
}
