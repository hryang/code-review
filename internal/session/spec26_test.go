package session

import (
	"fmt"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/snapshot"
)

func TestSpec26SessionAdvisoryRerankRound1AndReply(t *testing.T) {
	p2 := 2
	c := 0.5
	raw := make([]protocol.LeadNewFinding, 0, 17)
	for i := range 16 {
		raw = append(raw, protocol.LeadNewFinding{
			Severity: protocol.SeverityAdvisory, Lenses: []string{"standards"}, File: fmt.Sprintf("a_%02d.go", i), StartLine: 1, EndLine: 1, Title: "low",
			Summary: "low Fix: f", FailureScenario: "s", Verdict: protocol.VerdictPlausible, Impact: protocol.ImpactMaintainability,
			SourceClusterIDs: []string{"C-001"}, SourceHunters: []string{"primary-heavy:heavy-01"}, ClusterMaxPriority: &p2, ClusterMaxConfidence: &c,
		})
	}
	p1 := 1
	hc := 0.9
	raw = append(raw, protocol.LeadNewFinding{
		Severity: protocol.SeverityAdvisory, Lenses: []string{"security"}, File: "z_security.go", StartLine: 1, EndLine: 1, Title: "high",
		Summary: "high Fix: f", FailureScenario: "s", Verdict: protocol.VerdictPlausible, Impact: protocol.ImpactMaintainability,
		SourceClusterIDs: []string{"C-002"}, SourceHunters: []string{"primary-heavy:heavy-01", "plus-1:heavy-01"}, ClusterMaxPriority: &p1, ClusterMaxConfidence: &hc,
	})
	findings, _ := assignRound1Findings(raw, 1, 1)
	if len(findings) != 15 {
		t.Fatalf("round1 findings=%d want 15", len(findings))
	}
	if findings[0].File != "z_security.go" || findings[0].ID != "F-001" {
		t.Fatalf("round1 top advisory wrong: %+v", findings[0])
	}

	// Reply: existing 15 active advisories + 1 new higher-ranked delta -> global rerank, evict one existing, preserve IDs.
	state := &State{SessionID: "sess", Round: 2, NextFindingSeq: 17}
	state.Findings = append(state.Findings, protocol.Finding{
		ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, Lenses: []string{"correctness"}, File: "blocker.go", StartLine: 1, EndLine: 1, Title: "blocking",
	})
	for i := range 15 {
		state.Findings = append(state.Findings, protocol.Finding{
			ID: FormatFindingID(i + 2), Severity: protocol.SeverityAdvisory, Status: protocol.FindingStatusOpen, Lenses: []string{"standards"},
			File: fmt.Sprintf("a_%02d.go", i), StartLine: 1, EndLine: 1, Title: "low",
			SourceHunters: []string{"primary-heavy:heavy-01"}, ClusterMaxPriority: &p2, ClusterMaxConfidence: &c,
		})
	}
	// Closed advisory and lateBlocking advisory must not participate in eviction or cap.
	state.Findings = append(state.Findings,
		protocol.Finding{ID: FormatFindingID(17), Severity: protocol.SeverityAdvisory, Status: protocol.FindingStatusFixed, Lenses: []string{"standards"}, File: "a_closed.go", StartLine: 1, EndLine: 1, Title: "closed"},
		protocol.Finding{ID: FormatFindingID(18), Severity: protocol.SeverityAdvisory, Status: protocol.FindingStatusOpen, LateBlocking: true, Lenses: []string{"standards"}, File: "a_late.go", StartLine: 1, EndLine: 1, Title: "late"},
	)
	state.NextFindingSeq = 19

	prio := 1
	conf := 0.95
	delta := []protocol.LeadDeltaFinding{{
		Severity: protocol.SeverityAdvisory, Lenses: []string{"security", "correctness"}, File: "z_delta.go", StartLine: 2, EndLine: 2,
		Title: "new security advisory", Summary: "note", FailureScenario: "scenario", Evidence: "z_delta.go:2",
		Priority: &prio, Confidence: &conf, VerificationLevel: protocol.VerificationLevelNone,
	}}
	applyDeltaNewFindings(nil, state, snapshot.DiffResult{}, delta, false, nil, nil)

	active := make([]protocol.Finding, 0)
	for i := range state.Findings {
		if isActiveAdvisoryFinding(&state.Findings[i]) {
			active = append(active, state.Findings[i])
		}
	}
	if len(active) != 15 {
		t.Fatalf("active advisories=%d want 15", len(active))
	}
	if active[0].File != "z_delta.go" || active[0].ID != FormatFindingID(19) {
		t.Fatalf("new high priority delta not ranked first: %+v", active[0])
	}
	// One existing active advisory was evicted, new one got next ID; closed and lateBlocking remain.
	var foundClosed, foundLate, foundEvicted bool
	evictedID := FormatFindingID(16) // a_14.go is lexicographically last among low equal keys
	for i := range state.Findings {
		f := &state.Findings[i]
		if f.ID == "F-017" && f.Status == protocol.FindingStatusFixed {
			foundClosed = true
		}
		if f.ID == "F-018" && f.LateBlocking {
			foundLate = true
		}
		if f.ID == evictedID {
			foundEvicted = true
		}
	}
	if !foundClosed || !foundLate {
		t.Fatalf("closed/lateBlocking advisories must be preserved: closed=%v late=%v", foundClosed, foundLate)
	}
	if foundEvicted {
		t.Fatalf("evicted active advisory %s must be removed from state.Findings", evictedID)
	}
	// Remaining original active advisory IDs preserved.
	for i := range active {
		if active[i].File == "z_delta.go" {
			continue
		}
		if active[i].ID == "" {
			t.Fatalf("existing advisory lost ID: %+v", active[i])
		}
	}
}
