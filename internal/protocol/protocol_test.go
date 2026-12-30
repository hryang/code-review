package protocol

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestExitCodes(t *testing.T) {
	if ExitApproved != 0 {
		t.Fatalf("ExitApproved = %d, want 0", ExitApproved)
	}
	if ExitChangesRequested != 10 {
		t.Fatalf("ExitChangesRequested = %d, want 10", ExitChangesRequested)
	}
	if ExitEscalated != 20 {
		t.Fatalf("ExitEscalated = %d, want 20", ExitEscalated)
	}
	if ExitRuntimeError != 1 {
		t.Fatalf("ExitRuntimeError = %d, want 1", ExitRuntimeError)
	}
}

func TestLensSkipReasonEnum(t *testing.T) {
	valid := []string{
		SkipReasonDisabled,
		SkipReasonPathFilter,
		SkipReasonNoCodeChanges,
		SkipReasonNoArchitecturalSignals,
		SkipReasonNoDocumentedStandards,
		SkipReasonNoExecVerify,
		SkipReasonNoVerificationExecutor,
	}
	for _, reason := range valid {
		if !ValidLensSkipReason(reason) {
			t.Errorf("ValidLensSkipReason(%q) = false, want true", reason)
		}
	}
	if ValidLensSkipReason("unknown_skip") || ValidLensSkipReason("") {
		t.Errorf("unexpectedly accepted invalid lens skip reason")
	}
}

func TestEnumValidation(t *testing.T) {
	validSessionStatuses := []SessionStatus{
		SessionStatusActive,
		SessionStatusApproved,
		SessionStatusEscalated,
		SessionStatusAborted,
	}
	for _, s := range validSessionStatuses {
		if !s.Valid() {
			t.Errorf("SessionStatus %q reported invalid", s)
		}
	}
	if SessionStatus("UNKNOWN").Valid() {
		t.Errorf("unexpectedly accepted invalid SessionStatus")
	}

	if !SeverityBlocking.Valid() || !SeverityAdvisory.Valid() || FindingSeverity("high").Valid() {
		t.Errorf("FindingSeverity validation mismatch")
	}

	allFindingStatuses := []FindingStatus{
		FindingStatusOpen,
		FindingStatusPartial,
		FindingStatusFixed,
		FindingStatusRebuttalAccepted,
		FindingStatusEscalated,
		FindingStatusOverruled,
		FindingStatusExempted,
	}
	if len(allFindingStatuses) != 7 {
		t.Fatalf("expected 7 finding states, got %d", len(allFindingStatuses))
	}
	for _, st := range allFindingStatuses {
		if !st.Valid() {
			t.Errorf("FindingStatus %q reported invalid", st)
		}
	}
	if FindingStatus("unknown").Valid() {
		t.Errorf("unexpectedly accepted invalid FindingStatus")
	}

	closed := map[FindingStatus]bool{
		FindingStatusOpen:             false,
		FindingStatusPartial:          false,
		FindingStatusFixed:            true,
		FindingStatusRebuttalAccepted: true,
		FindingStatusEscalated:        false,
		FindingStatusOverruled:        true,
		FindingStatusExempted:         true,
	}
	for st, want := range closed {
		if got := st.IsClosed(); got != want {
			t.Errorf("FindingStatus(%q).IsClosed() = %v, want %v", st, got, want)
		}
	}

	for _, a := range []ReplyAction{ReplyActionFix, ReplyActionRebut, ReplyActionEscalate} {
		if !a.Valid() {
			t.Errorf("ReplyAction %q invalid", a)
		}
	}
	for _, a := range []ResolveAction{ResolveActionUphold, ResolveActionOverrule, ResolveActionExempt} {
		if !a.Valid() {
			t.Errorf("ResolveAction %q invalid", a)
		}
	}
	for _, k := range []PrecedentKind{PrecedentKindRule, PrecedentKindExemption} {
		if !k.Valid() {
			t.Errorf("PrecedentKind %q invalid", k)
		}
	}
	for _, h := range []EnforcementHint{EnforcementMechanicalCheck, EnforcementJudgmentRule, EnforcementADRDecision} {
		if !h.Valid() {
			t.Errorf("EnforcementHint %q invalid", h)
		}
	}
	if EnforcementHint("unknown").Valid() {
		t.Errorf("unexpectedly accepted invalid EnforcementHint")
	}

	for _, vl := range []VerificationLevel{VerificationLevelNone, VerificationLevelExistingChecks, VerificationLevelNewRegressionTest} {
		if !vl.Valid() {
			t.Errorf("VerificationLevel %q invalid", vl)
		}
	}
	if VerificationLevel("command").Valid() {
		t.Errorf("unexpectedly accepted removed VerificationLevel \"command\"")
	}
	normCases := []struct {
		inLevel VerificationLevel
		inReq   bool
		wantLvl VerificationLevel
		wantReq bool
	}{
		{"", false, VerificationLevelNone, false},
		{"", true, VerificationLevelExistingChecks, true},
		{"invalid", true, VerificationLevelExistingChecks, true},
		{VerificationLevelNone, true, VerificationLevelNone, false},
		{VerificationLevelExistingChecks, false, VerificationLevelExistingChecks, true},
		{VerificationLevelNewRegressionTest, false, VerificationLevelNewRegressionTest, true},
	}
	for _, tc := range normCases {
		gotLvl, gotReq := NormalizeVerification(tc.inLevel, tc.inReq)
		if gotLvl != tc.wantLvl || gotReq != tc.wantReq {
			t.Errorf("NormalizeVerification(%q, %t) = (%q, %t), want (%q, %t)", tc.inLevel, tc.inReq, gotLvl, gotReq, tc.wantLvl, tc.wantReq)
		}
	}
	if WarningUnpromotedPrecedents != "unpromoted_precedents" {
		t.Errorf("WarningUnpromotedPrecedents = %q", WarningUnpromotedPrecedents)
	}
	for _, s := range []LensResolvedSource{LensResolvedRepo, LensResolvedExternal, LensResolvedVendored, LensResolvedNativeCmd} {
		if !s.Valid() {
			t.Errorf("LensResolvedSource %q invalid", s)
		}
	}
	for _, m := range []SandboxMode{SandboxRepoReadOnly, SandboxEphemeralWorktreeExec} {
		if !m.Valid() {
			t.Errorf("SandboxMode %q invalid", m)
		}
	}
}

func TestSessionEnvelopeRoundTrip(t *testing.T) {
	note := "verified race fix"
	env := SessionEnvelope{
		SchemaVersion:    SchemaVersion,
		SessionID:        "sess_20261222_01",
		SessionStatus:    SessionStatusActive,
		ExitCode:         ExitChangesRequested,
		Round:            1,
		BaseRef:          "origin/main",
		TreeSHA:          "0123456789abcdef0123456789abcdef01234567",
		EmptyDiff:        false,
		ResolvedSpecPath: "docs/specs/01-review-session-and-cli/spec.md",
		Counts: Counts{
			BlockingOpen:      1,
			BlockingFixed:     0,
			BlockingEscalated: 0,
			AdvisoryTotal:     1,
		},
		EscalationReason: nil,
		Findings: []Finding{
			{
				ID:                   "F-001",
				Severity:             SeverityBlocking,
				Status:               FindingStatusOpen,
				Lenses:               []string{"correctness", "verification"},
				File:                 "pkg/store/cache.go",
				StartLine:            42,
				EndLine:              58,
				Title:                "Concurrent map write without lock",
				Summary:              "Write path mutates shared map directly.",
				Evidence:             "go test -race ./pkg/store reports DATA RACE",
				RuleOrSpecRef:        "CODING_STANDARDS.md#3",
				RequiresVerification: true,
				RebuttalRejectCount:  0,
				StalledFixCount:      0,
				HumanGuidance:        nil,
				LastReviewerNote:     &note,
			},
		},
		SuppressedByPrecedent: []SuppressedFinding{
			{PrecedentID: "hot-path-manual-sql", Lens: "standards", Reason: "scoped exemption"},
		},
		CandidatePrecedents: []CandidatePrecedent{
			{ID: "cand_001", Kind: PrecedentKindExemption, Scope: []string{"src/hot-path/**"}, Source: "rebuttal"},
		},
		LensRuns: []LensRunSummary{
			{Lens: "spec", Status: "ok", ResolvedSource: LensResolvedVendored, DurationMs: 18200},
		},
		Warnings: []Warning{
			{Code: WarningSpecSourceNotFound, Message: "missing spec", Lens: "spec"},
		},
		NextActionHint: "fix F-001 and invoke cr reply",
	}

	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal SessionEnvelope: %v", err)
	}

	// Ensure nullable fields serialize explicitly as null.
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatalf("unmarshal generic map: %v", err)
	}
	if val, ok := generic["escalation_reason"]; !ok || val != nil {
		t.Errorf("expected escalation_reason: null, got present=%v val=%v", ok, val)
	}

	var decoded SessionEnvelope
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal SessionEnvelope: %v", err)
	}
	if !reflect.DeepEqual(decoded, env) {
		t.Fatalf("SessionEnvelope round-trip mismatch:\ngot:  %+v\nwant: %+v", decoded, env)
	}
}

func TestOtherWireEnvelopesRoundTrip(t *testing.T) {
	reply := ReplyPayload{
		Responses: []FindingResponse{
			{
				FindingID: "F-001",
				Action:    ReplyActionFix,
				Summary:   "guarded map with sync.RWMutex",
				Verification: &VerificationEvidence{
					Command:       "go test -race ./pkg/store",
					OutputSummary: "PASS ok pkg/store 0.41s",
				},
				EvidenceRefs: []string{"CODING_STANDARDS.md#3"},
			},
		},
	}
	assertRoundTrip(t, reply)

	lensList := LensListEnvelope{
		SchemaVersion: SchemaVersion,
		Lenses: []LensListItem{
			{
				ID:             "spec",
				Enabled:        true,
				Always:         true,
				Paths:          []string{},
				ResolvedSource: LensResolvedVendored,
				OriginPath:     "embedded://spec",
				Runner:         "agy",
				SandboxMode:    SandboxRepoReadOnly,
				AxisFocus:      "spec",
				CompatibilityWarnings: []CompatibilityWarning{
					{Code: "axis_hint", Message: "multi-axis skill detected"},
				},
			},
		},
	}
	assertRoundTrip(t, lensList)

	stats := StatsEnvelope{
		SchemaVersion: SchemaVersion,
		Window:        StatsWindow{Since: "7d", Lens: "spec", Last: 10},
		Warnings:      []Warning{{Code: WarningCorruptTelemetryLines, Message: "skipped 1 line"}},
		Sessions:      StatsSessions{Total: 4, Approved: 3, Escalated: 1, AvgRounds: 2.5, P95Rounds: 5},
		Latency: StatsLatency{
			SnapshotP50Ms:       45,
			ContextCompileP50Ms: 12,
			ByRole: []RoleLatency{
				{Role: "lead_reviewer", Runs: 8, P50Ms: 1500, P95Ms: 2800, InputTokens: 12000, OutputTokens: 1800},
			},
		},
		Lenses: []LensStats{
			{Lens: "correctness", BlockingTotal: 5, Fixed: 4, UpheldThenFixed: 1, PrecisionAtBlocking: 1.0},
		},
		Precedents: []PrecedentStats{
			{ID: "hot-path-sql", Kind: PrecedentKindExemption, Hits: 2, ZeroHit: false},
		},
	}
	assertRoundTrip(t, stats)

	lead1 := LeadRound1Output{
		NewFindings: []LeadNewFinding{
			{
				Lenses:               []string{"correctness"},
				Severity:             SeverityBlocking,
				File:                 "a.go",
				StartLine:            10,
				EndLine:              20,
				Title:                "nil check missing",
				Summary:              "pointer deref without guard",
				Evidence:             "a.go:12",
				RuleOrSpecRef:        "CODING_STANDARDS.md#3",
				RequiresVerification: true,
			},
		},
		SuppressedByPrecedent: []SuppressedFinding{},
	}
	assertRoundTrip(t, lead1)

	lead2 := LeadRound2Output{
		FindingUpdates: []LeadFindingUpdate{
			{
				FindingID:    "F-001",
				NextStatus:   FindingStatusRebuttalAccepted,
				ReviewerNote: "covered by ADR-0003",
				NominatePrecedent: &LeadPrecedentNomination{
					SuggestedID:    "hot-path-sql",
					Kind:           PrecedentKindExemption,
					SuggestedScope: []string{"src/hot-path/**"},
					Rationale:      "documented performance trade-off",
				},
			},
		},
		DeltaNewFindings: []LeadDeltaFinding{
			{
				Lenses:               []string{"lead_reviewer"},
				Severity:             SeverityBlocking,
				File:                 "b.go",
				StartLine:            1,
				EndLine:              5,
				Title:                "unchecked error",
				Summary:              "ignored close error",
				Evidence:             "b.go:3",
				RuleOrSpecRef:        "CODING_STANDARDS.md#3",
				RequiresVerification: true,
				IsDownstreamBreakage: true,
			},
		},
		SuppressedByPrecedent: []SuppressedFinding{},
	}
	assertRoundTrip(t, lead2)
}

func assertRoundTrip[T any](t *testing.T, value T) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %T: %v", value, err)
	}
	var got T
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal %T: %v", value, err)
	}
	if !reflect.DeepEqual(got, value) {
		t.Fatalf("%T round-trip mismatch:\ngot:  %+v\nwant: %+v", value, got, value)
	}
}
