package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func runSpec21CLI(t *testing.T, f *testutil.RepoFixture, sr *testutil.ScriptedRunner, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var stdoutBuf, stderrBuf bytes.Buffer
	code = Execute(t.Context(), args, nil, &stdoutBuf, &stderrBuf, Dependencies{
		WorkDir:       f.RepoDir,
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
		Now:           time.Now,
	})
	return code, stdoutBuf.String(), stderrBuf.String()
}

func replyPayloadFile(t *testing.T, payload protocol.ReplyPayload) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal reply payload: %v", err)
	}
	p := filepath.Join(t.TempDir(), "reply.json")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatalf("write reply payload: %v", err)
	}
	return p
}

func spec21Round1Spec() []byte {
	return []byte("# Demo Spec\n\n## Old Clause\nRequirement old: return 1.\n\n## New Clause\nRequirement new: return 2.\n\n## Extra\nPadding line.\n")
}

func spec21Round2Spec() []byte {
	return []byte("# Demo Spec\n\n## Old Clause\nRequirement old: return 1.\n\n## New Clause\nRequirement new: return 3 and reject negative inputs.\n\n## Extra\nPadding line.\n")
}

func spec21Foo() []byte {
	return []byte("package foo\n\nfunc Answer() int {\n\treturn 1\n}\n")
}

func scriptSpec21DefaultRoles(sr *testutil.ScriptedRunner) {
	for _, role := range []string{"standards", "correctness", "simplification", "security", "architecture", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: cliTestLensOutput(role)}})
	}
}

func seedSpec21ReplyBase(t *testing.T, f *testutil.RepoFixture) protocol.SessionEnvelope {
	t.Helper()
	f.WriteFile("docs/spec.md", spec21Round1Spec())
	f.WriteFile("foo.go", spec21Foo())

	sr := testutil.NewScriptedRunner()
	scriptSpec21DefaultRoles(sr)
	sr.OnRoleCall("spec", 0, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## spec\nRound1 spec ok.\n- [blocking] foo.go:4-4 | old clause | Evidence: foo.go returns 1 while docs/spec.md:4 requires 2 | Rule: docs/spec.md:4 | Boundary: -\n"}})
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{
		"new_findings": [{
			"lenses":["spec"],"severity":"blocking","file":"foo.go","start_line":4,"end_line":4,
			"title":"Round1 issue","summary":"old clause","evidence":"docs/spec.md:4",
			"rule_or_spec_ref":"docs/spec.md:4","requires_verification":false,"verification_level":"none"
		}],
		"suppressed_by_precedent": []
	}`)}})
	code, stdout, stderr := runSpec21CLI(t, f, sr, "start", "--spec", "docs/spec.md", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d want 10 stderr=%s stdout=%s", code, stderr, stdout)
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal start envelope: %v", err)
	}
	return env
}

func TestSpec21ReplyDirtySpecRerunClauseGateAndZeroWrite(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	startEnv := seedSpec21ReplyBase(t, f)
	if !slices.Equal(startEnv.ResolvedSpecPaths, []string{"docs/spec.md"}) {
		t.Fatalf("start resolved_spec_paths = %v", startEnv.ResolvedSpecPaths)
	}

	// seedSpec21ReplyBase used its own internal runner for Round 1; script this runner for Round 2.
	sr := testutil.NewScriptedRunner()
	scriptSpec21DefaultRoles(sr)
	sr.OnRoleCall("spec", 0, testutil.ScriptedResponse{Result: protocol.RunResult{
		Output: "## spec\nSPEC_RERUN_REPORT_SENTINEL\nfoo.go:4 violates docs/spec.md:8.\n",
	}})
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{
		"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"spec updated"}],
		"delta_new_findings":[
			{
				"lenses":["spec"],"severity":"blocking","file":"foo.go","start_line":4,"end_line":4,
				"title":"New clause unmet","summary":"foo.go still returns 1 while updated clause requires return 3",
				"evidence":"docs/spec.md:8 and foo.go:4","rule_or_spec_ref":"docs/spec.md:8",
				"requires_verification":false,"verification_level":"none","is_downstream_breakage":true
			},
			{
				"lenses":["spec"],"severity":"blocking","file":"foo.go","start_line":4,"end_line":4,
				"title":"Old clause re-raised","summary":"old clause must stay filtered",
				"evidence":"docs/spec.md:4","rule_or_spec_ref":"docs/spec.md:4",
				"requires_verification":false,"verification_level":"none","is_downstream_breakage":true
			}
		],
		"suppressed_by_precedent": []
	}`)}})

	// Round 2: only spec.md changes (2/15 lines < 40%), leaving foo.go untouched.
	f.WriteFile("docs/spec.md", spec21Round2Spec())
	workspaceBefore := f.SnapshotRealGitState()
	payloadPath := replyPayloadFile(t, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-001")},
	})
	code, stdout, stderr := runSpec21CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("reply exit=%d want 10 stderr=%s stdout=%s", code, stderr, stdout)
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal reply envelope: %v", err)
	}
	if env.Counts.BlockingOpen != 1 || env.Counts.BlockingFixed != 1 {
		t.Fatalf("reply counts = %+v, want blocking_open=1 blocking_fixed=1", env.Counts)
	}
	titles := make([]string, len(env.Findings))
	for i := range env.Findings {
		titles[i] = env.Findings[i].Title
	}
	if !slices.Contains(titles, "New clause unmet") {
		t.Fatalf("expected new clause finding admitted, got %v", titles)
	}
	if slices.Contains(titles, "Old clause re-raised") {
		t.Fatalf("expected old clause finding filtered, got %v", titles)
	}

	specReqs := sr.RequestsForRole("spec")
	if len(specReqs) != 1 {
		t.Fatalf("round 2 spec rerun calls = %d, want 1", len(specReqs))
	}
	specReq := specReqs[0]
	if specReq.Model != config.DefaultLensModel {
		t.Fatalf("spec rerun model = %q, want light model %q", specReq.Model, config.DefaultLensModel)
	}
	for _, want := range []string{
		`<cr_spec_docs complete="true">`,
		"Requirement new: return 3",
		"<cr_diff>",
		"func Answer",
		"<spec_delta_diff>",
		"spec_path:start-end",
		"newly added or modified",
	} {
		if !strings.Contains(specReq.Prompt, want) {
			t.Errorf("spec rerun prompt missing %q:\n%s", want, specReq.Prompt)
		}
	}
	leadReqs := sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) != 1 {
		t.Fatalf("round 2 lead calls = %d, want 1", len(leadReqs))
	}
	leadPrompt := leadReqs[0].Prompt
	for _, want := range []string{"<spec_rerun_report>", "SPEC_RERUN_REPORT_SENTINEL", "spec_path:start-end"} {
		if !strings.Contains(leadPrompt, want) {
			t.Errorf("lead prompt missing %q:\n%s", want, leadPrompt)
		}
	}

	specLensOK := 0
	for _, run := range env.LensRuns {
		if run.Lens == "spec" && run.Status == "ok" {
			specLensOK++
		}
	}
	if specLensOK < 2 {
		t.Fatalf("expected round1 + round2 spec lens_runs, got %+v", env.LensRuns)
	}
	events := readTelemetryEvents(t, f)
	if got := countGuardrails(events, telemetry.GuardrailDeltaScopeLockFiltered); got != 1 {
		t.Fatalf("delta_scope_lock_filtered guardrail = %d, want 1", got)
	}
	f.AssertWorkspaceUntouched(workspaceBefore)
	f.AssertGitIndexAndHeadUntouched(workspaceBefore)
}

func TestSpec21ReplyUnchangedSpecSkipsRerun(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	startEnv := seedSpec21ReplyBase(t, f)

	sr := testutil.NewScriptedRunner()
	scriptSpec21DefaultRoles(sr)
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{
		"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed"}],
		"delta_new_findings":[],
		"suppressed_by_precedent":[]
	}`)}})

	// Round 2 only edits foo.go; resolved Spec is byte-identical across trees.
	f.WriteFile("foo.go", []byte("package foo\n\nfunc Answer() int {\n\treturn 3\n}\n"))
	payloadPath := replyPayloadFile(t, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-001")},
	})
	code, stdout, stderr := runSpec21CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("reply exit=%d want 0 stderr=%s stdout=%s", code, stderr, stdout)
	}
	if got := sr.CallCount("spec"); got != 0 {
		t.Fatalf("spec lens calls in round 2 = %d, want 0", got)
	}
	leadReqs := sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) != 1 {
		t.Fatalf("lead calls = %d, want 1", len(leadReqs))
	}
	if strings.Contains(leadReqs[0].Prompt, "<spec_rerun_report>") || strings.Contains(leadReqs[0].Prompt, "A Spec delta re-review ran this round") {
		t.Fatalf("unchanged Spec round must not inject spec rerun report:\n%s", leadReqs[0].Prompt)
	}
}

func TestSpec21ReplyMultiSpecSecondBlobChangeTriggersRerun(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteConfig("spec_paths:\n  - docs/spec-a.md\n  - docs/spec-b.md\n")
	f.WriteFile("docs/spec-a.md", []byte("# Spec A\n\n## Clause A\nKeep A.\n"))
	f.WriteFile("docs/spec-b.md", []byte("# Spec B\n\n## Clause B\nKeep B.\n"))
	f.WriteFile("foo.go", spec21Foo())

	sr := testutil.NewScriptedRunner()
	scriptSpec21DefaultRoles(sr)
	sr.OnRoleCall("spec", 0, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## spec\nRound1 ok.\n- [blocking] foo.go:4-4 | old clause | Evidence: foo.go returns 1 while docs/spec-a.md:4 requires 2 | Rule: docs/spec-a.md:4 | Boundary: -\n"}})
	sr.OnRoleCall("spec", 1, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## spec\nMULTI_SPEC_RERUN_SENTINEL\n"}})
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{
		"new_findings": [{
			"lenses":["spec"],"severity":"blocking","file":"foo.go","start_line":4,"end_line":4,
			"title":"Round1 issue","summary":"old","evidence":"docs/spec-a.md:4",
			"rule_or_spec_ref":"docs/spec-a.md:4","requires_verification":false,"verification_level":"none"
		}],
		"suppressed_by_precedent": []
	}`)}})
	sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{
		"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed"}],
		"delta_new_findings":[],
		"suppressed_by_precedent":[]
	}`)}})

	code, stdout, stderr := runSpec21CLI(t, f, sr, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d want 10 stderr=%s stdout=%s", code, stderr, stdout)
	}
	var startEnv protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &startEnv); err != nil {
		t.Fatalf("unmarshal start envelope: %v", err)
	}
	if !slices.Equal(startEnv.ResolvedSpecPaths, []string{"docs/spec-a.md", "docs/spec-b.md"}) {
		t.Fatalf("start resolved_spec_paths = %v", startEnv.ResolvedSpecPaths)
	}

	// Round 2 modifies only the second Spec; must still trigger one rerun with both latest docs.
	f.WriteFile("docs/spec-b.md", []byte("# Spec B\n\n## Clause B\nKeep B updated.\n"))
	payloadPath := replyPayloadFile(t, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-001")},
	})
	code, stdout, stderr = runSpec21CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("reply exit=%d want 0 stderr=%s stdout=%s", code, stderr, stdout)
	}
	if got := sr.CallCount("spec"); got != 2 {
		t.Fatalf("spec calls = %d, want 2 (round 1 + round 2 rerun)", got)
	}
	specReqs := sr.RequestsForRole("spec")
	specReq := specReqs[len(specReqs)-1]
	for _, want := range []string{"<cr_spec_docs complete=\"true\">", "Spec A", "Spec B", "Keep B updated", "<spec_delta_diff>", "Keep B updated"} {
		if !strings.Contains(specReq.Prompt, want) {
			t.Errorf("multi-spec rerun prompt missing %q:\n%s", want, specReq.Prompt)
		}
	}
	leadReqs := sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) != 2 || !strings.Contains(leadReqs[1].Prompt, "MULTI_SPEC_RERUN_SENTINEL") {
		t.Fatalf("lead prompt missing spec rerun report: %d", len(leadReqs))
	}
	// Delta diff must contain only the second Spec's changed hunk.
	if !strings.Contains(specReq.Prompt, "diff --git a/docs/spec-b.md") {
		t.Fatalf("spec delta diff missing changed second spec:\n%s", specReq.Prompt)
	}
}

func TestSpec21ReplyAutoDiscoveredSpecTriggersRerun(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	startEnv := seedSpec21ReplyBase(t, f)

	sr := testutil.NewScriptedRunner()
	scriptSpec21DefaultRoles(sr)
	sr.OnRoleCall("spec", 0, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## spec\nAUTO_SPEC_RERUN_SENTINEL\n"}})
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{
		"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed"}],
		"delta_new_findings":[],
		"suppressed_by_precedent":[]
	}`)}})

	// Round 2 touches a newly added design-doc Spec path that was not resolved in Round 1.
	f.WriteFile("docs/specs/auto/spec.md", []byte("# Auto Spec\n\n## Clause\nAuto-touched clause.\n"))
	payloadPath := replyPayloadFile(t, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-001")},
	})
	code, stdout, stderr := runSpec21CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("reply exit=%d want 0 stderr=%s stdout=%s", code, stderr, stdout)
	}
	if got := sr.CallCount("spec"); got != 1 {
		t.Fatalf("round 2 auto-discovered spec rerun calls = %d, want 1", got)
	}
	specReq := sr.RequestsForRole("spec")[0]
	for _, want := range []string{"<cr_spec_docs complete=\"true\">", "Auto-touched clause", "<spec_delta_diff>", "diff --git a/docs/specs/auto/spec.md"} {
		if !strings.Contains(specReq.Prompt, want) {
			t.Errorf("auto-discovered spec rerun prompt missing %q:\n%s", want, specReq.Prompt)
		}
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal reply envelope: %v", err)
	}
	if !slices.Contains(env.ResolvedSpecPaths, "docs/specs/auto/spec.md") {
		t.Fatalf("newly touched auto-discovered spec not persisted in resolved_spec_paths: %v", env.ResolvedSpecPaths)
	}
}
