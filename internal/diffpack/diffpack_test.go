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
		{"docs/test-plan.md", TierT0DesignOrManifest},
		{"docs/adr/0001-base.md", TierT0DesignOrManifest},
		{"api/service.proto", TierT0DesignOrManifest},
		{"api/openapi.yaml", TierT0DesignOrManifest},
		{"db/schema.sql", TierT0DesignOrManifest},
		{"go.mod", TierT0DesignOrManifest},
		{"Makefile", TierT0DesignOrManifest},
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
	if !utf8.ValidString(packedHuge.InlineBody) || len(packedHuge.InlineBody) > 120 {
		t.Fatalf("expected valid UTF-8 prefix <= 120B, got len=%d", len(packedHuge.InlineBody))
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
	if !bp.Complete || !strings.Contains(bp.InlineBody, "REAL_CODE") || len(bp.Omitted) != 1 || bp.Omitted[0].Path != "CHANGELOG.md" || !bp.Omitted[0].Boilerplate {
		t.Fatalf("unexpected boilerplate pack: %+v", bp)
	}
	bpExplicit := PackArchitectureDiff("diff --git a/CHANGELOG.md b/CHANGELOG.md\n@@ -1 +1 @@\n+"+strings.Repeat("c", 120)+"\ndiff --git a/pkg/core/real.go b/pkg/core/real.go\n@@ -1 +1 @@\n+REAL_CODE\n", &PackOptions{MaxBytes: 110, ExplicitT0: map[string]bool{"CHANGELOG.md": true}})
	if bpExplicit.Complete || len(bpExplicit.Omitted) == 0 || bpExplicit.Omitted[0].Boilerplate {
		t.Fatalf("explicit T0 CHANGELOG.md must remain non-boilerplate and incomplete: %+v", bpExplicit)
	}

	// Oversized T0 .sql file must not head-of-line block fitting T1 files, and uncovered T1
	// beats already-covered T0 when ArchCoveredPaths is set.
	var sb strings.Builder
	sb.WriteString("diff --git a/docs/spec.md b/docs/spec.md\n@@ -1 +1 @@\n+COVERED_SPEC\n")
	sb.WriteString("diff --git a/db/huge.sql b/db/huge.sql\n@@ -1 +1 @@\n+" + strings.Repeat("S", 400) + "\n")
	sb.WriteString("diff --git a/internal/leaf/leaf.go b/internal/leaf/leaf.go\n@@ -1 +1 @@\n+UNCOVERED_LEAF\n")
	packed := PackArchitectureDiff(sb.String(), &PackOptions{
		MaxBytes: 220,
		ArchCoveredPaths: map[string]bool{
			"docs/spec.md": true,
			"db/huge.sql":  true,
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
	if slicesOut[0].Path != wantPath || slicesOut[0].Tier != TierT0DesignOrManifest {
		t.Fatalf("unexpected quoted slice path/tier: %+v want=%q", slicesOut[0], wantPath)
	}
	if slicesOut[0].AddedLines != 1 || slicesOut[0].DeletedLines != 1 {
		t.Fatalf("expected +1/-1 for hunk lines starting with ++ / -- , got +%d/-%d", slicesOut[0].AddedLines, slicesOut[0].DeletedLines)
	}
}
