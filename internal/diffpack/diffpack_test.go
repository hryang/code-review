package diffpack

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClassifyPathPrecedence(t *testing.T) {
	tests := []struct {
		path string
		want Tier
	}{
		{"docs/specs/15-demo/spec.md", TierT0DesignOrManifest},
		{"docs/specs/15/spec.adoc", TierT0DesignOrManifest},
		{"sub/docs/specs/16/spec.md", TierT0DesignOrManifest},
		{"specs/feature.md", TierT0DesignOrManifest},
		{"proposals/sync.md", TierT0DesignOrManifest},
		{"design/overview.md", TierT0DesignOrManifest},
		{"rfcs/auth.md", TierT0DesignOrManifest},
		{"docs/agents/rules.md", TierT0DesignOrManifest},
		{"docs/test-plan.md", TierT0DesignOrManifest},
		{"docs/adr/0001-base.md", TierT0DesignOrManifest},
		{"CODING_STANDARDS.md", TierT0DesignOrManifest},
		{"GLOSSARY.md", TierT0DesignOrManifest},
		{"docs/architecture-blueprint.md", TierT0DesignOrManifest},
		{"docs/specs/15/testdata/expected.md", TierT2BTest},
		{"testdata/golden.txt", TierT2BTest},
		{"pkg/foo/testdata/case.md", TierT2BTest},
		{"fixtures/sample.md", TierT2BTest},
		{"__fixtures__/doc.rst", TierT2BTest},
		{"web/__snapshots__/card.snap", TierT2BTest},
		{"web/__snapshots__/readme.md", TierT2BTest},
		{"docs/guide_test.txt", TierT2BTest},
		{"docs/guide_test.md", TierT2BTest},
		{"README.md", TierT1Production},
		{"README_zh.md", TierT1Production},
		{"README.zh-CN.md", TierT1Production},
		{"docs/user-guide-zh.md", TierT1Production},
		{"api/service.proto", TierT0DesignOrManifest},
		{"api/openapi.yaml", TierT0DesignOrManifest},
		{"db/schema.sql", TierT0DesignOrManifest},
		{"go.mod", TierT0DesignOrManifest},
		{"Makefile", TierT0DesignOrManifest},
		{"CMakeLists.txt", TierT0DesignOrManifest},
		{"requirements-dev.txt", TierT0DesignOrManifest},
		{"constraints.txt", TierT0DesignOrManifest},
		{"testdata/requirements.txt", TierT0DesignOrManifest},
		{"CHANGELOG.md", TierT1Production},
		{"LICENSE", TierT1Production},
		{"LICENSE-APACHE.md", TierT1Production},
		{"internal/license/license.go", TierT1Production},
		{"src/license_service.ts", TierT1Production},
		{"proto/license.proto", TierT0DesignOrManifest},
		{"go.sum", TierT2ALockfile},
		{"pnpm-lock.yaml", TierT2ALockfile},
		{"Cargo.lock", TierT2ALockfile},
		{"poetry.lock", TierT2ALockfile},
		{"internal/pkg/foo_test.go", TierT2BTest},
		{"internal/api/openapi_test.go", TierT2BTest},
		{"web/openapi.spec.ts", TierT2BTest},
		{"tests/test_swagger.py", TierT2BTest},
		{"web/foo.spec.ts", TierT2BTest},
		{"web/foo.test.tsx", TierT2BTest},
		{"tests/test_sync.py", TierT2BTest},
		{"src/spec/helper_spec.rb", TierT2BTest},
		{"internal/spec/engine.go", TierT1Production},
		{"pkg/spec/validator.rs", TierT1Production},
		{"api/spec/v3.yaml", TierT1Production},
		{"internal/pkg/foo.go", TierT1Production},
		{"native/engine.cpp", TierT1Production},
		{"scripts/worker.rb", TierT1Production},
		{"infra/main.tf", TierT1Production},
		{"bin/tool", TierT1Production},
	}
	for _, tc := range tests {
		if got := ClassifyPath(tc.path, nil); got != tc.want {
			t.Errorf("ClassifyPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestPackArchitectureDiffWholeFileAndExactLineRanges(t *testing.T) {
	var b strings.Builder
	b.WriteString("diff --git a/docs/specs/15/spec.md b/docs/specs/15/spec.md\n@@ -1 +1 @@\n+Spec body\n")
	b.WriteString("diff --git a/pnpm-lock.yaml b/pnpm-lock.yaml\n@@ -1 +1 @@\n+SENTINEL_LOCK\n")
	b.WriteString("diff --git a/native/engine.cpp b/native/engine.cpp\n@@ -1 +1 @@\n+SENTINEL_CPP_BODY\n")
	b.WriteString("diff --git a/internal/a/a_test.go b/internal/a/a_test.go\n@@ -1 +1 @@\n+SENTINEL_TEST\n")
	bigLine := "+const data = \"" + strings.Repeat("\u67b6\u6784", 12) + "\";\n"
	for i := range 6 {
		fmt.Fprintf(&b, "diff --git a/pkg/m%02d/m.rb b/pkg/m%02d/m.rb\n@@ -1 +1,4 @@\n", i, i)
		b.WriteString(bigLine)
		b.WriteString(bigLine)
		b.WriteString(bigLine)
	}
	full := b.String()
	allLines := strings.Split(strings.TrimSuffix(full, "\n"), "\n")

	// Small budget forcing overflow after T0 + first production files.
	packed := PackArchitectureDiff(full, &PackOptions{
		MaxBytes: 400,
	})
	if packed.Complete {
		t.Fatal("expected incomplete packed diff under 400B budget")
	}
	if packed.ExcludedLockfiles != 1 || packed.ExcludedTests != 1 {
		t.Fatalf("unexpected excluded counts: locks=%d tests=%d", packed.ExcludedLockfiles, packed.ExcludedTests)
	}
	if !strings.Contains(packed.InlineBody, "Spec body") || !strings.Contains(packed.InlineBody, "SENTINEL_CPP_BODY") {
		t.Fatalf("expected T0 spec and T1 cpp body inlined:\n%s", packed.InlineBody)
	}
	if strings.Contains(packed.InlineBody, "SENTINEL_LOCK") || strings.Contains(packed.InlineBody, "SENTINEL_TEST") {
		t.Fatalf("lock/test bodies must not leak into inline body:\n%s", packed.InlineBody)
	}
	if !utf8.ValidString(packed.InlineBody) {
		t.Fatal("inline body must remain valid UTF-8")
	}
	if len(packed.Omitted) == 0 {
		t.Fatal("expected omitted production files")
	}
	for _, om := range packed.Omitted {
		if om.StartLine < 1 || om.EndLine < om.StartLine || om.EndLine > len(allLines) {
			t.Fatalf("invalid line range for %+v (total lines=%d)", om, len(allLines))
		}
		header := allLines[om.StartLine-1]
		if !strings.Contains(header, om.Path) {
			t.Fatalf("patch_lines start %d for %s points to %q", om.StartLine, om.Path, header)
		}
	}
}

func TestPackArchitectureDiffPureTestFallbackAndSingleHugeFile(t *testing.T) {
	testOnly := "diff --git a/internal/a/a_test.go b/internal/a/a_test.go\n@@ -1 +1 @@\n+func TestOnly(t *testing.T) {}\n"
	packed := PackArchitectureDiff(testOnly, &PackOptions{MaxBytes: 1024})
	if !packed.Complete || packed.ExcludedTests != 0 || !strings.Contains(packed.InlineBody, "TestOnly") {
		t.Fatalf("expected pure-test diff promoted cleanly, got %+v", packed)
	}

	huge := "diff --git a/src/huge.go b/src/huge.go\n@@ -1 +1,10 @@\n" + strings.Repeat("+"+strings.Repeat("\u4e2d", 20)+"\n", 10)
	packedHuge := PackArchitectureDiff(huge, &PackOptions{MaxBytes: 120})
	if packedHuge.Complete || len(packedHuge.Omitted) != 1 {
		t.Fatalf("expected single huge file partial + residual omitted entry, got complete=%v omitted=%+v", packedHuge.Complete, packedHuge.Omitted)
	}
	if !utf8.ValidString(packedHuge.InlineBody) || EffectivePromptBytes(packedHuge.InlineBody) > 120 || len(packedHuge.InlineBody) > 180 {
		t.Fatalf("expected valid UTF-8 prefix <= 120 eff / 180 raw, got eff=%d raw=%d", EffectivePromptBytes(packedHuge.InlineBody), len(packedHuge.InlineBody))
	}
	if packedHuge.Omitted[0].StartLine <= 1 || packedHuge.Omitted[0].EndLine < packedHuge.Omitted[0].StartLine {
		t.Fatalf("unexpected residual range: %+v", packedHuge.Omitted[0])
	}
}

func TestPackArchitectureDiffGreedyContinuationUncoveredFirstAndQuotedPaths(t *testing.T) {
	// TotalT0T1Bytes must ignore CHANGELOG.md and LICENSE*.
	noiseDiff := "diff --git a/CHANGELOG.md b/CHANGELOG.md\n@@ -1 +1 @@\n+" + strings.Repeat("c", 500) + "\n" +
		"diff --git a/LICENSE b/LICENSE\n@@ -1 +1 @@\n+" + strings.Repeat("l", 500) + "\n"
	if got := TotalT0T1Bytes(SplitUnifiedDiff(noiseDiff, nil)); got != 0 {
		t.Fatalf("expected 0 T0/T1 bytes for CHANGELOG/LICENSE, got %d", got)
	}
	bp := PackArchitectureDiff("diff --git a/CHANGELOG.md b/CHANGELOG.md\n@@ -1 +1 @@\n+"+strings.Repeat("c", 120)+"\ndiff --git a/pkg/core/real.go b/pkg/core/real.go\n@@ -1 +1 @@\n+REAL_CODE\n", &PackOptions{MaxBytes: 110})
	if !bp.Complete || !strings.Contains(bp.InlineBody, "REAL_CODE") || strings.Contains(bp.InlineBody, "ccc") || len(bp.Omitted) != 0 || bp.ExcludedDocs != 1 {
		t.Fatalf("unexpected non-design doc exclusion pack: %+v", bp)
	}
	bpExplicit := PackArchitectureDiff("diff --git a/CHANGELOG.md b/CHANGELOG.md\n@@ -1 +1 @@\n+"+strings.Repeat("c", 120)+"\ndiff --git a/pkg/core/real.go b/pkg/core/real.go\n@@ -1 +1 @@\n+REAL_CODE\n", &PackOptions{MaxBytes: 110, ExplicitT0: map[string]bool{"CHANGELOG.md": true}})
	if bpExplicit.Complete || len(bpExplicit.Omitted) == 0 || bpExplicit.Omitted[0].Boilerplate {
		t.Fatalf("explicit T0 CHANGELOG.md must remain non-boilerplate and incomplete: %+v", bpExplicit)
	}

	// Oversized T0 .sql file must not head-of-line block fitting T1 files, and uncovered T1
	// beats already-covered T0 when ArchCoveredPaths is set.
	var sb strings.Builder
	sb.WriteString("diff --git a/docs/specs/spec.md b/docs/specs/spec.md\n@@ -1 +1 @@\n+COVERED_SPEC\n")
	sb.WriteString("diff --git a/db/huge.sql b/db/huge.sql\n@@ -1 +1 @@\n+" + strings.Repeat("S", 400) + "\n")
	sb.WriteString("diff --git a/internal/leaf/leaf.go b/internal/leaf/leaf.go\n@@ -1 +1 @@\n+UNCOVERED_LEAF\n")
	packed := PackArchitectureDiff(sb.String(), &PackOptions{
		MaxBytes: 220,
		ArchCoveredPaths: map[string]bool{
			"docs/specs/spec.md": true,
			"db/huge.sql":        true,
		},
	})
	if packed.Complete {
		t.Fatal("expected incomplete packed diff")
	}
	if !strings.Contains(packed.InlineBody, "UNCOVERED_LEAF") || !strings.Contains(packed.InlineBody, "COVERED_SPEC") {
		t.Fatalf("expected uncovered T1 leaf AND fitting covered T0 spec inlined past oversized .sql:\n%s", packed.InlineBody)
	}
	if len(packed.Omitted) != 1 || packed.Omitted[0].Path != "db/huge.sql" || packed.Omitted[0].Boilerplate {
		t.Fatalf("expected only non-boilerplate db/huge.sql omitted, got %+v", packed.Omitted)
	}

	// Git C-quoted non-ASCII header and hunk lines starting with "+++ " / "--- " after "@@ ".
	quotedDiff := "diff --git \"a/docs/\\350\\256\\276\\350\\256\\241.md\" \"b/docs/\\350\\256\\276\\350\\256\\241.md\"\n" +
		"@@ -1,2 +1,2 @@\n" +
		"--- old header\n" +
		"+++ new header\n"
	slicesOut := SplitUnifiedDiff(quotedDiff, nil)
	if len(slicesOut) != 1 {
		t.Fatalf("expected 1 slice, got %d", len(slicesOut))
	}
	wantPath := "docs/\u8bbe\u8ba1.md"
	if slicesOut[0].Path != wantPath || slicesOut[0].Tier != TierT1Production {
		t.Fatalf("unexpected quoted slice path/tier without design markers: %+v want=%q", slicesOut[0], wantPath)
	}
	if slicesOut[0].AddedLines != 1 || slicesOut[0].DeletedLines != 1 {
		t.Fatalf("expected +1/-1 for hunk lines starting with ++ / -- , got +%d/-%d", slicesOut[0].AddedLines, slicesOut[0].DeletedLines)
	}
	// Adding a Chinese structured marker promotes the non-standard doc to T0.
	markedQuoted := quotedDiff + "+## \u6838\u5fc3\u4e0d\u53d8\u91cf\n"
	markedSlices := SplitUnifiedDiff(markedQuoted, nil)
	if len(markedSlices) != 1 || markedSlices[0].Tier != TierT0DesignOrManifest {
		t.Fatalf("expected marker-promoted quoted doc to be T0, got %+v", markedSlices)
	}
}

func TestSpec16DocSemanticsAndCJKDualCapPacking(t *testing.T) {
	t.Run("EffectivePromptBytes rune weights and additivity", func(t *testing.T) {
		if got := EffectivePromptBytes("abc"); got != 3 {
			t.Fatalf("ASCII weight = %d, want 3", got)
		}
		if got := EffectivePromptBytes("\u00e9"); got != 2 { // 2-byte UTF-8
			t.Fatalf("2-byte rune weight = %d, want 2", got)
		}
		if got := EffectivePromptBytes("\u4e2d\u6587"); got != 4 { // 2 x 3-byte CJK -> 2 x 2
			t.Fatalf("CJK weight = %d, want 4", got)
		}
		if got := EffectivePromptBytes("\U0001f680"); got != 2 { // 4-byte emoji -> 2
			t.Fatalf("4-byte rune weight = %d, want 2", got)
		}
		if got := EffectivePromptBytes(string([]byte{0xff})); got != 1 { // invalid byte -> 1
			t.Fatalf("invalid byte weight = %d, want 1", got)
		}
		a := "prefix \u67b6\u6784 "
		b := "\u5b9e\u73b0\u51b3\u7b56 \U0001f600"
		if EffectivePromptBytes(a+b) != EffectivePromptBytes(a)+EffectivePromptBytes(b) {
			t.Fatalf("EffectivePromptBytes must be strictly additive on rune boundaries")
		}
	})

	t.Run("bilingual markers promote non-standard docs while exempt and casual docs stay boilerplate", func(t *testing.T) {
		casualDiff := "diff --git a/docs/user-guide-zh.md b/docs/user-guide-zh.md\n@@ -1 +1,3 @@\n" +
			"+\u5b89\u88c5\u65b9\u6848\n+\u5e38\u89c1\u95ee\u9898\n+\u76ee\u5f55\u67b6\u6784\u6982\u89c8\n" +
			"diff --git a/README_zh.md b/README_zh.md\n@@ -1 +1 @@\n+## \u95ee\u9898\u9648\u8ff0\n" +
			"diff --git a/testdata/with-marker.md b/testdata/with-marker.md\n@@ -1 +1 @@\n+## Problem Statement\n"
		slicesCasual := SplitUnifiedDiff(casualDiff, nil)
		if eff, raw := TotalT0T1DualBytes(slicesCasual); eff != 0 || raw != 0 {
			t.Fatalf("expected 0 dual bytes for casual/README/fixture docs, got eff=%d raw=%d", eff, raw)
		}
		if slicesCasual[2].Tier != TierT2BTest {
			t.Fatalf("expected testdata/with-marker.md to stay T2B, got %v", slicesCasual[2].Tier)
		}

		// Explicit T0 overrides README_zh.md and testdata/spec.md.
		explicit := map[string]bool{"README_zh.md": true, "testdata/with-marker.md": true}
		if ClassifyPath("README_zh.md", explicit) != TierT0DesignOrManifest ||
			ClassifyPath("testdata/with-marker.md", explicit) != TierT0DesignOrManifest {
			t.Fatal("explicit T0 must override README and fixture docs")
		}

		chineseMarkers := []string{
			"\u95ee\u9898\u9648\u8ff0",
			"\u80cc\u666f\u4e0e\u76ee\u6807",
			"\u65b9\u6848\u6982\u8ff0",
			"\u603b\u4f53\u65b9\u6848",
			"\u5907\u9009\u65b9\u6848",
			"\u5b9e\u73b0\u51b3\u7b56",
			"\u67b6\u6784\u51b3\u7b56",
			"\u67b6\u6784\u8bbe\u8ba1",
			"\u6838\u5fc3\u4e0d\u53d8\u91cf",
			"\u72b6\u6001\u4e0d\u53d8\u91cf",
			"\u4e0d\u53d8\u91cf",
			"\u4e0d\u5728\u8303\u56f4\u5185",
			"\u4e0d\u505a\u4ec0\u4e48",
			"\u81ea\u8bc1\u4f2a\u56de\u6267",
		}
		for _, m := range chineseMarkers {
			if !HasDesignDocMarkers("## " + m) {
				t.Errorf("expected HasDesignDocMarkers to match %q", m)
			}
			d := "diff --git a/notes/d.md b/notes/d.md\n@@ -1 +1 @@\n+## " + m + "\n"
			if got := SplitUnifiedDiff(d, nil); len(got) != 1 || got[0].Tier != TierT0DesignOrManifest {
				t.Errorf("marker %q failed to promote notes/d.md to T0", m)
			}
		}
	})

	t.Run("hard-excludes non-design docs and promotes tests when no real T0/T1 exists", func(t *testing.T) {
		readmeAndTest := "diff --git a/README_zh.md b/README_zh.md\n@@ -1 +1 @@\n+" + strings.Repeat("r", 200) + "\n" +
			"diff --git a/pkg/a/a_test.go b/pkg/a/a_test.go\n@@ -1 +1 @@\n+SENTINEL_PROMOTED_TEST\n"
		packed := PackArchitectureDiff(readmeAndTest, &PackOptions{MaxBytes: 150})
		if !packed.Complete || packed.ExcludedTests != 0 || packed.ExcludedDocs != 1 || !strings.Contains(packed.InlineBody, "SENTINEL_PROMOTED_TEST") {
			t.Fatalf("expected test promoted and README_zh.md excluded, got %+v", packed)
		}
		if strings.Contains(packed.InlineBody, "rrr") || len(packed.Omitted) != 0 {
			t.Fatalf("expected README_zh.md excluded without entering InlineBody or Omitted, got %+v", packed)
		}

		pureReadme := "diff --git a/README_zh.md b/README_zh.md\n@@ -1 +1 @@\n+PURE_README_BODY\n"
		packedReadme := PackArchitectureDiff(pureReadme, &PackOptions{MaxBytes: 512})
		if !packedReadme.Complete || packedReadme.InlineBody != "" || packedReadme.ExcludedDocs != 1 || len(packedReadme.Omitted) != 0 {
			t.Fatalf("expected pure README_zh.md hard-excluded from architecture inline diff, got %+v", packedReadme)
		}

		// Runtime/skill docs and code-tree .txt assets stay non-boilerplate T1 (never hard-excluded).
		runtimeDocs := "diff --git a/skills/cr/SKILL.md b/skills/cr/SKILL.md\n@@ -1 +1 @@\n+SKILL_BODY\n" +
			"diff --git a/internal/lens/vendored/arch/SKILL.md b/internal/lens/vendored/arch/SKILL.md\n@@ -1 +1 @@\n+VENDORED_SKILL\n" +
			"diff --git a/internal/lens/vendored/security/references/injection.md b/internal/lens/vendored/security/references/injection.md\n@@ -1 +1 @@\n+VENDORED_REF\n" +
			"diff --git a/internal/prompts/rules.txt b/internal/prompts/rules.txt\n@@ -1 +1 @@\n+PROMPT_TXT\n" +
			"diff --git a/docs/user-guide-zh.md b/docs/user-guide-zh.md\n@@ -1 +1 @@\n+PROSE_DOC\n"
		packedRuntime := PackArchitectureDiff(runtimeDocs, &PackOptions{MaxBytes: 4096})
		if !packedRuntime.Complete || packedRuntime.ExcludedDocs != 1 {
			t.Fatalf("expected only docs/user-guide-zh.md excluded, got %+v", packedRuntime)
		}
		for _, want := range []string{"SKILL_BODY", "VENDORED_SKILL", "VENDORED_REF", "PROMPT_TXT"} {
			if !strings.Contains(packedRuntime.InlineBody, want) {
				t.Errorf("expected runtime doc asset %q kept in InlineBody", want)
			}
		}
		if strings.Contains(packedRuntime.InlineBody, "PROSE_DOC") {
			t.Errorf("expected prose doc excluded from InlineBody")
		}
		if eff := TotalT0T1Bytes(SplitUnifiedDiff(runtimeDocs, nil)); eff == 0 {
			t.Errorf("expected runtime doc assets counted in TotalT0T1Bytes")
		}
	})

	t.Run("single-line 3-byte CJK and 4-byte Unicode hit dual caps safely", func(t *testing.T) {
		// 100k 3-byte CJK chars (~293 KiB raw, ~195 KiB eff) exceeds both 160 KiB eff and 240 KiB raw.
		cjkHeader := "diff --git a/docs/specs/big.md b/docs/specs/big.md\n@@ -1 +1 @@\n"
		cjkBody := "+" + strings.Repeat("\u4e2d", 100*1024)
		cjkDiff := cjkHeader + cjkBody + "\n"
		packedCJK := PackArchitectureDiff(cjkDiff, nil)
		if packedCJK.Complete || len(packedCJK.Omitted) != 1 {
			t.Fatalf("expected oversized single-line CJK diff incomplete with 1 omitted entry, got complete=%v omitted=%+v", packedCJK.Complete, packedCJK.Omitted)
		}
		if !utf8.ValidString(packedCJK.InlineBody) {
			t.Fatal("truncated CJK inline body is invalid UTF-8")
		}
		if len(packedCJK.InlineBody) > MaxArchInlineDiffRawBytes || EffectivePromptBytes(packedCJK.InlineBody) > MaxArchInlineDiffBytes {
			t.Fatalf("CJK inline body exceeded dual caps: raw=%d eff=%d", len(packedCJK.InlineBody), EffectivePromptBytes(packedCJK.InlineBody))
		}
		// Header (2 lines) included; line 3 is the oversized single line.
		if packedCJK.Omitted[0].StartLine != 3 || packedCJK.Omitted[0].EndLine != 3 {
			t.Fatalf("expected residual patch_lines=3-3, got %+v", packedCJK.Omitted[0])
		}

		// 70k 4-byte emojis (~273 KiB raw > 240 KiB raw, ~137 KiB eff < 160 KiB eff) must be capped by raw ceiling!
		emojiDiff := "diff --git a/src/emoji.txt.go b/src/emoji.txt.go\n@@ -1 +1 @@\n+" + strings.Repeat("\U0001f680", 70*1024)
		packedEmoji := PackArchitectureDiff(emojiDiff, nil)
		if packedEmoji.Complete || !utf8.ValidString(packedEmoji.InlineBody) {
			t.Fatalf("expected oversized 4-byte diff incomplete and valid UTF-8")
		}
		if len(packedEmoji.InlineBody) > MaxArchInlineDiffRawBytes {
			t.Fatalf("4-byte diff exceeded 240 KiB raw cap: %d", len(packedEmoji.InlineBody))
		}
		if packedEmoji.Omitted[0].StartLine != 3 || packedEmoji.Omitted[0].EndLine != 3 {
			t.Fatalf("expected residual patch_lines=3-3 for 4-byte line, got %+v", packedEmoji.Omitted[0])
		}

		// Explicit MaxRawBytes tighter than default 1.5x is honored.
		cut, lines := CutDualCapLineAndUTF8Safe(strings.Repeat("\u4e2d", 10), 20, 12)
		if !utf8.ValidString(cut) || len(cut) != 12 || lines != 0 {
			t.Fatalf("unexpected explicit raw cap cut: len=%d lines=%d valid=%v", len(cut), lines, utf8.ValidString(cut))
		}
	})
}

func TestPackArchitectureDiffFourTierOrder(t *testing.T) {
	var b strings.Builder
	b.WriteString("diff --git a/README_zh.md b/README_zh.md\n@@ -1 +1 @@\n+SENTINEL_BOILERPLATE\n")
	b.WriteString("diff --git a/docs/specs/other.md b/docs/specs/other.md\n@@ -1 +1 @@\n+SENTINEL_COVERED_T0\n")
	b.WriteString("diff --git a/docs/specs/main.md b/docs/specs/main.md\n@@ -1 +1 @@\n+SENTINEL_COVERED_PINNED\n")
	b.WriteString("diff --git a/pkg/covered/a.go b/pkg/covered/a.go\n@@ -1 +1 @@\n+SENTINEL_COVERED_T1\n")
	b.WriteString("diff --git a/pkg/uncovered/b.go b/pkg/uncovered/b.go\n@@ -1 +1 @@\n+SENTINEL_UNCOVERED_T1\n")
	b.WriteString("diff --git a/docs/specs/uncovered.md b/docs/specs/uncovered.md\n@@ -1 +1 @@\n+SENTINEL_UNCOVERED_T0\n")
	full := b.String()

	opts := &PackOptions{
		MaxBytes: 4096,
		ArchCoveredPaths: map[string]bool{
			"docs/specs/main.md":  true,
			"docs/specs/other.md": true,
			"pkg/covered/a.go":    true,
		},
		PinnedPaths: map[string]bool{
			"docs/specs/main.md": true,
		},
	}
	packed := PackArchitectureDiff(full, opts)
	if !packed.Complete || len(packed.Omitted) != 0 || packed.ExcludedDocs != 1 {
		t.Fatalf("expected complete pack with 1 excluded non-design doc, got complete=%v excluded=%d omitted=%+v", packed.Complete, packed.ExcludedDocs, packed.Omitted)
	}
	if strings.Contains(packed.InlineBody, "SENTINEL_BOILERPLATE") {
		t.Fatalf("expected README_zh.md hard-excluded even under generous budget:\n%s", packed.InlineBody)
	}
	order := []string{
		"SENTINEL_UNCOVERED_T0",
		"SENTINEL_UNCOVERED_T1",
		"SENTINEL_COVERED_PINNED",
		"SENTINEL_COVERED_T0",
		"SENTINEL_COVERED_T1",
	}
	prev := -1
	for _, marker := range order {
		idx := strings.Index(packed.InlineBody, marker)
		if idx <= prev {
			t.Fatalf("pack tier order violated for %s (idx=%d prev=%d):\n%s", marker, idx, prev, packed.InlineBody)
		}
		prev = idx
	}

	// Tight budget keeps Tier 1 uncovered + Tier 2 covered pinned, omits Tier 3, and hard-excludes README_zh.md.
	tight := PackArchitectureDiff(full, &PackOptions{
		MaxBytes:         400,
		ArchCoveredPaths: opts.ArchCoveredPaths,
		PinnedPaths:      opts.PinnedPaths,
	})
	if tight.Complete {
		t.Fatal("expected incomplete pack under tight budget")
	}
	for _, want := range []string{"SENTINEL_UNCOVERED_T0", "SENTINEL_UNCOVERED_T1", "SENTINEL_COVERED_PINNED"} {
		if !strings.Contains(tight.InlineBody, want) {
			t.Errorf("tight pack missing %s:\n%s", want, tight.InlineBody)
		}
	}
	if strings.Contains(tight.InlineBody, "SENTINEL_COVERED_T1") || strings.Contains(tight.InlineBody, "SENTINEL_BOILERPLATE") {
		t.Errorf("tight pack should omit covered unpinned T1 and exclude boilerplate:\n%s", tight.InlineBody)
	}
	if tight.ExcludedDocs != 1 {
		t.Fatalf("expected ExcludedDocs=1 under tight budget, got %d", tight.ExcludedDocs)
	}
	for _, om := range tight.Omitted {
		if om.Path == "README_zh.md" {
			t.Fatalf("README_zh.md should be excluded, not listed in Omitted: %+v", tight.Omitted)
		}
	}

	// Hard-excluded non-design doc never appears in Omitted and keeps Complete=true.
	onlyBP := "diff --git a/docs/specs/main.md b/docs/specs/main.md\n@@ -1 +1 @@\n+MAIN\n" +
		"diff --git a/README_zh.md b/README_zh.md\n@@ -1 +1 @@\n+" + strings.Repeat("r", 300) + "\n"
	packedBP := PackArchitectureDiff(onlyBP, &PackOptions{MaxBytes: 150})
	if !packedBP.Complete || len(packedBP.Omitted) != 0 || packedBP.ExcludedDocs != 1 {
		t.Fatalf("expected Complete=true with ExcludedDocs=1 and empty Omitted, got %+v", packedBP)
	}
}

func TestPolyglotTestCodeAndManifestClassification(t *testing.T) {
	wantTests := []string{
		"Order.Tests/OrderService.cs",
		"MyApp.UnitTests/Helper.cs",
		"billing/OrderTest.kt",
		"billing/OrderTests.swift",
		"auth/HTTPClientTest.java",
		"api/UserTest.php",
		"web/app.test.mts",
		"py/view_test.py",
	}
	for _, p := range wantTests {
		if !IsTestCodePath(p) {
			t.Errorf("IsTestCodePath(%q) = false, want true", p)
		}
	}

	wantNotTests := []string{
		"pkg/contest.py",
		"pkg/latest.go",
		"src/attest.rs",
		"src/protest.js",
		"src/CONTEST.PY",
		"billing/Order.kt",
	}
	for _, p := range wantNotTests {
		if IsTestCodePath(p) {
			t.Errorf("IsTestCodePath(%q) = true, want false", p)
		}
	}

	wantManifests := []string{
		"Package.swift",
		"mix.exs",
		"pubspec.yaml",
		"src/App/App.csproj",
		"Solution.sln",
		"Directory.Build.props",
		"MODULE.bazel",
		"WORKSPACE.bazel",
		"meson.build",
		"meson_options.txt",
		"flake.nix",
		"Justfile",
		"Taskfile.yml",
		"Containerfile",
		"deno.jsonc",
	}
	for _, p := range wantManifests {
		if !IsManifestPath(p) {
			t.Errorf("IsManifestPath(%q) = false, want true", p)
		}
	}
}
