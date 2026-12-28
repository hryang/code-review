package reviewer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/telemetry"
)

const (
	maxZeroToolRetryTimeout    = 240 * time.Second
	triggerTimeout             = "timeout"
	triggerMaxTurns            = "max_turns"
	telemetryZeroToolRetryOK   = "zero_tool_retry_ok"
	telemetryZeroToolRetryFail = "zero_tool_retry_failed"
	telemetryMaxTurnsExceeded  = "max_turns_exceeded"
)

type zeroToolRetryConfig struct {
	trigger              string
	firstStatus          telemetry.RunnerStatus
	firstSkipCode        string
	firstMaxTurns        int
	firstTokens          protocol.TokenUsage
	retryPrompt          string
	retryMaxTurns        int
	disableTools         bool
	successWarningCode   string
	failureWarningCode   string
	incompleteReportNote string
	repoCtx              *RepoContextSummary
}

func (c *zeroToolRetryConfig) isTimeoutTrigger() bool {
	return c.trigger == triggerTimeout
}

func (*Orchestrator) canRetryArchZeroTool(
	ctx context.Context,
	req *protocol.Round1Request,
	repoCtx *RepoContextSummary,
	l *lens.ResolvedLens,
	timeout time.Duration,
	runErr error,
) bool {
	if ctx.Err() != nil || req == nil || repoCtx == nil || l == nil || timeout <= 0 {
		return false
	}
	if l.ID != lensIDArchitecture || !isTimeoutErr(runErr) {
		return false
	}
	return true
}

func (o *Orchestrator) executeArchZeroToolRetry(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
	r protocol.Runner,
	l *lens.ResolvedLens,
	repoCtx *RepoContextSummary,
	readOnlyDirs []string,
	prompt, runnerName string,
	firstDur, timeout time.Duration,
	maxTurns int,
	firstTokens protocol.TokenUsage,
	firstErr error,
) lensExecResult {
	return o.executeZeroToolRetry(ctx, req, prep, r, l, readOnlyDirs, prompt, runnerName, firstDur, timeout, firstErr, &zeroToolRetryConfig{
		repoCtx:            repoCtx,
		trigger:            triggerTimeout,
		firstStatus:        telemetry.RunnerStatusTimeout,
		firstSkipCode:      protocol.WarningLensTimeout,
		firstMaxTurns:      maxTurns,
		firstTokens:        firstTokens,
		successWarningCode: protocol.WarningLensTimeout,
		retryPrompt: prompt + "\n<cr_zero_tool_retry_override>\n" +
			"- ZERO-TOOL TIMEOUT RECOVERY (MANDATORY): Previous multi-turn exploration timed out. Call ZERO tools (do NOT call read_file, search, or any command). " +
			"Synthesize your complete [P1..P4] single-root-cause Markdown architectural review in a single turn strictly from the inlined <cr_arch_shard_payload>/<cr_inline_production_diff>, <cr_arch_global_skeleton>, <cr_authority_docs>, package_imports, and the remaining context above.\n" +
			"</cr_zero_tool_retry_override>\n",
		retryMaxTurns:        maxTurnsZeroToolRetry,
		disableTools:         true,
		incompleteReportNote: unverifiedReportNote,
	})
}

func (*Orchestrator) canRetryMaxTurns(ctx context.Context, l *lens.ResolvedLens, runErr error) bool {
	if ctx.Err() != nil || l == nil || !errors.Is(runErr, runner.ErrMaxTurns) {
		return false
	}
	return l.ID != lensIDVerification
}

func (o *Orchestrator) executeMaxTurnsZeroToolRetry(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
	r protocol.Runner,
	l *lens.ResolvedLens,
	readOnlyDirs []string,
	prompt, runnerName string,
	firstDur, timeout time.Duration,
	maxTurns int,
	firstTokens protocol.TokenUsage,
	repoCtx *RepoContextSummary,
	firstErr error,
) lensExecResult {
	return o.executeZeroToolRetry(ctx, req, prep, r, l, readOnlyDirs, prompt, runnerName, firstDur, timeout, firstErr, &zeroToolRetryConfig{
		repoCtx:       repoCtx,
		trigger:       triggerMaxTurns,
		firstStatus:   telemetry.RunnerStatusError,
		firstSkipCode: telemetryMaxTurnsExceeded,
		firstMaxTurns: maxTurns,
		firstTokens:   firstTokens,
		retryPrompt: prompt + "\n<cr_zero_tool_retry_override>\n" +
			"- ZERO-TOOL MAX-TURNS RECOVERY (MANDATORY): Previous invocation reached its turn cap before finishing. Call ZERO tools (do NOT call read_file, search, or any command). " +
			"Synthesize your complete Markdown review in a single turn strictly from the context already provided above; mark any unverified or unchecked claims as \"" + unverifiedMarker + "\" / unverified.\n" +
			"</cr_zero_tool_retry_override>\n",
		retryMaxTurns:        maxTurnsZeroToolRetry,
		disableTools:         true,
		successWarningCode:   protocol.WarningLensMaxTurns,
		failureWarningCode:   protocol.WarningLensFailed,
		incompleteReportNote: unverifiedReportNote,
	})
}

func (o *Orchestrator) executeZeroToolRetry(
	ctx context.Context,
	req *protocol.Round1Request,
	prep *round1Prep,
	r protocol.Runner,
	l *lens.ResolvedLens,
	readOnlyDirs []string,
	prompt, runnerName string,
	firstDur, timeout time.Duration,
	firstErr error,
	cfg *zeroToolRetryConfig,
) lensExecResult {
	firstPayload := &telemetry.RunnerInvocationPayload{
		Role:                l.ID,
		LensSource:          toTelemetryLensSource(l.ResolvedSource),
		SandboxMode:         l.SandboxMode,
		Runner:              runnerName,
		Model:               l.Model,
		Status:              cfg.firstStatus,
		SkipOrErrorCode:     cfg.firstSkipCode,
		ArchitectureSignals: effectiveArchSignals(prep, l),
		DurationMs:          elapsedMs(firstDur),
		PromptBytes:         int64(len(prompt)),
		MaxTurns:            intPtrIfPositive(cfg.firstMaxTurns),
	}
	fillTokenTelemetry(firstPayload, finalizeInvocationTokens(&prep.cfg, l.ID, runnerName, l.Model, cfg.firstTokens))
	applyPackTelemetry(firstPayload, l, cfg.repoCtx)
	applyPromptTelemetry(firstPayload, prompt)
	prep.rec.RecordRunnerInvocation(req.SessionID, prep.round, firstPayload)

	start := o.now()
	retryRes, retryErr := r.Run(ctx, protocol.RunRequest{
		Role:         l.ID,
		WorkDir:      prep.repoRoot,
		SandboxMode:  protocol.SandboxRepoReadOnly,
		ReadOnlyDirs: readOnlyDirs,
		Prompt:       cfg.retryPrompt,
		JSONSchema:   "",
		Model:        l.Model,
		Effort:       lensReasoningEffort(l),
		MaxTurns:     cfg.retryMaxTurns,
		DisableTools: cfg.disableTools,
		Timeout:      min(timeout, maxZeroToolRetryTimeout),
		Ephemeral:    !prep.cfg.Session.KeepRunnerSessions,
	})
	retryDur := retryRes.Duration
	if retryDur <= 0 {
		retryDur = o.now().Sub(start)
	}

	if retryErr == nil && strings.TrimSpace(retryRes.Output) != "" {
		reportText := cfg.incompleteReportNote + retryRes.Output
		payload := &telemetry.RunnerInvocationPayload{
			Role:                l.ID,
			LensSource:          toTelemetryLensSource(l.ResolvedSource),
			SandboxMode:         protocol.SandboxRepoReadOnly,
			Runner:              runnerName,
			Model:               l.Model,
			Status:              telemetry.RunnerStatusOK,
			SkipOrErrorCode:     telemetryZeroToolRetryOK,
			ArchitectureSignals: effectiveArchSignals(prep, l),
			DurationMs:          elapsedMs(retryDur),
			PromptBytes:         int64(len(cfg.retryPrompt)),
			OutputBytes:         int64(len(reportText)),
			MaxTurns:            intPtrIfPositive(cfg.retryMaxTurns),
		}
		fillTokenTelemetry(payload, finalizeInvocationTokens(&prep.cfg, l.ID, runnerName, l.Model, retryRes.Tokens))
		applyPackTelemetry(payload, l, cfg.repoCtx)
		applyPromptTelemetry(payload, cfg.retryPrompt)
		prep.rec.RecordRunnerInvocation(req.SessionID, prep.round, payload)
		res := lensExecResult{
			report: &LensReport{
				LensID:          l.ID,
				Source:          l.ResolvedSource,
				Report:          reportText,
				UnverifiedRetry: true,
			},
			summary: protocol.LensRunSummary{
				Lens:           l.ID,
				Status:         "ok",
				ResolvedSource: l.ResolvedSource,
				DurationMs:     elapsedMs(firstDur + retryDur),
			},
			inputTokens: cfg.firstTokens.InputTokens + retryRes.Tokens.InputTokens,
		}
		if cfg.successWarningCode != "" {
			message := fmt.Sprintf("lens %q reached max turns and was finalized via zero-tool retry; report is incomplete/unverified", l.ID)
			if cfg.isTimeoutTrigger() {
				message = fmt.Sprintf("lens %q timed out and was finalized via zero-tool retry; report is incomplete/unverified", l.ID)
			}
			res.warning = &protocol.Warning{
				Code:    cfg.successWarningCode,
				Lens:    l.ID,
				Message: message,
			}
		} else {
			res.warning = buildAmplificationWarning(l.ID, cfg.retryPrompt, retryRes.Tokens.InputTokens)
		}
		return res
	}

	if retryErr == nil {
		retryErr = errors.New("empty lens report on zero-tool retry")
	}
	statusStr, telStatus, warnCode := classifyLensRunError(retryErr)
	if cfg.failureWarningCode != "" {
		warnCode = cfg.failureWarningCode
	}
	failurePayload := &telemetry.RunnerInvocationPayload{
		Role:                l.ID,
		LensSource:          toTelemetryLensSource(l.ResolvedSource),
		SandboxMode:         protocol.SandboxRepoReadOnly,
		Runner:              runnerName,
		Model:               l.Model,
		Status:              telStatus,
		SkipOrErrorCode:     telemetryZeroToolRetryFail,
		ArchitectureSignals: effectiveArchSignals(prep, l),
		DurationMs:          elapsedMs(retryDur),
		PromptBytes:         int64(len(cfg.retryPrompt)),
		MaxTurns:            intPtrIfPositive(cfg.retryMaxTurns),
	}
	applyPackTelemetry(failurePayload, l, cfg.repoCtx)
	applyPromptTelemetry(failurePayload, cfg.retryPrompt)
	prep.rec.RecordRunnerInvocation(req.SessionID, prep.round, failurePayload)
	message := fmt.Sprintf("lens %q timed out (%v) and zero-tool retry %s: %v", l.ID, firstErr, statusStr, retryErr)
	if !cfg.isTimeoutTrigger() {
		message = fmt.Sprintf("lens %q reached max turns (%v) and zero-tool retry %s: %v", l.ID, firstErr, statusStr, retryErr)
	}
	return lensExecResult{
		summary: protocol.LensRunSummary{
			Lens:           l.ID,
			Status:         statusStr,
			ResolvedSource: l.ResolvedSource,
			DurationMs:     elapsedMs(firstDur + retryDur),
		},
		warning: &protocol.Warning{
			Code:    warnCode,
			Lens:    l.ID,
			Message: message,
		},
	}
}

func intPtrIfPositive(v int) *int {
	if v <= 0 {
		return nil
	}
	return intPtrValue(v)
}
