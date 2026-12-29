package telemetry

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSessionDiagnosticsWorktreeCollisionAndBilling(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	rr := f.OpenRepoRoot()
	layout2 := rr.Layout()
	layout2.WorktreeKey = "wt2"
	rr2, err := statefs.OpenRepoRoot(layout2)
	if err != nil {
		t.Fatalf("open second worktree root: %v", err)
	}
	defer func() { _ = rr2.Close() }()

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	cfg := config.TelemetryConfig{Enabled: true, MaxFileBytes: 1 << 20}
	rec1 := NewRecorder(rr, cfg, false, nil, func() time.Time { return base })
	rec2 := NewRecorder(rr2, cfg, false, nil, func() time.Time { return base.Add(time.Minute) })

	int64Ptr := func(v int64) *int64 { return &v }
	float64Ptr := func(v float64) *float64 { return &v }
	boolPtr := func(v bool) *bool { return &v }
	const sid = "sess_20261228_01"

	rec1.RecordRunnerInvocation(sid, 1, &RunnerInvocationPayload{
		Role:                "correctness",
		Runner:              "claude",
		Model:               "deepseek-v4.1-flash-1214",
		Status:              RunnerStatusOK,
		DurationMs:          120,
		PromptBytes:         900,
		OutputBytes:         100,
		InputTokens:         int64Ptr(950),
		UncachedInputTokens: int64Ptr(400),
		CacheWriteTokens:    int64Ptr(50),
		CachedTokens:        int64Ptr(550),
		OutputTokens:        int64Ptr(200),
		CostUSD:             float64Ptr(0.01),
		CostAccuracy:        protocol.CostAccuracyExact,
		CtxpackComplete:     boolPtr(true),
	})
	rec1.RecordRunnerInvocation(sid, 1, &RunnerInvocationPayload{
		Role:   "security",
		Runner: "claude",
		Model:  "deepseek-v4.1-flash-1214",
		Status: RunnerStatusSkipped,
	})
	rec1.RecordOutcome(&Outcome{
		SessionID:     sid,
		FinalStatus:   protocol.SessionStatusApproved,
		TotalRounds:   2,
		EndedAt:       base.Add(time.Minute).Format(time.RFC3339Nano),
		Findings:      []FindingOutcome{},
		PrecedentHits: map[string]int{},
	})
	rec2.RecordRunnerInvocation(sid, 1, &RunnerInvocationPayload{
		Role:                "standards",
		Runner:              "claude",
		Model:               "deepseek-v4.1-flash-1214",
		Status:              RunnerStatusOK,
		DurationMs:          50,
		OutputBytes:         20,
		InputTokens:         int64Ptr(10),
		UncachedInputTokens: int64Ptr(10),
		OutputTokens:        int64Ptr(5),
		CostUSD:             float64Ptr(0.02),
		CostAccuracy:        protocol.CostAccuracyExact,
		CtxpackComplete:     boolPtr(false),
	})
	rec2.RecordOutcome(&Outcome{
		SessionID:     sid,
		FinalStatus:   protocol.SessionStatusApproved,
		TotalRounds:   1,
		EndedAt:       base.Add(2 * time.Minute).Format(time.RFC3339Nano),
		Findings:      []FindingOutcome{},
		PrecedentHits: map[string]int{},
	})

	// Shared repo ledger must count both worktree sessions with the same ID separately.
	all, err := Aggregate(rr, StatsOptions{})
	if err != nil {
		t.Fatalf("Aggregate all: %v", err)
	}
	if all.Sessions.Total != 2 {
		t.Fatalf("all sessions.total = %d, want 2 across distinct worktrees", all.Sessions.Total)
	}
	if all.Session != nil {
		t.Fatalf("aggregate without --session must not populate session diagnostics")
	}

	prof, err := Aggregate(rr, StatsOptions{Session: sid, Top: 1})
	if err != nil {
		t.Fatalf("Aggregate session: %v", err)
	}
	if prof.Session == nil {
		t.Fatal("session diagnostics missing")
	}
	s := prof.Session
	if s.WorktreeID != rr.Layout().WorktreeKey {
		t.Errorf("worktree_id = %q, want current %q", s.WorktreeID, rr.Layout().WorktreeKey)
	}
	if s.ExecutedCalls != 1 || s.SkippedCalls != 1 {
		t.Errorf("calls = executed:%d skipped:%d, want 1/1", s.ExecutedCalls, s.SkippedCalls)
	}
	b := s.Billing
	if b.UncachedInput.Tokens != 400 || b.CacheWrite.Tokens != 50 || b.CachedInput.Tokens != 550 || b.Output.Tokens != 200 {
		t.Errorf("four buckets = %+v", b)
	}
	if math.Abs(b.CostUSD-0.01) > 1e-9 || b.CostAccuracy != protocol.CostAccuracyExact {
		t.Errorf("total cost = %v accuracy=%q, want 0.01 exact", b.CostUSD, b.CostAccuracy)
	}
	wantUncachedCost := 400.0 * 0.30 / 1e6
	if math.Abs(b.UncachedInput.CostUSD-wantUncachedCost) > 1e-12 {
		t.Errorf("uncached bucket cost = %v, want %v", b.UncachedInput.CostUSD, wantUncachedCost)
	}
	if b.VisibleOutputBytes != 100 || b.OutputTokensPerVisibleByte != 2.0 ||
		b.EstimatedVisibleTokens != 25 || b.EstimatedThinkingTokens != 175 ||
		math.Abs(b.EstimatedThinkingRatio-0.875) > 1e-9 {
		t.Errorf("visible/thinking ratio mismatch: %+v", b)
	}
	if len(s.CtxpackGroups) != 1 || s.CtxpackGroups[0].CtxpackComplete != "true" ||
		s.CtxpackGroups[0].Calls != 1 || s.CtxpackGroups[0].OutputTokens != 200 {
		t.Errorf("ctxpack groups = %+v", s.CtxpackGroups)
	}
	if len(s.TopCalls) != 1 || s.TopCalls[0].Role != "correctness" || s.TopCalls[0].CostUSD != 0.01 {
		t.Errorf("top calls = %+v", s.TopCalls)
	}
	if s.Outcome == nil || s.Outcome.FinalStatus != protocol.SessionStatusApproved || s.Outcome.TotalRounds != 2 {
		t.Errorf("outcome = %+v", s.Outcome)
	}

	// Explicitly select the second worktree to prove diagnostics can disambiguate.
	other, err := Aggregate(rr, StatsOptions{Session: sid, WorktreeID: "wt2", Top: 5})
	if err != nil {
		t.Fatalf("Aggregate session wt2: %v", err)
	}
	if other.Session == nil || other.Session.WorktreeID != "wt2" || other.Session.Billing.CostUSD != 0.02 ||
		len(other.Session.CtxpackGroups) != 1 || other.Session.CtxpackGroups[0].CtxpackComplete != "false" {
		t.Fatalf("wt2 session diagnostics = %+v", other.Session)
	}

	if _, aggErr := Aggregate(rr, StatsOptions{Session: sid, Last: 1}); aggErr == nil {
		t.Fatal("expected error combining session and last")
	}
	if _, aggErr := Aggregate(rr, StatsOptions{Session: sid, Top: -1}); aggErr == nil {
		t.Fatal("expected error for negative top")
	}
	// Ensure raw persisted outcome/event records carry worktree_id.
	rawEvents, err := rr.ReadFile("stats/" + EventsFileName)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if !strings.Contains(string(rawEvents), `"worktree_id":"`+rr.Layout().WorktreeKey+`"`) {
		t.Fatalf("events.jsonl missing worktree_id: %s", string(rawEvents))
	}
}
