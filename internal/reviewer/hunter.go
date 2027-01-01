package reviewer

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
)

type hunterSpec struct {
	id           string
	runnerName   string
	model        string
	tier         string
	price        *pricing.Rates
	role         string
	isSecondary  bool
	disableTools bool
	effort       protocol.ReasoningEffort
	maxTurns     int
}

type hunterCandidate struct {
	HunterFinding

	HunterID    string
	RunnerName  string
	Model       string
	LCUID       string
	LCUKind     LCUKind
	IsSecondary bool
}

type hunterJob struct {
	spec   hunterSpec
	lcu    *LogicalChangeUnit
	prompt string
}

type hunterStageResult struct {
	Candidates   []hunterCandidate
	LensRuns     []protocol.LensRunSummary
	Warnings     []protocol.Warning
	InputTokens  int64
	OutputTokens int64
	CostUSD      float64
	CostAccuracy protocol.CostAccuracy
	Invocations  []protocol.InvocationUsage
}

func (o *Orchestrator) runHunters(
	ctx context.Context,
	cfg *config.Config,
	plan *ChangePlan,
	tier protocol.ReviewTier,
	rec *telemetry.Recorder,
	disableAutoDiscovery bool,
	structuredTurns int,
) (hunterStageResult, error) {
	var out hunterStageResult
	if len(plan.HeavyLCUs) == 0 && len(plan.LightLCUs) == 0 {
		return out, nil
	}

	jobs, planWarns := buildHunterJobs(cfg, plan, tier, disableAutoDiscovery, structuredTurns)
	out.Warnings = append(out.Warnings, planWarns...)

	concurrency := max(1, cfg.Concurrency)
	sem := make(chan struct{}, concurrency)
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		firstErr error
	)

	for i := range jobs {
		j := &jobs[i]
		wg.Go(func() {
			if !acquireHunterSlot(ctx, sem) {
				mu.Lock()
				if !j.spec.isSecondary && firstErr == nil {
					firstErr = ctx.Err()
				}
				mu.Unlock()
				return
			}
			defer func() { <-sem }()

			cands, summary, tokens, err := o.executeHunterJob(ctx, cfg, plan, j, rec, structuredTurns)
			mu.Lock()
			defer mu.Unlock()
			if primaryErr := collectHunterOutcome(&out, j, cands, &summary, &tokens, err); primaryErr != nil && firstErr == nil {
				firstErr = primaryErr
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return out, firstErr
	}
	return out, nil
}

func acquireHunterSlot(ctx context.Context, sem chan struct{}) bool {
	select {
	case sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func collectHunterOutcome(
	out *hunterStageResult,
	j *hunterJob,
	cands []hunterCandidate,
	summary *protocol.LensRunSummary,
	tokens *protocol.TokenUsage,
	err error,
) error {
	out.InputTokens += tokens.InputTokens
	out.OutputTokens += tokens.OutputTokens
	out.CostUSD += tokens.CostUSD
	out.CostAccuracy = mergeReviewCostAccuracy(out.CostAccuracy, tokens.CostAccuracy)
	out.Invocations = append(out.Invocations, protocol.InvocationUsage{
		Role:         j.spec.role,
		Runner:       j.spec.runnerName,
		Model:        j.spec.model,
		InputTokens:  tokens.InputTokens,
		OutputTokens: tokens.OutputTokens,
		CostUSD:      tokens.CostUSD,
		CostAccuracy: tokens.CostAccuracy,
		CostKnown:    tokens.CostAccuracy != "" || tokens.InputTokens > 0 || tokens.OutputTokens > 0,
		Status:       summary.Status,
	})
	if summary.Lens != "" {
		out.LensRuns = append(out.LensRuns, *summary)
	}
	if err != nil {
		if j.spec.isSecondary {
			out.Warnings = append(out.Warnings, protocol.Warning{
				Code:    "plus_hunter_failed",
				Lens:    j.spec.id,
				Message: fmt.Sprintf("secondary hunter %s (%s) degraded: %v", j.spec.id, j.spec.runnerName, err),
			})
			return nil
		}
		return err
	}
	out.Candidates = append(out.Candidates, cands...)
	return nil
}

func buildHunterJobs(cfg *config.Config, plan *ChangePlan, tier protocol.ReviewTier, disableAutoDiscovery bool, structuredTurns int) ([]hunterJob, []protocol.Warning) {
	primaryHeavy := hunterSpec{
		id:           "primary-heavy",
		runnerName:   cfg.Models.Heavy.Runner,
		model:        cfg.Models.Heavy.Model,
		tier:         pricing.TierHeavy,
		price:        cfg.Models.Heavy.Pricing,
		role:         roleHunter,
		disableTools: false,
		effort:       protocol.ReasoningEffortHigh,
		maxTurns:     hunterMaxTurns,
	}
	lightSpec := hunterSpec{
		id:           "primary-light",
		runnerName:   cfg.Models.Light.Runner,
		model:        cfg.Models.Light.Model,
		tier:         pricing.TierLight,
		price:        cfg.Models.Light.Pricing,
		role:         roleHunter,
		disableTools: true,
		effort:       protocol.ReasoningEffortMedium,
		maxTurns:     normalizedStructuredTurns(structuredTurns),
	}

	var warns []protocol.Warning
	jobs := make([]hunterJob, 0, len(plan.HeavyLCUs)*2+len(plan.LightLCUs)+1)
	for i := range plan.HeavyLCUs {
		lcu := &plan.HeavyLCUs[i]
		jobs = append(jobs, hunterJob{spec: primaryHeavy, lcu: lcu, prompt: buildHunterPrompt(plan, lcu, true)})
	}
	for i := range plan.LightLCUs {
		lcu := &plan.LightLCUs[i]
		jobs = append(jobs, hunterJob{spec: lightSpec, lcu: lcu, prompt: buildHunterPrompt(plan, lcu, false)})
	}
	if tier == protocol.ReviewTierPlus && len(plan.HeavyLCUs) > 0 {
		secSpecs, warn := resolvePlusSecondarySpecs(cfg, primaryHeavy.runnerName, disableAutoDiscovery)
		if warn != nil {
			warns = append(warns, *warn)
		}
		for _, sec := range secSpecs {
			for i := range plan.HeavyLCUs {
				lcu := &plan.HeavyLCUs[i]
				jobs = append(jobs, hunterJob{spec: sec, lcu: lcu, prompt: buildHunterPrompt(plan, lcu, true)})
			}
		}
	}
	if len(plan.HeavyLCUs) > 1 && strings.TrimSpace(plan.GlobalSpecBlock) != "" {
		specCheck := primaryHeavy
		specCheck.id = roleSpecContract
		specCheck.role = roleSpecContract
		specCheck.maxTurns = specContractMaxTurns
		jobs = append(jobs, hunterJob{spec: specCheck, prompt: buildSpecContractPrompt(plan)})
	}
	return jobs, warns
}

func (o *Orchestrator) executeHunterJob(
	ctx context.Context,
	cfg *config.Config,
	plan *ChangePlan,
	job *hunterJob,
	rec *telemetry.Recorder,
	structuredTurns int,
) (cands []hunterCandidate, summary protocol.LensRunSummary, tokens protocol.TokenUsage, err error) {
	label := job.spec.role
	if job.lcu != nil {
		label = job.spec.id + ":" + job.lcu.ID
	}
	summary = protocol.LensRunSummary{
		Lens:           label,
		Status:         "ok",
		ResolvedSource: protocol.LensResolvedVendored,
		LensTier:       job.spec.tier,
		ZeroTool:       job.spec.disableTools,
	}
	if plan.Security.Active {
		summary.SecuritySignals = securityDomainNames(plan.Security)
	}

	r, err := o.runnerFactory(job.spec.runnerName)
	if err != nil {
		summary.Status = statusError
		summary.SkipReason = "runner_init_failed"
		return nil, summary, tokens, fmt.Errorf("hunter %s init runner %q: %w", label, job.spec.runnerName, err)
	}

	req := protocol.RunRequest{
		Role:               job.spec.role,
		WorkDir:            plan.RepoRoot,
		SandboxMode:        protocol.SandboxRepoReadOnly,
		Prompt:             job.prompt,
		JSONSchema:         HunterOutputSchema,
		Model:              job.spec.model,
		Effort:             job.spec.effort,
		MaxTurns:           job.spec.maxTurns,
		DisableTools:       job.spec.disableTools,
		Ephemeral:          true,
		StructuredMaxTurns: normalizedStructuredTurns(structuredTurns),
	}

	start := o.now()
	res, retried, runErr := runWithZeroToolFallback(ctx, r, &req, label)
	dur := res.Duration
	if dur <= 0 {
		dur = o.now().Sub(start)
	}
	summary.DurationMs = dur.Milliseconds()
	tokens = finalizeInvocationTokens(cfg, job.spec.tier, job.spec.runnerName, job.spec.model, job.spec.price, res.Tokens)

	status := classifyTelemetryRunnerStatus(runErr, retried)
	if runErr != nil {
		summary.Status = statusError
		summary.SkipReason = "runner_error"
	}

	payload := telemetry.RunnerInvocationPayload{
		Role:        job.spec.role,
		LensSource:  telemetry.LensSourceNA,
		SandboxMode: protocol.SandboxRepoReadOnly,
		Runner:      job.spec.runnerName,
		Model:       job.spec.model,
		Status:      status,
		DurationMs:  summary.DurationMs,
		PromptBytes: int64(len(job.prompt)),
		OutputBytes: int64(len(res.JSON) + len(res.Output)),
		LensTier:    job.spec.tier,
	}
	maxTurns := job.spec.maxTurns
	payload.MaxTurns = &maxTurns
	if plan.Security.Active {
		payload.SecuritySignals = securityDomainNames(plan.Security)
	}
	fillTokenTelemetry(&payload, &tokens)
	rec.RecordRunnerInvocation(plan.SessionID, 1, &payload)

	if runErr != nil {
		return nil, summary, tokens, fmt.Errorf("hunter %s failed: %w", label, runErr)
	}

	raw := extractCleanJSON(res.JSON)
	if len(raw) == 0 {
		raw = extractCleanJSON([]byte(res.Output))
	}
	var parsed HunterOutput
	if len(raw) > 0 {
		if decErr := json.Unmarshal(raw, &parsed); decErr != nil {
			summary.Status = statusError
			summary.SkipReason = "invalid_json"
			return nil, summary, tokens, fmt.Errorf("hunter %s decode JSON: %w", label, decErr)
		}
	}

	lcuID := "global"
	lcuKind := LCUHeavy
	if job.lcu != nil {
		lcuID = job.lcu.ID
		lcuKind = job.lcu.Kind
	}
	cands = make([]hunterCandidate, 0, len(parsed.Findings))
	for i := range parsed.Findings {
		cands = append(cands, hunterCandidate{
			HunterFinding: parsed.Findings[i],
			HunterID:      job.spec.id,
			RunnerName:    job.spec.runnerName,
			Model:         job.spec.model,
			LCUID:         lcuID,
			LCUKind:       lcuKind,
			IsSecondary:   job.spec.isSecondary,
		})
	}
	return cands, summary, tokens, nil
}

func resolvePlusSecondarySpecs(cfg *config.Config, primaryRunner string, disableAutoDiscovery bool) ([]hunterSpec, *protocol.Warning) {
	if len(cfg.Models.Plus) > 0 {
		specs := make([]hunterSpec, 0, len(cfg.Models.Plus))
		for i, tierCfg := range cfg.Models.Plus {
			specs = append(specs, hunterSpec{
				id:           fmt.Sprintf("plus-%d", i+1),
				runnerName:   tierCfg.Runner,
				model:        tierCfg.Model,
				tier:         pricing.TierHeavy,
				price:        tierCfg.Pricing,
				role:         roleHunter,
				isSecondary:  true,
				disableTools: false,
				effort:       protocol.ReasoningEffortHigh,
				maxTurns:     hunterMaxTurns,
			})
		}
		return specs, nil
	}

	if disableAutoDiscovery {
		return nil, &protocol.Warning{
			Code:    "plus_fallback_base",
			Message: "tier plus requested but models.plus is empty in bench mode; running base tier",
		}
	}
	candidates := []struct {
		runner string
		model  string
	}{
		{runner: "codex", model: "gpt-6.2-sol"},
		{runner: "claude", model: "claude-opus-5"},
		{runner: "agy", model: "gemini-2.5-pro"},
	}
	for _, cand := range candidates {
		if strings.EqualFold(cand.runner, primaryRunner) {
			continue
		}
		if _, err := exec.LookPath(cand.runner); err == nil {
			return []hunterSpec{{
				id:           "plus-auto-" + cand.runner,
				runnerName:   cand.runner,
				model:        cand.model,
				tier:         pricing.TierHeavy,
				role:         roleHunter,
				isSecondary:  true,
				disableTools: false,
				effort:       protocol.ReasoningEffortHigh,
				maxTurns:     hunterMaxTurns,
			}}, nil
		}
	}

	return nil, &protocol.Warning{
		Code:    "plus_fallback_base",
		Message: "tier plus requested but no models.plus or distinct cross-family runner found; running base tier",
	}
}

func normalizedStructuredTurns(turns int) int {
	if turns <= 1 {
		return 1
	}
	if turns == 2 {
		return 2
	}
	return 2
}
