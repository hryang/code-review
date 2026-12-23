package reviewer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/telemetry"
)

const (
	sessionsDirName    = "sessions"
	leadRoleName       = "lead_reviewer"
	lensIDSpec         = "spec"
	lensIDVerification = "verification"
)

// VerificationRequest describes inputs passed to the pluggable VerificationExecutor.
type VerificationRequest struct {
	RepoRoot             string
	SessionID            string
	BaseRef              string
	TreeSHA              string
	NetDiff              string
	PatchPath            string
	ChangedFiles         []string
	SpecPaths            []string
	CanonicalDocs        []string
	RulePrecedents       []memory.Precedent
	Lens                 lens.ResolvedLens
	AssetDirs            []string
	ReadOnlyDirs         []string
	DiffManifest         DiffManifest
	BatchPhase           protocol.BatchPhase
	BatchIndex           int
	TotalBatches         int
	BatchFiles           []string
	GlobalChangeOverview string
	Timeout              time.Duration
	Runner               protocol.Runner
	Config               config.VerificationConfig
	LeadModel            string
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
// sandbox (plugged in by Ticket 11 with /tmp TreeSHA worktrees and test topology).
type VerificationExecutor interface {
	RunVerification(ctx context.Context, req *VerificationRequest) (VerificationOutcome, error)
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
		o.runnerFactory = runner.NewByName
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
	warnings          []protocol.Warning
	runnable          []lens.ResolvedLens
	skippedSummaries  []protocol.LensRunSummary
}

// StartRound1 resolves lenses and repository context, runs eligible Review Lenses
// concurrently with partial-failure degradation, and arbitrates via Lead Reviewer.
func (o *Orchestrator) StartRound1(ctx context.Context, req protocol.Round1Request) (protocol.Round1Result, error) { //nolint:gocritic // matches protocol.ReviewOrchestrator interface signature
	if strings.TrimSpace(req.RepoRoot) == "" {
		return protocol.Round1Result{}, errors.New("repo root is required")
	}

	prep, err := o.prepareRound1(ctx, &req)
	if err != nil {
		return protocol.Round1Result{}, err
	}
	defer func() { _ = prep.stateRoot.Close() }()

	reports, runSummaries, runWarnings := o.executeLenses(ctx, &req, prep)
	warnings := slices.Concat(prep.warnings, runWarnings)
	lensRuns := slices.Concat(prep.skippedSummaries, runSummaries)

	if len(prep.runnable) > 0 && len(reports) == 0 {
		return protocol.Round1Result{}, formatBatchScopeError(&req, formatAllLensesFailedError(len(prep.runnable), runWarnings))
	}
	if req.BatchPhase == protocol.BatchPhaseHolisticFinal {
		if holisticErr := checkMandatoryHolisticLenses(runWarnings); holisticErr != nil {
			return protocol.Round1Result{}, holisticErr
		}
	}

	leadOut, resumeToken, err := o.runLeadRound1(ctx, &req, prep, reports, lensRuns)
	if err != nil {
		return protocol.Round1Result{}, formatBatchScopeError(&req, err)
	}

	return protocol.Round1Result{
		Output:           leadOut,
		LensRuns:         lensRuns,
		Warnings:         warnings,
		ResolvedSpecPath: prep.specDisc.ResolvedSpecPath,
		ResumeToken:      resumeToken,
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
	matchedPrecedents := matchPrecedentsForFindings(allPrecedents, req.Findings)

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

	schemaRes, err := runner.RunWithSchemaRetry(ctx, leadRunner, protocol.RunRequest{
		Role:         leadRoleName,
		WorkDir:      repoRoot,
		SandboxMode:  protocol.SandboxRepoReadOnly,
		ReadOnlyDirs: readOnlyDirs,
		Prompt:       prompt,
		JSONSchema:   LeadRound2JSONSchema,
		ResumeToken:  req.ResumeToken,
		Model:        cfg.LeadReviewer.Model,
		Timeout:      leadTimeout,
	})
	o.recordLeadTelemetry(rec, req.SessionID, req.Round, leadRunnerName, cfg.LeadReviewer.Model, prompt, &schemaRes, err)
	if err != nil {
		return protocol.ReplyRoundResult{}, fmt.Errorf("lead reviewer round %d failed: %w", req.Round, err)
	}

	var out protocol.LeadRound2Output
	if err := json.Unmarshal(schemaRes.JSON, &out); err != nil {
		return protocol.ReplyRoundResult{}, fmt.Errorf("unmarshal lead reviewer round %d output: %w", req.Round, err)
	}
	normalizeRound2Output(&out)

	resumeToken := schemaRes.ResumeToken
	if resumeToken == "" {
		resumeToken = req.ResumeToken
	}

	return protocol.ReplyRoundResult{
		Output:      out,
		LensRuns:    []protocol.LensRunSummary{},
		Warnings:    []protocol.Warning{},
		ResumeToken: resumeToken,
	}, nil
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
	if !specDisc.Found && specDisc.Warning != nil && req.BatchPhase != protocol.BatchPhasePackageBatch {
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
		CanonicalDocs:        docs,
		LinterConfigs:        DetectLinterConfigs(repoRoot),
		TrustBoundary:        BuildProjectTrustBoundary(repoRoot, &docs),
		CommitLog:            readCommitLog(ctx, repoRoot, req.BaseRef),
		SpecPaths:            specDisc.Paths,
		MatchedPrecedents:    matched,
		DiffManifest:         manifest,
		Architecture:         archAnalysis,
		PatchPath:            patchPath,
		BaseRef:              req.BaseRef,
		BatchPhase:           req.BatchPhase,
		BatchIndex:           req.BatchIndex,
		TotalBatches:         req.TotalBatches,
		BatchFiles:           req.BatchFiles,
		GlobalChangeOverview: req.GlobalChangeOverview,
	}

	runnable, skipped := o.partitionLenses(rec, req, effRound, lenses, specDisc.Found, archAnalysis.Active)
	closeOnErr = false
	return &round1Prep{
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
		warnings:          warnings,
		runnable:          runnable,
		skippedSummaries:  skipped,
	}, nil
}

func (o *Orchestrator) partitionLenses(
	rec *telemetry.Recorder,
	req *protocol.Round1Request,
	round int,
	lenses []lens.ResolvedLens,
	specFound bool,
	archActive bool,
) (runnable []lens.ResolvedLens, skipped []protocol.LensRunSummary) {
	skipped = make([]protocol.LensRunSummary, 0)
	runnable = make([]lens.ResolvedLens, 0, len(lenses))
	for i := range lenses {
		l := lenses[i]
		reason := o.skipReasonForLens(&l, req, specFound, archActive)
		if reason != "" {
			skipped = append(skipped, protocol.LensRunSummary{
				Lens:           l.ID,
				Status:         "skipped",
				ResolvedSource: l.ResolvedSource,
				SkipReason:     reason,
			})
			rec.RecordRunnerInvocation(req.SessionID, round, &telemetry.RunnerInvocationPayload{
				Role:            l.ID,
				LensSource:      toTelemetryLensSource(l.ResolvedSource),
				SandboxMode:     l.SandboxMode,
				Runner:          l.Runner,
				Model:           l.Model,
				Status:          telemetry.RunnerStatusSkipped,
				SkipOrErrorCode: reason,
			})
			continue
		}
		runnable = append(runnable, l)
	}
	return runnable, skipped
}

func (o *Orchestrator) skipReasonForLens(l *lens.ResolvedLens, req *protocol.Round1Request, specFound, archActive bool) string {
	if !l.Enabled {
		return "disabled"
	}
	if req.BatchPhase == protocol.BatchPhasePackageBatch && l.ID == lensIDSpec {
		return "deferred_to_holistic_final"
	}
	if req.BatchPhase == protocol.BatchPhaseHolisticFinal {
		return o.holisticFinalSkipReason(l, req, specFound)
	}
	switch {
	case l.ID == lensIDSpec && !specFound:
		return protocol.WarningSpecSourceNotFound
	case l.ID == lensIDArchitecture && !l.Always && len(l.Paths) == 0 && !archActive:
		return "no_architectural_signals"
	case l.ID == lensIDVerification:
		return o.verificationSkipReason(req)
	case !lens.ShouldActivate(l, req.ChangedFiles):
		return "path_filter"
	default:
		return ""
	}
}

func (o *Orchestrator) holisticFinalSkipReason(l *lens.ResolvedLens, req *protocol.Round1Request, specFound bool) string {
	switch l.ID {
	case lensIDSpec:
		if !specFound {
			return protocol.WarningSpecSourceNotFound
		}
		return ""
	case lensIDArchitecture:
		return ""
	case lensIDVerification:
		return o.verificationSkipReason(req)
	default:
		return "handled_in_package_batch"
	}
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
	report  *LensReport
	summary protocol.LensRunSummary
	warning *protocol.Warning
}

func (o *Orchestrator) executeLenses(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
) (reports []LensReport, summaries []protocol.LensRunSummary, warnings []protocol.Warning) {
	count := len(prep.runnable)
	if count == 0 {
		return nil, nil, nil
	}

	results := make([]lensExecResult, count)
	concurrency := max(1, prep.cfg.Concurrency)
	sem := make(chan struct{}, concurrency)

	var wg sync.WaitGroup
	for i := range count {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			l := prep.runnable[idx]
			results[idx] = o.executeOneLens(ctx, req, prep, &l)
		}(i)
	}
	wg.Wait()

	for i := range results {
		res := &results[i]
		summaries = append(summaries, res.summary)
		if res.report != nil {
			reports = append(reports, *res.report)
		}
		if res.warning != nil {
			warnings = append(warnings, *res.warning)
		}
	}
	return reports, summaries, warnings
}

func (o *Orchestrator) executeOneLens(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
	l *lens.ResolvedLens,
) lensExecResult {
	timeout := prep.cfg.Lenses[l.ID].Timeout.Std()
	if timeout <= 0 {
		timeout = config.DefaultLensTimeout
	}

	if l.ID == lensIDVerification {
		return o.executeVerificationLens(ctx, req, prep, l, timeout)
	}
	if l.ResolvedSource == protocol.LensResolvedNativeCmd {
		return o.executeNativeCmdLens(ctx, req, prep, l, timeout)
	}
	return o.executeSkillLens(ctx, req, prep, l, timeout)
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
		return o.recordLensFailure(prep, req.SessionID, l, l.Runner, 0, 0, err)
	}
	readOnlyDirs := appendExistingDir(assetDirs, prep.sessionDir)

	runnerName := defaultIfEmpty(l.Runner, defaultIfEmpty(prep.cfg.LeadReviewer.Runner, config.DefaultRunner))
	r, err := o.runnerFactory(runnerName)
	if err != nil {
		return o.recordLensFailure(prep, req.SessionID, l, runnerName, 0, 0, err)
	}

	rulePrecedents := make([]memory.Precedent, 0)
	for i := range prep.matchedPrecedents {
		if prep.matchedPrecedents[i].Kind == protocol.PrecedentKindRule {
			rulePrecedents = append(rulePrecedents, prep.matchedPrecedents[i])
		}
	}

	start := o.now()
	outcome, runErr := o.verificationRunner.RunVerification(ctx, &VerificationRequest{
		RepoRoot:             prep.repoRoot,
		SessionID:            req.SessionID,
		BaseRef:              req.BaseRef,
		TreeSHA:              req.TreeSHA,
		NetDiff:              req.NetDiff,
		PatchPath:            prep.repoCtx.PatchPath,
		ChangedFiles:         req.ChangedFiles,
		SpecPaths:            prep.specDisc.Paths,
		CanonicalDocs:        prep.canonicalDocs.All(),
		RulePrecedents:       rulePrecedents,
		Lens:                 *l,
		AssetDirs:            assetDirs,
		ReadOnlyDirs:         readOnlyDirs,
		DiffManifest:         prep.manifest,
		BatchPhase:           prep.repoCtx.BatchPhase,
		BatchIndex:           prep.repoCtx.BatchIndex,
		TotalBatches:         prep.repoCtx.TotalBatches,
		BatchFiles:           prep.repoCtx.BatchFiles,
		GlobalChangeOverview: prep.repoCtx.GlobalChangeOverview,
		Timeout:              timeout,
		Runner:               r,
		Config:               prep.cfg.Verification,
		LeadModel:            prep.cfg.LeadReviewer.Model,
	})
	dur := outcome.Duration
	if dur <= 0 {
		dur = o.now().Sub(start)
	}

	effRunner := defaultIfEmpty(outcome.RunnerName, runnerName)
	effModel := defaultIfEmpty(outcome.Model, l.Model)
	if runErr != nil {
		return o.recordLensFailure(prep, req.SessionID, l, effRunner, dur, 0, runErr)
	}

	if outcome.EnvUnavailable {
		msg := strings.TrimSpace(outcome.Reason)
		if msg == "" {
			msg = "verification environment unavailable"
		}
		prep.rec.RecordRunnerInvocation(req.SessionID, prep.round, &telemetry.RunnerInvocationPayload{
			Role:            l.ID,
			LensSource:      toTelemetryLensSource(l.ResolvedSource),
			SandboxMode:     l.SandboxMode,
			Runner:          effRunner,
			Model:           effModel,
			Status:          telemetry.RunnerStatusEnvUnavailable,
			SkipOrErrorCode: protocol.WarningVerificationEnvUnavailable,
			DurationMs:      elapsedMs(dur),
			OutputBytes:     int64(len(outcome.Report)),
			InputTokens:     optionalTokenPtr(outcome.Tokens.InputTokens),
			OutputTokens:    optionalTokenPtr(outcome.Tokens.OutputTokens),
		})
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
		return o.recordLensFailure(prep, req.SessionID, l, effRunner, dur, 0, errors.New("empty verification report"))
	}

	prep.rec.RecordRunnerInvocation(req.SessionID, prep.round, &telemetry.RunnerInvocationPayload{
		Role:         l.ID,
		LensSource:   toTelemetryLensSource(l.ResolvedSource),
		SandboxMode:  l.SandboxMode,
		Runner:       effRunner,
		Model:        effModel,
		Status:       telemetry.RunnerStatusOK,
		DurationMs:   elapsedMs(dur),
		OutputBytes:  int64(len(outcome.Report)),
		InputTokens:  optionalTokenPtr(outcome.Tokens.InputTokens),
		OutputTokens: optionalTokenPtr(outcome.Tokens.OutputTokens),
	})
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
	}
}

func (o *Orchestrator) executeNativeCmdLens(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
	l *lens.ResolvedLens,
	timeout time.Duration,
) lensExecResult {
	prompt := BuildLensPrompt(&LensPromptInput{
		Lens:    l,
		Context: &prep.repoCtx,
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
		return o.recordLensFailure(prep, req.SessionID, l, cmdName, dur, int64(len(prompt)), err)
	}
	if strings.TrimSpace(res.Output) == "" {
		return o.recordLensFailure(prep, req.SessionID, l, cmdName, dur, int64(len(prompt)), errors.New("empty native command output"))
	}

	prep.rec.RecordRunnerInvocation(req.SessionID, prep.round, &telemetry.RunnerInvocationPayload{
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
		InputTokens:         optionalTokenPtr(res.Tokens.InputTokens),
		OutputTokens:        optionalTokenPtr(res.Tokens.OutputTokens),
	})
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
	}
}

func (o *Orchestrator) executeSkillLens(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
	l *lens.ResolvedLens,
	timeout time.Duration,
) lensExecResult {
	assetDirs, err := lens.MaterializeAssets(o.cacheRoot, l)
	if err != nil {
		return o.recordLensFailure(prep, req.SessionID, l, l.Runner, 0, 0, err)
	}
	readOnlyDirs := appendExistingDir(assetDirs, prep.sessionDir)

	prompt := BuildLensPrompt(&LensPromptInput{
		Lens:      l,
		Context:   &prep.repoCtx,
		AssetDirs: assetDirs,
	})

	runnerName := defaultIfEmpty(l.Runner, defaultIfEmpty(prep.cfg.LeadReviewer.Runner, config.DefaultRunner))
	r, err := o.runnerFactory(runnerName)
	if err != nil {
		return o.recordLensFailure(prep, req.SessionID, l, runnerName, 0, int64(len(prompt)), err)
	}

	start := o.now()
	res, err := r.Run(ctx, protocol.RunRequest{
		Role:         l.ID,
		WorkDir:      prep.repoRoot,
		SandboxMode:  protocol.SandboxRepoReadOnly,
		ReadOnlyDirs: readOnlyDirs,
		Prompt:       prompt,
		JSONSchema:   "", // Review Lenses always emit free Markdown.
		Model:        l.Model,
		Timeout:      timeout,
	})
	dur := res.Duration
	if dur <= 0 {
		dur = o.now().Sub(start)
	}
	if err != nil {
		return o.recordLensFailure(prep, req.SessionID, l, runnerName, dur, int64(len(prompt)), err)
	}
	if strings.TrimSpace(res.Output) == "" {
		return o.recordLensFailure(prep, req.SessionID, l, runnerName, dur, int64(len(prompt)), errors.New("empty lens report"))
	}

	prep.rec.RecordRunnerInvocation(req.SessionID, prep.round, &telemetry.RunnerInvocationPayload{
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
		InputTokens:         optionalTokenPtr(res.Tokens.InputTokens),
		OutputTokens:        optionalTokenPtr(res.Tokens.OutputTokens),
	})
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

func (*Orchestrator) recordLensFailure(
	prep *round1Prep,
	sessionID string,
	l *lens.ResolvedLens,
	runnerName string,
	dur time.Duration,
	promptBytes int64,
	err error,
) lensExecResult {
	isTimeout := errors.Is(err, runner.ErrTimeout) || errors.Is(err, context.DeadlineExceeded)
	statusStr := "failed"
	telStatus := telemetry.RunnerStatusError
	warnCode := protocol.WarningLensFailed
	if isTimeout {
		statusStr = "timeout"
		telStatus = telemetry.RunnerStatusTimeout
		warnCode = protocol.WarningLensTimeout
	}

	prep.rec.RecordRunnerInvocation(sessionID, prep.round, &telemetry.RunnerInvocationPayload{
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
	})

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
) (protocol.LeadRound1Output, string, error) {
	prompt := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef:              req.BaseRef,
		TreeSHA:              req.TreeSHA,
		NetDiff:              req.NetDiff,
		SnapshotPatchPath:    prep.repoCtx.PatchPath,
		ResolvedSpecPath:     prep.specDisc.ResolvedSpecPath,
		SpecPaths:            prep.specDisc.Paths,
		ModifiedDesignDocs:   prep.repoCtx.Architecture.ModifiedDesignDocs,
		CanonicalDocs:        prep.canonicalDocs,
		Precedents:           prep.matchedPrecedents,
		Reports:              reports,
		LensRuns:             lensRuns,
		BatchPhase:           req.BatchPhase,
		GlobalChangeOverview: req.GlobalChangeOverview,
		PriorBatchesDigest:   req.PriorBatchesDigest,
	})

	leadRunnerName := defaultIfEmpty(prep.cfg.LeadReviewer.Runner, config.DefaultRunner)
	leadRunner, err := o.runnerFactory(leadRunnerName)
	if err != nil {
		return protocol.LeadRound1Output{}, "", fmt.Errorf("init lead reviewer runner %q: %w", leadRunnerName, err)
	}
	leadTimeout := prep.cfg.LeadReviewer.Timeout.Std()
	if leadTimeout <= 0 {
		leadTimeout = config.DefaultLeadTimeout
	}

	readOnlyDirs := existingSessionDirs(&prep.layout, req.SessionID)
	schemaRes, err := runner.RunWithSchemaRetry(ctx, leadRunner, protocol.RunRequest{
		Role:         leadRoleName,
		WorkDir:      prep.repoRoot,
		SandboxMode:  protocol.SandboxRepoReadOnly,
		ReadOnlyDirs: readOnlyDirs,
		Prompt:       prompt,
		JSONSchema:   LeadRound1JSONSchema,
		Model:        prep.cfg.LeadReviewer.Model,
		Timeout:      leadTimeout,
	})
	o.recordLeadTelemetry(prep.rec, req.SessionID, prep.round, leadRunnerName, prep.cfg.LeadReviewer.Model, prompt, &schemaRes, err)
	if err != nil {
		return protocol.LeadRound1Output{}, "", fmt.Errorf("lead reviewer round %d failed: %w", prep.round, err)
	}

	var out protocol.LeadRound1Output
	if err := json.Unmarshal(schemaRes.JSON, &out); err != nil {
		return protocol.LeadRound1Output{}, "", fmt.Errorf("unmarshal lead reviewer round %d output: %w", prep.round, err)
	}
	normalizeRound1Output(&out)
	return out, schemaRes.ResumeToken, nil
}

func (*Orchestrator) recordLeadTelemetry(
	rec *telemetry.Recorder,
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

	rec.RecordRunnerInvocation(sessionID, round, &telemetry.RunnerInvocationPayload{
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
		InputTokens:     optionalTokenPtr(safe.Tokens.InputTokens),
		OutputTokens:    optionalTokenPtr(safe.Tokens.OutputTokens),
	})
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

func matchPrecedentsForFindings(all []memory.Precedent, findings []protocol.Finding) []memory.Precedent {
	if len(all) == 0 || len(findings) == 0 {
		return nil
	}
	files := make([]string, 0, len(findings))
	for i := range findings {
		if findings[i].File != "" {
			files = append(files, findings[i].File)
		}
	}
	return memory.MatchPrecedents(all, files)
}

func normalizeRound1Output(out *protocol.LeadRound1Output) {
	if out.NewFindings == nil {
		out.NewFindings = []protocol.LeadNewFinding{}
	}
	if out.SuppressedByPrecedent == nil {
		out.SuppressedByPrecedent = []protocol.SuppressedFinding{}
	}
	for i := range out.NewFindings {
		if out.NewFindings[i].Lenses == nil {
			out.NewFindings[i].Lenses = []string{}
		}
	}
}

func normalizeRound2Output(out *protocol.LeadRound2Output) {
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
		if out.DeltaNewFindings[i].Lenses == nil {
			out.DeltaNewFindings[i].Lenses = []string{}
		}
	}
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

func checkMandatoryHolisticLenses(warnings []protocol.Warning) error {
	var failed []string
	for _, w := range warnings {
		if (w.Lens == lensIDSpec || w.Lens == lensIDArchitecture) &&
			(w.Code == protocol.WarningLensFailed || w.Code == protocol.WarningLensTimeout) {
			failed = append(failed, fmt.Sprintf("[%s/%s] %s", w.Lens, w.Code, strings.TrimSpace(w.Message)))
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("holistic_final mandatory lens failed: %s", strings.Join(failed, "; "))
	}
	return nil
}

func formatBatchScopeError(req *protocol.Round1Request, err error) error {
	if err == nil || req == nil {
		return err
	}
	switch req.BatchPhase {
	case protocol.BatchPhasePackageBatch:
		return fmt.Errorf("batch %d/%d: %w", req.BatchIndex, req.TotalBatches, err)
	case protocol.BatchPhaseHolisticFinal:
		return fmt.Errorf("holistic_final: %w", err)
	default:
		return err
	}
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
