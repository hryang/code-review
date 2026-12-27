package eval

import (
	"testing"

	"github.com/hryang/code-review/internal/protocol"
)

func TestEvaluateLearnClosedLoopCountsAlreadyCaughtMustCatch(t *testing.T) {
	spec := &LearnCaseSpec{
		ClosedLoopMustCatch: []Anchor{{
			ID:        "api-direct-store-import",
			File:      "internal/api/invoices.go",
			StartLine: 3,
			EndLine:   7,
			Keywords:  []string{"store"},
			Severity:  protocol.SeverityBlocking,
		}},
	}
	env := func() *protocol.SessionEnvelope {
		return &protocol.SessionEnvelope{
			Findings: []protocol.Finding{{
				File:      "internal/api/invoices.go",
				StartLine: 4,
				EndLine:   4,
				Severity:  protocol.SeverityBlocking,
				Title:     "Direct store import bypasses service layer",
			}},
		}
	}

	var delta LearnDelta
	failures := evaluateLearnClosedLoop(&delta, spec, env(), env())
	if len(failures) != 0 {
		t.Fatalf("already-caught must_catch must pass closed-loop check, got failures: %v", failures)
	}
	if delta.ClosedLoopChecks != 1 || delta.ClosedLoopLiftHits != 1 {
		t.Fatalf("closed-loop counts = checks:%d hits:%d, want 1/1", delta.ClosedLoopChecks, delta.ClosedLoopLiftHits)
	}
}
