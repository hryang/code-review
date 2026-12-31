package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/testutil"
)

type ticket05FakeVerifier struct {
	mu             sync.Mutex
	replyResults   []reviewer.ReplyVerificationOutcome
	replyRequests  []reviewer.ReplyVerificationRequest
	replyCalls     int
	verificationNo int
}

func (f *ticket05FakeVerifier) RunVerification(_ context.Context, _ *reviewer.VerificationRequest) (reviewer.VerificationOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verificationNo++
	return reviewer.VerificationOutcome{Report: "## verification\nNo issues.\n"}, nil
}

func (f *ticket05FakeVerifier) RunReplyVerification(_ context.Context, req *reviewer.ReplyVerificationRequest) reviewer.ReplyVerificationOutcome {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req != nil {
		copied := *req
		copied.ChangedFiles = append([]string(nil), req.ChangedFiles...)
		copied.FindingFiles = append([]string(nil), req.FindingFiles...)
		copied.TargetScopes = append([]string(nil), req.TargetScopes...)
		f.replyRequests = append(f.replyRequests, copied)
	}
	idx := f.replyCalls
	f.replyCalls++
	if idx >= len(f.replyResults) {
		return reviewer.ReplyVerificationOutcome{Status: reviewer.ReplyVerifySkipped}
	}
	return f.replyResults[idx]
}

func ticket05FailedOutcome(passed, failed []string, unattributed bool) reviewer.ReplyVerificationOutcome {
	layer := reviewer.ReplyTestLayerResult{
		Layer:               "impacted_packages",
		Command:             "go test ./...",
		ExitCode:            1,
		PassedScopes:        passed,
		FailedScopes:        failed,
		UnattributedFailure: unattributed,
	}
	return reviewer.ReplyVerificationOutcome{
		Status:              reviewer.ReplyVerifyFailed,
		HardFailure:         true,
		PassedScopes:        passed,
		FailedScopes:        failed,
		UnattributedFailure: unattributed,
		Layers:              []reviewer.ReplyTestLayerResult{layer},
	}
}

func ticket05PassedOutcome(passed []string) reviewer.ReplyVerificationOutcome {
	layer := reviewer.ReplyTestLayerResult{
		Layer:        "impacted_packages",
		Command:      "go test ./...",
		ExitCode:     0,
		PassedScopes: passed,
	}
	return reviewer.ReplyVerificationOutcome{
		Status:       reviewer.ReplyVerifyPassed,
		PassedScopes: passed,
		Layers:       []reviewer.ReplyTestLayerResult{layer},
	}
}

func ticket05RegisterRoles(sr *testutil.ScriptedRunner, reports map[string]string) {
	for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
		report := reports[role]
		if strings.TrimSpace(report) == "" {
			report = cliTestLensOutput(role)
		}
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: report}})
	}
}

func ticket05Deps(f *testutil.RepoFixture, sr *testutil.ScriptedRunner, verify *ticket05FakeVerifier) Dependencies {
	deps := Dependencies{
		WorkDir:       f.RepoDir,
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
	}
	if verify != nil {
		deps.VerificationRunner = verify
	}
	return deps
}

func ticket05RunCLI(t *testing.T, f *testutil.RepoFixture, sr *testutil.ScriptedRunner, verify *ticket05FakeVerifier, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	code = Execute(t.Context(), args, nil, &outBuf, &errBuf, ticket05Deps(f, sr, verify))
	return code, outBuf.String(), errBuf.String()
}

func ticket05DecodeEnv(t *testing.T, stdout string) protocol.SessionEnvelope {
	t.Helper()
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("decode envelope: %v\nraw=%s", err, stdout)
	}
	return env
}

func ticket05Reply(t *testing.T, f *testutil.RepoFixture, sr *testutil.ScriptedRunner, verify *ticket05FakeVerifier, sessionID string, payload *protocol.ReplyPayload) (code int, env protocol.SessionEnvelope, stderrText string) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var outBuf, errBuf bytes.Buffer
	code = Execute(t.Context(), []string{"reply", sessionID, "--input", "-", "--json"}, bytes.NewReader(raw), &outBuf, &errBuf, ticket05Deps(f, sr, verify))
	stderrText = errBuf.String()
	if outBuf.Len() == 0 {
		return code, protocol.SessionEnvelope{}, stderrText
	}
	return code, ticket05DecodeEnv(t, outBuf.String()), stderrText
}

func ticket05GoFile(totalLines int) string {
	lines := make([]string, 0, totalLines)
	lines = append(lines, "package a", "", "func Run(input string) error {")
	for len(lines) < totalLines-2 {
		lines = append(lines, fmt.Sprintf("\t// pad line %03d", len(lines)+1))
	}
	lines = append(lines, "\treturn nil", "}")
	return strings.Join(lines, "\n") + "\n"
}

func ticket05LongModuleFile(pkgName, fnName, ret string) string {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "package %s\n\nfunc %s() int {\n\treturn %s\n", pkgName, fnName, ret)
	for i := range 1000 {
		_, _ = fmt.Fprintf(&b, "\t// filler %03d\n", i)
	}
	b.WriteString("}\n")
	return b.String()
}

func TestSpec22Ticket05CLIProtectedAdvisoryFunnelDeliversProtectedClusters(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/t05funnel\n\ngo 1.24\n"))
	f.CommitAll("seed")
	for i := 1; i <= 100; i++ {
		f.WriteFile(fmt.Sprintf("pkg/noise/n%03d.go", i), []byte("package noise\n\nfunc Value() int {\n\treturn 1\n}\n"))
	}
	for _, path := range []string{"pkg/bug/bug.go", "pkg/two/two.go"} {
		f.WriteFile(path, []byte("package bug\n\nfunc Value() *int {\n\tvar p *int\n\treturn p\n}\n"))
	}
	f.WriteConfig("session:\n  shard_max_files: 200\n  shard_max_diff_bytes: 1048576\n  heavy_rewrite_ratio: 1.0\nlenses:\n  security:\n    always: true\n  simplification:\n    enabled: true\n")

	var noise strings.Builder
	noise.WriteString("## Findings\n")
	for i := 1; i <= 100; i++ {
		if i <= 2 {
			_, _ = fmt.Fprintf(&noise, "- [advisory] pkg/noise/n%03d.go:4 | Remove redundant branch duplicate | Evidence: duplicate short | Rule: - | Boundary: -\n", i)
			continue
		}
		_, _ = fmt.Fprintf(&noise, "- [advisory] pkg/noise/n%03d.go:4 | Remove redundant branch %03d | Evidence: pkg/noise/n%03d.go:4 duplicate formatting evidence for %03d | Rule: - | Boundary: -\n", i, i, i, i)
	}
	reports := map[string]string{
		"simplification": noise.String(),
		"correctness": "## Findings\n" +
			"- [advisory] pkg/bug/bug.go:4 | Nil pointer dereference in Value | Evidence: pkg/bug/bug.go:4 dereferences nil pointer | Rule: - | Boundary: -\n" +
			"- [advisory] pkg/two/two.go:4 | Shared two-lens advisory | Evidence: pkg/two/two.go:4 shared evidence across lenses | Rule: - | Boundary: -\n",
		"standards": "## Findings\n" +
			"- [advisory] pkg/two/two.go:4 | Shared two-lens advisory | Evidence: pkg/two/two.go:4 shared evidence across lenses | Rule: - | Boundary: -\n",
	}
	sr := testutil.NewScriptedRunner()
	ticket05RegisterRoles(sr, reports)
	var mu sync.Mutex
	var prompts []string
	sr.OnRoleFunc("lead_reviewer", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		mu.Lock()
		prompts = append(prompts, req.Prompt)
		mu.Unlock()
		return protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}, nil
	})
	code, stdout, stderr := ticket05RunCLI(t, f, sr, nil, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d want 0 stderr=%s stdout=%s", code, stderr, stdout)
	}
	mu.Lock()
	joined := strings.Join(prompts, "\n")
	mu.Unlock()
	for _, marker := range []string{"Nil pointer dereference in Value", "Shared two-lens advisory"} {
		if !strings.Contains(joined, marker) {
			t.Errorf("Lead prompt missing protected advisory %q", marker)
		}
	}
	dropped := -1
	for _, evt := range readTelemetryEvents(t, f) {
		if evt.EventType == "runner_invocation" && evt.RunnerInvocation != nil &&
			evt.RunnerInvocation.Role == "lead_reviewer" && evt.RunnerInvocation.LeadAdvisoryDropped != nil {
			if *evt.RunnerInvocation.LeadAdvisoryDropped > dropped {
				dropped = *evt.RunnerInvocation.LeadAdvisoryDropped
			}
		}
	}
	if dropped != 80 {
		t.Fatalf("lead_advisory_dropped = %d, want 80", dropped)
	}
}

func TestSpec22Ticket05CLIMixedAnchorExemptionIsolation(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/t05mixed\n\ngo 1.24\n"))
	f.CommitAll("seed")
	f.WriteFile("pkg/a/a.go", []byte(ticket05GoFile(220)))
	f.WriteConfig("session:\n  shard_max_files: 200\nlenses:\n  security:\n    always: true\n    model: gemini-helium-high\n")
	f.WritePrecedent(memory.Precedent{
		ID: "exempt-45", Kind: protocol.PrecedentKindExemption,
		Scope: []string{"pkg/a/a.go"}, LineStart: 40, LineEnd: 50,
		Source: "test", CreatedAt: "2026-12-22", Body: "Lines 40-50 are exempt.",
	})
	sr := testutil.NewScriptedRunner()
	ticket05RegisterRoles(sr, map[string]string{
		"security":    "## Findings\n- [blocking] pkg/a/a.go:45 | Exempt local read | Evidence: pkg/a/a.go:45 opens trusted config | Rule: - | Boundary: -\n",
		"correctness": "## Findings\n- [blocking] pkg/a/a.go:180 | Real command injection | Evidence: pkg/a/a.go:180 executes untrusted command | Rule: - | Boundary: -\n",
	})
	var mu sync.Mutex
	var leadPrompt string
	sr.OnRoleFunc("lead_reviewer", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		mu.Lock()
		leadPrompt = req.Prompt
		mu.Unlock()
		payload := `{
			"new_findings": [
				{"lenses":["security"],"severity":"blocking","file":"pkg/a/a.go","start_line":45,"end_line":45,"title":"Exempt local read","summary":"s","evidence":"pkg/a/a.go:45 opens trusted config","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"},
				{"lenses":["correctness"],"severity":"blocking","file":"pkg/a/a.go","start_line":180,"end_line":180,"title":"Real command injection","summary":"s","evidence":"pkg/a/a.go:180 executes untrusted command","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"}
			],
			"suppressed_by_precedent": [
				{"precedent_id":"exempt-45","lens":"security","reason":"legacy exempt","file":"pkg/a/a.go","start_line":45,"end_line":45}
			]
		}`
		return protocol.RunResult{JSON: []byte(payload)}, nil
	})
	code, stdout, stderr := ticket05RunCLI(t, f, sr, nil, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d want 10 stderr=%s stdout=%s", code, stderr, stdout)
	}
	env := ticket05DecodeEnv(t, stdout)
	mu.Lock()
	prompt := leadPrompt
	mu.Unlock()
	if !strings.Contains(prompt, `exemptions="exempt-45"`) {
		t.Errorf("cluster header missing bound exemption precedent:\n%s", prompt)
	}
	if !strings.Contains(prompt, `anchor="pkg/a/a.go:45"`) || !strings.Contains(prompt, `anchor="pkg/a/a.go:180"`) {
		t.Errorf("mixed anchors must remain separate candidate clusters:\n%s", prompt)
	}
	if strings.Count(prompt, `exemptions="exempt-45"`) != 1 {
		t.Errorf("exemption should bind only the line45 cluster, got %d headers", strings.Count(prompt, `exemptions="exempt-45"`))
	}
	if len(env.Findings) != 1 || env.Findings[0].StartLine != 180 {
		t.Fatalf("findings = %+v, want only line180 blocking finding preserved", env.Findings)
	}
}

func ticket05StartStructuredRepo(t *testing.T, f *testutil.RepoFixture, leadCalls []string) (*testutil.ScriptedRunner, *ticket05FakeVerifier) {
	t.Helper()
	f.WriteFile("go.mod", []byte("module example.com/t05gate\n\ngo 1.24\n"))
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc A() int { return 1 }\n"))
	f.WriteFile("pkg/b/b.go", []byte(ticket05LongModuleFile("b", "B", "1")))
	f.CommitAll("seed")
	f.WriteFile("pkg/a/a.go", []byte(ticket05LongModuleFile("a", "A", "2")))
	f.WriteConfig("session:\n  heavy_rewrite_ratio: 1.0\n")
	sr := testutil.NewScriptedRunner()
	ticket05RegisterRoles(sr, nil)
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`)}})
	for i, js := range leadCalls {
		sr.OnRoleCall("lead_reviewer", i, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(js)}})
	}
	return sr, &ticket05FakeVerifier{}
}

func ticket05FixPayload(ids ...string) *protocol.ReplyPayload {
	responses := make([]protocol.FindingResponse, 0, len(ids))
	for _, id := range ids {
		responses = append(responses, protocol.FindingResponse{
			FindingID: id, Action: protocol.ReplyActionFix, Summary: "fixed",
			Verification: &protocol.VerificationEvidence{Command: "go test ./...", OutputSummary: "PASS"},
		})
	}
	return &protocol.ReplyPayload{Responses: responses}
}

func TestSpec22Ticket05CLIStructuredPackageGatingAndUnattributed(t *testing.T) {
	t.Run("pkg A fixed while pkg B fails partial and exits next verification packet", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		twoFindings := `{"new_findings":[
			{"lenses":["correctness"],"severity":"blocking","file":"pkg/a/a.go","start_line":3,"end_line":3,"title":"A bug","summary":"s","evidence":"pkg/a/a.go:3","rule_or_spec_ref":"","requires_verification":true,"verification_level":"existing_checks"},
			{"lenses":["correctness"],"severity":"blocking","file":"pkg/b/b.go","start_line":3,"end_line":3,"title":"B bug","summary":"s","evidence":"pkg/b/b.go:3","rule_or_spec_ref":"","requires_verification":true,"verification_level":"existing_checks"}
		],"suppressed_by_precedent":[]}`
		sr, verify := ticket05StartStructuredRepo(t, f, []string{
			twoFindings,
			`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"a fixed"},{"finding_id":"F-002","next_status":"fixed","reviewer_note":"b fixed"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`,
			`{"finding_updates":[{"finding_id":"F-002","next_status":"fixed","reviewer_note":"b fixed now"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`,
		})
		verify.replyResults = []reviewer.ReplyVerificationOutcome{
			ticket05FailedOutcome([]string{"pkg/a"}, []string{"pkg/b"}, false),
			ticket05PassedOutcome([]string{"pkg/b"}),
		}
		code, stdout, stderr := ticket05RunCLI(t, f, sr, verify, "start", "--json")
		if code != protocol.ExitChangesRequested {
			t.Fatalf("start exit=%d stderr=%s", code, stderr)
		}
		env := ticket05DecodeEnv(t, stdout)

		f.WriteFile("pkg/a/a.go", []byte(ticket05LongModuleFile("a", "A", "3")))
		f.WriteFile("pkg/b/b.go", []byte(ticket05LongModuleFile("b", "B", "3")))
		code, r2, stderr := ticket05Reply(t, f, sr, verify, env.SessionID, ticket05FixPayload("F-001", "F-002"))
		if code != protocol.ExitChangesRequested {
			t.Fatalf("round2 exit=%d want 10 stderr=%s", code, stderr)
		}
		if r2.Findings[0].Status != protocol.FindingStatusFixed {
			t.Fatalf("F-001 status=%s, want fixed (pkg/a scope passed)", r2.Findings[0].Status)
		}
		if r2.Findings[1].Status != protocol.FindingStatusPartial {
			t.Fatalf("F-002 status=%s, want partial (pkg/b scope failed)", r2.Findings[1].Status)
		}
		if r2.Findings[1].LastReviewerNote == nil || !strings.Contains(*r2.Findings[1].LastReviewerNote, "empirical sandbox test run failed") {
			t.Fatalf("F-002 note = %v, want empirical failure note", r2.Findings[1].LastReviewerNote)
		}
		if !r2.PendingEmpiricalFailure || r2.PendingEmpiricalFailureStrikes != 1 || !slices.Equal(r2.EmpiricalFailureTargets, []string{"pkg/b"}) {
			t.Fatalf("pending state = (%t, %v, %d), want (true, [pkg/b], 1)", r2.PendingEmpiricalFailure, r2.EmpiricalFailureTargets, r2.PendingEmpiricalFailureStrikes)
		}

		f.WriteFile("pkg/b/b.go", []byte(ticket05LongModuleFile("b", "B", "4")))
		code, r3, stderr := ticket05Reply(t, f, sr, verify, env.SessionID, ticket05FixPayload("F-002"))
		if code != protocol.ExitApproved || r3.SessionStatus != protocol.SessionStatusApproved {
			t.Fatalf("round3 exit=%d status=%s stderr=%s", code, r3.SessionStatus, stderr)
		}
		if r3.PendingEmpiricalFailure || r3.PendingEmpiricalFailureStrikes != 0 {
			t.Fatalf("pending state not cleared on green: %+v", r3)
		}
		leadReqs := sr.RequestsForRole("lead_reviewer")
		if len(leadReqs) < 3 {
			t.Fatalf("lead reviewer calls = %d, want >= 3", len(leadReqs))
		}
		if strings.Contains(leadReqs[2].Prompt, `verification_packet finding_id="F-001"`) {
			t.Fatalf("fixed F-001 must leave next round verification packets:\n%s", leadReqs[2].Prompt)
		}
	})

	t.Run("UnattributedFailure clamps even when target scope passed", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		oneFinding := `{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"pkg/a/a.go","start_line":3,"end_line":3,"title":"A bug","summary":"s","evidence":"pkg/a/a.go:3","rule_or_spec_ref":"","requires_verification":true,"verification_level":"existing_checks"}],"suppressed_by_precedent":[]}`
		sr, verify := ticket05StartStructuredRepo(t, f, []string{
			oneFinding,
			`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`,
		})
		verify.replyResults = []reviewer.ReplyVerificationOutcome{ticket05FailedOutcome([]string{"pkg/a"}, nil, true)}
		code, stdout, stderr := ticket05RunCLI(t, f, sr, verify, "start", "--json")
		if code != protocol.ExitChangesRequested {
			t.Fatalf("start exit=%d stderr=%s", code, stderr)
		}
		env := ticket05DecodeEnv(t, stdout)
		f.WriteFile("pkg/a/a.go", []byte(ticket05LongModuleFile("a", "A", "3")))
		code, r2, stderr := ticket05Reply(t, f, sr, verify, env.SessionID, ticket05FixPayload("F-001"))
		if code != protocol.ExitChangesRequested {
			t.Fatalf("reply exit=%d want 10 stderr=%s", code, stderr)
		}
		if r2.Findings[0].Status != protocol.FindingStatusPartial {
			t.Fatalf("F-001 status=%s, want partial under UnattributedFailure", r2.Findings[0].Status)
		}
		if !r2.PendingEmpiricalFailure || r2.PendingEmpiricalFailureStrikes != 1 {
			t.Fatalf("pending state = (%t,%d), want (true,1)", r2.PendingEmpiricalFailure, r2.PendingEmpiricalFailureStrikes)
		}
	})
}

func TestSpec22Ticket05CLIPendingEmpiricalFailureBypassPreventionAndDeadlockRecovery(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	oneFinding := `{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"pkg/a/a.go","start_line":3,"end_line":3,"title":"A bug","summary":"s","evidence":"pkg/a/a.go:3","rule_or_spec_ref":"","requires_verification":true,"verification_level":"existing_checks"}],"suppressed_by_precedent":[]}`
	sr, verify := ticket05StartStructuredRepo(t, f, []string{
		oneFinding,
		`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`,
	})
	verify.replyResults = []reviewer.ReplyVerificationOutcome{
		ticket05FailedOutcome([]string{"pkg/a"}, []string{"pkg/b"}, false),
		ticket05FailedOutcome(nil, []string{"pkg/b"}, false),
		ticket05FailedOutcome(nil, []string{"pkg/b"}, false),
		ticket05PassedOutcome([]string{"pkg/a", "pkg/b"}),
	}
	code, stdout, stderr := ticket05RunCLI(t, f, sr, verify, "start", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d stderr=%s", code, stderr)
	}
	env := ticket05DecodeEnv(t, stdout)

	// Round 2: all findings fixed by Lead while pkg/b tests fail -> ACTIVE exit 10, no fake green.
	f.WriteFile("pkg/a/a.go", []byte(ticket05LongModuleFile("a", "A", "3")))
	code, r2, stderr := ticket05Reply(t, f, sr, verify, env.SessionID, ticket05FixPayload("F-001"))
	if code != protocol.ExitChangesRequested || r2.SessionStatus != protocol.SessionStatusActive {
		t.Fatalf("round2 exit=%d status=%s stderr=%s", code, r2.SessionStatus, stderr)
	}
	leadCallsAfterStart := sr.CallCount("lead_reviewer")
	if !r2.PendingEmpiricalFailure || r2.PendingEmpiricalFailureStrikes != 1 || !slices.Equal(r2.EmpiricalFailureTargets, []string{"pkg/b"}) {
		t.Fatalf("round2 pending = (%t,%v,%d), want (true,[pkg/b],1)", r2.PendingEmpiricalFailure, r2.EmpiricalFailureTargets, r2.PendingEmpiricalFailureStrikes)
	}
	if !strings.Contains(r2.NextActionHint, `cr reply `+env.SessionID+` --input '{"responses":[]}'`) {
		t.Fatalf("next_action_hint missing empty-response recovery instruction: %q", r2.NextActionHint)
	}

	// Round 3: empty responses, zero code change -> forced sandbox re-verification, 0 LLM tokens, strike 2.
	code, r3, stderr := ticket05Reply(t, f, sr, verify, env.SessionID, &protocol.ReplyPayload{})
	if code != protocol.ExitChangesRequested || r3.SessionStatus != protocol.SessionStatusActive {
		t.Fatalf("round3 exit=%d status=%s stderr=%s", code, r3.SessionStatus, stderr)
	}
	if r3.PendingEmpiricalFailureStrikes != 2 {
		t.Fatalf("round3 strikes=%d, want 2", r3.PendingEmpiricalFailureStrikes)
	}
	if got := sr.CallCount("lead_reviewer"); got != leadCallsAfterStart {
		t.Fatalf("zero-delta pending re-verification must not call Lead LLM: calls=%d want=%d", got, leadCallsAfterStart)
	}
	if len(verify.replyRequests) != 2 || !slices.Contains(verify.replyRequests[1].TargetScopes, "pkg/b") {
		t.Fatalf("re-verification request targets=%v, want pkg/b", verify.replyRequests)
	}

	// Round 4: still unfixed -> strike 3 reaches StalledFixLimit -> ESCALATED exit 20.
	code, r4, stderr := ticket05Reply(t, f, sr, verify, env.SessionID, &protocol.ReplyPayload{})
	if code != protocol.ExitEscalated || r4.SessionStatus != protocol.SessionStatusEscalated {
		t.Fatalf("round4 exit=%d status=%s stderr=%s", code, r4.SessionStatus, stderr)
	}
	if r4.EscalationReason == nil || *r4.EscalationReason != protocol.EscalationReasonEmpiricalVerificationStalled {
		t.Fatalf("escalation_reason = %v, want empirical_verification_stalled", r4.EscalationReason)
	}
	if r4.Counts.BlockingEscalated != 0 || r4.Counts.BlockingOpen != 0 {
		t.Fatalf("counts = %+v, want zero blocking open/escalated", r4.Counts)
	}
	if r4.PendingEmpiricalFailureStrikes != 3 {
		t.Fatalf("round4 strikes=%d, want 3", r4.PendingEmpiricalFailureStrikes)
	}

	// Session-level resolve uphold without finding_id clears strikes and returns ACTIVE.
	code, stdout, stderr = ticket05RunCLI(t, f, sr, verify, "resolve", env.SessionID, "--action", "uphold", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("resolve uphold exit=%d want 10 stderr=%s stdout=%s", code, stderr, stdout)
	}
	upholdEnv := ticket05DecodeEnv(t, stdout)
	if upholdEnv.SessionStatus != protocol.SessionStatusActive || upholdEnv.EscalationReason != nil || upholdEnv.PendingEmpiricalFailureStrikes != 0 || !upholdEnv.PendingEmpiricalFailure {
		t.Fatalf("uphold env = status=%s reason=%v pending=%t strikes=%d", upholdEnv.SessionStatus, upholdEnv.EscalationReason, upholdEnv.PendingEmpiricalFailure, upholdEnv.PendingEmpiricalFailureStrikes)
	}

	// Round 5: green re-verification clears all three fields and converges APPROVED.
	code, r5, stderr := ticket05Reply(t, f, sr, verify, env.SessionID, &protocol.ReplyPayload{})
	if code != protocol.ExitApproved || r5.SessionStatus != protocol.SessionStatusApproved {
		t.Fatalf("round5 exit=%d status=%s stderr=%s", code, r5.SessionStatus, stderr)
	}
	if r5.PendingEmpiricalFailure || len(r5.EmpiricalFailureTargets) != 0 || r5.PendingEmpiricalFailureStrikes != 0 {
		t.Fatalf("pending fields not cleared on green: %+v", r5)
	}
	if got := sr.CallCount("lead_reviewer"); got != leadCallsAfterStart {
		t.Fatalf("green zero-delta re-verification must not call Lead LLM: calls=%d want=%d", got, leadCallsAfterStart)
	}
}

func ticket05SeedEmpiricalEscalated(t *testing.T, f *testutil.RepoFixture, sessionID string) {
	t.Helper()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	reason := protocol.EscalationReasonEmpiricalVerificationStalled
	state := &session.State{
		SchemaVersion:                  protocol.SchemaVersion,
		SessionID:                      sessionID,
		SessionStatus:                  protocol.SessionStatusEscalated,
		ExitCode:                       protocol.ExitEscalated,
		Round:                          4,
		BaseRef:                        "HEAD",
		BaseTreeSHA:                    strings.Repeat("a", 40),
		TreeSHA:                        strings.Repeat("b", 40),
		RoundTreeSHAs:                  []string{strings.Repeat("a", 40), strings.Repeat("b", 40)},
		EscalationReason:               &reason,
		PendingEmpiricalFailure:        true,
		EmpiricalFailureTargets:        []string{"pkg/b"},
		PendingEmpiricalFailureStrikes: 3,
		Findings: []protocol.Finding{{
			ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusFixed,
			File: "pkg/a/a.go", Title: "Already fixed",
		}},
		NextFindingSeq: 2,
		CreatedAt:      now.Add(-2 * time.Minute),
		UpdatedAt:      now,
	}
	if err := session.Save(f.OpenRepoRoot(), state); err != nil {
		t.Fatalf("save session: %v", err)
	}
}

func TestSpec22Ticket05CLISessionLevelResolveOverruleExemptAndIncrementalDelta(t *testing.T) {
	t.Run("overrule and exempt with note waive empirical failure and converge", func(t *testing.T) {
		for _, tc := range []struct {
			name, sessionID, action, note string
			wantCode                      int
		}{
			{name: "overrule", sessionID: "sess_20261229_01", action: "overrule", note: "waived by human", wantCode: protocol.ExitApproved},
			{name: "exempt", sessionID: "sess_20261229_02", action: "exempt", note: "waived by human", wantCode: protocol.ExitApproved},
			{name: "overrule requires note", sessionID: "sess_20261229_03", action: "overrule", note: "", wantCode: protocol.ExitRuntimeError},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := testutil.NewRepoFixture(t)
				ticket05SeedEmpiricalEscalated(t, f, tc.sessionID)
				sr := testutil.NewScriptedRunner()
				args := []string{"resolve", tc.sessionID, "--action", tc.action, "--json"}
				if tc.note != "" {
					args = append(args, "--note", tc.note)
				}
				code, stdout, stderr := ticket05RunCLI(t, f, sr, nil, args...)
				if code != tc.wantCode {
					t.Fatalf("resolve exit=%d want %d stderr=%s stdout=%s", code, tc.wantCode, stderr, stdout)
				}
				if tc.wantCode != protocol.ExitApproved {
					return
				}
				env := ticket05DecodeEnv(t, stdout)
				if env.SessionStatus != protocol.SessionStatusApproved || env.PendingEmpiricalFailure || len(env.EmpiricalFailureTargets) != 0 || env.PendingEmpiricalFailureStrikes != 0 || env.EscalationReason != nil {
					t.Fatalf("resolve env = %+v, want APPROVED with pending failure cleared", env)
				}
			})
		}
	})

	t.Run("pending failure with new DeltaDiff runs incremental review and converges", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		oneFinding := `{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"pkg/a/a.go","start_line":3,"end_line":3,"title":"A bug","summary":"s","evidence":"pkg/a/a.go:3","rule_or_spec_ref":"","requires_verification":true,"verification_level":"existing_checks"}],"suppressed_by_precedent":[]}`
		sr, verify := ticket05StartStructuredRepo(t, f, []string{
			oneFinding,
			`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`,
			`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`,
		})
		verify.replyResults = []reviewer.ReplyVerificationOutcome{
			ticket05FailedOutcome([]string{"pkg/a"}, []string{"pkg/b"}, false),
			ticket05PassedOutcome([]string{"pkg/a", "pkg/b"}),
		}
		code, stdout, stderr := ticket05RunCLI(t, f, sr, verify, "start", "--json")
		if code != protocol.ExitChangesRequested {
			t.Fatalf("start exit=%d stderr=%s", code, stderr)
		}
		env := ticket05DecodeEnv(t, stdout)
		f.WriteFile("pkg/a/a.go", []byte(ticket05LongModuleFile("a", "A", "3")))
		code, r2, stderr := ticket05Reply(t, f, sr, verify, env.SessionID, ticket05FixPayload("F-001"))
		if code != protocol.ExitChangesRequested || !r2.PendingEmpiricalFailure {
			t.Fatalf("round2 exit=%d pending=%t stderr=%s", code, r2.PendingEmpiricalFailure, stderr)
		}
		beforeLead := sr.CallCount("lead_reviewer")

		f.WriteFile("pkg/b/b.go", []byte(ticket05LongModuleFile("b", "B", "9")))
		code, r3, stderr := ticket05Reply(t, f, sr, verify, env.SessionID, &protocol.ReplyPayload{})
		if code != protocol.ExitApproved || r3.SessionStatus != protocol.SessionStatusApproved {
			t.Fatalf("round3 exit=%d status=%s stderr=%s", code, r3.SessionStatus, stderr)
		}
		if got := sr.CallCount("lead_reviewer"); got != beforeLead+1 {
			t.Fatalf("new DeltaDiff pending reply must run incremental Lead review: calls=%d want=%d", got, beforeLead+1)
		}
		if len(verify.replyRequests) != 2 || !slices.Contains(verify.replyRequests[1].TargetScopes, "pkg/b") {
			t.Fatalf("re-verification targets=%v, want pkg/b", verify.replyRequests)
		}
	})
}
