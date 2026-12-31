package reviewer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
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

// boundedSkillLensConfig describes one bounded skill Review Lens invocation
// shared by Round 1 shard/global lens execution and Round 2..N Spec delta
// re-review. All retries (timeout or max turns) use DisableTools: true and
// ReasoningEffortNone, and emit full dual-attempt telemetry.
type boundedSkillLensConfig struct {
	cfg                 *config.Config
	rec                 *telemetry.Recorder
	sessionID           string
	round               int
	lens                *lens.ResolvedLens
	repoCtx             *RepoContextSummary
	architectureSignals []string
	securitySignals     []string
	runner              protocol.Runner
	runnerName          string
	model               string
	workDir             string
	sandboxMode         protocol.SandboxMode
	readOnlyDirs        []string
	prompt              string
	maxTurns            int
	timeout             time.Duration
	effort              protocol.ReasoningEffort
	disableTools        bool
	ephemeral           bool
	allowTimeoutRetry   bool
	allowMaxTurnsRetry  bool
	timeoutRetryBlock   string
	emptyOutputError    string
}

type boundedSkillLensResult struct {
	summary         protocol.LensRunSummary
	warning         *protocol.Warning
	inputTokens     int64
	outputTokens    int64
	output          string
	reportText      string
	unverifiedRetry bool
	zeroTool        bool
	duration        time.Duration
	failed          bool
}

// runBoundedSkillLens executes a skill-based Review Lens with classified
// MaxTurns/timeout handling, one bounded zero-tool finalize retry, and complete
// runner_invocation telemetry for both attempts.
func (o *Orchestrator) runBoundedSkillLens(ctx context.Context, cfg *boundedSkillLensConfig) boundedSkillLensResult {
	if cfg == nil || cfg.lens == nil || cfg.runner == nil {
		return boundedSkillLensResult{failed: true}
	}
	start := o.now()
	res, err := cfg.runner.Run(ctx, protocol.RunRequest{
		Role:         cfg.lens.ID,
		WorkDir:      cfg.workDir,
		SandboxMode:  cfg.sandboxMode,
		ReadOnlyDirs: cfg.readOnlyDirs,
		Prompt:       cfg.prompt,
		JSONSchema:   "",
		Model:        cfg.model,
		Effort:       cfg.effort,
		MaxTurns:     cfg.maxTurns,
		DisableTools: cfg.disableTools,
		Timeout:      cfg.timeout,
		Ephemeral:    cfg.ephemeral,
	})
	firstDur := res.Duration
	if firstDur <= 0 {
		firstDur = o.now().Sub(start)
	}
	if err == nil && strings.TrimSpace(res.Output) == "" {
		err = errors.New(defaultIfEmpty(cfg.emptyOutputError, "empty lens report"))
	}

	trigger := retryTrigger(ctx, cfg, err)
	if trigger == "" {
		if err != nil {
			return recordBoundedFailure(cfg, res.Tokens, firstDur, err)
		}
		recordBoundedInvocation(cfg, &boundedInvocationRecord{
			status:      telemetry.RunnerStatusOK,
			duration:    firstDur,
			prompt:      cfg.prompt,
			outputBytes: int64(len(res.Output)),
			maxTurns:    cfg.maxTurns,
			tokens:      res.Tokens,
		})
		return boundedSkillLensResult{
			summary: protocol.LensRunSummary{
				Lens:           cfg.lens.ID,
				Status:         "ok",
				ResolvedSource: cfg.lens.ResolvedSource,
				DurationMs:     elapsedMs(firstDur),
			},
			inputTokens:  res.Tokens.InputTokens,
			outputTokens: res.Tokens.OutputTokens,
			output:       res.Output,
			reportText:   res.Output,
			zeroTool:     cfg.disableTools,
			duration:     firstDur,
		}
	}
	return o.executeBoundedZeroToolRetry(ctx, cfg, res.Tokens, firstDur, err, trigger)
}

func retryTrigger(ctx context.Context, cfg *boundedSkillLensConfig, err error) string {
	if err == nil || ctx.Err() != nil {
		return ""
	}
	if cfg.allowTimeoutRetry && isTimeoutErr(err) && cfg.timeout > 0 {
		return triggerTimeout
	}
	if cfg.allowMaxTurnsRetry && errors.Is(err, runner.ErrMaxTurns) && cfg.lens.ID != lensIDVerification {
		return triggerMaxTurns
	}
	return ""
}

func (o *Orchestrator) executeBoundedZeroToolRetry(
	ctx context.Context,
	cfg *boundedSkillLensConfig,
	firstTokens protocol.TokenUsage,
	firstDur time.Duration,
	firstErr error,
	trigger string,
) boundedSkillLensResult {
	firstStatus := telemetry.RunnerStatusError
	firstSkipCode := telemetryMaxTurnsExceeded
	if trigger == triggerTimeout {
		firstStatus = telemetry.RunnerStatusTimeout
		firstSkipCode = protocol.WarningLensTimeout
	}
	recordBoundedInvocation(cfg, &boundedInvocationRecord{
		status:   firstStatus,
		skipCode: firstSkipCode,
		duration: firstDur,
		prompt:   cfg.prompt,
		maxTurns: cfg.maxTurns,
		tokens:   firstTokens,
	})

	retryPrompt := cfg.prompt + zeroToolRetryBlock(trigger, cfg.timeoutRetryBlock)
	start := o.now()
	retryRes, retryErr := cfg.runner.Run(ctx, protocol.RunRequest{
		Role:         cfg.lens.ID,
		WorkDir:      cfg.workDir,
		SandboxMode:  cfg.sandboxMode,
		ReadOnlyDirs: cfg.readOnlyDirs,
		Prompt:       retryPrompt,
		JSONSchema:   "",
		Model:        cfg.model,
		Effort:       protocol.ReasoningEffortNone,
		MaxTurns:     maxTurnsZeroToolRetry,
		DisableTools: true,
		Timeout:      min(cfg.timeout, maxZeroToolRetryTimeout),
		Ephemeral:    cfg.ephemeral,
	})
	retryDur := retryRes.Duration
	if retryDur <= 0 {
		retryDur = o.now().Sub(start)
	}

	totalInput := firstTokens.InputTokens + retryRes.Tokens.InputTokens
	totalOutput := firstTokens.OutputTokens + retryRes.Tokens.OutputTokens
	totalDuration := firstDur + retryDur

	if retryErr == nil && strings.TrimSpace(retryRes.Output) != "" {
		reportText := unverifiedReportNote + retryRes.Output
		recordBoundedInvocation(cfg, &boundedInvocationRecord{
			status:      telemetry.RunnerStatusOK,
			skipCode:    telemetryZeroToolRetryOK,
			duration:    retryDur,
			prompt:      retryPrompt,
			outputBytes: int64(len(reportText)),
			maxTurns:    maxTurnsZeroToolRetry,
			tokens:      retryRes.Tokens,
		})
		return boundedSkillLensResult{
			summary: protocol.LensRunSummary{
				Lens:           cfg.lens.ID,
				Status:         "ok",
				ResolvedSource: cfg.lens.ResolvedSource,
				DurationMs:     elapsedMs(totalDuration),
			},
			warning:         retrySuccessWarning(cfg.lens.ID, trigger),
			inputTokens:     totalInput,
			outputTokens:    totalOutput,
			output:          retryRes.Output,
			reportText:      reportText,
			unverifiedRetry: true,
			zeroTool:        true,
			duration:        totalDuration,
		}
	}

	if retryErr == nil {
		retryErr = errors.New(defaultIfEmpty(cfg.emptyOutputError, "empty lens report") + " on zero-tool retry")
	}
	statusStr, telStatus, warnCode := classifyLensRunError(retryErr)
	if trigger == triggerMaxTurns {
		warnCode = protocol.WarningLensFailed
	}
	recordBoundedInvocation(cfg, &boundedInvocationRecord{
		status:   telStatus,
		skipCode: telemetryZeroToolRetryFail,
		duration: retryDur,
		prompt:   retryPrompt,
		maxTurns: maxTurnsZeroToolRetry,
		tokens:   retryRes.Tokens,
	})
	message := fmt.Sprintf("lens %q reached max turns (%v) and zero-tool retry %s: %v", cfg.lens.ID, firstErr, statusStr, retryErr)
	if trigger == triggerTimeout {
		message = fmt.Sprintf("lens %q timed out (%v) and zero-tool retry %s: %v", cfg.lens.ID, firstErr, statusStr, retryErr)
	}
	return boundedSkillLensResult{
		summary: protocol.LensRunSummary{
			Lens:           cfg.lens.ID,
			Status:         statusStr,
			ResolvedSource: cfg.lens.ResolvedSource,
			DurationMs:     elapsedMs(totalDuration),
		},
		warning: &protocol.Warning{
			Code:    warnCode,
			Lens:    cfg.lens.ID,
			Message: message,
		},
		inputTokens:  totalInput,
		outputTokens: totalOutput,
		duration:     totalDuration,
		failed:       true,
	}
}

func retrySuccessWarning(lensID, trigger string) *protocol.Warning {
	if trigger == triggerTimeout {
		return &protocol.Warning{
			Code:    protocol.WarningLensTimeout,
			Lens:    lensID,
			Message: fmt.Sprintf("lens %q timed out and was finalized via zero-tool retry; report is incomplete/unverified", lensID),
		}
	}
	return &protocol.Warning{
		Code:    protocol.WarningLensMaxTurns,
		Lens:    lensID,
		Message: fmt.Sprintf("lens %q reached max turns and was finalized via zero-tool retry; report is incomplete/unverified", lensID),
	}
}

func zeroToolRetryBlock(trigger, timeoutBlock string) string {
	if trigger == triggerTimeout {
		if strings.TrimSpace(timeoutBlock) != "" {
			return timeoutBlock
		}
		return "\n<cr_zero_tool_retry_override>\n" +
			"- ZERO-TOOL TIMEOUT RECOVERY (MANDATORY): Previous multi-turn exploration timed out. Call ZERO tools (do NOT call read_file, search, or any command). " +
			"Synthesize your complete Markdown review in a single turn strictly from the context already provided above; mark any unverified or unchecked claims as \"" + unverifiedMarker + "\" / unverified.\n" +
			"</cr_zero_tool_retry_override>\n"
	}
	return "\n<cr_zero_tool_retry_override>\n" +
		"- ZERO-TOOL MAX-TURNS RECOVERY (MANDATORY): Previous invocation reached its turn cap before finishing. Call ZERO tools (do NOT call read_file, search, or any command). " +
		"Synthesize your complete Markdown review in a single turn strictly from the context already provided above; mark any unverified or unchecked claims as \"" + unverifiedMarker + "\" / unverified.\n" +
		"</cr_zero_tool_retry_override>\n"
}

func recordBoundedFailure(
	cfg *boundedSkillLensConfig,
	tokens protocol.TokenUsage,
	dur time.Duration,
	err error,
) boundedSkillLensResult {
	statusStr, telStatus, warnCode := classifyLensRunError(err)
	recordBoundedInvocation(cfg, &boundedInvocationRecord{
		status:   telStatus,
		skipCode: warnCode,
		duration: dur,
		prompt:   cfg.prompt,
		maxTurns: cfg.maxTurns,
		tokens:   tokens,
	})
	return boundedSkillLensResult{
		summary: protocol.LensRunSummary{
			Lens:           cfg.lens.ID,
			Status:         statusStr,
			ResolvedSource: cfg.lens.ResolvedSource,
			DurationMs:     elapsedMs(dur),
		},
		warning: &protocol.Warning{
			Code:    warnCode,
			Lens:    cfg.lens.ID,
			Message: fmt.Sprintf("lens %q %s: %v", cfg.lens.ID, statusStr, err),
		},
		inputTokens:  tokens.InputTokens,
		outputTokens: tokens.OutputTokens,
		duration:     dur,
		failed:       true,
	}
}

type boundedInvocationRecord struct {
	status      telemetry.RunnerStatus
	skipCode    string
	duration    time.Duration
	prompt      string
	outputBytes int64
	maxTurns    int
	tokens      protocol.TokenUsage
}

func recordBoundedInvocation(cfg *boundedSkillLensConfig, rec *boundedInvocationRecord) {
	if cfg == nil || cfg.lens == nil || cfg.rec == nil {
		return
	}
	payload := &telemetry.RunnerInvocationPayload{
		Role:                cfg.lens.ID,
		LensSource:          toTelemetryLensSource(cfg.lens.ResolvedSource),
		SandboxMode:         cfg.sandboxMode,
		Runner:              cfg.runnerName,
		Model:               cfg.model,
		Status:              rec.status,
		SkipOrErrorCode:     rec.skipCode,
		ArchitectureSignals: cfg.architectureSignals,
		DurationMs:          elapsedMs(rec.duration),
		PromptBytes:         int64(len(rec.prompt)),
		OutputBytes:         rec.outputBytes,
		MaxTurns:            intPtrIfPositive(rec.maxTurns),
		LensTier:            config.LensTier(cfg.lens.ID, cfg.lens.Tier),
		AbsorbedLenses:      slices.Clone(cfg.lens.AbsorbedLenses),
		SecuritySignals:     slices.Clone(cfg.securitySignals),
	}
	applyPackTelemetry(payload, cfg.lens, cfg.repoCtx)
	applyPromptTelemetry(payload, rec.prompt)
	fillTokenTelemetry(payload, finalizeInvocationTokens(cfg.cfg, cfg.lens.ID, cfg.runnerName, cfg.model, rec.tokens))
	cfg.rec.RecordRunnerInvocation(cfg.sessionID, cfg.round, payload)
}

func intPtrIfPositive(v int) *int {
	if v <= 0 {
		return nil
	}
	return intPtrValue(v)
}
