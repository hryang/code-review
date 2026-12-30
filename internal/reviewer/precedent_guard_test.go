package reviewer

import (
	"testing"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
)

func TestNormalizeLeadOutputsPruneAnchoredSuppressedFindingsOnly(t *testing.T) {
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
			{File: "cmd/tool/main.go", StartLine: 10, EndLine: 12, Lenses: []string{"standards"}, Severity: protocol.SeverityBlocking, Title: "path traversal"},
			{File: "cmd/tool/main.go", StartLine: 40, EndLine: 42, Lenses: []string{"standards"}, Severity: protocol.SeverityBlocking, Title: "unrelated standards issue"},
			{File: "cmd/tool/main.go", StartLine: 10, EndLine: 12, Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, Title: "separate bug"},
			{File: "cmd/tool/main.go", StartLine: 10, EndLine: 12, Lenses: []string{"standards", "correctness"}, Severity: protocol.SeverityBlocking, Title: "merged finding"},
		},
		SuppressedByPrecedent: []protocol.SuppressedFinding{
			{
				PrecedentID: "local-cli-trust-boundary",
				Lens:        "standards",
				Reason:      "operator-trusted CLI path",
				File:        "cmd/tool/main.go",
				StartLine:   10,
				EndLine:     12,
			},
		},
	}
	normalizeRound1Output(&out1, precedents)
	if len(out1.NewFindings) != 2 {
		t.Fatalf("Round1 normalized findings = %+v, want 2 retained findings (issue-atomic removal)", out1.NewFindings)
	}
	if out1.NewFindings[0].StartLine != 40 || out1.NewFindings[0].Lenses[0] != "standards" {
		t.Fatalf("unanchored/other-line standards finding should remain: %+v", out1.NewFindings[0])
	}
	if out1.NewFindings[1].Lenses[0] != "correctness" || out1.NewFindings[1].StartLine != 10 {
		t.Fatalf("non-suppressed correctness finding should be preserved: %+v", out1.NewFindings)
	}
	for i := range out1.NewFindings {
		if out1.NewFindings[i].Title == "merged finding" || out1.NewFindings[i].Title == "path traversal" {
			t.Fatalf("merged multi-lens finding matching exemption must be removed atomically: %+v", out1.NewFindings)
		}
	}

	out2 := protocol.LeadRound2Output{
		DeltaNewFindings: []protocol.LeadDeltaFinding{
			{File: "cmd/tool/main.go", StartLine: 10, EndLine: 12, Lenses: []string{"standards"}, Severity: protocol.SeverityBlocking, Title: "path traversal"},
			{File: "cmd/tool/main.go", StartLine: 40, EndLine: 42, Lenses: []string{"standards"}, Severity: protocol.SeverityBlocking, Title: "other"},
		},
		SuppressedByPrecedent: []protocol.SuppressedFinding{
			{
				PrecedentID: "local-cli-trust-boundary",
				Lens:        "standards",
				Reason:      "operator-trusted CLI path",
				File:        "cmd/tool/main.go",
				StartLine:   10,
				EndLine:     12,
			},
		},
	}
	normalizeRound2Output(&out2, precedents)
	if len(out2.DeltaNewFindings) != 1 || out2.DeltaNewFindings[0].StartLine != 40 {
		t.Fatalf("Round2 normalized delta findings = %+v, want only unrelated finding retained", out2.DeltaNewFindings)
	}
}

func TestNormalizeLeadOutputsSkipsAmbiguousUnanchoredSuppression(t *testing.T) {
	precedents := []memory.Precedent{{
		ID:    "local-cli-trust-boundary",
		Kind:  protocol.PrecedentKindExemption,
		Scope: []string{"cmd/**"},
	}}
	out := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{
			{File: "cmd/tool/main.go", StartLine: 10, Lenses: []string{"standards"}, Severity: protocol.SeverityBlocking, Title: "one"},
			{File: "cmd/other/main.go", StartLine: 20, Lenses: []string{"standards"}, Severity: protocol.SeverityBlocking, Title: "two"},
		},
		SuppressedByPrecedent: []protocol.SuppressedFinding{
			{PrecedentID: "local-cli-trust-boundary", Lens: "standards", Reason: "unanchored"},
		},
	}
	normalizeRound1Output(&out, precedents)
	if len(out.NewFindings) != 2 {
		t.Fatalf("ambiguous unanchored suppression must not prune unrelated findings: %+v", out.NewFindings)
	}
}

func TestMatchPrecedentsForReplyRoundIncludesDeltaDiffFiles(t *testing.T) {
	precedents := []memory.Precedent{{
		ID:    "ingest-exemption",
		Kind:  protocol.PrecedentKindExemption,
		Scope: []string{"internal/telemetry/ingest/**"},
	}}
	req := &protocol.ReplyRoundRequest{
		DeltaDiff: "diff --git a/internal/telemetry/ingest/flush.go b/internal/telemetry/ingest/flush.go\n+new\n",
	}
	matched := matchPrecedentsForReplyRound(precedents, req)
	if len(matched) != 1 || matched[0].ID != "ingest-exemption" {
		t.Fatalf("matchPrecedentsForReplyRound = %+v, want delta-diff path precedent", matched)
	}
}
