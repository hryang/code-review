package reviewer

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/replay"
)

func leadTestFile(content string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte(content)}
}

func findLeadCandidate(t *testing.T, cands []RawCandidate, lensID, claimSubstr string) *RawCandidate {
	t.Helper()
	for i := range cands {
		if cands[i].LensID == lensID && strings.Contains(cands[i].Claim+cands[i].Evidence, claimSubstr) {
			return &cands[i]
		}
	}
	t.Fatalf("missing candidate lens=%q claim=%q in %+v", lensID, claimSubstr, cands)
	return nil
}

func findLeadClusterByPackage(t *testing.T, clusters []CandidateCluster, pkg string) *CandidateCluster {
	t.Helper()
	for i := range clusters {
		if clusters[i].PrimaryPackage == pkg {
			return &clusters[i]
		}
	}
	t.Fatalf("missing cluster primary_package=%q in %+v", pkg, clusters)
	return nil
}

func TestLeadPrepassDualTrackNormalizationValidationAndFallback(t *testing.T) {
	src := fstest.MapFS{
		"pkg/a/a.go": leadTestFile("package a\n\nfunc Alpha() int {\n\treturn 1\n}\n\nfunc Beta() int {\n\treturn 2\n}\n"),
	}
	netDiff := "diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n@@ -4,1 +4,1 @@\n-\treturn 1\n+\treturn 2\n"
	reports := []LensReport{
		{
			LensID: "external-review", Source: protocol.LensResolvedExternal,
			Report: "## Findings\n" +
				"- **Stale cache** (`pkg/a/a.go:4`): The cache is never invalidated on delete, so readers observe stale entries after writes.\n" +
				"- **Off-hunk issue** (`pkg/a/a.go:8`): Writers bypass the lock even though callers expect serialized access and may corrupt balances.\n" +
				"- **Beyond EOF** (`pkg/a/a.go:100`): The claimed line number exceeds the actual file boundary but still needs deterministic clamping.\n" +
				"- **Missing file** (`pkg/missing.go:1`): A hallucinated path must be marked citation_unverified instead of silently trusted.\n" +
				"- [blocking] pkg/a/a.go:4 | Empty noise | Evidence:  | Rule: - | Boundary: -\n" +
				"- [blocking] pkg/a/a.go:4 | Missing evidence field | Rule: - | Boundary: -\n",
		},
		{
			LensID: "correctness", Source: protocol.LensResolvedVendored,
			Report: "## Findings\n- [blocking] pkg/a/a.go:4-4 | Contract break | Evidence: Alpha now returns wrong value | Rule: docs/specs/x.md | Boundary: api\n",
		},
		{
			LensID: "external-bold", Source: protocol.LensResolvedExternal,
			Report: "## Findings\n\n### Cache invalidation bug\n- **Location:** `pkg/a/a.go:4`\n- **Evidence:** The cache is never invalidated on delete and readers observe stale entries.\n- **Severity:** blocking\n",
		},
		{
			LensID: "architecture", Source: protocol.LensResolvedExternal, UnverifiedRetry: true,
			Report: "## Module notes\n\nThe billing recurrence path skips ledger locking and can double-charge a retried payment without any file anchor.\n",
		},
	}
	res := RunLeadPrepass(reports, &LeadPrepassOptions{TreeFS: src, NetDiff: netDiff})
	if res.Funnel.RawCandidates != len(res.RawCandidates) || res.Funnel.RawCandidates == 0 {
		t.Fatalf("funnel raw=%d rawCandidates=%d", res.Funnel.RawCandidates, len(res.RawCandidates))
	}
	if res.Funnel.DroppedEmptyEvidence != 2 {
		t.Fatalf("dropped_empty_evidence=%d, want 2", res.Funnel.DroppedEmptyEvidence)
	}
	if res.Funnel.ValidCandidates != len(res.Candidates) || res.Funnel.ValidCandidates != res.Funnel.RawCandidates-2 {
		t.Fatalf("funnel valid=%d candidates=%d raw=%d", res.Funnel.ValidCandidates, len(res.Candidates), res.Funnel.RawCandidates)
	}
	if res.Funnel.Clusters != len(res.Clusters) {
		t.Fatalf("funnel clusters=%d actual=%d", res.Funnel.Clusters, len(res.Clusters))
	}

	stale := findLeadCandidate(t, res.Candidates, "external-review", "Stale cache")
	if stale.File != "pkg/a/a.go" || stale.StartLine != 4 || stale.CitationUnverified {
		t.Fatalf("stale candidate = %+v, want pkg/a/a.go:4 verified", stale)
	}
	if stale.Symbol != "Alpha" {
		t.Fatalf("stale symbol = %q, want Alpha", stale.Symbol)
	}
	offHunk := findLeadCandidate(t, res.Candidates, "external-review", "Off-hunk issue")
	if !offHunk.CitationUnverified {
		t.Fatalf("off-hunk candidate must be citation_unverified: %+v", offHunk)
	}
	beyond := findLeadCandidate(t, res.Candidates, "external-review", "Beyond EOF")
	if beyond.StartLine != 9 || beyond.EndLine != 9 || !beyond.CitationUnverified {
		t.Fatalf("beyond-EOF candidate = %+v, want clamped 9..9 citation_unverified", beyond)
	}
	missing := findLeadCandidate(t, res.Candidates, "external-review", "Missing file")
	if !missing.CitationUnverified {
		t.Fatalf("missing-file candidate must be citation_unverified: %+v", missing)
	}
	structured := findLeadCandidate(t, res.Candidates, "correctness", "Contract break")
	if structured.SeverityHint != protocol.SeverityBlocking || structured.RuleOrSpecRef != "docs/specs/x.md" || structured.BoundaryCrossed != "api" || structured.Evidence != "Alpha now returns wrong value" {
		t.Fatalf("structured candidate mismatch: %+v", structured)
	}
	bold := findLeadCandidate(t, res.Candidates, "external-bold", "Cache invalidation bug")
	if bold.File != "pkg/a/a.go" || bold.StartLine != 4 || bold.SeverityHint != protocol.SeverityBlocking || !strings.Contains(bold.Evidence, "never invalidated on delete") {
		t.Fatalf("bold key-value candidate mismatch: %+v", bold)
	}
	fallback := findLeadCandidate(t, res.Candidates, "architecture", "billing recurrence path")
	if fallback.File != "" || !fallback.UnverifiedRetry {
		t.Fatalf("fallback candidate = %+v, want module-level unverified_retry=true", fallback)
	}
	foundFallbackCluster := false
	for i := range res.Clusters {
		cluster := &res.Clusters[i]
		if cluster.PrimaryPackage != leadModuleLevelPackage || len(cluster.Candidates) != 1 {
			continue
		}
		if cluster.Candidates[0].CandidateID == fallback.CandidateID {
			foundFallbackCluster = true
			if !cluster.RequiresHeavy {
				t.Fatalf("architecture fallback cluster must require heavy: %+v", cluster)
			}
		}
	}
	if !foundFallbackCluster {
		t.Fatalf("substantive unlocated paragraph was not preserved as a module-level single-candidate cluster: %+v", res.Clusters)
	}
	prompt := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef:    "main",
		NetDiff:    netDiff,
		Clusters:   res.Clusters,
		BatchIndex: 1, BatchTotal: 1,
	})
	for _, marker := range []string{`citation_unverified="true"`, `unverified_retry="true"`, "billing recurrence path"} {
		if !strings.Contains(prompt, marker) {
			t.Errorf("Lead prompt missing %q:\n%s", marker, prompt)
		}
	}
}

func TestLeadPrepassExternalSkillFallbackSurvivesWithoutFileAnchor(t *testing.T) {
	report := "## Reviewer summary\n\n" +
		"The scheduler releases its mutex before writing the shared slice, and concurrent callers can interleave mutations and corrupt state without a concrete file path.\n"
	res := RunLeadPrepass([]LensReport{{
		LensID: "mounted-skill", Source: protocol.LensResolvedExternal, Report: report,
	}}, &LeadPrepassOptions{})
	if len(res.Candidates) != 1 {
		t.Fatalf("candidates = %+v, want 1 fallback", res.Candidates)
	}
	cand := res.Candidates[0]
	if cand.File != "" || cand.Claim == "" || !strings.Contains(cand.Evidence, "scheduler releases its mutex") {
		t.Fatalf("fallback candidate lost substantive content: %+v", cand)
	}
	if len(res.Clusters) != 1 || len(res.Clusters[0].Candidates) != 1 {
		t.Fatalf("fallback must form a module-level single-candidate cluster: %+v", res.Clusters)
	}
}

func TestLeadPrepassPrecedentBindingIsPathScopedPerCluster(t *testing.T) {
	src := fstest.MapFS{
		"pkg/a/a.go": leadTestFile("package a\n\nfunc A() int { return 1 }\n"),
		"pkg/b/b.go": leadTestFile("package b\n\nfunc B() int { return 1 }\n"),
		"pkg/c/c.go": leadTestFile("package c\n\nfunc C() int { return 1 }\n"),
	}
	netDiff := "diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n@@ -1,3 +1,3 @@\n package a\n \n-func A() int { return 1 }\n+func A() int { return 2 }\n" +
		"diff --git a/pkg/b/b.go b/pkg/b/b.go\n--- a/pkg/b/b.go\n+++ b/pkg/b/b.go\n@@ -1,3 +1,3 @@\n package b\n \n-func B() int { return 1 }\n+func B() int { return 2 }\n" +
		"diff --git a/pkg/c/c.go b/pkg/c/c.go\n--- a/pkg/c/c.go\n+++ b/pkg/c/c.go\n@@ -1,3 +1,3 @@\n package c\n \n-func C() int { return 1 }\n+func C() int { return 2 }\n"
	report := "## Findings\n" +
		"- [blocking] pkg/a/a.go:3 | Alpha | Evidence: alpha evidence text | Rule: - | Boundary: -\n" +
		"- [blocking] pkg/b/b.go:3 | Beta | Evidence: beta evidence text | Rule: - | Boundary: -\n" +
		"- [blocking] pkg/c/c.go:3 | Gamma | Evidence: gamma evidence text | Rule: - | Boundary: -\n"
	precedents := []memory.Precedent{
		{ID: "beta-rule", Kind: protocol.PrecedentKindRule, Scope: []string{"pkg/b/**"}, Body: "Beta must stay locked."},
		{ID: "gamma-exempt", Kind: protocol.PrecedentKindExemption, Scope: []string{"pkg/c/**"}, Body: "Gamma legacy exception applies."},
		{ID: "unrelated-rule", Kind: protocol.PrecedentKindRule, Scope: []string{"pkg/z/**"}, Body: "Unrelated."},
	}
	res := RunLeadPrepass([]LensReport{{LensID: "standards", Source: protocol.LensResolvedVendored, Report: report}}, &LeadPrepassOptions{
		TreeFS: src, OldTreeFS: src, NetDiff: netDiff, Precedents: precedents,
	})
	if len(res.Clusters) != 3 {
		t.Fatalf("clusters = %d, want 3: %+v", len(res.Clusters), res.Clusters)
	}
	ca := findLeadClusterByPackage(t, res.Clusters, "pkg/a")
	cb := findLeadClusterByPackage(t, res.Clusters, "pkg/b")
	cc := findLeadClusterByPackage(t, res.Clusters, "pkg/c")
	if len(ca.MatchedPrecedents) != 0 {
		t.Fatalf("unrelated cluster pkg/a got precedents: %+v", ca.MatchedPrecedents)
	}
	if len(cb.MatchedPrecedents) != 1 || cb.MatchedPrecedents[0].ID != "beta-rule" {
		t.Fatalf("pkg/b precedents = %+v, want beta-rule only", cb.MatchedPrecedents)
	}
	if len(cc.MatchedPrecedents) != 1 || cc.MatchedPrecedents[0].ID != "gamma-exempt" {
		t.Fatalf("pkg/c precedents = %+v, want gamma-exempt only", cc.MatchedPrecedents)
	}
	promptA := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef: "main", NetDiff: netDiff, Precedents: precedents,
		Clusters: []CandidateCluster{*ca}, BatchIndex: 1, BatchTotal: 1,
	})
	if strings.Contains(promptA, "beta-rule") || strings.Contains(promptA, "gamma-exempt") || strings.Contains(promptA, "unrelated-rule") {
		t.Fatalf("Lead prompt for pkg/a broadcast unrelated precedents:\n%s", promptA)
	}
}

func TestLeadPrepassDeletedOldTreeCitationAndRetryMarking(t *testing.T) {
	current := fstest.MapFS{
		"go.mod": leadTestFile("module example.com/old\n\ngo 1.24\n"),
	}
	old := fstest.MapFS{
		"pkg/old/old.go": leadTestFile("package old\n\nfunc Removed() {}\n"),
	}
	netDiff := "diff --git a/pkg/old/old.go b/pkg/old/old.go\ndeleted file mode 100644\n--- a/pkg/old/old.go\n+++ /dev/null\n@@ -1,3 +0,0 @@\n-package old\n-\n-func Removed() {}\n"
	res := RunLeadPrepass([]LensReport{{
		LensID: "correctness", Source: protocol.LensResolvedVendored, UnverifiedRetry: true,
		Report: "## Findings\n- [blocking] pkg/old/old.go:3-3 | Removed symbol referenced | Evidence: caller still uses Removed after deletion | Rule: - | Boundary: pkg\n",
	}}, &LeadPrepassOptions{TreeFS: current, OldTreeFS: old, NetDiff: netDiff})
	if len(res.Candidates) != 1 {
		t.Fatalf("candidates = %+v, want 1", res.Candidates)
	}
	cand := res.Candidates[0]
	if cand.File != "pkg/old/old.go" || cand.StartLine != 3 || cand.CitationUnverified {
		t.Fatalf("deleted-old-tree candidate = %+v, want verified pkg/old/old.go:3", cand)
	}
	if !cand.UnverifiedRetry {
		t.Fatalf("zero-tool retry candidate must keep unverified_retry=true: %+v", cand)
	}
}

func TestLeadPrepassHighCombinationClusteringBatchesAndReplay(t *testing.T) {
	src := fstest.MapFS{
		"go.mod":           leadTestFile("module example.com/cluster\n\ngo 1.24\n"),
		"pkg/def/def.go":   leadTestFile("package def\n\nfunc Exported(x int) int {\n\treturn x + 1\n}\n"),
		"pkg/call/call.go": leadTestFile("package call\n\nimport \"example.com/cluster/pkg/def\"\n\nfunc Caller() int {\n\treturn def.Exported(1)\n}\n"),
		"pkg/a/a.go":       leadTestFile("package a\n\nfunc Alpha() int {\n\tvalue := 1\n\treturn value\n}\n"),
	}
	netDiff := "diff --git a/pkg/def/def.go b/pkg/def/def.go\n--- a/pkg/def/def.go\n+++ b/pkg/def/def.go\n@@ -3,3 +3,3 @@\n func Exported(x int) int {\n-\treturn x + 1\n+\treturn x + 2\n }\n" +
		"diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n@@ -3,4 +3,4 @@\n func Alpha() int {\n-\tvalue := 1\n+\tvalue := 2\n \treturn value\n }\n"
	reports := make([]LensReport, 0, 6)
	lenses := []string{"correctness", "standards", "simplification"}
	payload := strings.Repeat("concurrent evidence payload with detailed trigger trace ", 20)
	for _, lensID := range lenses {
		var b strings.Builder
		b.WriteString("## Findings\n")
		for i := range 40 {
			_, _ = fmt.Fprintf(&b, "- [blocking] pkg/a/a.go:4-5 | %s divergent title %d | Evidence: %s item %d | Rule: CODING_STANDARDS.md | Boundary: package\n",
				lensID, i, payload, i)
		}
		reports = append(reports, LensReport{LensID: lensID, Source: protocol.LensResolvedVendored, Report: b.String()})
	}
	reports = append(reports,
		LensReport{
			LensID: "correctness", Source: protocol.LensResolvedVendored,
			Report: "## Findings\n- [blocking] pkg/def/def.go:4 | Exported changed | Evidence: return value changed | Rule: - | Boundary: pkg\n",
		},
		LensReport{
			LensID: "architecture", Source: protocol.LensResolvedVendored,
			Report: "## Findings\n- [blocking] pkg/call/call.go:6 | Caller affected | Evidence: caller uses Exported without update | Rule: - | Boundary: pkg\n",
		},
	)
	res := RunLeadPrepass(reports, &LeadPrepassOptions{TreeFS: src, NetDiff: netDiff})
	if res.Funnel.RawCandidates < 122 {
		t.Fatalf("raw candidates = %d, want >= 122", res.Funnel.RawCandidates)
	}
	if res.Funnel.ValidCandidates != res.Funnel.RawCandidates {
		t.Fatalf("valid candidates = %d, want raw=%d (none should be dropped)", res.Funnel.ValidCandidates, res.Funnel.RawCandidates)
	}

	var huge *CandidateCluster
	for i := range res.Clusters {
		if len(res.Clusters[i].Candidates) >= 120 {
			huge = &res.Clusters[i]
			break
		}
	}
	if huge == nil {
		t.Fatalf("120+ same-root-cause candidates did not collapse into one cluster: %+v", res.Clusters)
	}
	lensSeen := map[string]bool{}
	for i := range huge.Candidates {
		lensSeen[huge.Candidates[i].LensID] = true
	}
	for _, lensID := range lenses {
		if !lensSeen[lensID] {
			t.Errorf("huge cluster missing lens %q", lensID)
		}
	}

	callCluster := findLeadClusterByPackage(t, res.Clusters, "pkg/call")
	if len(callCluster.Candidates) != 2 {
		t.Fatalf("cross-package call-edge cluster candidates = %d, want def+call 2: %+v", len(callCluster.Candidates), callCluster.Candidates)
	}
	for i := range callCluster.Candidates {
		cand := &callCluster.Candidates[i]
		if cand.CitationUnverified {
			t.Errorf("1-hop caller/def candidate unexpectedly citation_unverified: %+v", cand)
		}
	}

	batchCount := make(map[string]int)
	clusterByID := make(map[string]*CandidateCluster, len(res.Clusters))
	for i := range res.Clusters {
		clusterByID[res.Clusters[i].ClusterID] = &res.Clusters[i]
	}
	for i := range res.Batches {
		batch := &res.Batches[i]
		if batch.EffectiveBytes > leadBatchMaxEffectiveBytes {
			t.Errorf("batch %s effective bytes = %d > 64 KiB", batch.BatchID, batch.EffectiveBytes)
		}
		actual := make([]CandidateCluster, 0, len(batch.ClusterIDs))
		for _, clusterID := range batch.ClusterIDs {
			batchCount[clusterID]++
			if cluster, ok := clusterByID[clusterID]; ok {
				actual = append(actual, *cluster)
			}
		}
		rendered := RenderLeadCandidateClusters(actual, i+1, len(res.Batches))
		if eff := diffpack.EffectivePromptBytes(rendered); eff > leadBatchMaxEffectiveBytes {
			t.Errorf("batch %s rendered candidate_clusters eff=%d > 64 KiB", batch.BatchID, eff)
		}
	}
	for i := range res.Clusters {
		id := res.Clusters[i].ClusterID
		if batchCount[id] != 1 {
			t.Errorf("cluster %s split across batches: batch occurrences=%d", id, batchCount[id])
		}
	}
	if len(res.Batches) == 0 {
		t.Fatal("expected at least one batch")
	}

	replayReports := make([]replay.LensReport, 0, len(reports))
	for i := range reports {
		replayReports = append(replayReports, replay.LensReport{
			SchemaVersion: protocol.SchemaVersion, Round: 1,
			LensID: reports[i].LensID, Source: string(reports[i].Source), Report: reports[i].Report,
		})
	}
	replayed, err := ReplayLeadPrepass(&replay.RoundBundle{Round: 1, LensReports: replayReports}, &LeadPrepassOptions{TreeFS: src, NetDiff: netDiff})
	if err != nil {
		t.Fatalf("ReplayLeadPrepass: %v", err)
	}
	if !reflect.DeepEqual(replayed.Clusters, res.Clusters) || !reflect.DeepEqual(replayed.Batches, res.Batches) {
		t.Fatalf("offline replay diverged from direct prepass")
	}
	bundle := &replay.Bundle{Rounds: []replay.RoundBundle{{Round: 1, LensReports: replayReports}}}
	replayedRound, err := ReplayLeadPrepassRound(bundle, 1, &LeadPrepassOptions{TreeFS: src, NetDiff: netDiff})
	if err != nil || !reflect.DeepEqual(replayedRound.Clusters, res.Clusters) {
		t.Fatalf("ReplayLeadPrepassRound mismatch: err=%v clusters=%d", err, len(replayedRound.Clusters))
	}
}

func TestLeadCandidateOutputContractOnlyForBuiltInVendoredLenses(t *testing.T) {
	vendored := BuildLensPrompt(&LensPromptInput{Lens: &lens.ResolvedLens{
		ID: "correctness", ResolvedSource: protocol.LensResolvedVendored, SkillContent: "# Skill",
	}})
	if !strings.Contains(vendored, "[CANDIDATE OUTPUT CONTRACT") || !strings.Contains(vendored, "Evidence:") || !strings.Contains(vendored, "path/to/file:start-end") {
		t.Fatalf("vendored lens prompt missing compact candidate contract:\n%s", vendored)
	}
	external := BuildLensPrompt(&LensPromptInput{Lens: &lens.ResolvedLens{
		ID: "correctness", ResolvedSource: protocol.LensResolvedExternal, SkillContent: "# External Skill",
	}})
	if strings.Contains(external, "[CANDIDATE OUTPUT CONTRACT") {
		t.Fatalf("external SKILL.md lens prompt must keep native free-form format:\n%s", external)
	}
}

func TestLeadCandidatePromptCappingReservesSuffixAndFitsBudget(t *testing.T) {
	if got := capPromptText("some long body", 0); got != "" {
		t.Fatalf("capPromptText maxEff=0 = %q, want empty", got)
	}
	if got := capPromptText("some long body", -1); got != "some long body" {
		t.Fatalf("capPromptText maxEff=-1 = %q, want unlimited", got)
	}
	long := strings.Repeat("capped body line with detail\n", 100)
	for budget := 1; budget <= 300; budget++ {
		capped := capPromptText(long, budget)
		if eff := diffpack.EffectivePromptBytes(capped); eff > budget {
			t.Fatalf("capPromptText budget=%d eff=%d exceeds budget: %q", budget, eff, capped)
		}
	}

	shared := strings.Repeat("shared claim and evidence detail for extreme cluster ", 2500)
	cluster := &CandidateCluster{
		ClusterID:      "cluster-extreme",
		PrimaryPackage: "pkg/extreme",
		Candidates: []RawCandidate{
			{
				CandidateID: "candidate-001", LensID: "correctness", File: "pkg/extreme/x.go",
				StartLine: 10, EndLine: 12, Claim: shared, Evidence: shared,
			},
			{
				CandidateID: "candidate-002", LensID: "standards", File: "pkg/extreme/x.go",
				StartLine: 11, EndLine: 13, Claim: shared, Evidence: shared,
			},
		},
	}
	emptyBodies := renderLeadCandidateClusterCompressed(cluster, 0)
	if strings.Contains(emptyBodies, "shared claim and evidence detail") {
		t.Fatalf("compressed render maxBodyEff=0 must not treat 0 as unlimited")
	}
	budgets := []int{100, 200, 500, len(shared) / 4, len(shared) / 2, len(shared) - 2, len(shared) - 1, len(shared), len(shared) + 1}
	prevEff := -1
	for _, maxBody := range budgets {
		eff := diffpack.EffectivePromptBytes(renderLeadCandidateClusterCompressed(cluster, maxBody))
		if eff < prevEff {
			t.Fatalf("compressed render not monotonic at maxBody=%d: eff=%d < prev=%d", maxBody, eff, prevEff)
		}
		prevEff = eff
	}
	fitted := fitCompressedClusterToBudget(cluster)
	if eff := diffpack.EffectivePromptBytes(fitted); eff > leadClusterBudgetBytes {
		t.Fatalf("fitted cluster eff=%d > budget=%d", eff, leadClusterBudgetBytes)
	}
	if strings.Count(fitted, "<candidate id=") != 2 || !strings.Contains(fitted, "cluster-extreme") {
		t.Fatalf("fitted cluster dropped candidates or cluster id:\n%s", fitted[:min(len(fitted), 400)])
	}
	if !strings.Contains(fitted, leadPromptTruncSuffix) {
		t.Fatalf("fitted cluster missing truncation suffix")
	}
	if rendered := renderLeadCandidateCluster(cluster); diffpack.EffectivePromptBytes(rendered) > leadClusterBudgetBytes {
		t.Fatalf("renderLeadCandidateCluster eff=%d > budget=%d", diffpack.EffectivePromptBytes(rendered), leadClusterBudgetBytes)
	}
}

func TestLeadPrepassSubstantiveSplitReportYieldsFallbackCandidate(t *testing.T) {
	report := "## Notes\n" +
		"- first short point\n" +
		"- second short point\n" +
		"- third short point\n" +
		"- fourth short point\n"
	cands := NormalizeLensReports([]LensReport{{
		LensID: "external-skill", Source: protocol.LensResolvedExternal, Report: report,
	}}, nil)
	if len(cands) != 1 {
		t.Fatalf("candidates = %+v, want 1 fallback for substantive split report", cands)
	}
	if !strings.Contains(cands[0].Evidence, "fourth short point") || cands[0].Claim == "" {
		t.Fatalf("fallback candidate lost substantive report content: %+v", cands[0])
	}
}

func TestLeadPrepassShortExplicitSeverityCountsAsFindingShape(t *testing.T) {
	cands := NormalizeLensReports([]LensReport{{
		LensID: "correctness", Source: protocol.LensResolvedVendored,
		Report: "## Findings\n" +
			"- [blocking] nil deref\n" +
			"- critical: race condition\n",
	}}, nil)
	if len(cands) != 2 {
		t.Fatalf("candidates = %+v, want 2 short explicit findings", cands)
	}
	for i := range cands {
		if cands[i].SeverityHint != protocol.SeverityBlocking {
			t.Errorf("candidate %d severity = %q, want blocking: %+v", i, cands[i].SeverityHint, cands[i])
		}
	}

	nonExplicit := NormalizeLensReports([]LensReport{{
		LensID: "correctness", Source: protocol.LensResolvedVendored,
		Report: "## Findings\n- The scheduler releases its mutex before writing shared state so callers corrupt data.\n",
	}}, nil)
	if len(nonExplicit) != 1 || nonExplicit[0].SeverityHint != protocol.SeverityAdvisory {
		t.Fatalf("non-explicit substantive entry = %+v, want advisory fallback", nonExplicit)
	}
	noise := NormalizeLensReports([]LensReport{{
		LensID: "correctness", Source: protocol.LensResolvedVendored,
		Report: "## Summary\n- No blocking issues\n",
	}}, nil)
	if len(noise) != 0 {
		t.Fatalf("negated boilerplate must not become finding shape: %+v", noise)
	}
}

func TestLeadDiffMarkerPathParsingQuotedAndPrefixed(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		fallback string
		prefix   string
		want     string
	}{
		{name: "a-prefixed nested b path", raw: "a/b/pkg/x.go", prefix: "a/", want: "b/pkg/x.go"},
		{name: "b-prefixed nested b path", raw: "b/b/pkg/x.go", prefix: "b/", want: "b/pkg/x.go"},
		{name: "quoted path with spaces", raw: `"a/pkg/with space.go"`, prefix: "a/", want: "pkg/with space.go"},
		{name: "quoted escaped utf8", raw: `"b/pkg/\303\251.go"`, prefix: "b/", want: "pkg/é.go"},
		{name: "quoted dev null", raw: `"/dev/null"`, fallback: "old.go", prefix: "b/", want: ""},
		{name: "unquoted dev null", raw: "/dev/null", fallback: "old.go", prefix: "b/", want: ""},
		{name: "tab timestamp stripped", raw: "a/pkg/x.go\t2026-01-01 00:00:00 +0000", prefix: "a/", want: "pkg/x.go"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseDiffMarkerPathSide(tc.raw, tc.fallback, tc.prefix); got != tc.want {
				t.Fatalf("parseDiffMarkerPathSide(%q, prefix=%q) = %q, want %q", tc.raw, tc.prefix, got, tc.want)
			}
		})
	}
	if got := parseDiffMarkerPath("a/b/pkg/x.go", ""); got != "b/pkg/x.go" {
		t.Fatalf("generic parseDiffMarkerPath stripped prefix twice: %q", got)
	}
	if got := parseDiffMarkerPath("b/b/pkg/x.go", ""); got != "b/pkg/x.go" {
		t.Fatalf("generic parseDiffMarkerPath b-prefixed = %q, want b/pkg/x.go", got)
	}

	netDiff := "diff --git \"a/pkg/old name.go\" \"b/pkg/new name.go\"\n" +
		"similarity index 90%\n" +
		"rename from pkg/old name.go\n" +
		"rename to pkg/new name.go\n" +
		"--- \"a/pkg/old name.go\"\n" +
		"+++ \"b/pkg/new name.go\"\n" +
		"@@ -1,1 +1,1 @@\n-old\n+new\n"
	idx := parseLeadDiffIndex(netDiff)
	info, ok := idx.lookup("pkg/new name.go")
	if !ok || info.path != "pkg/new name.go" || info.oldPath != "pkg/old name.go" || info.status != "R" {
		t.Fatalf("quoted rename diff index = %+v ok=%t", info, ok)
	}
}

func TestLeadPrepassRenameCitationConvertsOldCoordinates(t *testing.T) {
	oldTree := fstest.MapFS{
		"pkg/old.go": leadTestFile("package pkg\n\nfunc Old() int {\n\tvalue := 1\n\treturn value\n}\n"),
	}
	newTree := fstest.MapFS{
		"pkg/new.go": leadTestFile("package pkg\n\n// new comment\n// new comment 2\nfunc Old() int {\n\tvalue := 2\n\treturn value\n}\n"),
	}
	netDiff := "diff --git a/pkg/old.go b/pkg/new.go\n" +
		"similarity index 70%\n" +
		"rename from pkg/old.go\n" +
		"rename to pkg/new.go\n" +
		"--- a/pkg/old.go\n" +
		"+++ b/pkg/new.go\n" +
		"@@ -1,6 +1,8 @@\n" +
		" package pkg\n" +
		" \n" +
		"+// new comment\n" +
		"+// new comment 2\n" +
		" func Old() int {\n" +
		"-\tvalue := 1\n" +
		"+\tvalue := 2\n" +
		" \treturn value\n" +
		" }\n"
	report := "## Findings\n" +
		"- [blocking] pkg/old.go:4 | Old returns stale value | Evidence: rename kept stale value computation | Rule: - | Boundary: pkg\n"
	res := RunLeadPrepass([]LensReport{{LensID: "correctness", Source: protocol.LensResolvedVendored, Report: report}}, &LeadPrepassOptions{
		TreeFS: newTree, OldTreeFS: oldTree, NetDiff: netDiff,
	})
	if len(res.Candidates) != 1 {
		t.Fatalf("candidates = %+v, want 1", res.Candidates)
	}
	cand := res.Candidates[0]
	if cand.File != "pkg/new.go" || cand.StartLine != 6 || cand.EndLine != 6 || cand.CitationUnverified {
		t.Fatalf("rename old-path citation = %+v, want pkg/new.go:6 verified", cand)
	}
	if cand.Symbol != "Old" {
		t.Fatalf("rename symbol = %q, want Old", cand.Symbol)
	}
	if len(res.Clusters) != 1 {
		t.Fatalf("clusters = %+v, want 1", res.Clusters)
	}
	snippet := res.Clusters[0].CodeSnippetR0
	if !strings.Contains(snippet, "+ \tvalue := 2") || !strings.Contains(snippet, "func Old() int {") {
		t.Fatalf("rename R0 snippet not derived from new-tree coordinates:\n%s", snippet)
	}
	if strings.Contains(snippet, "// new comment") {
		t.Fatalf("rename R0 snippet appears anchored at old line numbers outside the enclosing function:\n%s", snippet)
	}
}

func TestLeadRound1ForcedEmptyBatchFallsBackToLensReports(t *testing.T) {
	reports := []LensReport{{
		LensID: "correctness", Source: protocol.LensResolvedVendored,
		Report: "## Findings\n- [blocking] pkg/a/a.go:4 | REPORT_FALLBACK_MARKER\n",
	}}
	withReports := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef: "main", NetDiff: "diff --git a/pkg/a/a.go b/pkg/a/a.go\n", Reports: reports,
		Clusters: nil, BatchIndex: 1, BatchTotal: 1,
	})
	if !strings.Contains(withReports, "<lens_report ") || !strings.Contains(withReports, "REPORT_FALLBACK_MARKER") {
		t.Fatalf("forced empty batch with reports must render lens_reports fallback:\n%s", withReports)
	}
	if strings.Contains(withReports, `<candidate_clusters batch="1"`) {
		t.Fatalf("forced empty batch with reports must not emit empty candidate_clusters:\n%s", withReports)
	}
	withoutReports := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef: "main", NetDiff: "diff --git a/pkg/a/a.go b/pkg/a/a.go\n", Clusters: nil, BatchIndex: 1, BatchTotal: 1,
	})
	if !strings.Contains(withoutReports, `<candidate_clusters batch="1" total="1"></candidate_clusters>`) {
		t.Fatalf("explicit empty batch without reports must still render empty candidate_clusters:\n%s", withoutReports)
	}
	if strings.Contains(withoutReports, "<lens_reports") {
		t.Fatalf("empty batch without reports must not render lens_reports:\n%s", withoutReports)
	}
}
