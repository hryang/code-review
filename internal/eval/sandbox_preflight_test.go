package eval

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestCaseRequiresKernelSandboxPredicate(t *testing.T) {
	adversarial := []AdversarialRound{{Round: 2, Responses: []RoundResponse{{FindingID: "F-001", Action: "fix"}}}}
	tests := []struct {
		name string
		c    Case
		want bool
	}{
		{name: "single-round static case", c: Case{ID: "pos-01"}, want: false},
		{name: "round1 exec probe", c: Case{ID: "pos-05", RequiresExecProbe: true}, want: true},
		{name: "adversarial multi-round empirical", c: Case{ID: "adv-01", AdversarialRounds: adversarial}, want: true},
		{name: "adversarial no_exec_verify", c: Case{ID: "adv-02", NoExecVerify: true, AdversarialRounds: adversarial}, want: false},
		{name: "exec probe with no_exec_verify", c: Case{ID: "pos-06", RequiresExecProbe: true, NoExecVerify: true}, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := CaseRequiresKernelSandbox(&tc.c); got != tc.want {
				t.Fatalf("CaseRequiresKernelSandbox(%s) = %t, want %t", tc.c.ID, got, tc.want)
			}
		})
	}
}

func TestLoadCasesParsesNoExecVerify(t *testing.T) {
	dir := t.TempDir()
	yaml := `id: adv-no-exec
title: Adversarial case with empirical verify disabled
subset: adversarial
no_exec_verify: true
base_files:
  - path: go.mod
    content: |
      module example.com/noexec
changes:
  - path: pkg/a.go
    mode: untracked
    content: |
      package pkg
must_catch:
  - id: bug
    file: pkg/a.go
    start_line: 1
    end_line: 1
    severity: blocking
adversarial_rounds:
  - round: 2
    responses:
      - finding_id: F-001
        action: fix
        summary: fixed
`
	path := filepath.Join(dir, "case.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write eval case: %v", err)
	}
	cases, err := LoadCases(dir)
	if err != nil {
		t.Fatalf("LoadCases: %v", err)
	}
	if len(cases) != 1 || !cases[0].NoExecVerify {
		t.Fatalf("loaded cases = %+v, want NoExecVerify=true", cases)
	}
	if CaseRequiresKernelSandbox(&cases[0]) {
		t.Fatalf("no_exec_verify adversarial case must not require kernel sandbox")
	}
}

func TestRunCaseWithOptionsSandboxProbeInjectionPreflightsCases(t *testing.T) {
	c := &Case{
		ID:                "probe-preflight",
		Title:             "probe preflight",
		Subset:            SubsetNegative,
		RequiresExecProbe: true,
		BaseFiles:         []FileSpec{{Path: "go.mod", Content: "module example.com/probe\n\ngo 1.24\n"}},
		Changes:           []FileSpec{{Path: "pkg/a.go", Mode: FileModeUntracked, Content: "package pkg\n\nfunc A() int { return 1 }\n"}},
		MustNotBlock:      []Anchor{{ID: "clean", File: "pkg/a.go", StartLine: 1, EndLine: 3}},
	}
	calls := 0
	factory := func(_ *Case, _ string) protocol.Runner {
		calls++
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"hunter", "spec_contract", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"findings":[{"dimension":"correctness","priority":2,"confidence":0.5,"file":"pkg/a.go","start_line":1,"end_line":1,"title":"probe","summary":"probe Fix: verify invariant","failure_scenario":"probe triggers failure on pkg/a.go","evidence":"pkg/a.go:1","rule_or_spec_ref":"","verification_level":"none"}]}`)}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"refutations":[{"cluster_id":"C-001","file":"pkg/a.go","start_line":1,"end_line":1,"title":"probe","reason":"no concrete defect mechanism","basis":"no_mechanism","guard_ref":""}],"merges":[],"suppressed_by_precedent":[]}`)}})
		return sr
	}

	unavailable := RunCaseWithOptions(t.Context(), c, factory, RunOptions{SandboxProbe: func() bool { return false }})
	if unavailable.Passed || calls != 0 {
		t.Fatalf("unavailable probe must fail before runner factory: passed=%t calls=%d reasons=%v", unavailable.Passed, calls, unavailable.FailureReasons)
	}
	foundReason := false
	for _, reason := range unavailable.FailureReasons {
		if strings.Contains(reason, "nested_kernel_sandbox_unavailable") {
			foundReason = true
		}
	}
	if !foundReason {
		t.Fatalf("failure reasons missing nested_kernel_sandbox_unavailable: %v", unavailable.FailureReasons)
	}

	available := RunCaseWithOptions(t.Context(), c, factory, RunOptions{SandboxProbe: func() bool { return true }})
	if !available.Passed || calls == 0 {
		t.Fatalf("available probe should run case normally: passed=%t calls=%d reasons=%v", available.Passed, calls, available.FailureReasons)
	}
}

func TestResolveAdversarialStepPayloadMultiFindingAndRemap(t *testing.T) {
	c := &Case{
		ID: "adv-02-partial-fix-delta-regression",
		MustCatch: []Anchor{{
			ID: "verify-nil-err", File: "pkg/auth/session.go",
			StartLine: 12, EndLine: 17, Keywords: []string{"nil", "error", "token"},
			Severity: protocol.SeverityBlocking,
		}},
	}
	step := &AdversarialRound{
		Round: 2,
		Responses: []RoundResponse{{
			FindingID: "F-001", Action: protocol.ReplyActionFix,
			Summary:      "Increased minimum token length from 4 to 8.",
			Verification: &VerificationSpec{Command: "go test ./pkg/auth", OutputSummary: "PASS"},
		}},
		ExpectFindingStatuses: map[string]protocol.FindingStatus{"F-001": protocol.FindingStatusPartial},
	}

	// Case 1: Extra multi-lens findings F-003 and F-004 receive companion responses.
	findings3 := []protocol.Finding{
		{ID: "F-001", File: "pkg/auth/session.go", StartLine: 12, EndLine: 17, Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, Title: "Verify returns nil error on short token"},
		{ID: "F-003", File: "pkg/auth/session.go", StartLine: 15, EndLine: 16, Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, Title: "Unverified token accepted"},
		{ID: "F-004", File: "pkg/auth/session.go", StartLine: 14, EndLine: 17, Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, Title: "Missing error return"},
	}
	payload3, remap3 := resolveAdversarialStepPayload(c, findings3, step)
	if len(payload3.Responses) != 3 {
		t.Fatalf("expected 3 responses covering all open blocking findings, got %d: %+v", len(payload3.Responses), payload3.Responses)
	}
	if remap3["F-001"] != "F-001" {
		t.Fatalf("expected F-001 to stay mapped to F-001, got %+v", remap3)
	}

	// Case 2: Must-catch anchor landed on F-002 while F-001 is unrelated.
	findingsRemap := []protocol.Finding{
		{ID: "F-001", File: "pkg/auth/session.go", StartLine: 20, EndLine: 22, Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, Title: "Unrelated finding"},
		{ID: "F-002", File: "pkg/auth/session.go", StartLine: 12, EndLine: 17, Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, Title: "Verify returns nil error on short token"},
	}
	payloadRemap, remap2 := resolveAdversarialStepPayload(c, findingsRemap, step)
	if len(payloadRemap.Responses) != 2 {
		t.Fatalf("expected 2 responses, got %d: %+v", len(payloadRemap.Responses), payloadRemap.Responses)
	}
	if remap2["F-001"] != "F-002" {
		t.Fatalf("expected F-001 to remap to must_catch match F-002, got %+v", remap2)
	}
}

func TestRunOptionsBaseConfigPropagatesModelsAndRunners(t *testing.T) {
	hostCRHome := t.TempDir()
	cfgYAML := `version: 1
models:
  heavy:
    runner: claude
    model: custom-heavy-model
  light:
    runner: claude
    model: custom-light-model
runners:
  claude:
    max_concurrency: 3
`
	if err := os.WriteFile(filepath.Join(hostCRHome, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
	baseCfg, err := config.Load(config.LoadOptions{CRHome: hostCRHome})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a.go", []byte("package pkg\nvar X = 1\n"))
	f.CommitAll("base")
	f.WriteFile("pkg/a.go", []byte("package pkg\nvar X = 2\n"))
	ws := &caseWorkspace{
		repoDir: f.RepoDir,
		homeDir: f.HomeDir,
		crHome:  f.CRHome,
	}
	sr := testutil.NewScriptedRunner()
	sr.SetDefault(testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"findings":[{"dimension":"correctness","priority":1,"confidence":0.9,"file":"pkg/a.go","start_line":1,"end_line":1,"title":"probe","summary":"probe Fix: verify invariant","failure_scenario":"probe triggers failure on pkg/a.go","evidence":"pkg/a.go:1","rule_or_spec_ref":"","verification_level":"none"}]}`)}})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"refutations":[{"cluster_id":"C-001","file":"pkg/a.go","start_line":1,"end_line":1,"title":"probe","reason":"no concrete defect mechanism","basis":"no_mechanism","guard_ref":""}],"merges":[],"suppressed_by_precedent":[]}`)},
	})

	orch, err := newEvalOrchestrator(ws, sr, RunOptions{BaseConfig: &baseCfg})
	if err != nil {
		t.Fatalf("newEvalOrchestrator: %v", err)
	}
	if _, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     ws.repoDir,
		SessionID:    "sess_base_cfg",
		BaseRef:      "HEAD~1",
		TreeSHA:      "tree-base-cfg",
		NetDiff:      "diff --git a/pkg/a.go b/pkg/a.go\n--- a/pkg/a.go\n+++ b/pkg/a.go\n@@ -1,1 +1,1 @@\n-a\n+b\n",
		ChangedFiles: []string{"pkg/a.go"},
	}); err != nil {
		t.Fatalf("StartRound1: %v", err)
	}
	leadReqs := sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) != 1 || leadReqs[0].Model != "custom-heavy-model" {
		t.Fatalf("lead_reviewer requests = %+v, want Model=custom-heavy-model", leadReqs)
	}
	corrReqs := sr.RequestsForRole("hunter")
	if len(corrReqs) != 1 || corrReqs[0].Model != "custom-heavy-model" {
		t.Fatalf("heavy hunter requests = %+v, want Model=custom-heavy-model", corrReqs)
	}
}
