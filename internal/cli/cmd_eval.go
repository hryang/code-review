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
)

func runEval(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	dirFlag := fs.String("dir", "", "directory containing YAML eval cases (defaults to <repo>/testdata/eval)")
	subsetFlag := fs.String("subset", "", "filter subset (positive|negative|adversarial|ablation|learn|architecture)")
	caseFlag := fs.String("case", "", "filter single case ID")
	runnerName := fs.String("runner", "agy", "runner binary name when no EvalRunnerFactory is injected (agy|codex|qoder|claude; accepts qodercli alias)")
	baselinePath := fs.String("baseline", "", "optional baseline JSON report path for parity comparison")
	minRecall := fs.Float64("min-recall", -1, "override minimum recall threshold in [0, 1]")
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

	thresholds := eval.DefaultThresholds()
	if *minRecall >= 0 {
		if *minRecall > 1 {
			_, _ = fmt.Fprintf(stderr, "eval: invalid --min-recall %v (must be in [0, 1])\n", *minRecall)
			return protocol.ExitRuntimeError
		}
		thresholds.MinRecall = *minRecall
	}

	allCases, err := eval.LoadCases(evalDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "eval: %v\n", err)
		return protocol.ExitRuntimeError
	}
	cases := filterEvalCases(allCases, subsetFilter, strings.TrimSpace(*caseFlag))
	if len(cases) == 0 {
		_, _ = fmt.Fprintf(stderr, "eval: no eval cases matched filters (subset=%q case=%q)\n", subsetFilter, *caseFlag)
		return protocol.ExitRuntimeError
	}

	var cfg *config.Config
	if !hasInjectedEvalRunner(deps) {
		loaded, loadErr := loadEvalConfig(deps)
		if loadErr != nil {
			_, _ = fmt.Fprintf(stderr, "eval: %v\n", loadErr)
			return protocol.ExitRuntimeError
		}
		cfg = &loaded
	}
	factory, err := resolveEvalRunnerFactory(deps, cfg, strings.TrimSpace(*runnerName))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "eval: %v\n", err)
		return protocol.ExitRuntimeError
	}

	var baselineReport *eval.SuiteReport
	if bp := strings.TrimSpace(*baselinePath); bp != "" {
		loaded, loadErr := loadEvalBaselineReport(bp)
		if loadErr != nil {
			_, _ = fmt.Fprintf(stderr, "eval: %v\n", loadErr)
			return protocol.ExitRuntimeError
		}
		baselineReport = &loaded
	}

	results := make([]eval.CaseResult, 0, len(cases))
	for i := range cases {
		results = append(results, eval.RunCase(ctx, &cases[i], factory))
	}

	var cmp *eval.BaselineComparison
	if baselineReport != nil {
		label := filepath.Base(strings.TrimSpace(*baselinePath))
		c := eval.CompareBaseline(label, cases, results, baselineReport.Results)
		cmp = &c
	}

	report := eval.ScoreSuite(results, cmp, thresholds)
	if *asJSON {
		if writeErr := writeJSON(stdout, &report); writeErr != nil {
			_, _ = fmt.Fprintf(stderr, "eval: %v\n", writeErr)
			return protocol.ExitRuntimeError
		}
	} else {
		_, _ = io.WriteString(stdout, eval.FormatMarkdownReport(&report))
	}

	if report.Passed {
		return protocol.ExitApproved
	}
	return protocol.ExitChangesRequested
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

func filterEvalCases(cases []eval.Case, subset eval.Subset, caseID string) []eval.Case {
	out := make([]eval.Case, 0, len(cases))
	for i := range cases {
		c := &cases[i]
		if subset != "" && c.Subset != subset {
			continue
		}
		if caseID != "" && c.ID != caseID {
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
  cr eval [--dir <path>] [--subset <positive|negative|adversarial|ablation|learn|architecture>] [--case <id>] [--runner <agy|codex|qoder|claude>] [--baseline <report.json>] [--min-recall <float>] [--json]

Runs golden evaluation cases and prints the report strictly to stdout (never writes inside the repo).
Exit codes: 0 passed, 10 gate failure, 1 runtime or argument error.
`)
}
