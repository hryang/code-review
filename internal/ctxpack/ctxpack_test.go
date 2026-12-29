package ctxpack_test

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
)

func TestCompileDetAndBasicFullScope(t *testing.T) {
	newSrc := "package a\n\nfunc A() int {\n\treturn 2\n}\n"
	src := fstest.MapFS{
		"pkg/a/a.go": {Data: []byte(newSrc)},
	}
	netDiff := "diff --git a/pkg/a/a.go b/pkg/a/a.go\n" +
		"--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n" +
		"@@ -1,5 +1,5 @@\n package a\n \n func A() int {\n-\treturn 1\n+\treturn 2\n }\n"

	pack := ctxpack.Compile(src, netDiff, 64*1024)
	if pack.NeedsSplit {
		t.Fatal("unexpected NeedsSplit for small shard")
	}
	if !pack.Complete {
		t.Fatalf("expected Complete pack, unexpanded=%+v usage=%+v", pack.Unexpanded, pack.Usage)
	}
	if eff := diffpack.EffectivePromptBytes(pack.Body); eff > 64*1024 {
		t.Fatalf("body effective bytes = %d, want <= 65536", eff)
	}
	for _, want := range []string{
		`<cr_shard_context complete="true">`,
		`<cr_diff>`,
		`<cr_scope path="pkg/a/a.go" symbol="A"`,
		`form="full"`,
	} {
		if !strings.Contains(pack.Body, want) {
			t.Errorf("body missing %q:\n%s", want, pack.Body)
		}
	}
	for _, want := range []string{"pkg/a/a.go", "func A() int", "+ \treturn 2", "- \treturn 1", "form=\"full\""} {
		if !strings.Contains(pack.Body, want) {
			t.Errorf("body missing %q:\n%s", want, pack.Body)
		}
	}
	again := ctxpack.Compile(src, netDiff, 64*1024)
	if again.Body != pack.Body {
		t.Fatal("Compile must be deterministic for identical inputs")
	}
}

func TestCompileDeletedSkeletonAndLockfileExclusion(t *testing.T) {
	src := fstest.MapFS{
		"pkg/keep.go": {Data: []byte("package p\nfunc Keep() {}\n")},
	}
	var del strings.Builder
	del.WriteString("diff --git a/pkg/old.go b/pkg/old.go\ndeleted file mode 100644\nindex 1111111..0000000\n--- a/pkg/old.go\n+++ /dev/null\n@@ -1,500 +0,0 @@\n")
	del.WriteString("-func DeletedEntry() {}\n")
	for i := range 499 {
		fmt.Fprintf(&del, "-// DELETED_FILE_BODY_FILLER_%04d_%s\n", i, strings.Repeat("y", 40))
	}
	lockDiff := "diff --git a/pnpm-lock.yaml b/pnpm-lock.yaml\n--- a/pnpm-lock.yaml\n+++ b/pnpm-lock.yaml\n@@ -1 +1 @@\n+LOCKFILE_SENTINEL_BODY\n"
	codeDiff := "diff --git a/pkg/keep.go b/pkg/keep.go\n--- a/pkg/keep.go\n+++ b/pkg/keep.go\n@@ -1,2 +1,2 @@\n package p\n-func Keep() {}\n+func Keep() { _ = 1 }\n"
	src["pkg/keep.go"] = &fstest.MapFile{Data: []byte("package p\nfunc Keep() { _ = 1 }\n")}

	pack := ctxpack.Compile(src, del.String()+lockDiff+codeDiff, 64*1024)
	if pack.Complete {
		t.Fatalf("deleted skeleton/lockfile exclusion must not claim Complete=true")
	}
	if strings.Contains(pack.Body, "DELETED_FILE_BODY_FILLER") {
		t.Fatalf("deleted file body leaked into pack:\n%s", pack.Body)
	}
	if !strings.Contains(pack.Body, "func DeletedEntry() {}") || !strings.Contains(pack.Body, "patch_lines=") {
		t.Fatalf("deleted skeleton declaration or range missing:\n%s", pack.Body)
	}
	if strings.Contains(pack.Body, "LOCKFILE_SENTINEL_BODY") {
		t.Fatalf("lockfile body must not be inlined:\n%s", pack.Body)
	}
	for _, block := range strings.Split(pack.Body, "<cr_deleted_file_skeleton")[1:] {
		if idx := strings.Index(block, "</cr_deleted_file_skeleton>"); idx >= 0 {
			block = block[:idx+len("</cr_deleted_file_skeleton>")]
		}
		if len(block) > 2*1024+len("<cr_deleted_file_skeleton") {
			t.Fatalf("deleted skeleton block exceeds 2 KiB: %d", len(block))
		}
	}
}

func TestCompileDiffExceedsBudgetFallsBackWithoutInlineBody(t *testing.T) {
	src := fstest.MapFS{
		"pkg/a.go": {Data: []byte("package p\n" + strings.Repeat("// line\n", 300))},
	}
	netDiff := "diff --git a/pkg/a.go b/pkg/a.go\n--- a/pkg/a.go\n+++ b/pkg/a.go\n@@ -1,300 +1,300 @@\n" +
		strings.Repeat("+SENTINEL_DIFF_BODY_0123456789\n", 300)
	pack := ctxpack.Compile(src, netDiff, 256)
	if pack.NeedsSplit {
		t.Fatal("diff-itself-over-budget fallback must not request shard split")
	}
	if pack.Complete {
		t.Fatal("expected Complete=false when diff cannot be inlined")
	}
	if strings.Contains(pack.Body, "SENTINEL_DIFF_BODY_0123456789") {
		t.Fatalf("diff body must not be inlined when it exceeds budget:\n%s", pack.Body)
	}
	if eff := diffpack.EffectivePromptBytes(pack.Body); eff > 256 {
		t.Fatalf("fallback body effective bytes = %d, want <= 256", eff)
	}
}

func makeReplaceLineDiff(path string, oldLines, newLines []string, changedLine int) string {
	start := max(1, changedLine-3)
	end := min(len(oldLines), changedLine+3)
	oldCount := end - start + 1
	newCount := end - start + 1
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n", path, path, path, path)
	fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", start, oldCount, start, newCount)
	for i := start; i <= end; i++ {
		if i == changedLine {
			fmt.Fprintf(&b, "-%s\n+%s\n", oldLines[i-1], newLines[i-1])
			continue
		}
		fmt.Fprintf(&b, " %s\n", oldLines[i-1])
	}
	return b.String()
}

func TestCompileR0IncludesLocksAndDeletedLinesInFullScope(t *testing.T) {
	oldLines := make([]string, 0, 70)
	oldLines = append(oldLines,
		"package p",
		"",
		"import (",
		"\t\"errors\"",
		"\t\"sync\"",
		")",
		"",
		"var errDenied = errors.New(\"denied\")",
		"",
		"type Svc struct{ mu sync.Mutex }",
		"",
		"func (s *Svc) Handle(ok bool) error {",
		"\ts.mu.Lock()",
		"\tdefer s.mu.Unlock()",
	)
	for i := range 50 {
		oldLines = append(oldLines, fmt.Sprintf("\t_ = %d // padding %d", i, i))
	}
	oldLines = append(oldLines,
		"\tif !ok {",
		"\t\treturn nil",
		"\t}",
		"\treturn nil",
		"}",
	)
	deniedLine := len(oldLines) - 4
	newLines := slicesClone(oldLines)
	newLines[deniedLine] = "\t\treturn errDenied"
	path := "pkg/svc.go"
	src := fstest.MapFS{path: {Data: []byte(strings.Join(newLines, "\n") + "\n")}}
	diff := makeReplaceLineDiff(path, oldLines, newLines, deniedLine+1)

	pack := ctxpack.Compile(src, diff, 64*1024)
	if !pack.Complete {
		t.Fatalf("expected complete pack, usage=%+v body=\n%s", pack.Usage, pack.Body)
	}
	scope := scopeSection(pack.Body)
	for _, want := range []string{"s.mu.Lock()", "defer s.mu.Unlock()", "- \t\treturn nil", "+ \t\treturn errDenied"} {
		if !strings.Contains(scope, want) {
			t.Errorf("scope missing %q:\n%s", want, scope)
		}
	}
	if !strings.Contains(pack.Body, `symbol="(*Svc).Handle"`) || !strings.Contains(pack.Body, `form="full"`) {
		t.Fatalf("missing full method scope metadata:\n%s", pack.Body)
	}
}

func TestCompileR0HunkWindowBudgetUpgradeAndMonotonic(t *testing.T) {
	oldLines := make([]string, 0, 190)
	oldLines = append(oldLines, "package p", "", "var x int", "", "func giant() int {")
	for i := range 180 {
		oldLines = append(oldLines, fmt.Sprintf("\tx += %d", i))
	}
	oldLines = append(oldLines, "\treturn x", "}")
	oldLines[6] = "\tx += 1000"
	newLines := slicesClone(oldLines)
	newLines[6] = "\tx += 2000"
	path := "pkg/giant.go"
	src := fstest.MapFS{path: {Data: []byte(strings.Join(newLines, "\n") + "\n")}}
	diff := makeReplaceLineDiff(path, oldLines, newLines, 7)

	small := ctxpack.Compile(src, diff, 2048)
	if small.NeedsSplit {
		t.Fatalf("unexpected NeedsSplit at 2048 budget: usage=%+v body=%s", small.Usage, small.Body)
	}
	if small.Complete {
		t.Fatalf("expected hunk_window budget to be incomplete: usage=%+v", small.Usage)
	}
	if !strings.Contains(small.Body, `form="hunk_window"`) || !strings.Contains(small.Body, "full range") {
		t.Fatalf("expected hunk_window scope and full-range pointer:\n%s", small.Body)
	}
	if eff := diffpack.EffectivePromptBytes(small.Body); eff > 2048 {
		t.Fatalf("small pack effective bytes=%d > 2048", eff)
	}
	large := ctxpack.Compile(src, diff, 64*1024)
	if !large.Complete || !strings.Contains(large.Body, `form="full"`) {
		t.Fatalf("larger budget должен expand full scope: complete=%t body=\n%s", large.Complete, large.Body)
	}
	if strings.Contains(large.Body, "<cr_unexpanded>") {
		t.Fatalf("complete pack must not contain unexpanded pointers:\n%s", large.Body)
	}
}

func TestCompileNonGoParseFallbackGeneratedAndReadFallback(t *testing.T) {
	t.Run("non-Go hunk window", func(t *testing.T) {
		lines := []string{"export function run() {", "\treturn 1", "}"}
		newLines := []string{"export function run() {", "\treturn 2", "}"}
		path := "web/app.ts"
		src := fstest.MapFS{path: {Data: []byte(strings.Join(newLines, "\n") + "\n")}}
		diff := makeReplaceLineDiff(path, lines, newLines, 2)
		pack := ctxpack.Compile(src, diff, 64*1024)
		if pack.Complete || !strings.Contains(pack.Body, `form="full"`) {
			t.Fatalf("expected incomplete full preloaded body for non-Go file:\n%s", pack.Body)
		}
	})
	t.Run("unparsable Go counts parse fallback", func(t *testing.T) {
		path := "pkg/bad.go"
		src := fstest.MapFS{path: {Data: []byte("package p\nfunc broken( {\n\treturn 2\n}\n")}}
		diff := "diff --git a/pkg/bad.go b/pkg/bad.go\n--- a/pkg/bad.go\n+++ b/pkg/bad.go\n@@ -1,4 +1,4 @@\n package p\n func broken( {\n-\treturn 1\n+\treturn 2\n }\n"
		pack := ctxpack.Compile(src, diff, 64*1024)
		if pack.Complete || pack.Usage.ParseFallbacks != 1 || !strings.Contains(pack.Body, `form="hunk_window"`) {
			t.Fatalf("expected parse fallback hunk_window: complete=%t usage=%+v\n%s", pack.Complete, pack.Usage, pack.Body)
		}
	})
	t.Run("generated code signature summary only", func(t *testing.T) {
		path := "pkg/mock_a.go"
		lines := []string{
			"// Code generated by mockgen. DO NOT EDIT.",
			"package p",
			"",
			"func MockThing() int {",
			"\tSENTINEL_GENERATED_FULL_BODY()",
			"\treturn 2",
			"}",
		}
		newLines := slicesClone(lines)
		newLines[5] = "\treturn 3"
		src := fstest.MapFS{path: {Data: []byte(strings.Join(newLines, "\n") + "\n")}}
		diff := makeReplaceLineDiff(path, lines, newLines, 6)
		pack := ctxpack.Compile(src, diff, 64*1024)
		if strings.Contains(pack.Body, `form="full"`) {
			t.Fatalf("generated file must not emit R0 full scope:\n%s", pack.Body)
		}
		scope := scopeSection(pack.Body)
		if strings.Contains(scope, "SENTINEL_GENERATED_FULL_BODY") {
			t.Fatalf("generated full body leaked into R0 scope:\n%s", scope)
		}
		if !strings.Contains(pack.Body, `form="signature"`) || !strings.Contains(scope, "MockThing") {
			t.Fatalf("generated signature summary missing:\n%s", pack.Body)
		}
	})
	t.Run("missing snapshot file degrades to pointer and counts read fallback", func(t *testing.T) {
		diff := "diff --git a/pkg/missing.go b/pkg/missing.go\n--- a/pkg/missing.go\n+++ b/pkg/missing.go\n@@ -1,2 +1,2 @@\n package p\n-var X = 1\n+var X = 2\n"
		pack := ctxpack.Compile(fstest.MapFS{}, diff, 64*1024)
		if pack.Complete || pack.Usage.ReadFallbacks != 1 {
			t.Fatalf("expected read fallback: complete=%t usage=%+v body=\n%s", pack.Complete, pack.Usage, pack.Body)
		}
		if !strings.Contains(pack.Body, "read failed") {
			t.Fatalf("expected pointer for read failure:\n%s", pack.Body)
		}
	})
}

func scopeSection(body string) string {
	start := strings.Index(body, "<cr_scope")
	if start < 0 {
		return ""
	}
	end := strings.Index(body[start:], "</cr_scope>")
	if end < 0 {
		return body[start:]
	}
	return body[start : start+end+len("</cr_scope>")]
}

func slicesClone[T any](in []T) []T {
	out := make([]T, len(in))
	copy(out, in)
	return out
}

func TestCompileR1ErrorContractCallersFilterCompoundAndDeterminism(t *testing.T) {
	oldLines := []string{
		"package a",
		"",
		"import \"errors\"",
		"",
		"func Wrap(err error) error {",
		"\treturn err",
		"}",
		"",
		"func Unused() {}",
	}
	newLines := slicesClone(oldLines)
	newLines[5] = "\treturn errors.New(\"wrapped: \" + err.Error())"
	aPath := "pkg/a/a.go"
	src := fstest.MapFS{
		"go.mod": {Data: []byte("module example.com/m\n\ngo 1.24\n")},
		aPath:    {Data: []byte(strings.Join(newLines, "\n") + "\n")},
		"pkg/c/c.go": {Data: []byte(strings.Join([]string{
			"package c",
			"",
			"import \"example.com/m/pkg/a\"",
			"",
			"func run(err error) error {",
			"\tif wrapped := a.Wrap(err); wrapped != nil {",
			"\t\treturn wrapped",
			"\t}",
			"\treturn nil",
			"}",
		}, "\n") + "\n")},
		"pkg/other/other.go": {Data: []byte(strings.Join([]string{
			"package other",
			"",
			"func run(err error) error {",
			"\treturn Wrap(err)",
			"}",
		}, "\n") + "\n")},
	}
	diff := makeReplaceLineDiff(aPath, oldLines, newLines, 6)

	pack := ctxpack.Compile(src, diff, 32*1024)
	if !strings.Contains(pack.Body, `<cr_callers symbol="Wrap" change="error_contract"`) {
		t.Fatalf("expected error_contract callers block:\n%s", pack.Body)
	}
	if !strings.Contains(pack.Body, `path="pkg/c/c.go"`) || !strings.Contains(pack.Body, `in="run"`) {
		t.Fatalf("expected cross-package caller site:\n%s", pack.Body)
	}
	if strings.Contains(pack.Body, "pkg/other/other.go") {
		t.Fatalf("unimported same-name caller must be filtered:\n%s", pack.Body)
	}
	siteBlock := between(pack.Body, "<site ", "</site>")
	for _, want := range []string{"if wrapped := a.Wrap(err); wrapped != nil {", "\t\treturn wrapped", "\t}"} {
		if !strings.Contains(siteBlock, want) {
			t.Fatalf("caller slice missing whole if-block line %q:\n%s", want, siteBlock)
		}
	}
	again := ctxpack.Compile(src, diff, 32*1024)
	if again.Body != pack.Body {
		t.Fatal("R1 Compile must be deterministic")
	}
}

func TestCompileR1DeletedExportedSymbolAndFieldTagCallers(t *testing.T) {
	t.Run("deleted exported symbol lists callers", func(t *testing.T) {
		src := fstest.MapFS{
			"go.mod": {Data: []byte("module example.com/m\n\ngo 1.24\n")},
			"pkg/c/c.go": {Data: []byte(strings.Join([]string{
				"package c",
				"",
				"import \"example.com/m/pkg/a\"",
				"",
				"func use() {",
				"\ta.Old()",
				"}",
			}, "\n") + "\n")},
		}
		diff := "diff --git a/pkg/a/old.go b/pkg/a/old.go\ndeleted file mode 100644\nindex 1111111..0000000\n--- a/pkg/a/old.go\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-package a\n-func Old() {}\n"
		pack := ctxpack.Compile(src, diff, 32*1024)
		if !strings.Contains(pack.Body, `<cr_callers symbol="Old" change="deleted"`) {
			t.Fatalf("missing deleted-symbol callers:\n%s", pack.Body)
		}
		if !strings.Contains(pack.Body, `path="pkg/c/c.go"`) {
			t.Fatalf("missing deleted-symbol caller site:\n%s", pack.Body)
		}
	})
	t.Run("exported struct field tag change lists field callers", func(t *testing.T) {
		oldLines := []string{
			"package a",
			"",
			"type Config struct {",
			"\tName string `json:\"name\"`",
			"}",
		}
		newLines := slicesClone(oldLines)
		newLines[3] = "\tName string `json:\"n\"`"
		aPath := "pkg/a/a.go"
		src := fstest.MapFS{
			"go.mod": {Data: []byte("module example.com/m\n\ngo 1.24\n")},
			aPath:    {Data: []byte(strings.Join(newLines, "\n") + "\n")},
			"pkg/c/c.go": {Data: []byte(strings.Join([]string{
				"package c",
				"",
				"import \"example.com/m/pkg/a\"",
				"",
				"func use(cfg a.Config) string {",
				"\treturn cfg.Name",
				"}",
			}, "\n") + "\n")},
		}
		diff := makeReplaceLineDiff(aPath, oldLines, newLines, 4)
		pack := ctxpack.Compile(src, diff, 32*1024)
		if !strings.Contains(pack.Body, `<cr_callers symbol="Config.Name" change="field"`) {
			t.Fatalf("missing field caller block:\n%s", pack.Body)
		}
		if !strings.Contains(pack.Body, `path="pkg/c/c.go"`) || !strings.Contains(pack.Body, "cfg.Name") {
			t.Fatalf("missing field caller site:\n%s", pack.Body)
		}
	})
}

func TestCompileR1MethodPolymorphismAndPackagePointers(t *testing.T) {
	t.Run("method polymorphism annotation", func(t *testing.T) {
		oldLines := []string{
			"package a",
			"",
			"type Svc struct{}",
			"",
			"func (s *Svc) Close() error {",
			"\treturn nil",
			"}",
		}
		newLines := slicesClone(oldLines)
		newLines[5] = "\treturn errClose"
		aPath := "pkg/a/a.go"
		src := fstest.MapFS{
			"go.mod": {Data: []byte("module example.com/m\n\ngo 1.24\n")},
			aPath:    {Data: []byte("package a\n\ntype Svc struct{}\n\nvar errClose = error(nil)\n\nfunc (s *Svc) Close() error {\n\treturn errClose\n}\n")},
			"pkg/c/c.go": {Data: []byte(strings.Join([]string{
				"package c",
				"",
				"import \"example.com/m/pkg/a\"",
				"",
				"func use(s *a.Svc) error {",
				"\treturn s.Close()",
				"}",
			}, "\n") + "\n")},
		}
		// Rebuild diff against the final source lines.
		finalLines := splitTestLines(src[aPath].Data)
		old2 := slicesClone(finalLines)
		old2[8] = "\treturn nil"
		diff := makeReplaceLineDiff(aPath, old2, finalLines, 9)
		_ = oldLines
		_ = newLines
		pack := ctxpack.Compile(src, diff, 32*1024)
		if !strings.Contains(pack.Body, `symbol="(*Svc).Close"`) {
			t.Fatalf("missing method callers block:\n%s", pack.Body)
		}
		if !strings.Contains(pack.Body, "polymorphic: implementations not exhaustively resolved") {
			t.Fatalf("missing polymorphic annotation:\n%s", pack.Body)
		}
	})
	t.Run("Close with 200 sites aggregates package pointers", func(t *testing.T) {
		oldLines := []string{"package a", "", "func Close() error {", "\treturn nil", "}"}
		newLines := slicesClone(oldLines)
		newLines[3] = "\treturn errClose"
		aPath := "pkg/a/a.go"
		files := map[string]*fstest.MapFile{
			"go.mod":       {Data: []byte("module example.com/m\n\ngo 1.24\n")},
			aPath:          {Data: []byte(strings.Join(newLines, "\n") + "\n")},
			"pkg/a/err.go": {Data: []byte("package a\n\nvar errClose error\n")},
		}
		for i := range 200 {
			pkg := fmt.Sprintf("pkg/p%02d", i%8)
			p := fmt.Sprintf("%s/caller%03d.go", pkg, i)
			files[p] = &fstest.MapFile{Data: []byte(fmt.Sprintf("package p%02d\n\nimport \"example.com/m/pkg/a\"\n\nfunc use%d() error {\n\treturn a.Close()\n}\n", i%8, i))}
		}
		diff := makeReplaceLineDiff(aPath, oldLines, newLines, 4)
		pack := ctxpack.Compile(fstest.MapFS(files), diff, 4096)
		if pack.Complete {
			t.Fatalf("expected incomplete pack with folded callers")
		}
		if !strings.Contains(pack.Body, "sites not expanded; by package:") {
			t.Fatalf("missing package-aggregated caller pointer:\n%s", pack.Body)
		}
		if !strings.Contains(pack.Body, "<cr_callers symbol=\"Close\" change=\"error_contract\"") {
			t.Fatalf("missing callers block:\n%s", pack.Body)
		}
		if strings.Count(pack.Body, "<site ") >= 200 {
			t.Fatalf("expected budget to fold some call sites, got all 200")
		}
		if eff := diffpack.EffectivePromptBytes(pack.Body); eff > 4096 {
			t.Fatalf("body effective bytes=%d > 4096", eff)
		}
		if pack.Usage.R1Bytes == 0 || pack.Usage.Unexpanded == 0 {
			t.Fatalf("unexpected usage: %+v", pack.Usage)
		}
	})
}

func splitTestLines(data []byte) []string {
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func between(s, startMarker, endMarker string) string {
	i := strings.Index(s, startMarker)
	if i < 0 {
		return ""
	}
	rest := s[i:]
	j := strings.Index(rest, endMarker)
	if j < 0 {
		return rest
	}
	return rest[:j+len(endMarker)]
}

func TestCompileNeedsSplitWhenFloorsExceedBudget(t *testing.T) {
	makeFile := func(name string) (string, string) {
		lines := make([]string, 0, 110)
		lines = append(lines, "package p", "", "var x int", "", "func work() int {")
		for i := range 100 {
			lines = append(lines, fmt.Sprintf("\tx += %d", i))
		}
		lines = append(lines, "\treturn x", "}")
		newLines := slicesClone(lines)
		newLines[55] = "\tx += 99999"
		path := "pkg/" + name + ".go"
		diff := makeReplaceLineDiff(path, lines, newLines, 56)
		return diff, strings.Join(newLines, "\n") + "\n"
	}
	diffA, srcA := makeFile("a")
	diffB, srcB := makeFile("b")
	src := fstest.MapFS{
		"pkg/a.go": {Data: []byte(srcA)},
		"pkg/b.go": {Data: []byte(srcB)},
	}
	pack := ctxpack.Compile(src, diffA+diffB, 1800)
	if !pack.NeedsSplit {
		t.Fatalf("expected NeedsSplit when floors exceed budget, got complete=%t body=\n%s", pack.Complete, pack.Body)
	}
	if pack.Complete {
		t.Fatal("NeedsSplit pack must not be Complete")
	}
}

func TestCompileReviewRegressionFixes(t *testing.T) {
	t.Run("one-line body edit is body upgrade not signature contract", func(t *testing.T) {
		oldLines := []string{"package a", "func A() int { return 1 }"}
		newLines := slicesClone(oldLines)
		newLines[1] = "func A() int { return 2 }"
		aPath := "pkg/a/a.go"
		src := fstest.MapFS{
			"go.mod":     {Data: []byte("module example.com/m\n\ngo 1.24\n")},
			aPath:        {Data: []byte(strings.Join(newLines, "\n") + "\n")},
			"pkg/c/c.go": {Data: []byte("package c\n\nimport \"example.com/m/pkg/a\"\n\nfunc use() int { return a.A() }\n")},
		}
		pack := ctxpack.Compile(src, makeReplaceLineDiff(aPath, oldLines, newLines, 2), 32*1024)
		if strings.Contains(pack.Body, `change="signature"`) {
			t.Fatalf("one-line body edit must not be classified as signature change:\n%s", pack.Body)
		}
		if !strings.Contains(pack.Body, `change="body"`) {
			t.Fatalf("one-line body edit should be ordinary body upgrade:\n%s", pack.Body)
		}
	})

	t.Run("adjacent error-returning function context is not a contract change", func(t *testing.T) {
		oldLines := []string{
			"package a",
			"",
			"func A() error {",
			"\treturn nil",
			"}",
			"",
			"func B() error {",
			"\treturn nil",
			"}",
		}
		newLines := slicesClone(oldLines)
		newLines[3] = "\treturn error(nil)"
		aPath := "pkg/a/a.go"
		src := fstest.MapFS{
			"go.mod":     {Data: []byte("module example.com/m\n\ngo 1.24\n")},
			aPath:        {Data: []byte(strings.Join(newLines, "\n") + "\n")},
			"pkg/c/c.go": {Data: []byte("package c\n\nimport \"example.com/m/pkg/a\"\n\nfunc use() error { _ = a.A(); return a.B() }\n")},
		}
		pack := ctxpack.Compile(src, makeReplaceLineDiff(aPath, oldLines, newLines, 4), 32*1024)
		if !strings.Contains(pack.Body, `<cr_callers symbol="A" change="error_contract"`) {
			t.Fatalf("changed A should be error_contract:\n%s", pack.Body)
		}
		if strings.Contains(pack.Body, `<cr_callers symbol="B"`) {
			t.Fatalf("untouched adjacent B must not inherit contract change:\n%s", pack.Body)
		}
	})

	t.Run("grouped const block renders R0 scope for block", func(t *testing.T) {
		oldLines := []string{"package p", "", "const (", "\tA = 1", "\tB = 2", ")"}
		newLines := slicesClone(oldLines)
		newLines[3] = "\tA = 10"
		path := "pkg/c.go"
		src := fstest.MapFS{path: {Data: []byte(strings.Join(newLines, "\n") + "\n")}}
		pack := ctxpack.Compile(src, makeReplaceLineDiff(path, oldLines, newLines, 4), 32*1024)
		scope := scopeSection(pack.Body)
		for _, want := range []string{"const (", "A = 10", "B = 2"} {
			if !strings.Contains(scope, want) {
				t.Fatalf("grouped const scope missing %q:\n%s", want, scope)
			}
		}
	})

	t.Run("multi-file diff over budget requests split", func(t *testing.T) {
		mk := func(name string) (string, string) {
			oldLines := make([]string, 0, 45)
			oldLines = append(oldLines, "package p", "", "func work() int {")
			for i := range 40 {
				oldLines = append(oldLines, fmt.Sprintf("\tx += %d", i))
			}
			oldLines = append(oldLines, "\treturn x", "}")
			newLines := slicesClone(oldLines)
			newLines[20] = "\tx += 999"
			path := "pkg/" + name + ".go"
			return makeReplaceLineDiff(path, oldLines, newLines, 21), strings.Join(newLines, "\n") + "\n"
		}
		diffA, srcA := mk("a")
		diffB, srcB := mk("b")
		src := fstest.MapFS{"pkg/a.go": {Data: []byte(srcA)}, "pkg/b.go": {Data: []byte(srcB)}}
		pack := ctxpack.Compile(src, diffA+diffB, 80)
		if !pack.NeedsSplit {
			t.Fatalf("expected NeedsSplit for multi-file diff over budget, got complete=%t body=%s", pack.Complete, pack.Body)
		}
	})
}
