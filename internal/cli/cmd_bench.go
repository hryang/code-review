package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/hryang/code-review/internal/bench"
	"github.com/hryang/code-review/internal/protocol"
)

func runBench(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoFlag := fs.String("repo", "", "target repository path (defaults to current working directory)")
	baseRef := fs.String("base", "", "explicit base git ref or commit SHA")
	tierFlag := fs.String("tier", "", "review tier: base (single heavy hunter) or plus (cross-family dual hunters)")
	instructionPath := fs.String("instruction", "", "optional Validation Bench instruction.md path")
	execVerify := fs.Bool("exec-verify", false, "enable Round 1 empirical verification probes (disabled by default in bench mode)")
	if err := fs.Parse(args); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "bench: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}
	tier := protocol.ReviewTier(strings.TrimSpace(*tierFlag))
	if !tier.Valid() {
		_, _ = fmt.Fprintf(stderr, "bench: invalid --tier %q (must be base or plus)\n", *tierFlag)
		return protocol.ExitRuntimeError
	}

	repoRoot := strings.TrimSpace(*repoFlag)
	var err error
	if repoRoot == "" {
		repoRoot, err = repoRootFromDeps(deps)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "bench: %v\n", err)
			return protocol.ExitRuntimeError
		}
	}

	orch := deps.Orchestrator
	if orch == nil {
		orch, err = defaultOrchestrator(repoRoot, deps, stderr)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "bench: %v\n", err)
			return protocol.ExitRuntimeError
		}
	}

	var crHome, homeDir, configPath string
	var noTelemetry bool
	if deps != nil {
		crHome = deps.CRHome
		homeDir = deps.HomeDir
		configPath = deps.ConfigPath
		noTelemetry = deps.NoTelemetry
	}

	out, err := bench.Run(ctx, &bench.Options{
		RepoRoot:        repoRoot,
		BaseRef:         *baseRef,
		Tier:            tier,
		InstructionPath: *instructionPath,
		ExecVerify:      *execVerify,
		CRHome:          crHome,
		HomeDir:         homeDir,
		ConfigPath:      configPath,
		NoTelemetry:     noTelemetry,
		Orchestrator:    orch,
		Stderr:          stderr,
		Now:             deps.Now,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "bench: %v\n", err)
		return protocol.ExitRuntimeError
	}

	if err := writeJSON(stdout, out); err != nil {
		_, _ = fmt.Fprintf(stderr, "bench: %v\n", err)
		return protocol.ExitRuntimeError
	}
	return protocol.ExitApproved
}
