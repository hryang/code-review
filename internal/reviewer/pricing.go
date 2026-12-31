package reviewer

import (
	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
)

func hasTokenUsage(tokens *protocol.TokenUsage) bool {
	if tokens == nil {
		return false
	}
	return tokens.InputTokens > 0 ||
		tokens.OutputTokens > 0 ||
		tokens.UncachedInputTokens > 0 ||
		tokens.CacheWriteTokens > 0 ||
		tokens.CachedInputTokens > 0 ||
		tokens.NumTurns > 0 ||
		tokens.CostAccuracy != ""
}

func finalizeInvocationTokens(
	cfg *config.Config,
	tier, runnerName, model string,
	override *pricing.Rates,
	tokens protocol.TokenUsage,
) protocol.TokenUsage {
	if !hasTokenUsage(&tokens) {
		return tokens
	}
	if override == nil && cfg != nil {
		if tier == pricing.TierHeavy {
			override = cfg.Models.Heavy.Pricing
		} else {
			override = cfg.Models.Light.Pricing
		}
	}
	quote := pricing.Resolve(runnerName, model, tier, override)
	uncached := tokens.UncachedInputTokens
	cacheWrite := tokens.CacheWriteTokens
	cached := tokens.CachedInputTokens
	if uncached == 0 && cacheWrite == 0 && cached == 0 && tokens.InputTokens > 0 {
		uncached = tokens.InputTokens
		tokens.UncachedInputTokens = uncached
	}
	tokens.CostUSD = pricing.ComputeCost(quote.Rates, uncached, cacheWrite, cached, tokens.OutputTokens)
	tokens.CostAccuracy = protocol.CostAccuracy(quote.Accuracy)
	return tokens
}

func fillTokenTelemetry(payload *telemetry.RunnerInvocationPayload, tokens *protocol.TokenUsage) {
	if payload == nil || tokens == nil {
		return
	}
	if tokens.InputTokens > 0 {
		v := tokens.InputTokens
		payload.InputTokens = &v
	}
	if tokens.OutputTokens > 0 {
		v := tokens.OutputTokens
		payload.OutputTokens = &v
	}
	if !hasTokenUsage(tokens) {
		return
	}
	if tokens.UncachedInputTokens > 0 {
		v := tokens.UncachedInputTokens
		payload.UncachedInputTokens = &v
	}
	if tokens.CacheWriteTokens > 0 {
		v := tokens.CacheWriteTokens
		payload.CacheWriteTokens = &v
	}
	if tokens.CachedInputTokens > 0 {
		v := tokens.CachedInputTokens
		payload.CachedTokens = &v
	}
	if tokens.NumTurns > 0 {
		t := tokens.NumTurns
		payload.NumTurns = &t
	}
	if tokens.CostAccuracy != "" {
		cost := tokens.CostUSD
		payload.CostUSD = &cost
		payload.CostAccuracy = tokens.CostAccuracy
	}
}
