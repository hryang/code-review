package cli

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func TestStatsAggregatesFourBucketTokensAndCostAccuracy(t *testing.T) {
	fx := testutil.NewRepoFixture(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	var warn bytes.Buffer
	rec := telemetry.NewRecorder(fx.OpenRepoRoot(), config.TelemetryConfig{
		Enabled:      true,
		MaxFileBytes: config.DefaultTelemetryMaxFileBytes,
	}, false, &warn, func() time.Time { return now })

	uncached100, cacheWrite50, cached150, out40, turns2 := int64(100), int64(50), int64(150), int64(40), 2
	corrCost := 0.01
	rec.RecordRunnerInvocation("s-cost", 1, &telemetry.RunnerInvocationPayload{
		Role:                "lens:correctness",
		Status:              telemetry.RunnerStatusOK,
		DurationMs:          100,
		InputTokens:         new(int64(300)),
		UncachedInputTokens: &uncached100,
		CacheWriteTokens:    &cacheWrite50,
		CachedTokens:        &cached150,
		OutputTokens:        &out40,
		NumTurns:            &turns2,
		CostUSD:             &corrCost,
		CostAccuracy:        protocol.CostAccuracyExact,
	})
	uncached200, cached300, leadOut100 := int64(200), int64(300), int64(100)
	leadCost := 0.05
	rec.RecordRunnerInvocation("s-cost", 1, &telemetry.RunnerInvocationPayload{
		Role:                "lead_reviewer",
		Status:              telemetry.RunnerStatusOK,
		DurationMs:          200,
		InputTokens:         new(int64(500)),
		UncachedInputTokens: &uncached200,
		CachedTokens:        &cached300,
		OutputTokens:        &leadOut100,
		CostUSD:             &leadCost,
		CostAccuracy:        protocol.CostAccuracyEstimated,
	})

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"stats", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
		Now:     func() time.Time { return now },
	})
	if code != protocol.ExitApproved {
		t.Fatalf("stats --json exit = %d; stderr=%s", code, stderr.String())
	}
	var env protocol.StatsEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal stats: %v\nraw=%s", err, stdout.String())
	}
	if math.Abs(env.Latency.TotalCostUSD-0.06) > 1e-9 ||
		math.Abs(env.Latency.ExactCostUSD-0.01) > 1e-9 ||
		math.Abs(env.Latency.EstimatedCostUSD-0.05) > 1e-9 {
		t.Fatalf("latency cost totals = total:%v exact:%v estimated:%v, want 0.06/0.01/0.05",
			env.Latency.TotalCostUSD, env.Latency.ExactCostUSD, env.Latency.EstimatedCostUSD)
	}
	roles := make(map[string]protocol.RoleLatency, len(env.Latency.ByRole))
	for _, rl := range env.Latency.ByRole {
		roles[rl.Role] = rl
	}
	corr := roles["lens:correctness"]
	if corr.UncachedInputTokens != 100 || corr.CacheWriteTokens != 50 || corr.CachedTokens != 150 ||
		corr.InputTokens != 300 || corr.OutputTokens != 40 ||
		math.Abs(corr.CostUSD-0.01) > 1e-9 || corr.CostAccuracy != protocol.CostAccuracyExact {
		t.Fatalf("correctness role = %+v", corr)
	}
	lead := roles["lead_reviewer"]
	if lead.UncachedInputTokens != 200 || lead.CachedTokens != 300 ||
		math.Abs(lead.CostUSD-0.05) > 1e-9 || lead.CostAccuracy != protocol.CostAccuracyEstimated {
		t.Fatalf("lead role = %+v", lead)
	}

	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"stats"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
		Now:     func() time.Time { return now },
	})
	if code != protocol.ExitApproved {
		t.Fatalf("stats text exit = %d; stderr=%s", code, stderr.String())
	}
	text := stdout.String()
	for _, needle := range []string{"CACHE_TOK", "COST($)", "Total Cost", "0.06", "exact", "estimated"} {
		if !strings.Contains(text, needle) {
			t.Errorf("stats text missing %q:\n%s", needle, text)
		}
	}
}
