package reviewer

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
)

func TestSpec22Round2SharedEvidenceDoesNotAliasCrossFileHunks(t *testing.T) {
	hunk := "@@ -4,1 +4,1 @@\n-\treturn 1\n+\treturn 2\n"
	diff := "diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n" + hunk +
		"diff --git a/pkg/b/b.go b/pkg/b/b.go\n--- a/pkg/b/b.go\n+++ b/pkg/b/b.go\n" + hunk
	findings := []protocol.Finding{
		{ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, File: "pkg/a/a.go", StartLine: 4, EndLine: 4, Title: "AlphaBug bug", VerificationLevel: protocol.VerificationLevelNone},
		{ID: "F-002", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, File: "pkg/b/b.go", StartLine: 4, EndLine: 4, Title: "AlphaBug bug", VerificationLevel: protocol.VerificationLevelNone},
	}
	req := &protocol.ReplyRoundRequest{SessionID: "s", Round: 2, BaseRef: "main", DeltaDiff: diff, Findings: findings}
	plans := PlanLeadRound2Batches(req, nil, nil)
	if len(plans) != 1 {
		t.Fatalf("plans = %d, want 1", len(plans))
	}
	prompt := plans[0].Prompt
	for _, want := range []string{
		`<delta_slice id="d_1" path="pkg/a/a.go" lines="4-4"`,
		`<delta_slice id="d_2" path="pkg/b/b.go" lines="4-4"`,
		`delta_refs="d_1@pkg/a/a.go:4-4"`,
		`delta_refs="d_2@pkg/b/b.go:4-4"`,
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("cross-file identical hunk prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Count(prompt, "<delta_slice ") != 2 {
		t.Fatalf("cross-file identical hunks must produce two delta slices, got %d:\n%s", strings.Count(prompt, "<delta_slice "), prompt)
	}
	if leadEmpiricalLayerIdentity(`cmd="a"`, "same output") == leadEmpiricalLayerIdentity(`cmd="b"`, "same output") {
		t.Fatal("empirical layer identity must include command attrs")
	}
}

func TestSpec22ReplyVerificationEnvUnavailableIsNotEmpiricalFailure(t *testing.T) {
	env := &ReplyVerificationOutcome{Status: ReplyVerifyEnvUnavailable, EnvUnavailable: true, Reason: "sandbox unavailable"}
	if replyVerificationFailed(env) {
		t.Fatal("env_unavailable must not count as empirical failure")
	}
	if got := empiricalFailureTargets(env); len(got) != 0 {
		t.Fatalf("env_unavailable targets = %v, want none", got)
	}
	if !replyVerificationFailed(&ReplyVerificationOutcome{Status: ReplyVerifyFailed, HardFailure: true}) {
		t.Fatal("hard failure must count as empirical failure")
	}
	unattributed := &ReplyVerificationOutcome{Status: ReplyVerifyFailed, HardFailure: true, UnattributedFailure: true}
	if got := empiricalFailureTargets(unattributed); len(got) != 1 || got[0] != "unattributed" {
		t.Fatalf("unattributed targets = %v, want [unattributed]", got)
	}
}

func TestSpec22Round1LeadCrossLensConflictEffortWithExplicitAndHeavyRoutes(t *testing.T) {
	candidate := func(lensID, lensTier, claim, evidence string) RawCandidate {
		return RawCandidate{LensID: lensID, LensTier: lensTier, Claim: claim, Evidence: evidence, File: "pkg/a/a.go", StartLine: 4, EndLine: 4}
	}
	keep := candidate("spec", "light", "Keep the public contract", "Spec requires preserving the public API contract")
	remove := candidate("simplification", "light", "Remove redundant wrapper", "Simplify wrapper and delete redundant helper")

	explicit := routingTestConfig()
	explicit.LeadReviewer = config.LeadReviewerConfig{Runner: "qoder", Model: "locked-v1", RunnerExplicit: true, ModelExplicit: true}
	clusters := []CandidateCluster{{Candidates: []RawCandidate{keep, remove}}}
	route := selectRound1LeadRoute(explicit, clusters, nil)
	if route.Reason != leadTierReasonExplicitLock || !route.CrossLensConflict || round1LeadReasoningEffort(route) != protocol.ReasoningEffortHigh {
		t.Fatalf("explicit conflict route = %+v effort=%q, want explicit_lock + CrossLensConflict + high", route, round1LeadReasoningEffort(route))
	}

	heavy := candidate("architecture", "heavy", "Boundary violated", "pkg/a/a.go:4")
	heavyClusters := []CandidateCluster{{Candidates: []RawCandidate{heavy, keep, remove}}}
	route = selectRound1LeadRoute(routingTestConfig(), heavyClusters, nil)
	if route.Reason != leadTierReasonHeavySourceCandidate || !route.CrossLensConflict || round1LeadReasoningEffort(route) != protocol.ReasoningEffortHigh {
		t.Fatalf("heavy conflict route = %+v effort=%q, want heavy_source_candidate + CrossLensConflict + high", route, round1LeadReasoningEffort(route))
	}
}

func TestSpec22MicroCorrectnessUsesCompiledEffectiveBytes(t *testing.T) {
	var oldBody strings.Builder
	oldBody.WriteString("package a\n\nfunc Big() int {\n")
	for i := range 120 {
		oldBody.WriteString("\t// large unchanged context line with enough payload to exceed four kibibytes easily\n")
		_ = i
	}
	oldBody.WriteString("\treturn 1\n}\n")
	newBody := strings.Replace(oldBody.String(), "\treturn 1", "\treturn 2", 1)
	src := fstest.MapFS{"pkg/a/a.go": {Data: []byte(newBody)}}
	diff := "diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n@@ -124,1 +124,1 @@\n-\treturn 1\n+\treturn 2\n"
	pack := ctxpack.Compile(src, diff, 64*1024)
	if !pack.Complete || diffpack.EffectivePromptBytes(pack.Body) < microCorrectnessShardMaxEffBytes {
		t.Fatalf("fixture pack must be Complete with >=4 KiB inlined R0, complete=%t eff=%d", pack.Complete, diffpack.EffectivePromptBytes(pack.Body))
	}
	if diffpack.EffectivePromptBytes(diff) >= microCorrectnessShardMaxEffBytes {
		t.Fatalf("fixture diff must be small, eff=%d", diffpack.EffectivePromptBytes(diff))
	}
	ctx := &RepoContextSummary{
		ShardFiles:    []string{"pkg/a/a.go"},
		ShardEffBytes: diffpack.EffectivePromptBytes(diff),
		ShardPack:     &pack,
	}
	correctness := &lens.ResolvedLens{ID: lensIDCorrectness, ResolvedSource: protocol.LensResolvedVendored}
	if got := lensReasoningEffort(correctness, ctx, true); got != protocol.ReasoningEffortHigh {
		t.Fatalf("small diff with large inlined R0 effort = %q, want high", got)
	}

	smallPack := &ctxpack.Pack{Complete: true, Body: "<cr_shard_context complete=\"true\">\nsmall\n</cr_shard_context>\n"}
	ctx.ShardPack = smallPack
	if got := lensReasoningEffort(correctness, ctx, true); got != protocol.ReasoningEffortMedium {
		t.Fatalf("micro compiled shard effort = %q, want medium", got)
	}
}

func TestSpec22Round1BatchPackingAccountsForPromptPrefix(t *testing.T) {
	clusters := make([]CandidateCluster, 0, 8)
	for i := range 8 {
		clusters = append(clusters, CandidateCluster{
			ClusterID:      "cluster-" + string(rune('a'+i)),
			PrimaryPackage: "pkg/a",
			Candidates: []RawCandidate{{
				CandidateID: "candidate-" + string(rune('a'+i)),
				LensID:      "correctness",
				File:        "pkg/a/a.go",
				StartLine:   1,
				EndLine:     1,
				Claim:       strings.Repeat("claim payload ", 160),
				Evidence:    strings.Repeat("evidence payload ", 200),
			}},
		})
	}
	specPaths := make([]string, 0, 200)
	for range 200 {
		specPaths = append(specPaths, "docs/specs/22-reasoning-tiering-compiled-packing-and-evidence-normalization/section-"+strings.Repeat("x", 40)+"/spec.md")
	}
	input := &LeadRound1PromptInput{BaseRef: "main", TreeSHA: "tree", SpecPaths: specPaths, Clusters: []CandidateCluster{{}}}
	prefixEff := diffpack.EffectivePromptBytes(leadRound1PromptPrefix(input))
	if prefixEff < 20*1024 || prefixEff > leadBatchMaxEffectiveBytes-8*1024 {
		t.Fatalf("fixture prompt prefix eff=%d, want 20-56 KiB", prefixEff)
	}
	batches := packLeadCandidateBatchesWithPrefix(clusters, prefixEff)
	if len(batches) < 2 {
		t.Fatalf("prefix-aware packing must split clusters, got %d batch(es)", len(batches))
	}
	byID := make(map[string]CandidateCluster, len(clusters))
	for i := range clusters {
		byID[clusters[i].ClusterID] = clusters[i]
	}
	seen := make(map[string]int)
	for i := range batches {
		batch := &batches[i]
		if batch.DecisionItems > leadBatchMaxDecisionItems {
			t.Errorf("batch %s items=%d > 15", batch.BatchID, batch.DecisionItems)
		}
		group := make([]CandidateCluster, 0, len(batch.ClusterIDs))
		for _, id := range batch.ClusterIDs {
			seen[id]++
			group = append(group, byID[id])
		}
		trial := *input
		trial.Clusters = group
		trial.BatchIndex = i + 1
		trial.BatchTotal = len(batches)
		prompt := BuildLeadRound1Prompt(&trial)
		if eff := diffpack.EffectivePromptBytes(prompt); eff > leadBatchMaxEffectiveBytes {
			t.Errorf("batch %s full prompt eff=%d > 64 KiB", batch.BatchID, eff)
		}
		if strings.Contains(prompt, `truncated="true"`) {
			t.Errorf("batch %s truncated evidence instead of splitting batches", batch.BatchID)
		}
	}
	for i := range clusters {
		if seen[clusters[i].ClusterID] != 1 {
			t.Errorf("cluster %s occurrences=%d, want 1", clusters[i].ClusterID, seen[clusters[i].ClusterID])
		}
	}

	huge := CandidateCluster{
		ClusterID:      "cluster-huge",
		PrimaryPackage: strings.Repeat("pkg/", 200),
		Candidates: []RawCandidate{{
			CandidateID: "candidate-huge", LensID: "correctness", File: strings.Repeat("pkg/a/", 200) + "a.go",
			StartLine: 1, EndLine: 1, Symbol: strings.Repeat("LongSymbol", 200), RuleOrSpecRef: strings.Repeat("rule ", 500),
		}},
	}
	const tight = 200
	rendered := renderLeadCandidateClustersWithCap([]CandidateCluster{huge}, 1, 1, tight)
	if eff := diffpack.EffectivePromptBytes(rendered); eff > tight {
		t.Fatalf("header-overflow render eff=%d > %d", eff, tight)
	}
}

func TestSpec22FinalCheckSplitsBatchesWithinCapsAndPreservesNetDiffScan(t *testing.T) {
	findings, diff := markerFindings(20, "pkg/a", 2)
	var netDiff strings.Builder
	netDiff.WriteString(diff)
	netDiff.WriteString("diff --git a/pkg/extra/netonly.go b/pkg/extra/netonly.go\n--- a/pkg/extra/netonly.go\n+++ b/pkg/extra/netonly.go\n@@ -1,0 +1,400 @@\n")
	for range 400 {
		_, _ = netDiff.WriteString("+// NET_DIFF_SCAN_MARKER " + strings.Repeat("n", 80) + "\n")
	}
	req := &protocol.ReplyRoundRequest{SessionID: "s", Round: 3, BaseRef: "main", DeltaDiff: diff, NetDiff: netDiff.String(), Findings: findings, IsFinalCheck: true}
	plans := PlanLeadRound2Batches(req, nil, nil)
	if len(plans) < 2 {
		t.Fatalf("20-finding final_check must split, got %d plan(s)", len(plans))
	}
	seen := make(map[string]int)
	netDiffPlans := 0
	for i := range plans {
		plan := &plans[i]
		if len(plan.FindingIDs) > leadBatchMaxDecisionItems {
			t.Errorf("final plan %d items=%d > 15", i, len(plan.FindingIDs))
		}
		if eff := diffpack.EffectivePromptBytes(plan.Prompt); eff > leadBatchMaxEffectiveBytes {
			t.Errorf("final plan %d prompt eff=%d > 64 KiB", i, eff)
		}
		for _, id := range plan.FindingIDs {
			seen[id]++
		}
		if strings.Contains(plan.Prompt, "<net_diff>") {
			netDiffPlans++
			if !strings.Contains(plan.Prompt, "NET_DIFF_SCAN_MARKER") {
				t.Errorf("final net_diff plan %d missing net diff content", i)
			}
		}
	}
	for i := range findings {
		if seen[findings[i].ID] != 1 {
			t.Errorf("finding %s occurrences=%d, want 1 across final_check batches", findings[i].ID, seen[findings[i].ID])
		}
	}
	if netDiffPlans != 1 {
		t.Fatalf("final_check net_diff scan plans = %d, want 1", netDiffPlans)
	}
}

func TestSpec22VerificationScopesNonGoMappingAndGating(t *testing.T) {
	cases := []struct {
		file, wantTarget, wantPaired string
	}{
		{"pkg/a/a.go", "pkg/a", "pkg/a"},
		{"pkg/a/a.py", "pkg/a", "tests"},
		{"src/sync/checkpoint.py", "src/sync", "tests"},
		{"web/app.ts", "web", "web/__tests__"},
		{"src/lib.rs", "src", "tests"},
		{"crates/a/src/lib.rs", "crates/a/src", "crates/a/tests"},
		{"tests/test_a.py", "tests", "tests"},
	}
	for _, tc := range cases {
		target, paired := VerificationScopesForFinding(&protocol.Finding{ID: "F-001", File: tc.file})
		if target != tc.wantTarget || paired != tc.wantPaired {
			t.Errorf("VerificationScopesForFinding(%q) = (%q,%q), want (%q,%q)", tc.file, target, paired, tc.wantTarget, tc.wantPaired)
		}
	}
	pyFinding := &protocol.Finding{ID: "F-002", File: "src/sync/checkpoint.py"}
	passed := &ReplyVerificationOutcome{Status: ReplyVerifyPassed, PassedScopes: []string{"src/sync", "tests"}}
	if !verificationScopesPassed(passed, pyFinding) {
		t.Fatal("non-Go python target + tests scopes must satisfy pairing")
	}
	missingPaired := &ReplyVerificationOutcome{Status: ReplyVerifyPassed, PassedScopes: []string{"src/sync"}}
	if verificationScopesPassed(missingPaired, pyFinding) {
		t.Fatal("missing paired test scope must stay fail-closed partial")
	}
	failedTarget := &ReplyVerificationOutcome{Status: ReplyVerifyPassed, PassedScopes: []string{"src/sync", "tests"}, FailedScopes: []string{"src/sync"}}
	if verificationScopesPassed(failedTarget, pyFinding) {
		t.Fatal("failed target scope must not pass")
	}
}
