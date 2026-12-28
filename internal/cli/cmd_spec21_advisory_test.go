package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSpec21AdvisorySessionCapAndRound2LedgerRemoval(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	seedSpec21TelemetryRepo(t, f)

	lead1Findings := []protocol.LeadNewFinding{
		{
			Lenses:               []string{"correctness"},
			Severity:             protocol.SeverityBlocking,
			File:                 "pkg/a/a.go",
			StartLine:            1,
			EndLine:              1,
			Title:                "Blocking issue",
			Summary:              "blocking summary",
			Evidence:             "pkg/a/a.go:1",
			VerificationLevel:    protocol.VerificationLevelNone,
			RequiresVerification: false,
		},
		{
			Lenses:               []string{"correctness", "security"},
			Severity:             protocol.SeverityAdvisory,
			File:                 "pkg/z/z.go",
			StartLine:            1,
			EndLine:              1,
			Title:                "Adv High consensus",
			Summary:              "high consensus summary",
			Evidence:             "pkg/z/z.go:1",
			VerificationLevel:    protocol.VerificationLevelNone,
			RequiresVerification: false,
		},
		{
			Lenses:               []string{"standards"},
			Severity:             protocol.SeverityAdvisory,
			File:                 "pkg/z/z.go",
			StartLine:            2,
			EndLine:              2,
			Title:                "Adv Rule ref",
			Summary:              "rule ref summary",
			Evidence:             "see standards",
			RuleOrSpecRef:        "CODING_STANDARDS.md",
			VerificationLevel:    protocol.VerificationLevelNone,
			RequiresVerification: false,
		},
		{
			Lenses:               []string{"standards"},
			Severity:             protocol.SeverityAdvisory,
			File:                 "pkg/z/z.go",
			StartLine:            3,
			EndLine:              3,
			Title:                "Adv Evidence ref",
			Summary:              "evidence ref summary",
			Evidence:             "pkg/z/z.go:3",
			VerificationLevel:    protocol.VerificationLevelNone,
			RequiresVerification: false,
		},
	}
	for i := 1; i <= 9; i++ {
		lead1Findings = append(lead1Findings, protocol.LeadNewFinding{
			Lenses:               []string{"simplification"},
			Severity:             protocol.SeverityAdvisory,
			File:                 "pkg/a/a.go",
			StartLine:            i,
			EndLine:              i,
			Title:                fmt.Sprintf("Adv Low %d", i),
			Summary:              fmt.Sprintf("LOW_ADV_SUMMARY_%d", i),
			Evidence:             fmt.Sprintf("vague note %d", i),
			VerificationLevel:    protocol.VerificationLevelNone,
			RequiresVerification: false,
		})
	}
	lead1JSON, err := json.Marshal(protocol.LeadRound1Output{
		NewFindings:           lead1Findings,
		SuppressedByPrecedent: []protocol.SuppressedFinding{},
	})
	if err != nil {
		t.Fatalf("marshal lead1 output: %v", err)
	}

	makeLead2Output := func(status protocol.FindingStatus, title string) []byte {
		t.Helper()
		raw, marshalErr := json.Marshal(protocol.LeadRound2Output{
			FindingUpdates: []protocol.LeadFindingUpdate{{
				FindingID:    "F-001",
				NextStatus:   status,
				ReviewerNote: "reviewed",
			}},
			DeltaNewFindings: []protocol.LeadDeltaFinding{{
				Lenses:               []string{"simplification"},
				Severity:             protocol.SeverityAdvisory,
				File:                 "pkg/a/a.go",
				StartLine:            1,
				EndLine:              1,
				Title:                title,
				Summary:              "R2_ADV_SUMMARY_SENTINEL",
				Evidence:             "R2_ADV_EVIDENCE_SENTINEL",
				VerificationLevel:    protocol.VerificationLevelNone,
				RequiresVerification: false,
				IsDownstreamBreakage: true,
			}},
			SuppressedByPrecedent: []protocol.SuppressedFinding{},
		})
		if marshalErr != nil {
			t.Fatalf("marshal lead2 output: %v", marshalErr)
		}
		return raw
	}

	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "correctness", "simplification", "security", "architecture", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nNo issues.\n"}})
	}
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: lead1JSON}})
	sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: makeLead2Output(protocol.FindingStatusPartial, "Round2 dropped advisory")}})
	sr.OnRoleCall("lead_reviewer", 2, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: makeLead2Output(protocol.FindingStatusFixed, "Round3 dropped advisory")}})

	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--spec", "docs/specs/21-demo/spec.md", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d want 10 stderr=%s stdout=%s", code, stderr, stdout)
	}
	var startEnv protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &startEnv); err != nil {
		t.Fatalf("unmarshal start envelope: %v", err)
	}
	if len(startEnv.Findings) != 11 {
		t.Fatalf("start findings = %d, want 11 (1 blocking + 10 advisory): %+v", len(startEnv.Findings), startEnv.Findings)
	}
	if startEnv.Counts.AdvisoryTotal != 10 || startEnv.Counts.BlockingOpen != 1 {
		t.Fatalf("start counts = %+v, want advisory_total=10 blocking_open=1", startEnv.Counts)
	}
	advisoryTitles := make(map[string]bool)
	advisoryIDs := make(map[string]bool)
	for i := range startEnv.Findings {
		finding := &startEnv.Findings[i]
		if finding.Severity != protocol.SeverityAdvisory {
			continue
		}
		if finding.Status != protocol.FindingStatusOpen {
			t.Errorf("advisory %s status = %q, want open", finding.ID, finding.Status)
		}
		advisoryTitles[finding.Title] = true
		advisoryIDs[finding.ID] = true
	}
	for _, wanted := range []string{"Adv High consensus", "Adv Rule ref", "Adv Evidence ref"} {
		if !advisoryTitles[wanted] {
			t.Errorf("expected retained advisory %q, got %v", wanted, advisoryTitles)
		}
	}
	for i := 1; i <= 7; i++ {
		if !advisoryTitles[fmt.Sprintf("Adv Low %d", i)] {
			t.Errorf("expected retained advisory Adv Low %d", i)
		}
	}
	for i := 8; i <= 9; i++ {
		if advisoryTitles[fmt.Sprintf("Adv Low %d", i)] {
			t.Errorf("expected dropped advisory Adv Low %d", i)
		}
	}

	// Round 2: F-001 stays partial, delta advisory is over cap and dropped.
	code2, env2 := replyWithPayload(t, f, sr, startEnv.SessionID, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-001")},
	})
	if code2 != protocol.ExitChangesRequested || env2.Counts.AdvisoryTotal != 10 {
		t.Fatalf("round 2 exit=%d counts=%+v, want exit 10 and advisory_total=10", code2, env2.Counts)
	}
	// Round 3: F-001 fixed, second delta advisory still over cap and dropped.
	code3, env3 := replyWithPayload(t, f, sr, startEnv.SessionID, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-001")},
	})
	if code3 != protocol.ExitApproved || env3.Counts.AdvisoryTotal != 10 || env3.Counts.BlockingOpen != 0 {
		t.Fatalf("round 3 exit=%d counts=%+v, want exit 0 and advisory_total=10", code3, env3.Counts)
	}
	if len(env3.Findings) != 11 {
		t.Fatalf("final findings = %d, want 11", len(env3.Findings))
	}

	leadReqs := sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) != 3 {
		t.Fatalf("lead_reviewer calls = %d, want 3", len(leadReqs))
	}
	expectedLedger := map[int]int{2: promptLedgerSpanBytesForCLITest(t, leadReqs[1].Prompt), 3: promptLedgerSpanBytesForCLITest(t, leadReqs[2].Prompt)}
	for i, req := range leadReqs[1:] {
		round := i + 2
		ledger := ledgerPromptBlockForCLITest(t, req.Prompt)
		if !strings.Contains(ledger, `"F-001"`) {
			t.Errorf("round %d ledger missing blocking finding:\n%s", round, ledger)
		}
		for _, forbidden := range []string{`"severity": "advisory"`, "Adv High consensus", "Adv Rule ref", "Adv Evidence ref", "Adv Low 1", "Round2 dropped advisory", "Round3 dropped advisory", "LOW_ADV_SUMMARY", "R2_ADV_SUMMARY_SENTINEL"} {
			if strings.Contains(req.Prompt, forbidden) {
				t.Errorf("round %d prompt leaked advisory content %q", round, forbidden)
			}
		}
		if strings.Contains(req.Prompt, "<advisory_dedupe_hints>") {
			t.Errorf("round %d non-final prompt must not emit advisory dedupe hints", round)
		}
	}
	if strings.Contains(leadReqs[1].Prompt, "<closed_findings_anchors>") || strings.Contains(leadReqs[2].Prompt, "<closed_findings_anchors>") {
		t.Errorf("non-final prompts with no closed blocking findings must not emit closed anchors")
	}

	events := readTelemetryEvents(t, f)
	leadDropped := make(map[int]int)
	ledgerBytes := make(map[int]int)
	for i := range events {
		evt := &events[i]
		if evt.EventType != telemetry.EventTypeRunnerInvocation || evt.RunnerInvocation == nil || evt.RunnerInvocation.Role != "lead_reviewer" {
			continue
		}
		if evt.RunnerInvocation.LeadAdvisoryDropped != nil {
			leadDropped[evt.Round] = *evt.RunnerInvocation.LeadAdvisoryDropped
		}
		if evt.Round >= 2 && evt.RunnerInvocation.PromptLedgerBytes != nil {
			ledgerBytes[evt.Round] = *evt.RunnerInvocation.PromptLedgerBytes
		}
	}
	if got := leadDropped[1]; got != 2 {
		t.Errorf("round 1 lead_advisory_dropped = %d, want 2", got)
	}
	if got := leadDropped[2]; got != 1 {
		t.Errorf("round 2 lead_advisory_dropped = %d, want 1", got)
	}
	if got := leadDropped[3]; got != 1 {
		t.Errorf("round 3 lead_advisory_dropped = %d, want 1", got)
	}
	for round, want := range expectedLedger {
		if got := ledgerBytes[round]; got != want {
			t.Errorf("round %d prompt_ledger_bytes = %d, want actual ledger block bytes %d", round, got, want)
		}
	}

	outcomes := readTelemetryOutcomes(t, f)
	if len(outcomes) != 1 {
		t.Fatalf("outcomes = %d, want 1", len(outcomes))
	}
	advisoryAttributions := 0
	for i := range outcomes[0].Findings {
		fo := &outcomes[0].Findings[i]
		if fo.Severity != protocol.SeverityAdvisory {
			continue
		}
		advisoryAttributions++
		if fo.Resolution != telemetry.ResolutionAdvisoryInformational {
			t.Errorf("advisory %s resolution = %q, want advisory_informational", fo.ID, fo.Resolution)
		}
		if !advisoryIDs[fo.ID] {
			t.Errorf("outcome advisory %s was not in retained start advisories", fo.ID)
		}
	}
	if advisoryAttributions != 10 {
		t.Errorf("advisory outcome attributions = %d, want 10", advisoryAttributions)
	}
}

func ledgerPromptBoundsForCLITest(t *testing.T, prompt string) (start, end int) {
	t.Helper()
	start = strings.Index(prompt, "<findings_ledger>")
	end = strings.Index(prompt, "</findings_ledger>")
	if start < 0 || end < start {
		t.Fatalf("prompt missing <findings_ledger> block")
	}
	return start, end
}

func ledgerPromptBlockForCLITest(t *testing.T, prompt string) string {
	t.Helper()
	start, end := ledgerPromptBoundsForCLITest(t, prompt)
	return prompt[start:end]
}

func promptLedgerSpanBytesForCLITest(t *testing.T, prompt string) int {
	t.Helper()
	start, end := ledgerPromptBoundsForCLITest(t, prompt)
	return end + len("</findings_ledger>") - start
}

// Ensure advisory reply rejection behavior remains covered through the CLI seam.
func TestSpec21ReplyStillRejectsAdvisoryResponse(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	seedSpec21TelemetryRepo(t, f)
	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "correctness", "simplification", "security", "architecture", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nNo issues.\n"}})
	}
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{
		JSON: []byte(`{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"pkg/a/a.go","start_line":1,"end_line":1,"title":"Blocking","summary":"note","evidence":"pkg/a/a.go:1","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"},{"lenses":["simplification"],"severity":"advisory","file":"pkg/a/a.go","start_line":1,"end_line":1,"title":"Advisory","summary":"note","evidence":"pkg/a/a.go:1","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"}],"suppressed_by_precedent":[]}`),
	}})
	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--spec", "docs/specs/21-demo/spec.md", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d want 10 stderr=%s stdout=%s", code, stderr, stdout)
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal start envelope: %v", err)
	}
	advisoryID := ""
	for i := range env.Findings {
		finding := &env.Findings[i]
		if finding.Severity == protocol.SeverityAdvisory {
			advisoryID = finding.ID
			if finding.Status != protocol.FindingStatusOpen {
				t.Fatalf("advisory status = %q, want open", finding.Status)
			}
		}
	}
	if advisoryID == "" || env.Counts.AdvisoryTotal != 1 {
		t.Fatalf("unexpected advisory session envelope: %+v", env)
	}
	replyPayload, err := json.Marshal(protocol.ReplyPayload{Responses: []protocol.FindingResponse{{
		FindingID: advisoryID,
		Action:    protocol.ReplyActionFix,
		Summary:   "attempting to reply to advisory",
	}}})
	if err != nil {
		t.Fatalf("marshal reply payload: %v", err)
	}
	payloadPath := filepath.Join(t.TempDir(), "reply.json")
	if writeErr := os.WriteFile(payloadPath, replyPayload, 0o600); writeErr != nil {
		t.Fatalf("write reply payload: %v", writeErr)
	}
	replyCode, _, replyStderr := runSpec15CLI(t, f, sr, "reply", env.SessionID, "--input", payloadPath, "--json")
	if replyCode != protocol.ExitRuntimeError || !strings.Contains(replyStderr, "advisory") {
		t.Fatalf("reply to advisory exit=%d stderr=%q, want exit 1 containing advisory", replyCode, replyStderr)
	}
}
