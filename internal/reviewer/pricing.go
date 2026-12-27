package reviewer

import (
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
)

func hasTokenUsage(tokens protocol.TokenUsage) bool {
	return tokens.InputTokens > 0 ||
		tokens.OutputTokens > 0 ||
		tokens.UncachedInputTokens > 0 ||
		tokens.CacheWriteTokens > 0 ||
		tokens.CachedInputTokens > 0 ||
		tokens.NumTurns > 0 ||
		tokens.CostAccuracy != ""
}

// finalizeInvocationTokens computes end-to-end USD cost and billing accuracy for
// an invocation using the role tier, optional models.<tier>.pricing override,
// and public/tier-reference rates. Legacy runners that only report totals are
// treated as uncached input.
func finalizeInvocationTokens(cfg *config.Config, role, runnerName, model string, tokens protocol.TokenUsage) protocol.TokenUsage {
	if !hasTokenUsage(tokens) {
		return tokens
	}
	tier := roleModelTier(cfg, role, runnerName, model)
	var override *pricing.Rates
	if cfg != nil {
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

func roleModelTier(cfg *config.Config, role, runnerName, model string) string {
	lensID := strings.TrimPrefix(role, "lens:")
	if lensID == leadRoleName {
		return leadModelTier(cfg, runnerName, model)
	}
	if cfg != nil {
		if lensCfg, ok := cfg.Lenses[lensID]; ok {
			return config.LensTier(lensID, lensCfg.Tier)
		}
	}
	return config.LensTier(lensID, "")
}

func leadModelTier(cfg *config.Config, runnerName, model string) string {
	if cfg == nil || model == "" {
		return pricing.TierHeavy
	}
	if model == config.DefaultLensModel {
		return pricing.TierLight
	}
	if model == cfg.Models.Light.Model &&
		config.CanonicalRunnerName(runnerName) == config.CanonicalRunnerName(cfg.Models.Light.Runner) {
		return pricing.TierLight
	}
	return pricing.TierHeavy
}

func fillTokenTelemetry(payload *telemetry.RunnerInvocationPayload, tokens protocol.TokenUsage) {
	payload.InputTokens = optionalTokenPtr(tokens.InputTokens)
	payload.OutputTokens = optionalTokenPtr(tokens.OutputTokens)
	if !hasTokenUsage(tokens) {
		return
	}
	payload.UncachedInputTokens = optionalTokenPtr(tokens.UncachedInputTokens)
	payload.CacheWriteTokens = optionalTokenPtr(tokens.CacheWriteTokens)
	payload.CachedTokens = optionalTokenPtr(tokens.CachedInputTokens)
	if tokens.NumTurns > 0 {
		turns := tokens.NumTurns
		payload.NumTurns = &turns
	}
	if tokens.CostAccuracy != "" {
		cost := tokens.CostUSD
		payload.CostUSD = &cost
		payload.CostAccuracy = tokens.CostAccuracy
	}
}
