package session

import (
	"math"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
)

func TestBuildOutcomeLedgerQualityMetrics(t *testing.T) {
	state := &State{
		SessionID:     "sess_metrics",
		SessionStatus: protocol.SessionStatusApproved,
		Round:         2,
		Findings: []protocol.Finding{
			{ID: "F-001", Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, File: "pkg/a/a.go", StartLine: 10, EndLine: 10, OpenedRound: 1},
			{ID: "F-002", Lenses: []string{"architecture"}, Severity: protocol.SeverityBlocking, File: "pkg/a/a.go", StartLine: 30, EndLine: 30, Evidence: "docs/adr/0001-base.md and pkg/a/a.go:30", OpenedRound: 1},
			{ID: "F-003", Lenses: []string{"architecture"}, Severity: protocol.SeverityBlocking, File: "pkg/a/a.go", StartLine: 100, EndLine: 100, Evidence: "pkg/a/a.go:100", OpenedRound: 2},
			{ID: "F-004", Lenses: []string{"simplification"}, Severity: protocol.SeverityAdvisory, File: "pkg/a/a.go", StartLine: 45, EndLine: 45, OpenedRound: 1},
			{ID: "F-005", Lenses: []string{"correctness"}, Severity: protocol.SeverityAdvisory, File: "pkg/b/b.go", StartLine: 10, EndLine: 10, OpenedRound: 1},
			{ID: "F-006", Lenses: []string{"security"}, Severity: protocol.SeverityAdvisory, File: "pkg/c/c.go", StartLine: 10, EndLine: 10, Evidence: "pkg/c/c.go and pkg/d/d.go", OpenedRound: 1},
			{ID: "F-007", Lenses: []string{"architecture"}, Severity: protocol.SeverityAdvisory, File: "docs/specs/21/spec.md", StartLine: 10, EndLine: 10, Evidence: "docs/specs/21/spec.md and pkg/e/e.go", OpenedRound: 1},
		},
	}

	out := BuildOutcome(state, time.Now())
	if out == nil {
		t.Fatal("BuildOutcome returned nil")
	}
	if out.NearDuplicatePairs == nil || *out.NearDuplicatePairs != 2 {
		// Pairs: F-001/F-002 (line gap 20, cross-lens), F-002/F-004 (line gap 15, cross-lens).
		t.Errorf("near_duplicate_pairs = %v, want 2", out.NearDuplicatePairs)
	}
	wantRate := 2.0 / 7.0
	if out.NearDuplicateRate == nil || math.Abs(*out.NearDuplicateRate-wantRate) > 1e-9 {
		t.Errorf("near_duplicate_rate = %v, want %v", out.NearDuplicateRate, wantRate)
	}
	// Architecture findings: F-002 (doc+code -> cross), F-003 (single -> not), F-007 (doc+code -> cross) => 2/3.
	if out.ArchCrossBoundaryRate == nil || math.Abs(*out.ArchCrossBoundaryRate-2.0/3.0) > 1e-9 {
		t.Errorf("arch_cross_boundary_rate = %v, want 2/3", out.ArchCrossBoundaryRate)
	}
	if out.LateBlockingFindings == nil || *out.LateBlockingFindings != 1 {
		t.Errorf("late_blocking_findings = %v, want 1 (F-003)", out.LateBlockingFindings)
	}
}
