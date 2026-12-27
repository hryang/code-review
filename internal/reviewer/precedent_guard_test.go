package reviewer

import (
	"testing"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
)

func TestNormalizeLeadOutputsPruneExplicitlySuppressedFindings(t *testing.T) {
	precedents := []memory.Precedent{
		{
			ID:    "local-cli-trust-boundary",
			Kind:  protocol.PrecedentKindExemption,
			Scope: []string{"cmd/**"},
			Body:  "Local CLI flags in cmd/** are operator-trusted inputs.",
		},
	}

	out1 := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{
			{File: "cmd/tool/main.go", Lenses: []string{"standards"}, Severity: protocol.SeverityBlocking, Title: "path traversal"},
			{File: "cmd/tool/main.go", Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, Title: "separate bug"},
		},
		SuppressedByPrecedent: []protocol.SuppressedFinding{
			{PrecedentID: "local-cli-trust-boundary", Lens: "standards", Reason: "operator-trusted CLI path"},
		},
	}
	normalizeRound1Output(&out1, precedents)
	if len(out1.NewFindings) != 1 || out1.NewFindings[0].Lenses[0] != "correctness" {
		t.Fatalf("Round1 normalized findings = %+v, want only non-suppressed correctness finding", out1.NewFindings)
	}

	out2 := protocol.LeadRound2Output{
		DeltaNewFindings: []protocol.LeadDeltaFinding{
			{File: "cmd/tool/main.go", Lenses: []string{"standards"}, Severity: protocol.SeverityBlocking, Title: "path traversal"},
		},
		SuppressedByPrecedent: []protocol.SuppressedFinding{
			{PrecedentID: "local-cli-trust-boundary", Lens: "standards", Reason: "operator-trusted CLI path"},
		},
	}
	normalizeRound2Output(&out2, precedents)
	if len(out2.DeltaNewFindings) != 0 {
		t.Fatalf("Round2 normalized delta findings = %+v, want suppressed finding pruned", out2.DeltaNewFindings)
	}
}
