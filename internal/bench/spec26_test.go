package bench

import (
	"encoding/json"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSpec26CommentBody800WindowMaxASCIIAndCJK(t *testing.T) {
	tailASCII := strings.Repeat("f", 300)
	failureASCII := strings.Repeat("s", 300)
	prefixASCII := strings.Repeat("p", 900)
	f := protocol.Finding{
		Title: strings.Repeat("t", 80), File: "pkg/a.go", StartLine: 1, EndLine: 1, Severity: protocol.SeverityBlocking,
		Summary:         prefixASCII + " Fix: " + tailASCII,
		FailureScenario: failureASCII,
		Evidence:        strings.Repeat("e", 400),
	}
	body := MapFindingsToComments([]protocol.Finding{f})[0].Body
	runes := []rune(body)
	window := string(runes[:min(800, len(runes))])
	if !strings.Contains(window, failureASCII) {
		t.Fatalf("first 800 chars missing full failure_scenario")
	}
	if !strings.Contains(window, "Fix: "+tailASCII) {
		t.Fatalf("first 800 chars missing full Fix tail")
	}
	if !strings.Contains(body, "**"+strings.Repeat("t", 80)+"**") {
		t.Fatalf("body missing title block")
	}
	if !strings.Contains(body, "Evidence: ") {
		t.Fatalf("body missing evidence after 800 window")
	}
	if !strings.Contains(body, "Failure scenario: ") {
		t.Fatalf("body missing failure scenario label")
	}

	tailCJK := strings.Repeat("\u4fee", 100) // 300 UTF-8 bytes
	failureCJK := strings.Repeat("\u573a", 100)
	f2 := protocol.Finding{
		Title: strings.Repeat("\u6807", 80), File: "pkg/b.go", StartLine: 1, EndLine: 1, Severity: protocol.SeverityBlocking,
		Summary:         strings.Repeat("\u524d", 400) + " Fix: " + tailCJK,
		FailureScenario: failureCJK,
		Evidence:        strings.Repeat("\u8bc1", 300),
	}
	body2 := MapFindingsToComments([]protocol.Finding{f2})[0].Body
	runes2 := []rune(body2)
	window2 := string(runes2[:min(800, len(runes2))])
	if !strings.Contains(window2, failureCJK) || !strings.Contains(window2, "Fix: "+tailCJK) {
		t.Fatalf("CJK first 800 chars missing full scenario/fix tail")
	}
}

func TestSpec26BuiltinGradingArgmaxAndZeroPairs(t *testing.T) {
	issues := []Issue{
		{IssueID: "i1", Description: "first", Severity: "P1"},
		{IssueID: "i2", Description: "second", Severity: "P2"},
	}
	comments := []Comment{
		{FilePath: "pkg/a.go", StartLine: 1, EndLine: 2, Severity: "P1", Body: "comment A"},
		{FilePath: "pkg/b.go", StartLine: 1, EndLine: 1, Severity: "P2", Body: "comment B"},
	}
	sr := testutil.NewScriptedRunner()
	sr.OnRole("bench_grader", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"pairs":[
		{"issue_index":0,"comment_index":1,"confidence":0.10},
		{"issue_index":1,"comment_index":1,"confidence":0.20},
		{"issue_index":0,"comment_index":0,"confidence":0.55},
		{"issue_index":1,"comment_index":0,"confidence":0.80}
	]}`)}})
	out := GradePR(t.Context(), sr, issues, comments, &GraderOptions{Runner: "claude", Model: "claude-sonnet-5-5"})
	if out.Status != statusCompleted || out.PairScoresSource != PairScoresSourceBuiltin {
		t.Fatalf("unexpected outcome status/source: %+v", out)
	}
	if len(out.PairScores) != 4 {
		t.Fatalf("pair scores len=%d want 4", len(out.PairScores))
	}
	for i := 1; i < len(out.PairScores); i++ {
		a, b := out.PairScores[i-1], out.PairScores[i]
		if a.IssueIndex > b.IssueIndex || (a.IssueIndex == b.IssueIndex && a.CommentIndex > b.CommentIndex) {
			t.Fatalf("pair_scores not sorted: %+v", out.PairScores)
		}
	}
	if len(out.IssueBestMatches) != 2 {
		t.Fatalf("best matches len=%d want 2", len(out.IssueBestMatches))
	}
	m0 := out.IssueBestMatches[0]
	if m0.BestConfidence == nil || math.Abs(*m0.BestConfidence-0.55) > 1e-9 || m0.BestCommentIndex == nil || *m0.BestCommentIndex != 0 || m0.Matched {
		t.Fatalf("0.55 boundary match wrong: %+v", m0)
	}
	m1 := out.IssueBestMatches[1]
	if m1.BestConfidence == nil || math.Abs(*m1.BestConfidence-0.80) > 1e-9 || m1.BestCommentIndex == nil || *m1.BestCommentIndex != 0 || !m1.Matched {
		t.Fatalf("0.80 match wrong: %+v", m1)
	}
	if out.Found != 1 || out.MatchedComments != 1 {
		t.Fatalf("found/matched comments wrong: %+v", out)
	}

	// Zero comments -> pair_scores [] regardless of source, one best-match entry per issue with null fields.
	zero := GradePR(t.Context(), sr, issues, nil, &GraderOptions{Runner: "claude", Model: "claude-sonnet-5-5"})
	if zero.PairScoresSource != PairScoresSourceBuiltin || zero.PairScores == nil || len(zero.PairScores) != 0 {
		t.Fatalf("zero-comment pair scores wrong: source=%s scores=%#v", zero.PairScoresSource, zero.PairScores)
	}
	if len(zero.IssueBestMatches) != 2 || zero.IssueBestMatches[0].BestCommentIndex != nil || zero.IssueBestMatches[0].BestConfidence != nil || zero.IssueBestMatches[0].Matched {
		t.Fatalf("zero-comment best matches wrong: %+v", zero.IssueBestMatches)
	}
	raw, _ := json.Marshal(zero.PairScores)
	if string(raw) != "[]" {
		t.Fatalf("zero-comment pair_scores json=%s want []", raw)
	}
}

func writeGraderScript(t *testing.T, gradingJSON string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "grader.sh")
	script := `#!/bin/sh
set -eu
printf '%s' '{"found":1,"issues":2,"found_p0":0,"found_p1":1,"found_p2":0,"issues_p0":0,"issues_p1":1,"issues_p2":1,"comments":3,"matched_comments":1}' > "$3/reward.json"
cat > "$3/grading.json" <<'EOF'
` + gradingJSON + `
EOF
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // test grader script must be executable
		t.Fatalf("write grader: %v", err)
	}
	return path
}

func TestSpec26ExternalGraderMappingFullAndMissingFields(t *testing.T) {
	issues := []Issue{
		{IssueID: "i1", Description: "first", Severity: "P1"},
		{IssueID: "i2", Description: "second", Severity: "P2"},
	}
	comments := []Comment{
		{FilePath: "pkg/a.go", StartLine: 1, EndLine: 2, Severity: "P1", Body: "body A"},
		{FilePath: "pkg/b.go", StartLine: 1, EndLine: 1, Severity: "P2", Body: "body B"},
		{FilePath: "pkg/a.go", StartLine: 1, EndLine: 2, Severity: "P1", Body: "body A"},
	}
	fullGrading := `{"unmatchedComments":[],"issueResults":[
		{"issueId":"i1","found":true,"confidence":0.55,"matchedComment":{"filePath":"./pkg/a.go","line":2,"body":"body A"}},
		{"issueId":"i2","found":false,"confidence":0.1}
	]}`
	full := GradePR(t.Context(), nil, issues, comments, &GraderOptions{
		GraderCmd: writeGraderScript(t, fullGrading), CRHome: t.TempDir(),
	})
	if full.Status != statusCompleted || full.PairScoresSource != PairScoresSourceExternalBestOnly {
		t.Fatalf("external full status/source wrong: %+v", full)
	}
	if full.PairScores != nil {
		t.Fatalf("external nonzero comments must have pair_scores null, got %#v", full.PairScores)
	}
	if len(full.IssueBestMatches) != 2 {
		t.Fatalf("external best matches len=%d", len(full.IssueBestMatches))
	}
	m0 := full.IssueBestMatches[0]
	if !m0.Matched || m0.BestCommentIndex == nil || *m0.BestCommentIndex != 0 || m0.BestConfidence == nil || math.Abs(*m0.BestConfidence-0.55) > 1e-9 {
		t.Fatalf("external matchedComment reverse lookup wrong (duplicate key min index): %+v", m0)
	}
	m1 := full.IssueBestMatches[1]
	if m1.Matched || m1.BestCommentIndex != nil || m1.BestConfidence == nil || math.Abs(*m1.BestConfidence-0.1) > 1e-9 {
		t.Fatalf("external found=false mapping wrong: %+v", m1)
	}

	missingGrading := `{"unmatchedComments":[],"issueResults":[{"issueId":"i1","found":true},{"issueId":"i2","found":false}]}`
	missing := GradePR(t.Context(), nil, issues, comments, &GraderOptions{
		GraderCmd: writeGraderScript(t, missingGrading), CRHome: t.TempDir(),
	})
	if missing.Status != statusCompleted || missing.PairScoresSource != PairScoresSourceExternalUnavailable || missing.PairScores != nil {
		t.Fatalf("external missing fields mapping wrong: %+v", missing)
	}
	if len(missing.IssueBestMatches) != 2 || !missing.IssueBestMatches[0].Matched || missing.IssueBestMatches[0].BestConfidence != nil || missing.IssueBestMatches[0].BestCommentIndex != nil || missing.IssueBestMatches[1].Matched {
		t.Fatalf("external missing issue_best_matches wrong: %+v", missing.IssueBestMatches)
	}

	zeroGrading := `{"unmatchedComments":[],"issueResults":[{"issueId":"i1","found":false}]}`
	zero := GradePR(t.Context(), nil, issues[:1], nil, &GraderOptions{
		GraderCmd: writeGraderScript(t, zeroGrading), CRHome: t.TempDir(),
	})
	if zero.PairScores == nil || len(zero.PairScores) != 0 {
		t.Fatalf("external zero-comment pair_scores must be [], got %#v", zero.PairScores)
	}
	raw, _ := json.Marshal(zero.PairScores)
	if string(raw) != "[]" {
		t.Fatalf("external zero-comment json=%s want []", raw)
	}
}

func TestSpec26ReserveScalingFormula(t *testing.T) {
	if projectedHeavyUnits(0) != 1 || projectedHeavyUnits(1) != 1 || projectedHeavyUnits(8) != 1 || projectedHeavyUnits(9) != 2 || projectedHeavyUnits(16) != 2 || projectedHeavyUnits(17) != 3 {
		t.Fatalf("projectedHeavyUnits values wrong: %d %d %d %d %d %d",
			projectedHeavyUnits(0), projectedHeavyUnits(1), projectedHeavyUnits(8), projectedHeavyUnits(9), projectedHeavyUnits(16), projectedHeavyUnits(17))
	}
	if adaptiveHeavyTurnsForReserve(2) != 6 || adaptiveTurnFactor(6) != 1 || adaptiveTurnFactor(8) != 2 || adaptiveTurnFactor(10) != 2 || adaptiveTurnFactor(5) != 1 {
		t.Fatalf("adaptive turn factor values wrong: turns2=%d f6=%v f8=%v f10=%v f5=%v",
			adaptiveHeavyTurnsForReserve(2), adaptiveTurnFactor(6), adaptiveTurnFactor(8), adaptiveTurnFactor(10), adaptiveTurnFactor(5))
	}
	cfg := config.Default()
	quote := pricing.Resolve(cfg.Models.Heavy.Runner, cfg.Models.Heavy.Model, pricing.TierHeavy, cfg.Models.Heavy.Pricing)
	baseHeavy := callBudgetForRates(quote.Rates, 120000, 8000)
	b2 := computeReserveBudgets(&cfg, protocol.ReviewTierBase, false, false, false, "claude", "claude-sonnet-5-5", 2, 2)
	b4 := computeReserveBudgets(&cfg, protocol.ReviewTierBase, false, false, false, "claude", "claude-sonnet-5-5", 2, 4)
	b9 := computeReserveBudgets(&cfg, protocol.ReviewTierBase, false, false, false, "claude", "claude-sonnet-5-5", 2, 9)
	if math.Abs((b4.initial-b2.initial)-baseHeavy) > 1e-9 {
		t.Fatalf("changed_files=4 heavy scaling delta=%v want baseHeavy=%v", b4.initial-b2.initial, baseHeavy)
	}
	if math.Abs((b9.initial-b2.initial)-3*baseHeavy) > 1e-9 {
		t.Fatalf("changed_files=9 heavy scaling delta=%v want 3*baseHeavy=%v", b9.initial-b2.initial, 3*baseHeavy)
	}
	tasks := []Task{{Task: "small", ChangedFiles: 2}, {Task: "large", ChangedFiles: 80}}
	base, reserves := computeTaskReserves(&cfg, protocol.ReviewTierBase, false, false, false, "claude", "claude-sonnet-5-5", 2, tasks, false, 0)
	if reserves[0] != base.initial {
		t.Fatalf("small PR reserve=%v want base=%v (must not be inflated by suite max ChangedFiles)", reserves[0], base.initial)
	}
	if reserves[1] <= reserves[0] {
		t.Fatalf("large PR reserve=%v should exceed small=%v", reserves[1], reserves[0])
	}
}

func TestSpec26ReserveUsesVerificationLensModelTier(t *testing.T) {
	cfg := config.Default()
	cfg.Models.Heavy = config.ModelTierConfig{
		Runner: "claude", Model: "heavy-model", RunnerExplicit: true, ModelExplicit: true,
		Pricing: &pricing.Rates{InputPer1M: 10, OutputPer1M: 20},
	}
	cfg.Models.Light = config.ModelTierConfig{
		Runner: "claude", Model: "light-model", RunnerExplicit: true, ModelExplicit: true,
		Pricing: &pricing.Rates{InputPer1M: 1, OutputPer1M: 2},
	}
	cfg.LeadReviewer = config.LeadReviewerConfig{Runner: "claude", Model: "heavy-model", RunnerExplicit: true, ModelExplicit: true}
	v := cfg.Lenses["verification"]
	v.Enabled = true
	v.Runner = ""
	v.Model = ""
	v.RunnerExplicit = false
	v.ModelExplicit = false
	v.Tier = ""
	v.TierExplicit = false
	cfg.Lenses["verification"] = v

	without := computeReserveBudgets(&cfg, protocol.ReviewTierBase, false, false, false, "claude", "claude-sonnet-5-5", 2, 2)
	with := computeReserveBudgets(&cfg, protocol.ReviewTierBase, true, false, false, "claude", "claude-sonnet-5-5", 2, 2)
	wantVerifyBudget := 120000*1.0/1e6 + 8000*2.0/1e6
	if math.Abs((with.initial-without.initial)-wantVerifyBudget) > 1e-9 {
		t.Fatalf("verification reserve delta=%v want light verification budget=%v", with.initial-without.initial, wantVerifyBudget)
	}

	// Explicit tier: heavy routes verification through the heavy pricing.
	heavyCfg := cfg
	heavyCfg.Lenses = maps.Clone(cfg.Lenses)
	vh := heavyCfg.Lenses["verification"]
	vh.Tier = pricing.TierHeavy
	vh.TierExplicit = true
	heavyCfg.Lenses["verification"] = vh
	heavyWith := computeReserveBudgets(&heavyCfg, protocol.ReviewTierBase, true, false, false, "claude", "claude-sonnet-5-5", 2, 2)
	wantHeavyVerifyBudget := 120000*10.0/1e6 + 8000*20.0/1e6
	if math.Abs((heavyWith.initial-without.initial)-wantHeavyVerifyBudget) > 1e-9 {
		t.Fatalf("heavy verification reserve delta=%v want heavy budget=%v", heavyWith.initial-without.initial, wantHeavyVerifyBudget)
	}

	// Disabled verification adds no reserve.
	disabledCfg := cfg
	disabledCfg.Lenses = maps.Clone(cfg.Lenses)
	vd := disabledCfg.Lenses["verification"]
	vd.Enabled = false
	disabledCfg.Lenses["verification"] = vd
	disabledWith := computeReserveBudgets(&disabledCfg, protocol.ReviewTierBase, true, false, false, "claude", "claude-sonnet-5-5", 2, 2)
	if math.Abs(disabledWith.initial-without.initial) > 1e-9 {
		t.Fatalf("disabled verification added reserve: delta=%v", disabledWith.initial-without.initial)
	}
}
