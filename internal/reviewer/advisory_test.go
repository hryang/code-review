package reviewer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSelectAdvisoryCandidatesPriorityOrder(t *testing.T) {
	candidates := []AdvisoryCandidate{
		{Lenses: []string{"correctness", "security"}, File: "z.go", StartLine: 99, EndLine: 100, Title: "Consensus"},
		{Lenses: []string{"correctness", "security"}, File: "z.go", StartLine: 1, EndLine: 1, Title: "Consensus second"},
		{Lenses: []string{"standards"}, File: "z.go", StartLine: 99, EndLine: 100, Title: "Rule ref", RuleOrSpecRef: "CODING_STANDARDS.md"},
		{Lenses: []string{"standards"}, File: "z.go", StartLine: 50, EndLine: 50, Title: "Evidence ref", Evidence: "pkg/a.go:50"},
	}
	for i := 1; i <= 10; i++ {
		candidates = append(candidates, AdvisoryCandidate{
			Lenses:    []string{"simplification"},
			File:      "a.go",
			StartLine: i,
			EndLine:   i,
			Title:     fmt.Sprintf("Low %d", i),
			Evidence:  "vague note",
		})
	}

	keep, dropped := SelectAdvisoryCandidates(candidates, AdvisorySessionCap)
	if dropped != 4 {
		t.Fatalf("dropped = %d, want 4", dropped)
	}
	if !keep[0] || !keep[1] || !keep[2] || !keep[3] {
		t.Fatalf("expected consensus and concrete-ref candidates retained, keep=%v", keep)
	}
	for i := range 6 {
		if !keep[4+i] {
			t.Errorf("expected low-priority candidate index %d retained by path/line order", i)
		}
	}
	for i := range 4 {
		if keep[10+i] {
			t.Errorf("expected low-priority candidate index %d dropped", 6+i)
		}
	}
}

func TestTrimLeadNewFindingsAdvisoriesKeepsBlockingAndRelativeOrder(t *testing.T) {
	findings := make([]protocol.LeadNewFinding, 0, 14)
	findings = append(findings, protocol.LeadNewFinding{
		Severity: protocol.SeverityBlocking,
		File:     "pkg/block.go",
		Title:    "Blocking finding",
	})
	for i := 1; i <= 12; i++ {
		findings = append(findings, protocol.LeadNewFinding{
			Severity:  protocol.SeverityAdvisory,
			Lenses:    []string{"simplification"},
			File:      "pkg/adv.go",
			StartLine: i,
			EndLine:   i,
			Title:     fmt.Sprintf("Advisory %c", rune('a'-1+i)),
		})
	}

	trimmed, dropped := TrimLeadNewFindingsAdvisories(findings, AdvisorySessionCap)
	if dropped != 2 {
		t.Fatalf("dropped = %d, want 2", dropped)
	}
	if len(trimmed) != 11 {
		t.Fatalf("len(trimmed) = %d, want 11", len(trimmed))
	}
	if trimmed[0].Severity != protocol.SeverityBlocking || trimmed[0].Title != "Blocking finding" {
		t.Fatalf("blocking finding must stay first and retained, got %+v", trimmed[0])
	}
	titles := make([]string, 0, len(trimmed)-1)
	for i := range len(trimmed) - 1 {
		titles = append(titles, trimmed[i+1].Title)
	}
	want := []string{"Advisory a", "Advisory b", "Advisory c", "Advisory d", "Advisory e", "Advisory f", "Advisory g", "Advisory h", "Advisory i", "Advisory j"}
	if !slices.Equal(titles, want) {
		t.Fatalf("retained advisory titles = %v, want %v", titles, want)
	}
}

func TestCountAdvisoryFindingsMatchesTrimAdvisoryPredicate(t *testing.T) {
	findings := []protocol.Finding{
		{ID: "F-001", Severity: protocol.SeverityBlocking},
		{ID: "F-002", Severity: protocol.SeverityAdvisory},
		{ID: "F-003", Severity: protocol.FindingSeverity("unknown")},
	}
	if got := CountAdvisoryFindings(findings); got != 2 {
		t.Fatalf("CountAdvisoryFindings = %d, want 2 (advisory + invalid treated as advisory)", got)
	}

	newFindings := []protocol.LeadNewFinding{
		{Severity: protocol.SeverityBlocking, Title: "Blocking"},
		{Severity: protocol.SeverityAdvisory, Title: "Advisory", File: "pkg/a.go", StartLine: 1, EndLine: 1},
		{Severity: protocol.FindingSeverity("unknown"), Title: "Invalid", File: "pkg/a.go", StartLine: 2, EndLine: 2},
	}
	trimmed, dropped := TrimLeadNewFindingsAdvisories(newFindings, 1)
	if dropped != 1 || len(trimmed) != 2 {
		t.Fatalf("TrimLeadNewFindingsAdvisories dropped=%d len=%d, want 1 and 2", dropped, len(trimmed))
	}
}

func TestBuildLeadRound2PromptExcludesAdvisoriesAndFinalCheckHintsOnly(t *testing.T) {
	findings := []protocol.Finding{
		{
			ID:        "F-001",
			Severity:  protocol.SeverityBlocking,
			Status:    protocol.FindingStatusOpen,
			File:      "pkg/a.go",
			StartLine: 10,
			EndLine:   12,
			Title:     "Open blocking",
			Summary:   "blocking summary",
			Evidence:  "pkg/a.go:10",
		},
		{
			ID:            "F-002",
			Severity:      protocol.SeverityAdvisory,
			Status:        protocol.FindingStatusOpen,
			File:          "pkg/a.go",
			StartLine:     20,
			EndLine:       22,
			Title:         "Advisory open title",
			Summary:       "ADV_SUMMARY_SENTINEL",
			Evidence:      "ADV_EVIDENCE_SENTINEL pkg/a.go:20",
			RuleOrSpecRef: "ADV_RULE_SENTINEL",
		},
		{
			ID:        "F-003",
			Severity:  protocol.SeverityAdvisory,
			Status:    protocol.FindingStatusFixed,
			File:      "pkg/b.go",
			StartLine: 3,
			EndLine:   3,
			Title:     "Advisory closed title",
			Summary:   "CLOSED_ADV_SUMMARY_SENTINEL",
			Evidence:  "CLOSED_ADV_EVIDENCE_SENTINEL",
		},
		{
			ID:        "F-004",
			Severity:  protocol.SeverityBlocking,
			Status:    protocol.FindingStatusFixed,
			File:      "pkg/c.go",
			StartLine: 1,
			EndLine:   1,
			Title:     "Closed blocking",
			Summary:   "closed blocking summary",
			Evidence:  "pkg/c.go:1",
		},
	}

	nonFinal := BuildLeadRound2Prompt(&protocol.ReplyRoundRequest{
		SessionID: "sess_advisory_r2",
		Round:     2,
		BaseRef:   "main",
		DeltaDiff: "diff --git a/pkg/a.go b/pkg/a.go\n+ok\n",
		Findings:  findings,
	}, nil, nil)
	assertRound2AdvisoryExclusion(t, nonFinal)
	if strings.Contains(nonFinal, "<advisory_dedupe_hints>") {
		t.Fatalf("non-final round 2 prompt must not emit advisory dedupe hints:\n%s", nonFinal)
	}
	for _, sentinel := range []string{"ADV_SUMMARY_SENTINEL", "ADV_EVIDENCE_SENTINEL", "ADV_RULE_SENTINEL", "CLOSED_ADV_SUMMARY_SENTINEL", "CLOSED_ADV_EVIDENCE_SENTINEL"} {
		if strings.Contains(nonFinal, sentinel) {
			t.Errorf("non-final round 2 prompt leaked advisory content %q", sentinel)
		}
	}

	finalCheck := BuildLeadRound2Prompt(&protocol.ReplyRoundRequest{
		SessionID:    "sess_advisory_final",
		Round:        3,
		BaseRef:      "main",
		DeltaDiff:    "diff --git a/pkg/a.go b/pkg/a.go\n+ok\n",
		Findings:     findings,
		IsFinalCheck: true,
	}, nil, nil)
	assertRound2AdvisoryExclusion(t, finalCheck)
	hintsStart := strings.Index(finalCheck, "<advisory_dedupe_hints>")
	hintsEnd := strings.Index(finalCheck, "</advisory_dedupe_hints>")
	if hintsStart < 0 || hintsEnd < hintsStart {
		t.Fatalf("final check prompt missing advisory dedupe hints block:\n%s", finalCheck)
	}
	hints := finalCheck[hintsStart:hintsEnd]
	for _, want := range []string{
		"- pkg/a.go:20 | Advisory open title",
		"- pkg/b.go:3 | Advisory closed title",
	} {
		if !strings.Contains(hints, want) {
			t.Errorf("final check advisory hints missing %q:\n%s", want, hints)
		}
	}
	for _, forbidden := range []string{
		"F-002", "F-003",
		"ADV_SUMMARY_SENTINEL", "ADV_EVIDENCE_SENTINEL", "ADV_RULE_SENTINEL",
		"CLOSED_ADV_SUMMARY_SENTINEL", "CLOSED_ADV_EVIDENCE_SENTINEL",
	} {
		if strings.Contains(finalCheck, forbidden) {
			t.Errorf("final check prompt leaked advisory detail %q", forbidden)
		}
	}
	if got, want := promptLedgerSpanBytes(t, finalCheck), promptLedgerBytesMust(t, finalCheck); got != want {
		t.Errorf("ledger span bytes = %d, want bytes = %d", got, want)
	}
}

func promptLedgerSpanBytes(t *testing.T, prompt string) int {
	t.Helper()
	start := strings.Index(prompt, "<findings_ledger>")
	closeIdx := strings.Index(prompt, "</findings_ledger>")
	if start < 0 || closeIdx < start {
		t.Fatalf("prompt missing findings ledger block")
	}
	return closeIdx + len("</findings_ledger>") - start
}

func promptLedgerBytesMust(t *testing.T, prompt string) int {
	t.Helper()
	got, ok := promptLedgerBytes(prompt)
	if !ok {
		t.Fatalf("promptLedgerBytes returned not found")
	}
	return got
}

func assertRound2AdvisoryExclusion(t *testing.T, prompt string) {
	t.Helper()
	ledgerStart := strings.Index(prompt, "<findings_ledger>")
	ledgerEnd := strings.Index(prompt, "</findings_ledger>")
	if ledgerStart < 0 || ledgerEnd < ledgerStart {
		t.Fatalf("prompt missing findings ledger:\n%s", prompt)
	}
	ledger := prompt[ledgerStart:ledgerEnd]
	if !strings.Contains(ledger, `"F-001"`) || !strings.Contains(ledger, "Open blocking") {
		t.Fatalf("ledger missing open blocking finding:\n%s", ledger)
	}
	for _, forbidden := range []string{`"F-002"`, `"F-003"`, `"severity": "advisory"`, "Advisory open title", "Advisory closed title"} {
		if strings.Contains(ledger, forbidden) {
			t.Errorf("ledger must exclude advisory entry/content %q:\n%s", forbidden, ledger)
		}
	}
	if strings.Contains(ledger, `"F-004"`) || strings.Contains(ledger, "Closed blocking") {
		t.Errorf("ledger must exclude closed blocking finding:\n%s", ledger)
	}

	anchorsStart := strings.Index(prompt, "<closed_findings_anchors>")
	anchorsEnd := strings.Index(prompt, "</closed_findings_anchors>")
	if anchorsStart < 0 || anchorsEnd < anchorsStart {
		t.Fatalf("prompt missing closed findings anchors:\n%s", prompt)
	}
	anchors := prompt[anchorsStart:anchorsEnd]
	if !strings.Contains(anchors, "F-004 [fixed] pkg/c.go:1 Closed blocking") {
		t.Fatalf("closed anchors missing closed blocking finding:\n%s", anchors)
	}
	for _, forbidden := range []string{"F-002", "F-003", "Advisory open title", "Advisory closed title"} {
		if strings.Contains(anchors, forbidden) {
			t.Errorf("closed anchors must exclude advisory entry/content %q:\n%s", forbidden, anchors)
		}
	}
}

func TestOrchestratorReplyRoundRecordsLedgerBytesAndFinalAdvisoryHints(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a.go", []byte("package pkg\n"))
	f.CommitAll("add pkg/a.go")

	cfg := config.Default()
	sr := testutil.NewScriptedRunner()
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
		},
	})
	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		Config:        &cfg,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
		CacheRoot:     filepath.Join(t.TempDir(), "cache"),
	})
	findings := []protocol.Finding{
		{ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, File: "pkg/a.go", StartLine: 1, EndLine: 1, Title: "Blocking", Summary: "blocking summary", Evidence: "pkg/a.go:1"},
		{ID: "F-002", Severity: protocol.SeverityAdvisory, Status: protocol.FindingStatusOpen, File: "pkg/a.go", StartLine: 2, EndLine: 2, Title: "Advice", Summary: "FINAL_ADV_SUMMARY_SENTINEL", Evidence: "FINAL_ADV_EVIDENCE_SENTINEL"},
	}
	diff := "diff --git a/pkg/a.go b/pkg/a.go\n--- a/pkg/a.go\n+++ b/pkg/a.go\n@@ -1 +1 @@\n-package pkg\n+package pkg\n"
	for _, tc := range []struct {
		round        int
		isFinalCheck bool
	}{
		{round: 2, isFinalCheck: false},
		{round: 3, isFinalCheck: true},
	} {
		if _, err := orch.ReplyRound(t.Context(), protocol.ReplyRoundRequest{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_advisory_ledger",
			Round:        tc.round,
			BaseRef:      "HEAD",
			TreeSHA:      "tree-advisory",
			NetDiff:      diff,
			DeltaDiff:    diff,
			Findings:     findings,
			IsFinalCheck: tc.isFinalCheck,
		}); err != nil {
			t.Fatalf("ReplyRound round %d failed: %v", tc.round, err)
		}
	}

	reqs := sr.RequestsForRole("lead_reviewer")
	if len(reqs) != 2 {
		t.Fatalf("lead_reviewer requests = %d, want 2", len(reqs))
	}
	expectedLedger := make(map[int]int, len(reqs))
	for i := range reqs {
		if reqs[i].JSONSchema != LeadRound2JSONSchema {
			t.Fatalf("request %d did not use LeadRound2JSONSchema", i)
		}
		expectedLedger[i+2] = promptLedgerSpanBytes(t, reqs[i].Prompt)
		if i+2 == 2 && strings.Contains(reqs[i].Prompt, "<advisory_dedupe_hints>") {
			t.Fatalf("round 2 non-final prompt must omit advisory dedupe hints")
		}
	}
	finalPrompt := reqs[1].Prompt
	if !strings.Contains(finalPrompt, "<advisory_dedupe_hints>") || !strings.Contains(finalPrompt, "pkg/a.go:2 | Advice") {
		t.Fatalf("final check prompt missing advisory dedupe hint:\n%s", finalPrompt)
	}
	if strings.Contains(finalPrompt, "FINAL_ADV_SUMMARY_SENTINEL") || strings.Contains(finalPrompt, "FINAL_ADV_EVIDENCE_SENTINEL") {
		t.Fatalf("final check prompt leaked advisory summary/evidence")
	}

	evData, err := os.ReadFile(filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName))
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	seenLedgerEvents := 0
	for line := range strings.SplitSeq(strings.TrimSpace(string(evData)), "\n") {
		var evt telemetry.Event
		if json.Unmarshal([]byte(line), &evt) != nil {
			continue
		}
		if evt.EventType != telemetry.EventTypeRunnerInvocation || evt.RunnerInvocation == nil ||
			evt.RunnerInvocation.Role != "lead_reviewer" {
			continue
		}
		want, ok := expectedLedger[evt.Round]
		if !ok {
			continue
		}
		seenLedgerEvents++
		if evt.RunnerInvocation.PromptLedgerBytes == nil {
			t.Fatalf("round %d lead event missing prompt_ledger_bytes: %+v", evt.Round, evt.RunnerInvocation)
		}
		if *evt.RunnerInvocation.PromptLedgerBytes != want {
			t.Errorf("round %d prompt_ledger_bytes = %d, want %d", evt.Round, *evt.RunnerInvocation.PromptLedgerBytes, want)
		}
	}
	if seenLedgerEvents != len(expectedLedger) {
		t.Fatalf("ledger telemetry events = %d, want %d", seenLedgerEvents, len(expectedLedger))
	}
}
