package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func TestStatsEmptyRepo(t *testing.T) {
	fx := testutil.NewRepoFixture(t)
	snap := fx.SnapshotRealGitState()

	t.Run("text", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := Execute(t.Context(), []string{"stats"}, nil, &stdout, &stderr, Dependencies{
			WorkDir: fx.RepoDir,
			HomeDir: fx.HomeDir,
			CRHome:  fx.CRHome,
		})
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected empty stderr, got %q", stderr.String())
		}
		if !strings.Contains(stdout.String(), "No telemetry data recorded yet.") {
			t.Fatalf("unexpected empty output: %q", stdout.String())
		}
	})

	t.Run("json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := Execute(t.Context(), []string{"stats", "--json"}, nil, &stdout, &stderr, Dependencies{
			WorkDir: fx.RepoDir,
			HomeDir: fx.HomeDir,
			CRHome:  fx.CRHome,
		})
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderr.String())
		}
		var env protocol.StatsEnvelope
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("invalid json: %v\nraw: %s", err, stdout.String())
		}
		if env.SchemaVersion != protocol.SchemaVersion {
			t.Errorf("schema_version = %d, want %d", env.SchemaVersion, protocol.SchemaVersion)
		}
		if env.Sessions.Total != 0 {
			t.Errorf("sessions.total = %d, want 0", env.Sessions.Total)
		}
		if env.Warnings == nil || env.Latency.ByRole == nil || env.Lenses == nil || env.Precedents == nil {
			t.Errorf("expected non-nil empty slices in stats json: %+v", env)
		}
	})

	fx.AssertWorkspaceUntouched(snap)
}

func TestTelemetryDualStreamPrivacyAndGitIgnore(t *testing.T) {
	fx := testutil.NewRepoFixture(t)
	snap := fx.SnapshotRealGitState()
	baseTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	const (
		sampleSource = "SAMPLE_SOURCE_FN_XYZ_987654"
		sampleDiff   = "@@ -1,3 +1,5 @@ +DIFF_MARKER_LINE"
		samplePrompt = "PROMPT_MARKER_LINE_999"
	)

	var warnBuf bytes.Buffer
	rec := telemetry.NewRecorder(fx.OpenRepoRoot(), config.TelemetryConfig{
		Enabled:      true,
		MaxFileBytes: config.DefaultTelemetryMaxFileBytes,
	}, false, &warnBuf, func() time.Time { return baseTime })

	rec.RecordRoundLifecycle("sess_priv", 1, &telemetry.RoundLifecyclePayload{
		Phase:                     telemetry.PhaseStart,
		SnapshotMs:                120,
		ContextCompileMs:          80,
		DiffFiles:                 3,
		DiffAddedLines:            42,
		DiffDeletedLines:          7,
		SkippedLargeOrBinaryCount: 1,
		ResolvedSpecFound:         true,
		AbortReason:               sampleSource + "\n" + sampleDiff,
	})
	rec.RecordRunnerInvocation("sess_priv", 1, &telemetry.RunnerInvocationPayload{
		Role:            "lens:spec",
		LensSource:      telemetry.LensSourceVendored,
		SandboxMode:     protocol.SandboxRepoReadOnly,
		Runner:          "agy",
		Model:           "model-a",
		Status:          telemetry.RunnerStatusOK,
		SkipOrErrorCode: "err " + samplePrompt,
		DurationMs:      400,
		PromptBytes:     1200,
		OutputBytes:     300,
		InputTokens:     new(int64(100)),
		OutputTokens:    new(int64(50)),
		CachedTokens:    new(int64(25)),
	})
	rec.RecordGuardrail("sess_priv", 1, telemetry.GuardrailPayload{
		Guardrail: telemetry.GuardrailMissingVerificationEvidence,
		FindingID: "F-001",
		Count:     1,
	})
	rec.RecordSessionAborted("sess_priv", 1, telemetry.SessionAbortedPayload{
		ExitCode:   protocol.ExitRuntimeError,
		ErrorClass: "timeout\n" + sampleSource,
	})
	rec.RecordOutcome(&telemetry.Outcome{
		SchemaVersion:              protocol.SchemaVersion,
		SessionID:                  "sess_priv",
		EndedAt:                    baseTime.Add(time.Minute).Format(time.RFC3339),
		FinalStatus:                protocol.SessionStatusApproved,
		TotalRounds:                2,
		TotalDurationMs:            1500,
		TotalInputTokens:           100,
		TotalOutputTokens:          50,
		CandidatePrecedentsDrafted: 1,
		Findings: []telemetry.FindingOutcome{
			{
				ID:         "F-001",
				Lenses:     []string{"spec"},
				Severity:   protocol.SeverityBlocking,
				Resolution: telemetry.ResolutionFixed,
				RoundsOpen: 2,
				RuleRef:    "CODING_STANDARDS.md#3",
			},
		},
		PrecedentHits: map[string]int{"hot-path": 2},
	})

	if warnBuf.Len() != 0 {
		t.Fatalf("unexpected telemetry warning: %s", warnBuf.String())
	}

	eventsPath := filepath.Join(fx.RepoStateDir(), "stats", telemetry.EventsFileName)
	outcomesPath := filepath.Join(fx.RepoStateDir(), "stats", telemetry.OutcomesFileName)

	eventsData, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	outcomesData, err := os.ReadFile(outcomesPath)
	if err != nil {
		t.Fatalf("read outcomes.jsonl: %v", err)
	}

	combined := string(eventsData) + "\n" + string(outcomesData)
	for _, forbidden := range []string{"SAMPLE_SOURCE_FN", "DIFF_MARKER_LINE", "PROMPT_MARKER_LINE", "@@ -1,3"} {
		if strings.Contains(combined, forbidden) {
			t.Fatalf("telemetry leaked forbidden plaintext %q:\n%s", forbidden, combined)
		}
	}

	// Verify flat JSON structure for every line in events.jsonl.
	lines := strings.Split(strings.TrimSpace(string(eventsData)), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 event lines, got %d:\n%s", len(lines), string(eventsData))
	}
	for i, line := range lines {
		var raw map[string]any
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			t.Fatalf("line %d invalid json: %v", i, err)
		}
		if _, ok := raw["event_type"]; !ok {
			t.Fatalf("line %d missing event_type: %s", i, line)
		}
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("decode first line: %v", err)
	}
	if first["phase"] != "start" {
		t.Errorf("expected flat phase=start in round_lifecycle event, got %v", first)
	}
	if _, nested := first["round_lifecycle"]; nested {
		t.Errorf("expected flat JSON without nested round_lifecycle object: %s", lines[0])
	}

	// Ensure zero repo writes.
	fx.AssertWorkspaceUntouched(snap)
}

func TestTelemetryDisabledAndReadOnlyWarning(t *testing.T) {
	t.Run("no-telemetry flag disables writes", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		var warn bytes.Buffer
		rec := telemetry.NewRecorder(fx.OpenRepoRoot(), config.TelemetryConfig{
			Enabled:      true,
			MaxFileBytes: 1024,
		}, true, &warn, time.Now)
		rec.RecordRoundLifecycle("s1", 1, &telemetry.RoundLifecyclePayload{Phase: telemetry.PhaseStart})
		rec.RecordOutcome(&telemetry.Outcome{SessionID: "s1", FinalStatus: protocol.SessionStatusApproved})

		if _, err := os.Stat(filepath.Join(fx.RepoStateDir(), "stats")); !os.IsNotExist(err) {
			t.Fatalf("expected no stats directory when noTelemetry=true, err=%v", err)
		}
		if warn.Len() != 0 {
			t.Fatalf("expected no warning, got %q", warn.String())
		}
	})

	t.Run("enabled false disables writes", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		var warn bytes.Buffer
		rec := telemetry.NewRecorder(fx.OpenRepoRoot(), config.TelemetryConfig{
			Enabled:      false,
			MaxFileBytes: 1024,
		}, false, &warn, time.Now)
		rec.RecordGuardrail("s1", 1, telemetry.GuardrailPayload{Guardrail: telemetry.GuardrailSpecSourceNotFound, Count: 1})

		if _, err := os.Stat(filepath.Join(fx.RepoStateDir(), "stats")); !os.IsNotExist(err) {
			t.Fatalf("expected no stats directory when enabled=false, err=%v", err)
		}
	})

	t.Run("read-only stats path emits single stderr warning without failing", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		rr := fx.OpenRepoRoot()
		statsDir := filepath.Join(rr.Layout().RepoStateDir, "stats")
		// Create a regular file at stats so MkdirAll fails cleanly even under root.
		if err := os.WriteFile(statsDir, []byte("blocked"), 0o400); err != nil {
			t.Fatalf("create blocking file: %v", err)
		}

		var warn bytes.Buffer
		rec := telemetry.NewRecorder(fx.OpenRepoRoot(), config.TelemetryConfig{
			Enabled:      true,
			MaxFileBytes: 1024,
		}, false, &warn, time.Now)
		rec.RecordRoundLifecycle("s1", 1, &telemetry.RoundLifecyclePayload{Phase: telemetry.PhaseStart})
		rec.RecordRunnerInvocation("s1", 1, &telemetry.RunnerInvocationPayload{Role: "lens:spec", Status: telemetry.RunnerStatusOK})

		out := strings.TrimSpace(warn.String())
		if !strings.Contains(out, "telemetry warning:") {
			t.Fatalf("expected telemetry warning on stderr, got %q", out)
		}
		if strings.Contains(out, "\n") {
			t.Fatalf("expected single-line deduplicated warning, got %q", out)
		}
	})
}

func TestStatsRotationDedupCorruptAndAggregation(t *testing.T) {
	fx := testutil.NewRepoFixture(t)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	// Write s1 and s2(v1), then set MaxFileBytes to the exact file size so the
	// next write triggers exactly one rotation: s1+s2(v1) -> .1, s2(v2)+s3 -> active.
	var warn bytes.Buffer
	rec := telemetry.NewRecorder(fx.OpenRepoRoot(), config.TelemetryConfig{
		Enabled:      true,
		MaxFileBytes: config.DefaultTelemetryMaxFileBytes,
	}, false, &warn, func() time.Time { return now })

	tOld := now.Add(-10 * 24 * time.Hour)
	tMid := now.Add(-2 * 24 * time.Hour)
	tNew := now.Add(-6 * time.Hour)

	// Outcomes: s1 (old, approved), s2 (mid, duplicate updated from escalated to approved), s3 (new, aborted with open_aborted blocking finding).
	rec.RecordOutcome(&telemetry.Outcome{
		SchemaVersion: protocol.SchemaVersion,
		SessionID:     "s1",
		EndedAt:       tOld.Format(time.RFC3339),
		FinalStatus:   protocol.SessionStatusApproved,
		TotalRounds:   2,
		Findings: []telemetry.FindingOutcome{
			{ID: "F-1", Lenses: []string{"spec"}, Severity: protocol.SeverityBlocking, Resolution: telemetry.ResolutionFixed},
		},
		PrecedentHits: map[string]int{"active-hit": 1},
	})
	rec.RecordOutcome(&telemetry.Outcome{
		SchemaVersion: protocol.SchemaVersion,
		SessionID:     "s2",
		EndedAt:       tMid.Format(time.RFC3339),
		FinalStatus:   protocol.SessionStatusEscalated,
		TotalRounds:   4,
		Findings: []telemetry.FindingOutcome{
			{ID: "F-2", Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, Resolution: telemetry.ResolutionOverruled},
		},
	})
	info, err := os.Stat(filepath.Join(fx.RepoStateDir(), "stats", telemetry.OutcomesFileName))
	if err != nil {
		t.Fatalf("stat outcomes.jsonl before rotation: %v", err)
	}
	rec = telemetry.NewRecorder(fx.OpenRepoRoot(), config.TelemetryConfig{
		Enabled:      true,
		MaxFileBytes: info.Size(),
	}, false, &warn, func() time.Time { return now })
	// Updated outcome for s2 with newer timestamp (triggers rotation into .1).
	rec.RecordOutcome(&telemetry.Outcome{
		SchemaVersion: protocol.SchemaVersion,
		SessionID:     "s2",
		EndedAt:       tMid.Add(time.Hour).Format(time.RFC3339),
		FinalStatus:   protocol.SessionStatusApproved,
		TotalRounds:   5,
		Findings: []telemetry.FindingOutcome{
			{ID: "F-2", Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, Resolution: telemetry.ResolutionUpheldThenFixed},
			{ID: "F-3", Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, Resolution: telemetry.ResolutionRebuttalAccepted},
			{ID: "F-4", Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, Resolution: telemetry.ResolutionExempted},
			{ID: "F-5", Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, Resolution: telemetry.ResolutionFixed},
			{ID: "F-6", Lenses: []string{"correctness"}, Severity: protocol.SeverityAdvisory, Resolution: telemetry.ResolutionAdvisoryInformational},
		},
		PrecedentHits: map[string]int{"active-hit": 3},
	})
	// Raise threshold back up so s3 stays in the same active file as s2(v2).
	rec = telemetry.NewRecorder(fx.OpenRepoRoot(), config.TelemetryConfig{
		Enabled:      true,
		MaxFileBytes: config.DefaultTelemetryMaxFileBytes,
	}, false, &warn, func() time.Time { return now })
	rec.RecordOutcome(&telemetry.Outcome{
		SchemaVersion: protocol.SchemaVersion,
		SessionID:     "s3",
		EndedAt:       tNew.Format(time.RFC3339),
		FinalStatus:   protocol.SessionStatusAborted,
		TotalRounds:   1,
		Findings: []telemetry.FindingOutcome{
			// Only open_aborted => denominator 0 => precision_at_blocking null / N/A!
			{ID: "F-7", Lenses: []string{"verification"}, Severity: protocol.SeverityBlocking, Resolution: telemetry.ResolutionOpenAborted},
		},
	})

	// Confirm .1 backup exists for outcomes.jsonl.
	if _, statErr := os.Stat(filepath.Join(fx.RepoStateDir(), "stats", telemetry.OutcomesFileName+telemetry.BackupSuffix)); statErr != nil {
		t.Fatalf("expected rotated outcomes.jsonl.1 backup: %v", statErr)
	}

	// Write events spanning exactly one rotation.
	recEvents := func(ts time.Time, maxBytes int64, fn func(r *telemetry.Recorder)) {
		r := telemetry.NewRecorder(fx.OpenRepoRoot(), config.TelemetryConfig{
			Enabled:      true,
			MaxFileBytes: maxBytes,
		}, false, &warn, func() time.Time { return ts })
		fn(r)
	}
	recEvents(tMid, config.DefaultTelemetryMaxFileBytes, func(r *telemetry.Recorder) {
		r.RecordRoundLifecycle("s2", 1, &telemetry.RoundLifecyclePayload{Phase: telemetry.PhaseStart, SnapshotMs: 100, ContextCompileMs: 50})
		r.RecordRoundLifecycle("s2", 2, &telemetry.RoundLifecyclePayload{Phase: telemetry.PhaseReply, SnapshotMs: 200, ContextCompileMs: 150})
		r.RecordRunnerInvocation("s2", 1, &telemetry.RunnerInvocationPayload{Role: "lens:correctness", Status: telemetry.RunnerStatusOK, DurationMs: 100, InputTokens: new(int64(10)), OutputTokens: new(int64(5))})
		r.RecordRunnerInvocation("s2", 1, &telemetry.RunnerInvocationPayload{Role: "lens:correctness", Status: telemetry.RunnerStatusTimeout, DurationMs: 500, InputTokens: new(int64(20)), OutputTokens: new(int64(0))})
	})
	evtInfo, err := os.Stat(filepath.Join(fx.RepoStateDir(), "stats", telemetry.EventsFileName))
	if err != nil {
		t.Fatalf("stat events.jsonl before rotation: %v", err)
	}
	recEvents(tMid, evtInfo.Size(), func(r *telemetry.Recorder) {
		r.RecordRunnerInvocation("s2", 1, &telemetry.RunnerInvocationPayload{Role: "lens:correctness", Status: telemetry.RunnerStatusEnvUnavailable, DurationMs: 200})
	})
	recEvents(tMid, config.DefaultTelemetryMaxFileBytes, func(r *telemetry.Recorder) {
		r.RecordRunnerInvocation("s2", 1, &telemetry.RunnerInvocationPayload{Role: "lens:correctness", Status: telemetry.RunnerStatusSchemaRetryOK, DurationMs: 400, InputTokens: new(int64(30)), OutputTokens: new(int64(15))})
		r.RecordRunnerInvocation("s2", 1, &telemetry.RunnerInvocationPayload{Role: "lens:correctness", Status: telemetry.RunnerStatusSkipped, DurationMs: 99999})
	})
	recEvents(tNew, config.DefaultTelemetryMaxFileBytes, func(r *telemetry.Recorder) {
		r.RecordSessionAborted("s_abort_only", 2, telemetry.SessionAbortedPayload{ExitCode: 1, ErrorClass: "all_lenses_failed"})
	})

	if _, err := os.Stat(filepath.Join(fx.RepoStateDir(), "stats", telemetry.EventsFileName+telemetry.BackupSuffix)); err != nil {
		t.Fatalf("expected rotated events.jsonl.1 backup: %v", err)
	}

	// Append corrupt trailing lines to both active files.
	for _, name := range []string{telemetry.EventsFileName, telemetry.OutcomesFileName} {
		p := filepath.Join(fx.RepoStateDir(), "stats", name)
		f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		_, _ = f.WriteString("{corrupt trailing json\n")
		_ = f.Close()
	}

	// Create two active precedents: one with hits, one zero-hit zombie.
	fx.WritePrecedent(memory.Precedent{
		ID: "active-hit", Kind: protocol.PrecedentKindExemption, Scope: []string{"internal/**"}, Source: "test", CreatedAt: "2026-12-22", Body: "rule body",
	})
	fx.WritePrecedent(memory.Precedent{
		ID: "zombie-rule", Kind: protocol.PrecedentKindRule, Scope: []string{"internal/**"}, Source: "test", CreatedAt: "2026-12-22", Body: "unused body",
	})

	// Run cr stats --json (unfiltered).
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"stats", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
		Now:     func() time.Time { return now },
	})
	if code != protocol.ExitApproved {
		t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderr.String())
	}

	// Verify raw JSON emits null for verification precision_at_blocking.
	var rawEnv struct {
		Lenses []struct {
			Lens                string   `json:"lens"`
			PrecisionAtBlocking *float64 `json:"precision_at_blocking"`
		} `json:"lenses"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &rawEnv); err != nil {
		t.Fatalf("unmarshal rawEnv: %v\n%s", err, stdout.String())
	}
	for _, l := range rawEnv.Lenses {
		if l.Lens == "verification" && l.PrecisionAtBlocking != nil {
			t.Errorf("verification precision_at_blocking = %v, want null", *l.PrecisionAtBlocking)
		}
		if l.Lens == "correctness" {
			if l.PrecisionAtBlocking == nil || math.Abs(*l.PrecisionAtBlocking-0.5) > 1e-9 {
				t.Errorf("correctness precision_at_blocking = %v, want 0.5", l.PrecisionAtBlocking)
			}
		}
	}

	var env protocol.StatsEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal StatsEnvelope: %v", err)
	}
	if len(env.Warnings) != 1 || env.Warnings[0].Code != protocol.WarningCorruptTelemetryLines {
		t.Fatalf("expected 1 corrupt_telemetry_lines warning, got %+v", env.Warnings)
	}
	// s1 (approved), s2 (deduped -> approved), s3 (aborted), s_abort_only (aborted)
	if env.Sessions.Total != 4 || env.Sessions.Approved != 2 || env.Sessions.Escalated != 0 || env.Sessions.Aborted != 2 {
		t.Fatalf("unexpected sessions summary: %+v", env.Sessions)
	}
	if len(env.Latency.ByRole) != 1 {
		t.Fatalf("expected 1 role latency row, got %+v", env.Latency.ByRole)
	}
	rl := env.Latency.ByRole[0]
	// 4 executed runs (100, 200, 400, 500), 1 skipped (99999 excluded!)
	if rl.Runs != 4 || rl.Skipped != 1 || rl.P50Ms != 200 || rl.P95Ms != 500 {
		t.Fatalf("unexpected role latency: %+v", rl)
	}
	if rl.TimeoutRate != 0.25 || rl.EnvUnavailableRate != 0.25 || rl.SchemaRetryRate != 0.25 {
		t.Fatalf("unexpected rates: %+v", rl)
	}
	if rl.InputTokens != 60 || rl.OutputTokens != 20 {
		t.Fatalf("unexpected tokens: %+v", rl)
	}

	if len(env.Precedents) != 2 {
		t.Fatalf("expected 2 precedents, got %+v", env.Precedents)
	}
	if env.Precedents[0].ID != "active-hit" || env.Precedents[0].Hits != 4 || env.Precedents[0].ZeroHit {
		t.Errorf("unexpected active-hit precedent: %+v", env.Precedents[0])
	}
	if env.Precedents[1].ID != "zombie-rule" || env.Precedents[1].Hits != 0 || !env.Precedents[1].ZeroHit || env.Precedents[1].Kind != protocol.PrecedentKindRule {
		t.Errorf("unexpected zombie-rule precedent: %+v", env.Precedents[1])
	}

	// Verify text report renders all 4 sections, N/A, and [zero-hit].
	stdout.Reset()
	code = Execute(t.Context(), []string{"stats"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
		Now:     func() time.Time { return now },
	})
	if code != protocol.ExitApproved {
		t.Fatalf("stats text exit code = %d, want 0", code)
	}
	text := stdout.String()
	for _, needle := range []string{
		"Session & Convergence",
		"Latency & Tokens",
		"Per-Lens Signal-to-Noise",
		"Precedent Health",
		"N/A",
		"[zero-hit]",
		protocol.WarningCorruptTelemetryLines,
	} {
		if !strings.Contains(text, needle) {
			t.Errorf("stats text missing %q:\n%s", needle, text)
		}
	}

	// Filter --since 7d excludes s1 (10d old).
	stdout.Reset()
	code = Execute(t.Context(), []string{"stats", "--since", "7d", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
		Now:     func() time.Time { return now },
	})
	if code != protocol.ExitApproved {
		t.Fatalf("stats --since 7d exit code = %d", code)
	}
	var sinceEnv protocol.StatsEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &sinceEnv); err != nil {
		t.Fatalf("unmarshal sinceEnv: %v", err)
	}
	if sinceEnv.Sessions.Total != 3 {
		t.Errorf("--since 7d sessions.total = %d, want 3", sinceEnv.Sessions.Total)
	}

	// Filter --since YYYY-MM-DD.
	stdout.Reset()
	code = Execute(t.Context(), []string{"stats", "--since", "2026-12-22", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
		Now:     func() time.Time { return now },
	})
	if code != protocol.ExitApproved {
		t.Fatalf("stats --since 2026-12-22 exit code = %d", code)
	}
	var dateEnv protocol.StatsEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &dateEnv); err != nil {
		t.Fatalf("unmarshal dateEnv: %v", err)
	}
	if dateEnv.Sessions.Total != 2 {
		t.Errorf("--since 2026-12-22 sessions.total = %d, want 2", dateEnv.Sessions.Total)
	}

	// Filter --lens correctness hides verification and spec.
	stdout.Reset()
	code = Execute(t.Context(), []string{"stats", "--lens", "correctness", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
		Now:     func() time.Time { return now },
	})
	if code != protocol.ExitApproved {
		t.Fatalf("stats --lens correctness exit code = %d", code)
	}
	var lensEnv protocol.StatsEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &lensEnv); err != nil {
		t.Fatalf("unmarshal lensEnv: %v", err)
	}
	if len(lensEnv.Lenses) != 1 || lensEnv.Lenses[0].Lens != "correctness" {
		t.Errorf("--lens correctness lenses = %+v, want only correctness", lensEnv.Lenses)
	}

	// Filter --last 1 keeps only the latest session.
	stdout.Reset()
	code = Execute(t.Context(), []string{"stats", "--last", "1", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
		Now:     func() time.Time { return now },
	})
	if code != protocol.ExitApproved {
		t.Fatalf("stats --last 1 exit code = %d", code)
	}
	var lastEnv protocol.StatsEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &lastEnv); err != nil {
		t.Fatalf("unmarshal lastEnv: %v", err)
	}
	if lastEnv.Sessions.Total != 1 {
		t.Errorf("--last 1 sessions.total = %d, want 1", lastEnv.Sessions.Total)
	}
}

func TestStatsInvalidFlagsAndConcurrentWrites(t *testing.T) {
	fx := testutil.NewRepoFixture(t)

	for _, args := range [][]string{
		{"stats", "--since", "bogus"},
		{"stats", "--last", "-1"},
		{"stats", "extra-arg"},
	} {
		var stdout, stderr bytes.Buffer
		code := Execute(t.Context(), args, nil, &stdout, &stderr, Dependencies{
			WorkDir: fx.RepoDir,
			HomeDir: fx.HomeDir,
			CRHome:  fx.CRHome,
		})
		if code != protocol.ExitRuntimeError {
			t.Errorf("args %v exit code = %d, want %d", args, code, protocol.ExitRuntimeError)
		}
	}

	var warn bytes.Buffer
	rec := telemetry.NewRecorder(fx.OpenRepoRoot(), config.TelemetryConfig{
		Enabled:      true,
		MaxFileBytes: config.DefaultTelemetryMaxFileBytes,
	}, false, &warn, time.Now)

	const workers = 8
	const perWorker = 10
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range perWorker {
				rec.RecordGuardrail(fmt.Sprintf("s_%d", id), i+1, telemetry.GuardrailPayload{
					Guardrail: telemetry.GuardrailDeltaScopeLockFiltered,
					Count:     1,
				})
			}
		}(w)
	}
	wg.Wait()

	if warn.Len() != 0 {
		t.Fatalf("unexpected concurrent warning: %s", warn.String())
	}
	data, err := os.ReadFile(filepath.Join(fx.RepoStateDir(), "stats", telemetry.EventsFileName))
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != workers*perWorker {
		t.Fatalf("expected %d intact lines, got %d", workers*perWorker, len(lines))
	}
	for i, line := range lines {
		var evt telemetry.Event
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			t.Fatalf("line %d corrupted: %v\n%s", i, err, line)
		}
	}
}

func TestStatsSessionProfileMode(t *testing.T) {
	fx := testutil.NewRepoFixture(t)
	rr := fx.OpenRepoRoot()
	defer func() { _ = rr.Close() }()
	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	rec := telemetry.NewRecorder(rr, config.TelemetryConfig{Enabled: true, MaxFileBytes: 1 << 20}, false, nil, func() time.Time { return base })
	i64 := func(v int64) *int64 { return &v }
	f64 := func(v float64) *float64 { return &v }
	boolPtr := func(v bool) *bool { return &v }
	const sid = "sess_prof_01"
	rec.RecordRunnerInvocation(sid, 1, &telemetry.RunnerInvocationPayload{
		Role:                "correctness",
		Runner:              "claude",
		Model:               "deepseek-v4.1-flash-1214",
		Status:              telemetry.RunnerStatusOK,
		DurationMs:          200,
		OutputBytes:         80,
		InputTokens:         i64(1000),
		UncachedInputTokens: i64(300),
		CacheWriteTokens:    i64(100),
		CachedTokens:        i64(600),
		OutputTokens:        i64(160),
		CostUSD:             f64(0.5),
		CostAccuracy:        protocol.CostAccuracyExact,
		CtxpackComplete:     boolPtr(true),
	})
	rec.RecordRunnerInvocation(sid, 2, &telemetry.RunnerInvocationPayload{
		Role:                "standards",
		Runner:              "claude",
		Model:               "deepseek-v4.1-flash-1214",
		Status:              telemetry.RunnerStatusOK,
		DurationMs:          80,
		OutputBytes:         20,
		InputTokens:         i64(100),
		UncachedInputTokens: i64(100),
		OutputTokens:        i64(20),
		CostUSD:             f64(0.1),
		CostAccuracy:        protocol.CostAccuracyExact,
		CtxpackComplete:     boolPtr(false),
	})
	rec.RecordOutcome(&telemetry.Outcome{
		SessionID:     sid,
		FinalStatus:   protocol.SessionStatusApproved,
		TotalRounds:   2,
		EndedAt:       base.Add(time.Minute).Format(time.RFC3339Nano),
		Findings:      []telemetry.FindingOutcome{},
		PrecedentHits: map[string]int{},
	})

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"stats", "--session", sid, "--top", "1", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir, HomeDir: fx.HomeDir, CRHome: fx.CRHome,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("stats --session json exit = %d stderr=%s", code, stderr.String())
	}
	var env protocol.StatsEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decode stats json: %v\n%s", err, stdout.String())
	}
	if env.Window.Session != sid || env.Window.Top != 1 {
		t.Fatalf("window = %+v, want session/top", env.Window)
	}
	if env.Session == nil || env.Session.SessionID != sid || env.Session.ExecutedCalls != 2 {
		t.Fatalf("session diagnostics = %+v", env.Session)
	}
	b := env.Session.Billing
	if b.UncachedInput.Tokens != 400 || b.CacheWrite.Tokens != 100 || b.CachedInput.Tokens != 600 || b.Output.Tokens != 180 {
		t.Fatalf("billing buckets = %+v", b)
	}
	if b.VisibleOutputBytes != 100 || b.EstimatedVisibleTokens != 25 || b.EstimatedThinkingTokens != 155 || b.EstimatedThinkingRatio == 0 {
		t.Fatalf("output/thinking metrics = %+v", b)
	}
	if len(env.Session.CtxpackGroups) != 2 || len(env.Session.TopCalls) != 1 || env.Session.TopCalls[0].Role != "correctness" {
		t.Fatalf("groups=%+v top=%+v", env.Session.CtxpackGroups, env.Session.TopCalls)
	}

	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"stats", "--session", sid, "--top", "2"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir, HomeDir: fx.HomeDir, CRHome: fx.CRHome,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("stats --session text exit = %d stderr=%s", code, stderr.String())
	}
	text := stdout.String()
	for _, needle := range []string{
		"Session Profile",
		"Billing:",
		"uncached_input=",
		"cache_write=",
		"cached_input=",
		"Output vs visible:",
		"est_thinking_ratio=",
		"Ctxpack complete groups:",
		"Top 2 expensive calls:",
		"correctness",
		"standards",
	} {
		if !strings.Contains(text, needle) {
			t.Errorf("session text missing %q:\n%s", needle, text)
		}
	}

	for _, args := range [][]string{
		{"stats", "--session", sid, "--last", "1"},
		{"stats", "--session", sid, "--top", "-1"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := Execute(t.Context(), args, nil, &stdout, &stderr, Dependencies{
			WorkDir: fx.RepoDir, HomeDir: fx.HomeDir, CRHome: fx.CRHome,
		}); code != protocol.ExitRuntimeError {
			t.Errorf("args %v exit = %d, want runtime error", args, code)
		}
	}
}
