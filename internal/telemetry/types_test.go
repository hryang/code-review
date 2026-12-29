package telemetry

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestOptionalProfilingTelemetryFieldsWhitelistAndOmission(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	rec := NewRecorder(f.OpenRepoRoot(), config.TelemetryConfig{Enabled: true, MaxFileBytes: 1 << 20}, false, nil, nil)

	// Unset optional fields must be omitted from JSON.
	unsetData, err := json.Marshal(Event{
		SchemaVersion: protocol.SchemaVersion,
		SessionID:     "s1",
		EventType:     EventTypeRunnerInvocation,
		RunnerInvocation: &RunnerInvocationPayload{
			Role: "correctness",
		},
	})
	if err != nil {
		t.Fatalf("marshal unset event: %v", err)
	}
	for _, key := range []string{
		"prompt_global_header_bytes", "prompt_authority_bytes", "prompt_payload_bytes", "prompt_ledger_bytes",
		"prompt_shared_evidence_bytes", "prompt_verification_packets_bytes",
		"lead_raw_candidates", "lead_valid_candidates", "lead_clusters", "lead_merged_findings", "lead_advisory_dropped", "lead_tier_reason",
	} {
		if strings.Contains(string(unsetData), `"`+key+`"`) {
			t.Errorf("unset optional field %q must be omitted: %s", key, string(unsetData))
		}
	}

	intPtr := func(v int) *int { return &v }
	floatPtr := func(v float64) *float64 { return &v }
	rec.RecordRunnerInvocation("s1", 1, &RunnerInvocationPayload{
		Role:                           "lead_reviewer",
		PromptGlobalHeaderBytes:        intPtr(11),
		PromptAuthorityBytes:           intPtr(22),
		PromptPayloadBytes:             intPtr(33),
		PromptLedgerBytes:              intPtr(44),
		PromptSharedEvidenceBytes:      intPtr(55),
		PromptVerificationPacketsBytes: intPtr(66),
		LeadRawCandidates:              intPtr(5),
		LeadValidCandidates:            intPtr(4),
		LeadClusters:                   intPtr(3),
		LeadMergedFindings:             intPtr(2),
		LeadAdvisoryDropped:            intPtr(1),
		LeadTierReason:                 "bad tier reason with spaces",
	})
	rec.RecordOutcome(&Outcome{
		SessionID:             "s1",
		FinalStatus:           protocol.SessionStatusApproved,
		NearDuplicatePairs:    intPtr(2),
		NearDuplicateRate:     floatPtr(0.5),
		ArchCrossBoundaryRate: floatPtr(0.25),
		LateBlockingFindings:  intPtr(1),
	})
	rec.RecordOutcome(&Outcome{
		SessionID:             "s2",
		FinalStatus:           protocol.SessionStatusApproved,
		NearDuplicateRate:     floatPtr(math.NaN()),
		ArchCrossBoundaryRate: floatPtr(math.Inf(1)),
		NearDuplicatePairs:    intPtr(-1),
		LateBlockingFindings:  intPtr(-2),
	})

	eventsRaw, err := readFileForTest(f, "stats/"+EventsFileName)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if !strings.Contains(string(eventsRaw), `"prompt_global_header_bytes":11`) ||
		!strings.Contains(string(eventsRaw), `"prompt_shared_evidence_bytes":55`) ||
		!strings.Contains(string(eventsRaw), `"prompt_verification_packets_bytes":66`) ||
		!strings.Contains(string(eventsRaw), `"lead_tier_reason":"redacted"`) {
		t.Fatalf("expected optional event fields with sanitized tier reason, got:\n%s", string(eventsRaw))
	}
	outcomesRaw, err := readFileForTest(f, "stats/"+OutcomesFileName)
	if err != nil {
		t.Fatalf("read outcomes: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(outcomesRaw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("outcomes lines = %d, want 2", len(lines))
	}
	if !strings.Contains(lines[0], `"near_duplicate_pairs":2`) || !strings.Contains(lines[0], `"arch_cross_boundary_rate":0.25`) {
		t.Fatalf("missing optional outcome fields: %s", lines[0])
	}
	var second Outcome
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("unmarshal second outcome: %v", err)
	}
	if second.NearDuplicateRate != nil || second.ArchCrossBoundaryRate != nil || second.NearDuplicatePairs != nil || second.LateBlockingFindings != nil {
		t.Fatalf("non-finite/negative optional metrics must be sanitized to nil: %+v", second)
	}
}

func readFileForTest(f *testutil.RepoFixture, rel string) ([]byte, error) {
	return f.OpenRepoRoot().ReadFile(rel)
}
