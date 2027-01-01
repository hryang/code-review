package reviewer

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/telemetry"
)

// StartRound1 executes the cr v2 four-stage typed pipeline:
// Stage 0 (Compile) -> Stage 1 (Hunt, concurrent with optional Round 1 verification) -> Stage 2 (Gate + Falsify).
func (o *Orchestrator) StartRound1(ctx context.Context, req protocol.Round1Request) (protocol.Round1Result, error) { //nolint:gocritic,gocyclo // satisfies protocol.ReviewOrchestrator signature
	var result protocol.Round1Result
	cfg, err := o.loadConfig()
	if err != nil {
		return result, err
	}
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

	if !req.NoExecVerify && o.verificationRunner != nil {
		wg.Go(func() {
			verifyOut, verifyErr = o.runRound1Verification(ctx, &cfg, plan, &req)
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
		result.TotalInputTokens += verifyOut.Tokens.InputTokens
		result.TotalOutputTokens += verifyOut.Tokens.OutputTokens
		result.CostUSD += verifyOut.Tokens.CostUSD
		result.CostAccuracy = mergeReviewCostAccuracy(result.CostAccuracy, verifyOut.Tokens.CostAccuracy)
		result.Invocations = append(result.Invocations, protocol.InvocationUsage{
			Role:         lensIDVerification,
			Runner:       cfg.LeadReviewer.Runner,
			Model:        cfg.LeadReviewer.Model,
			InputTokens:  verifyOut.Tokens.InputTokens,
			OutputTokens: verifyOut.Tokens.OutputTokens,
			CostUSD:      verifyOut.Tokens.CostUSD,
			CostAccuracy: verifyOut.Tokens.CostAccuracy,
			CostKnown:    verifyOut.Tokens.CostAccuracy != "" || verifyOut.Tokens.InputTokens > 0 || verifyOut.Tokens.OutputTokens > 0,
			Status:       "ok",
		})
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
) (*VerificationOutcome, error) {
	runnerName, model, _ := resolveLeadModel(cfg)
	r, err := o.runnerFactory(runnerName)
	if err != nil {
		return nil, err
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
		Lens:           lens.ResolvedLens{ID: lensIDVerification},
		DiffManifest:   plan.Manifest,
		Runner:         r,
		Config:         cfg.Verification,
		LeadModel:      model,
		Ephemeral:      true,
		Effort:         protocol.ReasoningEffortMedium,
	}
	out, err := o.verificationRunner.RunVerification(ctx, vreq)
	if err != nil {
		return nil, err
	}
	return &out, nil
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
