package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func seedSpec21LeadZeroToolRepo(t *testing.T, f *testutil.RepoFixture) {
	t.Helper()
	f.WriteFile("go.mod", []byte("module example.com/leadzero\n\ngo 1.24\n"))
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc AlphaBug() int {\n\treturn 1\n}\n"))
	f.WriteFile("pkg/a/a_test.go", []byte("package a\n"))
	f.WriteFile("pkg/caller/caller.go", []byte("package caller\n"))
	f.WriteFile("pkg/other/other.go", []byte("package other\n"))
	f.CommitAll("seed spec21 lead zero tool repo")

	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc AlphaBug() int {\n\treturn 2\n}\n"))
	var stable strings.Builder
	stable.WriteString("package stable\n")
	for i := range 40 {
		_, _ = fmt.Fprintf(&stable, "\n// stable filler line %d", i)
	}
	f.WriteFile("pkg/stable/stable.go", []byte(stable.String()))
}

func spec21LeadZeroToolRunner(t *testing.T, round2LeadJSON []byte) *testutil.ScriptedRunner {
	t.Helper()
	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "architecture", "simplification", "security", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: cliTestLensOutput(role)}})
	}
	sr.OnRole("correctness", testutil.ScriptedResponse{Result: protocol.RunResult{
		Output: "## Findings\n- [blocking] pkg/a/a.go:4-4 | AlphaBug returns wrong value | Evidence: pkg/a/a.go:4 returns 2 instead of 1 | Rule: - | Boundary: -\n",
	}})
	overlongTitle, overlongSummary := spec21LeadZeroToolOverlongText()
	lead1 := map[string]any{
		"new_findings": []map[string]any{{
			"lenses":                []string{"correctness"},
			"severity":              "blocking",
			"file":                  "pkg/a/a.go",
			"start_line":            4,
			"end_line":              4,
			"title":                 overlongTitle,
			"summary":               overlongSummary,
			"evidence":              "pkg/a/a.go:4 AlphaBug",
			"rule_or_spec_ref":      "",
			"requires_verification": false,
			"verification_level":    "none",
		}},
		"suppressed_by_precedent": []any{},
	}
	lead1Raw, err := json.Marshal(lead1)
	if err != nil {
		t.Fatalf("marshal round1 lead JSON: %v", err)
	}
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: lead1Raw}})
	sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: round2LeadJSON}})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{
		JSON: []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
	}})
	return sr
}

func TestSpec21LeadRound1ZeroToolR0AndRound2VerificationPackets(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	seedSpec21LeadZeroToolRepo(t, f)

	overlongTitle, overlongSummary := spec21LeadZeroToolOverlongText()
	deltaAdvisory := map[string]any{
		"lenses":                 []string{"standards"},
		"severity":               "advisory",
		"file":                   "pkg/other/other.go",
		"start_line":             3,
		"end_line":               3,
		"title":                  overlongTitle,
		"summary":                overlongSummary,
		"evidence":               "pkg/other/other.go:3",
		"rule_or_spec_ref":       "",
		"requires_verification":  false,
		"verification_level":     "none",
		"is_downstream_breakage": false,
	}
	round2LeadRaw, err := json.Marshal(map[string]any{
		"finding_updates": []map[string]any{{
			"finding_id":    "F-001",
			"next_status":   "fixed",
			"reviewer_note": "verified fix",
		}},
		"delta_new_findings":      []map[string]any{deltaAdvisory},
		"suppressed_by_precedent": []any{},
	})
	if err != nil {
		t.Fatalf("marshal round2 lead JSON: %v", err)
	}
	sr := spec21LeadZeroToolRunner(t, round2LeadRaw)

	code, stdout, stderr := runSpec21CLI(t, f, sr, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d want 10 stderr=%s stdout=%s", code, stderr, stdout)
	}
	var startEnv protocol.SessionEnvelope
	if decodeErr := json.Unmarshal([]byte(stdout), &startEnv); decodeErr != nil {
		t.Fatalf("unmarshal start envelope: %v", decodeErr)
	}
	if len(startEnv.Findings) != 1 {
		t.Fatalf("start findings = %d, want 1: %+v", len(startEnv.Findings), startEnv.Findings)
	}
	assertLeadChineseTruncation(t, startEnv.Findings[0].Title, startEnv.Findings[0].Summary, overlongTitle, overlongSummary)

	leadReqs := sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) != 1 {
		t.Fatalf("round1 lead requests = %d, want 1", len(leadReqs))
	}
	r1 := leadReqs[0]
	if r1.DisableTools || r1.MaxTurns != 6 {
		t.Fatalf("round1 lead request DisableTools=%t MaxTurns=%d, want false/6 (conditional tool verify)", r1.DisableTools, r1.MaxTurns)
	}
	if strings.Contains(r1.Prompt, "<net_diff>") {
		t.Fatalf("round1 lead prompt must not contain <net_diff>:\n%s", r1.Prompt)
	}
	for _, want := range []string{
		"<shared_evidence>",
		"<r0_slice ",
		"r0_refs=",
		"func AlphaBug() int {",
		"- \treturn 1",
		"+ \treturn 2",
		"Read-only verification tools are enabled",
		"[BLOCKING ADMISSION REQUIREMENTS — ALL THREE REQUIRED]",
		"[SINGLE-ROOT-CAUSE COMPACTNESS CONTRACT]",
	} {
		if !strings.Contains(r1.Prompt, want) {
			t.Errorf("round1 lead prompt missing %q:\n%s", want, r1.Prompt)
		}
	}

	// Round 2: modify the finding file, its test, a caller symbol reference, and an unowned file.
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc AlphaBug() int {\n\treturn 3\n}\n"))
	f.WriteFile("pkg/a/a_test.go", []byte("package a\n\n// ROUND2_TEST_HUNK\n"))
	f.WriteFile("pkg/caller/caller.go", []byte("package caller\n\nvar _ = AlphaBug // ROUND2_REFERENCE_HUNK\n"))
	f.WriteFile("pkg/other/other.go", []byte("package other\n\n// ROUND2_UNOWNED_HUNK\n"))
	payload, err := json.Marshal(protocol.ReplyPayload{Responses: []protocol.FindingResponse{{
		FindingID:    "F-001",
		Action:       protocol.ReplyActionFix,
		Summary:      "ROUND2_RESPONSE_MARKER fixed AlphaBug",
		Verification: &protocol.VerificationEvidence{Command: "go test ./pkg/a", OutputSummary: "ROUND2_VERIFY_MARKER PASS"},
	}}})
	if err != nil {
		t.Fatalf("marshal reply payload: %v", err)
	}
	var replyOut, replyErr strings.Builder
	replyCode := runSpec21Reply(t, f, sr, startEnv.SessionID, string(payload), &replyOut, &replyErr)
	if replyCode != protocol.ExitApproved {
		t.Fatalf("reply exit=%d want 0 stderr=%s stdout=%s", replyCode, replyErr.String(), replyOut.String())
	}
	var replyEnv protocol.SessionEnvelope
	if decodeErr := json.Unmarshal([]byte(replyOut.String()), &replyEnv); decodeErr != nil {
		t.Fatalf("unmarshal reply envelope: %v", decodeErr)
	}
	var advisory *protocol.Finding
	for i := range replyEnv.Findings {
		if replyEnv.Findings[i].Severity == protocol.SeverityAdvisory {
			advisory = &replyEnv.Findings[i]
		}
	}
	if advisory == nil {
		t.Fatalf("expected round2 delta advisory finding, got %+v", replyEnv.Findings)
	}
	assertLeadChineseTruncation(t, advisory.Title, advisory.Summary, overlongTitle, overlongSummary)

	leadReqs = sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) != 2 {
		t.Fatalf("lead requests = %d, want 2", len(leadReqs))
	}
	r2 := leadReqs[1]
	if !r2.DisableTools || r2.MaxTurns != 0 {
		t.Fatalf("round2 lead request DisableTools=%t MaxTurns=%d, want true/0", r2.DisableTools, r2.MaxTurns)
	}
	if strings.Contains(r2.Prompt, "<delta_diff>") || strings.Contains(r2.Prompt, "<net_diff>") {
		t.Fatalf("non-final round2 lead prompt must omit <delta_diff> and <net_diff>:\n%s", r2.Prompt)
	}
	packet := extractPromptBlock(t, r2.Prompt, "verification_packet")
	for _, want := range []string{
		`finding_id="F-001"`,
		"\u6807\u9898 \u8d85\u957f",
		"ROUND2_RESPONSE_MARKER",
		"ROUND2_VERIFY_MARKER",
		"pkg/a/a.go",
		"pkg/a/a_test.go",
		"pkg/caller/caller.go",
	} {
		if !strings.Contains(packet, want) {
			t.Errorf("verification_packet missing %q:\n%s", want, packet)
		}
	}
	for _, forbidden := range []string{"ROUND2_TEST_HUNK", "ROUND2_REFERENCE_HUNK", "ROUND2_UNOWNED_HUNK"} {
		if strings.Contains(packet, forbidden) {
			t.Errorf("verification_packet must reference shared_evidence instead of embedding %q:\n%s", forbidden, packet)
		}
	}
	shared := extractPromptBlock(t, r2.Prompt, "shared_evidence")
	for _, want := range []string{"ROUND2_TEST_HUNK", "ROUND2_REFERENCE_HUNK", "ROUND2_UNOWNED_HUNK"} {
		if got := strings.Count(shared, want); got != 1 {
			t.Errorf("shared_evidence missing/single %q: count=%d\n%s", want, got, shared)
		}
		if got := strings.Count(r2.Prompt, want); got != 1 {
			t.Errorf("round2 prompt marker %q count=%d, want 1", want, got)
		}
	}
	unowned := extractPromptBlock(t, r2.Prompt, "unowned_delta_summary")
	if !strings.Contains(unowned, `truncated="false"`) || !strings.Contains(unowned, "pkg/other/other.go") {
		t.Fatalf("unowned_delta_summary missing unowned hunk ref:\n%s", unowned)
	}
	if !strings.Contains(r2.Prompt, "ONLY for this round's pending blocking Findings") {
		t.Fatalf("round2 prompt missing pending-only finding_updates contract:\n%s", r2.Prompt)
	}

	events := readTelemetryEvents(t, f)
	payloadBytes := make(map[int]int)
	for i := range events {
		ev := &events[i]
		if ev.EventType != telemetry.EventTypeRunnerInvocation || ev.RunnerInvocation == nil || ev.RunnerInvocation.Role != "lead_reviewer" {
			continue
		}
		if ev.RunnerInvocation.PromptPayloadBytes != nil {
			payloadBytes[ev.Round] = *ev.RunnerInvocation.PromptPayloadBytes
		}
	}
	if payloadBytes[1] == 0 || payloadBytes[2] == 0 {
		t.Fatalf("lead prompt_payload_bytes missing/zero: %v", payloadBytes)
	}
}

func TestSpec21LeadRound2OversizedUnownedDeltaEnablesReadTools(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	seedSpec21LeadZeroToolRepo(t, f)
	round2LeadRaw := []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`)
	sr := spec21LeadZeroToolRunner(t, round2LeadRaw)

	code, stdout, stderr := runSpec21CLI(t, f, sr, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d want 10 stderr=%s stdout=%s", code, stderr, stdout)
	}
	var startEnv protocol.SessionEnvelope
	if decodeErr := json.Unmarshal([]byte(stdout), &startEnv); decodeErr != nil {
		t.Fatalf("unmarshal start envelope: %v", decodeErr)
	}

	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc AlphaBug() int {\n\treturn 3\n}\n"))
	var huge strings.Builder
	huge.WriteString("package other\n\n// UNOWNED_HUGE_START\n")
	for i := range 1400 {
		_, _ = fmt.Fprintf(&huge, "// UNOWNED_HUGE_LINE_%04d padding text to exceed sixty-four kibibytes comfortably\n", i)
	}
	f.WriteFile("pkg/other/other.go", []byte(huge.String()))
	payload, err := json.Marshal(protocol.ReplyPayload{Responses: []protocol.FindingResponse{{
		FindingID: "F-001",
		Action:    protocol.ReplyActionFix,
		Summary:   "fixed",
	}}})
	if err != nil {
		t.Fatalf("marshal reply payload: %v", err)
	}
	var replyOut, replyErr strings.Builder
	if got := runSpec21Reply(t, f, sr, startEnv.SessionID, string(payload), &replyOut, &replyErr); got != protocol.ExitApproved {
		t.Fatalf("reply exit=%d want 0 stderr=%s stdout=%s", got, replyErr.String(), replyOut.String())
	}
	leadReqs := sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) < 2 {
		t.Fatalf("lead requests = %d, want >= 2", len(leadReqs))
	}
	r2 := leadReqs[1]
	if r2.DisableTools || r2.MaxTurns != 0 {
		t.Fatalf("oversized unowned delta round2 DisableTools=%t MaxTurns=%d, want false/0", r2.DisableTools, r2.MaxTurns)
	}
	if strings.Contains(r2.Prompt, "<delta_diff>") || strings.Contains(r2.Prompt, "<net_diff>") {
		t.Fatalf("round2 prompt must omit full delta/net diff tags:\n%s", r2.Prompt)
	}
	for _, want := range []string{
		"at most 1 parallel Read turn",
		`<unowned_delta_summary truncated="true"`,
		"pkg/other/other.go",
		"<delta_pointer",
	} {
		if !strings.Contains(r2.Prompt, want) {
			t.Errorf("truncated round2 prompt missing %q:\n%s", want, r2.Prompt)
		}
	}
}

func spec21LeadZeroToolOverlongText() (title, summary string) {
	return "  \n\u6807\u9898 \u8d85\u957f\t" + strings.Repeat("\u4e2d", 120) + "  ",
		"\u6458\u8981\n" + strings.Repeat("\u6587", 300)
}

func assertLeadChineseTruncation(t *testing.T, title, summary, rawTitle, rawSummary string) {
	t.Helper()
	if !utf8.ValidString(title) || !utf8.ValidString(summary) {
		t.Fatalf("truncated Chinese finding is invalid UTF-8: title=%q summary=%q", title, summary)
	}
	if utf8.RuneCountInString(title) > 80 {
		t.Fatalf("title runes=%d want <=80: %q", utf8.RuneCountInString(title), title)
	}
	if len(summary) > 400 {
		t.Fatalf("summary bytes=%d want <=400", len(summary))
	}
	if strings.ContainsAny(title, "\n\t") || strings.Contains(title, "  ") || strings.ContainsAny(summary, "\n\t") || strings.Contains(summary, "  ") {
		t.Fatalf("title/summary whitespace not collapsed: title=%q summary=%q", title, summary)
	}
	if title == rawTitle || summary == rawSummary {
		t.Fatalf("overlong Chinese title/summary must be truncated")
	}
	if !strings.Contains(title, "\u6807\u9898") || !strings.Contains(summary, "\u6458\u8981") {
		t.Fatalf("truncated Chinese content lost prefix: title=%q summary=%q", title, summary)
	}
}

func runSpec21Reply(t *testing.T, f *testutil.RepoFixture, sr *testutil.ScriptedRunner, sessionID, payload string, stdout, stderr *strings.Builder) int {
	t.Helper()
	return Execute(t.Context(), []string{"reply", sessionID, "--input", "-", "--json"}, strings.NewReader(payload), stdout, stderr, Dependencies{
		WorkDir:       f.RepoDir,
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
	})
}
