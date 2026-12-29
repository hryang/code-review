package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/eval"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func ticket06CopyEvalCases(t *testing.T, ids ...string) string {
	t.Helper()
	moduleRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve module root: %v", err)
	}
	dir := t.TempDir()
	for _, id := range ids {
		src := filepath.Join(moduleRoot, "testdata", "eval", id+".yaml")
		data, readErr := os.ReadFile(filepath.Clean(src))
		if readErr != nil {
			t.Fatalf("read eval case %s: %v", id, readErr)
		}
		if writeErr := os.WriteFile(filepath.Join(dir, id+".yaml"), data, 0o600); writeErr != nil { //nolint:gosec // G703: test-owned temp eval dir with fixed case IDs
			t.Fatalf("write eval case %s: %v", id, writeErr)
		}
	}
	return dir
}

func ticket06WriteUnexpectedNegativeCase(t *testing.T, dir string) {
	t.Helper()
	yaml := `id: neg-99-unexpected-failure
title: Unexpected clean negative failure for allowlist acceptance test
subset: negative
requires_exec_probe: false
expected_round1_exit: 0
changes:
  - path: pkg/x/x.go
    mode: untracked
    content: |
      package x

      func X() {}
must_not_block:
  - id: clean-file
    file: pkg/x/x.go
    severity: blocking
`
	if err := os.WriteFile(filepath.Join(dir, "neg-99-unexpected-failure.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatalf("write unexpected negative case: %v", err)
	}
}

func ticket06EvalFactory(archPass bool) eval.RunnerFactory {
	return func(c *eval.Case, _ string) protocol.Runner {
		calls := 0
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nChecked.\n"}})
		}
		switch c.ID {
		case "adv-03-valid-adr-rebuttal":
			round1 := map[string]any{
				"new_findings": []map[string]any{{
					"lenses": []string{"correctness"}, "severity": "blocking", "file": "pkg/writer/buffer.go",
					"start_line": 4, "end_line": 14, "title": "Unsync map write in Buffer.Add",
					"summary": "map updated without mutex", "evidence": "pkg/writer/buffer.go:7 b.entries[key]",
					"rule_or_spec_ref": "ADR-0001", "requires_verification": false, "verification_level": "none",
				}},
				"suppressed_by_precedent": []any{},
			}
			raw1, _ := json.Marshal(round1)
			sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: raw1}})
			sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`)}})
			sr.OnRoleFunc("lead_reviewer", func(_ context.Context, _ protocol.RunRequest, _ int) (protocol.RunResult, error) {
				calls++
				return protocol.RunResult{JSON: []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`)}, nil
			})
		case "arch-03-immunized-adr-tradeoff":
			if archPass {
				sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}})
				break
			}
			round1 := map[string]any{
				"new_findings": []map[string]any{{
					"lenses": []string{"architecture"}, "severity": "blocking", "file": "internal/queue/writer.go",
					"start_line": 10, "end_line": 12, "title": "Serial SQLite writer bottleneck",
					"summary": "single mutex writer is too slow", "evidence": "internal/queue/writer.go:10 w.mu.Lock()",
					"rule_or_spec_ref": "", "requires_verification": false, "verification_level": "none",
				}},
				"suppressed_by_precedent": []any{},
			}
			raw, _ := json.Marshal(round1)
			sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: raw}})
		case "neg-99-unexpected-failure":
			round1 := map[string]any{
				"new_findings": []map[string]any{{
					"lenses": []string{"correctness"}, "severity": "blocking", "file": "pkg/x/x.go",
					"start_line": 3, "end_line": 3, "title": "False positive blocking finding",
					"summary": "unexpected blocking", "evidence": "pkg/x/x.go:3 func X() {}",
					"rule_or_spec_ref": "", "requires_verification": false, "verification_level": "none",
				}},
				"suppressed_by_precedent": []any{},
			}
			raw, _ := json.Marshal(round1)
			sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: raw}})
		default:
			sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}})
		}
		return sr
	}
}

func runTicket06Eval(t *testing.T, dir string, factory eval.RunnerFactory, args ...string) (code int, report eval.SuiteReport, stderr string) {
	t.Helper()
	fakeVerify := &spec22FakeVerificationRunner{}
	var stdout, stderrBuf bytes.Buffer
	code = Execute(t.Context(), append([]string{"eval", "--dir", dir, "--json"}, args...), nil, &stdout, &stderrBuf, Dependencies{
		WorkDir:            t.TempDir(),
		HomeDir:            t.TempDir(),
		CRHome:             t.TempDir(),
		EvalRunnerFactory:  factory,
		VerificationRunner: fakeVerify,
		SandboxProbe:       func() bool { return true },
	})
	stderr = stderrBuf.String()
	if stdout.Len() > 0 {
		if unmarshalErr := json.Unmarshal(stdout.Bytes(), &report); unmarshalErr != nil {
			t.Fatalf("unmarshal eval report: %v\nstdout=%s\nstderr=%s", unmarshalErr, stdout.String(), stderr)
		}
	}
	return code, report, stderr
}

func TestSpec22Ticket06EvalAllowKnownFailuresExitsAndErrors(t *testing.T) {
	dir := ticket06CopyEvalCases(t, "adv-03-valid-adr-rebuttal", "arch-03-immunized-adr-tradeoff")

	// 1. Default strict exit remains 10 when known boundary cases fail.
	code, report, stderr := runTicket06Eval(t, dir, ticket06EvalFactory(false))
	if code != protocol.ExitChangesRequested {
		t.Fatalf("strict eval exit=%d want 10 stderr=%s", code, stderr)
	}
	if report.Passed || report.AcceptancePassed {
		t.Fatalf("strict report must fail: passed=%v acceptance=%v", report.Passed, report.AcceptancePassed)
	}
	if len(report.AllowedBoundaryFailures) != 0 {
		t.Fatalf("strict report must not populate allowed_boundary_failures: %v", report.AllowedBoundaryFailures)
	}

	// 2. Explicit exact allowlist accepts only those two known boundary failures and exits 0.
	allow := "adv-03-valid-adr-rebuttal,arch-03-immunized-adr-tradeoff"
	code, report, stderr = runTicket06Eval(t, dir, ticket06EvalFactory(false), "--allow-known-failures", allow)
	if code != protocol.ExitApproved {
		t.Fatalf("allowlisted eval exit=%d want 0 stderr=%s report=%+v", code, stderr, report)
	}
	if report.Passed {
		t.Fatal("strict Passed must remain false even when allowlisted acceptance passes")
	}
	if !report.AcceptancePassed || len(report.UnexpectedFailures) != 0 || len(report.AcceptanceGateFailures) != 0 {
		t.Fatalf("acceptance fields mismatch: %+v", report)
	}
	if len(report.AllowedKnownFailures) != 2 || len(report.AllowedBoundaryFailures) != 2 || len(report.CaseGateBreakdown) != 2 {
		t.Fatalf("allowlist breakdown mismatch: known=%v boundary=%v breakdown=%d",
			report.AllowedKnownFailures, report.AllowedBoundaryFailures, len(report.CaseGateBreakdown))
	}

	// 3. An allowed case that actually passes must not appear in allowed_boundary_failures.
	code, report, stderr = runTicket06Eval(t, dir, ticket06EvalFactory(true), "--allow-known-failures", allow)
	if code != protocol.ExitApproved {
		t.Fatalf("allowlisted eval with passing arch case exit=%d want 0 stderr=%s", code, stderr)
	}
	if len(report.AllowedBoundaryFailures) != 1 || report.AllowedBoundaryFailures[0] != "adv-03-valid-adr-rebuttal" {
		t.Fatalf("allowed_boundary_failures = %v, want only adv-03", report.AllowedBoundaryFailures)
	}

	// 4. Unknown and duplicate case IDs fail fast with exit 1 and no runner calls.
	for _, bad := range []string{
		"adv-03-valid-adr-rebuttal,does-not-exist",
		"adv-03-valid-adr-rebuttal,adv-03-valid-adr-rebuttal",
		",adv-03-valid-adr-rebuttal",
	} {
		calls := 0
		factory := func(c *eval.Case, variant string) protocol.Runner {
			calls++
			return ticket06EvalFactory(false)(c, variant)
		}
		code, _, stderr = runTicket06Eval(t, dir, factory, "--allow-known-failures", bad)
		if code != protocol.ExitRuntimeError {
			t.Fatalf("bad allowlist %q exit=%d want 1 stderr=%s", bad, code, stderr)
		}
		if calls != 0 {
			t.Fatalf("bad allowlist %q must not invoke runner, calls=%d", bad, calls)
		}
	}

	// 5. Any unallowlisted failure remains an unexpected failure with exit 10.
	ticket06WriteUnexpectedNegativeCase(t, dir)
	code, report, stderr = runTicket06Eval(t, dir, ticket06EvalFactory(false), "--allow-known-failures", allow)
	if code != protocol.ExitChangesRequested {
		t.Fatalf("unexpected failure exit=%d want 10 stderr=%s report=%+v", code, stderr, report)
	}
	if report.AcceptancePassed || len(report.UnexpectedFailures) != 1 || report.UnexpectedFailures[0] != "neg-99-unexpected-failure" {
		t.Fatalf("unexpected failure acceptance mismatch: %+v", report)
	}
	if len(report.AcceptanceGateFailures) == 0 {
		t.Fatalf("unexpected clean failure must keep acceptance gate failures: %+v", report)
	}
	if !strings.Contains(stderr, "") && code == protocol.ExitApproved {
		t.Fatal("unexpected failure must not exit 0")
	}
}
