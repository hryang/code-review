package bench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/verify"
)

// SuiteOptions configures cr bench suite.
type SuiteOptions struct {
	DataDir              string
	Preset               string
	TasksCSV             string
	ReposCSV             string
	MaxFiles             int
	Limit                int
	Concurrency          int
	Tier                 protocol.ReviewTier
	Runner               string
	Model                string
	Blind                bool
	Hermetic             bool
	ExecVerify           bool
	GraderCmd            string
	GraderRunner         string
	GraderModel          string
	JudgePrecision       bool
	StructuredTurns      int
	MaxCostUSD           float64
	ReservePerPRUSD      float64
	ReservePerPRSet      bool
	CRHome               string
	HomeDir              string
	ConfigPath           string
	NoTelemetry          bool
	KeepSnapshots        bool
	OutDir               string
	Stderr               io.Writer
	Now                  func() time.Time
	Deps                 RuntimeDeps
	GitRemoteURLTemplate string
	GraderTimeout        time.Duration
}

type reserveBudgets struct {
	initial          float64
	heavyCallBudget  float64
	graderCallBudget float64
}

type prOutcome struct {
	idx              int
	result           Result
	grade            GradeOutcome
	comments         []Comment
	allUsageMissing  bool
	missingChargeUSD float64
	reviewCostKnown  bool
	graderCostKnown  bool
	accuracy         protocol.CostAccuracy
}

func finitePositive(v float64) bool    { return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 }
func finiteNonNegative(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 }

func callBudgetForRates(rates pricing.Rates, inputTokens, outputTokens float64) float64 {
	return inputTokens*rates.InputPer1M/1e6 + outputTokens*rates.OutputPer1M/1e6
}

func graderCallBudgetFor(graderRunner, graderModel string, turns int) float64 {
	quote := pricing.Resolve(graderRunner, graderModel, pricing.TierLight, nil)
	factor := float64(normalizedGraderTurns(turns))
	return callBudgetForRates(quote.Rates, 20000*factor, 2000*factor)
}

func projectedHeavyUnits(changedFiles int) int {
	if changedFiles <= 0 {
		return 1
	}
	return max(1, (changedFiles+7)/8)
}

func adaptiveHeavyTurnsForReserve(changedFiles int) int {
	if changedFiles < 0 {
		changedFiles = 0
	}
	return min(10, max(5, 4+changedFiles))
}

func adaptiveTurnFactor(adaptiveMaxTurns int) float64 {
	if adaptiveMaxTurns <= 0 {
		adaptiveMaxTurns = 6
	}
	factor := float64((adaptiveMaxTurns + 5) / 6)
	if factor < 1 {
		return 1
	}
	return factor
}

func computeTaskReserves(cfg *config.Config, tier protocol.ReviewTier, execVerify, builtinGrader, judge bool, graderRunner, graderModel string, structuredTurns int, tasks []Task, overridden bool, overrideReserve float64) (base reserveBudgets, reserves []float64) {
	base = computeReserveBudgets(cfg, tier, execVerify, builtinGrader, judge, graderRunner, graderModel, structuredTurns, 0)
	reserves = make([]float64, len(tasks))
	for i := range tasks {
		if overridden {
			reserves[i] = overrideReserve
			continue
		}
		reserves[i] = computeReserveBudgets(cfg, tier, execVerify, builtinGrader, judge, graderRunner, graderModel, structuredTurns, tasks[i].ChangedFiles).initial
	}
	return base, reserves
}

func routedReserveConfig(cfg *config.Config) *config.Config {
	if cfg == nil {
		return nil
	}
	copied := *cfg
	copied.Lenses = maps.Clone(cfg.Lenses)
	copied.ApplyModelRouting()
	return &copied
}

func verificationReserveQuote(cfg *config.Config, fallback pricing.Quote) (pricing.Quote, bool) {
	lensCfg, ok := cfg.Lenses["verification"]
	if !ok || !lensCfg.Enabled {
		return pricing.Quote{}, false
	}
	tier := config.LensTier("verification", lensCfg.Tier)
	runnerName := strings.TrimSpace(lensCfg.Runner)
	model := strings.TrimSpace(lensCfg.Model)
	if model == "" {
		return fallback, true
	}
	var override *pricing.Rates
	if tier == pricing.TierHeavy {
		override = cfg.Models.Heavy.Pricing
		if runnerName == "" {
			runnerName = cfg.Models.Heavy.Runner
		}
	} else {
		override = cfg.Models.Light.Pricing
		if runnerName == "" {
			runnerName = cfg.Models.Light.Runner
		}
	}
	return pricing.Resolve(runnerName, model, tier, override), true
}

func computeReserveBudgets(cfg *config.Config, _ protocol.ReviewTier, execVerify, builtinGrader, judge bool, graderRunner, graderModel string, structuredTurns, changedFiles int) reserveBudgets {
	factor := float64(normalizedGraderTurns(structuredTurns))
	routedCfg := routedReserveConfig(cfg)
	lightQuote := pricing.Resolve(cfg.Models.Light.Runner, cfg.Models.Light.Model, pricing.TierLight, cfg.Models.Light.Pricing)
	heavyQuote := pricing.Resolve(cfg.Models.Heavy.Runner, cfg.Models.Heavy.Model, pricing.TierHeavy, cfg.Models.Heavy.Pricing)
	leadQuote := pricing.Resolve(cfg.LeadReviewer.Runner, cfg.LeadReviewer.Model, pricing.TierHeavy, cfg.Models.Heavy.Pricing)
	lightBudget := callBudgetForRates(lightQuote.Rates, 30000*factor, 2000*factor)
	baseHeavyBudget := callBudgetForRates(heavyQuote.Rates, 120000, 8000)
	heavyScale := float64(projectedHeavyUnits(changedFiles)) * adaptiveTurnFactor(adaptiveHeavyTurnsForReserve(changedFiles))
	heavyBudget := baseHeavyBudget * heavyScale
	falsifierBudget := callBudgetForRates(leadQuote.Rates, 40000, 4000)
	review := lightBudget + heavyBudget + falsifierBudget
	for i := range cfg.Models.Plus {
		plusQuote := pricing.Resolve(cfg.Models.Plus[i].Runner, cfg.Models.Plus[i].Model, pricing.TierHeavy, cfg.Models.Plus[i].Pricing)
		review += callBudgetForRates(plusQuote.Rates, 120000, 8000) * heavyScale
	}
	if execVerify && routedCfg != nil {
		if verifyQuote, ok := verificationReserveQuote(routedCfg, leadQuote); ok {
			review += callBudgetForRates(verifyQuote.Rates, 120000, 8000)
		}
	}
	graderBudget := graderCallBudgetFor(graderRunner, graderModel, normalizedGraderTurns(structuredTurns))
	initial := review
	if builtinGrader {
		initial += graderBudget
	}
	if judge {
		initial += graderBudget
	}
	return reserveBudgets{initial: initial, heavyCallBudget: heavyBudget, graderCallBudget: graderBudget}
}

func loadBenchConfig(crHome, homeDir, configPath string) (config.Config, error) {
	_ = homeDir
	return config.Load(config.LoadOptions{CRHome: crHome, ConfigPath: configPath})
}

func applyRunnerOverrides(cfg *config.Config, runnerName, model string) {
	runnerName = strings.TrimSpace(runnerName)
	if runnerName == "" {
		return
	}
	modelName := strings.TrimSpace(model)
	cfg.LeadReviewer.Runner = runnerName
	cfg.LeadReviewer.Model = modelName
	cfg.Models.Heavy.Runner = runnerName
	cfg.Models.Heavy.Model = modelName
	cfg.Models.Light.Runner = runnerName
	cfg.Models.Light.Model = modelName
	cfg.ApplyModelRouting()
}

func buildBenchOrchestrator(
	cfg *config.Config,
	crHome, homeDir, configPath string,
	noTelemetry bool,
	stderr io.Writer,
	now func() time.Time,
	factory func(name string) (protocol.Runner, error),
	deps *RuntimeDeps,
) protocol.ReviewOrchestrator {
	if deps.Orchestrator != nil {
		return deps.Orchestrator
	}
	verificationRunner := deps.VerificationRunner
	if verificationRunner == nil {
		verificationRunner = verify.NewExecutor()
	}
	return reviewer.NewOrchestrator(&reviewer.OrchestratorOptions{
		HomeDir:            homeDir,
		CRHome:             crHome,
		ConfigPath:         configPath,
		Config:             cfg,
		RunnerFactory:      factory,
		VerificationRunner: verificationRunner,
		NoTelemetry:        noTelemetry,
		Stderr:             stderr,
		Now:                now,
	})
}

func effectiveReviewRunnerNames(cfg *config.Config) []string {
	names := make([]string, 0, 3+len(cfg.Models.Plus))
	names = append(names, cfg.LeadReviewer.Runner, cfg.Models.Heavy.Runner, cfg.Models.Light.Runner)
	for i := range cfg.Models.Plus {
		names = append(names, cfg.Models.Plus[i].Runner)
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if trimmed := config.CanonicalRunnerName(name); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func sanitizeUnknownErr(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	return strings.ReplaceAll(msg, "\n", " ")
}

// RunSuite executes the Validation Bench suite.
//
//nolint:gocognit,gocyclo // top-level suite orchestration composes validation, preflight, scheduling, and report assembly
func RunSuite(ctx context.Context, opts *SuiteOptions) (SuiteReport, error) {
	var report SuiteReport
	if opts == nil {
		return report, errors.New("suite options are required")
	}
	if err := ValidatePreset(opts.Preset); err != nil {
		return report, err
	}
	if opts.Concurrency < 1 {
		return report, fmt.Errorf("--concurrency must be >= 1, got %d", opts.Concurrency)
	}
	if !finiteNonNegative(opts.MaxCostUSD) {
		return report, errors.New("--max-cost-usd must be a finite non-negative number")
	}
	if opts.ReservePerPRSet && !finitePositive(opts.ReservePerPRUSD) {
		return report, errors.New("--reserve-per-pr-usd must be a finite positive number")
	}
	if opts.Limit < 0 {
		return report, errors.New("--limit must be >= 0 (0 disables)")
	}
	if opts.Model != "" && strings.TrimSpace(opts.Runner) == "" {
		return report, errors.New("--model requires --runner")
	}
	requestedTier := opts.Tier
	if requestedTier != "" && !requestedTier.Valid() {
		return report, fmt.Errorf("invalid --tier %q", opts.Tier)
	}
	crHome, err := resolveBenchCRHome(opts.CRHome, opts.HomeDir)
	if err != nil {
		return report, err
	}
	tasks, truths, err := LoadDataset(opts.DataDir)
	if err != nil {
		return report, err
	}
	selected, warnings := FilterTasks(tasks, opts.Preset, opts.TasksCSV, opts.ReposCSV, opts.MaxFiles, opts.Limit)
	for _, warn := range warnings {
		if opts.Stderr != nil {
			_, _ = fmt.Fprintf(opts.Stderr, "bench suite: warning: %s\n", warn)
		}
	}
	if len(selected) == 0 {
		return report, errors.New("no tasks matched filters")
	}
	cfg, err := loadBenchConfig(crHome, opts.HomeDir, opts.ConfigPath)
	if err != nil {
		return report, err
	}
	if errs := cfg.Validate(); len(errs) > 0 {
		return report, fmt.Errorf("invalid configuration: %s", strings.Join(errs, "; "))
	}
	if !opts.Hermetic && opts.Stderr != nil {
		_, _ = fmt.Fprintln(opts.Stderr, "bench suite: warning: --hermetic=false disables anti-leak sandbox and runner restrictions")
	}
	applyRunnerOverrides(&cfg, opts.Runner, opts.Model)
	tier := requestedTier
	if tier == "" {
		tier = protocol.ReviewTier(strings.TrimSpace(cfg.Session.DefaultTier))
		if !tier.Valid() {
			tier = protocol.ReviewTierBase
		}
	}
	tierRequested := tier
	builtinGrader := strings.TrimSpace(opts.GraderCmd) == ""
	judgeActive := opts.JudgePrecision
	graderRunner, graderModel := opts.GraderRunner, opts.GraderModel
	if strings.TrimSpace(graderRunner) == "" {
		graderRunner = defaultGraderRunner
	}
	if strings.TrimSpace(graderModel) == "" {
		graderModel = defaultGraderModel
	}
	if (builtinGrader || judgeActive) && config.CanonicalRunnerName(graderRunner) != "claude" {
		return report, fmt.Errorf("built-in grader/judge requires a zero-tool capable runner (claude), got %q; use --grader-cmd or --grader-runner claude", graderRunner)
	}
	var hermetic *hermeticRuntime
	if opts.Hermetic {
		hermetic, err = newHermeticRuntime(ctx, &cfg, builtinGrader, judgeActive, graderRunner, &opts.Deps, crHome, opts.HomeDir)
		if err != nil {
			return report, err
		}
		defer hermetic.close()
	}
	factory := newBenchRunnerFactory(&cfg, hermetic, &opts.Deps)
	orch := buildBenchOrchestrator(&cfg, crHome, opts.HomeDir, opts.ConfigPath, opts.NoTelemetry, opts.Stderr, opts.Now, factory, &opts.Deps)
	var graderRunnerObj protocol.Runner
	if builtinGrader || judgeActive {
		graderRunnerObj, err = factory(graderRunner)
		if err != nil {
			return report, fmt.Errorf("init grader runner: %w", err)
		}
	}
	// Disable PATH auto-discovery: bench mode falls back to base tier when models.plus is empty.
	effectiveTier := tier
	if effectiveTier == protocol.ReviewTierPlus && len(cfg.Models.Plus) == 0 {
		effectiveTier = protocol.ReviewTierBase
		if opts.Stderr != nil {
			_, _ = fmt.Fprintln(opts.Stderr, "bench suite: warning: plus_fallback_base: tier plus requested but models.plus is empty; running base tier")
		}
	}
	budgets, taskReserves := computeTaskReserves(&cfg, effectiveTier, opts.ExecVerify, builtinGrader, judgeActive, graderRunner, graderModel, opts.StructuredTurns, selected, opts.ReservePerPRSet, opts.ReservePerPRUSD)
	initialReserve := budgets.initial
	var reportReserve float64
	if opts.ReservePerPRSet {
		initialReserve = opts.ReservePerPRUSD
		reportReserve = opts.ReservePerPRUSD
	} else {
		for i := range taskReserves {
			if taskReserves[i] > reportReserve {
				reportReserve = taskReserves[i]
			}
		}
	}
	unlimited := opts.MaxCostUSD == 0
	if !unlimited && len(taskReserves) > 0 && taskReserves[0] > opts.MaxCostUSD {
		return report, fmt.Errorf("first PR cannot be admitted: reserve %.4f USD exceeds --max-cost-usd %.4f USD", taskReserves[0], opts.MaxCostUSD)
	}
	report = SuiteReport{
		SchemaVersion: 1, Preset: opts.Preset, Tier: SuiteTier(effectiveTier), TierRequested: SuiteTier(tierRequested), CostAccuracy: "estimated",
		Runner: primaryReviewRunner(&cfg), Runners: effectiveReviewRunnerNames(&cfg),
		Grader: "builtin", GraderRunner: graderRunner, GraderModel: graderModel,
		Hermetic: opts.Hermetic, HermeticMode: hermeticMode(hermetic, opts.Hermetic), Blind: opts.Blind,
		MaxCostUSD: maxCostPtr(opts.MaxCostUSD, unlimited), ReservePerPRUSD: reportReserve,
		Audit: Audit{ContactedHosts: []string{}, BlockedEgressScope: scopeProxyObserved},
	}
	if !builtinGrader {
		report.Grader = "external"
		report.GraderRunner = ""
		report.GraderModel = ""
		if opts.Stderr != nil {
			_, _ = fmt.Fprintln(opts.Stderr, "bench suite: notice: external --grader-cmd costs are not included in total_cost_usd or budget admission")
		}
	} else if opts.Stderr != nil && (graderRunner != defaultGraderRunner || graderModel != defaultGraderModel) {
		_, _ = fmt.Fprintf(opts.Stderr, "bench suite: warning: non-default grader %s/%s; scores are not directly comparable to official Validation Bench runs\n", graderRunner, graderModel)
	}
	if judgeActive {
		report.JudgeRunner = graderRunner
		report.JudgeModel = graderModel
	}
	results, halted, reason, overrun, audit := scheduleSuite(ctx, &suiteRun{
		opts: opts, cfg: &cfg, tasks: selected, truths: truths, orch: orch, factory: factory,
		graderRunner: graderRunnerObj, graderName: graderRunner, graderModel: graderModel,
		builtinGrader: builtinGrader, judgeActive: judgeActive, tier: effectiveTier,
		crHome: crHome, budgets: budgets, initialReserve: initialReserve, taskReserves: taskReserves, unlimited: unlimited,
	})
	attemptedResults := make([]Result, 0, len(results))
	skippedCount := 0
	for i := range results {
		if results[i].Status == statusSkippedBudget {
			skippedCount++
			continue
		}
		attemptedResults = append(attemptedResults, results[i])
	}
	report.Results = attemptedResults
	report.SkippedBudgetPRs = skippedCount
	report.BudgetHalted = halted
	report.BudgetHaltedReason = reason
	report.BudgetOverrunUSD = overrun
	report.ReservePerPRUSD = reserveAfter(results, reportReserve)
	report.Audit = audit
	if hermetic != nil {
		report.Audit = hermetic.audit()
	}
	AggregateResultMetrics(&report)
	exact := true
	anyKnown := false
	for i := range report.Results {
		r := &report.Results[i]
		if r.Status == statusSkippedBudget {
			continue
		}
		if r.CostAccuracy == "exact" {
			anyKnown = true
			continue
		}
		exact = false
	}
	if exact && anyKnown {
		report.CostAccuracy = "exact"
	}
	if opts.OutDir != "" {
		if err := writeSuiteArtifacts(opts.OutDir, &report); err != nil {
			return report, err
		}
	}
	return report, nil
}

func maxCostPtr(v float64, unlimited bool) *float64 {
	if unlimited {
		return nil
	}
	cp := v
	return &cp
}

func hermeticMode(h *hermeticRuntime, enabled bool) string {
	if !enabled {
		return "disabled"
	}
	if h != nil {
		return h.mode
	}
	return "disabled"
}

func primaryReviewRunner(cfg *config.Config) string {
	name := config.CanonicalRunnerName(cfg.LeadReviewer.Runner)
	if name == "" {
		return "mixed"
	}
	for _, other := range []string{cfg.Models.Heavy.Runner, cfg.Models.Light.Runner} {
		if config.CanonicalRunnerName(other) != name {
			return "mixed"
		}
	}
	return name
}

func reserveAfter(results []Result, initial float64) float64 {
	reserve := initial
	for i := range results {
		if results[i].Status != statusSkippedBudget && results[i].CostUSD > reserve {
			reserve = results[i].CostUSD
		}
	}
	return reserve
}

type suiteRun struct {
	opts           *SuiteOptions
	cfg            *config.Config
	tasks          []Task
	truths         map[string]GroundTruth
	orch           protocol.ReviewOrchestrator
	factory        func(name string) (protocol.Runner, error)
	graderRunner   protocol.Runner
	graderName     string
	graderModel    string
	builtinGrader  bool
	judgeActive    bool
	tier           protocol.ReviewTier
	crHome         string
	budgets        reserveBudgets
	initialReserve float64
	taskReserves   []float64
	unlimited      bool
}

//nolint:gocognit,gocyclo // scheduler event loop implements the documented budget state machine
func scheduleSuite(ctx context.Context, run *suiteRun) (results []Result, halted bool, reason string, overrun float64, audit Audit) {
	tasks := run.tasks
	results = make([]Result, len(tasks))
	attempted := make([]bool, len(tasks))
	ch := make(chan prOutcome, len(tasks))
	spent := 0.0
	reserve := run.initialReserve
	reservedInFlight := 0.0
	reserveAtAdmission := make([]float64, len(tasks))
	inflight := 0
	next := 0
	reserveForTask := func(idx int) float64 {
		r := reserve
		if idx >= 0 && idx < len(run.taskReserves) && run.taskReserves[idx] > r {
			r = run.taskReserves[idx]
		}
		return r
	}
	canAdmit := func(idx int) bool {
		if run.unlimited {
			return true
		}
		return spent+reservedInFlight+reserveForTask(idx) <= run.opts.MaxCostUSD+1e-9
	}
	for {
		for !halted && next < len(tasks) && inflight < run.opts.Concurrency && canAdmit(next) {
			idx := next
			next++
			inflight++
			attempted[idx] = true
			admissionReserve := reserveForTask(idx)
			reserveAtAdmission[idx] = admissionReserve
			reservedInFlight += admissionReserve
			task := &tasks[idx]
			gtVal := run.truths[task.Task]
			go func() {
				ch <- runSuitePR(ctx, run, idx, task, &gtVal)
			}()
		}
		if inflight == 0 {
			if halted || next >= len(tasks) {
				break
			}
			if !run.unlimited {
				halted = true
				reason = "next_pr_exceeds_budget"
			}
			break
		}
		out := <-ch
		inflight--
		res := out.result
		priorReserve := reserveAtAdmission[out.idx]
		reservedInFlight -= priorReserve
		if reservedInFlight < 0 {
			reservedInFlight = 0
		}
		prCost, accuracy := settleOutcome(&out, priorReserve)
		res.CostUSD = prCost
		res.CostAccuracy = string(accuracy)
		results[out.idx] = res
		spent += prCost
		if prCost > priorReserve+1e-9 {
			overrun += prCost - priorReserve
			if !run.unlimited && !halted {
				halted = true
				reason = "reserve_overrun"
			}
		}
		if prCost > reserve {
			reserve = prCost
		}
	}
	for i := range results {
		if !attempted[i] {
			results[i] = Result{TaskID: tasks[i].Task, Repo: tasks[i].Repo, PR: tasks[i].PR, Status: statusSkippedBudget, UnmatchedCommentsDetail: []UnmatchedComment{}, MatchedIssueIDs: []string{}}
		}
	}
	audit = Audit{ContactedHosts: []string{}, BlockedEgressScope: scopeProxyObserved}
	return results, halted, reason, overrun, audit
}

func settleOutcome(out *prOutcome, priorReserve float64) (float64, protocol.CostAccuracy) {
	if out.allUsageMissing {
		return priorReserve, protocol.CostAccuracyEstimated
	}
	accuracy := out.accuracy
	if accuracy == "" {
		accuracy = protocol.CostAccuracyExact
	}
	if !out.reviewCostKnown || !out.graderCostKnown {
		accuracy = protocol.CostAccuracyEstimated
	}
	return out.result.ReviewCostUSD + out.grade.GraderCostUSD + out.missingChargeUSD, accuracy
}

func runSuitePR(ctx context.Context, run *suiteRun, idx int, task *Task, gt *GroundTruth) (out prOutcome) {
	start := time.Now()
	out = prOutcome{idx: idx, result: Result{TaskID: task.Task, Repo: task.Repo, PR: task.PR, Status: statusFailed, MatchedIssueIDs: []string{}, UnmatchedCommentsDetail: []UnmatchedComment{}}}
	defer func() { out.result.DurationMs = time.Since(start).Milliseconds() }()
	snapDir, cleanup, err := MaterializeTaskSnapshot(ctx, task, SnapshotOptions{
		CRHome: run.crHome, GitRemoteURLTemplate: run.opts.GitRemoteURLTemplate, Blind: run.opts.Blind, KeepSnapshots: run.opts.KeepSnapshots,
	})
	if err != nil {
		out.result.Error = sanitizeUnknownErr(err)
		out.result.ReviewCostKnown = true
		out.result.GraderCostKnown = true
		return out
	}
	defer cleanup()
	var round1 protocol.Round1Result
	gotResult := false
	env, startErr := session.Start(ctx, &session.StartOptions{
		RepoRoot:                 snapDir,
		HomeDir:                  run.opts.HomeDir,
		CRHome:                   run.crHome,
		ConfigPath:               run.opts.ConfigPath,
		BaseRef:                  baseTagName,
		NoExecVerify:             !run.opts.ExecVerify,
		NoCache:                  true,
		Tier:                     run.tier,
		Orchestrator:             run.orch,
		OnRound1Result:           func(res protocol.Round1Result) { round1 = res; gotResult = true },
		DisablePlusAutoDiscovery: true,
		StructuredMaxTurns:       normalizedGraderTurns(run.opts.StructuredTurns),
		NoTelemetry:              run.opts.NoTelemetry,
		Stderr:                   run.opts.Stderr,
		Now:                      run.opts.Now,
	})
	if gotResult && round1.StageDiagnostics != nil {
		out.result.StageDiagnostics = round1.StageDiagnostics
	}
	if startErr != nil {
		out.result.Status = statusFailed
		out.result.Error = sanitizeUnknownErr(startErr)
		out.result.GraderCostKnown = true
		out.graderCostKnown = true
		if !gotResult {
			out.allUsageMissing = false
			out.reviewCostKnown = true
			out.result.ReviewCostUSD = 0
			out.accuracy = protocol.CostAccuracyExact
			return out
		}
		out.result.ReviewCostUSD, out.accuracy = reviewCostParts(&round1, true)
		reviewAllMissing, reviewKnown := classifyReviewUsage(true, &round1)
		probe := &prOutcome{}
		allKnown := chargeMissingInvocations(&round1, probe)
		if reviewAllMissing {
			out.allUsageMissing = true
			out.reviewCostKnown = false
		} else {
			out.allUsageMissing = false
			out.reviewCostKnown = reviewKnown && allKnown
			out.missingChargeUSD = probe.missingChargeUSD
		}
		return out
	}
	comments := MapFindingsToComments(env.Findings)
	out.comments = comments
	out.result.CommentsList = comments
	out.result.Comments = len(comments)
	out.result.ReviewCostUSD, out.accuracy = reviewCostParts(&round1, gotResult)
	reviewAllMissing, reviewKnown := classifyReviewUsage(gotResult, &round1)
	probe := &prOutcome{}
	reviewAllKnown := chargeMissingInvocations(&round1, probe)
	reviewMissingCharge := probe.missingChargeUSD
	issues := gt.Issues
	grade := GradePR(ctx, run.graderRunner, issues, comments, &GraderOptions{
		Runner: run.graderName, Model: run.graderModel, GraderCmd: run.opts.GraderCmd, JudgePrecision: run.judgeActive,
		StructuredTurns: normalizedGraderTurns(run.opts.StructuredTurns),
		Timeout:         run.opts.GraderTimeout, CRHome: run.crHome, WorkDir: snapDir,
	})
	out.grade = grade
	out.accuracy = mergeCostAccuracy(out.accuracy, grade.GraderCostAccuracy)
	graderHasKnown := grade.GraderCostKnown || grade.GraderCostUSD > 0
	out.graderCostKnown = grade.GraderCostKnown
	if grade.GraderMissingCalls > 0 {
		out.graderCostKnown = false
	}
	if reviewAllMissing && !graderHasKnown {
		out.allUsageMissing = true
		out.reviewCostKnown = false
	} else {
		out.allUsageMissing = false
		out.reviewCostKnown = reviewKnown && reviewAllKnown && !reviewAllMissing
		if reviewAllMissing {
			out.reviewCostKnown = false
		}
		out.missingChargeUSD = reviewMissingCharge + float64(grade.GraderMissingCalls)*run.budgets.graderCallBudget
	}
	applyGradeToResult(&out.result, &grade)
	out.result.Status = grade.Status
	if out.result.Status == "" {
		out.result.Status = statusCompleted
	}
	out.result.Error = grade.Error
	return out
}

func classifyReviewUsage(gotResult bool, round1 *protocol.Round1Result) (allMissing, known bool) {
	if !gotResult {
		return false, true
	}
	if len(round1.Invocations) == 0 {
		return false, true
	}
	knownCount := 0
	for i := range round1.Invocations {
		if round1.Invocations[i].CostKnown {
			knownCount++
		}
	}
	if knownCount == 0 {
		return true, false
	}
	return false, knownCount == len(round1.Invocations)
}

func chargeMissingInvocations(round1 *protocol.Round1Result, out *prOutcome) bool {
	allKnown := true
	for i := range round1.Invocations {
		if round1.Invocations[i].CostKnown {
			continue
		}
		allKnown = false
		inv := &round1.Invocations[i]
		out.missingChargeUSD += invocationCallBudget(inv)
	}
	return allKnown
}

func invocationCallBudget(inv *protocol.InvocationUsage) float64 {
	quote := pricing.Resolve(inv.Runner, inv.Model, pricing.TierHeavy, nil)
	return 120000*quote.Rates.InputPer1M/1e6 + 8000*quote.Rates.OutputPer1M/1e6
}

func reviewCostParts(round1 *protocol.Round1Result, gotResult bool) (cost float64, accuracy protocol.CostAccuracy) {
	if !gotResult {
		return 0, protocol.CostAccuracyEstimated
	}
	cost = round1.CostUSD
	accuracy = round1.CostAccuracy
	if accuracy == "" && cost > 0 {
		accuracy = protocol.CostAccuracyEstimated
	}
	return cost, accuracy
}

func applyGradeToResult(res *Result, grade *GradeOutcome) {
	res.Issues = grade.IssuesP0 + grade.IssuesP1 + grade.IssuesP2
	res.Found = grade.Found
	res.IssuesP0, res.IssuesP1, res.IssuesP2 = grade.IssuesP0, grade.IssuesP1, grade.IssuesP2
	res.FoundP0, res.FoundP1, res.FoundP2 = grade.FoundP0, grade.FoundP1, grade.FoundP2
	res.MatchedComments = grade.MatchedComments
	res.UnmatchedComments = len(grade.Unmatched)
	res.JudgedTruePositives = grade.JudgedTruePos
	res.UnjudgedComments = grade.Unjudged
	res.MatchedIssueIDs = grade.MatchedIssueIDs
	if res.MatchedIssueIDs == nil {
		res.MatchedIssueIDs = []string{}
	}
	res.UnmatchedCommentsDetail = grade.Unmatched
	if res.UnmatchedCommentsDetail == nil {
		res.UnmatchedCommentsDetail = []UnmatchedComment{}
	}
	res.GradePairScoresSource = string(grade.PairScoresSource)
	res.GradePairScores = grade.PairScores
	res.GradeIssueBestMatches = grade.IssueBestMatches
	if res.GradeIssueBestMatches == nil {
		res.GradeIssueBestMatches = []IssueBestMatch{}
	}
}

//nolint:gocognit,gocyclo // artifact writer handles several file kinds sequentially
func writeSuiteArtifacts(outDir string, report *SuiteReport) error {
	clean := filepath.Clean(outDir)
	if err := statefs.MkdirAllPath(clean, 0o750); err != nil {
		return err
	}
	reportBytes, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := statefs.WriteFileAtomicPath(filepath.Join(clean, "report.json"), append(reportBytes, '\n'), 0o600); err != nil {
		return err
	}
	for i := range report.Results {
		r := &report.Results[i]
		if r.Status == statusSkippedBudget {
			continue
		}
		dir := filepath.Join(clean, "prs", sanitizeTaskDir(r.TaskID))
		if mkErr := statefs.MkdirAllPath(dir, 0o750); mkErr != nil {
			return mkErr
		}
		resultBytes, marshalErr := json.MarshalIndent(r, "", "  ")
		if marshalErr != nil {
			return marshalErr
		}
		if wErr := statefs.WriteFileAtomicPath(filepath.Join(dir, "result.json"), append(resultBytes, '\n'), 0o600); wErr != nil {
			return wErr
		}
		if r.Status == statusCompleted || r.Status == statusGradingFailed || r.Status == statusJudgeFailed {
			reviewBytes, marshalErr := json.MarshalIndent(Output{Comments: r.CommentsList}, "", "  ")
			if marshalErr != nil {
				return marshalErr
			}
			if wErr := statefs.WriteFileAtomicPath(filepath.Join(dir, "review.json"), append(reviewBytes, '\n'), 0o600); wErr != nil {
				return wErr
			}
		}
		if r.Status == statusCompleted || r.Status == statusJudgeFailed {
			grading := struct {
				UnmatchedComments []UnmatchedComment `json:"unmatchedComments"` //nolint:tagliatelle // legacy grading.json field name
				IssueResults      []map[string]any   `json:"issueResults"`      //nolint:tagliatelle // legacy grading.json field name
				PairScoresSource  string             `json:"pair_scores_source"`
				PairScores        []PairScore        `json:"pair_scores"`
				IssueBestMatches  []IssueBestMatch   `json:"issue_best_matches"`
			}{
				UnmatchedComments: r.UnmatchedCommentsDetail,
				IssueResults:      matchedIssueResults(r.MatchedIssueIDs),
				PairScoresSource:  r.GradePairScoresSource,
				PairScores:        r.GradePairScores,
				IssueBestMatches:  r.GradeIssueBestMatches,
			}
			if grading.UnmatchedComments == nil {
				grading.UnmatchedComments = []UnmatchedComment{}
			}
			if grading.IssueBestMatches == nil {
				grading.IssueBestMatches = []IssueBestMatch{}
			}
			gradingBytes, marshalErr := json.MarshalIndent(grading, "", "  ")
			if marshalErr != nil {
				return marshalErr
			}
			if wErr := statefs.WriteFileAtomicPath(filepath.Join(dir, "grading.json"), append(gradingBytes, '\n'), 0o600); wErr != nil {
				return wErr
			}
		}
		diagBytes, diagErr := marshalStageDiagnosticsArtifact(r)
		if diagErr != nil {
			return diagErr
		}
		if wErr := statefs.WriteFileAtomicPath(filepath.Join(dir, "stage_diagnostics.json"), append(diagBytes, '\n'), 0o600); wErr != nil {
			return wErr
		}
	}
	return nil
}

func marshalStageDiagnosticsArtifact(r *Result) ([]byte, error) {
	if r.StageDiagnostics != nil {
		return json.Marshal(r.StageDiagnostics)
	}
	errMsg := strings.TrimSpace(r.Error)
	if errMsg == "" {
		errMsg = "stage diagnostics unavailable"
	}
	return json.Marshal(struct {
		SchemaVersion int    `json:"schema_version"`
		Available     bool   `json:"available"`
		Error         string `json:"error"`
	}{SchemaVersion: 1, Available: false, Error: errMsg})
}

func matchedIssueResults(ids []string) []map[string]any {
	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		out = append(out, map[string]any{"issueId": id, "found": true})
	}
	return out
}

// FormatSuiteText renders a readable summary table.
func FormatSuiteText(report *SuiteReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "preset=%s tier=%s runner=%s hermetic=%v(%s) blind=%v\n", report.Preset, report.Tier, report.Runner, report.Hermetic, report.HermeticMode, report.Blind)
	fmt.Fprintf(&b, "completed=%d failed=%d skipped_budget=%d budget_halted=%v\n", report.CompletedPRs, report.FailedPRs, report.SkippedBudgetPRs, report.BudgetHalted)
	fmt.Fprintf(&b, "recall=%s p0p1_recall=%s raw_precision=%s judged_precision=%s f1=%s\n", formatMetric(report.OverallRecall), formatMetric(report.P0P1Recall), formatMetric(report.RawPrecision), formatMetric(report.JudgedPrecision), formatMetric(report.F1))
	fmt.Fprintf(&b, "total_cost_usd=%.4f accuracy=%s reserve_per_pr_usd=%.4f overrun=%.4f\n", report.TotalCostUSD, report.CostAccuracy, report.ReservePerPRUSD, report.BudgetOverrunUSD)
	fmt.Fprintf(&b, "unmatched_comments=%d judged_true_positives=%d unjudged_comments=%d\n", report.UnmatchedComments, report.JudgedTruePositives, report.UnjudgedComments)
	fmt.Fprintf(&b, "submitted=%d succeeded=%d failed=%d skipped=%d\n", len(report.Results), report.CompletedPRs, report.FailedPRs, report.SkippedBudgetPRs)
	return b.String()
}

func formatMetric(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.2f%%", *v*100)
}

// Run executes a single-pass cr v2 Round 1 review and maps Findings into Output.
func Run(ctx context.Context, opts *Options) (Output, error) {
	out := Output{Comments: []Comment{}}
	if opts == nil || strings.TrimSpace(opts.RepoRoot) == "" {
		return out, errors.New("repo root is required")
	}
	var meta TaskMetadata
	if opts.InstructionPath != "" {
		parsed, err := ParseInstruction(opts.InstructionPath)
		if err != nil {
			return out, err
		}
		meta = parsed
	}
	repoRoot := filepath.Clean(opts.RepoRoot)
	baseRef := resolveBenchBaseRef(ctx, repoRoot, opts.BaseRef, &meta)
	tier := opts.Tier
	if tier != "" && !tier.Valid() {
		return out, fmt.Errorf("invalid review tier %q: must be base or plus", tier)
	}
	crHome := strings.TrimSpace(opts.CRHome)
	cleanupCRHome := func() {}
	if crHome == "" {
		tmpHome, err := statefs.NewTempDir("cr-bench-*")
		if err != nil {
			return out, fmt.Errorf("create temp CR_HOME: %w", err)
		}
		crHome = tmpHome
		cleanupCRHome = func() { _ = statefs.RemoveTempDir(tmpHome) }
	}
	defer cleanupCRHome()
	cfg, err := loadBenchConfig(crHome, opts.HomeDir, opts.ConfigPath)
	if err != nil {
		return out, err
	}
	if errs := cfg.Validate(); len(errs) > 0 {
		return out, fmt.Errorf("invalid configuration: %s", strings.Join(errs, "; "))
	}
	if !opts.Hermetic && opts.Stderr != nil {
		_, _ = fmt.Fprintln(opts.Stderr, "bench: warning: --hermetic=false disables anti-leak sandbox and runner restrictions")
	}
	deps := opts.Deps
	if deps.Orchestrator == nil {
		deps.Orchestrator = opts.Orchestrator
	}
	var hermetic *hermeticRuntime
	if opts.Hermetic {
		hermetic, err = newHermeticRuntime(ctx, &cfg, false, false, "", &deps, crHome, opts.HomeDir)
		if err != nil {
			return out, err
		}
		defer hermetic.close()
	}
	factory := newBenchRunnerFactory(&cfg, hermetic, &deps)
	orch := buildBenchOrchestrator(&cfg, crHome, opts.HomeDir, opts.ConfigPath, opts.NoTelemetry, opts.Stderr, opts.Now, factory, &deps)
	snapDir, cleanup, snapErr := MaterializeLocalSnapshot(ctx, repoRoot, baseRef, SnapshotOptions{
		CRHome: crHome, GitRemoteURLTemplate: opts.GitRemoteURLTemplate, Blind: opts.Blind, KeepSnapshots: opts.KeepSnapshots,
	})
	if snapErr != nil {
		return out, snapErr
	}
	runRoot := snapDir
	sessionBase := baseTagName
	defer cleanup()
	env, err := session.Start(ctx, &session.StartOptions{
		RepoRoot:                 runRoot,
		HomeDir:                  opts.HomeDir,
		CRHome:                   crHome,
		ConfigPath:               opts.ConfigPath,
		BaseRef:                  sessionBase,
		NoExecVerify:             !opts.ExecVerify,
		NoCache:                  true,
		Tier:                     tier,
		Orchestrator:             orch,
		DisablePlusAutoDiscovery: true,
		StructuredMaxTurns:       normalizedGraderTurns(opts.StructuredTurns),
		NoTelemetry:              opts.NoTelemetry,
		Stderr:                   opts.Stderr,
		Now:                      opts.Now,
	})
	if err != nil {
		return out, err
	}
	if opts.Stderr != nil {
		for i := range env.Warnings {
			_, _ = fmt.Fprintf(opts.Stderr, "bench: warning %s: %s\n", env.Warnings[i].Code, env.Warnings[i].Message)
		}
	}
	out.Comments = MapFindingsToComments(env.Findings)
	return out, nil
}

func resolveBenchBaseRef(ctx context.Context, repoRoot, explicit string, meta *TaskMetadata) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	for _, candidate := range []string{meta.MergeBaseSHA, meta.BaseCommit, meta.BaseSHA} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	gitHome := filepath.Join(os.TempDir(), "cr-bench-git-home")
	env := gitBaseEnv(gitHome)
	if _, err := runGit(ctx, repoRoot, env, "rev-parse", "--verify", "--quiet", "greptile-base^{commit}"); err == nil {
		return "greptile-base"
	}
	return ""
}

func mergeCostAccuracy(current, next protocol.CostAccuracy) protocol.CostAccuracy {
	if current == "" {
		return next
	}
	if next == "" || next == current {
		return current
	}
	return protocol.CostAccuracyEstimated
}
