package eval

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nNo issues found.\n"}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}})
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
