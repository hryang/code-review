package telemetry

import (
	"cmp"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
)

const estimatedBytesPerVisibleToken = 4

func buildSessionDiagnostics(
	sessionID, worktreeID string,
	outcomes []parsedOutcome,
	events []parsedEvent,
	topN int,
) *protocol.StatsSessionDiagnostics {
	report := &protocol.StatsSessionDiagnostics{
		SessionID:     sessionID,
		WorktreeID:    worktreeID,
		CtxpackGroups: []protocol.StatsCtxpackGroup{},
		TopCalls:      []protocol.StatsTopCall{},
	}
	if outcome := latestSessionOutcome(outcomes); outcome != nil {
		report.Outcome = &protocol.StatsSessionOutcome{
			FinalStatus:     outcome.outcome.FinalStatus,
			TotalRounds:     outcome.outcome.TotalRounds,
			TotalDurationMs: outcome.outcome.TotalDurationMs,
			EndedAt:         outcome.outcome.EndedAt,
		}
		if outcome.outcome.WorktreeID != "" {
			report.WorktreeID = outcome.outcome.WorktreeID
		}
	}
	if report.WorktreeID == "" {
		report.WorktreeID = firstEventWorktreeID(events)
	}

	var billing protocol.StatsTokenBilling
	groups := make(map[string]*protocol.StatsCtxpackGroup)
	topCalls := make([]protocol.StatsTopCall, 0)
	for i := range events {
		e := &events[i]
		if e.event.EventType != EventTypeRunnerInvocation || e.event.RunnerInvocation == nil {
			continue
		}
		p := e.event.RunnerInvocation
		if p.Status == RunnerStatusSkipped {
			report.SkippedCalls++
			continue
		}
		report.ExecutedCalls++
		call := invocationCallRecord(p)
		accumulateSessionBilling(&billing, p, &call)
		accumulateCtxpackGroup(groups, p, &call)

		if topN > 0 {
			topCalls = append(topCalls, protocol.StatsTopCall{
				Timestamp:           e.event.Timestamp,
				Round:               e.event.Round,
				Role:                p.Role,
				Runner:              p.Runner,
				Model:               p.Model,
				Status:              string(p.Status),
				CostUSD:             call.cost,
				CostAccuracy:        call.accuracy,
				DurationMs:          p.DurationMs,
				PromptBytes:         p.PromptBytes,
				OutputBytes:         p.OutputBytes,
				InputTokens:         call.inputTokens,
				UncachedInputTokens: call.uncachedInput,
				CacheWriteTokens:    call.cacheWrite,
				CachedTokens:        call.cachedInput,
				OutputTokens:        call.outputTokens,
				CtxpackComplete:     cloneBoolPtr(p.CtxpackComplete),
				NumTurns:            cloneIntPtr(p.NumTurns),
				MaxTurns:            cloneIntPtr(p.MaxTurns),
			})
		}
	}
	finalizeSessionBilling(&billing)
	report.Billing = billing
	report.CtxpackGroups = sortedCtxpackGroups(groups)
	report.TopCalls = selectTopCalls(topCalls, topN)
	return report
}

type invocationCall struct {
	uncachedInput int64
	cacheWrite    int64
	cachedInput   int64
	outputTokens  int64
	inputTokens   int64
	cost          float64
	accuracy      protocol.CostAccuracy
	quote         pricing.Rates
}

func invocationCallRecord(p *RunnerInvocationPayload) invocationCall {
	call := invocationCall{
		uncachedInput: int64PtrValue(p.UncachedInputTokens),
		cacheWrite:    int64PtrValue(p.CacheWriteTokens),
		cachedInput:   int64PtrValue(p.CachedTokens),
		outputTokens:  int64PtrValue(p.OutputTokens),
		inputTokens:   int64PtrValue(p.InputTokens),
	}
	if call.inputTokens == 0 {
		call.inputTokens = call.uncachedInput + call.cacheWrite + call.cachedInput
	}
	quote := pricing.Resolve(p.Runner, p.Model, "", nil)
	call.quote = quote.Rates
	if p.CostUSD != nil {
		call.cost = *p.CostUSD
	} else {
		call.cost = pricing.ComputeCost(quote.Rates, call.uncachedInput, call.cacheWrite, call.cachedInput, call.outputTokens)
	}
	acc := p.CostAccuracy
	if acc == "" && invocationHasUsage(p) {
		acc = protocol.CostAccuracy(quote.Accuracy)
	}
	call.accuracy = acc
	return call
}

func invocationHasUsage(p *RunnerInvocationPayload) bool {
	if p == nil {
		return false
	}
	return p.CostUSD != nil ||
		int64PtrValue(p.InputTokens) > 0 ||
		int64PtrValue(p.OutputTokens) > 0 ||
		int64PtrValue(p.UncachedInputTokens) > 0 ||
		int64PtrValue(p.CacheWriteTokens) > 0 ||
		int64PtrValue(p.CachedTokens) > 0
}

func accumulateSessionBilling(b *protocol.StatsTokenBilling, p *RunnerInvocationPayload, call *invocationCall) {
	addBillingBucket(&b.UncachedInput, call.uncachedInput)
	addBillingBucket(&b.CacheWrite, call.cacheWrite)
	addBillingBucket(&b.CachedInput, call.cachedInput)
	addBillingBucket(&b.Output, call.outputTokens)
	// Bucket costs use resolved pricing rates; total cost uses the recorded
	// runner cost when available so it remains consistent with cr stats.
	addBillingBucketCost(&b.UncachedInput, call.uncachedInput, call.quote.InputPer1M)
	addBillingBucketCost(&b.CacheWrite, call.cacheWrite, call.quote.CacheWritePer1M)
	addBillingBucketCost(&b.CachedInput, call.cachedInput, call.quote.CacheReadPer1M)
	addBillingBucketCost(&b.Output, call.outputTokens, call.quote.OutputPer1M)
	b.CostUSD += call.cost
	b.VisibleOutputBytes += max(0, p.OutputBytes)
	acc := call.accuracy
	if acc == "" && (call.cost != 0 || call.uncachedInput+call.cacheWrite+call.cachedInput+call.outputTokens > 0) {
		acc = protocol.CostAccuracy(pricing.Resolve(p.Runner, p.Model, "", nil).Accuracy)
	}
	b.CostAccuracy = mergeCostAccuracy(b.CostAccuracy, acc)
}

func addBillingBucket(bucket *protocol.StatsBillingBucket, tokens int64) {
	bucket.Tokens += max(0, tokens)
}

func addBillingBucketCost(bucket *protocol.StatsBillingBucket, tokens int64, per1M float64) {
	if tokens <= 0 {
		return
	}
	bucket.CostUSD += float64(tokens) * per1M / 1_000_000
}

func finalizeSessionBilling(b *protocol.StatsTokenBilling) {
	visibleBytes := max(0, b.VisibleOutputBytes)
	outputTokens := max(0, b.Output.Tokens)
	if visibleBytes > 0 {
		b.OutputTokensPerVisibleByte = float64(outputTokens) / float64(visibleBytes)
	}
	b.EstimatedVisibleTokens = visibleBytes / estimatedBytesPerVisibleToken
	b.EstimatedThinkingTokens = max(0, outputTokens-b.EstimatedVisibleTokens)
	if outputTokens > 0 {
		b.EstimatedThinkingRatio = float64(b.EstimatedThinkingTokens) / float64(outputTokens)
	}
}

func accumulateCtxpackGroup(
	groups map[string]*protocol.StatsCtxpackGroup,
	p *RunnerInvocationPayload,
	call *invocationCall,
) {
	label := ctxpackGroupLabel(p.CtxpackComplete)
	group := groups[label]
	if group == nil {
		group = &protocol.StatsCtxpackGroup{CtxpackComplete: label}
		groups[label] = group
	}
	group.Calls++
	group.CostUSD += call.cost
	group.InputTokens += call.inputTokens
	group.UncachedInputTokens += call.uncachedInput
	group.CacheWriteTokens += call.cacheWrite
	group.CachedTokens += call.cachedInput
	group.OutputTokens += call.outputTokens
	group.VisibleOutputBytes += max(0, p.OutputBytes)
}

func ctxpackGroupLabel(complete *bool) string {
	if complete == nil {
		return "unset"
	}
	if *complete {
		return "true"
	}
	return "false"
}

func sortedCtxpackGroups(groups map[string]*protocol.StatsCtxpackGroup) []protocol.StatsCtxpackGroup {
	out := make([]protocol.StatsCtxpackGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b protocol.StatsCtxpackGroup) int {
		return strings.Compare(a.CtxpackComplete, b.CtxpackComplete)
	})
	return out
}

func selectTopCalls(calls []protocol.StatsTopCall, topN int) []protocol.StatsTopCall {
	if topN <= 0 || len(calls) == 0 {
		return []protocol.StatsTopCall{}
	}
	sorted := slices.Clone(calls)
	slices.SortStableFunc(sorted, func(a, b protocol.StatsTopCall) int {
		if a.CostUSD != b.CostUSD {
			return cmp.Compare(b.CostUSD, a.CostUSD)
		}
		if a.OutputTokens != b.OutputTokens {
			return cmp.Compare(b.OutputTokens, a.OutputTokens)
		}
		if c := strings.Compare(a.Timestamp, b.Timestamp); c != 0 {
			return c
		}
		if c := strings.Compare(a.Role, b.Role); c != 0 {
			return c
		}
		return strings.Compare(a.Runner, b.Runner)
	})
	if len(sorted) > topN {
		sorted = sorted[:topN]
	}
	return sorted
}

func latestSessionOutcome(outcomes []parsedOutcome) *parsedOutcome {
	var latest *parsedOutcome
	for i := range outcomes {
		o := &outcomes[i]
		if latest == nil || o.endedAt.After(latest.endedAt) ||
			(o.endedAt.Equal(latest.endedAt) && o.outcome.WorktreeID > latest.outcome.WorktreeID) {
			latest = o
		}
	}
	return latest
}

func firstEventWorktreeID(events []parsedEvent) string {
	for i := range events {
		if events[i].event.WorktreeID != "" {
			return events[i].event.WorktreeID
		}
	}
	return ""
}

func int64PtrValue(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	copied := *v
	return &copied
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	copied := *v
	return &copied
}
