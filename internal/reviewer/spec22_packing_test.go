package reviewer

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestPackingProfilesTiersAndExplicitSessionClamp(t *testing.T) {
	kb := 1024
	tests := []struct {
		name  string
		model string
		want  PackingProfile
	}{
		{name: "200k Tier S", model: "claude-sonnet-4-5", want: PackingProfile{Tier: PackingTierS, SoftBytes: 72 * kb, HardBytes: 88 * kb, SoftFiles: 12}},
		{name: "1M Tier S capped", model: "gemini-4-carbon-high", want: PackingProfile{Tier: PackingTierS, SoftBytes: 72 * kb, HardBytes: 88 * kb, SoftFiles: 12}},
		{name: "deepseek explicit 128k Tier A", model: "deepseek-v4.1-flash", want: PackingProfile{Tier: PackingTierA, SoftBytes: 48 * kb, HardBytes: 64 * kb, SoftFiles: 8}},
		{name: "deepseek reasoner Tier A", model: "deepseek-reasoner", want: PackingProfile{Tier: PackingTierA, SoftBytes: 48 * kb, HardBytes: 64 * kb, SoftFiles: 8}},
		{name: "unknown private model conservative Tier A", model: "custom-private-model", want: PackingProfile{Tier: PackingTierA, SoftBytes: 48 * kb, HardBytes: 64 * kb, SoftFiles: 8}},
		{name: "64k Tier B", model: "custom-64k", want: PackingProfile{Tier: PackingTierB, SoftBytes: 24 * kb, HardBytes: 32 * kb, SoftFiles: 5}},
		{name: "32k Tier C", model: "custom-32k", want: PackingProfile{Tier: PackingTierC, SoftBytes: 12 * kb, HardBytes: 16 * kb, SoftFiles: 3}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := PackingProfileForModel(tc.model); got != tc.want {
				t.Fatalf("PackingProfileForModel(%q) = %+v, want %+v", tc.model, got, tc.want)
			}
		})
	}

	t.Run("explicit shard_max_diff_bytes downward clamps hard cap", func(t *testing.T) {
		lensesList := []lens.ResolvedLens{
			{ID: lensIDStandards, Enabled: true, Model: "claude-sonnet-4-5"},
			{ID: lensIDCorrectness, Enabled: true, Model: "claude-sonnet-4-5"},
			{ID: lensIDArchitecture, Enabled: true, Model: "gemini-4-carbon-high"},
		}
		session := config.Default().Session
		if got := SharedPackingProfile(lensesList, session); got.HardBytes != 88*kb {
			t.Fatalf("default session must not clamp Tier S: %+v", got)
		}
		session.ShardMaxDiffBytes = 40 * kb
		session.ShardMaxDiffBytesExplicit = true
		if got := SharedPackingProfile(lensesList, session); got.HardBytes != 40*kb || got.SoftBytes != 40*kb {
			t.Fatalf("explicit clamp should lower hard and soft caps: %+v", got)
		}
		session.ShardMaxDiffBytes = config.DefaultShardMaxDiffBytes
		session.ShardMaxDiffBytesExplicit = true
		if got := SharedPackingProfile(lensesList, session); got.HardBytes != 64*kb || got.SoftBytes != 64*kb {
			t.Fatalf("explicit 64KiB default value should clamp Tier S hard cap: %+v", got)
		}
		session.ShardMaxDiffBytes = 200 * kb
		if got := SharedPackingProfile(lensesList, session); got.HardBytes != 88*kb {
			t.Fatalf("explicit larger value must not raise tier cap: %+v", got)
		}
	})

	t.Run("architecture keeps independent 120/72/36 KiB caps", func(t *testing.T) {
		if got := archInlineCapsForModel("claude-sonnet-4-5").ShardEff; got != 120*kb {
			t.Fatalf("200k architecture ShardEff = %d, want 120 KiB", got)
		}
		if got := archInlineCapsForModel("deepseek-reasoner").ShardEff; got != 72*kb {
			t.Fatalf("128k architecture ShardEff = %d, want 72 KiB", got)
		}
		if got := archInlineCapsForModel("custom-64k").ShardEff; got != 36*kb {
			t.Fatalf("64k architecture ShardEff = %d, want 36 KiB", got)
		}
	})

	t.Run("heterogeneous static lenses share minimum profile", func(t *testing.T) {
		lensesList := []lens.ResolvedLens{
			{ID: lensIDCorrectness, Enabled: true, Model: "claude-sonnet-4-5"},
			{ID: lensIDStandards, Enabled: true, Model: "custom-64k"},
			{ID: lensIDSimplification, Enabled: false, Model: "custom-16k"},
		}
		got := SharedPackingProfile(lensesList, config.Default().Session)
		if got.Tier != PackingTierB || got.HardBytes != 32*kb || got.SoftFiles != 5 {
			t.Fatalf("heterogeneous shared profile = %+v, want Tier B 32 KiB/5 files", got)
		}
	})
}

func TestSharedShardTreeHeterogeneousPromptsPrefixIdentical(t *testing.T) {
	var diff strings.Builder
	changed := make([]string, 0, 6)
	srcFiles := fstest.MapFS{}
	for i := range 6 {
		p := fmt.Sprintf("pkg/a%02d/service.go", i)
		d, s := makeLinearGoDiff(p, 20, 10)
		diff.WriteString(d)
		changed = append(changed, p)
		srcFiles[p] = &fstest.MapFile{Data: []byte(s)}
	}
	lensesList := []lens.ResolvedLens{
		{ID: lensIDStandards, Enabled: true, Model: "custom-64k", SkillContent: "# standards"},
		{ID: lensIDCorrectness, Enabled: true, Model: "claude-sonnet-4-5", SkillContent: "# correctness"},
	}
	shards := PlanShardsForLenses(srcFiles, t.TempDir(), diff.String(), changed, config.Default().Session, lensesList)
	if len(shards) < 2 {
		t.Fatalf("Tier B shared tree must honor 5-file cap and produce >=2 shards, got %d", len(shards))
	}
	for i := range shards {
		if len(shards[i].Files) > 5 {
			t.Fatalf("shard %d has %d files > Tier B soft file cap 5", i, len(shards[i].Files))
		}
		if shards[i].Pack == nil {
			t.Fatalf("shard %d missing compiled Pack", i)
		}
		if eff := diffpack.EffectivePromptBytes(shards[i].Pack.Body); eff > 32*1024 {
			t.Fatalf("shard %d pack effective bytes=%d > Tier B hard cap 32768", i, eff)
		}
	}

	// Confirm the same 200k+64k lens pair would pack into one shard without the
	// shared minimum waterline (Tier S allows 12 files).
	tierSOnly := PlanShardsForLenses(srcFiles, t.TempDir(), diff.String(), changed, config.Default().Session, []lens.ResolvedLens{
		{ID: lensIDCorrectness, Enabled: true, Model: "claude-sonnet-4-5"},
	})
	if len(tierSOnly) != 1 {
		t.Fatalf("Tier S control should pack 6 files into 1 shard, got %d", len(tierSOnly))
	}

	shard := shards[0]
	ctx := &RepoContextSummary{
		BaseRef:       "main",
		PatchPath:     "/state/round-1.shard-1.patch",
		NetDiff:       shard.Patch,
		DiffManifest:  BuildDiffManifest(shard.Patch, shard.Files),
		ShardIndex:    shard.Index,
		TotalShards:   len(shards),
		ShardFiles:    shard.Files,
		ShardEffBytes: shard.EffBytes,
		ShardPack:     shard.Pack,
	}
	prompts := make([]string, 0, len(lensesList))
	for i := range lensesList {
		l := lensesList[i]
		prompts = append(prompts, BuildLensPrompt(&LensPromptInput{Lens: &l, Context: ctx}))
	}
	sharedPrefix := func(prompt string) string {
		prefix, _, ok := strings.Cut(prompt, "lens_id:")
		if !ok {
			t.Fatalf("prompt missing lens_id:\n%s", prompt)
		}
		return prefix
	}
	if sharedPrefix(prompts[0]) != sharedPrefix(prompts[1]) {
		t.Fatalf("heterogeneous static lens shared context prefix differs:\n--- 64k ---\n%s\n--- 200k ---\n%s",
			sharedPrefix(prompts[0]), sharedPrefix(prompts[1]))
	}
	common := spec22CommonPrefix(prompts[0], prompts[1])
	for _, want := range []string{`<cr_shard_context`, `</cr_shard_context>`, `</cr_diff_manifest>`} {
		if !strings.Contains(common, want) {
			t.Fatalf("common prefix missing %q:\n%s", want, common)
		}
	}
	for i, prompt := range prompts {
		if !strings.Contains(prompt, "<cr_lens_instructions>") {
			t.Fatalf("prompt %d missing lens instructions", i)
		}
	}
}

func spec22CommonPrefix(a, b string) string {
	limit := min(len(a), len(b))
	i := 0
	for i < limit && a[i] == b[i] {
		i++
	}
	return a[:i]
}

func TestPackReviewShardsAndBudgetUseSharedLensWaterline(t *testing.T) {
	lensesList := []lens.ResolvedLens{
		{ID: lensIDStandards, Enabled: true, Model: "custom-64k"},
		{ID: lensIDCorrectness, Enabled: true, Model: "claude-sonnet-4-5"},
	}
	if got := shardPackBudget(lensesList); got != 32*1024 {
		t.Fatalf("shardPackBudget = %d, want Tier B hard cap 32768", got)
	}
	var diff strings.Builder
	files := make([]string, 0, 6)
	src := fstest.MapFS{}
	for i := range 6 {
		p := fmt.Sprintf("pkg/b%02d/service.go", i)
		d, s := makeLinearGoDiff(p, 20, 10)
		diff.WriteString(d)
		files = append(files, p)
		src[p] = &fstest.MapFile{Data: []byte(s)}
	}
	shard := ReviewShard{Index: 1, Tier: 1, Files: files, Patch: diff.String(), EffBytes: diffpack.EffectivePromptBytes(diff.String())}
	shards := packReviewShards(src, []ReviewShard{shard}, lensesList)
	if len(shards) < 2 {
		t.Fatalf("packReviewShards must honor Tier B 5-file cap, got %d shard(s)", len(shards))
	}
	for i := range shards {
		if shards[i].Pack == nil {
			t.Fatalf("shard %d missing Pack", i)
		}
		if eff := diffpack.EffectivePromptBytes(shards[i].Pack.Body); eff > 32*1024 {
			t.Fatalf("shard %d pack eff=%d > 32KiB", i, eff)
		}
	}
}

func TestMergeDoesNotDowngradeCompleteChildShard(t *testing.T) {
	mkDoc := func(path string, lines int) (string, string) {
		oldLines := make([]string, 0, lines)
		for i := range lines {
			oldLines = append(oldLines, fmt.Sprintf("doc line %04d padding xxxxxxxxxx", i))
		}
		newLines := append([]string(nil), oldLines...)
		newLines[lines-1] = fmt.Sprintf("doc line %04d UPDATED xxxxxxxxxx", lines-1)
		diff := spec22ReplaceLineDiff(path, oldLines, newLines, lines)
		return diff, strings.Join(newLines, "\n") + "\n"
	}
	diffA, srcA := mkDoc("docs/a.md", 600)
	diffB, srcB := mkDoc("docs/b.md", 600)
	src := fstest.MapFS{
		"docs/a.md": {Data: []byte(srcA)},
		"docs/b.md": {Data: []byte(srcB)},
	}
	cfg := config.Default().Session
	profile := PackingProfileForModel("custom-64k") // Tier B: hard 32 KiB
	shards := planShardsWithProfile(src, t.TempDir(), diffA+diffB, []string{"docs/a.md", "docs/b.md"}, cfg, profile)
	if len(shards) != 2 {
		t.Fatalf("expected two complete child shards instead of one downgraded merged shard, got %d", len(shards))
	}
	for i := range shards {
		if shards[i].Pack == nil || !shards[i].Pack.Complete {
			t.Fatalf("shard %d downgraded Complete: pack=%+v", i, shards[i].Pack)
		}
	}
}

func TestPlannerSplitsMultiFileUnitByByteWeightAndIsolatesHugeFile(t *testing.T) {
	unit := shardUnit{
		key:  "1::pkg::a",
		dir:  "pkg",
		tier: 1,
		files: []shardFile{
			{path: "pkg/a.go", effBytes: 10},
			{path: "pkg/a_test.go", effBytes: 10},
			{path: "pkg/a_extra.go", effBytes: 80},
		},
		effBytes: 100,
	}
	left, right, ok := splitUnitByByteWeight(unit)
	if !ok {
		t.Fatal("expected byte-weight split")
	}
	if len(left.files) != 2 || left.effBytes != 20 || len(right.files) != 1 || right.effBytes != 80 {
		t.Fatalf("byte-weight split = left %+v right %+v, want 20/80 by weight", left, right)
	}

	t.Run("oversized cohesive unit splits", func(t *testing.T) {
		dA := buildBigSingleFileDiff("pkg/a.go", 120)
		dT := buildBigSingleFileDiff("pkg/a_test.go", 120)
		src := fstest.MapFS{}
		profile := PackingProfileForModel("custom-32k") // Tier C hard 16 KiB
		shards := planShardsWithProfile(src, t.TempDir(), dA+dT, []string{"pkg/a.go", "pkg/a_test.go"}, config.Default().Session, profile)
		if len(shards) != 2 {
			t.Fatalf("oversized multi-file unit should split into 2 shards, got %d", len(shards))
		}
		for i := range shards {
			if len(shards[i].Files) != 1 {
				t.Fatalf("split child %d files=%v, want single file", i, shards[i].Files)
			}
		}
	})

	t.Run("single huge file gets own degraded shard", func(t *testing.T) {
		dHuge := buildBigSingleFileDiff("pkg/huge.go", 400)
		dSmall := buildBigSingleFileDiff("pkg/small.go", 10)
		src := fstest.MapFS{}
		profile := PackingProfileForModel("custom-32k")
		shards := planShardsWithProfile(src, t.TempDir(), dHuge+dSmall, []string{"pkg/huge.go", "pkg/small.go"}, config.Default().Session, profile)
		if len(shards) != 2 {
			t.Fatalf("expected huge file isolated into its own shard, got %d shards", len(shards))
		}
		foundHuge := false
		for i := range shards {
			if len(shards[i].Files) == 1 && shards[i].Files[0] == "pkg/huge.go" {
				foundHuge = true
				if shards[i].Pack == nil || shards[i].Pack.NeedsSplit {
					t.Fatalf("huge shard pack must be degraded without NeedsSplit: %+v", shards[i].Pack)
				}
				if shards[i].Pack.Complete {
					t.Fatal("huge degraded file shard must not claim Complete=true")
				}
			}
		}
		if !foundHuge {
			t.Fatalf("huge file not isolated: %+v", shards)
		}
	})
}

func TestSpecProgressiveInliningOrderPointersAndSkips(t *testing.T) {
	prodA := progressiveTestFileDiff("pkg/a.go", "M",
		progressiveTestHunk(50, 2, "+// HUNK_B_50", "+// second_50"),
		progressiveTestHunk(10, 2, "+// HUNK_A_10", "+// second_10"),
	)
	prodZ := progressiveTestFileDiff("pkg/z.go", "M",
		progressiveTestHunk(1, 2, "+// HUNK_Z", "+// second_z"),
	)
	testFile := progressiveTestFileDiff("pkg/a_test.go", "M",
		progressiveTestHunk(1, 2, "+// HUNK_TEST", "+// second_test"),
	)
	docFile := progressiveTestFileDiff("docs/spec.md", "M",
		progressiveTestHunk(3, 2, "+// HUNK_DOC", "+// second_doc"),
	)
	lockFile := progressiveTestFileDiff("pnpm-lock.yaml", "M",
		progressiveTestHunk(1, 2, "+LOCKFILE_SENTINEL", "+other"),
	)
	deletedFile := progressiveTestFileDiff("pkg/deleted.go", "D",
		progressiveTestHunk(1, 1, "+DELETED_ONLY_SENTINEL"),
	)
	diff := prodZ + testFile + docFile + lockFile + deletedFile + prodA

	full := BuildProgressiveSpecDiff(diff, 1024*1024)
	if !full.Complete || len(full.Pointers) != 0 {
		t.Fatalf("large budget should inline everything eligible: complete=%t pointers=%v", full.Complete, full.Pointers)
	}
	if strings.Contains(full.Body, "LOCKFILE_SENTINEL") || strings.Contains(full.Body, "DELETED_ONLY_SENTINEL") {
		t.Fatalf("lockfile or pure deletion must be skipped:\n%s", full.Body)
	}
	ordered := []string{"HUNK_A_10", "second_10", "HUNK_B_50", "second_50", "HUNK_Z", "HUNK_TEST", "HUNK_DOC"}
	last := -1
	for _, marker := range ordered {
		idx := strings.Index(full.Body, marker)
		if idx < 0 {
			t.Fatalf("body missing %q:\n%s", marker, full.Body)
		}
		if idx <= last {
			t.Fatalf("marker %q out of deterministic bucket/path/NewStart order:\n%s", marker, full.Body)
		}
		last = idx
	}
	if strings.Index(full.Body, "HUNK_Z") > strings.Index(full.Body, "HUNK_TEST") ||
		strings.Index(full.Body, "HUNK_TEST") > strings.Index(full.Body, "HUNK_DOC") {
		t.Fatalf("bucket priority must be production < tests < docs:\n%s", full.Body)
	}

	constrained := BuildProgressiveSpecDiff(diff, 260)
	if constrained.Complete {
		t.Fatalf("constrained budget should report omitted pointers")
	}
	if strings.TrimSpace(constrained.Body) == "" {
		t.Fatalf("constrained budget must not drop inline body to zero bytes")
	}
	if len(constrained.Pointers) == 0 {
		t.Fatal("constrained budget missing unexpanded pointers")
	}
	joined := strings.Join(constrained.Pointers, "\n")
	for _, want := range []string{"path=", "bytes=", "lines="} {
		if !strings.Contains(joined, want) {
			t.Fatalf("pointer %q missing %q", joined, want)
		}
	}
}

func TestSpecProgressiveInlineNonZeroAbove64KiB(t *testing.T) {
	mkHuge := func(path string, lines int) string {
		parts := make([]string, 0, lines)
		for i := range lines {
			parts = append(parts, fmt.Sprintf("+// %s line %04d %s", path, i, strings.Repeat("x", 50)))
		}
		return progressiveTestFileDiff(path, "M", progressiveTestHunk(1, lines, parts...))
	}
	diff := mkHuge("pkg/a.go", 500) + mkHuge("pkg/b.go", 500) + mkHuge("pkg/c.go", 500)
	if diffpack.EffectivePromptBytes(diff) <= 64*1024 {
		t.Fatalf("fixture must exceed 64KiB effective, got %d", diffpack.EffectivePromptBytes(diff))
	}
	res := BuildProgressiveSpecDiff(diff, 64*1024)
	if strings.TrimSpace(res.Body) == "" {
		t.Fatalf("spec diff >64KiB must not collapse to zero-byte inline")
	}
	if eff := diffpack.EffectivePromptBytes(res.Body); eff > 64*1024 {
		t.Fatalf("progressive inline effective bytes=%d > budget 65536", eff)
	}
	if res.Complete || len(res.Pointers) == 0 {
		t.Fatalf("expected omitted pointers above 64KiB budget: complete=%t pointers=%v", res.Complete, res.Pointers)
	}
	joined := strings.Join(res.Pointers, "\n")
	for _, want := range []string{"path=", "bytes=", "lines="} {
		if !strings.Contains(joined, want) {
			t.Fatalf("pointer %q missing %q", joined, want)
		}
	}
}

func TestLensMaxTurnsForCompletenessCategories(t *testing.T) {
	md := "docs/guide.md"
	mdSrc := "# Guide\n\nFull markdown body.\n"
	mdDiff := spec22ReplaceLineDiff(md, []string{"# Guide", "", "Old body."}, []string{"# Guide", "", "Full markdown body."}, 3)
	mdPack := ctxpack.Compile(fstest.MapFS{md: {Data: []byte(mdSrc)}}, mdDiff, 64*1024)
	mdCtx := &RepoContextSummary{ShardPack: &mdPack}
	if got := lensMaxTurns(&lens.ResolvedLens{ID: lensIDStandards}, mdCtx); got != 4 {
		t.Fatalf("complete self-contained doc MaxTurns=%d, want 4", got)
	}

	ts := "web/app.ts"
	tsSrc := "export function run() {\n\treturn 2\n}\n"
	tsDiff := spec22ReplaceLineDiff(ts, []string{"export function run() {", "\treturn 1", "}"}, []string{"export function run() {", "\treturn 2", "}"}, 2)
	tsPack := ctxpack.Compile(fstest.MapFS{ts: {Data: []byte(tsSrc)}}, tsDiff, 64*1024)
	tsCtx := &RepoContextSummary{ShardPack: &tsPack}
	if got := lensMaxTurns(&lens.ResolvedLens{ID: lensIDCorrectness}, tsCtx); got != 8 {
		t.Fatalf("fail-closed non-AST source MaxTurns=%d, want 8", got)
	}
}

func spec22ReplaceLineDiff(path string, oldLines, newLines []string, changedLine int) string {
	start := max(1, changedLine-3)
	end := min(len(oldLines), changedLine+3)
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n", path, path, path, path)
	fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", start, end-start+1, start, end-start+1)
	for i := start; i <= end; i++ {
		if i == changedLine {
			fmt.Fprintf(&b, "-%s\n+%s\n", oldLines[i-1], newLines[i-1])
			continue
		}
		fmt.Fprintf(&b, " %s\n", oldLines[i-1])
	}
	return b.String()
}

func TestReplySpecRerunProgressiveInlineAbove64KiB(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("docs/spec.md", []byte("# Spec\n\n## Clause\nOld clause.\n"))
	f.WriteFile("foo.go", []byte("package foo\n\nfunc Answer() int {\n\treturn 1\n}\n"))
	f.CommitAll("seed reply spec progressive")
	f.WriteFile("docs/spec.md", []byte("# Spec\n\n## Clause\nNew clause requires return 3.\n"))
	f.WriteFile("foo.go", []byte(reviewerHugeGoFile("Answer", 700)))
	f.WriteFile("bar.go", []byte(reviewerHugeGoFile("Bar", 700)))
	f.CommitAll("round2 huge change")
	treeSHA := strings.TrimSpace(f.RunGit("rev-parse", "HEAD^{tree}"))

	specDelta := "diff --git a/docs/spec.md b/docs/spec.md\n--- a/docs/spec.md\n+++ b/docs/spec.md\n@@ -1,4 +1,4 @@\n # Spec\n \n ## Clause\n-Old clause.\n+New clause requires return 3.\n"
	hugeDiff := func() string {
		mk := func(path, fn string) string {
			lines := make([]string, 0, 700)
			for i := range 700 {
				lines = append(lines, fmt.Sprintf("+\t// SENTINEL_REPLY_PROGRESSIVE_%s_%04d %s", fn, i, strings.Repeat("x", 45)))
			}
			return progressiveTestFileDiff(path, "M", progressiveTestHunk(1, 700, lines...))
		}
		return mk("foo.go", "Answer") + mk("bar.go", "Bar")
	}()
	netDiff := hugeDiff + specDelta
	if diffpack.EffectivePromptBytes(netDiff) <= 64*1024 {
		t.Fatalf("fixture net diff must exceed 64KiB effective, got %d", diffpack.EffectivePromptBytes(netDiff))
	}

	cfg := config.Default()
	sr := testutil.NewScriptedRunner()
	sr.OnRole("spec", testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## spec\nNo issues found.\n"}})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{
		"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"verified"}],
		"delta_new_findings":[],"suppressed_by_precedent":[]
	}`)}})
	verify := &fakeVerificationExecutor{replyOutcome: ReplyVerificationOutcome{Status: ReplyVerifyPassed, Report: "passed"}}
	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:            f.HomeDir,
		CRHome:             f.CRHome,
		Config:             &cfg,
		RunnerFactory:      func(string) (protocol.Runner, error) { return sr, nil },
		VerificationRunner: verify,
		CacheRoot:          filepath.Join(t.TempDir(), "cache"),
	})
	req := protocol.ReplyRoundRequest{
		RepoRoot:          f.RepoDir,
		SessionID:         "sess_spec22_progressive_reply",
		Round:             2,
		BaseRef:           "HEAD",
		TreeSHA:           treeSHA,
		NetDiff:           netDiff,
		DeltaDiff:         netDiff,
		ResolvedSpecPath:  "docs/spec.md",
		ResolvedSpecPaths: []string{"docs/spec.md"},
		SpecRerunPaths:    []string{"docs/spec.md"},
		SpecDeltaDiff:     specDelta,
		Findings: []protocol.Finding{{
			ID:                   "F-001",
			Severity:             protocol.SeverityBlocking,
			Status:               protocol.FindingStatusOpen,
			File:                 "foo.go",
			StartLine:            4,
			EndLine:              4,
			Title:                "Round1 finding",
			RequiresVerification: true,
			VerificationLevel:    protocol.VerificationLevelExistingChecks,
		}},
		Responses: []protocol.FindingResponse{{
			FindingID: "F-001",
			Action:    protocol.ReplyActionFix,
			Summary:   "fix applied",
			Verification: &protocol.VerificationEvidence{
				Command:       "go test ./...",
				OutputSummary: "PASS",
			},
		}},
	}
	if _, err := orch.ReplyRound(t.Context(), req); err != nil {
		t.Fatalf("ReplyRound: %v", err)
	}
	specReqs := sr.RequestsForRole(lensIDSpec)
	if len(specReqs) != 1 {
		t.Fatalf("spec rerun requests = %d, want 1", len(specReqs))
	}
	prompt := specReqs[0].Prompt
	if !strings.Contains(prompt, "<cr_diff>") || !strings.Contains(prompt, "SENTINEL_REPLY_PROGRESSIVE_Bar_0000") {
		t.Fatalf("round 2 spec rerun must progressively inline non-zero diff:\n%s", prompt)
	}
	if !strings.Contains(prompt, "<cr_unexpanded_spec_diff>") {
		t.Fatalf("round 2 spec rerun missing unexpanded pointers:\n%s", prompt)
	}
	pointerStart := strings.Index(prompt, "<cr_unexpanded_spec_diff>")
	pointerEnd := strings.Index(prompt[pointerStart:], "</cr_unexpanded_spec_diff>")
	block := prompt[pointerStart : pointerStart+pointerEnd]
	for _, want := range []string{`path="foo.go"`, "bytes=", "lines="} {
		if !strings.Contains(block, want) {
			t.Errorf("round 2 pointer block missing %q:\n%s", want, block)
		}
	}
	for _, want := range []string{"<spec_delta_diff>", "New clause requires return 3."} {
		if !strings.Contains(prompt, want) {
			t.Errorf("round 2 prompt missing %q", want)
		}
	}
}

func reviewerHugeGoFile(fn string, lines int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "package foo\n\nfunc %s() int {\n", fn)
	for i := range lines {
		fmt.Fprintf(&b, "\t// SENTINEL_REPLY_PROGRESSIVE_%s_%04d %s\n", fn, i, strings.Repeat("x", 45))
	}
	b.WriteString("\treturn 3\n}\n")
	return b.String()
}

func progressiveTestFileDiff(path, status string, hunks ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n", path, path)
	switch status {
	case "D":
		fmt.Fprintf(&b, "deleted file mode 100644\n--- a/%s\n+++ /dev/null\n", path)
	case "A":
		fmt.Fprintf(&b, "new file mode 100644\n--- /dev/null\n+++ b/%s\n", path)
	default:
		fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", path, path)
	}
	for _, h := range hunks {
		b.WriteString(h)
	}
	return b.String()
}

func progressiveTestHunk(newStart, newCount int, lines ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", newStart, newCount, newStart, newCount)
	for _, line := range lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func TestForwardCompiledPackingPreventsMicroShardPeelingAndGroupsSameDir(t *testing.T) {
	mkPureGo := func(path, fn string) (diff, body string) {
		body = fmt.Sprintf("package p\n\nfunc %s(x int) int {\n\treturn x + 1\n}\n", fn)
		diff = fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,5 +1,5 @@\n package p\n \n func %s(x int) int {\n-\treturn x\n+\treturn x + 1\n }\n", path, path, path, path, fn)
		return diff, body
	}
	mkMethodGo := func(path, recv, meth string) (diff, body string) {
		body = fmt.Sprintf("package p\n\ntype %s struct{ v int }\n\nfunc (r *%s) %s(x int) int {\n\treturn r.v + x\n}\n", recv, recv, meth)
		diff = fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,7 +1,7 @@\n package p\n \n type %s struct{ v int }\n \n-func (r *%s) %s() int {\n-\treturn r.v\n+func (r *%s) %s(x int) int {\n+\treturn r.v + x\n }\n", path, path, path, path, recv, recv, meth, recv, meth)
		return diff, body
	}

	t.Run("6 small complete files plus 1 method-change file pack into 2 shards not 7", func(t *testing.T) {
		src := fstest.MapFS{}
		var diff strings.Builder
		files := make([]string, 0, 7)
		for i := range 6 {
			p := fmt.Sprintf("pkg/p/f%d.go", i)
			d, b := mkPureGo(p, fmt.Sprintf("helper%d", i))
			src[p] = &fstest.MapFile{Data: []byte(b)}
			diff.WriteString(d)
			files = append(files, p)
		}
		mp := "pkg/p/z_method.go"
		md, mb := mkMethodGo(mp, "Svc", "Run")
		src[mp] = &fstest.MapFile{Data: []byte(mb)}
		src["pkg/p/unchanged_caller.go"] = &fstest.MapFile{Data: []byte("package p\n\nfunc Call(s *Svc) int { return s.Run(1) }\n")}
		diff.WriteString(md)
		files = append(files, mp)

		profile := PackingProfileForModel("deepseek-v4.1-flash") // Tier A: 48/64 KiB, 8 files
		shards := planShardsWithProfile(src, t.TempDir(), diff.String(), files, config.Default().Session, profile)
		if len(shards) != 2 {
			t.Fatalf("got %d shards, want 2 (1 multi-file complete + 1 incomplete)", len(shards))
		}
		completeCount := 0
		for i := range shards {
			if shards[i].Pack == nil {
				t.Fatalf("shard %d missing pack", i+1)
			}
			if shards[i].Pack.Complete {
				completeCount++
				if len(shards[i].Files) != 6 {
					t.Errorf("complete shard files=%v, want all 6 complete files together", shards[i].Files)
				}
			} else if len(shards[i].Files) != 1 || shards[i].Files[0] != mp {
				t.Errorf("incomplete shard files=%v, want [%s]", shards[i].Files, mp)
			}
		}
		if completeCount != 1 {
			t.Fatalf("completeCount = %d, want 1", completeCount)
		}
	})

	t.Run("alternating incomplete and complete stems in same dir group cleanly", func(t *testing.T) {
		src := fstest.MapFS{}
		items := []struct {
			path   string
			method bool
			name   string
		}{
			{"pkg/q/a_method.go", true, "Alpha"},
			{"pkg/q/b_pure.go", false, "beta"},
			{"pkg/q/c_method.go", true, "Gamma"},
			{"pkg/q/d_pure.go", false, "delta"},
		}
		var diff strings.Builder
		files := make([]string, 0, len(items))
		for _, it := range items {
			var d, b string
			if it.method {
				d, b = mkMethodGo(it.path, it.name, "Do")
			} else {
				d, b = mkPureGo(it.path, it.name)
			}
			src[it.path] = &fstest.MapFile{Data: []byte(b)}
			if it.method {
				src["pkg/q/unchanged_caller_"+it.name+".go"] = &fstest.MapFile{Data: []byte(fmt.Sprintf("package p\n\nfunc Call%s(s *%s) int { return s.Do(1) }\n", it.name, it.name))}
			}
			diff.WriteString(d)
			files = append(files, it.path)
		}

		profile := PackingProfileForModel("deepseek-v4.1-flash")
		shards := planShardsWithProfile(src, t.TempDir(), diff.String(), files, config.Default().Session, profile)
		if len(shards) != 2 {
			t.Fatalf("got %d shards, want 2 (grouped complete + grouped incomplete)", len(shards))
		}
		var completeFiles, incompleteFiles []string
		for i := range shards {
			if shards[i].Pack != nil && shards[i].Pack.Complete {
				completeFiles = append(completeFiles, shards[i].Files...)
			} else {
				incompleteFiles = append(incompleteFiles, shards[i].Files...)
			}
		}
		if len(completeFiles) != 2 || len(incompleteFiles) != 2 {
			t.Fatalf("grouping mismatch: complete=%v incomplete=%v", completeFiles, incompleteFiles)
		}
	})
}
