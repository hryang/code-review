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

func TestSpec26CleanRoomProbesStructureAndCoverage(t *testing.T) {
	cases, err := eval.LoadCases(filepath.Join("..", "..", "testdata", "eval"))
	if err != nil {
		t.Fatalf("LoadCases: %v", err)
	}
	if len(cases) != 33 {
		t.Fatalf("total cases=%d want 33", len(cases))
	}
	byID := make(map[string]*eval.Case, len(cases))
	for i := range cases {
		byID[cases[i].ID] = &cases[i]
	}
	required := []string{
		"pos-08-durability-early-return-and-exception-close",
		"pos-09-upstream-stale-aggregation-and-fix-closure",
		"pos-10-connection-half-close-lifecycle-matrix",
		"pos-11-compile-phase-macro-discriminant-assumption",
		"pos-12-silent-unknown-fallback-and-id-contract",
		"sec-02-multi-file-uri-credential-leak-and-port-path",
	}
	for _, id := range required {
		c, ok := byID[id]
		if !ok {
			t.Fatalf("missing clean-room probe %s", id)
		}
		if c.RequiresExecProbe || len(c.AdversarialRounds) > 0 {
			t.Fatalf("probe %s must be offline and have no adversarial rounds", id)
		}
		if c.Subset != eval.SubsetPositive || len(c.MustCatch) < 2 {
			t.Fatalf("probe %s must be positive with >=2 must_catch anchors: subset=%s anchors=%d", id, c.Subset, len(c.MustCatch))
		}
		hasRequired := false
		for i := range c.MustCatch {
			if len(c.MustCatch[i].RequiredKeywords) > 0 {
				hasRequired = true
			}
		}
		if !hasRequired {
			t.Fatalf("probe %s must use required_keywords AND closure anchors", id)
		}
	}
	pos10 := byID["pos-10-connection-half-close-lifecycle-matrix"]
	d01 := pos10.MustCatch[1].StartLine - pos10.MustCatch[0].StartLine
	if d01 < 8 || d01 > 18 {
		t.Fatalf("pos-10 first two anchors distance=%d want 8-18", d01)
	}
	last := len(pos10.MustCatch)
	dCompact := pos10.MustCatch[last-1].StartLine - pos10.MustCatch[last-2].StartLine
	if dCompact <= 0 || dCompact > 6 {
		t.Fatalf("pos-10 compact same-cluster anchor distance=%d want <=6", dCompact)
	}
	sec02 := byID["sec-02-multi-file-uri-credential-leak-and-port-path"]
	if len(sec02.Changes) != 10 {
		t.Fatalf("sec-02 changes=%d want 10", len(sec02.Changes))
	}
	sawY, sawZ := false, false
	for i := range sec02.Changes {
		base := filepath.Base(sec02.Changes[i].Path)
		if strings.HasPrefix(base, "y_") {
			sawY = true
		}
		if strings.HasPrefix(base, "z_") {
			sawZ = true
		}
	}
	if !sawY || !sawZ {
		t.Fatalf("sec-02 must place key defects in y_*/z_* tail files")
	}
}

func TestSpec26AnchorRequiredKeywordsAndFailureScenarioSearch(t *testing.T) {
	anchor := &eval.Anchor{
		File: "pkg/a.go", StartLine: 1, EndLine: 5, Severity: protocol.SeverityBlocking,
		Keywords: []string{"symptom"}, RequiredKeywords: []string{"upstream", "recompute", "shrink"},
	}
	base := protocol.Finding{
		Title: "symptom", Summary: "symptom only Fix: downstream patch", FailureScenario: "upstream recompute shrink closure", Evidence: "pkg/a.go:2",
		Severity: protocol.SeverityBlocking, File: "pkg/a.go", StartLine: 2, EndLine: 3,
	}
	if !eval.MatchAnchor(anchor, []protocol.Finding{base}) {
		t.Fatalf("anchor with keywords OR + required_keywords AND should match when failure_scenario carries required terms")
	}
	missingRequired := base
	missingRequired.FailureScenario = "symptom only"
	if eval.MatchAnchor(anchor, []protocol.Finding{missingRequired}) {
		t.Fatalf("symptom-only finding missing required_keywords must not match")
	}
	keywordsOR := *anchor
	keywordsOR.Keywords = []string{"absent", "symptom"}
	keywordsOR.RequiredKeywords = nil
	if !eval.MatchAnchor(&keywordsOR, []protocol.Finding{missingRequired}) {
		t.Fatalf("keywords must remain OR semantics")
	}
	sourceOnly := *anchor
	sourceOnly.Keywords = nil
	sourceOnly.RequiredKeywords = []string{"upstream", "recompute", "shrink"}
	withSource := missingRequired
	withSource.FailureScenario = "upstream recompute shrink"
	if !eval.MatchAnchor(&sourceOnly, []protocol.Finding{withSource}) {
		t.Fatalf("required_keywords must search section failure_scenario")
	}
}

func spec26Factory(t *testing.T, anchors []eval.Anchor, leadJSON []byte) func(*eval.Case, string) protocol.Runner {
	t.Helper()
	_ = t
	return func(_ *eval.Case, _ string) protocol.Runner {
		sr := testutil.NewScriptedRunner()
		hunterJSON := mustMarshalHunterForAnchors(anchors)
		for _, role := range []string{"hunter", "spec_contract", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: hunterJSON}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: leadJSON}})
		return sr
	}
}

func TestSpec26OfflineNegativeRedDegradationMatrix(t *testing.T) {
	cases, err := eval.LoadCases(filepath.Join("..", "..", "testdata", "eval"))
	if err != nil {
		t.Fatalf("LoadCases: %v", err)
	}
	byID := make(map[string]*eval.Case, len(cases))
	for i := range cases {
		byID[cases[i].ID] = &cases[i]
	}

	// Early-stop after only the first anchor: contract valid, missing target anchor must fail.
	pos08 := byID["pos-08-durability-early-return-and-exception-close"]
	firstOnly := []eval.Anchor{pos08.MustCatch[0]}
	res := eval.RunCase(t.Context(), pos08, spec26Factory(t, firstOnly, mustMarshalRound1(firstOnly, nil)))
	if res.Passed || res.MustCatchHit >= res.MustCatchTotal {
		t.Fatalf("early-stop output must fail missing second anchor: %+v", res)
	}
	if !containsSubstring(res.FailureReasons, pos08.MustCatch[1].ID) {
		t.Fatalf("early-stop failure should name missed anchor %s: %v", pos08.MustCatch[1].ID, res.FailureReasons)
	}

	// Merging two independent anchors into one finding must fail when the second anchor is swallowed.
	pos10 := byID["pos-10-connection-half-close-lifecycle-matrix"]
	mergeAnchors := pos10.MustCatch[:2]
	var mergeLead protocol.LeadRound1Output
	if err := json.Unmarshal(mustMarshalRound1([]eval.Anchor{mergeAnchors[0]}, nil), &mergeLead); err != nil {
		t.Fatalf("unmarshal merge base: %v", err)
	}
	mergeLead.Merges = []protocol.LeadMerge{{
		TargetClusterID: "C-001", TargetTitle: "merged", SourceClusterIDs: []string{"C-002"},
		MechanismSame: true, TriggerSame: true, FixSame: true,
	}}
	mergeLeadJSON, _ := json.Marshal(mergeLead)
	mergeRes := eval.RunCase(t.Context(), pos10, spec26Factory(t, mergeAnchors, mergeLeadJSON))
	if mergeRes.Passed || mergeRes.MustCatchHit != 1 || mergeRes.MustCatchTotal < 2 {
		t.Fatalf("merged-away second anchor must fail: %+v", mergeRes)
	}
	if !containsSubstring(mergeRes.FailureReasons, mergeAnchors[1].ID) {
		t.Fatalf("merge failure should name swallowed anchor %s: %v", mergeAnchors[1].ID, mergeRes.FailureReasons)
	}

	// Fix only the downstream symptom: keywords OR passes but required_keywords AND root closure fails.
	pos09 := byID["pos-09-upstream-stale-aggregation-and-fix-closure"]
	var symptomLead protocol.LeadRound1Output
	if err := json.Unmarshal(mustMarshalRound1(pos09.MustCatch, nil), &symptomLead); err != nil {
		t.Fatalf("unmarshal pos09 base: %v", err)
	}
	symptomLead.NewFindings[0] = protocol.LeadNewFinding{
		Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, File: "pkg/quota/aggregate.go", StartLine: 15, EndLine: 17,
		Title: "Symptom only", Summary: "stale retained aggregation resize Fix: patch downstream symptom",
		FailureScenario: "stale retained aggregation", Verdict: protocol.VerdictConfirmed, Impact: protocol.ImpactCorrectness,
		SourceClusterIDs: symptomLead.NewFindings[0].SourceClusterIDs, Evidence: "pkg/quota/aggregate.go:15", VerificationLevel: protocol.VerificationLevelNone,
	}
	symptomJSON, _ := json.Marshal(symptomLead)
	symptomRes := eval.RunCase(t.Context(), pos09, spec26Factory(t, pos09.MustCatch, symptomJSON))
	if symptomRes.Passed || symptomRes.MustCatchHit == symptomRes.MustCatchTotal {
		t.Fatalf("symptom-only Fix without upstream required_keywords must fail: %+v", symptomRes)
	}
	if !containsSubstring(symptomRes.FailureReasons, pos09.MustCatch[0].ID) {
		t.Fatalf("symptom failure should name anchor %s: %v", pos09.MustCatch[0].ID, symptomRes.FailureReasons)
	}

	// Lexicographic/advisory trimming that drops the z_* security finding must fail the tail anchor.
	sec02 := byID["sec-02-multi-file-uri-credential-leak-and-port-path"]
	prefixAnchors := sec02.MustCatch[:2]
	trimRes := eval.RunCase(t.Context(), sec02, spec26Factory(t, prefixAnchors, mustMarshalRound1(prefixAnchors, nil)))
	if trimRes.Passed || trimRes.MustCatchHit == trimRes.MustCatchTotal {
		t.Fatalf("missing z_* credential leak anchor must fail: %+v", trimRes)
	}
	if !containsSubstring(trimRes.FailureReasons, sec02.MustCatch[2].ID) {
		t.Fatalf("trim failure should name z_* anchor %s: %v", sec02.MustCatch[2].ID, trimRes.FailureReasons)
	}
}
