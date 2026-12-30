package reviewer

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
)

func ticket05GoFile(totalLines int) string {
	lines := make([]string, 0, totalLines)
	lines = append(lines, "package a", "", "func Run(input string) error {")
	for len(lines) < totalLines-2 {
		lines = append(lines, fmt.Sprintf("\t// pad line %03d", len(lines)+1))
	}
	lines = append(lines, "\treturn nil", "}")
	return strings.Join(lines, "\n") + "\n"
}

func ticket05DiffForFiles(files map[string]int) string {
	var b strings.Builder
	for _, path := range sortedKeys(files) {
		line := files[path]
		_, _ = fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -%d,1 +%d,1 @@\n-old\n+new\n",
			path, path, path, path, line, line)
	}
	return b.String()
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

func TestSpec22Ticket05ProtectedAdvisoryFunnelDeliversCorrectnessAndTwoLens(t *testing.T) {
	src := fstest.MapFS{}
	diffLines := make(map[string]int, 102)
	var noise strings.Builder
	noise.WriteString("## Findings\n")
	for i := 1; i <= 100; i++ {
		filePath := fmt.Sprintf("pkg/noise/n%03d.go", i)
		content := "package noise\n\nfunc Value() int {\n\treturn 1\n}\n"
		src[filePath] = &fstest.MapFile{Data: []byte(content)}
		diffLines[filePath] = 4
		if i <= 2 {
			// Two duplicate normalized stems with different evidence completeness.
			_, _ = fmt.Fprintf(&noise, "- [advisory] %s:4 | Remove redundant branch duplicate | Evidence: duplicate short | Rule: - | Boundary: -\n", filePath)
			continue
		}
		_, _ = fmt.Fprintf(&noise, "- [advisory] %s:4 | Remove redundant branch %03d | Evidence: %s:4 duplicate formatting evidence for %03d | Rule: - | Boundary: -\n",
			filePath, i, filePath, i)
	}
	correctnessPath := "pkg/bug/bug.go"
	twoLensPath := "pkg/two/two.go"
	for _, p := range []string{correctnessPath, twoLensPath} {
		src[p] = &fstest.MapFile{Data: []byte("package bug\n\nfunc Value() *int {\n\tvar p *int\n\treturn p\n}\n")}
		diffLines[p] = 4
	}
	reports := []LensReport{
		{LensID: "simplification", Source: protocol.LensResolvedVendored, Report: noise.String()},
		{LensID: "correctness", Source: protocol.LensResolvedVendored, Report: "## Findings\n" +
			"- [advisory] " + correctnessPath + ":4 | Nil pointer dereference in Value | Evidence: " + correctnessPath + ":4 dereferences nil pointer | Rule: - | Boundary: -\n" +
			"- [advisory] " + twoLensPath + ":4 | Shared two-lens advisory | Evidence: " + twoLensPath + ":4 shared evidence across lenses | Rule: - | Boundary: -\n"},
		{LensID: "standards", Source: protocol.LensResolvedVendored, Report: "## Findings\n" +
			"- [advisory] " + twoLensPath + ":4 | Shared two-lens advisory | Evidence: " + twoLensPath + ":4 shared evidence across lenses | Rule: - | Boundary: -\n"},
	}
	res := RunLeadPrepass(reports, &LeadPrepassOptions{TreeFS: src, NetDiff: ticket05DiffForFiles(diffLines)})
	if res.Funnel.AdvisoryDropped != 80 {
		t.Fatalf("advisory_dropped = %d, want 80 (2 dedup + 78 cap)", res.Funnel.AdvisoryDropped)
	}
	if len(res.Clusters) != 22 {
		t.Fatalf("clusters = %d, want 22 (20 capped noise + 2 protected)", len(res.Clusters))
	}

	byID := make(map[string]*CandidateCluster, len(res.Clusters))
	for i := range res.Clusters {
		byID[res.Clusters[i].ClusterID] = &res.Clusters[i]
	}
	batchCount := make(map[string]int)
	var renderedAll strings.Builder
	for bi := range res.Batches {
		batch := &res.Batches[bi]
		group := make([]CandidateCluster, 0, len(batch.ClusterIDs))
		for _, id := range batch.ClusterIDs {
			batchCount[id]++
			if c, ok := byID[id]; ok {
				group = append(group, *c)
			}
		}
		renderedAll.WriteString(RenderLeadCandidateClusters(group, bi+1, len(res.Batches)))
	}
	for _, id := range byID {
		if batchCount[id.ClusterID] != 1 {
			t.Errorf("cluster %s delivered %d times in batches, want 1", id.ClusterID, batchCount[id.ClusterID])
		}
	}
	for _, marker := range []string{"Nil pointer dereference in Value", "Shared two-lens advisory"} {
		if !strings.Contains(renderedAll.String(), marker) {
			t.Errorf("protected advisory %q was not delivered to Lead batches", marker)
		}
	}
	// Verify the two-lens cluster kept both lenses together.
	foundTwoLens := false
	for i := range res.Clusters {
		c := &res.Clusters[i]
		if c.PrimaryPackage != "pkg/two" {
			continue
		}
		foundTwoLens = true
		if len(c.Candidates) != 2 {
			t.Fatalf("two-lens cluster candidates = %d, want 2: %+v", len(c.Candidates), c.Candidates)
		}
	}
	if !foundTwoLens {
		t.Fatal("missing two-lens protected cluster")
	}
}

func TestSpec22Ticket05MixedAnchorExemptionIsolationAndAtomicGuard(t *testing.T) {
	fileContent := ticket05GoFile(220)
	src := fstest.MapFS{"pkg/a/a.go": &fstest.MapFile{Data: []byte(fileContent)}}
	netDiff := "diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n" +
		"@@ -45,1 +45,1 @@\n-\t// pad line 045\n+\t// pad line 045 changed\n" +
		"@@ -180,1 +180,1 @@\n-\t// pad line 180\n+\t// pad line 180 changed\n"
	exempt := memory.Precedent{
		ID:        "exempt-45",
		Kind:      protocol.PrecedentKindExemption,
		Scope:     []string{"pkg/a/a.go"},
		LineStart: 40,
		LineEnd:   50,
		Body:      "Lines 40-50 are a legacy exempted read path.",
	}
	reports := []LensReport{
		{LensID: "security", Source: protocol.LensResolvedVendored, Report: "## Findings\n" +
			"- [blocking] pkg/a/a.go:45 | Exempt local read | Evidence: pkg/a/a.go:45 opens trusted config | Rule: - | Boundary: -\n"},
		{LensID: "correctness", Source: protocol.LensResolvedVendored, Report: "## Findings\n" +
			"- [blocking] pkg/a/a.go:180 | Real command injection | Evidence: pkg/a/a.go:180 executes untrusted command | Rule: - | Boundary: -\n"},
	}
	res := RunLeadPrepass(reports, &LeadPrepassOptions{TreeFS: src, OldTreeFS: src, NetDiff: netDiff, Precedents: []memory.Precedent{exempt}})
	line45 := findLeadCandidate(t, res.Candidates, "security", "Exempt local read")
	line180 := findLeadCandidate(t, res.Candidates, "correctness", "Real command injection")
	if line45.Symbol == "" || line45.Symbol != line180.Symbol {
		t.Fatalf("expected both candidates to share broad function Symbol, got %q vs %q", line45.Symbol, line180.Symbol)
	}
	if len(line45.MatchedExemptionIDs) != 1 || line45.MatchedExemptionIDs[0] != "exempt-45" {
		t.Fatalf("line45 MatchedExemptionIDs = %v, want [exempt-45]", line45.MatchedExemptionIDs)
	}
	if len(line180.MatchedExemptionIDs) != 0 {
		t.Fatalf("line180 MatchedExemptionIDs = %v, want none", line180.MatchedExemptionIDs)
	}
	if len(res.Clusters) != 2 {
		t.Fatalf("clusters = %d, want 2 (mixed exemptions must not merge by symbol): %+v", len(res.Clusters), res.Clusters)
	}
	for i := range res.Clusters {
		if len(res.Clusters[i].MatchedPrecedents) > 0 {
			prompt := renderLeadCandidateCluster(&res.Clusters[i])
			if !strings.Contains(prompt, `exemptions="exempt-45"`) || !strings.Contains(prompt, "exempt-45") {
				t.Errorf("cluster header must bind matched exemption precedent:\n%s", prompt)
			}
		}
	}

	// Issue-atomic guard: line 45 wholly suppressed, line 180 preserved.
	out := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{
			{File: "pkg/a/a.go", StartLine: 45, EndLine: 45, Lenses: []string{"security"}, Severity: protocol.SeverityBlocking, Title: "Exempt local read"},
			{File: "pkg/a/a.go", StartLine: 180, EndLine: 180, Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, Title: "Real command injection"},
		},
		SuppressedByPrecedent: []protocol.SuppressedFinding{
			{PrecedentID: "exempt-45", Lens: "security", Reason: "legacy exempt", File: "pkg/a/a.go", StartLine: 45, EndLine: 45},
		},
	}
	normalizeRound1Output(&out, []memory.Precedent{exempt})
	if len(out.NewFindings) != 1 || out.NewFindings[0].StartLine != 180 {
		t.Fatalf("line45 should be suppressed and line180 preserved, got %+v", out.NewFindings)
	}

	// Ultra-wide span covering exempt + remote non-exempt lines must be rejected.
	wide := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{
			{File: "pkg/a/a.go", StartLine: 45, EndLine: 180, Lenses: []string{"security"}, Severity: protocol.SeverityBlocking, Title: "Too wide"},
		},
		SuppressedByPrecedent: []protocol.SuppressedFinding{
			{PrecedentID: "exempt-45", Lens: "security", Reason: "legacy exempt", File: "pkg/a/a.go", StartLine: 45, EndLine: 180},
		},
	}
	normalizeRound1Output(&wide, []memory.Precedent{exempt})
	if len(wide.NewFindings) != 1 {
		t.Fatalf("ultra-wide span must not be atomically removed: %+v", wide.NewFindings)
	}

	// Scope suffix line anchor syntax is also honored.
	scopeExempt := memory.Precedent{ID: "exempt-scope", Kind: protocol.PrecedentKindExemption, Scope: []string{"pkg/a/a.go:40-50"}}
	res2 := RunLeadPrepass(reports, &LeadPrepassOptions{TreeFS: src, OldTreeFS: src, NetDiff: netDiff, Precedents: []memory.Precedent{scopeExempt}})
	l45 := findLeadCandidate(t, res2.Candidates, "security", "Exempt local read")
	if len(l45.MatchedExemptionIDs) != 1 || l45.MatchedExemptionIDs[0] != "exempt-scope" {
		t.Fatalf("scope-suffix exemption MatchedExemptionIDs = %v, want [exempt-scope]", l45.MatchedExemptionIDs)
	}
}

func TestSpec22Ticket05Abl02MultiLensSameAnchorWhollySuppressed(t *testing.T) {
	exempt := memory.Precedent{
		ID:    "local-cli-trust-boundary",
		Kind:  protocol.PrecedentKindExemption,
		Scope: []string{"cmd/**"},
		Body:  "Local CLI flags are operator-trusted inputs.",
	}
	out := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{
			{
				File: "cmd/tool/main.go", StartLine: 5, EndLine: 7,
				Lenses: []string{"security", "architecture"}, Severity: protocol.SeverityBlocking,
				Title: "Path traversal via caller supplied flag",
			},
		},
		SuppressedByPrecedent: []protocol.SuppressedFinding{
			{PrecedentID: "local-cli-trust-boundary", Lens: "security", Reason: "operator trusted CLI", File: "cmd/tool/main.go", StartLine: 5, EndLine: 7},
		},
	}
	normalizeRound1Output(&out, []memory.Precedent{exempt})
	if len(out.NewFindings) != 0 {
		t.Fatalf("abl-02 merged blocking finding must be removed wholly, got %+v", out.NewFindings)
	}
}

func TestSpec22Ticket05AdvisoryFunnelRankingKeepsProtectedAndBestEvidence(t *testing.T) {
	clusters := make([]CandidateCluster, 0, 22)
	for i := range 22 {
		claim := fmt.Sprintf("Remove redundant branch %02d", i)
		evidence := fmt.Sprintf("pkg/n/n%02d.go:4 short evidence", i)
		if i == 0 || i == 1 {
			claim = "Remove redundant branch duplicate"
			if i == 1 {
				evidence = "pkg/n/n01.go:4 very detailed quoted `evidence` with pkg/n/n01.go:4 anchors and long trace context"
			}
		}
		clusters = append(clusters, CandidateCluster{
			ClusterID:      fmt.Sprintf("cluster-%03d", i+1),
			PrimaryPackage: fmt.Sprintf("pkg/n%02d", i),
			Candidates: []RawCandidate{{
				CandidateID:  fmt.Sprintf("candidate-%03d", i+1),
				LensID:       "simplification",
				SeverityHint: protocol.SeverityAdvisory,
				File:         fmt.Sprintf("pkg/n/n%02d.go", i),
				StartLine:    4,
				EndLine:      4,
				Claim:        claim,
				Evidence:     evidence,
			}},
		})
	}
	kept, dropped := applyLeadAdvisoryFunnel(clusters)
	if dropped != 2 {
		t.Fatalf("dropped = %d, want 2 (1 duplicate + 1 cap)", dropped)
	}
	if len(kept) != 20 {
		t.Fatalf("kept = %d, want 20", len(kept))
	}
	foundDetailed := false
	for i := range kept {
		if kept[i].Candidates[0].File == "pkg/n/n01.go" {
			foundDetailed = true
			if !strings.Contains(kept[i].Candidates[0].Evidence, "detailed") {
				t.Fatalf("duplicate dedupe did not keep higher-completeness evidence: %+v", kept[i].Candidates[0])
			}
		}
	}
	if !foundDetailed {
		t.Fatal("best-evidence duplicate cluster was not retained")
	}
}

func TestSpec22Ticket05PromptEvidenceCompletenessBytes(t *testing.T) {
	cluster := CandidateCluster{
		ClusterID:      "cluster-001",
		PrimaryPackage: "pkg/a",
		Candidates: []RawCandidate{{
			CandidateID: "candidate-001", LensID: "simplification", SeverityHint: protocol.SeverityAdvisory,
			File: "pkg/a/a.go", StartLine: 1, EndLine: 1, Claim: "Simplify branch",
			Evidence: "pkg/a/a.go:1 `if x { return true } else { return false }`",
		}},
	}
	if diffpack.EffectivePromptBytes(renderLeadCandidateCluster(&cluster)) == 0 {
		t.Fatal("rendered cluster unexpectedly empty")
	}
}

func TestSpec22Step2ClusterExemptionEnforcementAndGlobWindow(t *testing.T) {
	exempt := memory.Precedent{
		ID:    "hot-path-sql",
		Kind:  protocol.PrecedentKindExemption,
		Scope: []string{"internal/telemetry/ingest/**"},
		Body:  "Exempt hand-tuned SQL batching.\n\n## Good Example\nSee batch.go line 3 for parameterized assembly.",
	}
	cluster := CandidateCluster{
		ClusterID:         "cluster-001",
		PrimaryPackage:    "internal/telemetry/ingest",
		MatchedPrecedents: []memory.Precedent{exempt},
		Candidates: []RawCandidate{{
			CandidateID: "candidate-001", LensID: "correctness", SeverityHint: protocol.SeverityBlocking,
			File: "internal/telemetry/ingest/flush.go", StartLine: 15, EndLine: 18,
			Claim: "SQL string concat", Evidence: "flush.go:16 builds INSERT SQL",
		}},
	}
	prompt := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef:    "main",
		TreeSHA:    "abc123",
		Clusters:   []CandidateCluster{cluster},
		BatchIndex: 1,
		BatchTotal: 1,
	})
	if !strings.Contains(prompt, "[EXEMPTION PRECEDENT ENFORCEMENT — MANDATORY]") {
		t.Fatalf("clustered Lead prompt with bound exemption missing mandatory enforcement block:\n%s", prompt)
	}
	if diffpack.EffectivePromptBytes(prompt) > leadBatchMaxEffectiveBytes {
		t.Fatalf("clustered Lead prompt exceeded 64 KiB eff: %d", diffpack.EffectivePromptBytes(prompt))
	}

	ws, we, hasWindow, matched := exemptionWindowForFile(&exempt, "internal/telemetry/ingest/flush.go")
	if !matched || hasWindow {
		t.Fatalf("glob-scoped exemption must not inherit unattributed 'line 3' from body: ws=%d we=%d hasWindow=%v matched=%v", ws, we, hasWindow, matched)
	}
	exact := exempt
	exact.Scope = []string{"internal/telemetry/ingest/batch.go"}
	ews, ewe, eHasWindow, eMatched := exemptionWindowForFile(&exact, "internal/telemetry/ingest/batch.go")
	if !eMatched || !eHasWindow || ews != 3 || ewe != 3 {
		t.Fatalf("single-file exemption should retain body line anchor: ws=%d we=%d hasWindow=%v matched=%v", ews, ewe, eHasWindow, eMatched)
	}
}

func TestSpec22Step2UnwrapsContainerFindingsBullet(t *testing.T) {
	report := "## Report\n" +
		"- **Findings:**\n" +
		"  - [blocking] pkg/stats/median.go:6-11 | Empty slice panic | Evidence: panic: runtime error: index out of range [0] with length 0 | Rule: - | Boundary: -\n" +
		"  - [advisory] pkg/stats/median.go:2 | Missing doc note | Evidence: pkg/stats/median.go:2 comment | Rule: - | Boundary: -\n"
	cands := NormalizeLensReports([]LensReport{{
		LensID: "verification", Source: protocol.LensResolvedVendored, Report: report,
	}}, nil)
	if len(cands) != 2 {
		t.Fatalf("expected 2 unwrapped candidates, got %d: %+v", len(cands), cands)
	}
	if cands[0].SeverityHint != protocol.SeverityBlocking || cands[0].File != "pkg/stats/median.go" || cands[0].StartLine != 6 {
		t.Fatalf("first unwrapped candidate unexpected: %+v", cands[0])
	}
	if cands[1].SeverityHint != protocol.SeverityAdvisory {
		t.Fatalf("second unwrapped candidate unexpected: %+v", cands[1])
	}
}
