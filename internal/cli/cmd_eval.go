package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/eval"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/verify"
)

const evalSandboxReasonCode = "nested_kernel_sandbox_unavailable"

const evalCommandName = "eval"

//nolint:gocyclo // CLI flag parsing, filter parsing, setup, run, and exit-code mapping are explicit
func runEval(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	fs := flag.NewFlagSet(evalCommandName, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	dirFlag := fs.String("dir", "", "directory containing YAML eval cases (defaults to <repo>/testdata/eval)")
	subsetFlag := fs.String("subset", "", "filter subset (positive|negative|adversarial|ablation|learn|architecture)")
	caseFlag := fs.String("case", "", "filter case ID(s); comma-separated for multiple")
	runnerName := fs.String("runner", "agy", "runner binary name when no EvalRunnerFactory is injected (agy|codex|qoder|claude; accepts qodercli alias)")
	baselinePath := fs.String("baseline", "", "optional baseline JSON report path for parity comparison")
	minRecall := fs.Float64("min-recall", -1, "override minimum recall threshold in [0, 1]")
	allowKnownFailures := fs.String("allow-known-failures", "", "comma-separated exact known boundary case IDs allowed to fail acceptance gates")
	asJSON := fs.Bool("json", false, "output structured JSON SuiteReport to stdout")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printEvalHelp(stdout)
			return protocol.ExitApproved
		}
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "eval: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	evalDir, err := resolveEvalDir(*dirFlag, deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "eval: %v\n", err)
		return protocol.ExitRuntimeError
	}

	subsetFilter, err := parseSubsetFilter(*subsetFlag)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "eval: %v\n", err)
		return protocol.ExitRuntimeError
	}

	thresholds, err := parseEvalThresholds(*minRecall)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "eval: %v\n", err)
		return protocol.ExitRuntimeError
	}

	allCases, err := eval.LoadCases(evalDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "eval: %v\n", err)
		return protocol.ExitRuntimeError
	}
	caseIDs, unknownCases := parseCaseFilter(*caseFlag, allCases)
	if len(unknownCases) > 0 {
		_, _ = fmt.Fprintf(stderr, "eval: unknown --case ID(s): %s\n", strings.Join(unknownCases, ", "))
		return protocol.ExitRuntimeError
	}
	if strings.TrimSpace(*caseFlag) != "" && len(caseIDs) == 0 {
		_, _ = fmt.Fprintf(stderr, "eval: no eval cases matched filters (subset=%q case=%q)\n", subsetFilter, *caseFlag)
		return protocol.ExitRuntimeError
	}
	cases := filterEvalCases(allCases, subsetFilter, caseIDs)
	if len(cases) == 0 {
		_, _ = fmt.Fprintf(stderr, "eval: no eval cases matched filters (subset=%q case=%q)\n", subsetFilter, *caseFlag)
		return protocol.ExitRuntimeError
	}
	allowedKnownFailures, err := parseAllowedKnownFailures(*allowKnownFailures, cases)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "eval: %v\n", err)
		return protocol.ExitRuntimeError
	}

	setup, ok := prepareEvalRunSetup(stderr, cases, deps, strings.TrimSpace(*runnerName), *baselinePath)
	if !ok {
		return protocol.ExitRuntimeError
	}
	factory := setup.factory
	baselineReport := setup.baselineReport

	results := make([]eval.CaseResult, 0, len(cases))
	preflightResult := setup.sandboxResult
	runOpts := eval.RunOptions{
		BaseConfig:   setup.cfg,
		SandboxProbe: func() verify.SandboxProbeResult { return preflightResult },
	}
	if deps != nil {
		runOpts.VerificationRunner = deps.VerificationRunner
	}
	for i := range cases {
		results = append(results, eval.RunCaseWithOptions(ctx, &cases[i], factory, runOpts))
	}

	var cmp *eval.BaselineComparison
	if baselineReport != nil {
		label := filepath.Base(strings.TrimSpace(*baselinePath))
		c := eval.CompareBaseline(label, cases, results, baselineReport.Results)
		cmp = &c
	}

	report := eval.ScoreSuite(results, cmp, thresholds, allowedKnownFailures)
	if *asJSON {
		if writeErr := writeJSON(stdout, &report); writeErr != nil {
			_, _ = fmt.Fprintf(stderr, "eval: %v\n", writeErr)
			return protocol.ExitRuntimeError
		}
	} else {
		_, _ = io.WriteString(stdout, eval.FormatMarkdownReport(&report))
	}

	if len(allowedKnownFailures) > 0 {
		if report.AcceptancePassed {
			return protocol.ExitApproved
		}
		return protocol.ExitChangesRequested
	}
	if report.Passed {
		return protocol.ExitApproved
	}
	return protocol.ExitChangesRequested
}

func parseAllowedKnownFailures(raw string, cases []eval.Case) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	known := make(map[string]bool, len(cases))
	for i := range cases {
		known[cases[i].ID] = true
	}
	seen := make(map[string]bool)
	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		id := strings.TrimSpace(part)
		if id == "" {
			return nil, fmt.Errorf("invalid --allow-known-failures list %q: empty case ID", raw)
		}
		if seen[id] {
			return nil, fmt.Errorf("invalid --allow-known-failures list: duplicate case ID %q", id)
		}
		if !known[id] {
			return nil, fmt.Errorf("invalid --allow-known-failures list: unknown case ID %q", id)
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

type evalRunSetup struct {
	sandboxResult  verify.SandboxProbeResult
	factory        eval.RunnerFactory
	baselineReport *eval.SuiteReport
	cfg            *config.Config
}

func prepareEvalRunSetup(
	stderr io.Writer,
	cases []eval.Case,
	deps *Dependencies,
	runnerName, baselinePath string,
) (evalRunSetup, bool) {
	sandboxResult, ok := preflightEvalSandbox(stderr, cases, deps)
	if !ok {
		return evalRunSetup{}, false
	}

	var cfg *config.Config
	if !hasInjectedEvalRunner(deps) {
		loaded, loadErr := loadEvalConfig(deps)
		if loadErr != nil {
			_, _ = fmt.Fprintf(stderr, "eval: %v\n", loadErr)
			return evalRunSetup{}, false
		}
		cfg = &loaded
	}
	factory, err := resolveEvalRunnerFactory(deps, cfg, runnerName)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "eval: %v\n", err)
		return evalRunSetup{}, false
	}

	baselineReport, _, err := loadOptionalEvalBaseline(baselinePath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "eval: %v\n", err)
		return evalRunSetup{}, false
	}
	return evalRunSetup{sandboxResult: sandboxResult, factory: factory, baselineReport: baselineReport, cfg: cfg}, true
}

func resolveEvalDir(explicit string, deps *Dependencies) (string, error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return filepath.Clean(trimmed), nil
	}
	repoRoot, err := repoRootFromDeps(deps)
	if err != nil {
		return "", fmt.Errorf("resolve repo root: %w; pass --dir <path>", err)
	}
	candidate := filepath.Join(repoRoot, "testdata", "eval")
	info, statErr := os.Stat(candidate)
	if statErr != nil || !info.IsDir() {
		return "", fmt.Errorf("default eval dir %s not found; pass --dir <path>", candidate)
	}
	return candidate, nil
}

func parseSubsetFilter(raw string) (eval.Subset, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	s := eval.Subset(trimmed)
	if !s.Valid() {
		return "", fmt.Errorf("invalid --subset %q (expected positive, negative, adversarial, ablation, learn, or architecture)", trimmed)
	}
	return s, nil
}

func parseEvalThresholds(minRecall float64) (eval.Thresholds, error) {
	thresholds := eval.DefaultThresholds()
	if minRecall >= 0 {
		if minRecall > 1 {
			return eval.Thresholds{}, fmt.Errorf("invalid --min-recall %v (must be in [0, 1])", minRecall)
		}
		thresholds.MinRecall = minRecall
	}
	return thresholds, nil
}

func parseCaseFilter(raw string, all []eval.Case) (ids, unknown []string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	known := make(map[string]bool, len(all))
	for i := range all {
		known[all[i].ID] = true
	}
	seen := make(map[string]bool)
	unknownSeen := make(map[string]bool)
	for part := range strings.SplitSeq(trimmed, ",") {
		id := strings.TrimSpace(part)
		if id == "" || seen[id] {
			continue
		}
		if !known[id] {
			if !unknownSeen[id] {
				unknown = append(unknown, id)
				unknownSeen[id] = true
			}
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, unknown
}

func filterEvalCases(cases []eval.Case, subset eval.Subset, caseIDs []string) []eval.Case {
	out := make([]eval.Case, 0, len(cases))
	wanted := make(map[string]bool, len(caseIDs))
	for _, id := range caseIDs {
		wanted[id] = true
	}
	for i := range cases {
		c := &cases[i]
		if subset != "" && c.Subset != subset {
			continue
		}
		if len(wanted) > 0 && !wanted[c.ID] {
			continue
		}
		out = append(out, *c)
	}
	return out
}

func hasInjectedEvalRunner(deps *Dependencies) bool {
	return deps != nil && (deps.EvalRunnerFactory != nil || deps.Runner != nil)
}

func loadEvalConfig(deps *Dependencies) (config.Config, error) {
	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		return config.Config{}, err
	}
	configPath := ""
	if deps != nil {
		configPath = deps.ConfigPath
	}
	return config.Load(config.LoadOptions{CRHome: crHome, ConfigPath: configPath})
}

func resolveEvalRunnerFactory(deps *Dependencies, cfg *config.Config, runnerName string) (eval.RunnerFactory, error) {
	if deps != nil && deps.EvalRunnerFactory != nil {
		return deps.EvalRunnerFactory, nil
	}
	if deps != nil && deps.Runner != nil {
		injected := deps.Runner
		return func(_ *eval.Case, _ string) protocol.Runner {
			return injected
		}, nil
	}
	canonical := config.CanonicalRunnerName(runnerName)
	opts := runner.ClaudeOptions{MaxConcurrency: runner.DefaultClaudeMaxConcurrency}
	if cfg != nil {
		opts = cfg.Runners.Claude.ClaudeOptions()
	}
	r, err := runner.NewFactory(opts)(canonical)
	if err != nil {
		return nil, fmt.Errorf("init eval runner %q: %w", runnerName, err)
	}
	if canonical != config.DefaultRunner {
		r = &evalDefaultModelClearer{inner: r}
	}
	return func(_ *eval.Case, _ string) protocol.Runner {
		return r
	}, nil
}

type evalDefaultModelClearer struct {
	inner protocol.Runner
}

//nolint:gocritic // matches protocol.Runner interface signature
func (e *evalDefaultModelClearer) Run(ctx context.Context, req protocol.RunRequest) (protocol.RunResult, error) {
	switch req.Model {
	case config.DefaultLeadModel, config.DefaultLensModel, config.DefaultArchitectureModel:
		req.Model = ""
	}
	return e.inner.Run(ctx, req)
}

func loadOptionalEvalBaseline(rawPath string) (*eval.SuiteReport, bool, error) {
	bp := strings.TrimSpace(rawPath)
	if bp == "" {
		return nil, false, nil
	}
	loaded, err := loadEvalBaselineReport(bp)
	if err != nil {
		return nil, false, err
	}
	return &loaded, true, nil
}

func loadEvalBaselineReport(filePath string) (eval.SuiteReport, error) {
	cleanPath := filepath.Clean(filePath)
	raw, err := os.ReadFile(cleanPath)
	if err != nil {
		return eval.SuiteReport{}, fmt.Errorf("read baseline %q: %w", filePath, err)
	}
	var rep eval.SuiteReport
	if err = json.Unmarshal(raw, &rep); err != nil {
		return eval.SuiteReport{}, fmt.Errorf("parse baseline %q: %w", filePath, err)
	}
	return rep, nil
}

func printEvalHelp(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Usage:
  cr eval [--dir <path>] [--subset <positive|negative|adversarial|ablation|learn|architecture>] [--case <id|id,id,...>] [--runner <agy|codex|qoder|claude>] [--baseline <report.json>] [--min-recall <float>] [--allow-known-failures <id,id,...>] [--json]

Runs golden evaluation cases and prints the report strictly to stdout (never writes inside the repo).
Without --allow-known-failures strict SuiteReport.Passed controls exit codes; with a non-empty comma-separated exact case ID allowlist, acceptance_passed controls 0/10 exit codes.
Exit codes: 0 passed, 10 gate failure, 1 runtime or argument error.
`)
}

func preflightEvalSandbox(stderr io.Writer, cases []eval.Case, deps *Dependencies) (sandboxResult verify.SandboxProbeResult, ok bool) {
	var sandboxProbe any
	if deps != nil {
		sandboxProbe = deps.SandboxProbe
	}
	sandbox, requiredIDs, _ := eval.PreflightSandbox(cases, sandboxProbe)
	if len(requiredIDs) > 0 && !sandbox.Available {
		reason := strings.TrimSpace(sandbox.Reason)
		if reason == "" {
			reason = "nested Seatbelt/bwrap probe failed"
		}
		_, _ = fmt.Fprintf(stderr,
			"eval: %s: selected case(s) require nested kernel sandbox (Seatbelt/bwrap) but it is unavailable (%s): %s; run cr eval from a native terminal outside a restricted sandbox/container\n",
			evalSandboxReasonCode, reason, strings.Join(requiredIDs, ", "))
		return sandbox, false
	}
	if len(requiredIDs) == 0 && !sandbox.Available {
		if warnErr := writeEvalSandboxWarning(stderr, sandbox); warnErr != nil {
			_, _ = fmt.Fprintf(stderr, "eval: failed to encode sandbox warning: %v\n", warnErr)
		}
	}
	return sandbox, true
}

type evalSandboxWarning struct {
	Level     string `json:"level"`
	Code      string `json:"code"`
	Component string `json:"component"`
	Mechanism string `json:"mechanism,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Message   string `json:"message"`
	Hint      string `json:"hint"`
}

func writeEvalSandboxWarning(w io.Writer, result verify.SandboxProbeResult) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(evalSandboxWarning{
		Level:     "warning",
		Code:      evalSandboxReasonCode,
		Component: evalCommandName,
		Mechanism: result.Mechanism,
		Reason:    result.Reason,
		Message:   "nested kernel sandbox (Seatbelt/bwrap) unavailable; selected eval cases are single-round non-empirical, continuing; run from a native terminal for empirical cases",
		Hint:      "run cr eval from a native terminal outside a restricted sandbox/container for empirical verification cases",
	})
}
