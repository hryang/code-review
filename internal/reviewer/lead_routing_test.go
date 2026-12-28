package reviewer

import (
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
)

func routingTestConfig() *config.Config {
	cfg := config.Default()
	cfg.Models.Heavy = config.ModelTierConfig{Runner: "claude", Model: "heavy-model-v1"}
	cfg.Models.Light = config.ModelTierConfig{Runner: "codex", Model: "light-model-v1"}
	return &cfg
}

func TestLeadRoutingRound1DecisionReasonsAndTierResolution(t *testing.T) {
	candidate := func(lensID, lensTier, claim, evidence string) RawCandidate {
		return RawCandidate{
			LensID:       lensID,
			LensTier:     lensTier,
			Claim:        claim,
			Evidence:     evidence,
			File:         "pkg/a/a.go",
			StartLine:    4,
			EndLine:      4,
			SeverityHint: protocol.SeverityBlocking,
		}
	}
	cfg := routingTestConfig()

	t.Run("pure light cluster defaults to models.heavy while switch is false", func(t *testing.T) {
		clusters := []CandidateCluster{{Candidates: []RawCandidate{candidate("correctness", "light", "Extra returns a constant", "pkg/a/a.go:4")}}}
		route := selectRound1LeadRoute(cfg, clusters, nil)
		if route.Runner != "claude" || route.Model != "heavy-model-v1" || route.Reason != "pure_light_cluster" {
			t.Fatalf("route = %+v, want claude/heavy-model-v1/pure_light_cluster", route)
		}
		if leadPureLightClusterDowngradeEnabled {
			t.Fatal("leadPureLightClusterDowngradeEnabled must default to false")
		}
	})

	t.Run("heavy candidate reason", func(t *testing.T) {
		clusters := []CandidateCluster{{Candidates: []RawCandidate{candidate("architecture", "heavy", "Boundary violated", "pkg/a/a.go:4")}}}
		route := selectRound1LeadRoute(cfg, clusters, nil)
		if route.Runner != "claude" || route.Model != "heavy-model-v1" || route.Reason != "heavy_source_candidate" {
			t.Fatalf("route = %+v, want claude/heavy-model-v1/heavy_source_candidate", route)
		}
	})

	t.Run("cross-lens polarity conflict reason", func(t *testing.T) {
		spec := candidate("spec", "light", "Keep the public contract", "Spec requires preserving the public API contract")
		simplify := candidate("simplification", "light", "Remove redundant wrapper", "Simplify wrapper and delete redundant helper")
		clusters := []CandidateCluster{{Candidates: []RawCandidate{spec, simplify}}}
		route := selectRound1LeadRoute(cfg, clusters, nil)
		if route.Reason != "cross_lens_conflict" || route.Model != "heavy-model-v1" {
			t.Fatalf("route = %+v, want heavy_model/cross_lens_conflict", route)
		}
		if !clusters[0].RequiresHeavy {
			cluster := buildLeadCluster([]RawCandidate{spec, simplify}, []int{0, 1}, nil, nil)
			if !cluster.RequiresHeavy {
				t.Fatalf("polarity conflict cluster must set RequiresHeavy: %+v", cluster)
			}
		}
	})

	t.Run("modified T0 design doc authority reason", func(t *testing.T) {
		docCand := candidate("standards", "light", "Spec clause drift", "docs/specs/a/spec.md:3")
		docCand.File = "docs/specs/a/spec.md"
		clusters := []CandidateCluster{{Candidates: []RawCandidate{docCand}, RequiresHeavy: true}}
		route := selectRound1LeadRoute(cfg, clusters, []string{"docs/specs/a/spec.md"})
		if route.Reason != "authority_or_immunity" || route.Model != "heavy-model-v1" {
			t.Fatalf("route = %+v, want heavy_model/authority_or_immunity", route)
		}
	})

	t.Run("active precedent cluster requires authority heavy", func(t *testing.T) {
		precedent := memory.Precedent{ID: "pkg-rule", Kind: protocol.PrecedentKindRule, Scope: []string{"pkg/a/**"}, Body: "keep"}
		clusters := []CandidateCluster{{
			Candidates:        []RawCandidate{candidate("correctness", "light", "Extra return check", "pkg/a/a.go:4")},
			MatchedPrecedents: []memory.Precedent{precedent},
			RequiresHeavy:     true,
		}}
		route := selectRound1LeadRoute(cfg, clusters, nil)
		if route.Reason != "authority_or_immunity" || route.Model != "heavy-model-v1" {
			t.Fatalf("route = %+v, want heavy_model/authority_or_immunity", route)
		}
	})

	t.Run("explicit lead lock overrides models tiers", func(t *testing.T) {
		locked := routingTestConfig()
		locked.LeadReviewer = config.LeadReviewerConfig{Runner: "qoder", Model: "locked-v1", RunnerExplicit: true, ModelExplicit: true}
		clusters := []CandidateCluster{{Candidates: []RawCandidate{candidate("architecture", "heavy", "Boundary violated", "pkg/a/a.go:4")}}}
		route := selectRound1LeadRoute(locked, clusters, nil)
		if route.Runner != "qoder" || route.Model != "locked-v1" || route.Reason != "explicit_lock" {
			t.Fatalf("route = %+v, want qoder/locked-v1/explicit_lock", route)
		}
	})
}

func TestLeadRoutingPrepassSetsRequiresHeavyForPolarityAndPrecedent(t *testing.T) {
	src := fstest.MapFS{
		"pkg/a/a.go": {Data: []byte("package a\n\nfunc A() int { return 1 }\n")},
	}
	netDiff := "diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n@@ -3,1 +3,1 @@\n-func A() int { return 1 }\n+func A() int { return 2 }\n"
	reports := []LensReport{
		{LensID: "spec", Source: protocol.LensResolvedVendored, Report: "## Findings\n- [blocking] pkg/a/a.go:3-3 | Keep the contract | Evidence: Spec requires preserving the API contract | Rule: docs/spec.md | Boundary: api\n"},
		{LensID: "simplification", Source: protocol.LensResolvedVendored, Report: "## Findings\n- [advisory] pkg/a/a.go:3-3 | Remove redundant wrapper | Evidence: Simplify wrapper and remove redundant helper | Rule: - | Boundary: -\n"},
	}
	precedents := []memory.Precedent{{ID: "pkg-rule", Kind: protocol.PrecedentKindRule, Scope: []string{"pkg/a/**"}, Body: "keep"}}
	res := RunLeadPrepass(reports, &LeadPrepassOptions{
		TreeFS: src, OldTreeFS: src, NetDiff: netDiff, Precedents: precedents,
		LensTiers: map[string]string{"spec": "light", "simplification": "light"},
	})
	if len(res.Clusters) == 0 {
		t.Fatal("expected at least one cluster")
	}
	if !res.Clusters[0].RequiresHeavy {
		t.Fatalf("conflicting/precedent cluster must require heavy: %+v", res.Clusters[0])
	}
	if len(res.Clusters[0].MatchedPrecedents) == 0 {
		t.Fatalf("expected matched precedent on cluster: %+v", res.Clusters[0])
	}
}

func TestLeadRoutingRound2DecisionReasonsAndTierResolution(t *testing.T) {
	cfg := routingTestConfig()
	docs := &memory.CanonicalDocs{}
	blockingLight := protocol.Finding{ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, Lenses: []string{"correctness"}}
	blockingHeavy := protocol.Finding{ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, Lenses: []string{"architecture"}}
	advisoryHeavy := protocol.Finding{ID: "F-002", Severity: protocol.SeverityAdvisory, Status: protocol.FindingStatusOpen, Lenses: []string{"architecture"}}

	t.Run("routine fix routes to models.light", func(t *testing.T) {
		route := selectReplyLeadRoute(cfg, &protocol.ReplyRoundRequest{Findings: []protocol.Finding{blockingLight}}, docs, nil)
		if route.Runner != "codex" || route.Model != "light-model-v1" || route.Reason != "routine_fix_verification" {
			t.Fatalf("route = %+v, want codex/light-model-v1/routine_fix_verification", route)
		}
		model, reason := selectReplyLeadModel(cfg, "agy", &protocol.ReplyRoundRequest{Findings: []protocol.Finding{blockingLight}}, docs, nil)
		if model != "light-model-v1" || reason != "routine_fix_verification" {
			t.Fatalf("selectReplyLeadModel = %q/%q, want light-model-v1/routine_fix_verification", model, reason)
		}
	})

	t.Run("heavy triggers", func(t *testing.T) {
		cases := []struct {
			name       string
			req        *protocol.ReplyRoundRequest
			verify     *ReplyVerificationOutcome
			wantReason string
		}{
			{name: "final check", req: &protocol.ReplyRoundRequest{IsFinalCheck: true}, wantReason: "is_final_check"},
			{name: "rebuttal", req: &protocol.ReplyRoundRequest{Responses: []protocol.FindingResponse{{FindingID: "F-001", Action: protocol.ReplyActionRebut}}}, wantReason: "rebuttal"},
			{name: "active heavy blocking finding", req: &protocol.ReplyRoundRequest{Findings: []protocol.Finding{blockingHeavy}}, wantReason: "heavy_source_finding"},
			{name: "empirical hard failure", req: &protocol.ReplyRoundRequest{}, verify: &ReplyVerificationOutcome{HardFailure: true}, wantReason: "empirical_test_failed"},
			{name: "empirical report hard failure", req: &protocol.ReplyRoundRequest{EmpiricalTestReport: `<cr_empirical_test_run hard_failure="true">`}, wantReason: "empirical_test_failed"},
			{name: "dirty spec rerun", req: &protocol.ReplyRoundRequest{SpecRerunPaths: []string{"docs/spec.md"}}, wantReason: "spec_rerun"},
			{name: "spec rerun report", req: &protocol.ReplyRoundRequest{SpecRerunReport: "report"}, wantReason: "spec_rerun"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				route := selectReplyLeadRoute(cfg, tc.req, docs, tc.verify)
				if route.Runner != "claude" || route.Model != "heavy-model-v1" || route.Reason != tc.wantReason {
					t.Fatalf("route = %+v, want claude/heavy-model-v1/%s", route, tc.wantReason)
				}
			})
		}
	})

	t.Run("advisory heavy finding does not force heavy", func(t *testing.T) {
		route := selectReplyLeadRoute(cfg, &protocol.ReplyRoundRequest{Findings: []protocol.Finding{advisoryHeavy}}, docs, nil)
		if route.Reason != "routine_fix_verification" {
			t.Fatalf("route = %+v, want routine_fix_verification for advisory heavy finding", route)
		}
	})

	t.Run("explicit lock overrides reply triggers", func(t *testing.T) {
		locked := routingTestConfig()
		locked.LeadReviewer = config.LeadReviewerConfig{Runner: "qoder", Model: "locked-v1", RunnerExplicit: true, ModelExplicit: true}
		route := selectReplyLeadRoute(locked, &protocol.ReplyRoundRequest{IsFinalCheck: true}, docs, nil)
		if route.Runner != "qoder" || route.Model != "locked-v1" || route.Reason != "explicit_lock" {
			t.Fatalf("route = %+v, want qoder/locked-v1/explicit_lock", route)
		}
	})
}
