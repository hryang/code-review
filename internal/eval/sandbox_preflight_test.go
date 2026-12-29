package eval

import (
	"os"
	"path/filepath"
	"testing"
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
