package pricing

import (
	"math"
	"testing"
)

func TestComputeCost(t *testing.T) {
	rates := Rates{InputPer1M: 0.30, CacheReadPer1M: 0.006, CacheWritePer1M: 0.30, OutputPer1M: 1.20}
	got := ComputeCost(rates, 26000, 2000, 48000, 1200)
	want := 0.010128
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("ComputeCost = %v, want %v", got, want)
	}
}

func TestResolvePublicAPIExactRates(t *testing.T) {
	deepseekFlash := Rates{InputPer1M: 0.30, CacheReadPer1M: 0.006, CacheWritePer1M: 0.30, OutputPer1M: 1.20}
	deepseekPro := Rates{InputPer1M: 1.32, CacheReadPer1M: 0.044, CacheWritePer1M: 1.32, OutputPer1M: 3.96}
	tests := []struct {
		name   string
		runner string
		model  string
		tier   string
		want   Rates
	}{
		{
			name:   "deepseek v4.1 flash configured model",
			runner: "claude",
			model:  "deepseek-v4.1-flash-1214",
			tier:   "light",
			want:   deepseekFlash,
		},
		{
			name:   "deepseek flash case insensitive",
			runner: "claude",
			model:  " DeepSeek-Flash ",
			tier:   "light",
			want:   deepseekFlash,
		},
		{
			name:   "deepseek legacy v4 flash alias",
			runner: "claude",
			model:  "deepseek-v4-flash-vision-exp",
			tier:   "light",
			want:   deepseekFlash,
		},
		{
			name:   "deepseek chat legacy alias",
			runner: "claude",
			model:  "deepseek-chat",
			tier:   "light",
			want:   deepseekFlash,
		},
		{
			name:   "deepseek reasoner legacy alias case insensitive",
			runner: "claude",
			model:  " DeepSeek-Reasoner ",
			tier:   "heavy",
			want:   deepseekFlash,
		},
		{
			name:   "deepseek v4 pro served model",
			runner: "claude",
			model:  "DeepSeek-V4-Pro-0813",
			tier:   "heavy",
			want:   deepseekPro,
		},
		{
			name:   "claude sonnet",
			runner: "claude",
			model:  "claude-sonnet-4-5",
			tier:   "light",
			want:   Rates{InputPer1M: 3.00, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75, OutputPer1M: 15.00},
		},
		{
			name:   "claude opus",
			runner: "claude",
			model:  "claude-opus-4-1",
			tier:   "heavy",
			want:   Rates{InputPer1M: 15.00, CacheReadPer1M: 1.50, CacheWritePer1M: 18.75, OutputPer1M: 75.00},
		},
		{
			name:   "claude haiku",
			runner: "claude",
			model:  "claude-haiku-4-5",
			tier:   "light",
			want:   Rates{InputPer1M: 1.00, CacheReadPer1M: 0.10, CacheWritePer1M: 1.25, OutputPer1M: 5.00},
		},
		{
			name:   "claude opus 5.5",
			runner: "claude",
			model:  "claude-opus-5-5",
			tier:   "heavy",
			want:   Rates{InputPer1M: 4.00, CacheReadPer1M: 0.20, CacheWritePer1M: 5.00, OutputPer1M: 20.00},
		},
		{
			name:   "claude sonnet 5.5",
			runner: "claude",
			model:  "claude-sonnet-5-5",
			tier:   "light",
			want:   Rates{InputPer1M: 2.00, CacheReadPer1M: 0.10, CacheWritePer1M: 2.50, OutputPer1M: 10.00},
		},
		{
			name:   "gpt 6.2 sol",
			runner: "codex",
			model:  "gpt-6.2-sol",
			tier:   "heavy",
			want:   Rates{InputPer1M: 2.00, CacheReadPer1M: 0.10, CacheWritePer1M: 2.50, OutputPer1M: 10.00},
		},
		{
			name:   "gpt 6.3 astra",
			runner: "codex",
			model:  "gpt-6.3-astra",
			tier:   "heavy",
			want:   Rates{InputPer1M: 8.00, CacheReadPer1M: 0.40, CacheWritePer1M: 10.00, OutputPer1M: 40.00},
		},
		{
			name:   "gpt 4o",
			runner: "codex",
			model:  "gpt-4o",
			tier:   "light",
			want:   Rates{InputPer1M: 2.50, CacheReadPer1M: 1.25, CacheWritePer1M: 2.50, OutputPer1M: 10.00},
		},
		{
			name:   "o3",
			runner: "codex",
			model:  "o3",
			tier:   "heavy",
			want:   Rates{InputPer1M: 2.00, CacheReadPer1M: 0.50, CacheWritePer1M: 2.00, OutputPer1M: 8.00},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Resolve(tc.runner, tc.model, tc.tier, nil)
			if got.Accuracy != AccuracyExact {
				t.Fatalf("Accuracy = %q, want %q", got.Accuracy, AccuracyExact)
			}
			if got.Rates != tc.want {
				t.Fatalf("Rates = %+v, want %+v", got.Rates, tc.want)
			}
		})
	}
}

func TestResolveTierReferenceEstimatedRates(t *testing.T) {
	heavyRef := Rates{InputPer1M: 2.50, CacheReadPer1M: 0.25, CacheWritePer1M: 3.125, OutputPer1M: 12.50}
	lightRef := Rates{InputPer1M: 0.50, CacheReadPer1M: 0.05, CacheWritePer1M: 0.625, OutputPer1M: 2.50}

	tests := []struct {
		name   string
		runner string
		model  string
		tier   string
		want   Rates
	}{
		{name: "agy heavy subscription", runner: "agy", model: "gemini-4-carbon-high", tier: "heavy", want: heavyRef},
		{name: "agy light subscription", runner: "agy", model: "gemini-helium-high", tier: "light", want: lightRef},
		{name: "qoder unknown model light", runner: "qoder", model: "qoder-fast", tier: "light", want: lightRef},
		{name: "unknown model heavy", runner: "claude", model: "custom-private", tier: "heavy", want: heavyRef},
		{name: "empty tier defaults light", runner: "claude", model: "custom-private", tier: "", want: lightRef},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Resolve(tc.runner, tc.model, tc.tier, nil)
			if got.Accuracy != AccuracyEstimated {
				t.Fatalf("Accuracy = %q, want %q", got.Accuracy, AccuracyEstimated)
			}
			if got.Rates != tc.want {
				t.Fatalf("Rates = %+v, want %+v", got.Rates, tc.want)
			}
		})
	}
}

func TestResolveOverrideWinsAndIsExact(t *testing.T) {
	override := &Rates{InputPer1M: 0.10, CacheReadPer1M: 0.01, CacheWritePer1M: 0.125, OutputPer1M: 0.20}
	got := Resolve("agy", "gemini-4-carbon-high", "heavy", override)
	if got.Accuracy != AccuracyExact {
		t.Fatalf("Accuracy = %q, want %q", got.Accuracy, AccuracyExact)
	}
	if got.Rates != *override {
		t.Fatalf("Rates = %+v, want %+v", got.Rates, *override)
	}
}

func TestResolveRunnerIsolationAndAliases(t *testing.T) {
	lightRef := lightReferenceRates
	heavyRef := heavyReferenceRates
	for _, tc := range []struct {
		runner, model, tier string
		want                Rates
	}{
		{runner: "agy", model: "claude-sonnet-4-5", tier: "light", want: lightRef},
		{runner: "qoder", model: "gpt-5", tier: "heavy", want: heavyRef},
	} {
		got := Resolve(tc.runner, tc.model, tc.tier, nil)
		if got.Accuracy != AccuracyEstimated || got.Rates != tc.want {
			t.Errorf("Resolve(%q,%q,%q) = %+v, want estimated %+v", tc.runner, tc.model, tc.tier, got, tc.want)
		}
	}
	opus := Rates{InputPer1M: 15.00, CacheReadPer1M: 1.50, CacheWritePer1M: 18.75, OutputPer1M: 75.00}
	haiku := Rates{InputPer1M: 1.00, CacheReadPer1M: 0.10, CacheWritePer1M: 1.25, OutputPer1M: 5.00}
	sonnet := Rates{InputPer1M: 3.00, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75, OutputPer1M: 15.00}
	for _, tc := range []struct {
		model string
		want  Rates
	}{
		{model: "opus", want: opus},
		{model: "opusplan", want: opus},
		{model: "haiku", want: haiku},
		{model: "sonnet", want: sonnet},
		{model: "sonnet[1m]", want: sonnet},
		{model: "claude-3-5-haiku-20241022", want: haiku},
		{model: "claude-3-opus-20240229", want: opus},
	} {
		got := Resolve("claude", tc.model, "light", nil)
		if got.Accuracy != AccuracyExact || got.Rates != tc.want {
			t.Errorf("Resolve(claude,%q) = %+v (%q), want exact %+v", tc.model, got.Rates, got.Accuracy, tc.want)
		}
	}
}
