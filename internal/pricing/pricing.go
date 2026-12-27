// Package pricing resolves per-model token rates and billing accuracy for
// end-to-end cost telemetry.
package pricing

import "strings"

// Tier identifies a model tier used for reference-price fallback.
const (
	TierHeavy = "heavy"
	TierLight = "light"
)

// Accuracy describes how trustworthy a computed cost is.
type Accuracy string

const (
	// AccuracyExact indicates a public API list price or an explicit user override.
	AccuracyExact Accuracy = "exact"
	// AccuracyEstimated indicates a tier reference price for subscription/Credits backends.
	AccuracyEstimated Accuracy = "estimated"
)

// Rates holds per-1M-token USD prices for each token bucket.
type Rates struct {
	InputPer1M      float64 `json:"input_per_1m"      yaml:"input_per_1m"`
	CacheReadPer1M  float64 `json:"cache_read_per_1m" yaml:"cache_read_per_1m"`
	CacheWritePer1M float64 `json:"cache_write_per_1m" yaml:"cache_write_per_1m"`
	OutputPer1M     float64 `json:"output_per_1m"     yaml:"output_per_1m"`
}

// Quote is a resolved price table together with its billing accuracy.
type Quote struct {
	Rates    Rates
	Accuracy Accuracy
}

type modelPrice struct {
	prefix string
	rates  Rates
}

var heavyReferenceRates = Rates{
	InputPer1M:      2.50,
	CacheReadPer1M:  0.25,
	CacheWritePer1M: 3.125,
	OutputPer1M:     12.50,
}

var lightReferenceRates = Rates{
	InputPer1M:      0.50,
	CacheReadPer1M:  0.05,
	CacheWritePer1M: 0.625,
	OutputPer1M:     2.50,
}

// publicAPIPrices is ordered most-specific prefix first.
var publicAPIPrices = []modelPrice{
	{prefix: "deepseek-chat", rates: Rates{InputPer1M: 0.28, CacheReadPer1M: 0.028, CacheWritePer1M: 0.28, OutputPer1M: 0.42}},
	{prefix: "deepseek-reasoner", rates: Rates{InputPer1M: 0.28, CacheReadPer1M: 0.028, CacheWritePer1M: 0.28, OutputPer1M: 0.42}},
	{prefix: "claude-3-5-haiku", rates: Rates{InputPer1M: 1.00, CacheReadPer1M: 0.10, CacheWritePer1M: 1.25, OutputPer1M: 5.00}},
	{prefix: "claude-3-haiku", rates: Rates{InputPer1M: 1.00, CacheReadPer1M: 0.10, CacheWritePer1M: 1.25, OutputPer1M: 5.00}},
	{prefix: "claude-3-opus", rates: Rates{InputPer1M: 15.00, CacheReadPer1M: 1.50, CacheWritePer1M: 18.75, OutputPer1M: 75.00}},
	{prefix: "claude-opus", rates: Rates{InputPer1M: 15.00, CacheReadPer1M: 1.50, CacheWritePer1M: 18.75, OutputPer1M: 75.00}},
	{prefix: "claude-haiku", rates: Rates{InputPer1M: 1.00, CacheReadPer1M: 0.10, CacheWritePer1M: 1.25, OutputPer1M: 5.00}},
	{prefix: "claude-sonnet", rates: Rates{InputPer1M: 3.00, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75, OutputPer1M: 15.00}},
	{prefix: "claude-", rates: Rates{InputPer1M: 3.00, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75, OutputPer1M: 15.00}},
	{prefix: "opusplan", rates: Rates{InputPer1M: 15.00, CacheReadPer1M: 1.50, CacheWritePer1M: 18.75, OutputPer1M: 75.00}},
	{prefix: "opus", rates: Rates{InputPer1M: 15.00, CacheReadPer1M: 1.50, CacheWritePer1M: 18.75, OutputPer1M: 75.00}},
	{prefix: "haiku", rates: Rates{InputPer1M: 1.00, CacheReadPer1M: 0.10, CacheWritePer1M: 1.25, OutputPer1M: 5.00}},
	{prefix: "sonnet", rates: Rates{InputPer1M: 3.00, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75, OutputPer1M: 15.00}},
	{prefix: "gpt-4o-mini", rates: Rates{InputPer1M: 0.15, CacheReadPer1M: 0.075, CacheWritePer1M: 0.15, OutputPer1M: 0.60}},
	{prefix: "gpt-4o", rates: Rates{InputPer1M: 2.50, CacheReadPer1M: 1.25, CacheWritePer1M: 2.50, OutputPer1M: 10.00}},
	{prefix: "gpt-4.1-mini", rates: Rates{InputPer1M: 0.40, CacheReadPer1M: 0.10, CacheWritePer1M: 0.40, OutputPer1M: 1.60}},
	{prefix: "gpt-4.1", rates: Rates{InputPer1M: 2.00, CacheReadPer1M: 0.50, CacheWritePer1M: 2.00, OutputPer1M: 8.00}},
	{prefix: "gpt-5", rates: Rates{InputPer1M: 1.25, CacheReadPer1M: 0.125, CacheWritePer1M: 1.25, OutputPer1M: 10.00}},
	{prefix: "gpt-", rates: Rates{InputPer1M: 2.50, CacheReadPer1M: 1.25, CacheWritePer1M: 2.50, OutputPer1M: 10.00}},
	{prefix: "o3-mini", rates: Rates{InputPer1M: 1.10, CacheReadPer1M: 0.55, CacheWritePer1M: 1.10, OutputPer1M: 4.40}},
	{prefix: "o3", rates: Rates{InputPer1M: 2.00, CacheReadPer1M: 0.50, CacheWritePer1M: 2.00, OutputPer1M: 8.00}},
	{prefix: "o4-mini", rates: Rates{InputPer1M: 1.10, CacheReadPer1M: 0.275, CacheWritePer1M: 1.10, OutputPer1M: 4.40}},
	{prefix: "o4", rates: Rates{InputPer1M: 2.00, CacheReadPer1M: 0.50, CacheWritePer1M: 2.00, OutputPer1M: 8.00}},
}

// ComputeCost returns the USD cost for the four token buckets under rates.
func ComputeCost(rates Rates, uncachedInput, cacheWrite, cached, output int64) float64 {
	return (float64(uncachedInput)*rates.InputPer1M +
		float64(cacheWrite)*rates.CacheWritePer1M +
		float64(cached)*rates.CacheReadPer1M +
		float64(output)*rates.OutputPer1M) / 1_000_000
}

// Resolve returns the effective rates for model. A user-supplied override always
// wins and is marked exact; public API model names use built-in list prices
// (exact); everything else falls back to the tier reference price (estimated).
func Resolve(runnerName, model, tier string, override *Rates) Quote {
	if override != nil {
		return Quote{Rates: *override, Accuracy: AccuracyExact}
	}

	normalizedRunner := strings.ToLower(strings.TrimSpace(runnerName))
	if normalizedRunner == "agy" || normalizedRunner == "qoder" {
		return tierReferenceQuote(tier)
	}
	normalized := strings.ToLower(strings.TrimSpace(model))
	normalized = strings.TrimSuffix(normalized, "[1m]")
	for _, candidate := range publicAPIPrices {
		if strings.HasPrefix(normalized, candidate.prefix) {
			return Quote{Rates: candidate.rates, Accuracy: AccuracyExact}
		}
	}
	return tierReferenceQuote(tier)
}

func tierReferenceQuote(tier string) Quote {
	if strings.EqualFold(strings.TrimSpace(tier), TierHeavy) {
		return Quote{Rates: heavyReferenceRates, Accuracy: AccuracyEstimated}
	}
	return Quote{Rates: lightReferenceRates, Accuracy: AccuracyEstimated}
}
