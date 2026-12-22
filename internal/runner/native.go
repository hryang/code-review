package runner

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/protocol"
)

// NativeCmdRequest describes a single native read-only review command invocation.
type NativeCmdRequest struct {
	Command []string
	WorkDir string
	Stdin   string
	Env     []string
	Timeout time.Duration
}

// NativeCmdResult captures stdout, stderr, and elapsed duration from a native command.
type NativeCmdResult struct {
	Stdout   string
	Stderr   string
	Duration time.Duration
}

// NativeCmdRunner runs configured read-only native review commands
// (for example, ["codex", "review"]) inside an isolated process group.
type NativeCmdRunner struct {
	Command []string
}

// NewNativeCmdRunner constructs a NativeCmdRunner bound to command.
func NewNativeCmdRunner(command []string) *NativeCmdRunner {
	copied := make([]string, len(command))
	copy(copied, command)
	return &NativeCmdRunner{Command: copied}
}

// Run satisfies protocol.Runner using the runner's configured Command slice.
func (r *NativeCmdRunner) Run(ctx context.Context, req protocol.RunRequest) (protocol.RunResult, error) { //nolint:gocritic // satisfies protocol.Runner interface signature
	execRes, err := r.Exec(ctx, &NativeCmdRequest{
		Command: r.Command,
		WorkDir: req.WorkDir,
		Stdin:   req.Prompt,
		Timeout: req.Timeout,
	})
	res := protocol.RunResult{
		Output:   execRes.Stdout,
		Duration: execRes.Duration,
	}
	if err != nil {
		return res, err
	}
	return res, nil
}

// Exec runs req.Command in an isolated process group with optional stdin and timeout.
func (*NativeCmdRunner) Exec(ctx context.Context, req *NativeCmdRequest) (NativeCmdResult, error) {
	if req == nil || len(req.Command) == 0 || strings.TrimSpace(req.Command[0]) == "" {
		return NativeCmdResult{}, fmt.Errorf("%w: empty native command", ErrRunnerUnavailable)
	}

	out, err := execCommand(ctx, &execSpec{
		Binary:  req.Command[0],
		Args:    req.Command[1:],
		Dir:     req.WorkDir,
		Stdin:   req.Stdin,
		Env:     req.Env,
		Timeout: req.Timeout,
	})
	res := NativeCmdResult{
		Stdout:   string(out.Stdout),
		Stderr:   string(out.Stderr),
		Duration: out.Duration,
	}
	if err != nil {
		return res, fmt.Errorf("native command %q: %w", req.Command[0], err)
	}
	return res, nil
}
