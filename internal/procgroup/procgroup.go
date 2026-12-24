// Package procgroup configures external subprocesses to run in isolated
// process groups so cancellation terminates the full child process tree.
package procgroup

import "time"

// DefaultWaitDelay is the default grace period after killing a process group
// before Go closes lingering stdio pipes.
const DefaultWaitDelay = 3 * time.Second
