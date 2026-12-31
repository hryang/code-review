package reviewer

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func TestOrchestratorRecordsFourBucketTokensAndCostTelemetry(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a.go", []byte("package pkg\n"))
	f.CommitAll("add a.go")
	f.WriteConfig(`
models:
  light:
    runner: claude
    model: deepseek-chat
    pricing:
      input_per_1m: 2.0
      cache_read_per_1m: 0.2
      cache_write_per_1m: 2.5
      output_per_1m: 8.0
`)
	t.Setenv("CR_CONFIG", "")
	cfg, err := config.Load(config.LoadOptions{CRHome: f.CRHome})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	sr := testutil.NewScriptedRunner()
	sr.SetDefault(testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
	sr.OnRole("correctness", testutil.ScriptedResponse{Result: protocol.RunResult{
		Output: "- [blocking] pkg/a.go:1-1 | bug | Evidence: package declaration always broken | Rule: - | Boundary: -\n",
		Tokens: protocol.TokenUsage{
			InputTokens:         3100,
			UncachedInputTokens: 1000,
			CacheWriteTokens:    100,
			CachedInputTokens:   2000,
			OutputTokens:        500,
			NumTurns:            3,
		},
	}})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{
		JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`),
		Tokens: protocol.TokenUsage{
			InputTokens:         3000,
			UncachedInputTokens: 1000,
			CachedInputTokens:   2000,
			OutputTokens:        500,
			NumTurns:            2,
		},
	}})

	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		Config:        &cfg,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
		CacheRoot:     filepath.Join(t.TempDir(), "cache"),
	})
	if _, startErr := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_cost",
		BaseRef:      "HEAD~1",
		NetDiff:      "diff --git a/pkg/a.go b/pkg/a.go\n",
		ChangedFiles: []string{"pkg/a.go"},
	}); startErr != nil {
		t.Fatalf("StartRound1 failed: %v", startErr)
	}

	evRaw, err := os.ReadFile(filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName))
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	byRole := map[string]telemetry.RunnerInvocationPayload{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(evRaw)), "\n") {
		var evt telemetry.Event
		if decodeErr := json.Unmarshal([]byte(line), &evt); decodeErr != nil {
			continue
		}
		if evt.EventType == telemetry.EventTypeRunnerInvocation && evt.RunnerInvocation != nil {
			byRole[evt.RunnerInvocation.Role] = *evt.RunnerInvocation
		}
	}

	corr, ok := byRole["correctness"]
	if !ok {
		t.Fatalf("missing correctness event; roles=%v", byRole)
	}
	if corr.UncachedInputTokens == nil || *corr.UncachedInputTokens != 1000 ||
		corr.CacheWriteTokens == nil || *corr.CacheWriteTokens != 100 ||
		corr.CachedTokens == nil || *corr.CachedTokens != 2000 ||
		corr.OutputTokens == nil || *corr.OutputTokens != 500 ||
		corr.NumTurns == nil || *corr.NumTurns != 3 {
		t.Fatalf("correctness token telemetry = %+v", corr)
	}
	if corr.CostAccuracy != protocol.CostAccuracyExact {
		t.Fatalf("correctness cost_accuracy = %q, want exact (pricing override)", corr.CostAccuracy)
	}
	wantCorrCost := (1000*2.0 + 100*2.5 + 2000*0.2 + 500*8.0) / 1_000_000
	if corr.CostUSD == nil || math.Abs(*corr.CostUSD-wantCorrCost) > 1e-12 {
		t.Fatalf("correctness cost_usd = %v, want %v", corr.CostUSD, wantCorrCost)
	}

	lead, ok := byRole["lead_reviewer"]
	if !ok {
		t.Fatalf("missing lead_reviewer event; roles=%v", byRole)
	}
	if lead.CostAccuracy != protocol.CostAccuracyEstimated {
		t.Fatalf("lead_reviewer cost_accuracy = %q, want estimated (agy subscription tier price)", lead.CostAccuracy)
	}
	wantLeadCost := (1000*2.50 + 2000*0.25 + 500*12.50) / 1_000_000
	if lead.CostUSD == nil || math.Abs(*lead.CostUSD-wantLeadCost) > 1e-12 {
		t.Fatalf("lead cost_usd = %v, want %v", lead.CostUSD, wantLeadCost)
	}
}
