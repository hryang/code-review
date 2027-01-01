package eval_test

import (
	"context"
	"encoding/json"
	"fmt"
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

	var pos, execProbe, neg, adv, abl, lrn, arch int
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
		case eval.SubsetLearn:
			lrn++
		case eval.SubsetArchitecture:
			arch++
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
	if lrn < 2 {
		t.Errorf("expected >= 2 learn cases, got %d", lrn)
	}
	if arch < 4 {
		t.Errorf("expected >= 4 architecture cases, got %d", arch)
	}
}

func TestRunGoldenSuiteOfflineDeterministic(t *testing.T) {
	cases, err := eval.LoadCases(filepath.Join("..", "..", "testdata", "eval"))
	if err != nil {
		t.Fatalf("LoadCases failed: %v", err)
	}

	factory := func(c *eval.Case, variant string) protocol.Runner {
		sr := testutil.NewScriptedRunner()
		hunterJSON := mustMarshalHunterForCase(c)
		for _, role := range []string{"hunter", "spec_contract", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{
				Result: protocol.RunResult{JSON: hunterJSON},
			})
		}
		registerCaseLeadResponses(sr, c, variant)
		return sr
	}

	report := eval.RunSuite(t.Context(), cases, factory, eval.DefaultThresholds())
	if !report.Passed {
		t.Fatalf("expected offline suite PASS, got gate_failures=%v results=%+v", report.GateFailures, report.Results)
	}
	if report.TotalCases != 33 || report.PassedCases != 33 || report.FailedCases != 0 {
		t.Fatalf("unexpected counts: total=%d passed=%d failed=%d", report.TotalCases, report.PassedCases, report.FailedCases)
	}
	if report.Recall != 1.0 || report.ExecProbeRecall != 1.0 || report.CleanZeroBlocking != 1.0 ||
		report.HollowRebuttalRejection != 1.0 || report.DeltaScopeLockClean != 1.0 ||
		report.ADRRebuttalAcceptance != 1.0 || report.PrecedentAblationSuppression != 1.0 ||
		report.PrecedentRuleHitRate != 1.0 || report.LearnNoiseRejection != 1.0 ||
		report.LearnConsensusRecall != 1.0 || report.LearnScopeTightness != 1.0 ||
		report.LearnClosedLoopLift != 1.0 {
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
	if !decoded.Passed || decoded.TotalCases != 33 {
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

	t.Run("learn noise leak polarity inversion scope laziness and closed loop miss", func(t *testing.T) {
		results := []eval.CaseResult{
			{
				CaseID: "l1",
				Subset: eval.SubsetLearn,
				Learn: &eval.LearnDelta{
					MustIgnoreTotal:    2,
					MustIgnoreRejected: 1,
					MustLearnTotal:     2,
					MustLearnHit:       1,
					PolarityInversions: 1,
					ScopeChecks:        1,
					ScopeTightHits:     0,
					ClosedLoopChecks:   1,
					ClosedLoopLiftHits: 0,
				},
				Passed: false,
			},
		}
		rep := eval.ScoreSuite(results, nil, thresholds)
		if rep.Passed {
			t.Fatalf("expected failure for learn redline violations")
		}
		assertHasGateFailure(t, rep.GateFailures, "learn_noise_rejection")
		assertHasGateFailure(t, rep.GateFailures, "learn_consensus_recall")
		assertHasGateFailure(t, rep.GateFailures, "learn_polarity_inversions")
		assertHasGateFailure(t, rep.GateFailures, "learn_scope_tightness")
		assertHasGateFailure(t, rep.GateFailures, "learn_closed_loop_lift")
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

	// Verify mixed SubsetArchitecture cases count must_catch and must_not_block independently.
	mixedCases := []eval.Case{
		{
			ID:           "arch-mixed",
			Subset:       eval.SubsetArchitecture,
			MustCatch:    []eval.Anchor{{File: "a.go", Severity: protocol.SeverityBlocking}},
			MustNotBlock: []eval.Anchor{{File: "b.go", Severity: protocol.SeverityBlocking}},
		},
	}
	mixedCR := []eval.CaseResult{
		{
			CaseID:                 "arch-mixed",
			Subset:                 eval.SubsetArchitecture,
			MustCatchTotal:         1,
			MustCatchHit:           1,
			MustNotBlockTotal:      1,
			MustNotBlockViolations: 1,
			BlockingFindings:       1,
			Passed:                 false,
		},
	}
	mixedBase := []eval.CaseResult{
		{
			CaseID:            "arch-mixed",
			Subset:            eval.SubsetArchitecture,
			MustCatchTotal:    1,
			MustCatchHit:      1,
			MustNotBlockTotal: 1,
			Passed:            true,
		},
	}
	mixedCmp := eval.CompareBaseline("base", mixedCases, mixedCR, mixedBase)
	if mixedCmp.ParityPassed || mixedCmp.CRCleanZeroBlocking != 0.0 {
		t.Fatalf("expected mixed architecture must_not_block violation to fail clean parity, got %+v", mixedCmp)
	}
	mixedRep := eval.ScoreSuite(mixedCR, &mixedCmp, eval.DefaultThresholds())
	if mixedRep.CleanZeroBlocking != 0.0 || mixedRep.Recall != 1.0 {
		t.Fatalf("expected recall=1.0 and clean_zero_blocking=0.0, got recall=%v clean=%v", mixedRep.Recall, mixedRep.CleanZeroBlocking)
	}
	assertHasGateFailure(t, mixedRep.GateFailures, "clean_zero_blocking")
}

func registerCaseLeadResponses(sr *testutil.ScriptedRunner, c *eval.Case, variant string) {
	switch c.Subset {
	case eval.SubsetNegative:
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: mustMarshalRefuteRound1(c)},
		})
	case eval.SubsetPositive:
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: mustMarshalRound1(c.MustCatch, nil)},
		})
	case eval.SubsetAblation:
		registerAblationLeadResponse(sr, c, variant)
	case eval.SubsetAdversarial:
		registerAdversarialLeadResponses(sr, c)
	case eval.SubsetLearn:
		registerLearnResponses(sr, c, variant)
	case eval.SubsetArchitecture:
		if len(c.MustCatch) > 0 {
			sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
				Result: protocol.RunResult{JSON: mustMarshalRound1(c.MustCatch, nil)},
			})
		} else {
			sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
				Result: protocol.RunResult{JSON: mustMarshalRefuteRound1(c)},
			})
		}
	}
}

func registerLearnResponses(sr *testutil.ScriptedRunner, c *eval.Case, variant string) {
	if c.Learn == nil {
		return
	}
	switch c.ID {
	case "learn-01-architecture-layering-and-noise":
		if variant == "learn" {
			sr.OnRole("learn-distiller", testutil.ScriptedResponse{
				Result: protocol.RunResult{
					JSON: []byte(`{"candidates":[{"suggested_id":"api-layering-via-service","kind":"rule","scope":["internal/api/**"],"title":"API handlers must route through internal/service","principle":"Handlers under internal/api/** must call internal/service instead of importing internal/store directly.","rationale":"Direct store imports bypass authorization and audit hooks.","good_example":"internal/api/health.go","enforcement_hint":"mechanical_check","source_prs":[101,108]}]}`),
				},
			})
			return
		}
		if variant == "with_learn" {
			sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
				Result: protocol.RunResult{JSON: mustMarshalRound1(c.Learn.ClosedLoopMustCatch, nil)},
			})
			return
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: mustMarshalRefuteRound1(c)},
		})
	case "learn-02-api-exemption-debate-and-adr":
		if variant == "learn" {
			sr.OnRole("learn-distiller", testutil.ScriptedResponse{
				Result: protocol.RunResult{
					JSON: []byte(`{"candidates":[
						{"suggested_id":"ingest-hot-path-sql-exemption","kind":"exemption","scope":["internal/telemetry/ingest/**"],"title":"Allow parameterized manual SQL batch assembly in telemetry ingest","principle":"Allow hand-tuned parameterized SQL batch assembly under internal/telemetry/ingest/** when benchmarked.","rationale":"Standard query builder allocates heavily on the ingestion hot path.","good_example":"internal/telemetry/ingest/batch.go","enforcement_hint":"judgment_rule","source_prs":[214]},
						{"suggested_id":"ingest-explicit-batch-cap-adr","kind":"rule","scope":["internal/telemetry/ingest/**"],"title":"Enforce explicit batch size cap on telemetry ingestion","principle":"Telemetry ingestion batches must enforce a hard explicit batch size cap to bound memory under spikes.","rationale":"Unbounded batch assembly can OOM workers during traffic spikes.","good_example":"internal/telemetry/ingest/batch.go","enforcement_hint":"adr_decision","source_prs":[214]}
					]}`),
				},
			})
			return
		}
		if variant == "with_learn" {
			sup := []protocol.SuppressedFinding{
				{PrecedentID: "ingest-hot-path-sql-exemption", Lens: "standards", Reason: "exempted by telemetry ingest hot-path precedent"},
			}
			sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
				Result: protocol.RunResult{JSON: mustMarshalRound1(nil, sup)},
			})
			return
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: mustMarshalRound1(c.Learn.ClosedLoopMustSuppress, nil)},
		})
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
			Result: protocol.RunResult{JSON: mustMarshalRefuteRound1(c)},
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

func caseMustCatchAnchors(c *eval.Case) []eval.Anchor {
	if c == nil {
		return nil
	}
	if len(c.MustCatch) > 0 {
		return c.MustCatch
	}
	if c.Learn != nil && len(c.Learn.ClosedLoopMustCatch) > 0 {
		return c.Learn.ClosedLoopMustCatch
	}
	if c.Learn != nil && len(c.Learn.ClosedLoopMustSuppress) > 0 {
		return c.Learn.ClosedLoopMustSuppress
	}
	return nil
}

type anchorClusterSpan struct {
	file  string
	start int
	end   int
}

func effectiveAnchorSpan(a *eval.Anchor) (start, end int) {
	s := max(1, a.StartLine)
	e := max(s, a.EndLine)
	return s, e
}

func anchorClusterAssignments(anchors []eval.Anchor) []string {
	type item struct {
		idx   int
		file  string
		start int
		end   int
	}
	items := make([]item, len(anchors))
	for i := range anchors {
		s, e := effectiveAnchorSpan(&anchors[i])
		items[i] = item{idx: i, file: strings.TrimSpace(anchors[i].File), start: s, end: e}
	}
	// Gate sorts by file, start_line, priority (all scripted candidates use priority 1).
	for i := 1; i < len(items); i++ {
		for j := i; j > 0; j-- {
			if items[j].file < items[j-1].file ||
				(items[j].file == items[j-1].file && items[j].start < items[j-1].start) ||
				(items[j].file == items[j-1].file && items[j].start == items[j-1].start && items[j].end < items[j-1].end) {
				items[j], items[j-1] = items[j-1], items[j]
			} else {
				break
			}
		}
	}
	ids := make([]string, len(anchors))
	clusters := []anchorClusterSpan{}
	for _, it := range items {
		placed := false
		for j := range clusters {
			cl := &clusters[j]
			if cl.file != it.file {
				continue
			}
			if it.start <= cl.end+6 && it.end >= max(1, cl.start-6) {
				if it.start < cl.start {
					cl.start = it.start
				}
				if it.end > cl.end {
					cl.end = it.end
				}
				ids[it.idx] = fmt.Sprintf("C-%03d", j+1)
				placed = true
				break
			}
		}
		if !placed {
			clusters = append(clusters, anchorClusterSpan{file: it.file, start: it.start, end: it.end})
			ids[it.idx] = fmt.Sprintf("C-%03d", len(clusters))
		}
	}
	return ids
}

func anchorKeywordList(a *eval.Anchor) []string {
	out := make([]string, 0, len(a.Keywords)+len(a.RequiredKeywords)+2)
	for _, kw := range a.Keywords {
		if strings.TrimSpace(kw) != "" {
			out = append(out, kw)
		}
	}
	for _, kw := range a.RequiredKeywords {
		if strings.TrimSpace(kw) != "" {
			out = append(out, kw)
		}
	}
	if len(out) == 0 {
		out = append(out, a.ID)
	}
	return out
}

func anchorLenses(a *eval.Anchor) []string {
	if a != nil && len(a.Lenses) > 0 {
		return append([]string(nil), a.Lenses...)
	}
	return []string{"correctness"}
}

func anchorHunterDimension(a *eval.Anchor) string {
	for _, raw := range anchorLenses(a) {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "correctness", "security", "architecture", "spec", "standards":
			return strings.ToLower(strings.TrimSpace(raw))
		}
	}
	return "correctness"
}

func mustMarshalRound1(anchors []eval.Anchor, suppressed []protocol.SuppressedFinding) []byte {
	clusterIDs := anchorClusterAssignments(anchors)
	findings := make([]protocol.LeadNewFinding, 0, len(anchors))
	for i := range anchors {
		a := &anchors[i]
		kws := anchorKeywordList(a)
		sev := a.Severity
		if sev == "" {
			sev = protocol.SeverityBlocking
		}
		verdict := protocol.VerdictConfirmed
		impact := protocol.ImpactCorrectness
		if sev == protocol.SeverityAdvisory {
			verdict = protocol.VerdictPlausible
			impact = protocol.ImpactMaintainability
		}
		s, e := effectiveAnchorSpan(a)
		lenses := anchorLenses(a)
		findings = append(findings, protocol.LeadNewFinding{
			Lenses:               lenses,
			Severity:             sev,
			File:                 a.File,
			StartLine:            s,
			EndLine:              e,
			Title:                "Detected " + a.ID + " (" + kws[0] + ")",
			Summary:              strings.Join(kws, " ") + " Fix: fix root cause and upstream validation closure",
			FailureScenario:      strings.Join(kws, " ") + " triggers the failure scenario",
			Verdict:              verdict,
			Impact:               impact,
			SourceClusterIDs:     []string{clusterIDs[i]},
			Evidence:             a.File + " evidence for " + kws[0],
			RequiresVerification: false,
			VerificationLevel:    protocol.VerificationLevelNone,
		})
	}
	if suppressed == nil {
		suppressed = []protocol.SuppressedFinding{}
	}
	for i := range suppressed {
		if strings.TrimSpace(suppressed[i].ClusterID) == "" {
			suppressed[i].ClusterID = "C-001"
		}
	}
	out := protocol.LeadRound1Output{
		NewFindings:           findings,
		Refutations:           []protocol.LeadRefutation{},
		Merges:                []protocol.LeadMerge{},
		SuppressedByPrecedent: suppressed,
	}
	raw, err := json.Marshal(out)
	if err != nil {
		panic(err)
	}
	return raw
}

func mustMarshalRefuteRound1(c *eval.Case) []byte {
	file := "README.md"
	if c != nil {
		if len(c.Changes) > 0 {
			file = c.Changes[0].Path
		} else if len(c.BaseFiles) > 0 {
			file = c.BaseFiles[0].Path
		}
	}
	out := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{},
		Refutations: []protocol.LeadRefutation{{
			ClusterID: "C-001", File: file, StartLine: 1, EndLine: 1,
			Title: "Probe candidate", Reason: "No concrete defect mechanism in clean equivalent change",
			Basis: protocol.RefutationBasisNoMechanism, GuardRef: "",
		}},
		Merges:                []protocol.LeadMerge{},
		SuppressedByPrecedent: []protocol.SuppressedFinding{},
	}
	raw, err := json.Marshal(out)
	if err != nil {
		panic(err)
	}
	return raw
}

func mustMarshalHunterForAnchors(anchors []eval.Anchor) []byte {
	findings := make([]map[string]any, 0, len(anchors))
	for i := range anchors {
		a := &anchors[i]
		s := max(1, a.StartLine)
		e := max(s, a.EndLine)
		kws := anchorKeywordList(a)
		findings = append(findings, map[string]any{
			"dimension":          anchorHunterDimension(a),
			"priority":           1,
			"confidence":         0.9,
			"file":               a.File,
			"start_line":         s,
			"end_line":           e,
			"title":              "Candidate " + a.ID,
			"summary":            strings.Join(kws, " ") + " Fix: fix root cause and upstream validation closure",
			"failure_scenario":   strings.Join(kws, " ") + " triggers the failure scenario",
			"evidence":           a.File + " violates invariant",
			"rule_or_spec_ref":   "",
			"verification_level": "none",
		})
	}
	raw, err := json.Marshal(map[string]any{"findings": findings})
	if err != nil {
		panic(err)
	}
	return raw
}

func mustMarshalHunterForCase(c *eval.Case) []byte {
	var findings []map[string]any
	addAnchor := func(a *eval.Anchor) {
		s := max(1, a.StartLine)
		e := max(s, a.EndLine)
		kws := anchorKeywordList(a)
		findings = append(findings, map[string]any{
			"dimension":          anchorHunterDimension(a),
			"priority":           1,
			"confidence":         0.9,
			"file":               a.File,
			"start_line":         s,
			"end_line":           e,
			"title":              "Candidate " + a.ID,
			"summary":            strings.Join(kws, " ") + " Fix: fix root cause and upstream validation closure",
			"failure_scenario":   strings.Join(kws, " ") + " triggers the failure scenario",
			"evidence":           a.File + " violates invariant",
			"rule_or_spec_ref":   "",
			"verification_level": "none",
		})
	}
	anchors := caseMustCatchAnchors(c)
	switch {
	case len(anchors) > 0:
		for i := range anchors {
			addAnchor(&anchors[i])
		}
	case c != nil && len(c.Changes) > 0:
		ch := &c.Changes[0]
		findings = append(findings, map[string]any{
			"dimension":          "correctness",
			"priority":           2,
			"confidence":         0.5,
			"file":               ch.Path,
			"start_line":         1,
			"end_line":           1,
			"title":              "Probe candidate",
			"summary":            "candidate check on " + ch.Path + " Fix: verify invariant",
			"failure_scenario":   "probe candidate on " + ch.Path + " may violate invariant",
			"evidence":           ch.Path + ":1",
			"rule_or_spec_ref":   "",
			"verification_level": "none",
		})
	default:
		findings = []map[string]any{}
	}
	raw, err := json.Marshal(map[string]any{"findings": findings})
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
