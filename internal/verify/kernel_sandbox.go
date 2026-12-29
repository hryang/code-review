package verify

import (
	"context"
	"os/exec"
	"runtime"
	"time"

	"github.com/hryang/code-review/internal/procgroup"
	"github.com/hryang/code-review/internal/runner"
)

const (
	kernelSandboxProbeTimeout = 2 * time.Second
	sandboxMechanismSeatbelt  = "seatbelt"
	sandboxMechanismBwrap     = "bwrap"
	injectedMechanism         = "injected"
	injectedUnavailableReason = "injected sandbox probe reported unavailable"
)

// SandboxProbeResult reports whether this process can start a nested OS kernel
// sandbox (macOS Seatbelt or Linux bwrap) required by ephemeral-worktree-exec.
type SandboxProbeResult struct {
	Available bool
	Mechanism string
	Reason    string
}

// SandboxProbe is a read-only probe function injectable from CLI/eval tests.
type SandboxProbe func() SandboxProbeResult

// ProbeNestedKernelSandbox performs a read-only probe of the host kernel
// sandbox mechanism used by ephemeral-worktree-exec verification runs.
func ProbeNestedKernelSandbox() SandboxProbeResult {
	switch runtime.GOOS {
	case "darwin":
		seatbelt := probeSeatbeltResult()
		if seatbelt.Available {
			return seatbelt
		}
		if bwrap := probeBwrapResult(); bwrap.Available {
			return bwrap
		}
		return seatbelt
	case "linux":
		bwrap := probeBwrapResult()
		if bwrap.Available {
			return bwrap
		}
		if seatbelt := probeSeatbeltResult(); seatbelt.Available {
			return seatbelt
		}
		return bwrap
	default:
		return SandboxProbeResult{
			Reason: "nested kernel sandbox requires macOS Seatbelt or Linux bwrap (unsupported OS " + runtime.GOOS + ")",
		}
	}
}

func probeSeatbeltResult() SandboxProbeResult {
	if !fileExists(seatbeltBinary) {
		return SandboxProbeResult{
			Mechanism: sandboxMechanismSeatbelt,
			Reason:    "seatbelt unavailable: " + seatbeltBinary + " not found",
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), kernelSandboxProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, seatbeltBinary, "-p", "(version 1)(allow default)", "/usr/bin/true")
	procgroup.Configure(cmd, replyCmdWaitDelay)
	if err := cmd.Run(); err != nil {
		return SandboxProbeResult{
			Mechanism: sandboxMechanismSeatbelt,
			Reason:    "seatbelt probe failed: " + runner.SanitizeErrorDetail(err.Error()),
		}
	}
	return SandboxProbeResult{
		Available: true,
		Mechanism: sandboxMechanismSeatbelt,
	}
}

func probeBwrapResult() SandboxProbeResult {
	bwrapPath, err := exec.LookPath("bwrap")
	if err != nil {
		return SandboxProbeResult{
			Mechanism: sandboxMechanismBwrap,
			Reason:    "bwrap unavailable: executable not found on PATH",
		}
	}
	trueBin := "/bin/true"
	if !fileExists(trueBin) {
		trueBin = "/usr/bin/true"
	}
	if !fileExists(trueBin) {
		return SandboxProbeResult{
			Mechanism: sandboxMechanismBwrap,
			Reason:    "bwrap probe failed: true binary not found",
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), kernelSandboxProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bwrapPath,
		"--ro-bind", "/", "/",
		"--dev", "/dev",
		"--proc", "/proc",
		"--unshare-net",
		"--",
		trueBin,
	)
	procgroup.Configure(cmd, replyCmdWaitDelay)
	if err := cmd.Run(); err != nil {
		return SandboxProbeResult{
			Mechanism: sandboxMechanismBwrap,
			Reason:    "bwrap probe failed: " + runner.SanitizeErrorDetail(err.Error()),
		}
	}
	return SandboxProbeResult{
		Available: true,
		Mechanism: sandboxMechanismBwrap,
	}
}

// NormalizeSandboxProbe adapts the supported injected probe signatures into a
// SandboxProbe. Supported values: nil, SandboxProbe, func() SandboxProbeResult,
// func() bool, func() (bool, string), and func() error.
func NormalizeSandboxProbe(raw any) SandboxProbe {
	switch probe := raw.(type) {
	case nil:
		return nil
	case SandboxProbe:
		return probe
	case func() SandboxProbeResult:
		return probe
	case func() bool:
		return func() SandboxProbeResult {
			if probe() {
				return SandboxProbeResult{Available: true, Mechanism: injectedMechanism}
			}
			return SandboxProbeResult{Reason: injectedUnavailableReason}
		}
	case func() (bool, string):
		return func() SandboxProbeResult {
			available, reason := probe()
			if available {
				return SandboxProbeResult{Available: true, Mechanism: injectedMechanism}
			}
			if reason == "" {
				reason = injectedUnavailableReason
			}
			return SandboxProbeResult{Reason: reason}
		}
	case func() (bool, string, string):
		return func() SandboxProbeResult {
			available, mechanism, reason := probe()
			if available {
				return SandboxProbeResult{Available: true, Mechanism: mechanism}
			}
			if reason == "" {
				reason = injectedUnavailableReason
			}
			return SandboxProbeResult{Mechanism: mechanism, Reason: reason}
		}
	case func() error:
		return func() SandboxProbeResult {
			if err := probe(); err != nil {
				return SandboxProbeResult{Reason: runner.SanitizeErrorDetail(err.Error())}
			}
			return SandboxProbeResult{Available: true, Mechanism: injectedMechanism}
		}
	default:
		return nil
	}
}

// ResolveSandboxProbe normalizes raw into a SandboxProbe, falling back to
// ProbeNestedKernelSandbox when raw is nil or unrecognized.
func ResolveSandboxProbe(raw any) SandboxProbe {
	if normalized := NormalizeSandboxProbe(raw); normalized != nil {
		return normalized
	}
	return ProbeNestedKernelSandbox
}

// RunSandboxProbe resolves raw (or the default probe) and executes it.
func RunSandboxProbe(raw any) SandboxProbeResult {
	return ResolveSandboxProbe(raw)()
}
