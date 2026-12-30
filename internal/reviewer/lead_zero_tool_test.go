package reviewer

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
	"unicode/utf8"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/protocol"
)

func TestLeadPrepassPopulatesBoundedR0AndRound1PromptOmitsNetDiff(t *testing.T) {
	smallLines := []string{
		"package a",
		"",
		"func AlphaBug() int {",
		"\tvalue := 1",
		"\treturn value",
		"}",
	}
	smallOld := strings.Join(smallLines, "\n") + "\n"
	smallNew := strings.Replace(smallOld, "value := 1", "value := 2", 1)
	var bigOld strings.Builder
	bigOld.WriteString("package a\n\nfunc Huge() int {\n")
	for i := range 400 {
		_, _ = fmt.Fprintf(&bigOld, "\t// filler line %d with enough padding to exceed six kibibytes quickly\n", i)
	}
	bigOld.WriteString("\treturn 0\n}\n")
	bigText := bigOld.String()
	bigNew := strings.Replace(bigText, "\treturn 0", "\treturn 1", 1)
	src := fstest.MapFS{
		"pkg/a/a.go":   {Data: []byte(smallNew)},
		"pkg/a/big.go": {Data: []byte(bigNew)},
	}
	netDiff := "diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n@@ -4,2 +4,2 @@\n-\tvalue := 1\n+\tvalue := 2\n \treturn value\n" +
		"diff --git a/pkg/a/big.go b/pkg/a/big.go\n--- a/pkg/a/big.go\n+++ b/pkg/a/big.go\n@@ -404,1 +404,1 @@\n-\treturn 0\n+\treturn 1\n"
	reports := []LensReport{{
		LensID: "correctness", Source: protocol.LensResolvedVendored,
		Report: "## Findings\n" +
			"- [blocking] pkg/a/a.go:4-5 | AlphaBug returns wrong value | Evidence: value set to 2 | Rule: - | Boundary: -\n" +
			"- [blocking] pkg/a/big.go:403-403 | Huge returns wrong value | Evidence: return changed to 1 | Rule: - | Boundary: -\n",
	}}
	res := RunLeadPrepass(reports, &LeadPrepassOptions{TreeFS: src, NetDiff: netDiff})
	if len(res.Clusters) != 2 {
		t.Fatalf("clusters = %d, want 2: %+v", len(res.Clusters), res.Clusters)
	}
	var smallCluster, bigCluster *CandidateCluster
	for i := range res.Clusters {
		switch res.Clusters[i].Candidates[0].File {
		case "pkg/a/a.go":
			smallCluster = &res.Clusters[i]
		case "pkg/a/big.go":
			bigCluster = &res.Clusters[i]
		}
	}
	if smallCluster == nil || bigCluster == nil {
		t.Fatalf("missing expected clusters: %+v", res.Clusters)
	}
	if !strings.Contains(smallCluster.CodeSnippetR0, "func AlphaBug() int {") ||
		!strings.Contains(smallCluster.CodeSnippetR0, "- \tvalue := 1") ||
		!strings.Contains(smallCluster.CodeSnippetR0, "+ \tvalue := 2") {
		t.Fatalf("small cluster R0 snippet missing function/markers:\n%s", smallCluster.CodeSnippetR0)
	}
	if diffpack.EffectivePromptBytes(smallCluster.CodeSnippetR0) > leadClusterR0BudgetBytes {
		t.Fatalf("small R0 snippet eff=%d > %d", diffpack.EffectivePromptBytes(smallCluster.CodeSnippetR0), leadClusterR0BudgetBytes)
	}
	if strings.TrimSpace(bigCluster.CodeSnippetR0) == "" {
		t.Fatalf("big cluster R0 snippet unexpectedly empty")
	}
	if eff := diffpack.EffectivePromptBytes(bigCluster.CodeSnippetR0); eff > leadClusterR0BudgetBytes {
		t.Fatalf("big cluster R0 snippet eff=%d > %d", eff, leadClusterR0BudgetBytes)
	}
	if !strings.Contains(bigCluster.CodeSnippetR0, "- \treturn 0") || !strings.Contains(bigCluster.CodeSnippetR0, "+ \treturn 1") {
		t.Fatalf("big cluster R0 snippet missing changed markers:\n%s", bigCluster.CodeSnippetR0)
	}

	prompt := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef: "main", NetDiff: netDiff, Clusters: res.Clusters, BatchIndex: 1, BatchTotal: 1,
	})
	if strings.Contains(prompt, "<net_diff>") {
		t.Fatalf("Round 1 Lead prompt must not contain <net_diff>:\n%s", prompt)
	}
	for _, want := range []string{
		"<shared_evidence>",
		"<r0_slice ",
		"r0_refs=",
		"func AlphaBug() int {",
		"- \tvalue := 1",
		"+ \tvalue := 2",
		"ZERO tool turns",
		"DisableTools=true",
		"[BLOCKING ADMISSION REQUIREMENTS — ALL THREE REQUIRED]",
		"[SINGLE-ROOT-CAUSE COMPACTNESS CONTRACT]",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("Round 1 Lead prompt missing %q:\n%s", want, prompt)
		}
	}
}

func round2TestRequest() *protocol.ReplyRoundRequest {
	return &protocol.ReplyRoundRequest{
		SessionID: "sess_r2",
		Round:     2,
		BaseRef:   "main",
		TreeSHA:   "tree-2",
		NetDiff:   "net diff should not be inlined",
		DeltaDiff: "diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n@@ -4,2 +4,2 @@\n-\tvalue := 1\n+\tALPHA_FIX_MARKER\n \treturn value\n" +
			"diff --git a/pkg/a/a_test.go b/pkg/a/a_test.go\n--- a/pkg/a/a_test.go\n+++ b/pkg/a/a_test.go\n@@ -1,2 +1,2 @@\n-old test\n+ALPHA_TEST_HUNK\n" +
			"diff --git a/pkg/caller/caller.go b/pkg/caller/caller.go\n--- a/pkg/caller/caller.go\n+++ b/pkg/caller/caller.go\n@@ -3,1 +3,1 @@\n-old caller\n+ALPHA_REFERENCE_HUNK AlphaBug()\n" +
			"diff --git a/pkg/other/unowned.go b/pkg/other/unowned.go\n--- a/pkg/other/unowned.go\n+++ b/pkg/other/unowned.go\n@@ -1,1 +1,1 @@\n-old other\n+UNOWNED_DELTA_MARKER\n",
		Findings: []protocol.Finding{
			{
				ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen,
				File: "pkg/a/a.go", StartLine: 4, EndLine: 5,
				Title: "AlphaBug returns wrong value", Summary: "AlphaBug sets value to 1",
				Evidence: "pkg/a/a.go:4", RuleOrSpecRef: "docs/specs/a.md",
				VerificationLevel: protocol.VerificationLevelNewRegressionTest,
				OpenedRound:       1,
				LastReviewerNote:  new("previous round note"),
				History: []protocol.FindingHistoryEntry{{
					Round: 1, Action: protocol.ReplyActionFix, AuthorSummary: "first attempt",
					ReviewerNote: "history reviewer note", NextStatus: protocol.FindingStatusPartial,
				}},
			},
			{
				ID: "F-002", Severity: protocol.SeverityAdvisory, Status: protocol.FindingStatusOpen,
				File: "pkg/other/unowned.go", Title: "Advisory should not get a packet",
			},
			{
				ID: "F-003", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusFixed,
				File: "pkg/other/unowned.go", Title: "Closed blocking should not get a packet",
			},
		},
		Responses: []protocol.FindingResponse{{
			FindingID: "F-001",
			Action:    protocol.ReplyActionFix,
			Summary:   "AUTHOR_RESPONSE_MARKER fixed AlphaBug",
			Verification: &protocol.VerificationEvidence{
				Command:       "go test ./pkg/a",
				OutputSummary: "AUTHOR_VERIFY_OUTPUT_MARKER PASS",
			},
		}},
		FindingTestTouched: map[string]bool{"F-001": true},
		EmpiricalTestReport: "<cr_empirical_test_run status=\"passed\" hard_failure=\"false\" env_unavailable=\"false\">\n" +
			"[layer=go-test exit=0 env_unavailable=false duration_ms=12] $ go test ./pkg/a\n" +
			"ALPHA_EMPIRICAL_OUTPUT_MARKER PASS\n" +
			"[layer=go-test exit=0 env_unavailable=false duration_ms=9] $ go test ./pkg/other\n" +
			"OTHER_EMPIRICAL_LAYER_MARKER PASS\n" +
			"</cr_empirical_test_run>\n",
	}
}

func TestLeadRound2VerificationPacketsDeltaAndToolPolicy(t *testing.T) {
	req := round2TestRequest()
	plan := PlanLeadRound2Prompt(req, nil, nil)
	if plan.EnableTools || plan.Truncated {
		t.Fatalf("complete packets with small unowned delta must disable tools: enable=%t truncated=%t", plan.EnableTools, plan.Truncated)
	}
	if plan.PendingFindings != 1 {
		t.Fatalf("pending findings = %d, want 1", plan.PendingFindings)
	}
	prompt := plan.Prompt
	if strings.Contains(prompt, "<delta_diff>") || strings.Contains(prompt, "<net_diff>") {
		t.Fatalf("Round 2 non-final prompt must omit <delta_diff> and <net_diff>:\n%s", prompt)
	}
	if !strings.Contains(prompt, "DisableTools=true") || !strings.Contains(prompt, "MaxTurns=0") {
		t.Fatalf("complete verification packets must announce DisableTools=true MaxTurns=0:\n%s", prompt)
	}
	if !strings.Contains(prompt, "ONLY for this round's pending blocking Findings") {
		t.Fatalf("round 2 prompt missing finding_updates pending-only contract:\n%s", prompt)
	}

	packet := extractPromptBlock(t, prompt, "verification_packet")
	if !strings.Contains(packet, `finding_id="F-001"`) {
		t.Fatalf("packet missing F-001 ID:\n%s", packet)
	}
	for _, want := range []string{
		"AlphaBug returns wrong value",
		"history reviewer note",
		"previous round note",
		"AUTHOR_RESPONSE_MARKER",
		"AUTHOR_VERIFY_OUTPUT_MARKER",
		`tests_touched="true"`,
		`delta_refs="d_1@pkg/a/a.go:4-5,d_2@pkg/a/a_test.go:1-2,d_3@pkg/caller/caller.go:3-3"`,
		`empirical_ref="emp_1"`,
	} {
		if !strings.Contains(packet, want) {
			t.Errorf("verification packet missing %q:\n%s", want, packet)
		}
	}
	for _, forbidden := range []string{"ALPHA_FIX_MARKER", "ALPHA_TEST_HUNK", "ALPHA_REFERENCE_HUNK", "ALPHA_EMPIRICAL_OUTPUT_MARKER", "OTHER_EMPIRICAL_LAYER_MARKER", "UNOWNED_DELTA_MARKER"} {
		if strings.Contains(packet, forbidden) {
			t.Errorf("verification packet must reference shared evidence instead of embedding %q:\n%s", forbidden, packet)
		}
	}
	if strings.Contains(packet, "F-002") || strings.Contains(packet, "Advisory should not get a packet") {
		t.Errorf("verification packet leaked advisory finding:\n%s", packet)
	}
	if strings.Contains(prompt, "F-002") || strings.Contains(prompt, "Advisory should not get a packet") {
		t.Errorf("prompt leaked advisory finding:\n%s", prompt)
	}
	shared := extractPromptBlock(t, prompt, "shared_evidence")
	for _, want := range []string{"ALPHA_FIX_MARKER", "ALPHA_TEST_HUNK", "ALPHA_REFERENCE_HUNK", "UNOWNED_DELTA_MARKER", "ALPHA_EMPIRICAL_OUTPUT_MARKER", "OTHER_EMPIRICAL_LAYER_MARKER"} {
		if got := strings.Count(shared, want); got != 1 {
			t.Errorf("shared_evidence marker %q count = %d, want 1\n%s", want, got, shared)
		}
	}
	if got := strings.Count(prompt, "ALPHA_FIX_MARKER"); got != 1 {
		t.Errorf("prompt ALPHA_FIX_MARKER count = %d, want 1", got)
	}
	unowned := extractPromptBlock(t, prompt, "unowned_delta_summary")
	if !strings.Contains(unowned, `truncated="false"`) || !strings.Contains(unowned, "pkg/other/unowned.go") || !strings.Contains(unowned, "d_4@pkg/other/unowned.go:1-1") {
		t.Fatalf("unowned delta summary incomplete:\n%s", unowned)
	}
}

func TestLeadRound2OversizedUnownedDeltaEnablesToolsAndTruncates(t *testing.T) {
	var patch strings.Builder
	patch.WriteString("diff --git a/pkg/other/huge.go b/pkg/other/huge.go\n--- a/pkg/other/huge.go\n+++ b/pkg/other/huge.go\n@@ -1,1 +1,1400 @@\n")
	for i := range 1400 {
		_, _ = fmt.Fprintf(&patch, "+UNOWNED_TRUNCATION_LINE_%04d with enough padding text to exceed sixty-four kibibytes comfortably\n", i)
	}
	req := round2TestRequest()
	req.DeltaDiff = patch.String()
	plan := PlanLeadRound2Prompt(req, nil, nil)
	if !plan.EnableTools || !plan.Truncated {
		t.Fatalf("oversized unowned delta must keep tools enabled and mark truncated: enable=%t truncated=%t", plan.EnableTools, plan.Truncated)
	}
	prompt := plan.Prompt
	for _, want := range []string{
		"DisableTools=false",
		"MaxTurns=0",
		"at most 1 parallel Read turn",
		`<unowned_delta_summary truncated="true"`,
		"pkg/other/huge.go",
		"<delta_pointer",
		"unexpanded",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("truncated unowned prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "<delta_diff>") || strings.Contains(prompt, "<net_diff>") {
		t.Fatalf("non-final truncated prompt must still omit full delta/net diff tags:\n%s", prompt)
	}
}

func TestLeadRound2FinalCheckEnablesSingleParallelReadTurn(t *testing.T) {
	req := round2TestRequest()
	req.IsFinalCheck = true
	plan := PlanLeadRound2Prompt(req, nil, nil)
	if !plan.EnableTools {
		t.Fatalf("final_check must enable tools")
	}
	for _, want := range []string{
		"DisableTools=false",
		"at most 1 parallel Read turn",
		"<net_diff>",
	} {
		if !strings.Contains(plan.Prompt, want) {
			t.Errorf("final_check prompt missing %q:\n%s", want, plan.Prompt)
		}
	}
}

func TestLeadFindingCompactnessTruncatesChineseSafely(t *testing.T) {
	longTitle := "  \u6807\u9898\t\u8d85\u957f\n" + strings.Repeat("\u4e2d", 120) + "  "
	longSummary := "\u6458\u8981  \u5185\u5bb9\n" + strings.Repeat("\u6587", 300)
	title := normalizeLeadFindingTitle(longTitle)
	if !utf8.ValidString(title) {
		t.Fatalf("truncated Chinese title is invalid UTF-8")
	}
	if got := utf8.RuneCountInString(title); got > leadMaxTitleRunes {
		t.Fatalf("title runes = %d, want <= %d", got, leadMaxTitleRunes)
	}
	if strings.ContainsAny(title, "\t\n") || strings.Contains(title, "  ") {
		t.Fatalf("title whitespace was not collapsed: %q", title)
	}
	summary := normalizeLeadFindingSummary(longSummary)
	if !utf8.ValidString(summary) {
		t.Fatalf("truncated Chinese summary is invalid UTF-8")
	}
	if len(summary) > leadMaxSummaryBytes {
		t.Fatalf("summary bytes = %d, want <= %d", len(summary), leadMaxSummaryBytes)
	}
	if strings.ContainsAny(summary, "\t\n") || strings.Contains(summary, "  ") {
		t.Fatalf("summary whitespace was not collapsed: %q", summary)
	}

	round1 := protocol.LeadRound1Output{NewFindings: []protocol.LeadNewFinding{{
		Severity: protocol.SeverityBlocking,
		Title:    longTitle,
		Summary:  longSummary,
		File:     "pkg/a/a.go",
	}}}
	normalizeRound1Output(&round1, nil)
	r1 := round1.NewFindings[0]
	if utf8.RuneCountInString(r1.Title) > leadMaxTitleRunes || len(r1.Summary) > leadMaxSummaryBytes || !utf8.ValidString(r1.Title) || !utf8.ValidString(r1.Summary) {
		t.Fatalf("round1 finding not normalized safely: title=%d runes summary=%d bytes", utf8.RuneCountInString(r1.Title), len(r1.Summary))
	}
	if r1.Title == longTitle || r1.Summary == longSummary {
		t.Fatalf("overlong Chinese title/summary must be truncated")
	}

	round2 := protocol.LeadRound2Output{DeltaNewFindings: []protocol.LeadDeltaFinding{{
		Severity: protocol.SeverityBlocking,
		Title:    longTitle,
		Summary:  longSummary,
		File:     "pkg/a/a.go",
	}}}
	normalizeRound2Output(&round2, nil)
	r2 := round2.DeltaNewFindings[0]
	if utf8.RuneCountInString(r2.Title) > leadMaxTitleRunes || len(r2.Summary) > leadMaxSummaryBytes || !utf8.ValidString(r2.Title) || !utf8.ValidString(r2.Summary) {
		t.Fatalf("round2 finding not normalized safely: title=%d runes summary=%d bytes", utf8.RuneCountInString(r2.Title), len(r2.Summary))
	}
}

func TestFilterPendingFindingUpdatesKeepsOnlyPendingBlocking(t *testing.T) {
	findings := []protocol.Finding{
		{ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen},
		{ID: "F-002", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusPartial},
		{ID: "F-003", Severity: protocol.SeverityAdvisory, Status: protocol.FindingStatusOpen},
		{ID: "F-004", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusFixed},
	}
	out := protocol.LeadRound2Output{FindingUpdates: []protocol.LeadFindingUpdate{
		{FindingID: "F-001", NextStatus: protocol.FindingStatusFixed},
		{FindingID: "F-002", NextStatus: protocol.FindingStatusFixed},
		{FindingID: "F-003", NextStatus: protocol.FindingStatusFixed},
		{FindingID: "F-004", NextStatus: protocol.FindingStatusOpen},
	}}
	filterPendingFindingUpdates(&out, findings)
	if len(out.FindingUpdates) != 2 || out.FindingUpdates[0].FindingID != "F-001" || out.FindingUpdates[1].FindingID != "F-002" {
		t.Fatalf("filtered updates = %+v, want only F-001/F-002", out.FindingUpdates)
	}
}

func extractPromptBlock(t *testing.T, prompt, tag string) string {
	t.Helper()
	open := "<" + tag
	start := strings.Index(prompt, open)
	if start < 0 {
		t.Fatalf("prompt missing <%s>:\n%s", tag, prompt)
	}
	closeTag := "</" + tag + ">"
	endRel := strings.Index(prompt[start:], closeTag)
	if endRel < 0 {
		t.Fatalf("prompt missing %s:\n%s", closeTag, prompt)
	}
	return prompt[start : start+endRel+len(closeTag)]
}

func TestLeadRound2EmpiricalOnlyTruncationEnablesTools(t *testing.T) {
	req := round2TestRequest()
	payload := strings.Repeat("ALPHA_EMPIRICAL_LINE with padding to exceed sixty-four kibibytes comfortably\n", 1400)
	req.EmpiricalTestReport = "<cr_empirical_test_run status=\"passed\" hard_failure=\"false\" env_unavailable=\"false\">\n" +
		"[layer=go-test exit=0 env_unavailable=false duration_ms=12] $ go test ./pkg/a\n" +
		"pkg/a/a.go ALPHA_EMPIRICAL_MARKER\n" + payload +
		"</cr_empirical_test_run>\n"
	plan := PlanLeadRound2Prompt(req, nil, nil)
	if !plan.Truncated || !plan.EnableTools {
		t.Fatalf("empirical-only truncation must mark truncated and enable tools: enable=%t truncated=%t", plan.EnableTools, plan.Truncated)
	}
	for _, want := range []string{"DisableTools=false", "MaxTurns=4", "empirical output truncated"} {
		if !strings.Contains(plan.Prompt, want) {
			t.Errorf("empirical-truncated prompt missing %q", want)
		}
	}
	if strings.Contains(plan.Prompt, "DisableTools=true") {
		t.Fatalf("empirical-truncated prompt must not announce zero tool turns")
	}
}

func TestLeadRound2IncludesCompleteEmpiricalReportAlongsidePackets(t *testing.T) {
	req := round2TestRequest()
	plan := PlanLeadRound2Prompt(req, nil, nil)
	if plan.Truncated || plan.EnableTools {
		t.Fatalf("small complete empirical report must disable tools: enable=%t truncated=%t", plan.EnableTools, plan.Truncated)
	}
	packet := extractPromptBlock(t, plan.Prompt, "verification_packet")
	if strings.Contains(packet, "OTHER_EMPIRICAL_LAYER_MARKER") || strings.Contains(packet, "ALPHA_EMPIRICAL_OUTPUT_MARKER") {
		t.Fatalf("verification packet must reference shared empirical evidence instead of embedding it:\n%s", packet)
	}
	shared := extractPromptBlock(t, plan.Prompt, "shared_evidence")
	if !strings.Contains(shared, "OTHER_EMPIRICAL_LAYER_MARKER") || !strings.Contains(shared, "ALPHA_EMPIRICAL_OUTPUT_MARKER") {
		t.Fatalf("shared_evidence missing empirical output:\n%s", shared)
	}
	if got := strings.Count(plan.Prompt, "OTHER_EMPIRICAL_LAYER_MARKER"); got != 1 {
		t.Fatalf("unrelated empirical layer occurrences = %d, want 1", got)
	}
	if got := strings.Count(plan.Prompt, "ALPHA_EMPIRICAL_OUTPUT_MARKER"); got != 1 {
		t.Fatalf("matching empirical layer occurrences = %d, want 1", got)
	}
}

func TestLeadRound2SkipsDuplicateFullEmpiricalReportWhenFullyRepresented(t *testing.T) {
	req := round2TestRequest()
	req.EmpiricalTestReport = "<cr_empirical_test_run status=\"passed\" hard_failure=\"false\" env_unavailable=\"false\">\n" +
		"[layer=go-test exit=0 env_unavailable=false duration_ms=12] $ go test ./pkg/a\n" +
		"ALPHA_EMPIRICAL_OUTPUT_MARKER PASS\n" +
		"</cr_empirical_test_run>\n"
	plan := PlanLeadRound2Prompt(req, nil, nil)
	if plan.Truncated || plan.EnableTools {
		t.Fatalf("fully represented small empirical report must disable tools: enable=%t truncated=%t", plan.EnableTools, plan.Truncated)
	}
	if got := strings.Count(plan.Prompt, "ALPHA_EMPIRICAL_OUTPUT_MARKER"); got != 1 {
		t.Fatalf("fully represented empirical output occurrences = %d, want 1 (no duplicated full report)", got)
	}
}
