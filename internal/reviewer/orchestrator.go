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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/telemetry"
)

const (
	sessionsDirName      = "sessions"
	leadRoleName         = "lead_reviewer"
	lensIDSpec           = "spec"
	lensIDStandards      = "standards"
	lensIDCorrectness    = "correctness"
	lensIDSimplification = "simplification"
	lensIDSecurity       = "security"
	lensIDVerification   = "verification"
	skipReasonPathFilter = "path_filter"
	skipReasonNoCode     = "no_code_changes"
	skipReasonNoArch     = "no_architectural_signals"
	skipReasonDisabled   = "disabled"
)

// VerificationRequest describes inputs passed to the pluggable VerificationExecutor.
type VerificationRequest struct {
	RepoRoot       string
	SessionID      string
	BaseRef        string
	TreeSHA        string
	NetDiff        string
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
	Config       config.VerificationConfig
}

// ReplyTestLayerResult records the outcome of one deterministic test layer.
type ReplyTestLayerResult struct {
	Layer          string
	Command        string
	ExitCode       int
	EnvUnavailable bool
	Duration       time.Duration
	Output         string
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
	Status         ReplyVerificationStatus
	HardFailure    bool
	EnvUnavailable bool
	Reason         string
	Duration       time.Duration
	Layers         []ReplyTestLayerResult
	Report         string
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
	lens    lens.ResolvedLens
	shard   *ReviewShard
	repoCtx *RepoContextSummary
}

type round1Prep struct {
	repoRoot          string
	round             int
	layout            statefs.Layout
	stateRoot         *statefs.RepoRoot
	cfg               config.Config
	rec               *telemetry.Recorder
	sessionDir        string
	canonicalDocs     memory.CanonicalDocs
	matchedPrecedents []memory.Precedent
	specDisc          SpecDiscovery
	manifest          DiffManifest
	repoCtx           RepoContextSummary
	shards            []ReviewShard
	shardPatchPaths   map[int]string
	treeFS            *snapshot.TreeFS
	contextCompileMs  int64
	ckpt              *waveCheckpoint
	warnings          []protocol.Warning
	tasks             []waveTask
	skippedSummaries  []protocol.LensRunSummary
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

	if cbErr := validateWaveCircuitBreakers(prep); cbErr != nil {
		return protocol.Round1Result{}, cbErr
	}

	reports, runSummaries, runWarnings, waveTokens, budgetExceeded := o.executeLenses(ctx, &req, prep)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return protocol.Round1Result{}, fmt.Errorf("round 1 canceled: %w", ctxErr)
	}
	warnings := slices.Concat(prep.warnings, runWarnings)
	lensRuns := slices.Concat(prep.skippedSummaries, runSummaries)

	if budgetExceeded {
		return protocol.Round1Result{
			LensRuns:            lensRuns,
			Warnings:            warnings,
			ResolvedSpecPath:    prep.specDisc.ResolvedSpecPath,
			TotalInputTokens:    waveTokens,
			BudgetExceeded:      true,
			BudgetExceededCause: protocol.EscalationReasonTokenBudgetExceeded,
			ContextCompileMs:    prep.contextCompileMs,
		}, nil
	}

	if len(prep.tasks) > 0 && len(reports) == 0 {
		return protocol.Round1Result{}, formatAllLensesFailedError(len(prep.tasks), runWarnings)
	}

	leadOut, leadTokens, err := o.runLeadRound1(ctx, &req, prep, reports, lensRuns)
	if err != nil {
		return protocol.Round1Result{}, err
	}
	totalTokens := waveTokens + leadTokens
	leadExceeded := req.MaxInputTokens > 0 && req.PriorInputTokens+totalTokens > req.MaxInputTokens

	return protocol.Round1Result{
		Output:           leadOut,
		LensRuns:         lensRuns,
		Warnings:         warnings,
		ResolvedSpecPath: prep.specDisc.ResolvedSpecPath,
		ResumeToken:      "",
		TotalInputTokens: totalTokens,
		ContextCompileMs: prep.contextCompileMs,
		BudgetExceeded:   leadExceeded,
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

	replyVerify := o.maybeRunReplyVerification(ctx, rec, &req, &cfg)
	if replyVerify.Report != "" {
		req.EmpiricalTestReport = replyVerify.Report
	}
	warnings := make([]protocol.Warning, 0, 1)
	if replyVerify.EnvUnavailable {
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

	prompt := BuildLeadRound2Prompt(&req, &docs, matchedPrecedents)
	layout := stateRoot.Layout()
	readOnlyDirs := existingSessionDirs(&layout, req.SessionID)

	leadRunnerName := defaultIfEmpty(cfg.LeadReviewer.Runner, config.DefaultRunner)
	leadRunner, err := o.runnerFactory(leadRunnerName)
	if err != nil {
		return protocol.ReplyRoundResult{}, fmt.Errorf("init lead reviewer runner %q: %w", leadRunnerName, err)
	}
	leadTimeout := cfg.LeadReviewer.Timeout.Std()
	if leadTimeout <= 0 {
		leadTimeout = config.DefaultLeadTimeout
	}

	leadModel := selectReplyLeadModel(&cfg, leadRunnerName, &req, &docs, &replyVerify)
	schemaRes, err := runner.RunWithSchemaRetry(ctx, leadRunner, protocol.RunRequest{
		Role:             leadRoleName,
		WorkDir:          repoRoot,
		SandboxMode:      protocol.SandboxRepoReadOnly,
		ReadOnlyDirs:     readOnlyDirs,
		Prompt:           prompt,
		JSONSchema:       LeadRound2JSONSchema,
		ResumeToken:      "",
		Model:            leadModel,
		Effort:           replyRoundReasoningEffort(&req),
		Timeout:          leadTimeout,
		Ephemeral:        true,
		CleanOrphanRetry: !cfg.Session.KeepRunnerSessions,
	})
	o.recordLeadTelemetry(rec, &cfg, req.SessionID, req.Round, leadRunnerName, leadModel, prompt, &schemaRes, err)
	if err != nil {
		return protocol.ReplyRoundResult{}, fmt.Errorf("lead reviewer round %d failed: %w", req.Round, err)
	}

	var out protocol.LeadRound2Output
	if err := json.Unmarshal(schemaRes.JSON, &out); err != nil {
		return protocol.ReplyRoundResult{}, fmt.Errorf("unmarshal lead reviewer round %d output: %w", req.Round, err)
	}
	normalizeRound2Output(&out, matchedPrecedents)
	enforceReplyVerificationGates(rec, &req, &replyVerify, &out)

	return protocol.ReplyRoundResult{
		Output:           out,
		LensRuns:         []protocol.LensRunSummary{},
		Warnings:         warnings,
		ResumeToken:      "",
		TotalInputTokens: schemaRes.Tokens.InputTokens,
		BudgetExceeded:   req.MaxInputTokens > 0 && req.PriorInputTokens+schemaRes.Tokens.InputTokens > req.MaxInputTokens,
	}, nil
}

var deletedTestDeclRE = regexp.MustCompile(`^\s*(?:func\s+Test\w*\s*\(|(?:async\s+)?def\s+test_\w*\s*\(|#\[(?:tokio::|async_std::)?test\b|(?:it|test)\s*\()`)

func selectReplyLeadModel(
	cfg *config.Config,
	leadRunnerName string,
	req *protocol.ReplyRoundRequest,
	docs *memory.CanonicalDocs,
	replyVerify *ReplyVerificationOutcome,
) string {
	if cfg.LeadReviewer.ModelExplicit || config.CanonicalRunnerName(leadRunnerName) != config.CanonicalRunnerName(config.DefaultRunner) {
		return cfg.LeadReviewer.Model
	}
	if req.IsFinalCheck || hasRebutResponse(req.Responses) {
		return dynamicTierModel(cfg, leadRunnerName, pricing.TierHeavy, config.LeadModelCarbonHigh)
	}
	if hasActiveHeavyFinding(req.Findings, cfg) ||
		(replyVerify != nil && replyVerify.HardFailure) ||
		deltaTouchesTier0(req.RepoRoot, req.DeltaDiff) ||
		deltaHasArchSignals(req.RepoRoot, req.DeltaDiff, docs) ||
		deltaDeletesTests(req.DeltaDiff) {
		return dynamicTierModel(cfg, leadRunnerName, pricing.TierHeavy, config.DefaultLeadModel)
	}
	return dynamicTierModel(cfg, leadRunnerName, pricing.TierLight, config.DefaultLensModel)
}

func dynamicTierModel(cfg *config.Config, leadRunnerName, tier, fallback string) string {
	if cfg == nil {
		return fallback
	}
	tierCfg := cfg.Models.Light
	if tier == pricing.TierHeavy {
		tierCfg = cfg.Models.Heavy
	}
	if !tierCfg.RunnerExplicit && !tierCfg.ModelExplicit {
		return fallback
	}
	if config.CanonicalRunnerName(tierCfg.Runner) != config.CanonicalRunnerName(leadRunnerName) {
		return fallback
	}
	if strings.TrimSpace(tierCfg.Model) == "" {
		return fallback
	}
	return tierCfg.Model
}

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
		if finding.Status.IsClosed() {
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
		if !diffpack.IsTestCodePath(curPath) || strings.HasPrefix(line, "---") || strings.HasPrefix(line, "+++") {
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
	needsRun = req.IsFinalCheck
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
		if lvl != protocol.VerificationLevelNone && verifyOut != nil && verifyOut.HardFailure {
			upd.NextStatus = protocol.FindingStatusPartial
			upd.ReviewerNote = appendNote(upd.ReviewerNote, "empirical sandbox test run failed; fix the failing test/compile error before marking fixed.")
			rec.RecordGuardrail(req.SessionID, req.Round, telemetry.GuardrailPayload{
				Guardrail: telemetry.GuardrailEmpiricalTestFailed,
				FindingID: f.ID,
				Count:     1,
			})
		}
	}
}

func appendNote(base, extra string) string {
	trimmed := strings.TrimSpace(base)
	if trimmed == "" {
		return extra
	}
	return trimmed + " | " + extra
}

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
		opened, openErr := snapshot.OpenTreeFS(ctx, repoRoot, req.TreeSHA)
		if openErr != nil {
			return nil, fmt.Errorf("open snapshot TreeFS for %s: %w", req.TreeSHA, openErr)
		}
		treeFS = opened
	}
	closeTreeOnErr := true
	defer func() {
		if closeTreeOnErr && treeFS != nil {
			_ = treeFS.Close()
		}
	}()

	cfg, err := o.effectiveConfig(crHome)
	if err != nil {
		return nil, err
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
	specDocsBlock, omittedSpecDocs, specDocsComplete, specDocsBytes := BuildSpecDocsBlock(specSrc, specDisc.Paths, specModel)
	repoCtx.SpecDocsBlock = specDocsBlock
	repoCtx.OmittedSpecDocs = omittedSpecDocs
	repoCtx.SpecDocsComplete = specDocsComplete
	repoCtx.SpecDocsBytes = specDocsBytes
	repoCtx.SpecDocsOmitted = len(omittedSpecDocs)
	specDiffBody, _, _ := buildInlineShardDiff(req.NetDiff)
	if diffpack.EffectivePromptBytes(specDiffBody) <= inlineCapForModel(specModel) {
		repoCtx.SpecInlineDiff = specDiffBody
		repoCtx.SpecDiffComplete = true
	}

	shards := PlanShards(repoRoot, req.NetDiff, req.ChangedFiles, cfg.Session)
	shards = packReviewShards(treeFS, shards, lenses)
	contextCompileMs := elapsedMs(o.now().Sub(compileStart))
	shardPatchPaths := writeShardPatches(stateRoot, &layout, req.SessionID, shards, patchPath)
	ckpt := openWaveCheckpoint(stateRoot, req.TreeSHA, req.BaseTreeSHA, allPrecedents, &cfg, req.NoCache)

	prep := &round1Prep{
		repoRoot:          repoRoot,
		round:             effRound,
		layout:            layout,
		stateRoot:         stateRoot,
		cfg:               cfg,
		rec:               rec,
		sessionDir:        sessionDir,
		canonicalDocs:     docs,
		matchedPrecedents: matched,
		specDisc:          specDisc,
		manifest:          manifest,
		repoCtx:           repoCtx,
		shards:            shards,
		shardPatchPaths:   shardPatchPaths,
		treeFS:            treeFS,
		contextCompileMs:  contextCompileMs,
		ckpt:              ckpt,
		warnings:          warnings,
	}
	prep.tasks, prep.skippedSummaries = o.buildWaveTasks(prep, req, lenses, specDisc.Found, archAnalysis.Active)
	closeOnErr = false
	closeTreeOnErr = false
	return prep, nil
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
	skipped = make([]protocol.LensRunSummary, 0)
	nonTier3 := hasNonTier3Shards(prep.shards)
	recordSkip := func(l *lens.ResolvedLens, reason string) {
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
		})
	}

	for i := range lenses {
		l := lenses[i]
		if !l.Enabled {
			recordSkip(&l, skipReasonDisabled)
			continue
		}
		if isGlobalWaveLens(l.ID) {
			reason := o.globalLensSkipReason(&l, req, specFound, archActive)
			if reason != "" {
				recordSkip(&l, reason)
				continue
			}
			if l.ID == lensIDArchitecture {
				archCtxs := buildArchShardContextsForModel(prep, l.Model)
				for k := range archCtxs {
					ctxCopy := archCtxs[k]
					tasks = append(tasks, waveTask{lens: l, repoCtx: &ctxCopy})
				}
				continue
			}
			tasks = append(tasks, waveTask{lens: l, repoCtx: &prep.repoCtx})
			continue
		}
		if len(prep.shards) == 0 {
			if !lens.ShouldActivate(&l, req.ChangedFiles) {
				recordSkip(&l, skipReasonPathFilter)
				continue
			}
			tasks = append(tasks, waveTask{lens: l, repoCtx: &prep.repoCtx})
			continue
		}
		for j := range prep.shards {
			s := &prep.shards[j]
			reason := shardLensSkipReason(&l, s, nonTier3)
			if reason != "" {
				recordSkip(&l, reason)
				continue
			}
			scoped := buildShardRepoContext(prep, s, len(prep.shards))
			tasks = append(tasks, waveTask{lens: l, shard: s, repoCtx: &scoped})
		}
	}
	return tasks, skipped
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
	report      *LensReport
	summary     protocol.LensRunSummary
	warning     *protocol.Warning
	inputTokens int64
	aborted     bool
}

func (o *Orchestrator) executeLenses(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
) (reports []LensReport, summaries []protocol.LensRunSummary, warnings []protocol.Warning, totalInputTokens int64, budgetExceeded bool) {
	count := len(prep.tasks)
	if count == 0 {
		return nil, nil, nil, 0, false
	}

	waveCtx, cancelWave := context.WithCancel(ctx)
	defer cancelWave()

	results := make([]lensExecResult, count)
	concurrency := max(1, prep.cfg.Concurrency)
	sem := make(chan struct{}, concurrency)

	var usedTokens atomic.Int64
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
			if res.inputTokens > 0 {
				nowUsed := usedTokens.Add(res.inputTokens)
				if req.MaxInputTokens > 0 && req.PriorInputTokens+nowUsed > req.MaxInputTokens {
					exceeded.Store(true)
					cancelWave()
				}
			}
		}(i)
	}
	wg.Wait()

	for i := range results {
		res := &results[i]
		if res.aborted {
			continue
		}
		summaries = append(summaries, res.summary)
		if res.report != nil {
			reports = append(reports, *res.report)
		}
		if res.warning != nil {
			warnings = append(warnings, *res.warning)
		}
	}
	return reports, summaries, warnings, usedTokens.Load(), exceeded.Load()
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
		return o.recordLensFailure(prep, req.SessionID, l, l.Runner, 0, 0, 0, nil, err)
	}
	readOnlyDirs := appendExistingDir(assetDirs, prep.sessionDir)

	runnerName := defaultIfEmpty(l.Runner, defaultIfEmpty(prep.cfg.LeadReviewer.Runner, config.DefaultRunner))
	r, err := o.runnerFactory(runnerName)
	if err != nil {
		return o.recordLensFailure(prep, req.SessionID, l, runnerName, 0, 0, 0, nil, err)
	}

	rulePrecedents := make([]memory.Precedent, 0)
	for i := range prep.matchedPrecedents {
		if prep.matchedPrecedents[i].Kind == protocol.PrecedentKindRule {
			rulePrecedents = append(rulePrecedents, prep.matchedPrecedents[i])
		}
	}

	start := o.now()
	outcome, runErr := o.verificationRunner.RunVerification(ctx, &VerificationRequest{
		RepoRoot:       prep.repoRoot,
		SessionID:      req.SessionID,
		BaseRef:        req.BaseRef,
		TreeSHA:        req.TreeSHA,
		NetDiff:        req.NetDiff,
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
		Effort:         lensReasoningEffort(l),
	})
	dur := outcome.Duration
	if dur <= 0 {
		dur = o.now().Sub(start)
	}

	effRunner := defaultIfEmpty(outcome.RunnerName, runnerName)
	effModel := defaultIfEmpty(outcome.Model, l.Model)
	if runErr != nil {
		return o.recordLensFailure(prep, req.SessionID, l, effRunner, dur, 0, 0, nil, runErr)
	}

	if outcome.EnvUnavailable {
		msg := strings.TrimSpace(outcome.Reason)
		if msg == "" {
			msg = "verification environment unavailable"
		}
		payload := &telemetry.RunnerInvocationPayload{
			Role:            l.ID,
			LensSource:      toTelemetryLensSource(l.ResolvedSource),
			SandboxMode:     l.SandboxMode,
			Runner:          effRunner,
			Model:           effModel,
			Status:          telemetry.RunnerStatusEnvUnavailable,
			SkipOrErrorCode: protocol.WarningVerificationEnvUnavailable,
			DurationMs:      elapsedMs(dur),
			OutputBytes:     int64(len(outcome.Report)),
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
		}
	}

	if strings.TrimSpace(outcome.Report) == "" {
		return o.recordLensFailure(prep, req.SessionID, l, effRunner, dur, 0, 0, nil, errors.New("empty verification report"))
	}

	payload := &telemetry.RunnerInvocationPayload{
		Role:        l.ID,
		LensSource:  toTelemetryLensSource(l.ResolvedSource),
		SandboxMode: l.SandboxMode,
		Runner:      effRunner,
		Model:       effModel,
		Status:      telemetry.RunnerStatusOK,
		DurationMs:  elapsedMs(dur),
		OutputBytes: int64(len(outcome.Report)),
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
		inputTokens: outcome.Tokens.InputTokens,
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
		return o.recordLensFailure(prep, req.SessionID, l, cmdName, dur, int64(len(prompt)), 0, nil, err)
	}
	if strings.TrimSpace(res.Output) == "" {
		return o.recordLensFailure(prep, req.SessionID, l, cmdName, dur, int64(len(prompt)), 0, nil, errors.New("empty native command output"))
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
		warning:     buildAmplificationWarning(l.ID, prompt, res.Tokens.InputTokens),
		inputTokens: res.Tokens.InputTokens,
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
		return o.recordLensFailure(prep, req.SessionID, l, l.Runner, 0, 0, 0, nil, err)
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
		return o.recordLensFailure(prep, req.SessionID, l, runnerName, 0, int64(len(prompt)), lensMaxTurns(l, repoCtx), repoCtx, err)
	}

	maxTurns := lensMaxTurns(l, repoCtx)
	start := o.now()
	res, err := r.Run(ctx, protocol.RunRequest{
		Role:         l.ID,
		WorkDir:      prep.repoRoot,
		SandboxMode:  protocol.SandboxRepoReadOnly,
		ReadOnlyDirs: readOnlyDirs,
		Prompt:       prompt,
		JSONSchema:   "", // Review Lenses always emit free Markdown.
		Model:        l.Model,
		Effort:       lensReasoningEffort(l),
		MaxTurns:     maxTurns,
		Timeout:      timeout,
		Ephemeral:    !prep.cfg.Session.KeepRunnerSessions,
	})
	dur := res.Duration
	if dur <= 0 {
		dur = o.now().Sub(start)
	}
	if err != nil {
		if o.canRetryArchZeroTool(ctx, req, repoCtx, l, timeout, err) {
			return o.executeArchZeroToolRetry(ctx, req, prep, r, l, readOnlyDirs, prompt, runnerName, dur, timeout, err)
		}
		if o.canRetryMaxTurns(ctx, l, err) {
			return o.executeMaxTurnsZeroToolRetry(ctx, req, prep, r, l, readOnlyDirs, prompt, runnerName, dur, timeout, maxTurns, res.Tokens, repoCtx, err)
		}
		return o.recordLensFailure(prep, req.SessionID, l, runnerName, dur, int64(len(prompt)), maxTurns, repoCtx, err)
	}
	if strings.TrimSpace(res.Output) == "" {
		return o.recordLensFailure(prep, req.SessionID, l, runnerName, dur, int64(len(prompt)), maxTurns, repoCtx, errors.New("empty lens report"))
	}

	payload := &telemetry.RunnerInvocationPayload{
		Role:                l.ID,
		LensSource:          toTelemetryLensSource(l.ResolvedSource),
		SandboxMode:         protocol.SandboxRepoReadOnly,
		Runner:              runnerName,
		Model:               l.Model,
		Status:              telemetry.RunnerStatusOK,
		ArchitectureSignals: effectiveArchSignals(prep, l),
		DurationMs:          elapsedMs(dur),
		PromptBytes:         int64(len(prompt)),
		OutputBytes:         int64(len(res.Output)),
		MaxTurns:            intPtrIfPositive(maxTurns),
	}
	applyPackTelemetry(payload, l, repoCtx)
	fillTokenTelemetry(payload, finalizeInvocationTokens(&prep.cfg, l.ID, runnerName, l.Model, res.Tokens))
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
		warning:     buildAmplificationWarning(l.ID, prompt, res.Tokens.InputTokens),
		inputTokens: res.Tokens.InputTokens,
	}
}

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
		DurationMs:          elapsedMs(dur),
		PromptBytes:         promptBytes,
		MaxTurns:            intPtrIfPositive(maxTurns),
	}
	applyPackTelemetry(payload, l, repoCtx)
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
	}
}

func (o *Orchestrator) runLeadRound1(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
	reports []LensReport,
	lensRuns []protocol.LensRunSummary,
) (protocol.LeadRound1Output, int64, error) {
	leadRunnerName := defaultIfEmpty(prep.cfg.LeadReviewer.Runner, config.DefaultRunner)
	leadRunner, err := o.runnerFactory(leadRunnerName)
	if err != nil {
		return protocol.LeadRound1Output{}, 0, fmt.Errorf("init lead reviewer runner %q: %w", leadRunnerName, err)
	}
	leadTimeout := prep.cfg.LeadReviewer.Timeout.Std()
	if leadTimeout <= 0 {
		leadTimeout = config.DefaultLeadTimeout
	}
	readOnlyDirs := existingSessionDirs(&prep.layout, req.SessionID)
	chunks := chunkLensReports(reports)
	if len(chunks) == 1 {
		return o.invokeLeadRound1Chunk(ctx, leadRunner, leadRunnerName, leadTimeout, readOnlyDirs, req, prep, chunks[0], lensRuns)
	}

	outputs := make([]protocol.LeadRound1Output, len(chunks))
	tokens := make([]int64, len(chunks))
	errs := make([]error, len(chunks))
	concurrency := max(1, prep.cfg.Concurrency)
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i := range chunks {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			outputs[idx], tokens[idx], errs[idx] = o.invokeLeadRound1Chunk(ctx, leadRunner, leadRunnerName, leadTimeout, readOnlyDirs, req, prep, chunks[idx], lensRuns)
		}(i)
	}
	wg.Wait()
	var totalTokens int64
	for _, t := range tokens {
		totalTokens += t
	}
	for _, chunkErr := range errs {
		if chunkErr != nil {
			return protocol.LeadRound1Output{}, totalTokens, chunkErr
		}
	}
	return mergeLeadRound1Outputs(outputs), totalTokens, nil
}

func (o *Orchestrator) invokeLeadRound1Chunk(
	ctx context.Context,
	leadRunner protocol.Runner,
	leadRunnerName string,
	leadTimeout time.Duration,
	readOnlyDirs []string,
	req *protocol.Round1Request,
	prep *round1Prep,
	reports []LensReport,
	lensRuns []protocol.LensRunSummary,
) (protocol.LeadRound1Output, int64, error) {
	prompt := BuildLeadRound1Prompt(&LeadRound1PromptInput{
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
		LensRuns:           lensRuns,
	})
	schemaRes, err := runner.RunWithSchemaRetry(ctx, leadRunner, protocol.RunRequest{
		Role:             leadRoleName,
		WorkDir:          prep.repoRoot,
		SandboxMode:      protocol.SandboxRepoReadOnly,
		ReadOnlyDirs:     readOnlyDirs,
		Prompt:           prompt,
		JSONSchema:       LeadRound1JSONSchema,
		Model:            prep.cfg.LeadReviewer.Model,
		Effort:           protocol.ReasoningEffortMedium,
		Timeout:          leadTimeout,
		Ephemeral:        true,
		CleanOrphanRetry: !prep.cfg.Session.KeepRunnerSessions,
	})
	o.recordLeadTelemetry(prep.rec, &prep.cfg, req.SessionID, prep.round, leadRunnerName, prep.cfg.LeadReviewer.Model, prompt, &schemaRes, err)
	if err != nil {
		return protocol.LeadRound1Output{}, schemaRes.Tokens.InputTokens, fmt.Errorf("lead reviewer round %d failed: %w", prep.round, err)
	}

	var out protocol.LeadRound1Output
	if err := json.Unmarshal(schemaRes.JSON, &out); err != nil {
		return protocol.LeadRound1Output{}, schemaRes.Tokens.InputTokens, fmt.Errorf("unmarshal lead reviewer round %d output: %w", prep.round, err)
	}
	normalizeRound1Output(&out, prep.matchedPrecedents)
	return out, schemaRes.Tokens.InputTokens, nil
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

func (*Orchestrator) recordLeadTelemetry(
	rec *telemetry.Recorder,
	cfg *config.Config,
	sessionID string,
	round int,
	runnerName, model, prompt string,
	res *runner.SchemaRunResult,
	err error,
) {
	var safe runner.SchemaRunResult
	if res != nil {
		safe = *res
	}
	status := telemetry.RunnerStatusOK
	errCode := ""
	switch {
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
	tokens := finalizeInvocationTokens(cfg, leadRoleName, runnerName, model, safe.Tokens)
	fillTokenTelemetry(payload, tokens)
	rec.RecordRunnerInvocation(sessionID, round, payload)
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
		f.VerificationLevel, f.RequiresVerification = protocol.NormalizeVerification(f.VerificationLevel, f.RequiresVerification)
	}
	applyRound2PrecedentSuppressions(out, precedents)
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
