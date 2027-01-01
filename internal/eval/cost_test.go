package eval_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/eval"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestEvalRunCaseAccumulatesRunnerUsage(t *testing.T) {
	c := &eval.Case{
		ID:     "cost-accum",
		Subset: eval.SubsetNegative,
		Changes: []eval.FileSpec{{
			Path:    "calc.go",
			Content: "package calc\n\nfunc Add(a, b int) int { return a + b }\n",
		}},
	}

	sr := testutil.NewScriptedRunner()
	usage := protocol.TokenUsage{
		InputTokens: 100,
		NumTurns:    2,
		CostUSD:     0.5,
	}
	sr.SetDefault(testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"findings":[]}`), Tokens: usage},
	})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON:   []byte(`{"new_findings":[],"refutations":[],"merges":[],"suppressed_by_precedent":[]}`),
			Tokens: usage,
		},
	})

	res := eval.RunCase(t.Context(), c, func(_ *eval.Case, _ string) protocol.Runner {
		return sr
	})
	calls := len(sr.Requests())
	if calls == 0 {
		t.Fatal("expected at least one runner invocation")
	}
	if res.InputTokens == nil || *res.InputTokens != int64(calls)*100 {
		t.Fatalf("input_tokens=%v, want %d over %d calls", res.InputTokens, calls*100, calls)
	}
	if res.NumTurns == nil || *res.NumTurns != calls*2 {
		t.Fatalf("num_turns=%v, want %d over %d calls", res.NumTurns, calls*2, calls)
	}
	if res.CostUSD == nil || math.Abs(*res.CostUSD-float64(calls)*0.5) > 1e-9 {
		t.Fatalf("cost_usd=%v, want %v over %d calls", res.CostUSD, float64(calls)*0.5, calls)
	}
}

func TestEvalRunCaseOmitsUnreportedUsage(t *testing.T) {
	c := &eval.Case{
		ID:     "cost-omit",
		Subset: eval.SubsetNegative,
		Changes: []eval.FileSpec{{
			Path:    "readme.md",
			Content: "# Updated\n",
		}},
	}

	sr := testutil.NewScriptedRunner()
	sr.SetDefault(testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"findings":[]}`)},
	})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"refutations":[],"merges":[],"suppressed_by_precedent":[]}`)},
	})

	res := eval.RunCase(t.Context(), c, func(_ *eval.Case, _ string) protocol.Runner {
		return sr
	})
	if res.InputTokens != nil || res.NumTurns != nil || res.CostUSD != nil {
		t.Fatalf("expected omitted usage fields, got input=%v turns=%v cost=%v", res.InputTokens, res.NumTurns, res.CostUSD)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal case result: %v", err)
	}
	for _, field := range []string{`"input_tokens"`, `"num_turns"`, `"cost_usd"`} {
		if strings.Contains(string(raw), field) {
			t.Fatalf("expected %s omitted when runner does not report it: %s", field, raw)
		}
	}
}

func TestEvalReportAggregatesUsageAndOmitsAbsentTotals(t *testing.T) {
	input1 := int64(120)
	input2 := int64(180)
	turns1 := 2
	turns2 := 4
	cost1 := 0.25
	cost2 := 0.75
	results := []eval.CaseResult{
		{
			CaseID:      "c1",
			Subset:      eval.SubsetNegative,
			InputTokens: &input1,
			NumTurns:    &turns1,
			CostUSD:     &cost1,
			Passed:      true,
		},
		{
			CaseID:      "c2",
			Subset:      eval.SubsetNegative,
			InputTokens: &input2,
			NumTurns:    &turns2,
			CostUSD:     &cost2,
			Passed:      true,
		},
		{
			CaseID: "c3",
			Subset: eval.SubsetNegative,
			Passed: true,
		},
	}
	report := eval.ScoreSuite(results, nil, eval.DefaultThresholds())
	if report.TotalInputTokens == nil || *report.TotalInputTokens != 300 {
		t.Fatalf("total_input_tokens=%v, want 300", report.TotalInputTokens)
	}
	if report.TotalCostUSD == nil || math.Abs(*report.TotalCostUSD-1.0) > 1e-9 {
		t.Fatalf("total_cost_usd=%v, want 1.0", report.TotalCostUSD)
	}
	if report.AvgTurns == nil || math.Abs(*report.AvgTurns-3.0) > 1e-9 {
		t.Fatalf("avg_turns=%v, want 3.0 over reported cases", report.AvgTurns)
	}
	md := eval.FormatMarkdownReport(&report)
	for _, want := range []string{"Total Input Tokens", "Avg Turns", "Total Cost"} {
		if !strings.Contains(md, want) {
			t.Fatalf("markdown report missing %q:\n%s", want, md)
		}
	}

	empty := eval.ScoreSuite([]eval.CaseResult{{CaseID: "clean", Subset: eval.SubsetNegative, Passed: true}}, nil, eval.DefaultThresholds())
	if empty.TotalInputTokens != nil || empty.TotalCostUSD != nil || empty.AvgTurns != nil {
		t.Fatalf("expected omitted totals when no usage reported, got input=%v cost=%v turns=%v",
			empty.TotalInputTokens, empty.TotalCostUSD, empty.AvgTurns)
	}
	raw, err := eval.FormatJSONReport(&empty)
	if err != nil {
		t.Fatalf("format json report: %v", err)
	}
	for _, field := range []string{`"total_input_tokens"`, `"total_cost_usd"`, `"avg_turns"`} {
		if strings.Contains(string(raw), field) {
			t.Fatalf("expected %s omitted from empty report: %s", field, raw)
		}
	}
}
