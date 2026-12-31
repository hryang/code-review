package reviewer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/replay"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/telemetry"
)

const (
	sessionsDirName                 = "sessions"
	leadRoleName                    = "lead_reviewer"
	lensIDSpec                      = "spec"
	lensIDStandards                 = "standards"
	lensIDCorrectness               = "correctness"
	lensIDSimplification            = "simplification"
	lensIDSecurity                  = "security"
	lensIDVerification              = "verification"
	skipReasonPathFilter            = protocol.SkipReasonPathFilter
	skipReasonNoCode                = protocol.SkipReasonNoCodeChanges
	skipReasonNoArch                = protocol.SkipReasonNoArchitecturalSignals
	skipReasonNoDocumentedStandards = protocol.SkipReasonNoDocumentedStandards
	skipReasonDisabled              = protocol.SkipReasonDisabled
)

// VerificationRequest describes inputs passed to the pluggable VerificationExecutor.
type VerificationRequest struct {
	RepoRoot       string
	SessionID      string
	BaseRef        string
	TreeSHA        string
	NetDiff        string
	ContextPack    string
	PatchPath      string
	ChangedFiles   []string
	SpecPaths      []string
	CanonicalDocs  []string
	RulePrecedents []memory.Precedent
	Lens           lens.ResolvedLens
	AssetDirs      []string
	ReadOnlyDirs   []string
	DiffManifest   DiffManifest
	Timeout        time.Duration
	Runner         protocol.Runner
	Config         config.VerificationConfig
	LeadModel      string
	Ephemeral      bool
	Effort         protocol.ReasoningEffort
}

// VerificationOutcome captures the result returned by a VerificationExecutor.
type VerificationOutcome struct {
	Report         string
	Mode           protocol.VerificationMode
	EnvUnavailable bool
	Reason         string
	Duration       time.Duration
	Tokens         protocol.TokenUsage
	RunnerName     string
	Model          string
}

// VerificationExecutor runs the empirical verification lens inside an isolated
// sandbox (plugged in by Ticket 11 with /tmp TreeSHA worktrees and test topology)
// and executes deterministic Round 2..N reply test runs (Spec 12).
type VerificationExecutor interface {
	RunVerification(ctx context.Context, req *VerificationRequest) (VerificationOutcome, error)
	RunReplyVerification(ctx context.Context, req *ReplyVerificationRequest) ReplyVerificationOutcome
}

// ReplyVerificationRequest configures deterministic two-layer sandbox test execution
// before Lead Reviewer Round 2..N arbitration.
type ReplyVerificationRequest struct {
	RepoRoot     string
	SessionID    string
	Round        int
	TreeSHA      string
	TestDiff     string
	ChangedFiles []string
	FindingFiles []string
	TargetScopes []string
	Config       config.VerificationConfig
}

// ReplyTestLayerResult records the outcome of one deterministic test layer.
type ReplyTestLayerResult struct {
	Layer               string
	Command             string
	ExitCode            int
	EnvUnavailable      bool
	Duration            time.Duration
	Output              string
	PassedScopes        []string
	FailedScopes        []string
	UnattributedFailure bool
}

// ReplyVerificationStatus classifies the outcome of a deterministic Round 2..N reply test run.
type ReplyVerificationStatus string

const (
	// ReplyVerifyPassed indicates all executed reply test layers exited 0.
	ReplyVerifyPassed ReplyVerificationStatus = "passed"
	// ReplyVerifyFailed indicates at least one layer hit a real test/build failure.
	ReplyVerifyFailed ReplyVerificationStatus = "failed"
	// ReplyVerifyEnvUnavailable indicates failures were strictly sandbox/infra constraints or timeout.
	ReplyVerifyEnvUnavailable ReplyVerificationStatus = "env_unavailable"
	// ReplyVerifySkipped indicates reply verification did not execute.
	ReplyVerifySkipped ReplyVerificationStatus = "skipped"
)

// ReplyVerificationOutcome aggregates deterministic Round 2..N sandbox test execution results.
type ReplyVerificationOutcome struct {
	Status              ReplyVerificationStatus
	HardFailure         bool
	EnvUnavailable      bool
	Reason              string
	Duration            time.Duration
	Layers              []ReplyTestLayerResult
	Report              string
	PassedScopes        []string
	FailedScopes        []string
	UnattributedFailure bool
}

// OrchestratorOptions configures an Orchestrator instance.
type OrchestratorOptions struct {
	HomeDir            string
	CRHome             string
	ConfigPath         string
	Config             *config.Config
	RunnerFactory      func(name string) (protocol.Runner, error)
	VerificationRunner VerificationExecutor
	CacheRoot          string
	NoTelemetry        bool
	Stderr             io.Writer
	Now                func() time.Time
}

// Orchestrator implements protocol.ReviewOrchestrator using three-tier mounted
// Review Lenses, four-tier spec discovery, tailored <cr_context> compilation,
// bounded concurrent fan-out, and a schema-validated Lead Reviewer.
type Orchestrator struct {
	homeDir            string
	crHome             string
	configPath         string
	cfg                *config.Config
	runnerFactory      func(name string) (protocol.Runner, error)
	verificationRunner VerificationExecutor
	cacheRoot          string
	noTelemetry        bool
	stderr             io.Writer
	now                func() time.Time
}

var _ protocol.SessionConversationCleaner = (*Orchestrator)(nil)

// NewOrchestrator constructs an Orchestrator with defaults for unset optional fields.
func NewOrchestrator(opts *OrchestratorOptions) *Orchestrator {
	var o Orchestrator
	if opts != nil {
		o.homeDir = opts.HomeDir
		o.crHome = opts.CRHome
		o.configPath = opts.ConfigPath
		if opts.Config != nil {
			copied := *opts.Config
			o.cfg = &copied
		}
		o.runnerFactory = opts.RunnerFactory
		o.verificationRunner = opts.VerificationRunner
		o.cacheRoot = opts.CacheRoot
		o.noTelemetry = opts.NoTelemetry
		o.stderr = opts.Stderr
		o.now = opts.Now
	}
	if o.runnerFactory == nil {
		if o.cfg != nil {
			o.runnerFactory = runner.NewFactory(o.cfg.Runners.Claude.ClaudeOptions())
		} else {
			o.runnerFactory = runner.NewByName
		}
	}
	if o.cacheRoot == "" {
		if resolved, err := statefs.ResolveCRHome(o.crHome, o.homeDir); err == nil {
			o.cacheRoot = filepath.Join(resolved, "cache", "lenses")
		} else {
			o.cacheRoot = filepath.Join(os.TempDir(), "cr-lenses")
		}
	}
	if o.now == nil {
		o.now = time.Now
	}
	return &o
}

type waveTask struct {
	lens        lens.ResolvedLens
	shard       *ReviewShard
	repoCtx     *RepoContextSummary
	isHeavyHost bool
}

type round1Prep struct {
	repoRoot              string
	round                 int
	layout                statefs.Layout
	stateRoot             *statefs.RepoRoot
	cfg                   config.Config
	rec                   *telemetry.Recorder
	sessionDir            string
	canonicalDocs         memory.CanonicalDocs
	allPrecedents         []memory.Precedent
	matchedPrecedents     []memory.Precedent
	specDisc              SpecDiscovery
	manifest              DiffManifest
	repoCtx               RepoContextSummary
	shards                []ReviewShard
	shardPatchPaths       map[int]string
	lensSubShardCache     map[string][]ReviewShard
	treeFS                *snapshot.TreeFS
	oldTreeFS             *snapshot.TreeFS
	contextCompileMs      int64
	ckpt                  *waveCheckpoint
	replay                *replay.Capture
	archPlannedShardCount int
	warnings              []protocol.Warning
	tasks                 []waveTask
	skippedSummaries      []protocol.LensRunSummary
	lensTiers             map[string]string
	simplificationEnabled bool
	securitySignals       SecuritySignalResult
	route                 waveRouteDecision
	wavePlan              WaveShardPlan
}

// StartRound1 resolves lenses and repository context, executes Wave Sweep tasks
// concurrently with partial-failure degradation, and arbitrates via stateless Lead Reviewer.
func (o *Orchestrator) StartRound1(ctx context.Context, req protocol.Round1Request) (protocol.Round1Result, error) { //nolint:gocritic // matches protocol.ReviewOrchestrator interface signature
	if strings.TrimSpace(req.RepoRoot) == "" {
		return protocol.Round1Result{}, errors.New("repo root is required")
	}

	prep, err := o.prepareRound1(ctx, &req)
	if err != nil {
		return protocol.Round1Result{}, err
	}
	defer func() { _ = prep.stateRoot.Close() }()
	if prep.treeFS != nil {
		defer func() { _ = prep.treeFS.Close() }()
	}
	if prep.oldTreeFS != nil {
		defer func() { _ = prep.oldTreeFS.Close() }()
	}

	if cbErr := validateWaveCircuitBreakers(prep); cbErr != nil {
		return protocol.Round1Result{}, cbErr
	}

	wave := o.executeLenses(ctx, &req, prep)
	reports, runSummaries, runWarnings := wave.reports, wave.summaries, wave.warnings
	if ctxErr := ctx.Err(); ctxErr != nil {
		return protocol.Round1Result{}, fmt.Errorf("round 1 canceled: %w", ctxErr)
	}
	captureLensReports(prep, prep.round, reports)
	warnings := slices.Concat(prep.warnings, runWarnings)
	lensRuns := slices.Concat(prep.skippedSummaries, runSummaries)

	if wave.budgetExceeded {
		return protocol.Round1Result{
			LensRuns:            lensRuns,
			Warnings:            warnings,
			ResolvedSpecPath:    prep.specDisc.ResolvedSpecPath,
			ResolvedSpecPaths:   slices.Clone(prep.specDisc.Paths),
			TotalInputTokens:    wave.inputTokens,
			TotalOutputTokens:   wave.outputTokens,
			BudgetExceeded:      true,
			BudgetExceededCause: protocol.EscalationReasonTokenBudgetExceeded,
			ContextCompileMs:    prep.contextCompileMs,
		}, nil
	}

	if len(prep.tasks) > 0 && len(reports) == 0 {
		return protocol.Round1Result{}, formatAllLensesFailedError(len(prep.tasks), runWarnings)
	}

	leadOut, leadTokens, leadOutputTokens, err := o.runLeadRound1(ctx, &req, prep, reports, lensRuns)
	if err != nil {
		return protocol.Round1Result{}, err
	}
	totalTokens := wave.inputTokens + leadTokens
	totalOutputTokens := wave.outputTokens + leadOutputTokens
	leadExceeded := req.MaxInputTokens > 0 && req.PriorInputTokens+totalTokens > req.MaxInputTokens

	return protocol.Round1Result{
		Output:            leadOut,
		LensRuns:          lensRuns,
		Warnings:          warnings,
		ResolvedSpecPath:  prep.specDisc.ResolvedSpecPath,
		ResolvedSpecPaths: slices.Clone(prep.specDisc.Paths),
		ResumeToken:       "",
		TotalInputTokens:  totalTokens,
		TotalOutputTokens: totalOutputTokens,
		ContextCompileMs:  prep.contextCompileMs,
		BudgetExceeded:    leadExceeded,
	}, nil
}

// ReplyRound builds the incremental Round 2..N Lead Reviewer prompt with the
// structured ledger, Author Agent responses, delta diff, net diff, and resume token.
func (o *Orchestrator) ReplyRound(ctx context.Context, req protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) { //nolint:gocritic // matches protocol.ReviewOrchestrator interface signature
	if strings.TrimSpace(req.RepoRoot) == "" {
		return protocol.ReplyRoundResult{}, errors.New("repo root is required")
	}
	repoRoot := filepath.Clean(req.RepoRoot)
	crHome, stateRoot, err := o.openStateRoot(ctx, repoRoot)
	if err != nil {
		return protocol.ReplyRoundResult{}, err
	}
	defer func() { _ = stateRoot.Close() }()

	cfg, err := o.effectiveConfig(crHome)
	if err != nil {
		return protocol.ReplyRoundResult{}, err
	}
	rec := telemetry.NewRecorder(stateRoot, cfg.Telemetry, o.noTelemetry, o.stderr, o.now)

	docs := memory.DiscoverCanonicalDocs(repoRoot)
	allPrecedents, _, precErr := memory.LoadPrecedents(stateRoot, repoRoot)
	if precErr != nil {
		return protocol.ReplyRoundResult{}, precErr
	}
	matchedPrecedents := matchPrecedentsForReplyRound(allPrecedents, &req)

	layout := stateRoot.Layout()
	readOnlyDirs := existingSessionDirs(&layout, req.SessionID)

	if req.VerificationOnly {
		replyVerify := o.maybeRunReplyVerification(ctx, rec, &req, &cfg)
		return protocol.ReplyRoundResult{
			Warnings:                       replyVerificationWarnings(&replyVerify),
			EmpiricalVerificationPerformed: replyVerificationExecuted(&replyVerify),
			EmpiricalVerificationPassed:    replyVerificationGreen(&replyVerify),
			EmpiricalFailure:               replyVerificationFailed(&replyVerify),
			EmpiricalFailureTargets:        empiricalFailureTargets(&replyVerify),
			PassedScopes:                   slices.Clone(replyVerify.PassedScopes),
			FailedScopes:                   slices.Clone(replyVerify.FailedScopes),
			UnattributedFailure:            replyVerify.UnattributedFailure,
		}, nil
	}

	var (
		replyVerify ReplyVerificationOutcome
		specOutcome replySpecOutcome
	)
	if len(req.SpecRerunPaths) > 0 {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			replyVerify = o.maybeRunReplyVerification(ctx, rec, &req, &cfg)
		}()
		go func() {
			defer wg.Done()
			specOutcome = o.runReplySpecRerun(ctx, rec, &req, &cfg, crHome, &docs, matchedPrecedents, readOnlyDirs)
		}()
		wg.Wait()
	} else {
		replyVerify = o.maybeRunReplyVerification(ctx, rec, &req, &cfg)
	}
	if replyVerify.Report != "" {
		req.EmpiricalTestReport = replyVerify.Report
	}
	warnings := replyVerificationWarnings(&replyVerify)
	if specOutcome.report != "" {
		req.SpecRerunReport = specOutcome.report
	}
	warnings = append(warnings, specOutcome.warnings...)

	plans := PlanLeadRound2Batches(&req, &docs, matchedPrecedents)
	if len(plans) == 0 {
		plans = []LeadRound2PromptPlan{{Prompt: "", BatchID: leadRound2DefaultBatchID}}
	}
	leadTimeout := cfg.LeadReviewer.Timeout.Std()
	if leadTimeout <= 0 {
		leadTimeout = config.DefaultLeadTimeout
	}
	capture := newReplayCapture(stateRoot, req.SessionID, &cfg, o)
	outcomes, totalInputTokens, totalOutputTokens := o.runLeadRound2BatchPlans(
		ctx, &cfg, &req, &docs, &replyVerify, repoRoot, readOnlyDirs, leadTimeout, capture, plans,
	)
	totalInputTokens += specOutcome.inputTokens
	totalOutputTokens += specOutcome.outputTokens
	firstSuccess, firstErr := collectLeadRound2Errors(req.Round, outcomes)
	merged, dropped := mergeLeadRound2BatchOutputs(&req, outcomes)
	if firstErr == nil {
		normalizeRound2Output(&merged, matchedPrecedents)
		remaining := max(0, AdvisorySessionCap-CountAdvisoryFindings(req.Findings))
		merged.DeltaNewFindings, dropped = TrimLeadDeltaFindingsAdvisories(merged.DeltaNewFindings, remaining)
	}
	o.recordLeadRound2Telemetry(rec, &cfg, &req, outcomes, dropped, firstSuccess)
	lensRuns := make([]protocol.LensRunSummary, 0, len(specOutcome.summaries))
	lensRuns = append(lensRuns, specOutcome.summaries...)
	if firstErr != nil {
		// Preserve consumed token totals (and warnings/lens runs) even when a
		// batch fails so the session ledger stays equal to runner telemetry.
		return protocol.ReplyRoundResult{
			LensRuns:                lensRuns,
			Warnings:                warnings,
			SpecRerunReport:         specOutcome.report,
			TotalInputTokens:        totalInputTokens,
			TotalOutputTokens:       totalOutputTokens,
			BudgetExceeded:          req.MaxInputTokens > 0 && req.PriorInputTokens+totalInputTokens > req.MaxInputTokens,
			EmpiricalFailure:        replyVerificationFailed(&replyVerify),
			EmpiricalFailureTargets: empiricalFailureTargets(&replyVerify),
			PassedScopes:            slices.Clone(replyVerify.PassedScopes),
			FailedScopes:            slices.Clone(replyVerify.FailedScopes),
			UnattributedFailure:     replyVerify.UnattributedFailure,
		}, firstErr
	}
	enforceReplyVerificationGates(rec, &req, &replyVerify, &merged)

	return protocol.ReplyRoundResult{
		Output:                         merged,
		LensRuns:                       lensRuns,
		Warnings:                       warnings,
		SpecRerunReport:                specOutcome.report,
		ResumeToken:                    "",
		TotalInputTokens:               totalInputTokens,
		TotalOutputTokens:              totalOutputTokens,
		BudgetExceeded:                 req.MaxInputTokens > 0 && req.PriorInputTokens+totalInputTokens > req.MaxInputTokens,
		EmpiricalVerificationPerformed: replyVerificationExecuted(&replyVerify),
		EmpiricalVerificationPassed:    replyVerificationGreen(&replyVerify),
		EmpiricalFailure:               replyVerificationFailed(&replyVerify),
		EmpiricalFailureTargets:        empiricalFailureTargets(&replyVerify),
		PassedScopes:                   slices.Clone(replyVerify.PassedScopes),
		FailedScopes:                   slices.Clone(replyVerify.FailedScopes),
		UnattributedFailure:            replyVerify.UnattributedFailure,
	}, nil
}

func replyVerificationWarnings(replyVerify *ReplyVerificationOutcome) []protocol.Warning {
	warnings := make([]protocol.Warning, 0, 1)
	if replyVerify != nil && replyVerify.EnvUnavailable {
		msg := strings.TrimSpace(replyVerify.Reason)
		if msg == "" {
			msg = "reply verification sandbox environment unavailable"
		}
		warnings = append(warnings, protocol.Warning{
			Code:    protocol.WarningVerificationEnvUnavailable,
			Message: msg,
			Lens:    lensIDVerification,
		})
	}
	return warnings
}

func replyVerificationExecuted(out *ReplyVerificationOutcome) bool {
	return out != nil && out.Status != "" && out.Status != ReplyVerifySkipped
}

func replyVerificationGreen(out *ReplyVerificationOutcome) bool {
	return replyVerificationExecuted(out) && out.Status == ReplyVerifyPassed && !out.HardFailure && !out.UnattributedFailure
}

// replyVerificationFailed reports whether verification produced an actual
// test/build failure. Environment-unavailable and skipped runs are not
// empirical failures.
func replyVerificationFailed(out *ReplyVerificationOutcome) bool {
	if out == nil {
		return false
	}
	if out.Status == ReplyVerifyEnvUnavailable || out.Status == ReplyVerifySkipped || out.Status == "" {
		return false
	}
	return out.HardFailure || out.Status == ReplyVerifyFailed || out.UnattributedFailure
}

func empiricalFailureTargets(out *ReplyVerificationOutcome) []string {
	if out == nil || !replyVerificationFailed(out) {
		return nil
	}
	if len(out.FailedScopes) > 0 {
		targets := make([]string, len(out.FailedScopes))
		copy(targets, out.FailedScopes)
		return targets
	}
	if out.UnattributedFailure || out.HardFailure || out.Status == ReplyVerifyFailed {
		return []string{"unattributed"}
	}
	return nil
}

func (o *Orchestrator) runLeadRound2BatchPlans(
	ctx context.Context,
	cfg *config.Config,
	req *protocol.ReplyRoundRequest,
	docs *memory.CanonicalDocs,
	replyVerify *ReplyVerificationOutcome,
	repoRoot string,
	readOnlyDirs []string,
	leadTimeout time.Duration,
	capture *replay.Capture,
	plans []LeadRound2PromptPlan,
) (outcomes []leadRound2ChunkOutcome, inputTokens, outputTokens int64) {
	outcomes = make([]leadRound2ChunkOutcome, 0, len(plans))
	for i := range plans {
		plan := &plans[i]
		outcome, planInput, planOutput := o.invokeLeadRound2Plan(
			ctx, cfg, req, docs, replyVerify, repoRoot, readOnlyDirs, leadTimeout, capture, plan, len(plans), i,
		)
		outcomes = append(outcomes, outcome)
		inputTokens += planInput
		outputTokens += planOutput
	}
	return outcomes, inputTokens, outputTokens
}

func (o *Orchestrator) invokeLeadRound2Plan(
	ctx context.Context,
	cfg *config.Config,
	req *protocol.ReplyRoundRequest,
	docs *memory.CanonicalDocs,
	replyVerify *ReplyVerificationOutcome,
	repoRoot string,
	readOnlyDirs []string,
	leadTimeout time.Duration,
	capture *replay.Capture,
	plan *LeadRound2PromptPlan,
	total, index int,
) (outcome leadRound2ChunkOutcome, inputTokens, outputTokens int64) {
	batchReq := replyBatchRoutingRequest(req, plan)
	tierRoute := selectReplyLeadRoute(cfg, batchReq, docs, replyVerify)
	outcome = leadRound2ChunkOutcome{
		plan:       *plan,
		runnerName: tierRoute.Runner,
		model:      tierRoute.Model,
		tier:       tierRoute.Tier,
		reason:     tierRoute.Reason,
		prompt:     plan.Prompt,
	}
	leadRunner, runnerErr := o.runnerFactory(tierRoute.Runner)
	if runnerErr != nil {
		outcome.runErr = fmt.Errorf("init lead reviewer runner %q: %w", tierRoute.Runner, runnerErr)
		return outcome, 0, 0
	}
	label := leadRound2BatchCaptureLabel(req, total, index)
	capture.WriteLeadInput(req.Round, label, plan.Prompt)
	schemaRes, runErr := runner.RunWithSchemaRetry(ctx, leadRunner, protocol.RunRequest{
		Role:             leadRoleName,
		WorkDir:          repoRoot,
		SandboxMode:      protocol.SandboxRepoReadOnly,
		ReadOnlyDirs:     readOnlyDirs,
		Prompt:           plan.Prompt,
		JSONSchema:       LeadRound2JSONSchema,
		ResumeToken:      "",
		Model:            tierRoute.Model,
		Effort:           replyRoundReasoningEffort(batchReq),
		MaxTurns:         plan.MaxTurns,
		DisableTools:     !plan.EnableTools,
		Timeout:          leadTimeout,
		Ephemeral:        true,
		CleanOrphanRetry: !cfg.Session.KeepRunnerSessions,
	})
	capture.WriteLeadOutput(req.Round, label, schemaRes.JSON)
	outcome.schemaRes = schemaRes
	outcome.runErr = runErr
	if runErr == nil {
		if unmarshalErr := json.Unmarshal(schemaRes.JSON, &outcome.output); unmarshalErr != nil {
			outcome.unmarshalErr = unmarshalErr
		} else {
			filterPendingFindingUpdatesForIDs(&outcome.output, plan.FindingIDs)
		}
	}
	return outcome, schemaRes.Tokens.InputTokens, schemaRes.Tokens.OutputTokens
}

func collectLeadRound2Errors(round int, outcomes []leadRound2ChunkOutcome) (firstSuccess int, firstErr error) {
	firstSuccess = -1
	for i := range outcomes {
		outcome := &outcomes[i]
		if outcome.runErr != nil && firstErr == nil {
			firstErr = fmt.Errorf("lead reviewer round %d failed: %w", round, outcome.runErr)
			continue
		}
		if outcome.unmarshalErr != nil && firstErr == nil {
			firstErr = fmt.Errorf("unmarshal lead reviewer round %d output: %w", round, outcome.unmarshalErr)
			continue
		}
		if outcome.runErr == nil && outcome.unmarshalErr == nil && firstSuccess < 0 {
			firstSuccess = i
		}
	}
	return firstSuccess, firstErr
}

func (o *Orchestrator) recordLeadRound2Telemetry(
	rec *telemetry.Recorder,
	cfg *config.Config,
	req *protocol.ReplyRoundRequest,
	outcomes []leadRound2ChunkOutcome,
	dropped, firstSuccess int,
) {
	for i := range outcomes {
		outcome := &outcomes[i]
		extra := &leadTelemetryExtra{TierReason: outcome.reason}
		if outcome.runErr == nil && outcome.unmarshalErr == nil {
			extra.AdvisoryDropped = intPtrValue(0)
			if i == firstSuccess {
				extra.AdvisoryDropped = intPtrValue(dropped)
			}
		}
		o.recordLeadTelemetry(rec, cfg, req.SessionID, req.Round, outcome.runnerName, outcome.model, outcome.prompt, &outcome.schemaRes, outcome.runErr, extra)
	}
}

type leadRound2ChunkOutcome struct {
	plan         LeadRound2PromptPlan
	output       protocol.LeadRound2Output
	runErr       error
	unmarshalErr error
	schemaRes    runner.SchemaRunResult
	prompt       string
	runnerName   string
	model        string
	tier         string
	reason       string
}

func leadRound2BatchCaptureLabel(req *protocol.ReplyRoundRequest, total, index int) string {
	if total <= 1 {
		if req != nil && req.IsFinalCheck {
			return leadRound2FinalBatchID
		}
		return ""
	}
	return fmt.Sprintf("batch-%d", index+1)
}

func replyBatchRoutingRequest(req *protocol.ReplyRoundRequest, plan *LeadRound2PromptPlan) *protocol.ReplyRoundRequest {
	if req == nil {
		return &protocol.ReplyRoundRequest{}
	}
	copied := *req
	if plan == nil {
		return &copied
	}
	ids := make(map[string]bool, len(plan.FindingIDs))
	for _, id := range plan.FindingIDs {
		ids[id] = true
	}
	findings := make([]protocol.Finding, 0, len(plan.FindingIDs))
	if plan.IsDeltaSweep && len(plan.FindingIDs) == 0 {
		findings = []protocol.Finding{}
	} else {
		for i := range req.Findings {
			f := &req.Findings[i]
			if ids[f.ID] {
				findings = append(findings, *f)
			}
		}
	}
	copied.Findings = findings
	responses := make([]protocol.FindingResponse, 0, len(req.Responses))
	for i := range req.Responses {
		if ids[req.Responses[i].FindingID] {
			responses = append(responses, req.Responses[i])
		}
	}
	copied.Responses = responses
	copied.DeltaDiff = plan.routeDeltaDiff
	if !plan.includeSpecRerun {
		copied.SpecRerunPaths = nil
		copied.SpecRerunReport = ""
	}
	return &copied
}

func filterPendingFindingUpdatesForIDs(out *protocol.LeadRound2Output, allowedIDs []string) {
	if out == nil || len(out.FindingUpdates) == 0 {
		return
	}
	allowed := make(map[string]bool, len(allowedIDs))
	for _, id := range allowedIDs {
		allowed[id] = true
	}
	kept := make([]protocol.LeadFindingUpdate, 0, len(out.FindingUpdates))
	for i := range out.FindingUpdates {
		if allowed[out.FindingUpdates[i].FindingID] {
			kept = append(kept, out.FindingUpdates[i])
		}
	}
	out.FindingUpdates = kept
}

func mergeLeadRound2BatchOutputs(
	req *protocol.ReplyRoundRequest,
	outcomes []leadRound2ChunkOutcome,
) (merged protocol.LeadRound2Output, dropped int) {
	return protocol.LeadRound2Output{
		FindingUpdates:        mergeLeadRound2FindingUpdates(req, outcomes),
		DeltaNewFindings:      mergeLeadRound2DeltaFindings(outcomes),
		SuppressedByPrecedent: mergeLeadRound2Suppressions(outcomes),
	}, 0
}

func mergeLeadRound2FindingUpdates(
	req *protocol.ReplyRoundRequest,
	outcomes []leadRound2ChunkOutcome,
) []protocol.LeadFindingUpdate {
	updateByID := make(map[string]protocol.LeadFindingUpdate)
	for i := range outcomes {
		outcome := &outcomes[i]
		if outcome.runErr != nil || outcome.unmarshalErr != nil {
			continue
		}
		for j := range outcome.output.FindingUpdates {
			update := outcome.output.FindingUpdates[j]
			if _, exists := updateByID[update.FindingID]; !exists {
				updateByID[update.FindingID] = update
			}
		}
	}
	merged := make([]protocol.LeadFindingUpdate, 0, len(updateByID))
	if req != nil {
		for i := range req.Findings {
			if update, ok := updateByID[req.Findings[i].ID]; ok {
				merged = append(merged, update)
				delete(updateByID, req.Findings[i].ID)
			}
		}
	}
	remainingIDs := make([]string, 0, len(updateByID))
	for id := range updateByID {
		remainingIDs = append(remainingIDs, id)
	}
	slices.Sort(remainingIDs)
	for _, id := range remainingIDs {
		merged = append(merged, updateByID[id])
	}
	return merged
}

func mergeLeadRound2DeltaFindings(outcomes []leadRound2ChunkOutcome) []protocol.LeadDeltaFinding {
	merged := make([]protocol.LeadDeltaFinding, 0)
	seen := make(map[string]bool)
	for i := range outcomes {
		outcome := &outcomes[i]
		if outcome.runErr != nil || outcome.unmarshalErr != nil {
			continue
		}
		for j := range outcome.output.DeltaNewFindings {
			finding := outcome.output.DeltaNewFindings[j]
			if strings.TrimSpace(finding.LensTier) == "" && strings.TrimSpace(outcome.tier) != "" {
				finding.LensTier = outcome.tier
			}
			normalizeLeadDeltaFindingFields(&finding)
			key := leadDeltaFindingDedupeKey(&finding)
			if seen[key] {
				continue
			}
			seen[key] = true
			merged = append(merged, finding)
		}
	}
	return merged
}

func mergeLeadRound2Suppressions(outcomes []leadRound2ChunkOutcome) []protocol.SuppressedFinding {
	merged := make([]protocol.SuppressedFinding, 0)
	seen := make(map[string]bool)
	for i := range outcomes {
		outcome := &outcomes[i]
		if outcome.runErr != nil || outcome.unmarshalErr != nil {
			continue
		}
		for j := range outcome.output.SuppressedByPrecedent {
			sup := outcome.output.SuppressedByPrecedent[j]
			key := fmt.Sprintf("%s|%s|%s|%d|%d|%s", sup.PrecedentID, sup.Lens, sup.File, sup.StartLine, sup.EndLine, sup.Reason)
			if seen[key] {
				continue
			}
			seen[key] = true
			merged = append(merged, sup)
		}
	}
	return merged
}

func normalizeLeadDeltaFindingFields(f *protocol.LeadDeltaFinding) {
	if f == nil {
		return
	}
	if f.Lenses == nil {
		f.Lenses = []string{}
	}
	f.Title = normalizeLeadFindingTitle(f.Title)
	f.Summary = normalizeLeadFindingSummary(f.Summary)
	f.VerificationLevel, f.RequiresVerification = protocol.NormalizeVerification(f.VerificationLevel, f.RequiresVerification)
}

func leadDeltaFindingDedupeKey(f *protocol.LeadDeltaFinding) string {
	if f == nil {
		return ""
	}
	return fmt.Sprintf("%s|%d|%d|%s", normalizeRepoPath(f.File), f.StartLine, f.EndLine, normalizeLeadFindingTitle(f.Title))
}

var deletedTestDeclRE = regexp.MustCompile(`^\s*(?:func\s+Test\w*\s*\(|(?:async\s+)?def\s+test_\w*\s*\(|#\[(?:tokio::|async_std::)?test\b|(?:it|test)\s*\()`)

func hasRebutResponse(responses []protocol.FindingResponse) bool {
	for i := range responses {
		if responses[i].Action == protocol.ReplyActionRebut {
			return true
		}
	}
	return false
}

func hasActiveHeavyFinding(findings []protocol.Finding, cfg *config.Config) bool {
	for i := range findings {
		finding := &findings[i]
		if finding.Status.IsClosed() || finding.Severity != protocol.SeverityBlocking {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(finding.LensTier), pricing.TierHeavy) {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(finding.LensTier), pricing.TierLight) {
			continue
		}
		for _, lensID := range finding.Lenses {
			tier := config.LensTier(lensID, "")
			if cfg != nil {
				if lensCfg, ok := cfg.Lenses[lensID]; ok {
					tier = config.LensTier(lensID, lensCfg.Tier)
				}
			}
			if tier == pricing.TierHeavy {
				return true
			}
		}
	}
	return false
}

func deltaTouchesTier0(repoRoot, deltaDiff string) bool {
	slicesList := diffpack.SplitUnifiedDiff(deltaDiff, nil)
	for i := range slicesList {
		if classifyShardTier(repoRoot, slicesList[i].Path, slicesList[i].RawPatch) == 0 {
			return true
		}
	}
	return false
}

func deltaHasArchSignals(repoRoot, deltaDiff string, docs *memory.CanonicalDocs) bool {
	if strings.TrimSpace(deltaDiff) == "" {
		return false
	}
	manifest := BuildDiffManifest(deltaDiff, nil)
	return AnalyzeArchitecture(repoRoot, deltaDiff, &manifest, nil, docs).Active
}

func deltaDeletesTests(deltaDiff string) bool {
	if strings.TrimSpace(deltaDiff) == "" {
		return false
	}
	manifest := BuildDiffManifest(deltaDiff, nil)
	for i := range manifest.Files {
		if manifest.Files[i].Status == "D" && diffpack.IsTestCodePath(manifest.Files[i].Path) {
			return true
		}
	}
	var curPath string
	var removed []string
	addedSet := make(map[string]bool)
	for line := range strings.SplitSeq(deltaDiff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			_, newP := diffpack.ParseGitDiffPaths(line)
			curPath = newP
			continue
		}
		if !diffpack.IsTestCodePath(curPath) || strings.HasPrefix(line, tripleDash) || strings.HasPrefix(line, "+++") {
			continue
		}
		if strings.HasPrefix(line, "-") {
			decl := strings.TrimSpace(line[1:])
			if deletedTestDeclRE.MatchString(decl) {
				removed = append(removed, decl)
			}
		} else if strings.HasPrefix(line, "+") {
			decl := strings.TrimSpace(line[1:])
			if deletedTestDeclRE.MatchString(decl) {
				addedSet[decl] = true
			}
		}
	}
	for _, decl := range removed {
		if !addedSet[decl] {
			return true
		}
	}
	return false
}

func (o *Orchestrator) maybeRunReplyVerification(
	ctx context.Context,
	rec *telemetry.Recorder,
	req *protocol.ReplyRoundRequest,
	cfg *config.Config,
) ReplyVerificationOutcome {
	if o.verificationRunner == nil || req.NoExecVerify || strings.TrimSpace(req.TreeSHA) == "" {
		return ReplyVerificationOutcome{Status: ReplyVerifySkipped}
	}
	if vCfg, ok := cfg.Lenses[lensIDVerification]; ok && !vCfg.Enabled {
		return ReplyVerificationOutcome{Status: ReplyVerifySkipped}
	}
	findingFiles, needsRun := collectReplyVerifyFiles(req)
	if !needsRun {
		return ReplyVerificationOutcome{Status: ReplyVerifySkipped}
	}
	testDiff := req.TestVerifyDiff
	if strings.TrimSpace(testDiff) == "" {
		testDiff = req.DeltaDiff
	}
	manifest := BuildDiffManifest(testDiff, nil)
	changedFiles := make([]string, 0, len(manifest.Files))
	for i := range manifest.Files {
		if manifest.Files[i].Path != "" {
			changedFiles = append(changedFiles, manifest.Files[i].Path)
		}
	}
	outcome := o.verificationRunner.RunReplyVerification(ctx, &ReplyVerificationRequest{
		RepoRoot:     filepath.Clean(req.RepoRoot),
		SessionID:    req.SessionID,
		Round:        req.Round,
		TreeSHA:      req.TreeSHA,
		TestDiff:     testDiff,
		ChangedFiles: changedFiles,
		FindingFiles: findingFiles,
		TargetScopes: slices.Clone(req.EmpiricalFailureTargets),
		Config:       cfg.Verification,
	})
	status := telemetry.RunnerStatusOK
	errCode := ""
	switch outcome.Status {
	case ReplyVerifyPassed:
	case ReplyVerifyEnvUnavailable:
		status = telemetry.RunnerStatusEnvUnavailable
		errCode = protocol.WarningVerificationEnvUnavailable
	case ReplyVerifyFailed:
		status = telemetry.RunnerStatusError
		errCode = string(telemetry.GuardrailEmpiricalTestFailed)
	case ReplyVerifySkipped:
		status = telemetry.RunnerStatusSkipped
	}
	rec.RecordRunnerInvocation(req.SessionID, req.Round, &telemetry.RunnerInvocationPayload{
		Role:            "verification_reply",
		LensSource:      telemetry.LensSourceNA,
		SandboxMode:     protocol.SandboxEphemeralWorktreeExec,
		Status:          status,
		SkipOrErrorCode: errCode,
		DurationMs:      elapsedMs(outcome.Duration),
		OutputBytes:     int64(len(outcome.Report)),
	})
	return outcome
}

func collectReplyVerifyFiles(req *protocol.ReplyRoundRequest) (findingFiles []string, needsRun bool) {
	findingByID := make(map[string]*protocol.Finding, len(req.Findings))
	for i := range req.Findings {
		findingByID[req.Findings[i].ID] = &req.Findings[i]
	}
	needsRun = req.IsFinalCheck || req.ForceEmpiricalVerification || req.VerificationOnly
	for i := range req.Responses {
		resp := &req.Responses[i]
		if resp.Action != protocol.ReplyActionFix {
			continue
		}
		f := findingByID[resp.FindingID]
		if f == nil {
			continue
		}
		lvl, _ := protocol.NormalizeVerification(f.VerificationLevel, f.RequiresVerification)
		if lvl == protocol.VerificationLevelNone {
			continue
		}
		needsRun = true
		if f.File != "" {
			findingFiles = append(findingFiles, f.File)
		}
	}
	return findingFiles, needsRun
}

func enforceReplyVerificationGates(
	rec *telemetry.Recorder,
	req *protocol.ReplyRoundRequest,
	verifyOut *ReplyVerificationOutcome,
	out *protocol.LeadRound2Output,
) {
	findingByID := make(map[string]*protocol.Finding, len(req.Findings))
	for i := range req.Findings {
		findingByID[req.Findings[i].ID] = &req.Findings[i]
	}
	respByID := make(map[string]*protocol.FindingResponse, len(req.Responses))
	for i := range req.Responses {
		respByID[req.Responses[i].FindingID] = &req.Responses[i]
	}
	for i := range out.FindingUpdates {
		upd := &out.FindingUpdates[i]
		if upd.NextStatus != protocol.FindingStatusFixed {
			continue
		}
		resp := respByID[upd.FindingID]
		f := findingByID[upd.FindingID]
		if resp == nil || f == nil || resp.Action != protocol.ReplyActionFix {
			continue
		}
		lvl, _ := protocol.NormalizeVerification(f.VerificationLevel, f.RequiresVerification)
		unverifiedReason := ""
		if resp.Verification != nil {
			unverifiedReason = strings.TrimSpace(resp.Verification.UnverifiedReason)
		}
		if lvl == protocol.VerificationLevelNewRegressionTest && !req.FindingTestTouched[f.ID] && unverifiedReason == "" {
			upd.NextStatus = protocol.FindingStatusPartial
			upd.ReviewerNote = appendNote(upd.ReviewerNote, "missing regression test: verification_level=new_regression_test requires adding/extending a test covering the bug trigger (or providing verification.unverified_reason).")
			rec.RecordGuardrail(req.SessionID, req.Round, telemetry.GuardrailPayload{
				Guardrail: telemetry.GuardrailMissingRegressionTest,
				FindingID: f.ID,
				Count:     1,
			})
			continue
		}
		if lvl != protocol.VerificationLevelNone && replyVerificationStructured(verifyOut) &&
			(verifyOut.UnattributedFailure || !verificationScopesPassed(verifyOut, f)) {
			upd.NextStatus = protocol.FindingStatusPartial
			upd.ReviewerNote = appendNote(upd.ReviewerNote, "empirical sandbox test run failed; target verification scopes are not explicitly green (unattributed or failed test/build scope).")
			rec.RecordGuardrail(req.SessionID, req.Round, telemetry.GuardrailPayload{
				Guardrail: telemetry.GuardrailEmpiricalTestFailed,
				FindingID: f.ID,
				Count:     1,
			})
		}
	}
}

func replyVerificationStructured(out *ReplyVerificationOutcome) bool {
	return out != nil && out.Status != "" && out.Status != ReplyVerifySkipped
}

// VerificationScopeForFile maps a repository file path to its verification
// scope: the package directory for Go files (and the containing directory for
// other languages), normalized without a leading "./".
func VerificationScopeForFile(file string) string {
	norm := normalizeRepoPath(file)
	if norm == "" {
		return ""
	}
	dir := path.Dir(norm)
	if dir == "" || dir == "." || dir == "/" {
		return "."
	}
	return dir
}

// VerificationScopesForFinding returns the target file scope and paired test
// scope for a Finding. Go tests are co-located in the same package directory.
// Non-Go source files map to conventional test directories (tests/ for
// Python/Rust integration layouts, __tests__/ for JS/TS); unparseable or
// unconventional layouts remain fail-closed partial.
func VerificationScopesForFinding(f *protocol.Finding) (target, paired string) {
	if f == nil {
		return "", ""
	}
	norm := normalizeRepoPath(f.File)
	target = VerificationScopeForFile(norm)
	paired = pairedTestScopeForFile(norm, target)
	return target, paired
}

func pairedTestScopeForFile(norm, target string) string {
	if norm == "" {
		return ""
	}
	if target == "" {
		target = "."
	}
	if isVerificationTestPath(norm) {
		return target
	}
	switch strings.ToLower(path.Ext(norm)) {
	case ".go":
		return target
	case ".py":
		return verificationTestsScope
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		if target == "." {
			return "__tests__"
		}
		return path.Join(target, "__tests__")
	case ".rs":
		dir := path.Dir(norm)
		if before, after, ok := strings.CutLast(dir, "/src"); ok && before != "" && after == "" {
			return path.Join(before, verificationTestsScope)
		}
		return verificationTestsScope
	default:
		return target
	}
}

func isVerificationTestPath(norm string) bool {
	lower := strings.ToLower(norm)
	base := path.Base(lower)
	if strings.HasSuffix(base, "_test.go") ||
		strings.HasPrefix(base, "test_") ||
		strings.HasSuffix(base, "_test.py") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") ||
		strings.HasSuffix(base, "_test.rs") {
		return true
	}
	for seg := range strings.SplitSeq(path.Dir(lower), "/") {
		if seg == "test" || seg == verificationTestsScope || seg == "__tests__" {
			return true
		}
	}
	return false
}

func trimmedSourceDir(norm string) string {
	dir := path.Dir(strings.ToLower(norm))
	if dir == "src" {
		return "."
	}
	if trimmed, ok := strings.CutPrefix(dir, "src/"); ok {
		return trimmed
	}
	return dir
}

func pairedTestScopeAlternatives(f *protocol.Finding) []string {
	if f == nil {
		return nil
	}
	norm := normalizeRepoPath(f.File)
	target, paired := VerificationScopesForFinding(f)
	if paired == "" {
		return nil
	}
	if isVerificationTestPath(norm) || strings.HasSuffix(strings.ToLower(norm), ".go") {
		return []string{paired}
	}
	seen := map[string]bool{paired: true}
	out := []string{paired}
	add := func(scope string) {
		scope = normalizeRepoPath(scope)
		if scope == "" || seen[scope] {
			return
		}
		seen[scope] = true
		out = append(out, scope)
	}
	dir := trimmedSourceDir(norm)
	if dir == "" || dir == "." {
		add(verificationTestsScope)
		add("__tests__")
	} else {
		add(path.Join(verificationTestsScope, dir))
		add(path.Join(target, verificationTestsScope))
		add(path.Join(target, "__tests__"))
	}
	if strings.HasSuffix(strings.ToLower(norm), ".rs") {
		add(verificationTestsScope)
	}
	return out
}

// VerificationScopesPassed reports whether all required target and paired test
// scopes for f are explicitly green in out.
func VerificationScopesPassed(out *ReplyVerificationOutcome, f *protocol.Finding) bool {
	return verificationScopesPassed(out, f)
}

func verificationScopesPassed(out *ReplyVerificationOutcome, f *protocol.Finding) bool {
	if out == nil {
		return false
	}
	target, paired := VerificationScopesForFinding(f)
	if target == "" {
		return false
	}
	passed := make(map[string]bool, len(out.PassedScopes))
	for _, scope := range out.PassedScopes {
		passed[strings.TrimSpace(scope)] = true
	}
	failed := make(map[string]bool, len(out.FailedScopes))
	for _, scope := range out.FailedScopes {
		failed[strings.TrimSpace(scope)] = true
	}
	if !passed[target] || failed[target] {
		return false
	}
	if paired == target {
		return true
	}
	for _, cand := range pairedTestScopeAlternatives(f) {
		if passed[cand] && !failed[cand] {
			return true
		}
	}
	return false
}

func appendNote(base, extra string) string {
	trimmed := strings.TrimSpace(base)
	if trimmed == "" {
		return extra
	}
	return trimmed + " | " + extra
}

//nolint:gocognit,gocyclo // Round 1 preparation composes discovery, packing, and routing
func (o *Orchestrator) prepareRound1(ctx context.Context, req *protocol.Round1Request) (*round1Prep, error) {
	repoRoot := filepath.Clean(req.RepoRoot)
	crHome, stateRoot, err := o.openStateRoot(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	closeOnErr := true
	defer func() {
		if closeOnErr {
			_ = stateRoot.Close()
		}
	}()
	var treeFS *snapshot.TreeFS
	if looksLikeGitObjectSHA(req.TreeSHA) {
		treeFS, err = openRound1TreeFS(ctx, repoRoot, req.TreeSHA)
		if err != nil {
			return nil, err
		}
	}
	oldTreeFS := openRound1OldTreeFS(ctx, repoRoot, req.BaseTreeSHA, req.TreeSHA)
	closeTreeOnErr := true
	defer func() {
		if closeTreeOnErr && treeFS != nil {
			_ = treeFS.Close()
		}
		if closeTreeOnErr && oldTreeFS != nil {
			_ = oldTreeFS.Close()
		}
	}()

	cfg, err := o.effectiveConfig(crHome)
	if err != nil {
		return nil, err
	}
	if req.Style {
		if l, ok := cfg.Lenses[lensIDSimplification]; ok {
			l.Enabled = true
			cfg.Lenses[lensIDSimplification] = l
		}
	}
	rec := telemetry.NewRecorder(stateRoot, cfg.Telemetry, o.noTelemetry, o.stderr, o.now)

	lenses, err := lens.ResolveAll(repoRoot, o.homeDir, crHome, &cfg)
	if err != nil {
		return nil, err
	}

	docs := memory.DiscoverCanonicalDocs(repoRoot)
	allPrecedents, precWarnings, err := memory.LoadPrecedents(stateRoot, repoRoot)
	if err != nil {
		return nil, err
	}
	matched := memory.MatchPrecedents(allPrecedents, req.ChangedFiles)

	effRound := req.Round
	if effRound <= 0 {
		effRound = 1
	}
	specDisc := DiscoverSpecs(ctx, repoRoot, req.BaseRef, req.SpecPath, cfg.SpecPaths, req.ChangedFiles)
	warnings := make([]protocol.Warning, 0, len(precWarnings)+1)
	warnings = append(warnings, precWarnings...)
	if !specDisc.Found && specDisc.Warning != nil {
		warnings = append(warnings, *specDisc.Warning)
		rec.RecordGuardrail(req.SessionID, effRound, telemetry.GuardrailPayload{
			Guardrail: telemetry.GuardrailSpecSourceNotFound,
			Count:     1,
		})
	}

	layout := stateRoot.Layout()
	manifest := BuildDiffManifest(req.NetDiff, req.ChangedFiles)
	securitySignals := AnalyzeSecuritySignals(req.NetDiff, req.ChangedFiles)
	archAnalysis := AnalyzeArchitecture(repoRoot, req.NetDiff, &manifest, specDisc.Paths, &docs)
	sessionDir := filepath.Join(layout.WorktreeStateDir, sessionsDirName, req.SessionID)
	patchPath := req.PatchPath
	if patchPath == "" && req.SessionID != "" {
		patchPath = filepath.Join(sessionDir, "round-1.patch")
	}

	repoCtx := RepoContextSummary{
		CanonicalDocs:     docs,
		LinterConfigs:     DetectLinterConfigs(repoRoot),
		TrustBoundary:     BuildProjectTrustBoundary(repoRoot, &docs),
		CommitLog:         readCommitLog(ctx, repoRoot, req.BaseRef),
		SpecPaths:         specDisc.Paths,
		MatchedPrecedents: matched,
		DiffManifest:      manifest,
		Architecture:      archAnalysis,
		PatchPath:         patchPath,
		BaseRef:           req.BaseRef,
		RepoRoot:          repoRoot,
		NetDiff:           req.NetDiff,
		SecuritySignals:   securityDomainNames(securitySignals),
	}
	compileStart := o.now()
	packedArch := BuildArchitectureDiffPackForModel(&repoCtx, resolvedArchitectureModel(lenses, &cfg))
	repoCtx.ArchPackedDiff = &packedArch
	specModel := resolvedSpecLensModel(lenses)
	if strings.TrimSpace(specModel) == "" {
		specModel = cfg.Lenses[lensIDSpec].Model
	}
	var specSrc fs.FS
	if treeFS != nil {
		specSrc = treeFS
	} else {
		specSrc = os.DirFS(repoRoot)
	}
	populateWaveGlobalHeader(&repoCtx, specSrc)
	stdAuthBlock, stdOmitted := BuildStandardsAuthorityDocsBlock(specSrc, repoRoot, &docs, maxStandardsAuthorityDocsBytes)
	repoCtx.StandardsAuthorityBlock = stdAuthBlock
	repoCtx.StandardsOmittedAuthorityDocs = stdOmitted
	repoCtx.StandardsAuthorityPrepared = true
	specDocsBlock, omittedSpecDocs, specDocsComplete, specDocsBytes := BuildSpecDocsBlock(specSrc, specDisc.Paths, specModel)
	repoCtx.SpecDocsBlock = specDocsBlock
	repoCtx.OmittedSpecDocs = omittedSpecDocs
	repoCtx.SpecDocsComplete = specDocsComplete
	repoCtx.SpecDocsBytes = specDocsBytes
	repoCtx.SpecDocsOmitted = len(omittedSpecDocs)
	specDiff := BuildProgressiveSpecDiff(req.NetDiff, inlineCapForModel(specModel))
	repoCtx.SpecInlineDiff = specDiff.Body
	repoCtx.SpecDiffComplete = specDiff.Complete
	repoCtx.SpecDiffUnexpanded = specDiff.Pointers

	var shardSrc fs.FS
	if treeFS != nil {
		shardSrc = treeFS
	} else {
		shardSrc = os.DirFS(repoRoot)
	}
	counts := CountWaveFiles(repoRoot, req.NetDiff, req.ChangedFiles)
	route := computeWaveRoute(lenses, &cfg, counts, archAnalysis.Active, specDisc.Found, req.ChangedFiles, shardSrc, repoRoot, req.NetDiff)
	if route.Branch == 3 || route.Branch == 4 || route.Branch == 5 {
		diag := CollectStaticDiagnostics(ctx, repoRoot, req.ChangedFiles)
		repoCtx.StaticDiagnostics = diag.Block
		repoCtx.StaticDiagnosticsDigest = diag.Digest
	}
	var shards []ReviewShard
	var wavePlan WaveShardPlan
	switch route.Branch {
	case 4:
		patch, files, eff := nonTier3PatchAndCompiledEff(shardSrc, repoRoot, req.NetDiff, req.ChangedFiles, route.HeavyProfile.HardBytes)
		pack := ctxpack.Compile(shardSrc, patch, max(1, route.HeavyProfile.HardBytes))
		shards = []ReviewShard{{Index: 1, Tier: 1, Files: files, Patch: patch, EffBytes: eff, Pool: tierNameHeavy, Pack: &pack}}
		wavePlan = PlanWaveShards(shardSrc, repoRoot, req.NetDiff, req.ChangedFiles, cfg.Session, lenses, cfg.Models.Heavy.Model, cfg.Models.Light.Model)
	case 3, 5:
		wavePlan = PlanWaveShards(shardSrc, repoRoot, req.NetDiff, req.ChangedFiles, cfg.Session, lenses, cfg.Models.Heavy.Model, cfg.Models.Light.Model)
		shards = wavePlan.Shards
	default:
		shards = PlanShardsForLenses(shardSrc, repoRoot, req.NetDiff, req.ChangedFiles, cfg.Session, lenses)
	}
	contextCompileMs := elapsedMs(o.now().Sub(compileStart))
	shardPatchPaths := writeShardPatches(stateRoot, &layout, req.SessionID, shards, patchPath)
	ckpt := openWaveCheckpoint(stateRoot, req.TreeSHA, req.BaseTreeSHA, allPrecedents, &cfg, req.NoCache)
	capture := newReplayCapture(stateRoot, req.SessionID, &cfg, o)

	prep := &round1Prep{
		repoRoot:              repoRoot,
		round:                 effRound,
		layout:                layout,
		stateRoot:             stateRoot,
		cfg:                   cfg,
		rec:                   rec,
		sessionDir:            sessionDir,
		canonicalDocs:         docs,
		allPrecedents:         allPrecedents,
		matchedPrecedents:     matched,
		specDisc:              specDisc,
		manifest:              manifest,
		repoCtx:               repoCtx,
		shards:                shards,
		shardPatchPaths:       shardPatchPaths,
		treeFS:                treeFS,
		oldTreeFS:             oldTreeFS,
		contextCompileMs:      contextCompileMs,
		ckpt:                  ckpt,
		replay:                capture,
		warnings:              warnings,
		lensTiers:             resolvedLensTierMap(lenses),
		simplificationEnabled: simplificationLensEnabled(lenses),
		securitySignals:       securitySignals,
		route:                 route,
		wavePlan:              wavePlan,
	}
	prep.tasks, prep.skippedSummaries = o.buildWaveTasks(prep, req, lenses, specDisc.Found, archAnalysis.Active)
	closeOnErr = false
	closeTreeOnErr = false
	return prep, nil
}

func openRound1TreeFS(ctx context.Context, repoRoot, treeSHA string) (*snapshot.TreeFS, error) {
	opened, err := snapshot.OpenTreeFS(ctx, repoRoot, treeSHA)
	if err != nil {
		return nil, fmt.Errorf("open snapshot TreeFS for %s: %w", treeSHA, err)
	}
	return opened, nil
}

func openRound1OldTreeFS(ctx context.Context, repoRoot, baseTreeSHA, treeSHA string) *snapshot.TreeFS {
	if !looksLikeGitObjectSHA(baseTreeSHA) || strings.TrimSpace(baseTreeSHA) == strings.TrimSpace(treeSHA) {
		return nil
	}
	opened, err := snapshot.OpenTreeFS(ctx, repoRoot, baseTreeSHA)
	if err != nil {
		return nil
	}
	return opened
}

func writeShardPatches(stateRoot *statefs.RepoRoot, layout *statefs.Layout, sessionID string, shards []ReviewShard, fallbackPatchPath string) map[int]string {
	out := make(map[int]string, len(shards))
	if stateRoot == nil || sessionID == "" {
		for i := range shards {
			out[shards[i].Index] = fallbackPatchPath
		}
		return out
	}
	for i := range shards {
		s := &shards[i]
		fileName := fmt.Sprintf("round-1.shard-%d.patch", s.Index)
		rel := path.Join(stateRoot.WorktreeRel(sessionsDirName, sessionID), fileName)
		if err := stateRoot.WriteFileAtomic(rel, []byte(s.Patch), 0o600); err == nil {
			out[s.Index] = filepath.Join(layout.RepoStateDir, filepath.FromSlash(rel))
		} else {
			out[s.Index] = fallbackPatchPath
		}
	}
	return out
}

func (o *Orchestrator) buildWaveTasks(
	prep *round1Prep,
	req *protocol.Round1Request,
	lenses []lens.ResolvedLens,
	specFound bool,
	archActive bool,
) (tasks []waveTask, skipped []protocol.LensRunSummary) {
	if prep != nil && prep.route.Branch != 0 {
		return o.buildRoutedWaveTasks(prep, req, lenses, specFound, archActive)
	}
	return o.buildLegacyWaveTasks(prep, req, lenses, specFound, archActive)
}

func (o *Orchestrator) buildLegacyWaveTasks(
	prep *round1Prep,
	req *protocol.Round1Request,
	lenses []lens.ResolvedLens,
	specFound bool,
	archActive bool,
) (tasks []waveTask, skipped []protocol.LensRunSummary) {
	skipped = make([]protocol.LensRunSummary, 0)
	nonTier3 := hasNonTier3Shards(prep.shards)

	for i := range lenses {
		l := &lenses[i]
		if !l.Enabled {
			skipped = appendSkippedLens(prep, req, skipped, l, skipReasonDisabled)
			continue
		}
		if isGlobalWaveLens(l.ID) {
			reason := o.globalLensSkipReason(l, req, specFound, archActive)
			if reason != "" {
				skipped = appendSkippedLens(prep, req, skipped, l, reason)
				continue
			}
			if l.ID == lensIDArchitecture {
				archCtxs := buildArchShardContextsForModel(prep, l.Model)
				prep.archPlannedShardCount = len(archCtxs)
				for k := range archCtxs {
					ctxCopy := archCtxs[k]
					tasks = append(tasks, waveTask{lens: *l, repoCtx: &ctxCopy})
				}
				continue
			}
			tasks = append(tasks, waveTask{lens: *l, repoCtx: &prep.repoCtx})
			continue
		}
		if len(prep.shards) == 0 {
			reason := nonGlobalNoShardSkipReason(prep, l, req)
			if reason != "" {
				skipped = appendSkippedLens(prep, req, skipped, l, reason)
				continue
			}
			tasks = append(tasks, waveTask{lens: *l, repoCtx: &prep.repoCtx})
		}
	}
	if len(prep.shards) > 0 {
		tasks, skipped = appendShardedStaticWaveTasks(prep, req, lenses, nonTier3, tasks, skipped)
	}
	return tasks, skipped
}

// appendShardedStaticWaveTasks enqueues active static lenses Shard-Major so all
// lenses reviewing the same shard execute back-to-back while its <cr_shard_context>
// stays hot in provider KV prefix cache.
func appendShardedStaticWaveTasks(
	prep *round1Prep,
	req *protocol.Round1Request,
	lenses []lens.ResolvedLens,
	nonTier3 bool,
	tasks []waveTask,
	skipped []protocol.LensRunSummary,
) ([]waveTask, []protocol.LensRunSummary) {
	for j := range prep.shards {
		s := &prep.shards[j]
		var baseScoped RepoContextSummary
		baseReady := false
		for i := range lenses {
			l := &lenses[i]
			if !l.Enabled || isGlobalWaveLens(l.ID) {
				continue
			}
			reason := nonGlobalShardSkipReason(prep, l, s, nonTier3)
			if reason != "" {
				skipped = appendSkippedLens(prep, req, skipped, l, reason)
				continue
			}
			if !baseReady {
				baseScoped = buildShardRepoContext(prep, s, len(prep.shards))
				baseReady = true
			}
			scoped := baseScoped
			tasks = append(tasks, waveTask{lens: *l, shard: s, repoCtx: &scoped})
		}
	}
	return tasks, skipped
}

func appendSkippedLens(
	prep *round1Prep,
	req *protocol.Round1Request,
	skipped []protocol.LensRunSummary,
	l *lens.ResolvedLens,
	reason string,
) []protocol.LensRunSummary {
	skipped = append(skipped, protocol.LensRunSummary{
		Lens:           l.ID,
		Status:         "skipped",
		ResolvedSource: l.ResolvedSource,
		SkipReason:     reason,
	})
	prep.rec.RecordRunnerInvocation(req.SessionID, prep.round, &telemetry.RunnerInvocationPayload{
		Role:            l.ID,
		LensSource:      toTelemetryLensSource(l.ResolvedSource),
		SandboxMode:     l.SandboxMode,
		Runner:          l.Runner,
		Model:           l.Model,
		Status:          telemetry.RunnerStatusSkipped,
		SkipOrErrorCode: reason,
		SecuritySignals: securitySignalsForReport(&prep.repoCtx),
	})
	return skipped
}

func nonGlobalNoShardSkipReason(prep *round1Prep, l *lens.ResolvedLens, req *protocol.Round1Request) string {
	if !lens.ShouldActivate(l, req.ChangedFiles) {
		if l.ID == lensIDSecurity && prep != nil && prep.securitySignals.Active {
			return standardsShardSkipReason(l, prep, req.ChangedFiles)
		}
		return skipReasonPathFilter
	}
	return standardsShardSkipReason(l, prep, req.ChangedFiles)
}

func nonGlobalShardSkipReason(prep *round1Prep, l *lens.ResolvedLens, s *ReviewShard, nonTier3 bool) string {
	if reason := shardLensSkipReason(l, s, nonTier3); reason != "" {
		if l.ID != lensIDSecurity || prep == nil || !prep.securitySignals.Active || reason != skipReasonPathFilter {
			return reason
		}
	}
	return standardsShardSkipReason(l, prep, s.Files)
}

func simplificationLensEnabled(lenses []lens.ResolvedLens) bool {
	for i := range lenses {
		if lenses[i].ID == lensIDSimplification && lenses[i].Enabled {
			return true
		}
	}
	return false
}

// standardsShardSkipReason implements the exact zero-documented-standards skip
// matrix: skip only when repo-level CanonicalDocs is empty, the current shard
// matches no rule Precedent, and simplification is enabled.
func standardsShardSkipReason(l *lens.ResolvedLens, prep *round1Prep, shardFiles []string) string {
	if l == nil || l.ID != lensIDStandards || prep == nil {
		return ""
	}
	if prep.canonicalDocs.HasExplicitStandards() {
		return ""
	}
	if shardMatchesRulePrecedent(prep.allPrecedents, shardFiles) {
		return ""
	}
	return skipReasonNoDocumentedStandards
}

func shardMatchesRulePrecedent(precedents []memory.Precedent, shardFiles []string) bool {
	matched := memory.MatchPrecedents(precedents, shardFiles)
	for i := range matched {
		if matched[i].Kind == protocol.PrecedentKindRule {
			return true
		}
	}
	return false
}

func isGlobalWaveLens(id string) bool {
	return id == lensIDSpec || id == lensIDVerification || id == lensIDArchitecture
}

func (o *Orchestrator) globalLensSkipReason(l *lens.ResolvedLens, req *protocol.Round1Request, specFound, archActive bool) string {
	switch {
	case l.ID == lensIDSpec && !specFound:
		return protocol.WarningSpecSourceNotFound
	case l.ID == lensIDArchitecture && !l.Always && len(l.Paths) == 0 && !archActive:
		return skipReasonNoArch
	case l.ID == lensIDArchitecture && !lens.ShouldActivate(l, req.ChangedFiles):
		return skipReasonPathFilter
	case l.ID == lensIDVerification:
		return o.verificationSkipReason(req)
	default:
		return ""
	}
}

func shardLensSkipReason(l *lens.ResolvedLens, s *ReviewShard, nonTier3 bool) string {
	if l.ID == lensIDStandards && s.Tier == 3 && nonTier3 {
		return skipReasonPathFilter
	}
	if s.PureDoc && (l.ID == lensIDCorrectness || l.ID == lensIDSimplification || l.ID == lensIDSecurity) {
		return skipReasonNoCode
	}
	if !lens.ShouldActivate(l, s.Files) {
		return skipReasonPathFilter
	}
	return ""
}

func buildShardRepoContext(prep *round1Prep, s *ReviewShard, totalShards int) RepoContextSummary {
	copied := prep.repoCtx
	copied.DiffManifest = BuildDiffManifest(s.Patch, s.Files)
	copied.NetDiff = s.Patch
	if p := prep.shardPatchPaths[s.Index]; p != "" {
		copied.PatchPath = p
	}
	copied.ShardIndex = s.Index
	copied.TotalShards = totalShards
	copied.ShardFiles = slices.Clone(s.Files)
	copied.ShardEffBytes = s.EffBytes
	copied.ShardTier = s.Tier
	copied.ShardTierKnown = true
	copied.ShardPack = s.Pack
	return copied
}

func (o *Orchestrator) verificationSkipReason(req *protocol.Round1Request) string {
	switch {
	case req.NoExecVerify:
		return "no_exec_verify"
	case !HasCodeOrBuildChanges(req.ChangedFiles):
		return "no_code_changes"
	case o.verificationRunner == nil:
		return "no_verification_executor"
	default:
		return ""
	}
}

type lensExecResult struct {
	report       *LensReport
	summary      protocol.LensRunSummary
	warning      *protocol.Warning
	inputTokens  int64
	outputTokens int64
	aborted      bool
}

type lensWaveResult struct {
	reports        []LensReport
	summaries      []protocol.LensRunSummary
	warnings       []protocol.Warning
	inputTokens    int64
	outputTokens   int64
	budgetExceeded bool
}

func (o *Orchestrator) executeLenses(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
) lensWaveResult {
	count := len(prep.tasks)
	if count == 0 {
		return lensWaveResult{}
	}

	waveCtx, cancelWave := context.WithCancel(ctx)
	defer cancelWave()

	results := make([]lensExecResult, count)
	concurrency := max(1, prep.cfg.Concurrency)
	sem := make(chan struct{}, concurrency)

	var usedTokens atomic.Int64
	var usedOutputTokens atomic.Int64
	var exceeded atomic.Bool
	var wg sync.WaitGroup
	for i := range count {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if exceeded.Load() || waveCtx.Err() != nil {
				results[idx].aborted = true
				return
			}
			task := &prep.tasks[idx]
			res := o.executeOneLens(waveCtx, req, prep, task)
			results[idx] = res
			if res.inputTokens > 0 || res.outputTokens > 0 {
				usedOutputTokens.Add(res.outputTokens)
				nowUsed := usedTokens.Add(res.inputTokens)
				if req.MaxInputTokens > 0 && req.PriorInputTokens+nowUsed > req.MaxInputTokens {
					exceeded.Store(true)
					cancelWave()
				}
			}
		}(i)
	}
	wg.Wait()

	var wave lensWaveResult
	for i := range results {
		res := &results[i]
		if res.aborted {
			continue
		}
		wave.summaries = append(wave.summaries, res.summary)
		if res.report != nil {
			wave.reports = append(wave.reports, *res.report)
		}
		if res.warning != nil {
			wave.warnings = append(wave.warnings, *res.warning)
		}
	}
	wave.inputTokens = usedTokens.Load()
	wave.outputTokens = usedOutputTokens.Load()
	wave.budgetExceeded = exceeded.Load()
	return wave
}

func (o *Orchestrator) executeOneLens(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
	task *waveTask,
) lensExecResult {
	var fp string
	if prep.ckpt != nil {
		fp = prep.ckpt.taskFingerprint(task, prep.specDisc.Paths)
		if cached, ok := prep.ckpt.load(fp); ok {
			return cached
		}
	}

	l := &task.lens
	timeout := prep.cfg.Lenses[l.ID].Timeout.Std()
	if timeout <= 0 {
		timeout = config.DefaultLensTimeout
	}

	var res lensExecResult
	switch {
	case l.ID == lensIDVerification:
		res = o.executeVerificationLens(ctx, req, prep, l, timeout)
	case l.ResolvedSource == protocol.LensResolvedNativeCmd:
		res = o.executeNativeCmdLens(ctx, req, prep, l, task.repoCtx, timeout)
	default:
		res = o.executeSkillLens(ctx, req, prep, l, task.repoCtx, timeout)
	}
	if prep.ckpt != nil {
		prep.ckpt.store(fp, &res)
	}
	return res
}

func (o *Orchestrator) executeVerificationLens(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
	l *lens.ResolvedLens,
	timeout time.Duration,
) lensExecResult {
	assetDirs, err := lens.MaterializeAssets(o.cacheRoot, l)
	if err != nil {
		return o.recordLensFailure(prep, req.SessionID, l, l.Runner, 0, 0, 0, nil, protocol.TokenUsage{}, err)
	}
	readOnlyDirs := appendExistingDir(assetDirs, prep.sessionDir)

	runnerName := defaultIfEmpty(l.Runner, defaultIfEmpty(prep.cfg.LeadReviewer.Runner, config.DefaultRunner))
	r, err := o.runnerFactory(runnerName)
	if err != nil {
		return o.recordLensFailure(prep, req.SessionID, l, runnerName, 0, 0, 0, nil, protocol.TokenUsage{}, err)
	}

	rulePrecedents := make([]memory.Precedent, 0)
	for i := range prep.matchedPrecedents {
		if prep.matchedPrecedents[i].Kind == protocol.PrecedentKindRule {
			rulePrecedents = append(rulePrecedents, prep.matchedPrecedents[i])
		}
	}

	const maxVerifyContextPackBytes = 48 * 1024
	contextPack := ""
	switch {
	case len(prep.shards) == 1 && prep.shards[0].Pack != nil && len(prep.shards[0].Pack.Body) <= maxVerifyContextPackBytes:
		contextPack = prep.shards[0].Pack.Body
	case req.NetDiff != "" && len(req.NetDiff) <= maxVerifyContextPackBytes && prep.repoCtx.SnapshotFS != nil:
		pack := ctxpack.Compile(prep.repoCtx.SnapshotFS, req.NetDiff, maxVerifyContextPackBytes)
		if len(pack.Body) <= maxVerifyContextPackBytes {
			contextPack = pack.Body
		}
	}

	start := o.now()
	outcome, runErr := o.verificationRunner.RunVerification(ctx, &VerificationRequest{
		RepoRoot:       prep.repoRoot,
		SessionID:      req.SessionID,
		BaseRef:        req.BaseRef,
		TreeSHA:        req.TreeSHA,
		NetDiff:        req.NetDiff,
		ContextPack:    contextPack,
		PatchPath:      prep.repoCtx.PatchPath,
		ChangedFiles:   req.ChangedFiles,
		SpecPaths:      prep.specDisc.Paths,
		CanonicalDocs:  prep.canonicalDocs.All(),
		RulePrecedents: rulePrecedents,
		Lens:           *l,
		AssetDirs:      assetDirs,
		ReadOnlyDirs:   readOnlyDirs,
		DiffManifest:   prep.manifest,
		Timeout:        timeout,
		Runner:         r,
		Config:         prep.cfg.Verification,
		LeadModel:      prep.cfg.LeadReviewer.Model,
		Ephemeral:      !prep.cfg.Session.KeepRunnerSessions,
		Effort:         lensReasoningEffort(l, &prep.repoCtx, prep.simplificationEnabled),
	})
	dur := outcome.Duration
	if dur <= 0 {
		dur = o.now().Sub(start)
	}

	effRunner := defaultIfEmpty(outcome.RunnerName, runnerName)
	effModel := defaultIfEmpty(outcome.Model, l.Model)
	if runErr != nil {
		return o.recordLensFailure(prep, req.SessionID, l, effRunner, dur, 0, 0, nil, outcome.Tokens, runErr)
	}

	telemetrySandbox := l.SandboxMode
	if outcome.Mode == protocol.VerificationModeStaticReadOnlyFallback {
		telemetrySandbox = protocol.SandboxRepoReadOnly
		outcome.Report = FrameStaticReadOnlyReport(outcome.Report)
	}
	if outcome.EnvUnavailable {
		msg := strings.TrimSpace(outcome.Reason)
		if msg == "" {
			msg = "verification environment unavailable"
		}
		payload := &telemetry.RunnerInvocationPayload{
			Role:             l.ID,
			LensSource:       toTelemetryLensSource(l.ResolvedSource),
			SandboxMode:      telemetrySandbox,
			Runner:           effRunner,
			Model:            effModel,
			Status:           telemetry.RunnerStatusEnvUnavailable,
			SkipOrErrorCode:  protocol.WarningVerificationEnvUnavailable,
			DurationMs:       elapsedMs(dur),
			OutputBytes:      int64(len(outcome.Report)),
			VerificationMode: string(outcome.Mode),
			SecuritySignals:  securitySignalsForReport(&prep.repoCtx),
		}
		fillTokenTelemetry(payload, finalizeInvocationTokens(&prep.cfg, l.ID, effRunner, effModel, outcome.Tokens))
		prep.rec.RecordRunnerInvocation(req.SessionID, prep.round, payload)
		return lensExecResult{
			summary: protocol.LensRunSummary{
				Lens:           l.ID,
				Status:         "env_unavailable",
				ResolvedSource: l.ResolvedSource,
				DurationMs:     elapsedMs(dur),
			},
			warning: &protocol.Warning{
				Code:    protocol.WarningVerificationEnvUnavailable,
				Lens:    l.ID,
				Message: msg,
			},
			inputTokens:  outcome.Tokens.InputTokens,
			outputTokens: outcome.Tokens.OutputTokens,
		}
	}

	if strings.TrimSpace(outcome.Report) == "" {
		return o.recordLensFailure(prep, req.SessionID, l, effRunner, dur, 0, 0, nil, outcome.Tokens, errors.New("empty verification report"))
	}

	payload := &telemetry.RunnerInvocationPayload{
		Role:             l.ID,
		LensSource:       toTelemetryLensSource(l.ResolvedSource),
		SandboxMode:      telemetrySandbox,
		Runner:           effRunner,
		Model:            effModel,
		Status:           telemetry.RunnerStatusOK,
		DurationMs:       elapsedMs(dur),
		OutputBytes:      int64(len(outcome.Report)),
		VerificationMode: string(outcome.Mode),
		SecuritySignals:  securitySignalsForReport(&prep.repoCtx),
	}
	fillTokenTelemetry(payload, finalizeInvocationTokens(&prep.cfg, l.ID, effRunner, effModel, outcome.Tokens))
	prep.rec.RecordRunnerInvocation(req.SessionID, prep.round, payload)
	return lensExecResult{
		report: &LensReport{
			LensID: l.ID,
			Source: l.ResolvedSource,
			Report: outcome.Report,
		},
		summary: protocol.LensRunSummary{
			Lens:           l.ID,
			Status:         "ok",
			ResolvedSource: l.ResolvedSource,
			DurationMs:     elapsedMs(dur),
		},
		inputTokens:  outcome.Tokens.InputTokens,
		outputTokens: outcome.Tokens.OutputTokens,
	}
}

func (o *Orchestrator) executeNativeCmdLens(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
	l *lens.ResolvedLens,
	repoCtx *RepoContextSummary,
	timeout time.Duration,
) lensExecResult {
	prompt := BuildLensPrompt(&LensPromptInput{
		Lens:    l,
		Context: repoCtx,
	})
	native := runner.NewNativeCmdRunner(l.Command)
	cmdName := ""
	if len(l.Command) > 0 {
		cmdName = l.Command[0]
	}

	start := o.now()
	res, err := native.Run(ctx, protocol.RunRequest{
		Role:        l.ID,
		WorkDir:     prep.repoRoot,
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      prompt,
		JSONSchema:  "", // Review Lenses always emit free Markdown.
		Timeout:     timeout,
	})
	dur := res.Duration
	if dur <= 0 {
		dur = o.now().Sub(start)
	}
	if err != nil {
		return o.recordLensFailure(prep, req.SessionID, l, cmdName, dur, int64(len(prompt)), 0, nil, res.Tokens, err)
	}
	if strings.TrimSpace(res.Output) == "" {
		return o.recordLensFailure(prep, req.SessionID, l, cmdName, dur, int64(len(prompt)), 0, nil, res.Tokens, errors.New("empty native command output"))
	}

	payload := &telemetry.RunnerInvocationPayload{
		Role:                l.ID,
		LensSource:          telemetry.LensSourceNativeCmd,
		SandboxMode:         protocol.SandboxRepoReadOnly,
		Runner:              cmdName,
		Model:               l.Model,
		Status:              telemetry.RunnerStatusOK,
		ArchitectureSignals: effectiveArchSignals(prep, l),
		DurationMs:          elapsedMs(dur),
		PromptBytes:         int64(len(prompt)),
		OutputBytes:         int64(len(res.Output)),
	}
	applyPromptTelemetry(payload, prompt)
	fillTokenTelemetry(payload, finalizeInvocationTokens(&prep.cfg, l.ID, cmdName, l.Model, res.Tokens))
	prep.rec.RecordRunnerInvocation(req.SessionID, prep.round, payload)
	return lensExecResult{
		report: &LensReport{
			LensID: l.ID,
			Source: l.ResolvedSource,
			Report: res.Output,
		},
		summary: protocol.LensRunSummary{
			Lens:           l.ID,
			Status:         "ok",
			ResolvedSource: l.ResolvedSource,
			DurationMs:     elapsedMs(dur),
		},
		warning:      buildAmplificationWarning(l.ID, prompt, res.Tokens.InputTokens),
		inputTokens:  res.Tokens.InputTokens,
		outputTokens: res.Tokens.OutputTokens,
	}
}

func shouldDisableSkillLensTools(l *lens.ResolvedLens, repoCtx *RepoContextSummary) bool {
	if l == nil {
		return false
	}
	if l.ResolvedSource != protocol.LensResolvedVendored {
		return false
	}
	if l.ID == lensIDArchitecture {
		return archPromptCompleteForLens(l, repoCtx, l.Model)
	}
	if l.ZeroTool {
		return true
	}
	if l.HeavyHost {
		return false
	}
	switch l.ID {
	case lensIDSimplification:
		return true
	case lensIDSpec:
		return specPromptComplete(repoCtx)
	case lensIDCorrectness:
		return repoCtx != nil && repoCtx.ShardPack != nil && repoCtx.ShardPack.Complete
	case lensIDStandards:
		return repoCtx != nil && repoCtx.ShardPack != nil && repoCtx.ShardPack.Complete && standardsAuthorityDocsComplete(repoCtx)
	default:
		return false
	}
}

func (o *Orchestrator) executeSkillLens(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
	l *lens.ResolvedLens,
	repoCtx *RepoContextSummary,
	timeout time.Duration,
) lensExecResult {
	assetDirs, err := lens.MaterializeAssets(o.cacheRoot, l)
	if err != nil {
		return o.recordLensFailure(prep, req.SessionID, l, l.Runner, 0, 0, 0, nil, protocol.TokenUsage{}, err)
	}
	readOnlyDirs := appendExistingDir(assetDirs, prep.sessionDir)

	prompt := BuildLensPrompt(&LensPromptInput{
		Lens:      l,
		Context:   repoCtx,
		AssetDirs: assetDirs,
	})

	runnerName := defaultIfEmpty(l.Runner, defaultIfEmpty(prep.cfg.LeadReviewer.Runner, config.DefaultRunner))
	r, err := o.runnerFactory(runnerName)
	if err != nil {
		return o.recordLensFailure(prep, req.SessionID, l, runnerName, 0, int64(len(prompt)), lensMaxTurns(l, repoCtx), repoCtx, protocol.TokenUsage{}, err)
	}

	disableTools := shouldDisableSkillLensTools(l, repoCtx)
	maxTurns := lensMaxTurns(l, repoCtx)
	if disableTools {
		maxTurns = maxTurnsZeroToolRetry
	}
	if l.HeavyHost && l.ID != lensIDArchitecture && !disableTools {
		maxTurns = 10
	}
	timeoutRetryBlock := ""
	if l.ID == lensIDArchitecture {
		timeoutRetryBlock = archTimeoutZeroToolRetryBlock
	}
	res := o.runBoundedSkillLens(ctx, &boundedSkillLensConfig{
		cfg:                 &prep.cfg,
		rec:                 prep.rec,
		sessionID:           req.SessionID,
		round:               prep.round,
		lens:                l,
		repoCtx:             repoCtx,
		architectureSignals: effectiveArchSignals(prep, l),
		securitySignals:     securitySignalsForReport(repoCtx),
		runner:              r,
		runnerName:          runnerName,
		model:               l.Model,
		workDir:             prep.repoRoot,
		sandboxMode:         protocol.SandboxRepoReadOnly,
		readOnlyDirs:        readOnlyDirs,
		prompt:              prompt,
		maxTurns:            maxTurns,
		timeout:             timeout,
		effort:              lensReasoningEffort(l, repoCtx, prep.simplificationEnabled),
		disableTools:        disableTools,
		ephemeral:           !prep.cfg.Session.KeepRunnerSessions,
		allowTimeoutRetry:   true,
		allowMaxTurnsRetry:  true,
		timeoutRetryBlock:   timeoutRetryBlock,
		emptyOutputError:    "empty lens report",
	})
	if res.failed {
		return lensExecResult{
			summary:      res.summary,
			warning:      res.warning,
			inputTokens:  res.inputTokens,
			outputTokens: res.outputTokens,
		}
	}
	warning := res.warning
	if warning == nil {
		warning = buildAmplificationWarning(l.ID, prompt, res.inputTokens)
	}
	summary := withLensRunSummaryMetadata(res.summary, l, res.zeroTool)
	if repoCtx != nil {
		summary.SecuritySignals = slices.Clone(repoCtx.SecuritySignals)
	}
	return lensExecResult{
		report: &LensReport{
			LensID:          l.ID,
			Source:          l.ResolvedSource,
			Report:          res.reportText,
			UnverifiedRetry: res.unverifiedRetry,
			ZeroTool:        res.zeroTool,
			LensTier:        config.LensTier(l.ID, l.Tier),
			AbsorbedLenses:  slices.Clone(l.AbsorbedLenses),
			SecuritySignals: securitySignalsForReport(repoCtx),
		},
		summary:      summary,
		warning:      warning,
		inputTokens:  res.inputTokens,
		outputTokens: res.outputTokens,
	}
}

func securitySignalsForReport(repoCtx *RepoContextSummary) []string {
	if repoCtx == nil || len(repoCtx.SecuritySignals) == 0 {
		return nil
	}
	return slices.Clone(repoCtx.SecuritySignals)
}

//nolint:gocritic // summary value matches LensRunSummary call sites
func withLensRunSummaryMetadata(summary protocol.LensRunSummary, l *lens.ResolvedLens, zeroTool bool) protocol.LensRunSummary {
	summary.LensTier = config.LensTier(l.ID, l.Tier)
	summary.AbsorbedLenses = slices.Clone(l.AbsorbedLenses)
	summary.ZeroTool = zeroTool
	return summary
}

const archTimeoutZeroToolRetryBlock = "\n<cr_zero_tool_retry_override>\n" +
	"- ZERO-TOOL TIMEOUT RECOVERY (MANDATORY): Previous multi-turn exploration timed out. Call ZERO tools (do NOT call read_file, search, or any command). " +
	"Synthesize your complete [P1..P4] single-root-cause Markdown architectural review in a single turn strictly from the inlined <cr_arch_shard_payload>/<cr_inline_production_diff>, <cr_arch_global_skeleton>, <cr_authority_docs>, package_imports, and the remaining context above.\n" +
	"</cr_zero_tool_retry_override>\n"

func effectiveArchSignals(prep *round1Prep, l *lens.ResolvedLens) []string {
	if prep == nil || l == nil || l.ID != lensIDArchitecture {
		return nil
	}
	if len(prep.repoCtx.Architecture.Signals) > 0 {
		return slices.Clone(prep.repoCtx.Architecture.Signals)
	}
	return []string{archExplicitConfigFallback}
}

func classifyLensRunError(err error) (statusStr string, telStatus telemetry.RunnerStatus, warnCode string) {
	if isTimeoutErr(err) {
		return triggerTimeout, telemetry.RunnerStatusTimeout, protocol.WarningLensTimeout
	}
	return "failed", telemetry.RunnerStatusError, protocol.WarningLensFailed
}

func isTimeoutErr(err error) bool {
	return errors.Is(err, runner.ErrTimeout) || errors.Is(err, context.DeadlineExceeded)
}

func (*Orchestrator) recordLensFailure(
	prep *round1Prep,
	sessionID string,
	l *lens.ResolvedLens,
	runnerName string,
	dur time.Duration,
	promptBytes int64,
	maxTurns int,
	repoCtx *RepoContextSummary,
	tokens protocol.TokenUsage,
	err error,
) lensExecResult {
	statusStr, telStatus, warnCode := classifyLensRunError(err)

	payload := &telemetry.RunnerInvocationPayload{
		Role:                l.ID,
		LensSource:          toTelemetryLensSource(l.ResolvedSource),
		SandboxMode:         l.SandboxMode,
		Runner:              runnerName,
		Model:               l.Model,
		Status:              telStatus,
		SkipOrErrorCode:     warnCode,
		ArchitectureSignals: effectiveArchSignals(prep, l),
		SecuritySignals:     securitySignalsForReport(repoCtx),
		DurationMs:          elapsedMs(dur),
		PromptBytes:         promptBytes,
		MaxTurns:            intPtrIfPositive(maxTurns),
	}
	applyPackTelemetry(payload, l, repoCtx)
	fillTokenTelemetry(payload, finalizeInvocationTokens(&prep.cfg, l.ID, runnerName, l.Model, tokens))
	prep.rec.RecordRunnerInvocation(sessionID, prep.round, payload)

	return lensExecResult{
		summary: protocol.LensRunSummary{
			Lens:           l.ID,
			Status:         statusStr,
			ResolvedSource: l.ResolvedSource,
			DurationMs:     elapsedMs(dur),
		},
		warning: &protocol.Warning{
			Code:    warnCode,
			Lens:    l.ID,
			Message: fmt.Sprintf("lens %q %s: %v", l.ID, statusStr, err),
		},
		inputTokens:  tokens.InputTokens,
		outputTokens: tokens.OutputTokens,
	}
}

func (o *Orchestrator) runLeadRound1(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
	reports []LensReport,
	lensRuns []protocol.LensRunSummary,
) (out protocol.LeadRound1Output, inputTokens, outputTokens int64, err error) {
	leadTimeout := prep.cfg.LeadReviewer.Timeout.Std()
	if leadTimeout <= 0 {
		leadTimeout = config.DefaultLeadTimeout
	}
	readOnlyDirs := existingSessionDirs(&prep.layout, req.SessionID)
	prepass := o.leadPrepassForRound1(req, prep, reports, lensRuns)
	prepass.Round = prep.round
	if prep.replay != nil {
		prep.replay.WriteCandidateClusters(prep.round, prepass.Snapshot())
	}
	if shouldShortCircuitLeadRound1(&prepass, reports) {
		return protocol.LeadRound1Output{}, 0, 0, nil
	}
	batchClusters := leadBatchClusterGroups(&prepass)
	if len(batchClusters) == 0 {
		batchClusters = [][]CandidateCluster{{}}
	}
	outcomes := o.invokeLeadRound1Batches(ctx, leadTimeout, readOnlyDirs, req, prep, batchClusters, reports, lensRuns)

	outputs := make([]protocol.LeadRound1Output, len(outcomes))
	var totalTokens int64
	var totalOutputTokens int64
	var firstErr error
	firstSuccess := -1
	for i := range outcomes {
		outcome := &outcomes[i]
		outputs[i] = outcome.output
		totalTokens += outcome.tokens
		totalOutputTokens += outcome.outputTokens
		switch {
		case outcome.runErr != nil && firstErr == nil:
			firstErr = fmt.Errorf("lead reviewer round %d failed: %w", prep.round, outcome.runErr)
		case outcome.unmarshalErr != nil && firstErr == nil:
			firstErr = fmt.Errorf("unmarshal lead reviewer round %d output: %w", prep.round, outcome.unmarshalErr)
		}
		if outcome.runErr == nil && outcome.unmarshalErr == nil && firstSuccess < 0 {
			firstSuccess = i
		}
	}
	merged := mergeLeadRound1Outputs(outputs)
	var dropped int
	merged.NewFindings, dropped = TrimLeadNewFindingsAdvisories(merged.NewFindings, AdvisorySessionCap)
	dropped += prepass.Funnel.AdvisoryDropped
	assignLeadNewFindingLensTiers(merged.NewFindings, &prepass, reports)
	mergedCount := 0
	for i := range outcomes {
		if outcomes[i].runErr == nil && outcomes[i].unmarshalErr == nil {
			mergedCount += len(outcomes[i].output.NewFindings)
		}
	}
	o.recordLeadRound1Telemetry(req, prep, outcomes, &prepass, mergedCount, dropped, firstSuccess)
	if firstErr != nil {
		return protocol.LeadRound1Output{}, totalTokens, totalOutputTokens, firstErr
	}
	return merged, totalTokens, totalOutputTokens, nil
}

func (o *Orchestrator) invokeLeadRound1Batches(
	ctx context.Context,
	leadTimeout time.Duration,
	readOnlyDirs []string,
	req *protocol.Round1Request,
	prep *round1Prep,
	batchClusters [][]CandidateCluster,
	reports []LensReport,
	lensRuns []protocol.LensRunSummary,
) []leadRound1ChunkOutcome {
	routes := make([]leadRoute, len(batchClusters))
	designDocs := prep.repoCtx.Architecture.ModifiedDesignDocs
	for i := range batchClusters {
		routes[i] = selectRound1LeadRoute(&prep.cfg, batchClusters[i], designDocs)
	}
	runBatch := func(idx int, label string, batchIndex, batchTotal int) leadRound1ChunkOutcome {
		route := routes[idx]
		leadRunner, err := o.runnerFactory(route.Runner)
		if err != nil {
			return leadRound1ChunkOutcome{
				runErr:     fmt.Errorf("init lead reviewer runner %q: %w", route.Runner, err),
				runnerName: route.Runner,
				model:      route.Model,
				reason:     route.Reason,
			}
		}
		return o.invokeLeadRound1Chunk(ctx, leadRunner, route, leadTimeout, readOnlyDirs, req, prep, batchClusters[idx], reports, lensRuns, label, batchIndex, batchTotal)
	}
	outcomes := make([]leadRound1ChunkOutcome, len(batchClusters))
	if len(batchClusters) == 1 {
		outcomes[0] = runBatch(0, "", 1, 1)
		return outcomes
	}
	concurrency := max(1, prep.cfg.Concurrency)
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i := range batchClusters {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			outcomes[idx] = runBatch(idx, strconv.Itoa(idx+1), idx+1, len(batchClusters))
		}(i)
	}
	wg.Wait()
	return outcomes
}

func (o *Orchestrator) recordLeadRound1Telemetry(
	req *protocol.Round1Request,
	prep *round1Prep,
	outcomes []leadRound1ChunkOutcome,
	prepass *LeadPrepassResult,
	mergedCount, dropped, firstSuccess int,
) {
	for i := range outcomes {
		outcome := &outcomes[i]
		extra := &leadTelemetryExtra{
			TierReason:          outcome.reason,
			RawCandidates:       intPtrValue(prepass.Funnel.RawCandidates),
			ValidCandidates:     intPtrValue(prepass.Funnel.ValidCandidates),
			Clusters:            intPtrValue(prepass.Funnel.Clusters),
			MergedFindings:      intPtrValue(mergedCount),
			VerifyToolTriggered: boolPtrValue(outcome.toolsEnabled),
			FallbackRetry:       outcome.fallbackRetry,
			FallbackOK:          outcome.fallbackOK,
		}
		if outcome.runErr == nil && outcome.unmarshalErr == nil {
			extra.AdvisoryDropped = intPtrValue(0)
			if i == firstSuccess {
				extra.AdvisoryDropped = intPtrValue(dropped)
			}
		}
		o.recordLeadTelemetry(prep.rec, &prep.cfg, req.SessionID, prep.round, outcome.runnerName, outcome.model, outcome.prompt, &outcome.schemaRes, outcome.runErr, extra)
	}
}

func (*Orchestrator) leadPrepassForRound1(req *protocol.Round1Request, prep *round1Prep, reports []LensReport, lensRuns []protocol.LensRunSummary) LeadPrepassResult {
	var opts LeadPrepassOptions
	if req != nil {
		opts.NetDiff = req.NetDiff
		opts.BaseRef = req.BaseRef
		opts.TreeSHA = req.TreeSHA
	}
	if prep != nil {
		applyLeadPrepassPrep(&opts, prep, reports)
		opts.SnapshotPatchPath = prep.repoCtx.PatchPath
		opts.ResolvedSpecPath = prep.specDisc.ResolvedSpecPath
		opts.SpecPaths = slices.Clone(prep.specDisc.Paths)
		opts.ModifiedDesignDocs = slices.Clone(prep.repoCtx.Architecture.ModifiedDesignDocs)
		opts.CanonicalDocs = prep.canonicalDocs
		opts.LensRuns = slices.Clone(lensRuns)
	}
	return RunLeadPrepass(reports, &opts)
}

func resolvedLensTierMap(lenses []lens.ResolvedLens) map[string]string {
	tiers := make(map[string]string, len(lenses))
	for i := range lenses {
		l := &lenses[i]
		tiers[l.ID] = config.LensTier(l.ID, l.Tier)
	}
	return tiers
}

func applyLeadPrepassPrep(opts *LeadPrepassOptions, prep *round1Prep, reports []LensReport) {
	if prep.treeFS != nil {
		opts.TreeFS = prep.treeFS
	} else if prep.repoRoot != "" {
		opts.TreeFS = os.DirFS(prep.repoRoot)
	}
	if prep.oldTreeFS != nil {
		opts.OldTreeFS = prep.oldTreeFS
	}
	opts.Precedents = prep.allPrecedents
	opts.DesignDocs = prep.repoCtx.Architecture.ModifiedDesignDocs
	opts.StaticDiagnostics = prep.repoCtx.StaticDiagnostics
	opts.LensTiers = leadPrepassLensTiers(prep, reports)
}

func leadPrepassLensTiers(prep *round1Prep, reports []LensReport) map[string]string {
	tiers := make(map[string]string, len(reports))
	for i := range reports {
		id := reports[i].LensID
		tier := config.LensTier(id, "")
		if repTier := strings.ToLower(strings.TrimSpace(reports[i].LensTier)); repTier != "" {
			tier = repTier
		} else if resolvedTier, ok := prep.lensTiers[id]; ok && strings.TrimSpace(resolvedTier) != "" {
			tier = resolvedTier
		} else if lensCfg, ok := prep.cfg.Lenses[id]; ok {
			tier = config.LensTier(id, lensCfg.Tier)
		}
		tiers[id] = tier
	}
	return tiers
}

func leadBatchClusterGroups(prepass *LeadPrepassResult) [][]CandidateCluster {
	if prepass == nil || len(prepass.Clusters) == 0 || len(prepass.Batches) == 0 {
		return nil
	}
	byID := make(map[string]*CandidateCluster, len(prepass.Clusters))
	for i := range prepass.Clusters {
		byID[prepass.Clusters[i].ClusterID] = &prepass.Clusters[i]
	}
	groups := make([][]CandidateCluster, 0, len(prepass.Batches))
	for i := range prepass.Batches {
		batch := &prepass.Batches[i]
		group := make([]CandidateCluster, 0, len(batch.ClusterIDs))
		for _, id := range batch.ClusterIDs {
			if cluster, ok := byID[id]; ok {
				group = append(group, *cluster)
			}
		}
		if len(group) > 0 {
			groups = append(groups, group)
		}
	}
	return groups
}

type leadRound1ChunkOutcome struct {
	output        protocol.LeadRound1Output
	tokens        int64
	outputTokens  int64
	runErr        error
	unmarshalErr  error
	schemaRes     runner.SchemaRunResult
	prompt        string
	runnerName    string
	model         string
	reason        string
	toolsEnabled  bool
	fallbackRetry bool
	fallbackOK    bool
}

func (*Orchestrator) invokeLeadRound1Chunk(
	ctx context.Context,
	leadRunner protocol.Runner,
	route leadRoute,
	leadTimeout time.Duration,
	readOnlyDirs []string,
	req *protocol.Round1Request,
	prep *round1Prep,
	clusters []CandidateCluster,
	reports []LensReport,
	lensRuns []protocol.LensRunSummary,
	label string,
	batchIndex, batchTotal int,
) leadRound1ChunkOutcome {
	enableTools := leadBatchNeedsTools(clusters, reports, prep.repoCtx.Architecture.ModifiedDesignDocs)
	buildPrompt := func(tools bool) string {
		return BuildLeadRound1Prompt(&LeadRound1PromptInput{
			BaseRef:            req.BaseRef,
			TreeSHA:            req.TreeSHA,
			NetDiff:            req.NetDiff,
			SnapshotPatchPath:  prep.repoCtx.PatchPath,
			ResolvedSpecPath:   prep.specDisc.ResolvedSpecPath,
			SpecPaths:          prep.specDisc.Paths,
			ModifiedDesignDocs: prep.repoCtx.Architecture.ModifiedDesignDocs,
			CanonicalDocs:      prep.canonicalDocs,
			Precedents:         prep.matchedPrecedents,
			Reports:            reports,
			Clusters:           clusters,
			BatchIndex:         batchIndex,
			BatchTotal:         batchTotal,
			LensRuns:           lensRuns,
			StaticDiagnostics:  prep.repoCtx.StaticDiagnostics,
			EnableTools:        tools,
		})
	}
	prompt := buildPrompt(enableTools)
	prep.replay.WriteLeadInput(prep.round, label, prompt)
	request := protocol.RunRequest{
		Role:             leadRoleName,
		WorkDir:          prep.repoRoot,
		SandboxMode:      protocol.SandboxRepoReadOnly,
		ReadOnlyDirs:     readOnlyDirs,
		Prompt:           prompt,
		JSONSchema:       LeadRound1JSONSchema,
		Model:            route.Model,
		Effort:           round1LeadReasoningEffort(route),
		MaxTurns:         0,
		DisableTools:     true,
		Timeout:          leadTimeout,
		Ephemeral:        true,
		CleanOrphanRetry: !prep.cfg.Session.KeepRunnerSessions,
	}
	if enableTools {
		request.MaxTurns = 6
		request.DisableTools = false
	}
	schemaRes, err := runner.RunWithSchemaRetry(ctx, leadRunner, request)
	fallbackRetry := false
	fallbackOK := false
	if err != nil && (errors.Is(err, runner.ErrMaxTurns) || errors.Is(err, runner.ErrTimeout)) {
		fallbackRetry = true
		fallbackReq := request
		fallbackReq.Prompt = buildPrompt(false)
		fallbackReq.DisableTools = true
		fallbackReq.MaxTurns = 0
		fallbackReq.Effort = protocol.ReasoningEffortMedium
		fallbackReq.ResumeToken = ""
		fallbackRes, fallbackErr := leadRunner.Run(ctx, fallbackReq)
		combined := schemaRes
		combined.Tokens = addLeadTokenUsage(combined.Tokens, fallbackRes.Tokens)
		combined.Duration += fallbackRes.Duration
		if fallbackErr == nil {
			fallbackErr = runner.ValidateJSONSchema(fallbackRes.JSON, LeadRound1JSONSchema)
		}
		if fallbackErr == nil {
			combined.JSON = fallbackRes.JSON
			combined.Output = fallbackRes.Output
			combined.ResumeToken = fallbackRes.ResumeToken
			combined.Retried = true
			schemaRes = combined
			err = nil
			fallbackOK = true
		} else {
			err = fallbackErr
			combined.Retried = true
			schemaRes = combined
		}
	}
	prep.replay.WriteLeadOutput(prep.round, label, schemaRes.JSON)

	outcome := leadRound1ChunkOutcome{
		tokens:        schemaRes.Tokens.InputTokens,
		outputTokens:  schemaRes.Tokens.OutputTokens,
		runErr:        err,
		schemaRes:     schemaRes,
		prompt:        prompt,
		runnerName:    route.Runner,
		model:         route.Model,
		reason:        route.Reason,
		toolsEnabled:  enableTools,
		fallbackRetry: fallbackRetry,
		fallbackOK:    fallbackOK,
	}
	if err != nil {
		return outcome
	}
	if unmarshalErr := json.Unmarshal(schemaRes.JSON, &outcome.output); unmarshalErr != nil {
		outcome.unmarshalErr = unmarshalErr
		return outcome
	}
	normalizeRound1Output(&outcome.output, prep.matchedPrecedents)
	return outcome
}

func addLeadTokenUsage(a, b protocol.TokenUsage) protocol.TokenUsage {
	a.InputTokens += b.InputTokens
	a.UncachedInputTokens += b.UncachedInputTokens
	a.CacheWriteTokens += b.CacheWriteTokens
	a.CachedInputTokens += b.CachedInputTokens
	a.OutputTokens += b.OutputTokens
	a.NumTurns += b.NumTurns
	a.CostUSD += b.CostUSD
	return a
}

func buildAmplificationWarning(lensID, prompt string, inputTokens int64) *protocol.Warning {
	w := amplificationWarning(lensID, prompt, inputTokens)
	if w == nil {
		return nil
	}
	return &protocol.Warning{
		Code:    protocol.WarningHighTokenAmplification,
		Lens:    w.lensID,
		Message: w.msg,
	}
}

type leadTelemetryExtra struct {
	MergedFindings      *int
	RawCandidates       *int
	ValidCandidates     *int
	Clusters            *int
	AdvisoryDropped     *int
	TierReason          string
	VerifyToolTriggered *bool
	FallbackRetry       bool
	FallbackOK          bool
}

func (*Orchestrator) recordLeadTelemetry(
	rec *telemetry.Recorder,
	cfg *config.Config,
	sessionID string,
	round int,
	runnerName, model, prompt string,
	res *runner.SchemaRunResult,
	err error,
	extra *leadTelemetryExtra,
) {
	var safe runner.SchemaRunResult
	if res != nil {
		safe = *res
	}
	status := telemetry.RunnerStatusOK
	errCode := ""
	switch {
	case extra != nil && extra.FallbackRetry && err != nil:
		status = telemetry.RunnerStatusSchemaRetryFailed
		errCode = "zero_tool_retry_failed"
	case extra != nil && extra.FallbackRetry && err == nil:
		status = telemetry.RunnerStatusSchemaRetryOK
		errCode = "zero_tool_retry_ok"
	case err != nil && safe.Retried && errors.Is(err, runner.ErrSchemaValidation):
		status = telemetry.RunnerStatusSchemaRetryFailed
		errCode = "schema_retry_failed"
	case err != nil && (errors.Is(err, runner.ErrTimeout) || errors.Is(err, context.DeadlineExceeded)):
		status = telemetry.RunnerStatusTimeout
		errCode = protocol.WarningLensTimeout
	case err != nil:
		status = telemetry.RunnerStatusError
		errCode = "lead_reviewer_failed"
	case safe.Retried:
		status = telemetry.RunnerStatusSchemaRetryOK
	}

	payload := &telemetry.RunnerInvocationPayload{
		Role:            leadRoleName,
		LensSource:      telemetry.LensSourceNA,
		SandboxMode:     protocol.SandboxRepoReadOnly,
		Runner:          runnerName,
		Model:           model,
		Status:          status,
		SkipOrErrorCode: errCode,
		DurationMs:      elapsedMs(safe.Duration),
		PromptBytes:     int64(len(prompt)),
		OutputBytes:     int64(len(safe.JSON)),
	}
	if extra != nil {
		payload.LeadRawCandidates = extra.RawCandidates
		payload.LeadValidCandidates = extra.ValidCandidates
		payload.LeadClusters = extra.Clusters
		payload.LeadMergedFindings = extra.MergedFindings
		payload.LeadAdvisoryDropped = extra.AdvisoryDropped
		payload.LeadTierReason = extra.TierReason
		payload.VerifyToolTriggered = extra.VerifyToolTriggered
	}
	applyPromptTelemetry(payload, prompt)
	tokens := finalizeInvocationTokens(cfg, leadRoleName, runnerName, model, safe.Tokens)
	fillTokenTelemetry(payload, tokens)
	rec.RecordRunnerInvocation(sessionID, round, payload)
}

func newReplayCapture(stateRoot *statefs.RepoRoot, sessionID string, cfg *config.Config, o *Orchestrator) *replay.Capture {
	enabled := replay.EnvEnabled() && !o.noTelemetry && cfg != nil && cfg.Telemetry.Enabled
	return replay.NewCapture(stateRoot, sessionID, enabled, o.stderr, o.now)
}

func captureLensReports(prep *round1Prep, round int, reports []LensReport) {
	if prep == nil || prep.replay == nil || len(reports) == 0 {
		return
	}
	captured := make([]replay.LensReport, 0, len(reports))
	for i := range reports {
		rep := &reports[i]
		captured = append(captured, replay.LensReport{
			SchemaVersion:   protocol.SchemaVersion,
			Round:           round,
			LensID:          rep.LensID,
			Source:          string(rep.Source),
			Report:          rep.Report,
			UnverifiedRetry: rep.UnverifiedRetry,
			ZeroTool:        rep.ZeroTool,
			LensTier:        rep.LensTier,
			AbsorbedLenses:  slices.Clone(rep.AbsorbedLenses),
			SecuritySignals: slices.Clone(rep.SecuritySignals),
		})
	}
	prep.replay.WriteLensReports(round, captured)
}

func (o *Orchestrator) openStateRoot(ctx context.Context, repoRoot string) (string, *statefs.RepoRoot, error) {
	crHome, err := statefs.ResolveCRHome(o.crHome, o.homeDir)
	if err != nil {
		return "", nil, err
	}
	layout, err := statefs.ResolveLayout(ctx, crHome, repoRoot)
	if err != nil {
		return "", nil, err
	}
	stateRoot, err := statefs.OpenRepoRoot(layout)
	if err != nil {
		return "", nil, err
	}
	return crHome, stateRoot, nil
}

func (o *Orchestrator) effectiveConfig(crHome string) (config.Config, error) {
	if o.cfg != nil {
		return *o.cfg, nil
	}
	return config.Load(config.LoadOptions{CRHome: crHome, ConfigPath: o.configPath})
}

// CleanSessionConversations deletes retired Lead Reviewer conversation IDs on a
// best-effort basis unless session.keep_runner_sessions is enabled.
func (o *Orchestrator) CleanSessionConversations(ctx context.Context, ids []string) {
	if len(ids) == 0 || o == nil || o.runnerFactory == nil {
		return
	}
	crHome := o.crHome
	if o.cfg == nil {
		resolved, err := statefs.ResolveCRHome(o.crHome, o.homeDir)
		if err != nil {
			o.warnCleanupFailure("resolve CR_HOME", err)
			return
		}
		crHome = resolved
	}
	cfg, err := o.effectiveConfig(crHome)
	if err != nil {
		o.warnCleanupFailure("load config", err)
		return
	}
	if cfg.Session.KeepRunnerSessions {
		return
	}
	leadRunnerName := defaultIfEmpty(cfg.LeadReviewer.Runner, config.DefaultRunner)
	leadRunner, err := o.runnerFactory(leadRunnerName)
	if err != nil {
		o.warnCleanupFailure("init runner "+leadRunnerName, err)
		return
	}
	o.cleanRunnerConversations(ctx, leadRunner, ids)
}

func (o *Orchestrator) cleanRunnerConversations(ctx context.Context, r protocol.Runner, ids []string) {
	if len(ids) == 0 || r == nil {
		return
	}
	if cleaner, ok := r.(protocol.ConversationCleaner); ok {
		if err := cleaner.CleanConversations(ctx, ids); err != nil {
			o.warnCleanupFailure("delete conversations", err)
		}
	}
}

func (o *Orchestrator) warnCleanupFailure(op string, err error) {
	if o == nil || o.stderr == nil || err == nil {
		return
	}
	_, _ = fmt.Fprintf(o.stderr, "warning: runner conversation cleanup (%s): %v\n", op, err)
}

func matchPrecedentsForReplyRound(all []memory.Precedent, req *protocol.ReplyRoundRequest) []memory.Precedent {
	if len(all) == 0 || req == nil {
		return nil
	}
	files := make([]string, 0, len(req.Findings))
	for i := range req.Findings {
		if req.Findings[i].File != "" {
			files = append(files, req.Findings[i].File)
		}
	}
	for _, diff := range []string{req.NetDiff, req.DeltaDiff, req.TestVerifyDiff} {
		for _, sl := range diffpack.SplitUnifiedDiff(diff, nil) {
			if p := normalizeRepoPath(sl.Path); p != "" {
				files = append(files, p)
			}
		}
	}
	return memory.MatchPrecedents(all, files)
}

//nolint:gocognit,gocyclo,nestif // deterministic attribution across prepass candidates and reports
func assignLeadNewFindingLensTiers(findings []protocol.LeadNewFinding, prepass *LeadPrepassResult, reports []LensReport) {
	if prepass == nil && len(reports) == 0 {
		return
	}
	reportTiers := make(map[string]string, len(reports))
	for i := range reports {
		rep := &reports[i]
		if tier := strings.ToLower(strings.TrimSpace(rep.LensTier)); tier != "" {
			reportTiers[rep.LensID] = tier
		}
	}
	for i := range findings {
		f := &findings[i]
		if strings.TrimSpace(f.LensTier) != "" {
			continue
		}
		tier := ""
		if prepass != nil {
			for j := range prepass.Candidates {
				cand := &prepass.Candidates[j]
				if !slices.Contains(f.Lenses, cand.LensID) {
					continue
				}
				if normalizeRepoPath(f.File) != "" && normalizeRepoPath(cand.File) != "" &&
					normalizeRepoPath(cand.File) != normalizeRepoPath(f.File) {
					continue
				}
				if t := strings.ToLower(strings.TrimSpace(cand.LensTier)); t != "" {
					if t == pricing.TierHeavy {
						tier = t
						break
					}
					if tier == "" {
						tier = t
					}
				}
			}
		}
		if tier == "" {
			for _, lensID := range f.Lenses {
				if t := reportTiers[lensID]; t != "" {
					if t == pricing.TierHeavy {
						tier = t
						break
					}
					if tier == "" {
						tier = t
					}
				}
			}
		}
		f.LensTier = tier
	}
}

func normalizeRound1Output(out *protocol.LeadRound1Output, precedents []memory.Precedent) {
	if out.NewFindings == nil {
		out.NewFindings = []protocol.LeadNewFinding{}
	}
	if out.SuppressedByPrecedent == nil {
		out.SuppressedByPrecedent = []protocol.SuppressedFinding{}
	}
	for i := range out.NewFindings {
		f := &out.NewFindings[i]
		if f.Lenses == nil {
			f.Lenses = []string{}
		}
		f.Title = normalizeLeadFindingTitle(f.Title)
		f.Summary = normalizeLeadFindingSummary(f.Summary)
		f.VerificationLevel, f.RequiresVerification = protocol.NormalizeVerification(f.VerificationLevel, f.RequiresVerification)
	}
	applyRound1PrecedentSuppressions(out, precedents)
}

func normalizeRound2Output(out *protocol.LeadRound2Output, precedents []memory.Precedent) {
	if out.FindingUpdates == nil {
		out.FindingUpdates = []protocol.LeadFindingUpdate{}
	}
	if out.DeltaNewFindings == nil {
		out.DeltaNewFindings = []protocol.LeadDeltaFinding{}
	}
	if out.SuppressedByPrecedent == nil {
		out.SuppressedByPrecedent = []protocol.SuppressedFinding{}
	}
	for i := range out.DeltaNewFindings {
		f := &out.DeltaNewFindings[i]
		if f.Lenses == nil {
			f.Lenses = []string{}
		}
		f.Title = normalizeLeadFindingTitle(f.Title)
		f.Summary = normalizeLeadFindingSummary(f.Summary)
		f.VerificationLevel, f.RequiresVerification = protocol.NormalizeVerification(f.VerificationLevel, f.RequiresVerification)
	}
	applyRound2PrecedentSuppressions(out, precedents)
}

// filterPendingFindingUpdates keeps finding_updates restricted to this round's
// pending blocking Findings (open or partial).
func filterPendingFindingUpdates(out *protocol.LeadRound2Output, findings []protocol.Finding) {
	if out == nil || len(out.FindingUpdates) == 0 {
		return
	}
	pending := make(map[string]bool, len(findings))
	for i := range findings {
		f := &findings[i]
		if f.Severity == protocol.SeverityBlocking &&
			(f.Status == protocol.FindingStatusOpen || f.Status == protocol.FindingStatusPartial) {
			pending[f.ID] = true
		}
	}
	kept := make([]protocol.LeadFindingUpdate, 0, len(out.FindingUpdates))
	for i := range out.FindingUpdates {
		if pending[out.FindingUpdates[i].FindingID] {
			kept = append(kept, out.FindingUpdates[i])
		}
	}
	out.FindingUpdates = kept
}

func existingSessionDirs(layout *statefs.Layout, sessionID string) []string {
	if layout == nil || sessionID == "" || layout.WorktreeStateDir == "" {
		return nil
	}
	dir := filepath.Clean(filepath.Join(layout.WorktreeStateDir, sessionsDirName, sessionID))
	if dirExists(dir) {
		return []string{dir}
	}
	return nil
}

func formatAllLensesFailedError(count int, warnings []protocol.Warning) error {
	base := fmt.Sprintf("all %d active review lens(es) failed", count)
	if len(warnings) == 0 {
		return errors.New(base)
	}
	details := make([]string, 0, len(warnings))
	for _, w := range warnings {
		label := w.Code
		if w.Lens != "" {
			label = w.Lens + "/" + w.Code
		}
		details = append(details, fmt.Sprintf("[%s] %s", label, strings.TrimSpace(w.Message)))
	}
	return fmt.Errorf("%s: %s", base, strings.Join(details, "; "))
}

func appendExistingDir(dirs []string, extra string) []string {
	out := make([]string, 0, len(dirs)+1)
	seen := make(map[string]bool, len(dirs)+1)
	for _, d := range dirs {
		clean := filepath.Clean(d)
		if !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	if extra != "" && dirExists(extra) {
		clean := filepath.Clean(extra)
		if !seen[clean] {
			out = append(out, clean)
		}
	}
	return out
}

func toTelemetryLensSource(s protocol.LensResolvedSource) telemetry.LensSource {
	switch s {
	case protocol.LensResolvedRepo:
		return telemetry.LensSourceRepo
	case protocol.LensResolvedExternal:
		return telemetry.LensSourceExternal
	case protocol.LensResolvedVendored:
		return telemetry.LensSourceVendored
	case protocol.LensResolvedNativeCmd:
		return telemetry.LensSourceNativeCmd
	default:
		return telemetry.LensSourceNA
	}
}

func optionalTokenPtr(v int64) *int64 {
	if v <= 0 {
		return nil
	}
	copied := v
	return &copied
}

func defaultIfEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func elapsedMs(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return d.Milliseconds()
}

func looksLikeGitObjectSHA(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) != 40 && len(trimmed) != 64 {
		return false
	}
	for i := range len(trimmed) {
		c := trimmed[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}
