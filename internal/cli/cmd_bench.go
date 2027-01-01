package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/bench"
	"github.com/hryang/code-review/internal/protocol"
)

func runBench(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	if len(args) > 0 && args[0] == "suite" {
		return runBenchSuite(ctx, args[1:], stdout, stderr, deps)
	}
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoFlag := fs.String("repo", "", "target repository path (defaults to current working directory)")
	baseRef := fs.String("base", "", "explicit base git ref or commit SHA")
	tierFlag := fs.String("tier", "", "review tier: base or plus (defaults to session.default_tier)")
	instructionPath := fs.String("instruction", "", "optional Validation Bench instruction.md path")
	execVerify := fs.Bool("exec-verify", false, "enable Round 1 empirical verification probes (disabled by default in bench mode)")
	blind := fs.Bool("blind", true, "enable blind review snapshot sanitization")
	hermetic := fs.Bool("hermetic", true, "enable hermetic anti-leak sandbox")
	keepSnapshots := fs.Bool("keep-snapshots", false, "keep sanitized snapshots under CR_HOME for debugging")
	structuredTurns := fs.Int("structured-turns", 2, "max turns for zero-tool structured output calls (1 or 2; bench defaults to 2)")
	if err := fs.Parse(args); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "bench: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}
	tier := protocol.ReviewTier(strings.TrimSpace(*tierFlag))
	if tier != "" && !tier.Valid() {
		_, _ = fmt.Fprintf(stderr, "bench: invalid --tier %q (must be base or plus)\n", *tierFlag)
		return protocol.ExitRuntimeError
	}
	if *structuredTurns != 1 && *structuredTurns != 2 {
		_, _ = fmt.Fprintf(stderr, "bench: --structured-turns must be 1 or 2\n")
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
	d := bench.RuntimeDeps{}
	var crHome, homeDir, configPath string
	var noTelemetry bool
	var now func() time.Time
	var remoteTemplate string
	if deps != nil {
		crHome = deps.CRHome
		homeDir = deps.HomeDir
		configPath = deps.ConfigPath
		noTelemetry = deps.NoTelemetry
		if deps.Now != nil {
			now = deps.Now
		}
		d = bench.RuntimeDeps{
			Orchestrator:       deps.Orchestrator,
			VerificationRunner: deps.VerificationRunner,
			Runner:             deps.Runner,
			RunnerFactory:      deps.RunnerFactory,
			SandboxProbe:       deps.SandboxProbe,
			SandboxLauncher:    deps.SandboxLauncher,
			ProxyUpstreamDial:  deps.ProxyUpstreamDial,
		}
		remoteTemplate = deps.GitRemoteURLTemplate
	}
	out, err := bench.Run(ctx, &bench.Options{
		RepoRoot:             repoRoot,
		BaseRef:              *baseRef,
		Tier:                 tier,
		InstructionPath:      *instructionPath,
		ExecVerify:           *execVerify,
		CRHome:               crHome,
		HomeDir:              homeDir,
		ConfigPath:           configPath,
		NoTelemetry:          noTelemetry,
		Orchestrator:         d.Orchestrator,
		Stderr:               stderr,
		Now:                  now,
		Blind:                *blind,
		Hermetic:             *hermetic,
		KeepSnapshots:        *keepSnapshots,
		StructuredTurns:      *structuredTurns,
		Deps:                 d,
		GitRemoteURLTemplate: remoteTemplate,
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

//nolint:gocyclo // CLI flag parsing and validation sequence
func runBenchSuite(ctx context.Context, args []string, stdout, stderr io.Writer, deps *Dependencies) int {
	fs := flag.NewFlagSet("bench suite", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "", "directory containing validation-bench-v0.1.jsonl and ground-truth-v0.1.jsonl")
	preset := fs.String("preset", bench.PresetDistributed12, "preset: distributed-12, distributed-54, or all")
	tasksCSV := fs.String("tasks", "", "comma-separated task IDs")
	reposCSV := fs.String("repos", "", "comma-separated owner/repo values")
	maxFiles := fs.Int("max-files", 0, "maximum changed_files filter (0 disables)")
	limit := fs.Int("limit", 0, "maximum number of tasks (0 disables)")
	tierFlag := fs.String("tier", "", "review tier: base or plus (defaults to session.default_tier)")
	runnerFlag := fs.String("runner", "", "override primary review runner (claude|codex|...)")
	modelFlag := fs.String("model", "", "override primary review model (requires --runner)")
	concurrency := fs.Int("concurrency", 2, "concurrent PR reviews")
	hermetic := fs.Bool("hermetic", true, "enable hermetic anti-leak sandbox")
	blind := fs.Bool("blind", true, "enable blind review snapshot sanitization")
	execVerify := fs.Bool("exec-verify", false, "enable Round 1 empirical verification probes")
	graderCmd := fs.String("grader-cmd", "", "external grader command")
	graderRunner := fs.String("grader-runner", "claude", "built-in grader/judge runner")
	graderModel := fs.String("grader-model", "claude-sonnet-5-5", "built-in grader/judge model")
	judgePrecision := fs.Bool("judge-precision", false, "judge unmatched comments for precision")
	maxCost := fs.Float64("max-cost-usd", 5.0, "maximum accounted cost in USD (0 = unlimited, explicit)")
	reservePerPR := fs.Float64("reserve-per-pr-usd", 0, "override initial per-PR reserve")
	asJSON := fs.Bool("json", false, "output structured JSON report to stdout")
	outDir := fs.String("out", "", "directory for report.json and per-PR artifacts")
	keepSnapshots := fs.Bool("keep-snapshots", false, "keep sanitized snapshots under CR_HOME for debugging")
	structuredTurns := fs.Int("structured-turns", 2, "max turns for zero-tool structured output calls (1 or 2; bench defaults to 2)")
	if err := fs.Parse(args); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "bench suite: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}
	reserveSet, limitSet := false, false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "reserve-per-pr-usd":
			reserveSet = true
		case "limit":
			limitSet = true
		}
	})
	if limitSet && *limit < 1 {
		_, _ = fmt.Fprintf(stderr, "bench suite: --limit must be >= 1\n")
		return protocol.ExitRuntimeError
	}
	tier := protocol.ReviewTier(strings.TrimSpace(*tierFlag))
	if tier != "" && !tier.Valid() {
		_, _ = fmt.Fprintf(stderr, "bench suite: invalid --tier %q (must be base or plus)\n", *tierFlag)
		return protocol.ExitRuntimeError
	}
	if math.IsNaN(*maxCost) || math.IsInf(*maxCost, 0) || *maxCost < 0 {
		_, _ = fmt.Fprintf(stderr, "bench suite: --max-cost-usd must be finite and >= 0\n")
		return protocol.ExitRuntimeError
	}
	if reserveSet && (math.IsNaN(*reservePerPR) || math.IsInf(*reservePerPR, 0) || *reservePerPR <= 0) {
		_, _ = fmt.Fprintf(stderr, "bench suite: --reserve-per-pr-usd must be finite and > 0\n")
		return protocol.ExitRuntimeError
	}
	if *structuredTurns != 1 && *structuredTurns != 2 {
		_, _ = fmt.Fprintf(stderr, "bench suite: --structured-turns must be 1 or 2\n")
		return protocol.ExitRuntimeError
	}
	opts := &bench.SuiteOptions{
		DataDir: strings.TrimSpace(*dataDir), Preset: *preset, TasksCSV: *tasksCSV, ReposCSV: *reposCSV,
		MaxFiles: *maxFiles, Limit: *limit, Concurrency: *concurrency, Tier: tier,
		Runner: *runnerFlag, Model: *modelFlag, Blind: *blind, Hermetic: *hermetic, ExecVerify: *execVerify,
		GraderCmd: *graderCmd, GraderRunner: *graderRunner, GraderModel: *graderModel, JudgePrecision: *judgePrecision,
		StructuredTurns: *structuredTurns,
		MaxCostUSD:      *maxCost, ReservePerPRUSD: *reservePerPR, ReservePerPRSet: reserveSet,
		KeepSnapshots: *keepSnapshots, OutDir: strings.TrimSpace(*outDir), Stderr: stderr,
	}
	if deps != nil {
		opts.CRHome = deps.CRHome
		opts.HomeDir = deps.HomeDir
		opts.ConfigPath = deps.ConfigPath
		opts.NoTelemetry = deps.NoTelemetry
		opts.Now = deps.Now
		opts.GraderTimeout = deps.GraderTimeout
		opts.GitRemoteURLTemplate = deps.GitRemoteURLTemplate
		opts.Deps = bench.RuntimeDeps{
			Orchestrator: deps.Orchestrator, VerificationRunner: deps.VerificationRunner, Runner: deps.Runner, RunnerFactory: deps.RunnerFactory,
			SandboxProbe: deps.SandboxProbe, SandboxLauncher: deps.SandboxLauncher,
			ProxyUpstreamDial: deps.ProxyUpstreamDial,
		}
	}
	report, err := bench.RunSuite(ctx, opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "bench suite: %v\n", err)
		return protocol.ExitRuntimeError
	}
	if *asJSON {
		if err := writeJSON(stdout, &report); err != nil {
			_, _ = fmt.Fprintf(stderr, "bench suite: %v\n", err)
			return protocol.ExitRuntimeError
		}
	} else {
		_, _ = io.WriteString(stdout, bench.FormatSuiteText(&report))
	}
	if report.FailedPRs > 0 {
		return protocol.ExitRuntimeError
	}
	return protocol.ExitApproved
}
