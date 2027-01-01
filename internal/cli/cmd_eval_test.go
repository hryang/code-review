package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/eval"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestEvalCLIDefaultDirSubsetLearnBaselineAndExitCodes(t *testing.T) {
	moduleRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("abs module root: %v", err)
	}
	goldenDir := filepath.Join(moduleRoot, "testdata", "eval")

	learnFactory := func(c *eval.Case, variant string) protocol.Runner {
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"hunter", "spec_contract", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{
				Result: protocol.RunResult{JSON: []byte(`{"findings":[{"dimension":"standards","priority":1,"confidence":0.9,"file":"internal/api/invoices.go","start_line":3,"end_line":7,"title":"Direct internal/store import","summary":"Route through internal/service Fix: route API handlers through internal/service","failure_scenario":"handler imports internal/store directly bypassing service authorization","evidence":"internal/api/invoices.go:3","rule_or_spec_ref":"","verification_level":"none"}]}`)},
			})
		}
		if c.ID == "learn-01-architecture-layering-and-noise" {
			switch variant {
			case "learn":
				sr.OnRole("learn-distiller", testutil.ScriptedResponse{
					Result: protocol.RunResult{
						JSON: []byte(`{"candidates":[{"suggested_id":"api-layering-via-service","kind":"rule","scope":["internal/api/**"],"title":"API handlers must route through internal/service","principle":"Handlers under internal/api/** must call internal/service instead of importing internal/store directly.","rationale":"Direct store imports bypass authorization and audit hooks.","good_example":"internal/api/health.go","enforcement_hint":"mechanical_check","source_prs":[101,108]}]}`),
					},
				})
			case "with_learn":
				sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
					Result: protocol.RunResult{
						JSON: []byte(`{"new_findings":[{"lenses":["standards"],"severity":"blocking","file":"internal/api/invoices.go","start_line":3,"end_line":7,"title":"Direct internal/store import breaks layering","summary":"Route through internal/service Fix: route API handlers through internal/service","failure_scenario":"handler imports internal/store directly bypassing service authorization","verdict":"confirmed","impact":"correctness","source_cluster_ids":["C-001"],"evidence":"internal/api/invoices.go:3 import store","rule_or_spec_ref":"api-layering-via-service","requires_verification":false,"verification_level":"none"}],"refutations":[],"merges":[],"suppressed_by_precedent":[]}`),
					},
				})
			default:
				sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
					Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"refutations":[{"cluster_id":"C-001","file":"internal/api/invoices.go","start_line":3,"end_line":7,"title":"Direct internal/store import","reason":"no concrete layering defect","basis":"no_mechanism","guard_ref":""}],"merges":[],"suppressed_by_precedent":[]}`)},
				})
			}
		}
		return sr
	}

	// 1. Default <repo>/testdata/eval discovery with --subset learn --case learn-01... -> exit 0.
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"eval",
		"--subset", "learn",
		"--case", "learn-01-architecture-layering-and-noise",
		"--json",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir:           moduleRoot,
		HomeDir:           t.TempDir(),
		CRHome:            t.TempDir(),
		EvalRunnerFactory: learnFactory,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("eval --subset learn exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var learnReport eval.SuiteReport
	if unmarshalErr := json.Unmarshal(stdout.Bytes(), &learnReport); unmarshalErr != nil {
		t.Fatalf("unmarshal learn report: %v", unmarshalErr)
	}
	if !learnReport.Passed || learnReport.TotalCases != 1 || learnReport.LearnNoiseRejection != 1.0 || learnReport.LearnClosedLoopLift != 1.0 {
		t.Fatalf("unexpected learn report: %+v", learnReport)
	}

	// 2. Failing positive case -> exit 10 (gate failure) and Markdown stdout report.
	stdout.Reset()
	stderr.Reset()
	emptyFactory := func(_ *eval.Case, _ string) protocol.Runner {
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"hunter", "spec_contract", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"findings":[]}`)}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"refutations":[],"merges":[],"suppressed_by_precedent":[]}`)},
		})
		return sr
	}
	code = Execute(t.Context(), []string{
		"eval",
		"--dir", goldenDir,
		"--subset", "positive",
		"--case", "pos-01-concurrent-map-race",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir:           t.TempDir(),
		HomeDir:           t.TempDir(),
		CRHome:            t.TempDir(),
		EvalRunnerFactory: emptyFactory,
	})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("expected exit 10 on failed eval gate, got %d (stderr=%s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "# Offline Eval Suite Report (FAIL)") {
		t.Fatalf("expected markdown FAIL report on stdout, got:\n%s", stdout.String())
	}

	// 3. --baseline parity comparison on a clean negative case inside RepoFixture (zero repo write).
	fx := testutil.NewRepoFixture(t)
	snap := fx.SnapshotRealGitState()
	baselineFile := filepath.Join(t.TempDir(), "baseline.json")
	baseBytes, _ := json.Marshal(eval.SuiteReport{
		SchemaVersion: protocol.SchemaVersion,
		Results: []eval.CaseResult{
			{CaseID: "neg-01-clean-go-refactor", Subset: eval.SubsetNegative, BlockingFindings: 1, Passed: false},
		},
	})
	if writeErr := os.WriteFile(baselineFile, baseBytes, 0o600); writeErr != nil {
		t.Fatalf("write baseline: %v", writeErr)
	}
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{
		"eval",
		"--dir", goldenDir,
		"--subset", "negative",
		"--case", "neg-01-clean-go-refactor",
		"--baseline", baselineFile,
		"--min-recall", "0.9",
		"--json",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir:           fx.RepoDir,
		HomeDir:           fx.HomeDir,
		CRHome:            fx.CRHome,
		EvalRunnerFactory: emptyFactory,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("expected exit 0 with baseline, got %d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var baseRep eval.SuiteReport
	if unmarshalErr := json.Unmarshal(stdout.Bytes(), &baseRep); unmarshalErr != nil {
		t.Fatalf("unmarshal baseline report: %v", unmarshalErr)
	}
	if baseRep.Baseline == nil || !baseRep.Baseline.ParityPassed || baseRep.Thresholds.MinRecall != 0.9 {
		t.Fatalf("unexpected baseline report: %+v", baseRep)
	}
	fx.AssertWorkspaceUntouched(snap)

	// 4. Error cases: invalid --subset, missing default testdata/eval, empty filter -> exit 1.
	for _, args := range [][]string{
		{"eval", "--subset", "bogus"},
		{"eval", "--dir", goldenDir, "--case", "does-not-exist"},
		{"eval", "--dir", goldenDir, "--min-recall", "1.5"},
		{"eval", "--dir", goldenDir, "extra-arg"},
		{"eval"}, // fx.RepoDir lacks testdata/eval
	} {
		stdout.Reset()
		stderr.Reset()
		if bad := Execute(t.Context(), args, nil, &stdout, &stderr, Dependencies{
			WorkDir:           fx.RepoDir,
			HomeDir:           fx.HomeDir,
			CRHome:            fx.CRHome,
			EvalRunnerFactory: emptyFactory,
		}); bad != protocol.ExitRuntimeError {
			t.Errorf("args %v: got exit %d, want 1", args, bad)
		}
	}
}

func TestEvalQoderRunnerEndToEnd(t *testing.T) {
	moduleRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("abs module root: %v", err)
	}
	goldenDir := filepath.Join(moduleRoot, "testdata", "eval")

	var helpOut, helpErr bytes.Buffer
	if code := Execute(t.Context(), []string{"eval", "--help"}, nil, &helpOut, &helpErr, Dependencies{}); code != protocol.ExitApproved {
		t.Fatalf("eval --help exit=%d stderr=%s", code, helpErr.String())
	}
	if !strings.Contains(helpOut.String(), "agy|codex|qoder") {
		t.Fatalf("eval --help missing qoder runner option:\n%s", helpOut.String())
	}

	binDir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "eval-qoder.log")
	fakeQoder := filepath.Join(binDir, "qodercli")
	script := `#!/bin/sh
set -eu
prompt="$(cat)"
printf '%s\n' "$*" >> ` + logFile + `
case "$*" in
  *"--strict-mcp-config"*) ;;
  *) echo "missing --strict-mcp-config" >&2; exit 2 ;;
esac
case "$prompt" in
  *"<cr_hunter"*|*"<cr_spec_contract"*)
    case "$*" in
      *"--no-session-persistence"*) ;;
      *) echo "missing --no-session-persistence on hunter" >&2; exit 3 ;;
    esac
    printf '%s\n' '{"is_error":false,"result":"{\"findings\":[]}","usage":{"input_tokens":5,"output_tokens":3}}'
    ;;
  *"<cr_falsifier"*|*"<cr_reply_verifier"*)
    printf '%s\n' '{"session_id":"eval-lead-1","is_error":false,"result":"{\"new_findings\":[],\"refutations\":[],\"merges\":[],\"suppressed_by_precedent\":[]}","usage":{"input_tokens":10,"output_tokens":5}}'
    ;;
  *)
    case "$*" in
      *"--no-session-persistence"*) ;;
      *) echo "missing --no-session-persistence on verify" >&2; exit 3 ;;
    esac
    printf '%s\n' '{"is_error":false,"result":"## Verification\nNo issues found.","usage":{"input_tokens":5,"output_tokens":3}}'
    ;;
esac
`
	if writeErr := os.WriteFile(fakeQoder, []byte(script), 0o700); writeErr != nil { //nolint:gosec // G306: fake qodercli executable for test
		t.Fatalf("write fake qodercli: %v", writeErr)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	fx := testutil.NewRepoFixture(t)
	snap := fx.SnapshotRealGitState()

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"eval",
		"--dir", goldenDir,
		"--subset", "negative",
		"--case", "neg-01-clean-go-refactor",
		"--runner", "qoder",
		"--json",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("eval --runner qoder exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}

	var report eval.SuiteReport
	if unmarshalErr := json.Unmarshal(stdout.Bytes(), &report); unmarshalErr != nil {
		t.Fatalf("unmarshal report: %v\nraw=%s", unmarshalErr, stdout.String())
	}
	if !report.Passed || report.TotalCases != 1 {
		t.Fatalf("unexpected eval report: %+v", report)
	}

	rawLog, readErr := os.ReadFile(filepath.Clean(logFile))
	if readErr != nil {
		t.Fatalf("read eval qoder log: %v", readErr)
	}
	logText := string(rawLog)
	if logText == "" {
		t.Fatalf("expected fake qodercli to be invoked")
	}
	if strings.Contains(logText, "gemini-") {
		t.Fatalf("expected agy default models cleared for eval --runner qoder, log:\n%s", logText)
	}
	fx.AssertWorkspaceUntouched(snap)
}
