package eval_test

import (
	"path/filepath"
	"testing"

	"github.com/hryang/code-review/internal/eval"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestRunLearnCaseRecordsAlreadyCaughtClosedLoopAnchor(t *testing.T) {
	cases, err := eval.LoadCases(filepath.Join("..", "..", "testdata", "eval"))
	if err != nil {
		t.Fatalf("LoadCases: %v", err)
	}
	var learnCase *eval.Case
	for i := range cases {
		if cases[i].ID == "learn-01-architecture-layering-and-noise" {
			learnCase = &cases[i]
			break
		}
	}
	if learnCase == nil {
		t.Fatal("learn-01 case not found")
	}

	factory := func(c *eval.Case, variant string) protocol.Runner {
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{
				Result: protocol.RunResult{Output: "## " + role + "\n- [blocking] pkg/a/a.go:1-1 | probe | Evidence: changed code violates invariant | Rule: - | Boundary: -\n"},
			})
		}
		if variant == "learn" {
			sr.OnRole("learn-distiller", testutil.ScriptedResponse{
				Result: protocol.RunResult{
					JSON: []byte(`{"candidates":[{"suggested_id":"api-layering-via-service","kind":"rule","scope":["internal/api/**"],"title":"API handlers must route through internal/service","principle":"Handlers under internal/api/** must call internal/service instead of importing internal/store directly.","rationale":"Direct store imports bypass authorization and audit hooks.","good_example":"internal/api/health.go","enforcement_hint":"mechanical_check","source_prs":[101,108]}]}`),
				},
			})
			return sr
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: mustMarshalRound1(c.Learn.ClosedLoopMustCatch, nil)},
		})
		return sr
	}

	res := eval.RunCase(t.Context(), learnCase, factory)
	if !res.Passed || len(res.FailureReasons) != 0 {
		t.Fatalf("RunCase failed: %v", res.FailureReasons)
	}
	if res.Learn == nil {
		t.Fatal("Learn delta is nil")
	}
	if res.Learn.ClosedLoopAlreadyCaught != 1 || res.Learn.ClosedLoopChecks != 0 || res.Learn.ClosedLoopLiftHits != 0 {
		t.Fatalf("closed-loop counters = already:%d checks:%d lift:%d, want 1/0/0",
			res.Learn.ClosedLoopAlreadyCaught, res.Learn.ClosedLoopChecks, res.Learn.ClosedLoopLiftHits)
	}
}
