package eval_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/eval"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestBaselineComparisonRegressedAndNewlyPassedCases(t *testing.T) {
	cases := []eval.Case{
		{ID: "p1", Subset: eval.SubsetPositive},
		{ID: "n1", Subset: eval.SubsetNegative},
		{ID: "new-probe", Subset: eval.SubsetPositive},
	}
	baseline := []eval.CaseResult{
		{CaseID: "p1", Subset: eval.SubsetPositive, MustCatchTotal: 1, MustCatchHit: 1, Passed: true},
		{CaseID: "n1", Subset: eval.SubsetNegative, BlockingFindings: 1, Passed: false},
	}
	current := []eval.CaseResult{
		{CaseID: "p1", Subset: eval.SubsetPositive, MustCatchTotal: 1, MustCatchHit: 0, Passed: false},
		{CaseID: "n1", Subset: eval.SubsetNegative, BlockingFindings: 0, Passed: true},
		{CaseID: "new-probe", Subset: eval.SubsetPositive, MustCatchTotal: 1, MustCatchHit: 1, Passed: true},
	}
	cmp := eval.CompareBaseline("external", cases, current, baseline)
	if len(cmp.RegressedCases) != 1 || cmp.RegressedCases[0] != "p1" {
		t.Fatalf("regressed_cases = %v, want [p1]", cmp.RegressedCases)
	}
	if len(cmp.NewlyPassedCases) != 2 || cmp.NewlyPassedCases[0] != "n1" || cmp.NewlyPassedCases[1] != "new-probe" {
		t.Fatalf("newly_passed_cases = %v, want [n1 new-probe]", cmp.NewlyPassedCases)
	}

	// A new probe absent from the baseline that fails must NOT be counted as a regression.
	baselineAgain := []eval.CaseResult{
		{CaseID: "p1", Subset: eval.SubsetPositive, MustCatchTotal: 1, MustCatchHit: 1, Passed: true},
		{CaseID: "n1", Subset: eval.SubsetNegative, BlockingFindings: 0, Passed: true},
	}
	currentWithFailingNewProbe := []eval.CaseResult{
		{CaseID: "p1", Subset: eval.SubsetPositive, MustCatchTotal: 1, MustCatchHit: 1, Passed: true},
		{CaseID: "n1", Subset: eval.SubsetNegative, BlockingFindings: 0, Passed: true},
		{CaseID: "new-probe", Subset: eval.SubsetPositive, MustCatchTotal: 1, MustCatchHit: 0, Passed: false},
	}
	cmp2 := eval.CompareBaseline("external", cases, currentWithFailingNewProbe, baselineAgain)
	if len(cmp2.RegressedCases) != 0 {
		t.Fatalf("new probe absent from baseline must not count as regression: %v", cmp2.RegressedCases)
	}
	if len(cmp2.NewlyPassedCases) != 0 {
		t.Fatalf("newly_passed_cases = %v, want empty for failing new probe", cmp2.NewlyPassedCases)
	}

	raw, err := json.Marshal(cmp)
	if err != nil {
		t.Fatalf("marshal baseline comparison: %v", err)
	}
	if !strings.Contains(string(raw), `"regressed_cases":["p1"]`) || !strings.Contains(string(raw), `"newly_passed_cases":["n1","new-probe"]`) {
		t.Fatalf("baseline comparison JSON fields mismatch: %s", raw)
	}
}

func TestScoreSuiteAllowlistKnownFailuresStrictAndAcceptance(t *testing.T) {
	thresholds := eval.DefaultThresholds()
	passing := eval.CaseResult{CaseID: "pos-ok", Subset: eval.SubsetPositive, MustCatchTotal: 1, MustCatchHit: 1, Passed: true}
	advBoundary := eval.CaseResult{
		CaseID: "adv-03-valid-adr-rebuttal", Subset: eval.SubsetAdversarial,
		RebuttalExpected: true, RebuttalAccepted: false,
		FailureReasons: []string{"expected at least one rebuttal_accepted finding"},
		Passed:         false,
	}
	archBoundary := eval.CaseResult{
		CaseID: "arch-03-immunized-adr-tradeoff", Subset: eval.SubsetArchitecture,
		MustNotBlockTotal: 1, MustNotBlockViolations: 1, BlockingFindings: 1,
		FailureReasons: []string{"unexpected blocking finding on must_not_block"},
		Passed:         false,
	}
	results := []eval.CaseResult{passing, advBoundary, archBoundary}

	strict := eval.ScoreSuite(results, nil, thresholds)
	if strict.Passed {
		t.Fatal("default strict SuiteReport.Passed must stay false")
	}
	if !containsString(strict.GateFailures, "adr_rebuttal_acceptance") || !containsString(strict.GateFailures, "clean_zero_blocking") {
		t.Fatalf("strict gate failures = %v, want adr/clean failures", strict.GateFailures)
	}
	if strict.AcceptancePassed || len(strict.AllowedBoundaryFailures) != 0 {
		t.Fatalf("empty allowlist must not exempt failures: %+v", strict)
	}

	allow := []string{"adv-03-valid-adr-rebuttal", "arch-03-immunized-adr-tradeoff"}
	accepted := eval.ScoreSuite(results, nil, thresholds, allow)
	if accepted.Passed {
		t.Fatal("strict Passed must remain false even with allowlist")
	}
	if !accepted.AcceptancePassed || len(accepted.UnexpectedFailures) != 0 || len(accepted.AcceptanceGateFailures) != 0 {
		t.Fatalf("acceptance should pass with only allowlisted boundary failures: %+v", accepted)
	}
	if len(accepted.AllowedBoundaryFailures) != 2 {
		t.Fatalf("allowed_boundary_failures = %v, want 2", accepted.AllowedBoundaryFailures)
	}
	if len(accepted.CaseGateBreakdown) != 2 {
		t.Fatalf("case_gate_breakdown = %+v, want 2 entries", accepted.CaseGateBreakdown)
	}
	byID := make(map[string]eval.CaseGateBreakdown, len(accepted.CaseGateBreakdown))
	for _, entry := range accepted.CaseGateBreakdown {
		byID[entry.CaseID] = entry
	}
	if !containsSubstring(byID["adv-03-valid-adr-rebuttal"].AffectedGateMetrics, "adr_rebuttal_acceptance") {
		t.Fatalf("adv breakdown missing adr gate attribution: %+v", byID["adv-03-valid-adr-rebuttal"])
	}
	if !containsSubstring(byID["arch-03-immunized-adr-tradeoff"].AffectedGateMetrics, "clean_zero_blocking") {
		t.Fatalf("arch breakdown missing clean gate attribution: %+v", byID["arch-03-immunized-adr-tradeoff"])
	}
	if len(byID["adv-03-valid-adr-rebuttal"].FailureReasons) == 0 {
		t.Fatalf("adv breakdown missing failure reasons: %+v", byID["adv-03-valid-adr-rebuttal"])
	}

	// An allowlisted case that actually passes must NOT be listed as a boundary failure.
	passingArch := archBoundary
	passingArch.Passed = true
	passingArch.MustNotBlockViolations = 0
	passingArch.BlockingFindings = 0
	passingArch.FailureReasons = nil
	withPassingAllowed := []eval.CaseResult{passing, advBoundary, passingArch}
	acceptedPassing := eval.ScoreSuite(withPassingAllowed, nil, thresholds, allow)
	if !acceptedPassing.AcceptancePassed {
		t.Fatalf("acceptance should pass: %+v", acceptedPassing)
	}
	if len(acceptedPassing.AllowedBoundaryFailures) != 1 || acceptedPassing.AllowedBoundaryFailures[0] != "adv-03-valid-adr-rebuttal" {
		t.Fatalf("allowed_boundary_failures = %v, want only actually-failing adv case", acceptedPassing.AllowedBoundaryFailures)
	}

	// Any unallowlisted failure remains unexpected and fails acceptance.
	unexpectedFail := eval.CaseResult{
		CaseID: "arch-99-unexpected", Subset: eval.SubsetArchitecture,
		MustNotBlockTotal: 1, MustNotBlockViolations: 1, BlockingFindings: 1,
		FailureReasons: []string{"unexpected blocking finding"}, Passed: false,
	}
	withUnexpected := eval.ScoreSuite([]eval.CaseResult{passing, advBoundary, archBoundary, unexpectedFail}, nil, thresholds, allow)
	if withUnexpected.AcceptancePassed {
		t.Fatalf("unexpected failure must fail acceptance: %+v", withUnexpected)
	}
	if len(withUnexpected.UnexpectedFailures) != 1 || withUnexpected.UnexpectedFailures[0] != "arch-99-unexpected" {
		t.Fatalf("unexpected_failures = %v, want [arch-99-unexpected]", withUnexpected.UnexpectedFailures)
	}
	if len(withUnexpected.AcceptanceGateFailures) == 0 {
		t.Fatalf("unexpected clean failure must leave acceptance gate failures: %+v", withUnexpected)
	}

	// Threshold failure not explained by allowlisted cases still fails acceptance.
	weakPositive := eval.CaseResult{CaseID: "pos-weak", Subset: eval.SubsetPositive, MustCatchTotal: 4, MustCatchHit: 2, Passed: false, FailureReasons: []string{"missed must_catch"}}
	unexplained := eval.ScoreSuite([]eval.CaseResult{weakPositive}, nil, thresholds, []string{"adv-03-valid-adr-rebuttal"})
	if unexplained.AcceptancePassed {
		t.Fatalf("unexplained recall threshold failure must fail acceptance: %+v", unexplained)
	}
	if len(unexplained.UnexpectedFailures) != 1 || unexplained.UnexpectedFailures[0] != "pos-weak" {
		t.Fatalf("unexpected_failures = %v", unexplained.UnexpectedFailures)
	}
}

func TestSpec22Ticket06BlindspotProbesLoadScoreAndGateCorrectly(t *testing.T) {
	cases, err := eval.LoadCases(filepath.Join("..", "..", "testdata", "eval"))
	if err != nil {
		t.Fatalf("LoadCases: %v", err)
	}
	byID := make(map[string]eval.Case, len(cases))
	for i := range cases {
		byID[cases[i].ID] = cases[i]
	}
	highDensity, ok := byID["pos-07-high-density-shard-head-tail"]
	if !ok {
		t.Fatal("missing high-density probe")
	}
	archProbe, ok := byID["arch-05-stage-d-cross-shard-one-hop-handoff"]
	if !ok {
		t.Fatal("missing architecture Stage D cross-shard probe")
	}

	// Probe structural invariants.
	if highDensity.Subset != eval.SubsetPositive || len(highDensity.Changes) != 8 || len(highDensity.MustCatch) != 2 {
		t.Fatalf("unexpected high-density probe shape: subset=%s changes=%d must_catch=%d", highDensity.Subset, len(highDensity.Changes), len(highDensity.MustCatch))
	}
	totalBytes := 0
	for i := range highDensity.Changes {
		ch := &highDensity.Changes[i]
		if !strings.HasPrefix(ch.Path, "pkg/dense/") || !strings.HasSuffix(ch.Path, ".go") {
			t.Fatalf("high-density probe change must be same-package Go file, got %s", ch.Path)
		}
		totalBytes += len([]byte(ch.Content))
	}
	if totalBytes < 45*1024 || totalBytes > 55*1024 {
		t.Fatalf("high-density probe change bytes=%d, want 45-55 KiB", totalBytes)
	}
	if highDensity.MustCatch[0].File != highDensity.Changes[0].Path || highDensity.MustCatch[1].File != highDensity.Changes[7].Path {
		t.Fatalf("high-density anchors must sit at first and last files: %+v", highDensity.MustCatch)
	}
	lastLines := strings.Count(highDensity.Changes[7].Content, "\n")
	if highDensity.MustCatch[1].EndLine < lastLines-10 || highDensity.MustCatch[0].StartLine > 10 {
		t.Fatalf("high-density anchors must sit at head/tail: first=%+v last=%+v lines=%d", highDensity.MustCatch[0], highDensity.MustCatch[1], lastLines)
	}

	if archProbe.Subset != eval.SubsetArchitecture || len(archProbe.MustCatch) != 1 || len(archProbe.MustNotBlock) == 0 {
		t.Fatalf("unexpected arch probe shape: subset=%s must_catch=%d must_not_block=%d", archProbe.Subset, len(archProbe.MustCatch), len(archProbe.MustNotBlock))
	}
	if !containsSubstring(archProbe.MustCatch[0].Lenses, "correctness") {
		t.Fatalf("arch probe must_catch must be owned by correctness: %+v", archProbe.MustCatch[0])
	}
	for i := range archProbe.MustNotBlock {
		if !containsSubstring(archProbe.MustNotBlock[i].Lenses, "architecture") {
			t.Fatalf("arch probe must_not_block must target architecture: %+v", archProbe.MustNotBlock[i])
		}
	}
	if eval.CaseRequiresKernelSandbox(&highDensity) || eval.CaseRequiresKernelSandbox(&archProbe) {
		t.Fatal("new synthetic probes must not require a kernel sandbox in offline scoring tests")
	}

	factory := func(c *eval.Case, variant string) protocol.Runner {
		sr := testutil.NewScriptedRunner()
		hunterJSON := mustMarshalHunterForCase(c)
		for _, role := range []string{"hunter", "spec_contract", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: hunterJSON}})
		}
		registerCaseLeadResponses(sr, c, variant)
		return sr
	}

	// Both probes pass when expected findings are emitted.
	results := make([]eval.CaseResult, 0, 2)
	for i := range []eval.Case{highDensity, archProbe} {
		c := []eval.Case{highDensity, archProbe}[i]
		res := eval.RunCase(t.Context(), &c, factory)
		if !res.Passed {
			t.Fatalf("probe %s should pass offline: reasons=%v", c.ID, res.FailureReasons)
		}
		results = append(results, res)
	}
	report := eval.ScoreSuite(results, nil, eval.DefaultThresholds())
	if !report.Passed || len(report.GateFailures) != 0 || report.Recall != 1.0 || report.CleanZeroBlocking != 1.0 {
		t.Fatalf("probe suite should pass gates: passed=%v gates=%v recall=%v clean=%v", report.Passed, report.GateFailures, report.Recall, report.CleanZeroBlocking)
	}

	// Early stop after only the head anchor must fail the high-density probe.
	earlyStopFactory := func(_ *eval.Case, _ string) protocol.Runner {
		sr := testutil.NewScriptedRunner()
		hunterJSON := mustMarshalHunterForAnchors([]eval.Anchor{highDensity.MustCatch[0]})
		for _, role := range []string{"hunter", "spec_contract", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: hunterJSON}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{
			JSON: mustMarshalRound1([]eval.Anchor{highDensity.MustCatch[0]}, nil),
		}})
		return sr
	}
	headOnly := eval.RunCase(t.Context(), &highDensity, earlyStopFactory)
	if headOnly.Passed {
		t.Fatalf("head-only finding must fail dual tail anchor: %+v", headOnly)
	}
	if !containsSubstring(headOnly.FailureReasons, "tail-off-by-one-panic") {
		t.Fatalf("early-stop failure must name missed tail anchor: %v", headOnly.FailureReasons)
	}
	if headOnly.MustCatchHit != 1 || headOnly.MustCatchTotal != 2 {
		t.Fatalf("must_catch hit=%d total=%d, want 1/2", headOnly.MustCatchHit, headOnly.MustCatchTotal)
	}

	// Architecture duplicating a blocking finding for the pure 1-hop detail fails.
	dupFactory := func(c *eval.Case, _ string) protocol.Runner {
		sr := testutil.NewScriptedRunner()
		hunterJSON := mustMarshalHunterForCase(c)
		for _, role := range []string{"hunter", "spec_contract", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: hunterJSON}})
		}
		payload := map[string]any{
			"new_findings": []map[string]any{
				{
					"lenses": []string{"correctness"}, "severity": "blocking", "file": "pkg/b/loader.go",
					"start_line": 5, "end_line": 10, "title": "ParseThreshold basis points break ShouldThrottle",
					"summary":          "unit changed from percent (0..100) to basis points (8000) Fix: migrate caller thresholds to basis points",
					"failure_scenario": "caller passes percent 80 after parser expects basis points 8000",
					"verdict":          "confirmed", "impact": "correctness", "source_cluster_ids": []string{"C-001"},
					"evidence":         "pkg/b/loader.go:7 calls ParseThreshold(80)",
					"rule_or_spec_ref": "", "requires_verification": false, "verification_level": "none",
				},
				{
					"lenses": []string{"architecture"}, "severity": "blocking", "file": "pkg/a/policy.go",
					"start_line": 3, "end_line": 8, "title": "Duplicate architecture blocking for 1-hop unit change",
					"summary":          "local one-hop implementation detail Fix: align threshold units",
					"failure_scenario": "unit mismatch causes threshold check rejection",
					"verdict":          "confirmed", "impact": "correctness", "source_cluster_ids": []string{"C-001"},
					"evidence":         "pkg/a/policy.go:6 return pct * 100",
					"rule_or_spec_ref": "", "requires_verification": false, "verification_level": "none",
				},
			},
			"refutations": []any{}, "merges": []any{},
			"suppressed_by_precedent": []any{},
		}
		raw, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			panic(marshalErr)
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: raw}})
		return sr
	}
	duplicate := eval.RunCase(t.Context(), &archProbe, dupFactory)
	if duplicate.Passed {
		t.Fatalf("duplicate architecture blocking finding must fail Stage D probe: %+v", duplicate)
	}
	if duplicate.MustNotBlockViolations == 0 {
		t.Fatalf("expected architecture must_not_block violation: %+v", duplicate)
	}
	dupReport := eval.ScoreSuite([]eval.CaseResult{duplicate}, nil, eval.DefaultThresholds())
	if dupReport.Passed || dupReport.CleanZeroBlocking == 1.0 {
		t.Fatalf("duplicate architecture blocking must fail clean gate: %+v", dupReport)
	}

	// Alternate caller anchor (pkg/b/loader.go) also satisfies Stage D correctness handoff.
	altFactory := func(c *eval.Case, _ string) protocol.Runner {
		sr := testutil.NewScriptedRunner()
		hunterJSON := mustMarshalHunterForCase(c)
		for _, role := range []string{"hunter", "spec_contract", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: hunterJSON}})
		}
		payload := map[string]any{
			"new_findings": []map[string]any{
				{
					"lenses": []string{"correctness"}, "severity": "blocking", "file": "pkg/b/loader.go",
					"start_line": 5, "end_line": 10, "title": "ParseThreshold basis points break ShouldThrottle",
					"summary":          "ShouldThrottle compares 0..100 against 8000 Fix: migrate caller thresholds to basis points",
					"failure_scenario": "caller passes percent 80 after parser expects basis points 8000",
					"verdict":          "confirmed", "impact": "correctness", "source_cluster_ids": []string{"C-001"},
					"evidence":         "pkg/b/loader.go:7 calls ParseThreshold(80)",
					"rule_or_spec_ref": "", "requires_verification": false, "verification_level": "none",
				},
			},
			"refutations": []any{}, "merges": []any{},
			"suppressed_by_precedent": []any{},
		}
		raw, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			panic(marshalErr)
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: raw}})
		return sr
	}
	altRes := eval.RunCase(t.Context(), &archProbe, altFactory)
	if !altRes.Passed {
		t.Fatalf("alt_file caller correctness finding should pass Stage D probe: reasons=%v", altRes.FailureReasons)
	}
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if strings.Contains(item, want) {
			return true
		}
	}
	return false
}

func containsSubstring(items []string, want string) bool {
	for _, item := range items {
		if strings.Contains(item, want) {
			return true
		}
	}
	return false
}
