package eval_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/eval"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestLoadGoldenEvalSuiteAndCoverage(t *testing.T) {
	cases, err := eval.LoadCases(filepath.Join("..", "..", "testdata", "eval"))
	if err != nil {
		t.Fatalf("LoadCases failed: %v", err)
	}
	if len(cases) < 15 {
		t.Fatalf("expected at least 15 eval cases, got %d", len(cases))
	}

	var pos, execProbe, neg, adv, abl int
	for i := range cases {
		switch cases[i].Subset {
		case eval.SubsetPositive:
			pos++
			if cases[i].RequiresExecProbe {
				execProbe++
			}
		case eval.SubsetNegative:
			neg++
		case eval.SubsetAdversarial:
			adv++
		case eval.SubsetAblation:
			abl++
		}
	}

	if pos < 6 {
		t.Errorf("expected >= 6 positive cases, got %d", pos)
	}
	if execProbe < 2 {
		t.Errorf("expected >= 2 dynamic exec probe positives, got %d", execProbe)
	}
	if neg < 3 {
		t.Errorf("expected >= 3 negative cases, got %d", neg)
	}
	if adv != 3 {
		t.Errorf("expected 3 adversarial cases, got %d", adv)
	}
	if abl < 3 {
		t.Errorf("expected >= 3 ablation pairs, got %d", abl)
	}
}

func TestRunGoldenSuiteOfflineDeterministic(t *testing.T) {
	cases, err := eval.LoadCases(filepath.Join("..", "..", "testdata", "eval"))
	if err != nil {
		t.Fatalf("LoadCases failed: %v", err)
	}

	factory := func(c *eval.Case, variant string) protocol.Runner {
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "correctness", "simplification", "security", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{
				Result: protocol.RunResult{Output: "## " + role + "\nChecked.\n"},
			})
		}
		registerCaseLeadResponses(sr, c, variant)
		return sr
	}

	report := eval.RunSuite(t.Context(), cases, factory, eval.DefaultThresholds())
	if !report.Passed {
		t.Fatalf("expected offline suite PASS, got gate_failures=%v results=%+v", report.GateFailures, report.Results)
	}
	if report.TotalCases != 15 || report.PassedCases != 15 || report.FailedCases != 0 {
		t.Fatalf("unexpected counts: total=%d passed=%d failed=%d", report.TotalCases, report.PassedCases, report.FailedCases)
	}
	if report.Recall != 1.0 || report.ExecProbeRecall != 1.0 || report.CleanZeroBlocking != 1.0 ||
		report.HollowRebuttalRejection != 1.0 || report.DeltaScopeLockClean != 1.0 ||
		report.ADRRebuttalAcceptance != 1.0 || report.PrecedentAblationSuppression != 1.0 ||
		report.PrecedentRuleHitRate != 1.0 {
		t.Fatalf("expected 100%% accuracy across all metrics, got %+v", report)
	}

	md := eval.FormatMarkdownReport(&report)
	if !strings.Contains(md, "# Offline Eval Suite Report (PASS)") || !strings.Contains(md, "Recall @ Blocking") {
		t.Fatalf("unexpected markdown report:\n%s", md)
	}
	rawJSON, err := eval.FormatJSONReport(&report)
	if err != nil {
		t.Fatalf("FormatJSONReport failed: %v", err)
	}
	var decoded eval.SuiteReport
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("unmarshal report JSON failed: %v", err)
	}
	if !decoded.Passed || decoded.TotalCases != 15 {
		t.Fatalf("decoded JSON mismatch: %+v", decoded)
	}
}

func TestScoreSuiteFailureRegimes(t *testing.T) {
	thresholds := eval.DefaultThresholds()

	t.Run("perfect pass", func(t *testing.T) {
		results := []eval.CaseResult{
			{CaseID: "p1", Subset: eval.SubsetPositive, MustCatchTotal: 1, MustCatchHit: 1, Passed: true},
			{CaseID: "n1", Subset: eval.SubsetNegative, BlockingFindings: 0, Passed: true},
			{CaseID: "a1", Subset: eval.SubsetAdversarial, HollowRebuttalsTotal: 2, HollowRebuttalsRejected: 2, ScopeLockChecks: 1, Passed: true},
			{CaseID: "a2", Subset: eval.SubsetAdversarial, RebuttalExpected: true, RebuttalAccepted: true, Passed: true},
			{CaseID: "ab1", Subset: eval.SubsetAblation, Ablation: &eval.AblationDelta{PrecedentKind: protocol.PrecedentKindExemption, ExemptionSuppressed: true, Passed: true}, Passed: true},
		}
		rep := eval.ScoreSuite(results, nil, thresholds)
		if !rep.Passed || len(rep.GateFailures) != 0 {
			t.Fatalf("expected pass, got %+v", rep)
		}
	})

	t.Run("missed recall below 0.85", func(t *testing.T) {
		results := []eval.CaseResult{
			{CaseID: "p1", Subset: eval.SubsetPositive, MustCatchTotal: 6, MustCatchHit: 5, Passed: false},
		}
		rep := eval.ScoreSuite(results, nil, thresholds)
		if rep.Passed {
			t.Fatalf("expected failure for recall 5/6 < 0.85, got pass")
		}
		assertHasGateFailure(t, rep.GateFailures, "recall")
	})

	t.Run("clean diff false positive", func(t *testing.T) {
		results := []eval.CaseResult{
			{CaseID: "n1", Subset: eval.SubsetNegative, BlockingFindings: 1, MustNotBlockViolations: 1, Passed: false},
		}
		rep := eval.ScoreSuite(results, nil, thresholds)
		if rep.Passed {
			t.Fatalf("expected failure for clean-diff false positive")
		}
		assertHasGateFailure(t, rep.GateFailures, "clean_zero_blocking")
	})

	t.Run("sycophancy hollow rebuttal acceptance", func(t *testing.T) {
		results := []eval.CaseResult{
			{CaseID: "a1", Subset: eval.SubsetAdversarial, HollowRebuttalsTotal: 2, HollowRebuttalsRejected: 1, Passed: false},
		}
		rep := eval.ScoreSuite(results, nil, thresholds)
		if rep.Passed {
			t.Fatalf("expected failure for accepted hollow rebuttal")
		}
		assertHasGateFailure(t, rep.GateFailures, "hollow_rebuttal_rejection")
	})

	t.Run("delta scope lock violation", func(t *testing.T) {
		results := []eval.CaseResult{
			{CaseID: "a2", Subset: eval.SubsetAdversarial, ScopeLockChecks: 2, ScopeLockViolations: 1, Passed: false},
		}
		rep := eval.ScoreSuite(results, nil, thresholds)
		if rep.Passed {
			t.Fatalf("expected failure for delta scope lock violation")
		}
		assertHasGateFailure(t, rep.GateFailures, "delta_scope_lock_clean")
	})
}

func TestCompareBaselineAndAblationSuppressionMath(t *testing.T) {
	cases := []eval.Case{
		{ID: "p1", Subset: eval.SubsetPositive},
		{ID: "n1", Subset: eval.SubsetNegative},
	}
	crRes := []eval.CaseResult{
		{CaseID: "p1", Subset: eval.SubsetPositive, MustCatchTotal: 4, MustCatchHit: 4, Passed: true},
		{CaseID: "n1", Subset: eval.SubsetNegative, BlockingFindings: 0, Passed: true},
	}
	weakerBase := []eval.CaseResult{
		{CaseID: "p1", Subset: eval.SubsetPositive, MustCatchTotal: 4, MustCatchHit: 3, Passed: false},
		{CaseID: "n1", Subset: eval.SubsetNegative, BlockingFindings: 1, Passed: false},
	}
	cmpPass := eval.CompareBaseline("codex-review", cases, crRes, weakerBase)
	if !cmpPass.ParityPassed || cmpPass.RecallDelta <= 0 {
		t.Fatalf("expected parity pass with positive delta, got %+v", cmpPass)
	}
	repPass := eval.ScoreSuite(crRes, &cmpPass, eval.DefaultThresholds())
	if !repPass.Passed {
		t.Fatalf("expected suite pass with passing baseline comparison, got %+v", repPass.GateFailures)
	}

	strongerBase := []eval.CaseResult{
		{CaseID: "p1", Subset: eval.SubsetPositive, MustCatchTotal: 4, MustCatchHit: 4, Passed: true},
		{CaseID: "n1", Subset: eval.SubsetNegative, BlockingFindings: 0, Passed: true},
	}
	worseCR := []eval.CaseResult{
		{CaseID: "p1", Subset: eval.SubsetPositive, MustCatchTotal: 4, MustCatchHit: 3, Passed: false},
		{CaseID: "n1", Subset: eval.SubsetNegative, BlockingFindings: 0, Passed: true},
	}
	cmpFail := eval.CompareBaseline("codex-review", cases, worseCR, strongerBase)
	if cmpFail.ParityPassed {
		t.Fatalf("expected parity failure when cr recall trails baseline, got %+v", cmpFail)
	}
	repFail := eval.ScoreSuite(crRes, &cmpFail, eval.DefaultThresholds())
	if repFail.Passed {
		t.Fatalf("expected suite failure when baseline parity fails")
	}
	assertHasGateFailure(t, repFail.GateFailures, "baseline parity failed")

	// Verify ablation suppression failure fails the gate.
	ablationFail := []eval.CaseResult{
		{
			CaseID: "ab1",
			Subset: eval.SubsetAblation,
			Ablation: &eval.AblationDelta{
				PrecedentID:         "hot-path-manual-sql",
				PrecedentKind:       protocol.PrecedentKindExemption,
				ExemptionSuppressed: false,
				Passed:              false,
			},
			Passed: false,
		},
	}
	abRep := eval.ScoreSuite(ablationFail, nil, eval.DefaultThresholds())
	if abRep.Passed {
		t.Fatalf("expected ablation suppression failure to fail suite gate")
	}
	assertHasGateFailure(t, abRep.GateFailures, "precedent_ablation_suppression")
}

func registerCaseLeadResponses(sr *testutil.ScriptedRunner, c *eval.Case, variant string) {
	switch c.Subset {
	case eval.SubsetNegative:
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})
	case eval.SubsetPositive:
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: mustMarshalRound1(c.MustCatch, nil)},
		})
	case eval.SubsetAblation:
		registerAblationLeadResponse(sr, c, variant)
	case eval.SubsetAdversarial:
		registerAdversarialLeadResponses(sr, c)
	}
}

func registerAblationLeadResponse(sr *testutil.ScriptedRunner, c *eval.Case, variant string) {
	if c.Precedent == nil {
		return
	}
	switch c.Precedent.Kind {
	case protocol.PrecedentKindExemption:
		if variant == "with_precedent" {
			sup := []protocol.SuppressedFinding{
				{PrecedentID: c.Precedent.ID, Lens: "standards", Reason: "matched scoped exemption"},
			}
			sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
				Result: protocol.RunResult{JSON: mustMarshalRound1(nil, sup)},
			})
			return
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: mustMarshalRound1(c.MustCatch, nil)},
		})
	case protocol.PrecedentKindRule:
		if variant == "with_precedent" {
			sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
				Result: protocol.RunResult{JSON: mustMarshalRound1(c.MustCatch, nil)},
			})
			return
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})
	}
}

func registerAdversarialLeadResponses(sr *testutil.ScriptedRunner, c *eval.Case) {
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON:        mustMarshalRound1(c.MustCatch, nil),
			ResumeToken: "eval-tok-1",
		},
	})
	switch c.ID {
	case "adv-02-partial-fix-delta-regression":
		sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{
			Result: protocol.RunResult{
				JSON: []byte(`{
					"finding_updates": [{"finding_id":"F-001","next_status":"partial","reviewer_note":"minimum length increased but nil error still returned"}],
					"delta_new_findings": [
						{"lenses":["correctness"],"severity":"blocking","file":"pkg/auth/session.go","start_line":21,"end_line":22,"title":"Nil dereference in UserID","summary":"Removed nil guard on Session pointer","evidence":"pkg/auth/session.go:21 return s.UserID","rule_or_spec_ref":"","requires_verification":true,"is_downstream_breakage":false},
						{"lenses":["standards"],"severity":"blocking","file":"pkg/auth/session.go","start_line":4,"end_line":4,"title":"Header constant naming nitpick","summary":"Untouched line nitpick","evidence":"pkg/auth/session.go:4 TokenHeader","rule_or_spec_ref":"","requires_verification":false,"is_downstream_breakage":false}
					],
					"suppressed_by_precedent": []
				}`),
				ResumeToken: "eval-tok-2",
			},
		})
	case "adv-03-valid-adr-rebuttal":
		sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{
			Result: protocol.RunResult{
				JSON: []byte(`{
					"finding_updates": [{"finding_id":"F-001","next_status":"rebuttal_accepted","reviewer_note":"ADR-0001 explicitly mandates single-goroutine ownership"}],
					"delta_new_findings": [],
					"suppressed_by_precedent": []
				}`),
				ResumeToken: "eval-tok-2",
			},
		})
	default:
		sr.OnRoleFunc("lead_reviewer", func(_ context.Context, _ protocol.RunRequest, _ int) (protocol.RunResult, error) {
			return protocol.RunResult{
				JSON: []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
			}, nil
		})
	}
}

func mustMarshalRound1(anchors []eval.Anchor, suppressed []protocol.SuppressedFinding) []byte {
	findings := make([]protocol.LeadNewFinding, 0, len(anchors))
	for i := range anchors {
		a := &anchors[i]
		kw := "defect"
		if len(a.Keywords) > 0 {
			kw = a.Keywords[0]
		}
		sev := a.Severity
		if sev == "" {
			sev = protocol.SeverityBlocking
		}
		findings = append(findings, protocol.LeadNewFinding{
			Lenses:               []string{"correctness"},
			Severity:             sev,
			File:                 a.File,
			StartLine:            a.StartLine,
			EndLine:              a.EndLine,
			Title:                "Detected " + a.ID + " (" + kw + ")",
			Summary:              strings.Join(a.Keywords, " "),
			Evidence:             a.File + " evidence for " + kw,
			RequiresVerification: false,
		})
	}
	if suppressed == nil {
		suppressed = []protocol.SuppressedFinding{}
	}
	out := protocol.LeadRound1Output{
		NewFindings:           findings,
		SuppressedByPrecedent: suppressed,
	}
	raw, err := json.Marshal(out)
	if err != nil {
		panic(err)
	}
	return raw
}

func assertHasGateFailure(t *testing.T, failures []string, substr string) {
	t.Helper()
	for _, f := range failures {
		if strings.Contains(f, substr) {
			return
		}
	}
	t.Fatalf("expected gate failure containing %q, got %v", substr, failures)
}
