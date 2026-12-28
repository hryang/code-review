package reviewer

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/memory"
)

func TestMergeLineIntervalsIncludesFinalSortedInterval(t *testing.T) {
	got := mergeLineIntervals([]lineInterval{
		{start: 10, end: 12},
		{start: 5, end: 6},
		{start: 1, end: 2},
		{start: 3, end: 4},
	})
	want := []lineInterval{{start: 1, end: 6}, {start: 10, end: 12}}
	if !slices.Equal(got, want) {
		t.Fatalf("mergeLineIntervals() = %+v, want %+v", got, want)
	}
}

func TestSplitDiffChunksPreservesFileAndHunkHeadersAcrossChunks(t *testing.T) {
	const path = "internal/p0/svc.go"
	var raw strings.Builder
	header := fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n", path, path, path, path)
	const hunkHeader = "@@ -1,80 +1,80 @@\n"
	raw.WriteString(header)
	raw.WriteString(hunkHeader)
	var wantBody strings.Builder
	for i := range 80 {
		line := fmt.Sprintf("+%02d %s\n", i, strings.Repeat("x", 30))
		raw.WriteString(line)
		wantBody.WriteString(line)
	}
	caps := archInlineCaps{ShardEff: 420, ShardRaw: 600}
	chunks := splitDiffChunks(raw.String(), caps)
	if len(chunks) < 4 {
		t.Fatalf("expected at least 4 chunks to exercise chunk 3+, got %d", len(chunks))
	}
	var gotBody strings.Builder
	for i, chunk := range chunks {
		if !fitsDualPromptCaps(chunk, caps.ShardEff, caps.ShardRaw) {
			t.Fatalf("chunk %d exceeds caps: eff=%d raw=%d", i, diffpack.EffectivePromptBytes(chunk), len(chunk))
		}
		if !strings.HasPrefix(chunk, header) {
			t.Fatalf("chunk %d lost file header:\n%s", i, chunk)
		}
		rest := strings.TrimPrefix(chunk, header)
		if !strings.HasPrefix(rest, hunkHeader) {
			t.Fatalf("chunk %d lost @@ hunk header:\n%s", i, chunk)
		}
		rest = strings.TrimPrefix(rest, hunkHeader)
		for line := range strings.SplitSeq(rest, "\n") {
			if line == "" {
				continue
			}
			if !strings.HasPrefix(line, "+") {
				t.Fatalf("chunk %d has corrupt body line %q", i, line)
			}
			gotBody.WriteString(line)
			gotBody.WriteByte('\n')
		}
	}
	if gotBody.String() != wantBody.String() {
		t.Fatalf("chunk bodies corrupted:\ngot:\n%s\nwant:\n%s", gotBody.String(), wantBody.String())
	}
}

func TestRecordDowngradedHubSummaryUsesRealSectionAnchors(t *testing.T) {
	const docPath = "docs/specs/hub/protocol.md"
	docLines := []string{
		"# Hub Protocol",
		"",
		"intro 1",
		"intro 2",
		"intro 3",
		"intro 4",
		"intro 5",
		"",
		"## Package p0",
		"Package internal/p0/service.go requires contract.",
		"",
		"## Package p1",
		"Package internal/p1/service.go requires contract.",
		"",
		"## Package p2",
		"Package internal/p2/service.go requires contract.",
		"",
	}
	docText := strings.Join(docLines, "\n")
	rawPatch := fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -9,9 +9,9 @@\n"+
		"-## Package p0\n-Package internal/p0/service.go requires old contract.\n-\n"+
		"-## Package p1\n-Package internal/p1/service.go requires old contract.\n-\n"+
		"-## Package p2\n-Package internal/p2/service.go requires old contract.\n-\n"+
		"+## Package p0\n+Package internal/p0/service.go requires contract.\n+\n"+
		"+## Package p1\n+Package internal/p1/service.go requires contract.\n+\n"+
		"+## Package p2\n+Package internal/p2/service.go requires contract.\n+\n",
		docPath, docPath, docPath, docPath)
	files := fstest.MapFS{docPath: &fstest.MapFile{Data: []byte(docText)}}
	plan := archColocationPlan{hubDocs: map[string]bool{docPath: true}}
	direct := make(map[string]bool)
	for i := range 3 {
		codePath := fmt.Sprintf("internal/p%d/service.go", i)
		direct[codePath] = true
		var shard archPlannedShard
		shard.addEntry(codePath, fmt.Sprintf("diff --git a/%s b/%s\n@@ -1 +1 @@\n+code\n", codePath, codePath), false)
		plan.shards = append(plan.shards, shard)
	}
	refs := archRefIndex{direct: map[string]map[string]bool{docPath: direct}}
	t0ByPath := map[string]diffpack.FileSlice{
		docPath: {
			Path:      docPath,
			StartLine: 9,
			EndLine:   17,
			RawPatch:  rawPatch,
			Tier:      diffpack.TierT0DesignOrManifest,
		},
	}
	plan.attachHubDocs(t0ByPath, refs, archInlineCaps{ShardEff: 1 << 20, ShardRaw: 1 << 20}, files)
	plan.recordDowngradedHubSummary(docPath, t0ByPath)
	var downgraded string
	for _, summary := range plan.hubSummaries {
		if strings.Contains(summary, "referenced by 0 code shard(s)") {
			downgraded = summary
			break
		}
	}
	if downgraded == "" {
		t.Fatalf("missing downgraded hub summary in %v", plan.hubSummaries)
	}
	for _, want := range []string{
		"Package p0 (L9-L11)",
		"Package p1 (L12-L14)",
		"Package p2 (L15-L17)",
		"Read " + docPath + ":1-17 on demand",
	} {
		if !strings.Contains(downgraded, want) {
			t.Errorf("downgraded summary missing real anchor %q: %s", want, downgraded)
		}
	}
	for _, bogus := range []string{"(L7-", "(L1-L3)"} {
		if strings.Contains(downgraded, bogus) {
			t.Errorf("downgraded summary contains synthetic anchor %q: %s", bogus, downgraded)
		}
	}

	t.Run("without source sections uses slice range instead of nil-FS parsing", func(t *testing.T) {
		directPlan := archColocationPlan{hubDocs: map[string]bool{}}
		sl := diffpack.FileSlice{Path: docPath, StartLine: 40, EndLine: 60, RawPatch: rawPatch}
		directPlan.recordDowngradedHubSummary(docPath, map[string]diffpack.FileSlice{docPath: sl})
		if len(directPlan.hubSummaries) != 1 {
			t.Fatalf("expected one summary, got %v", directPlan.hubSummaries)
		}
		summary := directPlan.hubSummaries[0]
		if !strings.Contains(summary, "Read "+docPath+":40-60 on demand") {
			t.Errorf("downgraded summary did not use real slice range: %s", summary)
		}
		if strings.Contains(summary, "(L1-") || strings.Contains(summary, "(L7-") {
			t.Errorf("downgraded summary parsed synthetic patch headings: %s", summary)
		}
	})

	t.Run("zero slice range omits bogus line anchors", func(t *testing.T) {
		directPlan := archColocationPlan{hubDocs: map[string]bool{}}
		sl := diffpack.FileSlice{Path: docPath, RawPatch: rawPatch}
		directPlan.recordDowngradedHubSummary(docPath, map[string]diffpack.FileSlice{docPath: sl})
		summary := directPlan.hubSummaries[0]
		if strings.Contains(summary, docPath+":0-0") {
			t.Errorf("downgraded summary emitted zero line anchor: %s", summary)
		}
		if !strings.Contains(summary, "Read on demand") {
			t.Errorf("downgraded summary should omit line anchor cleanly: %s", summary)
		}
	})
}

func TestSliceDiffToLineRangesKeepsEachIncludedFileHeader(t *testing.T) {
	hunk := func(start int, label string) string {
		return fmt.Sprintf("@@ -%d +%d @@\n-old %s\n+new %s\n", start, start, label, label)
	}
	file := func(path string, hunks ...string) string {
		return fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n%s",
			path, path, path, path, strings.Join(hunks, ""))
	}
	rawPatch := file("a.go", hunk(1, "a1"), hunk(20, "a20")) +
		file("b.go", hunk(1, "b1"), hunk(30, "b30")) +
		file("c.go", hunk(1, "c1"))
	got := sliceDiffToLineRanges(rawPatch, []lineInterval{{start: 20, end: 20}, {start: 30, end: 30}})
	for _, want := range []string{
		"diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -20 +20 @@\n-old a20\n+new a20\n",
		"diff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -30 +30 @@\n-old b30\n+new b30\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("sliced diff missing selected file block %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"a1", "b1", "c.go", "@@ -1 "} {
		if strings.Contains(got, unwanted) {
			t.Errorf("sliced diff unexpectedly contains %q:\n%s", unwanted, got)
		}
	}
	if strings.Count(got, "diff --git a/a.go") != 1 || strings.Count(got, "diff --git a/b.go") != 1 {
		t.Errorf("file header emitted wrong number of times:\n%s", got)
	}
}

func TestArchAuthorityCompleteUsesSnapshotFSAndFailsClosed(t *testing.T) {
	docs := memory.CanonicalDocs{
		Glossary: "GLOSSARY.md",
		ADRs:     []string{"docs/adr/0001.md"},
	}
	unchanged := docs.All()
	fixture := func(src fstest.MapFS) *RepoContextSummary {
		return &RepoContextSummary{
			SnapshotFS:    src,
			CanonicalDocs: docs,
			Architecture: ArchitectureAnalysis{
				UnchangedCanonicalDocs: unchanged,
				UnchangedADRs:          docs.ADRs,
			},
		}
	}
	fitCaps := archInlineCaps{AuthorityEff: 32 * 1024, AuthorityRaw: 48 * 1024}
	files := fstest.MapFS{
		"GLOSSARY.md":      &fstest.MapFile{Data: []byte("# Glossary\n" + strings.Repeat("g", 100) + "\n")},
		"docs/adr/0001.md": &fstest.MapFile{Data: []byte("# ADR\n" + strings.Repeat("a", 100) + "\n")},
	}

	if !archAuthorityComplete(fixture(files), fitCaps) {
		t.Fatal("complete snapshot authority docs with blank RepoRoot must be complete")
	}

	omitting := fstest.MapFS{
		"GLOSSARY.md":      &fstest.MapFile{Data: []byte("# Glossary\n" + strings.Repeat("g", 20) + "\n")},
		"docs/adr/0001.md": &fstest.MapFile{Data: []byte("# ADR\n" + strings.Repeat("a", 1000) + "\n")},
	}
	tightCaps := archInlineCaps{AuthorityEff: 200, AuthorityRaw: 300}
	if archAuthorityComplete(fixture(omitting), tightCaps) {
		t.Fatal("omitted authority doc with blank RepoRoot must be incomplete")
	}

	if archAuthorityComplete(fixture(fstest.MapFS{}), fitCaps) {
		t.Fatal("unreadable snapshot authority paths must fail closed")
	}

	if archAuthorityComplete(fixture(nil), fitCaps) {
		t.Fatal("missing RepoRoot and SnapshotFS must fail closed")
	}

	precomputed := fixture(nil)
	precomputed.ArchAuthorityBlock = "<cr_authority_docs>\n</cr_authority_docs>\n"
	precomputed.ArchAuthorityCapsEff = fitCaps.AuthorityEff
	if !archAuthorityComplete(precomputed, fitCaps) {
		t.Fatal("usable precomputed authority block must be complete without a source")
	}
}
