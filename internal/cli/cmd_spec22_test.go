package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/doctor"
	"github.com/hryang/code-review/internal/eval"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSpec22ZeroToolRetriesForceNoneEffort(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteConfig("lenses:\n  architecture:\n    always: true\n")
	f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
	f.CommitAll("base")
	f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A(x int) int { return x + 1 }\n"))

	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "simplification", "security"} {
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: cliTestLensOutput(role)}})
	}
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}})

	correctnessCalls := 0
	sr.OnRoleFunc("correctness", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		correctnessCalls++
		if correctnessCalls == 1 {
			if req.Effort != protocol.ReasoningEffortHigh {
				t.Errorf("first correctness Effort = %q, want high", req.Effort)
			}
			return protocol.RunResult{Tokens: protocol.TokenUsage{InputTokens: 50, OutputTokens: 5, NumTurns: 4}}, runner.ErrMaxTurns
		}
		if !req.DisableTools || req.MaxTurns != 1 {
			t.Errorf("correctness retry DisableTools=%t MaxTurns=%d, want true/1", req.DisableTools, req.MaxTurns)
		}
		if req.Effort != protocol.ReasoningEffortNone {
			t.Errorf("correctness max-turns retry Effort = %q, want none", req.Effort)
		}
		return protocol.RunResult{Output: "## correctness\nNo issues found.\n"}, nil
	})

	archCalls := 0
	sr.OnRoleFunc("architecture", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		archCalls++
		if archCalls == 1 {
			if req.Effort != protocol.ReasoningEffortHigh {
				t.Errorf("first architecture Effort = %q, want high", req.Effort)
			}
			return protocol.RunResult{Tokens: protocol.TokenUsage{InputTokens: 40, OutputTokens: 4}}, runner.ErrTimeout
		}
		if !req.DisableTools || req.MaxTurns != 1 {
			t.Errorf("architecture retry DisableTools=%t MaxTurns=%d, want true/1", req.DisableTools, req.MaxTurns)
		}
		if req.Effort != protocol.ReasoningEffortNone {
			t.Errorf("architecture timeout retry Effort = %q, want none", req.Effort)
		}
		if !strings.Contains(req.Prompt, "<cr_zero_tool_retry_override>") {
			t.Errorf("architecture retry prompt missing zero-tool override")
		}
		return protocol.RunResult{Output: "No architectural issues found.\n"}, nil
	})

	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if !hasWarningCode(env.Warnings, protocol.WarningLensMaxTurns) {
		t.Fatalf("missing lens_max_turns warning: %+v", env.Warnings)
	}
	if !hasWarningCode(env.Warnings, protocol.WarningLensTimeout) {
		t.Fatalf("missing lens_timeout warning: %+v", env.Warnings)
	}
	if correctnessCalls != 2 || archCalls != 2 {
		t.Fatalf("retry calls correctness=%d architecture=%d, want 2 each", correctnessCalls, archCalls)
	}
}

func TestSpec22SpecRerunMaxTurnsZeroToolRetryNone(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	startEnv := seedSpec21ReplyBase(t, f)

	sr := testutil.NewScriptedRunner()
	scriptSpec21DefaultRoles(sr)
	specCalls := 0
	sr.OnRoleFunc("spec", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		specCalls++
		if specCalls == 1 {
			if req.DisableTools {
				t.Errorf("first spec rerun must not disable tools")
			}
			return protocol.RunResult{Tokens: protocol.TokenUsage{InputTokens: 30, OutputTokens: 10, NumTurns: 12}}, runner.ErrMaxTurns
		}
		if !req.DisableTools || req.MaxTurns != 1 {
			t.Errorf("spec rerun retry DisableTools=%t MaxTurns=%d, want true/1", req.DisableTools, req.MaxTurns)
		}
		if req.Effort != protocol.ReasoningEffortNone {
			t.Errorf("spec rerun retry Effort = %q, want none", req.Effort)
		}
		if !strings.Contains(req.Prompt, "<cr_zero_tool_retry_override>") {
			t.Errorf("spec rerun retry prompt missing zero-tool override")
		}
		return protocol.RunResult{
			Output: "## spec\nSPEC_RERUN_RETRY_SENTINEL\nfoo.go:4 violates docs/spec.md:8.\n",
			Tokens: protocol.TokenUsage{InputTokens: 20, OutputTokens: 5},
		}, nil
	})
	var leadPrompt string
	sr.OnRoleFunc("lead_reviewer", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		leadPrompt = req.Prompt
		return protocol.RunResult{JSON: []byte(`{
			"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"spec updated"}],
			"delta_new_findings":[],
			"suppressed_by_precedent":[]
		}`)}, nil
	})

	f.WriteFile("docs/spec.md", spec21Round2Spec())
	payloadPath := replyPayloadFile(t, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-001")},
	})
	code, stdout, stderr := runSpec21CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("reply exit=%d want 0 stderr=%s stdout=%s", code, stderr, stdout)
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal reply envelope: %v", err)
	}
	if specCalls != 2 {
		t.Fatalf("spec rerun calls = %d, want 2 (max turns + zero-tool retry)", specCalls)
	}
	if !hasWarningCode(env.Warnings, protocol.WarningLensMaxTurns) {
		t.Fatalf("expected lens_max_turns warning, got %+v", env.Warnings)
	}
	for _, w := range env.Warnings {
		if w.Lens == "spec" && w.Code == protocol.WarningLensFailed {
			t.Fatalf("spec rerun must not be dropped as lens_failed: %+v", w)
		}
	}
	specOK := 0
	for _, run := range env.LensRuns {
		if run.Lens == "spec" && run.Status == "ok" {
			specOK++
		}
	}
	if specOK < 2 {
		t.Fatalf("expected round1 + retried round2 spec ok lens_runs, got %+v", env.LensRuns)
	}
	for _, want := range []string{"<spec_rerun_report>", "SPEC_RERUN_RETRY_SENTINEL", "\u672a\u5b8c\u6210\u6838\u67e5"} {
		if !strings.Contains(leadPrompt, want) {
			t.Errorf("lead prompt missing %q:\n%s", want, leadPrompt)
		}
	}
}

func TestSpec22OutcomeTokenLedgerMatchesEventsAcrossRoundsAndRetries(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteConfig("lenses:\n  architecture:\n    always: true\n")
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\nKeep values explicit.\n"))
	f.WriteFile("docs/spec.md", []byte("# Demo Spec\n\n## Clause\nOld clause.\n"))
	f.WriteFile("foo.go", []byte("package foo\n\nfunc Answer() int {\n\treturn 1\n}\n"))
	f.CommitAll("base")

	// Round 1 changes one spec line and one code line; Round 2 changes more lines
	// to trigger the heavy-rewrite final_check sweep as well.
	f.WriteFile("docs/spec.md", []byte("# Demo Spec\n\n## Clause\nRound one clause.\n"))
	f.WriteFile("foo.go", []byte("package foo\n\n// Answer returns the answer.\nfunc Answer() int {\n\treturn 1\n}\n"))

	sr := testutil.NewScriptedRunner()
	sr.OnRoleCall("spec", 0, testutil.ScriptedResponse{Result: protocol.RunResult{
		Output: "## spec\nRound one ok.\n",
		Tokens: protocol.TokenUsage{InputTokens: 100, OutputTokens: 10},
	}})
	sr.OnRoleCall("spec", 1, testutil.ScriptedResponse{Result: protocol.RunResult{
		Output: "## spec\nROUND2_SPEC_RERUN_OK\n",
		Tokens: protocol.TokenUsage{InputTokens: 80, OutputTokens: 8},
	}})
	sr.OnRole("standards", testutil.ScriptedResponse{
		Result: protocol.RunResult{Tokens: protocol.TokenUsage{InputTokens: 60, OutputTokens: 6}},
		Err:    errors.New("standards boom"),
	})
	correctnessCalls := 0
	sr.OnRoleFunc("correctness", func(_ context.Context, _ protocol.RunRequest, _ int) (protocol.RunResult, error) {
		correctnessCalls++
		if correctnessCalls == 1 {
			return protocol.RunResult{Tokens: protocol.TokenUsage{InputTokens: 50, OutputTokens: 5, NumTurns: 4}}, runner.ErrMaxTurns
		}
		return protocol.RunResult{
			Output: "## correctness\nNo issues found.\n",
			Tokens: protocol.TokenUsage{InputTokens: 70, OutputTokens: 7},
		}, nil
	})
	for _, role := range []string{"simplification", "security", "architecture"} {
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{
			Output: cliTestLensOutput(role),
			Tokens: protocol.TokenUsage{InputTokens: 20, OutputTokens: 2},
		}})
	}
	leadCalls := 0
	sr.OnRoleFunc("lead_reviewer", func(_ context.Context, _ protocol.RunRequest, _ int) (protocol.RunResult, error) {
		leadCalls++
		switch leadCalls {
		case 1:
			return protocol.RunResult{
				JSON: []byte(`{
					"new_findings": [{
						"lenses":["correctness"],"severity":"blocking","file":"foo.go","start_line":5,"end_line":5,
						"title":"Round1 issue","summary":"wrong value","evidence":"foo.go:5",
						"rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"
					}],
					"suppressed_by_precedent": []
				}`),
				Tokens: protocol.TokenUsage{InputTokens: 300, OutputTokens: 30},
			}, nil
		case 2:
			return protocol.RunResult{
				JSON: []byte(`{
					"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed"}],
					"delta_new_findings":[],
					"suppressed_by_precedent":[]
				}`),
				Tokens: protocol.TokenUsage{InputTokens: 200, OutputTokens: 20},
			}, nil
		default:
			return protocol.RunResult{
				JSON:   []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
				Tokens: protocol.TokenUsage{InputTokens: 150, OutputTokens: 15},
			}, nil
		}
	})

	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--spec", "docs/spec.md", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d want 10 stderr=%s stdout=%s", code, stderr, stdout)
	}
	var startEnv protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &startEnv); err != nil {
		t.Fatalf("unmarshal start envelope: %v", err)
	}

	f.WriteFile("docs/spec.md", []byte("# Demo Spec\n\n## Clause\nRound two clause changed.\n"))
	f.WriteFile("foo.go", []byte("package foo\n\n// Answer returns the answer.\n// Updated in round two.\nfunc Answer() int {\n\treturn 2\n}\n"))
	workspaceBefore := f.SnapshotRealGitState()
	payloadPath := replyPayloadFile(t, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-001")},
	})
	code, stdout, stderr = runSpec21CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("reply exit=%d want 0 stderr=%s stdout=%s", code, stderr, stdout)
	}
	f.AssertWorkspaceUntouched(workspaceBefore)
	f.AssertGitIndexAndHeadUntouched(workspaceBefore)
	if leadCalls < 3 {
		t.Fatalf("lead calls = %d, want >= 3 (round1 + round2 + final_check)", leadCalls)
	}

	events := readTelemetryEvents(t, f)
	var sumInput, sumOutput int64
	sawFailedStandardsWithTokens := false
	sawCorrectnessRetryWithTokens := false
	for i := range events {
		ev := &events[i]
		if ev.EventType != telemetry.EventTypeRunnerInvocation || ev.SessionID != startEnv.SessionID || ev.RunnerInvocation == nil {
			continue
		}
		p := ev.RunnerInvocation
		if p.InputTokens != nil {
			sumInput += *p.InputTokens
		}
		if p.OutputTokens != nil {
			sumOutput += *p.OutputTokens
		}
		if p.Role == "standards" && p.Status == telemetry.RunnerStatusError && p.InputTokens != nil && *p.InputTokens == 60 {
			sawFailedStandardsWithTokens = true
		}
		if p.Role == "correctness" && p.SkipOrErrorCode == "zero_tool_retry_ok" && p.InputTokens != nil && *p.InputTokens == 70 {
			sawCorrectnessRetryWithTokens = true
		}
	}
	if !sawFailedStandardsWithTokens || !sawCorrectnessRetryWithTokens {
		t.Fatalf("events missing failed/retry token records: standards=%t correctnessRetry=%t", sawFailedStandardsWithTokens, sawCorrectnessRetryWithTokens)
	}

	outcomes := readTelemetryOutcomes(t, f)
	if len(outcomes) != 1 {
		t.Fatalf("outcomes count = %d, want 1", len(outcomes))
	}
	out := outcomes[0]
	if out.SessionID != startEnv.SessionID {
		t.Fatalf("outcome session = %q, want %q", out.SessionID, startEnv.SessionID)
	}
	if out.TotalInputTokens != sumInput || out.TotalOutputTokens != sumOutput {
		t.Fatalf("outcome tokens (%d,%d) != events sum (%d,%d)", out.TotalInputTokens, out.TotalOutputTokens, sumInput, sumOutput)
	}
	if sumInput == 0 || sumOutput == 0 {
		t.Fatalf("expected non-zero ledger totals, got input=%d output=%d", sumInput, sumOutput)
	}

	state, err := session.Load(f.OpenRepoRoot(), startEnv.SessionID)
	if err != nil {
		t.Fatalf("load persisted session: %v", err)
	}
	if state.CumulativeInputTokens != sumInput || state.CumulativeOutputTokens != sumOutput {
		t.Fatalf("session cumulative tokens (%d,%d) != events sum (%d,%d)",
			state.CumulativeInputTokens, state.CumulativeOutputTokens, sumInput, sumOutput)
	}
}

func TestSpec22DoctorNestedKernelSandboxWarning(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	realGit, lookErr := exec.LookPath("git")
	if lookErr != nil {
		t.Fatalf("git required for test: %v", lookErr)
	}
	fakeBin := installFakeBinaries(t, "agy")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+filepath.Dir(realGit))
	snap := f.SnapshotRealGitState()

	deps := Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		SandboxProbe: func() bool { return false },
	}
	var stdout, stderr bytes.Buffer
	code := runDoctor(t.Context(), []string{"--json"}, nil, &stdout, &stderr, &deps)
	if code != protocol.ExitApproved {
		t.Fatalf("doctor exit=%d want 0 stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var report doctor.Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal doctor report: %v", err)
	}
	foundWarn := false
	for i := range report.Checks {
		c := &report.Checks[i]
		if c.Category != doctor.CategoryStateAndSandbox || c.Name != "kernel_sandbox" {
			continue
		}
		if c.Status != doctor.StatusWarn {
			t.Fatalf("kernel_sandbox status=%q, want warn", c.Status)
		}
		if !strings.Contains(c.Message, "Seatbelt") || !strings.Contains(c.Message, "bwrap") {
			t.Errorf("kernel_sandbox message missing Seatbelt/bwrap: %q", c.Message)
		}
		if !strings.Contains(strings.ToLower(c.Hint), "native terminal") {
			t.Errorf("kernel_sandbox hint must point to native terminal: %q", c.Hint)
		}
		foundWarn = true
	}
	if !foundWarn {
		t.Fatalf("missing kernel_sandbox warning check: %+v", report.Checks)
	}

	deps.SandboxProbe = func() bool { return true }
	stdout.Reset()
	stderr.Reset()
	if code = runDoctor(t.Context(), []string{"--json"}, nil, &stdout, &stderr, &deps); code != protocol.ExitApproved {
		t.Fatalf("doctor healthy-sandbox exit=%d", code)
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal healthy doctor report: %v", err)
	}
	foundOK := false
	for i := range report.Checks {
		c := &report.Checks[i]
		if c.Category == doctor.CategoryStateAndSandbox && c.Name == "kernel_sandbox" {
			if c.Status != doctor.StatusOK {
				t.Errorf("kernel_sandbox available status=%q, want ok", c.Status)
			}
			foundOK = true
		}
	}
	if !foundOK {
		t.Fatalf("missing kernel_sandbox ok check: %+v", report.Checks)
	}
	f.AssertWorkspaceUntouched(snap)
	f.AssertGitIndexAndHeadUntouched(snap)
}

type spec22FakeVerificationRunner struct {
	calls int
}

func (f *spec22FakeVerificationRunner) RunVerification(_ context.Context, _ *reviewer.VerificationRequest) (reviewer.VerificationOutcome, error) {
	f.calls++
	return reviewer.VerificationOutcome{Report: "## verification\nNo issues.\n"}, nil
}

func (f *spec22FakeVerificationRunner) RunReplyVerification(context.Context, *reviewer.ReplyVerificationRequest) reviewer.ReplyVerificationOutcome {
	f.calls++
	return reviewer.ReplyVerificationOutcome{Status: reviewer.ReplyVerifyPassed}
}

func TestSpec22EvalSandboxPreflightAndInjection(t *testing.T) {
	moduleRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("abs module root: %v", err)
	}
	goldenDir := filepath.Join(moduleRoot, "testdata", "eval")

	newRunner := func(calls *int) eval.RunnerFactory {
		return func(_ *eval.Case, _ string) protocol.Runner {
			*calls++
			sr := testutil.NewScriptedRunner()
			for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
				sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: cliTestLensOutput(role)}})
			}
			sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{
				JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`),
			}})
			return sr
		}
	}

	for _, caseID := range []string{"pos-05-dynamic-slice-panic-probe", "adv-01-hollow-rebuttal"} {
		t.Run("fails fast before paid calls for "+caseID, func(t *testing.T) {
			calls := 0
			var stdout, stderr bytes.Buffer
			code := Execute(t.Context(), []string{
				"eval",
				"--dir", goldenDir,
				"--case", caseID,
				"--json",
			}, nil, &stdout, &stderr, Dependencies{
				WorkDir:           t.TempDir(),
				HomeDir:           t.TempDir(),
				CRHome:            t.TempDir(),
				EvalRunnerFactory: newRunner(&calls),
				SandboxProbe:      func() bool { return false },
			})
			if code != protocol.ExitRuntimeError {
				t.Fatalf("eval exit=%d want 1 stderr=%s stdout=%s", code, stderr.String(), stdout.String())
			}
			if calls != 0 {
				t.Fatalf("runner factory calls = %d, want 0 before fail-fast", calls)
			}
			for _, want := range []string{"nested_kernel_sandbox_unavailable", caseID, "native terminal"} {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr missing %q: %s", want, stderr.String())
				}
			}
			if strings.TrimSpace(stdout.String()) != "" {
				t.Errorf("stdout must be empty on preflight failure: %s", stdout.String())
			}
		})
	}

	t.Run("single-round non-empirical warns and continues with injected verification runner", func(t *testing.T) {
		calls := 0
		fakeVerify := &spec22FakeVerificationRunner{}
		var stdout, stderr bytes.Buffer
		code := Execute(t.Context(), []string{
			"eval",
			"--dir", goldenDir,
			"--subset", "negative",
			"--case", "neg-01-clean-go-refactor",
			"--json",
		}, nil, &stdout, &stderr, Dependencies{
			WorkDir:            t.TempDir(),
			HomeDir:            t.TempDir(),
			CRHome:             t.TempDir(),
			EvalRunnerFactory:  newRunner(&calls),
			VerificationRunner: fakeVerify,
			SandboxProbe:       func() bool { return false },
		})
		if code != protocol.ExitApproved {
			t.Fatalf("eval exit=%d want 0 stderr=%s stdout=%s", code, stderr.String(), stdout.String())
		}
		if calls == 0 {
			t.Fatalf("expected eval runner to be invoked")
		}
		if fakeVerify.calls == 0 {
			t.Fatalf("expected injected VerificationRunner to be used instead of real verify.NewExecutor()")
		}
		var warning map[string]any
		line := strings.TrimSpace(stderr.String())
		if line == "" {
			t.Fatalf("expected structured stderr warning when nested sandbox unavailable")
		}
		if err := json.Unmarshal([]byte(strings.Split(line, "\n")[0]), &warning); err != nil {
			t.Fatalf("stderr warning is not structured JSON: %v (%s)", err, line)
		}
		if warning["code"] != "nested_kernel_sandbox_unavailable" {
			t.Fatalf("warning code = %v, want nested_kernel_sandbox_unavailable", warning["code"])
		}
	})

	t.Run("requires_exec_probe case runs with injected sandbox probe and verification runner", func(t *testing.T) {
		fakeVerify := &spec22FakeVerificationRunner{}
		factory := func(_ *eval.Case, _ string) protocol.Runner {
			sr := testutil.NewScriptedRunner()
			for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
				sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: cliTestLensOutput(role)}})
			}
			sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{
				"new_findings": [{
					"lenses":["correctness"],"severity":"blocking","file":"pkg/stats/median.go","start_line":8,"end_line":8,
					"title":"panic on empty input","summary":"slice index out of range when empty","evidence":"pkg/stats/median.go:8",
					"rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"
				}],
				"suppressed_by_precedent": []
			}`)}})
			return sr
		}
		var stdout, stderr bytes.Buffer
		code := Execute(t.Context(), []string{
			"eval",
			"--dir", goldenDir,
			"--case", "pos-05-dynamic-slice-panic-probe",
			"--json",
		}, nil, &stdout, &stderr, Dependencies{
			WorkDir:            t.TempDir(),
			HomeDir:            t.TempDir(),
			CRHome:             t.TempDir(),
			EvalRunnerFactory:  factory,
			VerificationRunner: fakeVerify,
			SandboxProbe:       func() bool { return true },
		})
		if code != protocol.ExitApproved {
			t.Fatalf("eval exit=%d want 0 stderr=%s stdout=%s", code, stderr.String(), stdout.String())
		}
		if fakeVerify.calls == 0 {
			t.Fatalf("expected injected VerificationRunner to run the requires_exec_probe empirical lens")
		}
	})
}
