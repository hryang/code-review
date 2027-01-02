package reviewer

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/telemetry"
)

// StartRound1 executes the cr v2 four-stage typed pipeline:
// Stage 0 (Compile) -> Stage 1 (Hunt, concurrent with optional Round 1 verification) -> Stage 2 (Gate + Falsify).
func (o *Orchestrator) StartRound1(ctx context.Context, req protocol.Round1Request) (protocol.Round1Result, error) { //nolint:gocritic // satisfies protocol.ReviewOrchestrator signature
	var result protocol.Round1Result
	cfg, err := o.loadConfig()
	if err != nil {
		return result, err
	}
	cfg.ApplyModelRouting()
	verifyLens, verificationEnabled := resolveRound1VerificationLens(&cfg)
	stateRoot, closeState := o.openStateRoot(ctx, req.RepoRoot)
	defer closeState()
	rec := telemetry.NewRecorder(stateRoot, cfg.Telemetry, o.noTelemetry, o.stderr, o.now)

	var precedents []memory.Precedent
	if stateRoot != nil {
		loaded, warns, loadErr := memory.LoadPrecedents(stateRoot, req.RepoRoot)
		if loadErr == nil {
			precedents = loaded
		}
		result.Warnings = append(result.Warnings, warns...)
	}

	compileStart := o.now()
	plan, err := CompileChangePlan(ctx, &req, &cfg, precedents)
	if err != nil {
		return result, err
	}
	defer plan.Close()
	result.ContextCompileMs = o.now().Sub(compileStart).Milliseconds()
	result.ResolvedSpecPaths = plan.SpecPaths
	if len(plan.SpecPaths) > 0 {
		result.ResolvedSpecPath = plan.SpecPaths[0]
	}
	if plan.SpecDiscovery.Warning != nil {
		result.Warnings = append(result.Warnings, *plan.SpecDiscovery.Warning)
	}

	tier := resolveEffectiveTier(req.Tier, cfg.Session.DefaultTier)

	var (
		hunterRes hunterStageResult
		hunterErr error
		verifyOut *VerificationOutcome
		verifyErr error
		wg        sync.WaitGroup
	)
	wg.Go(func() {
		hunterRes, hunterErr = o.runHunters(ctx, &cfg, plan, tier, rec, req.DisablePlusAutoDiscovery, req.StructuredMaxTurns)
	})

	if !req.NoExecVerify && o.verificationRunner != nil && verificationEnabled {
		wg.Go(func() {
			verifyOut, verifyErr = o.runRound1Verification(ctx, &cfg, plan, &req, &verifyLens)
		})
	}
	wg.Wait()

	result.LensRuns = append(result.LensRuns, hunterRes.LensRuns...)
	result.Warnings = append(result.Warnings, hunterRes.Warnings...)
	result.TotalInputTokens += hunterRes.InputTokens
	result.TotalOutputTokens += hunterRes.OutputTokens
	result.CostUSD += hunterRes.CostUSD
	result.CostAccuracy = mergeReviewCostAccuracy(result.CostAccuracy, hunterRes.CostAccuracy)
	result.Invocations = append(result.Invocations, hunterRes.Invocations...)
	if verifyOut != nil {
		applyRound1VerificationAccounting(&cfg, plan, &verifyLens, verifyOut, verifyErr, &result, rec)
	}
	if verifyErr != nil {
		result.Warnings = append(result.Warnings, protocol.Warning{
			Code:    "verification_failed",
			Lens:    lensIDVerification,
			Message: fmt.Sprintf("Round 1 verification degraded: %v", verifyErr),
		})
	}
	if hunterErr != nil {
		return result, hunterErr
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}

	if req.MaxInputTokens > 0 && req.PriorInputTokens+result.TotalInputTokens > req.MaxInputTokens {
		result.BudgetExceeded = true
		result.BudgetExceededCause = "round1_hunters"
		return result, nil
	}

	gate := runDeterministicGate(plan, hunterRes.Candidates)
	falsifyRes, err := o.runFalsifier(ctx, &cfg, plan, &gate, verifyOut, rec, req.StructuredMaxTurns)
	result.TotalInputTokens += falsifyRes.InputTokens
	result.TotalOutputTokens += falsifyRes.OutputTokens
	result.CostUSD += falsifyRes.CostUSD
	result.CostAccuracy = mergeReviewCostAccuracy(result.CostAccuracy, falsifyRes.CostAccuracy)
	result.Invocations = append(result.Invocations, falsifyRes.Invocations...)
	if err != nil {
		return result, err
	}
	result.ResumeToken = falsifyRes.ResumeToken
	result.Output = falsifyRes.Output
	preTrimFindings := append([]protocol.LeadNewFinding(nil), falsifyRes.Output.NewFindings...)
	keptFindings, trimmedAdvisories, _ := TrimLeadNewFindingsAdvisoriesWithTrimmed(result.Output.NewFindings, AdvisorySessionCap)
	result.Output.NewFindings = keptFindings
	result.StageDiagnostics = buildStageDiagnostics(&gate, &falsifyRes, preTrimFindings, keptFindings, trimmedAdvisories)

	if req.MaxInputTokens > 0 && req.PriorInputTokens+result.TotalInputTokens > req.MaxInputTokens {
		result.BudgetExceeded = true
		result.BudgetExceededCause = "round1_falsifier"
	}
	return result, nil
}

// ReplyRound executes Stage 3 (Prove): empirical verification + Round 2..N arbitration.
func (o *Orchestrator) ReplyRound(ctx context.Context, req protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) { //nolint:gocritic // satisfies protocol.ReviewOrchestrator signature
	cfg, err := o.loadConfig()
	if err != nil {
		return protocol.ReplyRoundResult{}, err
	}
	stateRoot, closeState := o.openStateRoot(ctx, req.RepoRoot)
	defer closeState()
	rec := telemetry.NewRecorder(stateRoot, cfg.Telemetry, o.noTelemetry, o.stderr, o.now)

	var precedents []memory.Precedent
	if stateRoot != nil {
		if loaded, _, loadErr := memory.LoadPrecedents(stateRoot, req.RepoRoot); loadErr == nil {
			precedents = loaded
		}
	}

	res, err := o.runReplyStage(ctx, &cfg, &req, precedents, rec)
	if err != nil {
		return res, err
	}
	if req.MaxInputTokens > 0 && req.PriorInputTokens+res.TotalInputTokens > req.MaxInputTokens {
		res.BudgetExceeded = true
		res.BudgetExceededCause = "reply_falsifier"
	}
	return res, nil
}

// CleanSessionConversations removes retired runner conversation IDs when the
// configured runner implements protocol.ConversationCleaner.
func (o *Orchestrator) CleanSessionConversations(ctx context.Context, ids []string) {
	if len(ids) == 0 || o.runnerFactory == nil {
		return
	}
	cfg, err := o.loadConfig()
	if err != nil {
		return
	}
	runnerNames := []string{cfg.LeadReviewer.Runner, cfg.Models.Heavy.Runner, cfg.Models.Light.Runner}
	seen := make(map[string]bool, len(runnerNames))
	for _, name := range runnerNames {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		r, err := o.runnerFactory(name)
		if err != nil {
			continue
		}
		if cleaner, ok := r.(protocol.ConversationCleaner); ok {
			_ = cleaner.CleanConversations(ctx, ids)
		}
	}
}

func (o *Orchestrator) runRound1Verification(
	ctx context.Context,
	cfg *config.Config,
	plan *ChangePlan,
	req *protocol.Round1Request,
	verifyLens *lens.ResolvedLens,
) (*VerificationOutcome, error) {
	leadRunner, leadModel, _ := resolveLeadModel(cfg)
	runnerName := ""
	if verifyLens != nil {
		runnerName = strings.TrimSpace(verifyLens.Runner)
	}
	if runnerName == "" {
		runnerName = leadRunner
	}
	r, err := o.runnerFactory(runnerName)
	if err != nil {
		return nil, err
	}
	var lensCfg lens.ResolvedLens
	if verifyLens != nil {
		lensCfg = *verifyLens
	}
	vreq := &VerificationRequest{
		RepoRoot:       plan.RepoRoot,
		SessionID:      plan.SessionID,
		BaseRef:        plan.BaseRef,
		TreeSHA:        plan.TreeSHA,
		NetDiff:        plan.NetDiff,
		PatchPath:      req.PatchPath,
		ChangedFiles:   plan.ChangedFiles,
		SpecPaths:      plan.SpecPaths,
		CanonicalDocs:  plan.CanonicalDocs.All(),
		RulePrecedents: plan.Precedents,
		Lens:           lensCfg,
		DiffManifest:   plan.Manifest,
		Runner:         r,
		Config:         cfg.Verification,
		Timeout:        lensCfg.Timeout,
		LeadModel:      leadModel,
		Ephemeral:      true,
		Effort:         protocol.ReasoningEffortMedium,
	}
	out, err := o.verificationRunner.RunVerification(ctx, vreq)
	if err != nil {
		return &out, err
	}
	return &out, nil
}

func applyRound1VerificationAccounting(
	cfg *config.Config,
	plan *ChangePlan,
	verifyLens *lens.ResolvedLens,
	verifyOut *VerificationOutcome,
	verifyErr error,
	result *protocol.Round1Result,
	rec *telemetry.Recorder,
) {
	verifyStatus := verificationRunnerStatus(verifyOut, verifyErr)
	verifyRunner := strings.TrimSpace(verifyOut.RunnerName)
	if verifyRunner == "" && verifyLens != nil {
		verifyRunner = strings.TrimSpace(verifyLens.Runner)
	}
	verifyModel := strings.TrimSpace(verifyOut.Model)
	if verifyModel == "" && verifyLens != nil {
		verifyModel = strings.TrimSpace(verifyLens.Model)
	}
	if verifyModel == "" {
		_, leadModel, _ := resolveLeadModel(cfg)
		verifyModel = strings.TrimSpace(leadModel)
	}
	verifyTier := ""
	if verifyLens != nil {
		verifyTier = strings.TrimSpace(verifyLens.Tier)
	}
	if verifyTier == "" {
		verifyTier = config.LensTier(lensIDVerification, "")
	}
	var verifyPricing *pricing.Rates
	if verifyTier == pricing.TierHeavy {
		verifyPricing = cfg.Models.Heavy.Pricing
	} else {
		verifyPricing = cfg.Models.Light.Pricing
	}
	tokens := finalizeInvocationTokens(cfg, verifyTier, verifyRunner, verifyModel, verifyPricing, verifyOut.Tokens)
	verifyOut.Tokens = tokens
	result.TotalInputTokens += tokens.InputTokens
	result.TotalOutputTokens += tokens.OutputTokens
	result.CostUSD += tokens.CostUSD
	result.CostAccuracy = mergeReviewCostAccuracy(result.CostAccuracy, tokens.CostAccuracy)
	result.Invocations = append(result.Invocations, protocol.InvocationUsage{
		Role:         lensIDVerification,
		Runner:       verifyRunner,
		Model:        verifyModel,
		InputTokens:  tokens.InputTokens,
		OutputTokens: tokens.OutputTokens,
		CostUSD:      tokens.CostUSD,
		CostAccuracy: tokens.CostAccuracy,
		CostKnown:    hasTokenUsage(&tokens),
		Status:       string(verifyStatus),
	})
	sandboxMode := verifyOut.SandboxMode
	if sandboxMode == "" && verifyLens != nil {
		sandboxMode = verifyLens.SandboxMode
	}
	if sandboxMode == "" && verifyOut.Mode == protocol.VerificationModeStaticReadOnlyFallback {
		sandboxMode = protocol.SandboxRepoReadOnly
	}
	payload := telemetry.RunnerInvocationPayload{
		Role:             lensIDVerification,
		LensSource:       telemetry.LensSourceNA,
		SandboxMode:      sandboxMode,
		Runner:           verifyRunner,
		Model:            verifyModel,
		Status:           verifyStatus,
		DurationMs:       verifyOut.Duration.Milliseconds(),
		PromptBytes:      verifyOut.PromptBytes,
		OutputBytes:      verifyOut.OutputBytes,
		LensTier:         verifyTier,
		VerificationMode: string(verifyOut.Mode),
	}
	maxTurns := protocol.VerificationMaxTurns
	payload.MaxTurns = &maxTurns
	fillTokenTelemetry(&payload, &tokens)
	rec.RecordRunnerInvocation(plan.SessionID, 1, &payload)
	if verifyOut.EnvUnavailable {
		msg := strings.TrimSpace(verifyOut.Reason)
		if msg == "" {
			msg = "verification execution environment unavailable"
		}
		result.Warnings = append(result.Warnings, protocol.Warning{
			Code:    protocol.WarningVerificationEnvUnavailable,
			Lens:    lensIDVerification,
			Message: msg,
		})
	}
}

func resolveRound1VerificationLens(cfg *config.Config) (lens.ResolvedLens, bool) {
	if cfg == nil {
		return lens.ResolvedLens{}, false
	}
	lensCfg, exists := cfg.Lenses[lensIDVerification]
	if !exists {
		d := config.Default()
		lensCfg = d.Lenses[lensIDVerification]
		tier := config.LensTier(lensIDVerification, lensCfg.Tier)
		tierCfg := cfg.Models.Light
		if tier == pricing.TierHeavy {
			tierCfg = cfg.Models.Heavy
		}
		if !lensCfg.RunnerExplicit {
			lensCfg.Runner = tierCfg.Runner
		}
		if !lensCfg.ModelExplicit {
			lensCfg.Model = tierCfg.Model
		}
	}
	if !lensCfg.Enabled {
		return lens.ResolvedLens{}, false
	}
	timeout := lensCfg.Timeout.Std()
	if timeout <= 0 {
		timeout = config.DefaultLensTimeout
	}
	return lens.ResolvedLens{
		ID:          lensIDVerification,
		Enabled:     lensCfg.Enabled,
		Always:      lensCfg.Always,
		Paths:       append([]string(nil), lensCfg.Paths...),
		Runner:      strings.TrimSpace(lensCfg.Runner),
		Model:       strings.TrimSpace(lensCfg.Model),
		Tier:        config.LensTier(lensIDVerification, lensCfg.Tier),
		SandboxMode: lensCfg.SandboxMode,
		Timeout:     timeout,
	}, true
}

func verificationRunnerStatus(out *VerificationOutcome, err error) telemetry.RunnerStatus {
	if err != nil {
		return telemetry.RunnerStatusError
	}
	if out != nil && out.EnvUnavailable {
		return telemetry.RunnerStatusEnvUnavailable
	}
	return telemetry.RunnerStatusOK
}

func (o *Orchestrator) loadConfig() (config.Config, error) {
	if o.cfg != nil {
		return *o.cfg, nil
	}
	return config.Load(config.LoadOptions{CRHome: o.crHome, ConfigPath: o.configPath})
}

func (o *Orchestrator) openStateRoot(ctx context.Context, repoRoot string) (root *statefs.RepoRoot, closeFn func()) {
	closeFn = func() {}
	crHome, err := statefs.ResolveCRHome(o.crHome, o.homeDir)
	if err != nil {
		return nil, closeFn
	}
	layout, err := statefs.ResolveLayout(ctx, crHome, repoRoot)
	if err != nil {
		return nil, closeFn
	}
	r, err := statefs.OpenRepoRoot(layout)
	if err != nil {
		return nil, closeFn
	}
	return r, func() { _ = r.Close() }
}

func resolveEffectiveTier(reqTier protocol.ReviewTier, cfgDefault string) protocol.ReviewTier {
	if reqTier != "" && reqTier.Valid() {
		return reqTier
	}
	if dt := protocol.ReviewTier(strings.TrimSpace(cfgDefault)); dt != "" && dt.Valid() {
		return dt
	}
	return protocol.ReviewTierBase
}

func mergeReviewCostAccuracy(current, next protocol.CostAccuracy) protocol.CostAccuracy {
	if current == "" {
		return next
	}
	if next == "" || next == current {
		return current
	}
	return protocol.CostAccuracyEstimated
}
