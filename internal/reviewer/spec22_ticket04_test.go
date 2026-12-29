package reviewer

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
)

func TestSpec22Round1SharedEvidenceDedupeSnapshotV2AndBatchCap(t *testing.T) {
	src := fstest.MapFS{
		"pkg/a/a.go": leadTestFile("package a\n\nfunc Alpha() int {\n\t// R0_DEDUPE_MARKER\n\treturn 1\n}\n"),
		"pkg/b/b.go": leadTestFile("package a\n\nfunc Alpha() int {\n\t// R0_DEDUPE_MARKER\n\treturn 1\n}\n"),
	}
	netDiff := "diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n@@ -5,1 +5,1 @@\n-\treturn 1\n+\treturn 2\n" +
		"diff --git a/pkg/b/b.go b/pkg/b/b.go\n--- a/pkg/b/b.go\n+++ b/pkg/b/b.go\n@@ -5,1 +5,1 @@\n-\treturn 1\n+\treturn 2\n"
	reports := []LensReport{{
		LensID: "correctness", Source: protocol.LensResolvedVendored,
		Report: "## Findings\n" +
			"- [blocking] pkg/a/a.go:5 | Alpha wrong value | Evidence: changed return value | Rule: - | Boundary: -\n" +
			"- [blocking] pkg/b/b.go:5 | Alpha wrong value | Evidence: changed return value | Rule: - | Boundary: -\n",
	}}
	res := RunLeadPrepass(reports, &LeadPrepassOptions{TreeFS: src, NetDiff: netDiff})
	if len(res.Clusters) != 2 {
		t.Fatalf("clusters = %d, want 2", len(res.Clusters))
	}
	rendered := RenderLeadCandidateClusters(res.Clusters, 1, 1)
	if got := strings.Count(rendered, "R0_DEDUPE_MARKER"); got != 2 {
		t.Fatalf("cross-file identical R0 bodies must stay distinct (one per file), count=%d:\n%s", got, rendered)
	}
	if got := strings.Count(rendered, "<r0_slice "); got != 2 {
		t.Fatalf("shared R0 table entries = %d, want 2 (cross-file bodies must not alias):\n%s", got, rendered)
	}
	sharedIdx := strings.Index(rendered, "<shared_evidence>")
	clustersIdx := strings.Index(rendered, "<candidate_clusters ")
	if sharedIdx < 0 || clustersIdx < 0 || sharedIdx > clustersIdx {
		t.Fatalf("shared_evidence must be a top-level sibling before candidate_clusters:\n%s", rendered)
	}
	for _, wantRef := range []string{
		`id="r0_1" path="pkg/a/a.go" lines="3-6"`,
		`id="r0_2" path="pkg/b/b.go" lines="3-6"`,
		`r0_refs="r0_1@pkg/a/a.go:3-6"`,
		`r0_refs="r0_2@pkg/b/b.go:3-6"`,
	} {
		if !strings.Contains(rendered, wantRef) {
			t.Errorf("cross-file shared R0 missing foreign key identity %q:\n%s", wantRef, rendered)
		}
	}
	if eff := diffpack.EffectivePromptBytes(rendered); eff > leadBatchMaxEffectiveBytes {
		t.Fatalf("rendered candidate batch eff=%d > 64 KiB", eff)
	}

	snapshot := res.Snapshot()
	if snapshot.SnapshotVersion != leadCandidateSnapshotVersion || len(snapshot.SharedR0) != 2 {
		t.Fatalf("snapshot version=%d shared_r0=%d, want 2/2", snapshot.SnapshotVersion, len(snapshot.SharedR0))
	}
	if len(snapshot.Clusters) != 2 || len(snapshot.Clusters[0].R0Refs) != 1 || len(snapshot.Clusters[1].R0Refs) != 1 {
		t.Fatalf("snapshot clusters missing r0_refs: %+v", snapshot.Clusters)
	}
	if snapshot.Clusters[0].R0Refs[0] == snapshot.Clusters[1].R0Refs[0] {
		t.Fatalf("cross-file clusters must not share one R0 foreign key: %+v", snapshot.Clusters)
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if strings.Contains(string(raw), `"code_snippet_r0"`) {
		t.Fatalf("snapshot_version 2 must not embed per-cluster code_snippet_r0:\n%s", raw)
	}
	if got := strings.Count(string(raw), "R0_DEDUPE_MARKER"); got != 2 {
		t.Fatalf("v2 snapshot R0 marker count=%d, want 2", got)
	}

	// Identical identity (body + path + start/end) still dedupes.
	samePathCatalog := newLeadSharedR0Catalog()
	sameRef1 := samePathCatalog.add("body one", "pkg/a/a.go", 3, 8, "full", false)
	sameRef2 := samePathCatalog.add("body one", "pkg/a/a.go", 3, 8, "full", false)
	if sameRef1 == "" || sameRef1 != sameRef2 || len(samePathCatalog.entries) != 1 {
		t.Fatalf("identical R0 identity must share one entry: ref1=%q ref2=%q entries=%d", sameRef1, sameRef2, len(samePathCatalog.entries))
	}

	// Overlapping non-containing ranges must not alias one shared entry.
	catalog := newLeadSharedR0Catalog()
	ref1 := catalog.add("body one", "pkg/a/a.go", 3, 8, "full", false)
	ref2 := catalog.add("body two", "pkg/a/a.go", 5, 10, "full", false)
	if ref1 == "" || ref2 == "" || ref1 == ref2 || len(catalog.entries) != 2 {
		t.Fatalf("overlapping non-containing R0 ranges must remain distinct: ref1=%q ref2=%q entries=%d", ref1, ref2, len(catalog.entries))
	}

	// Large duplicate snapshots remain well under the 512 KiB replay capture cap.
	bigBody := strings.Repeat("shared r0 snippet line xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n", 250)
	large := &LeadPrepassResult{Round: 1}
	for i := range 80 {
		large.Clusters = append(large.Clusters, CandidateCluster{
			ClusterID:      fmt.Sprintf("cluster-%03d", i+1),
			PrimaryPackage: "pkg/a",
			Candidates:     []RawCandidate{{CandidateID: "c", LensID: "correctness", File: "pkg/a/a.go", StartLine: 4, EndLine: 4}},
			CodeSnippetR0:  bigBody,
			R0Path:         "pkg/a/a.go",
			R0StartLine:    1,
			R0EndLine:      250,
		})
	}
	largeRaw, err := json.Marshal(large.Snapshot())
	if err != nil {
		t.Fatalf("marshal large snapshot: %v", err)
	}
	if len(largeRaw) > 512*1024 {
		t.Fatalf("deduplicated candidate-clusters snapshot = %d bytes > 512 KiB", len(largeRaw))
	}

	// Round 1 packing enforces both <=15 decision items and <=64 KiB eff.
	clusters := make([]CandidateCluster, 0, 20)
	for i := range 20 {
		clusters = append(clusters, CandidateCluster{
			ClusterID:      fmt.Sprintf("cluster-%03d", i+1),
			PrimaryPackage: "pkg/a",
			Candidates: []RawCandidate{{
				CandidateID: fmt.Sprintf("candidate-%03d", i+1),
				LensID:      "correctness",
				File:        "pkg/a/a.go",
				StartLine:   4,
				EndLine:     4,
				Claim:       fmt.Sprintf("claim %d", i),
				Evidence:    fmt.Sprintf("evidence %d", i),
			}},
		})
	}
	batches := packLeadCandidateBatches(clusters)
	if len(batches) < 2 {
		t.Fatalf("20 clusters must split across batches, got %d", len(batches))
	}
	seen := make(map[string]int)
	for i := range batches {
		batch := &batches[i]
		if batch.DecisionItems > leadBatchMaxDecisionItems {
			t.Errorf("batch %s decision items=%d > 15", batch.BatchID, batch.DecisionItems)
		}
		if batch.EffectiveBytes > leadBatchMaxEffectiveBytes {
			t.Errorf("batch %s effective bytes=%d > 64 KiB", batch.BatchID, batch.EffectiveBytes)
		}
		for _, id := range batch.ClusterIDs {
			seen[id]++
		}
	}
	for i := range clusters {
		if seen[clusters[i].ClusterID] != 1 {
			t.Errorf("cluster %s split/missing: occurrences=%d", clusters[i].ClusterID, seen[clusters[i].ClusterID])
		}
	}
}

func TestSpec22ThreeLayerOwnershipChainExactMatching(t *testing.T) {
	makeSlice := func(path, oldPath, hunk string) *diffpack.FileSlice {
		return &diffpack.FileSlice{Path: path, OldPath: oldPath, Status: "M", RawPatch: "diff --git a/" + path + " b/" + path + "\n--- a/" + path + "\n+++ b/" + path + "\n" + hunk}
	}
	finding := &protocol.Finding{ID: "F-001", File: "pkg/a/a.go", Title: "AlphaBug returns wrong value", Evidence: "pkg/a/a.go:4"}

	t.Run("layer 1 exact file and old path", func(t *testing.T) {
		slice := makeSlice("pkg/a/a.go", "pkg/a/a.go", "@@ -20,1 +20,1 @@\n-x := 1\n+y := 2\n")
		if !sliceMatchesFinding(slice, finding, "pkg/a/a.go") {
			t.Fatal("exact path hunk must match even away from anchor line")
		}
		renamed := makeSlice("pkg/new.go", "pkg/old.go", "@@ -1,1 +1,1 @@\n-x\n+y\n")
		oldFinding := &protocol.Finding{ID: "F-002", File: "pkg/old.go", Title: "other", Evidence: "pkg/old.go:1"}
		if !sliceMatchesFinding(renamed, oldFinding, "pkg/old.go") {
			t.Fatal("OldPath exact match must include renamed target file")
		}
	})

	t.Run("layer 2 exact cohesive stem paired test only", func(t *testing.T) {
		paired := makeSlice("pkg/a/a_test.go", "", "@@ -1,1 +1,1 @@\n-old\n+new\n")
		if !testRelatedToFile("pkg/a/a_test.go", "pkg/a/a.go") || !sliceMatchesFinding(paired, finding, "pkg/a/a.go") {
			t.Fatal("exact same-dir CohesiveStem paired test must match")
		}
		for _, unrelated := range []string{"pkg/a/helper_test.go", "pkg/b/a_test.go", "pkg/a/b_test.go"} {
			if testRelatedToFile(unrelated, "pkg/a/a.go") {
				t.Errorf("unrelated test %q must not pair with pkg/a/a.go", unrelated)
			}
			slice := makeSlice(unrelated, "", "@@ -1,1 +1,1 @@\n-old\n+new\n")
			if sliceMatchesFinding(slice, finding, "pkg/a/a.go") {
				t.Errorf("unrelated test %q must not be broadcast into finding", unrelated)
			}
		}
	})

	t.Run("layer 3 exact changed symbol for Go and non-Go", func(t *testing.T) {
		goCaller := makeSlice("pkg/caller/caller.go", "", "@@ -3,1 +3,1 @@\n-old caller\n+_ = AlphaBug()\n")
		if !sliceMatchesFinding(goCaller, finding, "pkg/a/a.go") {
			t.Fatal("Go hunk modifying exact finding symbol identifier must match")
		}
		contextOnly := makeSlice("pkg/caller/caller.go", "", "@@ -3,3 +3,3 @@\n func Caller() {\n \t_ = AlphaBug()\n-\treturn 1\n+\treturn 2\n }\n")
		if sliceMatchesFinding(contextOnly, finding, "pkg/a/a.go") {
			t.Fatal("context-line mention alone must not count as modifying the symbol")
		}
		unrelated := makeSlice("pkg/caller/other.go", "", "@@ -3,1 +3,1 @@\n-old\n+OtherFunction()\n")
		if sliceMatchesFinding(unrelated, finding, "pkg/a/a.go") {
			t.Fatal("unrelated symbol hunk must not match")
		}
		pyFinding := &protocol.Finding{ID: "F-003", File: "pkg/x/y.py", Title: "process_data drops rows", Evidence: "pkg/x/y.py:4"}
		pyPositive := makeSlice("pkg/x/helper.py", "", "@@ -4,1 +4,1 @@\n-return rows\n+    process_data(items)\n")
		if !sliceMatchesFinding(pyPositive, pyFinding, "pkg/x/y.py") {
			t.Fatal("non-Go hunk modifying snake_case finding symbol must match")
		}
		pyNegative := makeSlice("pkg/x/helper.py", "", "@@ -4,1 +4,1 @@\n-return rows\n+    other_fn(items)\n")
		if sliceMatchesFinding(pyNegative, pyFinding, "pkg/x/y.py") {
			t.Fatal("non-Go hunk modifying unrelated symbol must not match")
		}
		jsFinding := &protocol.Finding{ID: "F-004", File: "web/app.ts", Title: "handleClick drops event", Evidence: "web/app.ts:2"}
		jsPositive := makeSlice("web/util.ts", "", "@@ -2,1 +2,1 @@\n-return;\n+handleClick(e);\n")
		if !sliceMatchesFinding(jsPositive, jsFinding, "web/app.ts") {
			t.Fatal("non-Go camelCase finding symbol must match")
		}
	})

	t.Run("legacy helper entrypoints share strict three-layer semantics", func(t *testing.T) {
		positive := makeSlice("pkg/caller/caller.go", "", "@@ -3,1 +3,1 @@\n-old\n+_ = AlphaBug()\n")
		if got := matchingSliceIndices([]diffpack.FileSlice{*positive}, finding); len(got) != 1 {
			t.Fatalf("matchingSliceIndices = %v, want [0]", got)
		}
		if !sliceReferencesFinding(positive, finding, "pkg/a/a.go") {
			t.Fatal("sliceReferencesFinding must use exact changed-symbol layer")
		}
		if len(titleIdentifiers(finding.Title)) == 0 {
			t.Fatal("titleIdentifiers must extract AlphaBug")
		}
		report := "<cr_empirical_test_run>\n[layer=go-test] $ go test ./pkg/a\n</cr_empirical_test_run>"
		if got := selectEmpiricalRelevant(report, finding, nil); !strings.Contains(got, "pkg/a") {
			t.Fatalf("selectEmpiricalRelevant lost matching layer: %q", got)
		}
	})

	t.Run("directory substring and string literals are not ownership", func(t *testing.T) {
		generic := &protocol.Finding{ID: "F-005", File: "pkg/a/a.go", Title: "Generic correctness bug", Evidence: "pkg/a/a.go:4"}
		cases := []string{
			"diff --git a/pkg/a/helper.go b/pkg/a/helper.go\n--- a/pkg/a/helper.go\n+++ b/pkg/a/helper.go\n@@ -1,1 +1,1 @@\n-old\n+// pkg/a/a.go\n",
			"diff --git a/pkg/a/helper.go b/pkg/a/helper.go\n--- a/pkg/a/helper.go\n+++ b/pkg/a/helper.go\n@@ -1,1 +1,1 @@\n-old\n+path := \"pkg/a/a.go\"\n",
			"diff --git a/pkg/a/other_test.go b/pkg/a/other_test.go\n--- a/pkg/a/other_test.go\n+++ b/pkg/a/other_test.go\n@@ -1,1 +1,1 @@\n-old\n+func TestOther() {}\n",
		}
		for _, raw := range cases {
			slices := diffpack.SplitUnifiedDiff(raw, nil)
			if len(slices) != 1 {
				t.Fatalf("unexpected split count for %q", raw)
			}
			if sliceMatchesFinding(&slices[0], generic, "pkg/a/a.go") {
				t.Errorf("directory substring/comment/string/unrelated test must not be broadcast:\n%s", raw)
			}
		}
	})
}

func markerFindings(n int, pkg string, hunkLines int) (findings []protocol.Finding, diffText string) {
	findings = make([]protocol.Finding, 0, n)
	var diff strings.Builder
	for i := range n {
		path := fmt.Sprintf("%s/f%02d.go", pkg, i)
		findings = append(findings, protocol.Finding{
			ID: fmt.Sprintf("F-%03d", i+1), Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen,
			File: path, StartLine: 5, EndLine: 5, Title: fmt.Sprintf("Func%02d bug", i), Summary: "summary",
			Evidence: path + ":5", VerificationLevel: protocol.VerificationLevelNewRegressionTest,
		})
		_, _ = fmt.Fprintf(&diff, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -4,1 +4,%d @@\n", path, path, path, path, hunkLines)
		_, _ = fmt.Fprintf(&diff, "+// FIX_HUNK_%03d_MARKER_DEADBEEF\n", i+1)
		for j := 1; j < hunkLines; j++ {
			_, _ = fmt.Fprintf(&diff, "+// fix padding %02d line %04d %s\n", i, j, strings.Repeat("p", 40))
		}
	}
	return findings, diff.String()
}

func TestSpec22Round2MultiBatchOneXEmitSplitPreserveAndGiantOverflow(t *testing.T) {
	t.Run("25 findings + 150 KiB delta + 38 KiB empirical split disjointly with 1x evidence", func(t *testing.T) {
		findings, diff := markerFindings(25, "pkg/a", 2)
		var unowned strings.Builder
		unowned.WriteString("diff --git a/pkg/a/extra.go b/pkg/a/extra.go\n--- a/pkg/a/extra.go\n+++ b/pkg/a/extra.go\n@@ -1,0 +1,1500 @@\n")
		for i := range 1500 {
			_, _ = fmt.Fprintf(&unowned, "+// UNOWNED_EXTRA_MARKER %04d %s\n", i, strings.Repeat("x", 78))
		}
		var empBuilder strings.Builder
		empBuilder.WriteString("<cr_empirical_test_run status=\"passed\">\n[layer=go-test] $ go test ./pkg/a\n")
		for i := range 400 {
			_, _ = fmt.Fprintf(&empBuilder, "pkg/a/f00.go EMPIRICAL_SHARED_MARKER %03d %s\n", i, strings.Repeat("y", 60))
		}
		empBuilder.WriteString("</cr_empirical_test_run>\n")
		emp := empBuilder.String()
		req := &protocol.ReplyRoundRequest{SessionID: "s", Round: 2, BaseRef: "main", DeltaDiff: diff + unowned.String(), Findings: findings, EmpiricalTestReport: emp}
		plans := PlanLeadRound2Batches(req, nil, nil)
		if len(plans) < 2 {
			t.Fatalf("expected multiple batches, got %d", len(plans))
		}
		seen := make(map[string]int)
		unownedPlans := 0
		for i := range plans {
			plan := &plans[i]
			if len(plan.FindingIDs) > leadBatchMaxDecisionItems {
				t.Errorf("plan %d decision items=%d > 15", i, len(plan.FindingIDs))
			}
			promptEff := diffpack.EffectivePromptBytes(plan.Prompt)
			if promptEff > leadBatchMaxPromptBytesForTest() {
				t.Errorf("plan %d prompt eff=%d > 64 KiB", i, promptEff)
			}
			for _, id := range plan.FindingIDs {
				seen[id]++
			}
			if strings.Contains(plan.Prompt, "UNOWNED_EXTRA_MARKER") {
				unownedPlans++
				if strings.Count(plan.Prompt, "UNOWNED_EXTRA_MARKER 0000") != 1 {
					t.Errorf("unowned marker count in plan %d = %d, want 1", i, strings.Count(plan.Prompt, "UNOWNED_EXTRA_MARKER 0000"))
				}
			}
			if len(plan.FindingIDs) > 0 {
				if strings.Count(plan.Prompt, "EMPIRICAL_SHARED_MARKER 000") != 1 {
					t.Errorf("plan %d empirical marker count=%d, want 1", i, strings.Count(plan.Prompt, "EMPIRICAL_SHARED_MARKER 000"))
				}
				ledgerIdx := strings.Index(plan.Prompt, "<findings_ledger>")
				sharedIdx := strings.Index(plan.Prompt, "<shared_evidence>")
				packetsIdx := strings.Index(plan.Prompt, "<verification_packets>")
				if ledgerIdx < 0 || sharedIdx < 0 || packetsIdx < 0 || ledgerIdx >= sharedIdx || sharedIdx >= packetsIdx {
					t.Errorf("plan %d top-level sibling order broken: ledger=%d shared=%d packets=%d", i, ledgerIdx, sharedIdx, packetsIdx)
				}
				for _, id := range plan.FindingIDs {
					marker := strings.Replace(id, "F-", "FIX_HUNK_", 1) + "_MARKER_DEADBEEF"
					if got := strings.Count(plan.Prompt, marker); got != 1 {
						t.Errorf("plan %d marker %q count=%d, want 1", i, marker, got)
					}
				}
			}
		}
		for i := range findings {
			if seen[findings[i].ID] != 1 {
				t.Errorf("finding %s occurrence=%d, want exactly 1 batch", findings[i].ID, seen[findings[i].ID])
			}
		}
		if unownedPlans != 1 {
			t.Fatalf("unowned dialect must be reviewed exactly once, got %d plans", unownedPlans)
		}
		if !plans[len(plans)-1].IsDeltaSweep {
			t.Fatalf("tail batch must be dedicated delta_sweep when tail lacks capacity: %+v", plans[len(plans)-1].BatchID)
		}
	})

	t.Run("35 findings split preserves 100 percent target fix hunks without truncation", func(t *testing.T) {
		findings, diff := markerFindings(35, "pkg/b", 250)
		req := &protocol.ReplyRoundRequest{SessionID: "s", Round: 2, BaseRef: "main", DeltaDiff: diff, Findings: findings}
		plans := PlanLeadRound2Batches(req, nil, nil)
		if len(plans) < 2 {
			t.Fatalf("35 findings must split, got %d batches", len(plans))
		}
		allMarkers := make(map[string]int)
		for i := range plans {
			plan := &plans[i]
			if len(plan.FindingIDs) > leadBatchMaxDecisionItems {
				t.Errorf("plan %d items=%d > 15", i, len(plan.FindingIDs))
			}
			if plan.Truncated || strings.Contains(plan.Prompt, "<delta_pointer") {
				t.Errorf("plan %d dropped/truncated fix hunks", i)
			}
			if diffpack.EffectivePromptBytes(plan.Prompt) > leadBatchMaxPromptBytesForTest() {
				t.Errorf("plan %d prompt eff=%d > 64 KiB", i, diffpack.EffectivePromptBytes(plan.Prompt))
			}
			for _, id := range plan.FindingIDs {
				marker := strings.Replace(id, "F-", "FIX_HUNK_", 1) + "_MARKER_DEADBEEF"
				if got := strings.Count(plan.Prompt, marker); got != 1 {
					t.Errorf("plan %d marker %q count=%d, want 1", i, marker, got)
				}
				allMarkers[marker]++
			}
		}
		for i := range findings {
			marker := fmt.Sprintf("FIX_HUNK_%03d_MARKER_DEADBEEF", i+1)
			if allMarkers[marker] != 1 {
				t.Errorf("target fix marker %q occurrences=%d, want exactly 1 across batches", marker, allMarkers[marker])
			}
		}
	})

	t.Run("single giant finding gets exclusive overflow batch with anchor excerpt and pointers", func(t *testing.T) {
		var diff strings.Builder
		giantPath := "pkg/g/giant.go"
		diff.WriteString("diff --git a/pkg/g/giant.go b/pkg/g/giant.go\n--- a/pkg/g/giant.go\n+++ b/pkg/g/giant.go\n@@ -1,1 +1,4000 @@\n")
		for i := range 4000 {
			marker := ""
			switch i {
			case 100:
				marker = " GIANT_ANCHOR_MARKER"
			case 3999:
				marker = " GIANT_FAR_MARKER"
			}
			_, _ = fmt.Fprintf(&diff, "+// GIANT_LINE_%05d%s %s\n", i, marker, strings.Repeat("q", 60))
		}
		smallFindings, smallDiff := markerFindings(1, "pkg/small", 2)
		giant := protocol.Finding{ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, File: giantPath, StartLine: 100, EndLine: 100, Title: "GiantBug bug", Summary: "s", Evidence: giantPath + ":100", VerificationLevel: protocol.VerificationLevelNewRegressionTest}
		smallFindings[0].ID = "F-002"
		req := &protocol.ReplyRoundRequest{SessionID: "s", Round: 2, BaseRef: "main", DeltaDiff: diff.String() + smallDiff, Findings: []protocol.Finding{giant, smallFindings[0]}}
		plans := PlanLeadRound2Batches(req, nil, nil)
		if len(plans) != 2 {
			t.Fatalf("giant + small must produce 2 batches, got %d", len(plans))
		}
		var overflow, normal *LeadRound2PromptPlan
		for i := range plans {
			if plans[i].Overflow {
				overflow = &plans[i]
			} else {
				normal = &plans[i]
			}
		}
		if overflow == nil || normal == nil {
			t.Fatalf("missing overflow/normal batch: %+v", plans)
		}
		if len(overflow.FindingIDs) != 1 || !overflow.EnableTools || !overflow.Truncated || overflow.MaxTurns != leadOverflowMaxTurns {
			t.Fatalf("overflow batch mismatch: %+v", overflow)
		}
		if diffpack.EffectivePromptBytes(overflow.Prompt) > leadBatchMaxPromptBytesForTest() {
			t.Fatalf("overflow prompt eff=%d > 64 KiB", diffpack.EffectivePromptBytes(overflow.Prompt))
		}
		if !strings.Contains(overflow.Prompt, "GIANT_ANCHOR_MARKER") || strings.Contains(overflow.Prompt, "GIANT_FAR_MARKER") {
			t.Fatalf("overflow must inline anchor neighborhood and omit far range:\n%s", overflow.Prompt)
		}
		for _, want := range []string{"<delta_pointer", "unexpanded", "lines=", "bytes=", "MaxTurns=4", "DisableTools=false"} {
			if !strings.Contains(overflow.Prompt, want) {
				t.Errorf("overflow prompt missing %q", want)
			}
		}
		if got := strings.Count(overflow.Prompt, "GIANT_ANCHOR_MARKER"); got != 1 {
			t.Errorf("overflow anchor marker count=%d, want 1", got)
		}
		if normal.EnableTools || normal.MaxTurns != 0 || normal.Truncated {
			t.Fatalf("non-overflow batch must stay zero-tool: %+v", normal)
		}
		if strings.Contains(normal.Prompt, "<delta_pointer") {
			t.Fatalf("non-overflow batch must not receive overflow pointers")
		}
	})
}

func leadBatchMaxPromptBytesForTest() int {
	return leadBatchMaxEffectiveBytes
}

func TestSpec22PromptTelemetryBlockIsolation(t *testing.T) {
	ledger := "<findings_ledger>\n[{\"id\":\"F-001\",\"marker\":\"LEDGER_ONLY_MARKER\"}]\n</findings_ledger>"
	shared := "<shared_evidence>\n<delta_slice id=\"d_1\" path=\"pkg/a.go\" lines=\"1-2\">\nSHARED_ONLY_MARKER\n</delta_slice>\n</shared_evidence>"
	packets := "<verification_packets>\n<verification_packet finding_id=\"F-001\">\nPACKET_ONLY_MARKER\n</verification_packet>\n</verification_packets>"
	prompt := "prefix\n" + ledger + "\n" + shared + "\n" + packets + "\nsuffix"
	var payload telemetry.RunnerInvocationPayload
	applyPromptTelemetry(&payload, prompt)
	if payload.PromptLedgerBytes == nil || *payload.PromptLedgerBytes != len(ledger) {
		t.Fatalf("prompt_ledger_bytes = %v, want exact ledger bytes %d", payload.PromptLedgerBytes, len(ledger))
	}
	if payload.PromptSharedEvidenceBytes == nil || *payload.PromptSharedEvidenceBytes != len(shared) {
		t.Fatalf("prompt_shared_evidence_bytes = %v, want %d", payload.PromptSharedEvidenceBytes, len(shared))
	}
	if payload.PromptVerificationPacketsBytes == nil || *payload.PromptVerificationPacketsBytes != len(packets) {
		t.Fatalf("prompt_verification_packets_bytes = %v, want %d", payload.PromptVerificationPacketsBytes, len(packets))
	}
	if *payload.PromptLedgerBytes >= len(prompt) || *payload.PromptLedgerBytes == len(shared)+len(packets)+len(ledger) {
		t.Fatalf("prompt_ledger_bytes polluted: ledger=%d prompt=%d", *payload.PromptLedgerBytes, len(prompt))
	}

	round2 := PlanLeadRound2Prompt(round2TestRequest(), nil, nil)
	if round2.Prompt == "" {
		t.Fatal("round2 prompt missing")
	}
	var r2 telemetry.RunnerInvocationPayload
	applyPromptTelemetry(&r2, round2.Prompt)
	if r2.PromptLedgerBytes == nil || r2.PromptSharedEvidenceBytes == nil || r2.PromptVerificationPacketsBytes == nil {
		t.Fatalf("round2 telemetry blocks missing: ledger=%v shared=%v packets=%v", r2.PromptLedgerBytes, r2.PromptSharedEvidenceBytes, r2.PromptVerificationPacketsBytes)
	}
	if *r2.PromptLedgerBytes >= len(round2.Prompt) || *r2.PromptSharedEvidenceBytes >= len(round2.Prompt) || *r2.PromptVerificationPacketsBytes >= len(round2.Prompt) {
		t.Fatalf("round2 prompt block measurement not isolated: ledger=%d shared=%d packets=%d prompt=%d",
			*r2.PromptLedgerBytes, *r2.PromptSharedEvidenceBytes, *r2.PromptVerificationPacketsBytes, len(round2.Prompt))
	}
}

func TestSpec22Round2MultiBatchMergeOrderSpecRerunOnceAndSweepSplit(t *testing.T) {
	if leadPureLightClusterDowngradeEnabled {
		t.Fatal("leadPureLightClusterDowngradeEnabled must remain false for ticket 04")
	}
	req := &protocol.ReplyRoundRequest{Findings: []protocol.Finding{
		{ID: "F-001", Severity: protocol.SeverityBlocking},
		{ID: "F-002", Severity: protocol.SeverityBlocking},
		{ID: "F-003", Severity: protocol.SeverityBlocking},
	}}
	outcomes := []leadRound2ChunkOutcome{
		{output: protocol.LeadRound2Output{
			FindingUpdates: []protocol.LeadFindingUpdate{{FindingID: "F-003", NextStatus: protocol.FindingStatusFixed}, {FindingID: "F-001", NextStatus: protocol.FindingStatusFixed}},
			DeltaNewFindings: []protocol.LeadDeltaFinding{
				{Severity: protocol.SeverityAdvisory, File: "pkg/a.go", StartLine: 1, EndLine: 2, Title: "  Duplicate   title  "},
				{Severity: protocol.SeverityAdvisory, File: "pkg/a.go", StartLine: 1, EndLine: 2, Title: "Unique B"},
			},
			SuppressedByPrecedent: []protocol.SuppressedFinding{{PrecedentID: "ex-1", Lens: "security", File: "pkg/a.go"}},
		}},
		{output: protocol.LeadRound2Output{
			FindingUpdates: []protocol.LeadFindingUpdate{{FindingID: "F-002", NextStatus: protocol.FindingStatusFixed}, {FindingID: "F-001", NextStatus: protocol.FindingStatusPartial}},
			DeltaNewFindings: []protocol.LeadDeltaFinding{
				{Severity: protocol.SeverityAdvisory, File: "./pkg/a.go", StartLine: 1, EndLine: 2, Title: "Duplicate title"},
				{Severity: protocol.SeverityAdvisory, File: "pkg/a.go", StartLine: 1, EndLine: 2, Title: "Unique B"},
				{Severity: protocol.SeverityAdvisory, File: "pkg/a.go", StartLine: 3, EndLine: 3, Title: "Unique C"},
			},
			SuppressedByPrecedent: []protocol.SuppressedFinding{{PrecedentID: "ex-1", Lens: "security", File: "pkg/a.go"}},
		}},
	}
	merged, _ := mergeLeadRound2BatchOutputs(req, outcomes)
	if len(merged.FindingUpdates) != 3 || merged.FindingUpdates[0].FindingID != "F-001" ||
		merged.FindingUpdates[1].FindingID != "F-002" || merged.FindingUpdates[2].FindingID != "F-003" {
		t.Fatalf("finding_updates merge order = %+v, want original F-001,F-002,F-003 order", merged.FindingUpdates)
	}
	if len(merged.FindingUpdates) == 3 && merged.FindingUpdates[0].NextStatus != protocol.FindingStatusFixed {
		t.Fatalf("duplicate update should keep deterministic first update, got %+v", merged.FindingUpdates[0])
	}
	if len(merged.DeltaNewFindings) != 3 {
		t.Fatalf("cross-batch delta dedupe count=%d, want 3: %+v", len(merged.DeltaNewFindings), merged.DeltaNewFindings)
	}
	if len(merged.SuppressedByPrecedent) != 1 {
		t.Fatalf("duplicate suppressed_by_precedent entries = %d, want 1", len(merged.SuppressedByPrecedent))
	}

	t.Run("spec rerun and unreferenced evidence appear once in tail or delta sweep", func(t *testing.T) {
		findings, diff := markerFindings(16, "pkg/a", 1)
		var unowned strings.Builder
		for _, name := range []string{"extra-one.go", "extra-two.go"} {
			_, _ = fmt.Fprintf(&unowned, "diff --git a/pkg/a/%s b/pkg/a/%s\n--- a/pkg/a/%s\n+++ b/pkg/a/%s\n@@ -1,1 +1,500 @@\n", name, name, name, name)
			for i := range 500 {
				_, _ = fmt.Fprintf(&unowned, "+// UNOWNED_SPLIT_%s_%04d %s\n", name, i, strings.Repeat("u", 45))
			}
		}
		req := &protocol.ReplyRoundRequest{
			SessionID: "s", Round: 2, BaseRef: "main", DeltaDiff: diff + unowned.String(), Findings: findings,
			SpecRerunPaths: []string{"docs/spec.md"}, SpecRerunReport: "SPEC_RERUN_SINGLE_REPORT_MARKER",
		}
		plans := PlanLeadRound2Batches(req, nil, nil)
		reportCount := 0
		extraOne, extraTwo := 0, 0
		for i := range plans {
			plan := &plans[i]
			if diffpack.EffectivePromptBytes(plan.Prompt) > leadBatchMaxPromptBytesForTest() {
				t.Errorf("plan %d eff=%d > 64 KiB", i, diffpack.EffectivePromptBytes(plan.Prompt))
			}
			if strings.Count(plan.Prompt, "SPEC_RERUN_SINGLE_REPORT_MARKER") > 0 {
				reportCount++
			}
			if strings.Contains(plan.Prompt, "UNOWNED_SPLIT_extra-one.go_0000") {
				extraOne++
			}
			if strings.Contains(plan.Prompt, "UNOWNED_SPLIT_extra-two.go_0000") {
				extraTwo++
			}
		}
		if reportCount != 1 || extraOne != 1 || extraTwo != 1 {
			t.Fatalf("spec report/unowned review counts report=%d extraOne=%d extraTwo=%d, want 1 each", reportCount, extraOne, extraTwo)
		}
		sweepBatches := 0
		for i := range plans {
			if plans[i].IsDeltaSweep {
				sweepBatches++
			}
		}
		if sweepBatches < 2 {
			t.Fatalf("two >32KiB unowned files must split into >=2 delta_sweep batches, got %d", sweepBatches)
		}
	})
}

func TestSpec22Round2FinalCheckOneXEmitWithNetDiff(t *testing.T) {
	req := round2TestRequest()
	req.IsFinalCheck = true
	req.NetDiff = req.DeltaDiff
	plan := PlanLeadRound2Prompt(req, nil, nil)
	if !strings.Contains(plan.Prompt, "<net_diff>") {
		t.Fatalf("final check prompt missing net_diff block")
	}
	for _, marker := range []string{"ALPHA_FIX_MARKER", "ALPHA_TEST_HUNK", "ALPHA_REFERENCE_HUNK", "ALPHA_EMPIRICAL_OUTPUT_MARKER", "OTHER_EMPIRICAL_LAYER_MARKER", "UNOWNED_DELTA_MARKER"} {
		if got := strings.Count(plan.Prompt, marker); got != 1 {
			t.Errorf("final check prompt marker %q count=%d, want 1", marker, got)
		}
	}
	if !plan.EnableTools || plan.MaxTurns != 0 {
		t.Fatalf("final check tools policy mismatch: %+v", plan)
	}
}
