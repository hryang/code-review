package cli

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func spec22LensRunner() *testutil.ScriptedRunner {
	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nNo issues found.\n"}})
	}
	return sr
}

func spec22EventTokenSums(events []telemetry.Event, sessionID string) (in, out int64) {
	for i := range events {
		ev := &events[i]
		if ev.EventType != telemetry.EventTypeRunnerInvocation || ev.SessionID != sessionID || ev.RunnerInvocation == nil {
			continue
		}
		if ev.RunnerInvocation.InputTokens != nil {
			in += *ev.RunnerInvocation.InputTokens
		}
		if ev.RunnerInvocation.OutputTokens != nil {
			out += *ev.RunnerInvocation.OutputTokens
		}
	}
	return in, out
}

func TestSpec22FailedReplyPersistsConsumedTokensLedger(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc A() int {\n\treturn 1\n}\n"))
	f.CommitAll("seed token ledger")
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc A() int {\n\treturn 2\n}\n"))

	sr := spec22LensRunner()
	round1JSON := `{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"pkg/a/a.go","start_line":4,"end_line":4,"title":"A bug","summary":"s","evidence":"pkg/a/a.go:4","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"}],"suppressed_by_precedent":[]}`
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(round1JSON), Tokens: protocol.TokenUsage{InputTokens: 100, OutputTokens: 10}}})
	sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{Result: protocol.RunResult{Tokens: protocol.TokenUsage{InputTokens: 700, OutputTokens: 30}}, Err: errors.New("lead batch failed")})
	sr.OnRoleCall("lead_reviewer", 2, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`), Tokens: protocol.TokenUsage{InputTokens: 50, OutputTokens: 5}}})

	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var startEnv protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &startEnv); err != nil {
		t.Fatalf("decode start env: %v", err)
	}
	payloadPath := replyPayloadFile(t, protocol.ReplyPayload{Responses: []protocol.FindingResponse{fixedFix("F-001")}})
	code, _, _ = runSpec15CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitRuntimeError {
		t.Fatalf("failed round 2 exit=%d, want 1", code)
	}
	sumIn, sumOut := spec22EventTokenSums(readTelemetryEvents(t, f), startEnv.SessionID)
	state, err := session.Load(f.OpenRepoRoot(), startEnv.SessionID)
	if err != nil {
		t.Fatalf("load session after failed reply: %v", err)
	}
	if state.CumulativeInputTokens != sumIn || state.CumulativeOutputTokens != sumOut {
		t.Fatalf("after failed reply cumulative tokens=(%d,%d), events sum=(%d,%d)", state.CumulativeInputTokens, state.CumulativeOutputTokens, sumIn, sumOut)
	}
	if sumIn != 800 || sumOut != 40 {
		t.Fatalf("failed reply tokens not recorded in events: (%d,%d), want (800,40)", sumIn, sumOut)
	}
	if state.Round != 1 || state.Findings[0].Status != protocol.FindingStatusOpen {
		t.Fatalf("failed reply must not commit non-token round mutations: round=%d status=%s", state.Round, state.Findings[0].Status)
	}

	code, stdout, stderr = runSpec15CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("recovered reply exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	events := readTelemetryEvents(t, f)
	sumIn, sumOut = spec22EventTokenSums(events, startEnv.SessionID)
	outcomes := readTelemetryOutcomes(t, f)
	if len(outcomes) != 1 || outcomes[0].TotalInputTokens != sumIn || outcomes[0].TotalOutputTokens != sumOut {
		t.Fatalf("outcome tokens = %+v, events sum=(%d,%d)", outcomes, sumIn, sumOut)
	}
	state, err = session.Load(f.OpenRepoRoot(), startEnv.SessionID)
	if err != nil {
		t.Fatalf("load final session: %v", err)
	}
	if state.CumulativeInputTokens != sumIn || state.CumulativeOutputTokens != sumOut {
		t.Fatalf("final state cumulative=(%d,%d), events sum=(%d,%d)", state.CumulativeInputTokens, state.CumulativeOutputTokens, sumIn, sumOut)
	}
}

func TestSpec22FailedFinalSweepPersistsConsumedTokensLedger(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("rewrite.go", []byte("a\nb\nc\nd\ne\n"))
	f.CommitAll("seed final sweep ledger")
	f.WriteConfig("session:\n  heavy_rewrite_ratio: 0.2\n")
	f.WriteFile("rewrite.go", []byte("A\nB\nC\nd\ne\n"))

	sr := spec22LensRunner()
	round1JSON := `{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"rewrite.go","start_line":1,"end_line":1,"title":"B1","summary":"s","evidence":"rewrite.go:1","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"}],"suppressed_by_precedent":[]}`
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(round1JSON), Tokens: protocol.TokenUsage{InputTokens: 10, OutputTokens: 2}}})
	sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`), Tokens: protocol.TokenUsage{InputTokens: 100, OutputTokens: 10}}})
	sr.OnRoleCall("lead_reviewer", 2, testutil.ScriptedResponse{Result: protocol.RunResult{Tokens: protocol.TokenUsage{InputTokens: 900, OutputTokens: 40}}, Err: errors.New("final sweep failed")})
	sr.OnRoleCall("lead_reviewer", 3, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`), Tokens: protocol.TokenUsage{InputTokens: 20, OutputTokens: 4}}})
	sr.OnRoleCall("lead_reviewer", 4, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`), Tokens: protocol.TokenUsage{InputTokens: 30, OutputTokens: 6}}})

	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var startEnv protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &startEnv); err != nil {
		t.Fatalf("decode start env: %v", err)
	}
	f.WriteFile("rewrite.go", []byte("A\nB\nD\nE\ne\n"))
	payloadPath := replyPayloadFile(t, protocol.ReplyPayload{Responses: []protocol.FindingResponse{fixedFix("F-001")}})
	code, _, _ = runSpec15CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitRuntimeError {
		t.Fatalf("failed final sweep exit=%d, want 1", code)
	}
	sumIn, sumOut := spec22EventTokenSums(readTelemetryEvents(t, f), startEnv.SessionID)
	state, err := session.Load(f.OpenRepoRoot(), startEnv.SessionID)
	if err != nil {
		t.Fatalf("load after failed final sweep: %v", err)
	}
	if state.CumulativeInputTokens != sumIn || state.CumulativeOutputTokens != sumOut {
		t.Fatalf("after failed final sweep cumulative=(%d,%d), events sum=(%d,%d)", state.CumulativeInputTokens, state.CumulativeOutputTokens, sumIn, sumOut)
	}
	if sumIn != 1010 || sumOut != 52 {
		t.Fatalf("events after failed final sweep=(%d,%d), want (1010,52)", sumIn, sumOut)
	}

	code, stdout, stderr = runSpec15CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("recovered final sweep reply exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	events := readTelemetryEvents(t, f)
	sumIn, sumOut = spec22EventTokenSums(events, startEnv.SessionID)
	outcomes := readTelemetryOutcomes(t, f)
	if len(outcomes) != 1 || outcomes[0].TotalInputTokens != sumIn || outcomes[0].TotalOutputTokens != sumOut {
		t.Fatalf("outcome tokens = %+v, events sum=(%d,%d)", outcomes, sumIn, sumOut)
	}
}

func TestSpec22EnvUnavailableDoesNotCreatePendingEmpiricalFailure(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	lead := `{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"pkg/a/a.go","start_line":3,"end_line":3,"title":"A bug","summary":"s","evidence":"pkg/a/a.go:3","rule_or_spec_ref":"","requires_verification":true,"verification_level":"existing_checks"}],"suppressed_by_precedent":[]}`
	sr, verify := ticket05StartStructuredRepo(t, f, []string{
		lead,
		`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`,
	})
	verify.replyResults = []reviewer.ReplyVerificationOutcome{{
		Status:         reviewer.ReplyVerifyEnvUnavailable,
		EnvUnavailable: true,
		Reason:         "sandbox probe unavailable",
	}}
	code, stdout, stderr := ticket05RunCLI(t, f, sr, verify, "start", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d stderr=%s", code, stderr)
	}
	env := ticket05DecodeEnv(t, stdout)
	f.WriteFile("pkg/a/a.go", []byte(ticket05LongModuleFile("a", "A", "4")))
	code, r2, stderr := ticket05Reply(t, f, sr, verify, env.SessionID, ticket05FixPayload("F-001"))
	if code != protocol.ExitChangesRequested {
		t.Fatalf("round2 exit=%d stderr=%s", code, stderr)
	}
	if r2.PendingEmpiricalFailure || r2.PendingEmpiricalFailureStrikes != 0 {
		t.Fatalf("env_unavailable must not create pending empirical failure: pending=%t strikes=%d", r2.PendingEmpiricalFailure, r2.PendingEmpiricalFailureStrikes)
	}
	foundWarning := false
	for _, w := range r2.Warnings {
		if w.Code == protocol.WarningVerificationEnvUnavailable {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("round2 warnings missing verification_env_unavailable: %+v", r2.Warnings)
	}
}

func TestSpec22PendingUnattributedSkippedVerificationEscalates(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	lead := `{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"pkg/a/a.go","start_line":3,"end_line":3,"title":"A bug","summary":"s","evidence":"pkg/a/a.go:3","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"}],"suppressed_by_precedent":[]}`
	sr, verify := ticket05StartStructuredRepo(t, f, []string{lead})
	code, stdout, stderr := ticket05RunCLI(t, f, sr, verify, "start", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d stderr=%s", code, stderr)
	}
	env := ticket05DecodeEnv(t, stdout)
	state, err := session.Load(f.OpenRepoRoot(), env.SessionID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	state.Findings = nil
	state.PendingEmpiricalFailure = true
	state.EmpiricalFailureTargets = []string{"unattributed"}
	state.PendingEmpiricalFailureStrikes = 0
	if err := session.Save(f.OpenRepoRoot(), state); err != nil {
		t.Fatalf("save seeded pending state: %v", err)
	}
	verify.replyResults = []reviewer.ReplyVerificationOutcome{
		{Status: reviewer.ReplyVerifySkipped},
		{Status: reviewer.ReplyVerifySkipped},
		{Status: reviewer.ReplyVerifySkipped},
	}
	code, r2, stderr := ticket05Reply(t, f, sr, verify, env.SessionID, &protocol.ReplyPayload{})
	if code != protocol.ExitChangesRequested || !r2.PendingEmpiricalFailure || r2.PendingEmpiricalFailureStrikes != 1 {
		t.Fatalf("first skipped re-verification must advance strike: exit=%d pending=%t strikes=%d stderr=%s", code, r2.PendingEmpiricalFailure, r2.PendingEmpiricalFailureStrikes, stderr)
	}
	code, r3, stderr := ticket05Reply(t, f, sr, verify, env.SessionID, &protocol.ReplyPayload{})
	if code != protocol.ExitChangesRequested || r3.PendingEmpiricalFailureStrikes != 2 {
		t.Fatalf("second skipped re-verification strikes=%d exit=%d stderr=%s", r3.PendingEmpiricalFailureStrikes, code, stderr)
	}
	code, r4, stderr := ticket05Reply(t, f, sr, verify, env.SessionID, &protocol.ReplyPayload{})
	if code != protocol.ExitEscalated || r4.SessionStatus != protocol.SessionStatusEscalated || r4.EscalationReason == nil ||
		*r4.EscalationReason != protocol.EscalationReasonEmpiricalVerificationStalled {
		t.Fatalf("third skipped re-verification must escalate: exit=%d status=%s reason=%v stderr=%s", code, r4.SessionStatus, r4.EscalationReason, stderr)
	}
	if !slices.Equal(r4.EmpiricalFailureTargets, []string{"unattributed"}) {
		t.Fatalf("targets = %v, want [unattributed]", r4.EmpiricalFailureTargets)
	}
}

func TestSpec22TimeoutZeroToolRetryUnifiedAcrossSkillLenses(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\nKeep functions small.\n"))
	f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
	f.CommitAll("base")
	f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 2 }\n"))

	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "architecture", "simplification", "security", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nNo issues found.\n"}})
	}
	standardsCalls := 0
	sr.OnRoleFunc("standards", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		standardsCalls++
		if standardsCalls == 1 {
			return protocol.RunResult{Tokens: protocol.TokenUsage{InputTokens: 40, OutputTokens: 5}}, runner.ErrTimeout
		}
		if !req.DisableTools || req.Effort != protocol.ReasoningEffortMedium || req.MaxTurns != 1 {
			t.Errorf("standards timeout retry DisableTools=%t Effort=%q MaxTurns=%d, want true/medium/1", req.DisableTools, req.Effort, req.MaxTurns)
		}
		return protocol.RunResult{Output: "## standards\nRecovered after timeout.\n"}, nil
	})
	correctnessCalls := 0
	sr.OnRoleFunc("correctness", func(_ context.Context, _ protocol.RunRequest, _ int) (protocol.RunResult, error) {
		correctnessCalls++
		return protocol.RunResult{}, errors.New("permission denied")
	})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}})

	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	if standardsCalls != 2 {
		t.Fatalf("standards timeout calls=%d, want 2 (one unified retry)", standardsCalls)
	}
	if correctnessCalls != 1 {
		t.Fatalf("non-retryable correctness error calls=%d, want 1 (no double retry)", correctnessCalls)
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("decode env: %v", err)
	}
	if !hasWarningCode(env.Warnings, protocol.WarningLensTimeout) {
		t.Fatalf("expected lens_timeout warning, got %+v", env.Warnings)
	}
	events := readRunnerEvents(t, f.RepoStateDir()+"/stats/"+telemetry.EventsFileName, "standards")
	if len(events) != 2 || events[0].Status != string(telemetry.RunnerStatusTimeout) || events[1].SkipOrErrorCode != "zero_tool_retry_ok" {
		t.Fatalf("standards timeout retry events = %+v", events)
	}
	leadReqs := sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) == 0 || !strings.Contains(leadReqs[0].Prompt, `unverified_retry="true"`) {
		t.Fatalf("lead prompt missing unverified_retry marker for recovered lens")
	}
}
