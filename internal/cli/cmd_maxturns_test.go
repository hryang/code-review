package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSpec20ClassifiedMaxTurns(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\nUse explicit interfaces.\n"))
	f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
	f.CommitAll("base")
	f.WriteFile("pkg/a/a.go", []byte("package a\ntype A interface { Run() int }\n"))

	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{
			Result: protocol.RunResult{Output: cliTestLensOutput(role)},
		})
	}
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
	})

	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--style", "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	stdReqs := sr.RequestsForRole("standards")
	if len(stdReqs) == 0 {
		t.Fatalf("expected at least one standards invocation")
	}
	for i := range stdReqs {
		if !stdReqs[i].DisableTools || stdReqs[i].MaxTurns != 1 {
			t.Errorf("standards[%d] complete-context DisableTools=%t MaxTurns=%d, want true/1", i, stdReqs[i].DisableTools, stdReqs[i].MaxTurns)
		}
	}
	corrReqs := sr.RequestsForRole("correctness")
	if len(corrReqs) == 0 {
		t.Fatalf("expected at least one correctness invocation")
	}
	for i := range corrReqs {
		if corrReqs[i].DisableTools || corrReqs[i].MaxTurns != 10 {
			t.Errorf("correctness[%d] heavy-host DisableTools=%t MaxTurns=%d, want false/10", i, corrReqs[i].DisableTools, corrReqs[i].MaxTurns)
		}
	}
	simpReqs := sr.RequestsForRole("simplification")
	if len(simpReqs) == 0 {
		t.Fatalf("expected at least one simplification invocation")
	}
	for i := range simpReqs {
		if !simpReqs[i].DisableTools || simpReqs[i].MaxTurns != 1 {
			t.Errorf("simplification[%d] complete-context DisableTools=%t MaxTurns=%d, want true/1", i, simpReqs[i].DisableTools, simpReqs[i].MaxTurns)
		}
	}
	for i, req := range sr.RequestsForRole("architecture") {
		if req.MaxTurns != 1 || !req.DisableTools {
			t.Errorf("architecture[%d] complete-context MaxTurns=%d DisableTools=%t, want 1/true", i, req.MaxTurns, req.DisableTools)
		}
	}
	for i, req := range sr.RequestsForRole("verification") {
		if req.MaxTurns != 0 {
			t.Errorf("verification[%d] MaxTurns=%d, want 0 (unbounded)", i, req.MaxTurns)
		}
	}
	for i, req := range sr.RequestsForRole("lead_reviewer") {
		if req.MaxTurns != 6 || req.DisableTools {
			t.Errorf("lead_reviewer[%d] MaxTurns=%d DisableTools=%t, want 6/false (conditional tool verify)", i, req.MaxTurns, req.DisableTools)
		}
	}
}

func TestSpec20MaxTurnsTriggersZeroToolRetry(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a/a.go", []byte("package a\ntype S struct{}\nfunc (s *S) A() int { return 1 }\n"))
	f.WriteFile("pkg/a/caller.go", []byte("package a\nfunc Call(s *S) int { return s.A() }\n"))
	f.CommitAll("base")
	f.WriteFile("pkg/a/a.go", []byte("package a\ntype S struct{}\nfunc (s *S) A(x int) int { return x + 1 }\n"))

	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"standards", "simplification", "security", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{
			Result: protocol.RunResult{Output: cliTestLensOutput(role)},
		})
	}
	correctnessCalls := 0
	firstModel := ""
	sr.OnRoleFunc("correctness", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		correctnessCalls++
		if correctnessCalls == 1 {
			firstModel = req.Model
			return protocol.RunResult{Tokens: protocol.TokenUsage{InputTokens: 50, NumTurns: 4}}, runner.ErrMaxTurns
		}
		if req.Model != firstModel {
			t.Errorf("retry lost model: got %q want %q", req.Model, firstModel)
		}
		if req.MaxTurns != 1 || !req.DisableTools {
			t.Errorf("retry req MaxTurns=%d DisableTools=%t, want 1/true", req.MaxTurns, req.DisableTools)
		}
		if !strings.Contains(req.Prompt, "<cr_zero_tool_retry_override>") {
			t.Errorf("retry prompt missing zero-tool override")
		}
		return protocol.RunResult{Output: "## correctness\nNo issues found.\n"}, nil
	})

	var leadPrompt string
	sr.OnRoleFunc("lead_reviewer", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		leadPrompt = req.Prompt
		return protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}, nil
	})

	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal session envelope: %v\n%s", err, stdout)
	}
	if !hasWarningCode(env.Warnings, protocol.WarningLensMaxTurns) {
		t.Fatalf("expected %s warning, got %+v", protocol.WarningLensMaxTurns, env.Warnings)
	}
	if !strings.Contains(leadPrompt, "\u672a\u5b8c\u6210\u6838\u67e5") {
		t.Fatalf("expected retry report annotation in lead prompt:\n%s", leadPrompt)
	}
	if !strings.Contains(leadPrompt, `unverified_retry="true"`) {
		t.Fatalf("expected zero-tool finalize retry candidate marked unverified_retry=true:\n%s", leadPrompt)
	}
	correctnessReqs := sr.RequestsForRole("correctness")
	if len(correctnessReqs) != 2 {
		t.Fatalf("correctness calls=%d, want 2", len(correctnessReqs))
	}
	if correctnessReqs[0].MaxTurns != 10 {
		t.Fatalf("first correctness MaxTurns=%d, want 10", correctnessReqs[0].MaxTurns)
	}
	if correctnessReqs[0].DisableTools {
		t.Fatal("first correctness call must not disable tools")
	}
	events := readRunnerEvents(t, filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName), "correctness")
	if len(events) < 2 {
		t.Fatalf("expected >=2 correctness events, got %+v", events)
	}
	if events[0].Status != string(telemetry.RunnerStatusError) || events[0].SkipOrErrorCode != "max_turns_exceeded" || events[0].MaxTurns != 10 {
		t.Fatalf("first correctness event mismatch: %+v", events[0])
	}
	if events[0].InputTokens == nil || *events[0].InputTokens != 50 || events[0].NumTurns == nil || *events[0].NumTurns != 4 {
		t.Fatalf("first max-turns event must preserve first attempt tokens: %+v", events[0])
	}
	if events[1].SkipOrErrorCode != "zero_tool_retry_ok" || events[1].Status != string(telemetry.RunnerStatusOK) {
		t.Fatalf("retry correctness event mismatch: %+v", events[1])
	}
}

func TestSpec20MaxTurnsRetryFailureRecordsLensFailed(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
	f.CommitAll("base")
	f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 3 }\n"))

	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"standards", "simplification", "security", "verification", "lead_reviewer"} {
		if role == "lead_reviewer" {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}})
			continue
		}
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: cliTestLensOutput(role)}})
	}
	correctnessCalls := 0
	sr.OnRoleFunc("correctness", func(_ context.Context, _ protocol.RunRequest, _ int) (protocol.RunResult, error) {
		correctnessCalls++
		return protocol.RunResult{}, runner.ErrMaxTurns
	})

	_, stdout, _ := runSpec15CLI(t, f, sr, "start", "--json")
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal session envelope: %v\n%s", err, stdout)
	}
	if correctnessCalls != 2 {
		t.Fatalf("correctness calls=%d, want retry once", correctnessCalls)
	}
	if !hasWarningCode(env.Warnings, protocol.WarningLensFailed) {
		t.Fatalf("expected lens_failed warning, got %+v", env.Warnings)
	}
	events := readRunnerEvents(t, filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName), "correctness")
	if len(events) < 2 || events[0].SkipOrErrorCode != "max_turns_exceeded" || events[1].SkipOrErrorCode != "zero_tool_retry_failed" {
		t.Fatalf("expected max_turns_exceeded + zero_tool_retry_failed events, got %+v", events)
	}
}

type runnerEvent struct {
	Role                  string `json:"role"`
	Status                string `json:"status"`
	SkipOrErrorCode       string `json:"skip_or_error_code"`
	MaxTurns              int    `json:"max_turns"`
	InputTokens           *int64 `json:"input_tokens"`
	NumTurns              *int   `json:"num_turns"`
	CtxpackComplete       *bool  `json:"ctxpack_complete"`
	CtxpackR0Bytes        *int   `json:"ctxpack_r0_bytes"`
	CtxpackR1Bytes        *int   `json:"ctxpack_r1_bytes"`
	CtxpackFolded         *int   `json:"ctxpack_folded"`
	CtxpackUnexpanded     *int   `json:"ctxpack_unexpanded"`
	CtxpackParseFallbacks *int   `json:"ctxpack_parse_fallbacks"`
	SpecDocsBytes         *int   `json:"spec_docs_bytes"`
	SpecDocsOmitted       *int   `json:"spec_docs_omitted"`
}

func readRunnerEvents(t *testing.T, path, role string) []runnerEvent {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	var out []runnerEvent
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var ev runnerEvent
		if json.Unmarshal([]byte(line), &ev) != nil || ev.Role != role {
			continue
		}
		out = append(out, ev)
	}
	return out
}
