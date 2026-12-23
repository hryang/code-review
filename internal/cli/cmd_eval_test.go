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
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{
				Result: protocol.RunResult{Output: "## " + role + "\nChecked.\n"},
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
						JSON: []byte(`{"new_findings":[{"lenses":["standards"],"severity":"blocking","file":"internal/api/invoices.go","start_line":3,"end_line":7,"title":"Direct internal/store import breaks layering","summary":"Route through internal/service","evidence":"internal/api/invoices.go:3 import store","rule_or_spec_ref":"api-layering-via-service","requires_verification":false}],"suppressed_by_precedent":[]}`),
					},
				})
			default:
				sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
					Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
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
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "ok"}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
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
