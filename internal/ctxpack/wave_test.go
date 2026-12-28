package ctxpack_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
)

func TestChangedSymbolIndexRiskOrderingAndDeterminism(t *testing.T) {
	sigOld := []string{
		"package a",
		"",
		"func Sig(x int) int {",
		"\treturn 1",
		"}",
	}
	sigNew := slicesClone(sigOld)
	sigNew[2] = "func Sig(x int, y int) int {"
	errOld := []string{
		"package b",
		"",
		"func Err() error {",
		"\treturn nil",
		"}",
	}
	errNew := slicesClone(errOld)
	errNew[3] = "\treturn errBoom"
	fieldOld := []string{
		"package c",
		"",
		"type Config struct {",
		"\tName string `json:\"name\"`",
		"}",
	}
	fieldNew := slicesClone(fieldOld)
	fieldNew[3] = "\tName string `json:\"n\"`"
	bodyOld := []string{
		"package z",
		"",
		"func Keep() int {",
		"\treturn 1",
		"}",
	}
	bodyNew := slicesClone(bodyOld)
	bodyNew[3] = "\treturn 2"
	hiddenOld := []string{
		"package z",
		"",
		"func keep() int {",
		"\treturn 1",
		"}",
	}
	hiddenNew := slicesClone(hiddenOld)
	hiddenNew[3] = "\treturn 2"
	addedSrc := "package a\n\nfunc Added() {}\n"
	docOld := []string{"# Doc", "old"}
	docNew := []string{"# Doc", "new"}

	src := fstest.MapFS{
		"pkg/a/sig.go":    {Data: []byte(strings.Join(sigNew, "\n") + "\n")},
		"pkg/b/err.go":    {Data: []byte(strings.Join(errNew, "\n") + "\n")},
		"pkg/c/config.go": {Data: []byte(strings.Join(fieldNew, "\n") + "\n")},
		"pkg/z/body.go":   {Data: []byte(strings.Join(bodyNew, "\n") + "\n")},
		"pkg/z/hidden.go": {Data: []byte(strings.Join(hiddenNew, "\n") + "\n")},
		"pkg/a/added.go":  {Data: []byte(addedSrc)},
		"docs/x.md":       {Data: []byte(strings.Join(docNew, "\n") + "\n")},
	}
	deletedDiff := "diff --git a/pkg/del/del.go b/pkg/del/del.go\n" +
		"deleted file mode 100644\n" +
		"--- a/pkg/del/del.go\n+++ /dev/null\n" +
		"@@ -1,2 +0,0 @@\n" +
		"-package del\n" +
		"-func Gone() {}\n"
	addedDiff := "diff --git a/pkg/a/added.go b/pkg/a/added.go\n" +
		"new file mode 100644\n" +
		"--- /dev/null\n+++ b/pkg/a/added.go\n" +
		"@@ -0,0 +1,3 @@\n" +
		"+package a\n+\n+func Added() {}\n"
	netDiff := deletedDiff + addedDiff +
		makeReplaceLineDiff("pkg/a/sig.go", sigOld, sigNew, 3) +
		makeReplaceLineDiff("pkg/b/err.go", errOld, errNew, 4) +
		makeReplaceLineDiff("pkg/c/config.go", fieldOld, fieldNew, 4) +
		makeReplaceLineDiff("pkg/z/body.go", bodyOld, bodyNew, 4) +
		makeReplaceLineDiff("pkg/z/hidden.go", hiddenOld, hiddenNew, 4) +
		makeReplaceLineDiff("docs/x.md", docOld, docNew, 2)

	entries := ctxpack.ChangedSymbolIndex(src, netDiff)
	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		got = append(got, fmt.Sprintf("%d|%s|%d|%s|%s", entry.Risk, entry.Path, entry.Line, entry.Symbol, entry.Change))
	}
	want := []string{
		"0|pkg/del/del.go|2|Gone|deleted",
		"1|pkg/a/sig.go|3|Sig|signature",
		"1|pkg/b/err.go|3|Err|error_contract",
		"1|pkg/c/config.go|4|Config.Name|field",
		"2|pkg/a/added.go|3|Added|added",
		"2|pkg/z/body.go|3|Keep|body",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("index order = %#v, want %#v", got, want)
	}

	again := ctxpack.ChangedSymbolIndex(src, netDiff)
	if !reflect.DeepEqual(entries, again) {
		t.Fatal("ChangedSymbolIndex must be deterministic for identical inputs")
	}
	body, omitted := ctxpack.RenderChangedSymbolIndex(entries, 0)
	bodyAgain, omittedAgain := ctxpack.RenderChangedSymbolIndex(again, 0)
	if body != bodyAgain || omitted != 0 || omittedAgain != 0 {
		t.Fatalf("rendered index must be byte-identical, omitted=%d/%d", omitted, omittedAgain)
	}
	if strings.Count(body, "\n") != len(want) {
		t.Fatalf("expected one single line per entry:\n%s", body)
	}
	if !strings.Contains(body, "- pkg/c/config.go:4 Config.Name [field]\n") {
		t.Fatalf("rendered index missing field entry:\n%s", body)
	}

	capped, cappedOmitted := ctxpack.RenderChangedSymbolIndex(entries, 120)
	if cappedOmitted == 0 {
		t.Fatalf("expected budget truncation to omit entries, body:\n%s", capped)
	}
	if len(capped) > 120 || diffpack.EffectivePromptBytes(capped) > 120 {
		t.Fatalf("capped index exceeds budget: raw=%d eff=%d", len(capped), diffpack.EffectivePromptBytes(capped))
	}
	if !strings.Contains(capped, "pkg/del/del.go:2 Gone [deleted]") {
		t.Fatalf("risk-first entry must survive truncation:\n%s", capped)
	}
	if !strings.Contains(capped, fmt.Sprintf("%d more changed symbols omitted", cappedOmitted)) {
		t.Fatalf("missing omitted count in truncated index:\n%s", capped)
	}
}

func TestLookupSymbolDegradesSafely(t *testing.T) {
	src := fstest.MapFS{
		"pkg/a/a.go": {Data: []byte(strings.Join([]string{
			"package a",
			"",
			"import \"errors\"",
			"",
			"type Svc struct {",
			"\tName string",
			"}",
			"",
			"func Wrap() error {",
			"\treturn errors.New(\"x\")",
			"}",
			"",
			"func (s *Svc) Handle() error {",
			"\treturn nil",
			"}",
		}, "\n") + "\n")},
		"README.md":      {Data: []byte("hello\n")},
		"pkg/bad/bad.go": {Data: []byte("package bad\n\nfunc Broken( {\n")},
	}
	cases := []struct {
		path   string
		line   int
		symbol string
		name   string
		kind   string
	}{
		{"pkg/a/a.go", 10, "Wrap", "Wrap", "func"},
		{"pkg/a/a.go", 6, "Svc", "Svc", "type"},
		{"pkg/a/a.go", 14, "(*Svc).Handle", "Handle", "method"},
	}
	for _, tc := range cases {
		ref, ok := ctxpack.LookupSymbol(src, tc.path, tc.line)
		if !ok {
			t.Fatalf("LookupSymbol(%s:%d) not found", tc.path, tc.line)
		}
		if ref.Symbol != tc.symbol || ref.Name != tc.name || ref.Kind != tc.kind {
			t.Fatalf("LookupSymbol(%s:%d) = %+v", tc.path, tc.line, ref)
		}
	}
	method, ok := ctxpack.LookupSymbolAt(src, "pkg/a/a.go:13..15")
	if !ok || method.Symbol != "(*Svc).Handle" || method.Receiver != "*Svc" {
		t.Fatalf("LookupSymbolAt range = %+v ok=%v", method, ok)
	}
	for _, tc := range []struct {
		path string
		line int
	}{
		{"pkg/a/a.go", 2},
		{"README.md", 1},
		{"pkg/bad/bad.go", 1},
		{"pkg/missing/missing.go", 1},
	} {
		if ref, ok := ctxpack.LookupSymbol(src, tc.path, tc.line); ok {
			t.Fatalf("LookupSymbol(%s:%d) unexpectedly returned %+v", tc.path, tc.line, ref)
		}
	}
	if _, ok := ctxpack.LookupSymbolAt(src, "not-a-location"); ok {
		t.Fatal("invalid anchor must degrade to ok=false")
	}
}

func TestWaveCallEdgesImportFilteringAndDeterminism(t *testing.T) {
	oldLines := []string{
		"package a",
		"",
		"import \"errors\"",
		"",
		"func Wrap(err error) error {",
		"\treturn err",
		"}",
	}
	newLines := slicesClone(oldLines)
	newLines[5] = "\treturn errors.New(\"wrapped: \" + err.Error())"
	src := fstest.MapFS{
		"go.mod":        {Data: []byte("module example.com/m\n\ngo 1.24\n")},
		"pkg/a/a.go":    {Data: []byte(strings.Join(newLines, "\n") + "\n")},
		"pkg/a/same.go": {Data: []byte("package a\n\nfunc local() error {\n\treturn Wrap(nil)\n}\n")},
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
		"pkg/other/other.go": {Data: []byte("package other\n\nfunc run(err error) error {\n\treturn Wrap(err)\n}\n")},
	}
	diff := makeReplaceLineDiff("pkg/a/a.go", oldLines, newLines, 6)

	edges := ctxpack.WaveCallEdges(src, diff)
	if len(edges) != 1 {
		t.Fatalf("WaveCallEdges count = %d, want 1: %+v", len(edges), edges)
	}
	edge := edges[0]
	if edge.Symbol != "Wrap" || edge.ChangeKind != "error_contract" || edge.Risk != 1 {
		t.Fatalf("unexpected edge: %+v", edge)
	}
	if edge.DefPath != "pkg/a/a.go" || edge.DefDir != "pkg/a" {
		t.Fatalf("unexpected edge definition: %+v", edge)
	}
	cross := edge.CrossPackageSites()
	if len(cross) != 1 || cross[0].Path != "pkg/c/c.go" || cross[0].Function != "run" {
		t.Fatalf("unexpected cross-package sites: %+v", cross)
	}
	if !cross[0].CrossPackage || !strings.Contains(cross[0].Body, "a.Wrap(err)") {
		t.Fatalf("cross-package site body missing call:\n%s", cross[0].Body)
	}
	for _, site := range edge.Sites {
		if site.Path == "pkg/other/other.go" {
			t.Fatalf("unimported same-name caller leaked into edges: %+v", site)
		}
	}
	if len(edge.Sites) != 2 {
		t.Fatalf("expected same-package and cross-package sites, got %+v", edge.Sites)
	}
	again := ctxpack.WaveCallEdges(src, diff)
	if !reflect.DeepEqual(edges, again) {
		t.Fatal("WaveCallEdges must be deterministic")
	}
}

func TestExtractR0SnippetFullScopeWindowAndDegrade(t *testing.T) {
	t.Run("full enclosing function scope with diff markers", func(t *testing.T) {
		oldLines := []string{
			"package p",
			"",
			"func Work() int {",
			"\ttotal := 0",
			"\tfor i := range 3 {",
			"\t\ttotal += i",
			"\t}",
			"\treturn 0",
			"}",
		}
		newLines := slicesClone(oldLines)
		newLines[7] = "\treturn total"
		path := "pkg/p.go"
		src := fstest.MapFS{path: {Data: []byte(strings.Join(newLines, "\n") + "\n")}}
		diff := makeReplaceLineDiff(path, oldLines, newLines, 8)

		snippet := ctxpack.ExtractR0Snippet(src, diff, path, 6, 6, 4096)
		if snippet.Form != ctxpack.R0FormFull || snippet.Truncated {
			t.Fatalf("expected full scope, got form=%q truncated=%v", snippet.Form, snippet.Truncated)
		}
		if snippet.ScopeStart != 3 || snippet.ScopeEnd != 9 || snippet.Symbol != "Work" {
			t.Fatalf("unexpected scope metadata: %+v", snippet)
		}
		for _, want := range []string{"func Work() int {", "\tfor i := range 3 {", "- \treturn 0", "+ \treturn total"} {
			if !strings.Contains(snippet.Body, want) {
				t.Errorf("full scope missing %q:\n%s", want, snippet.Body)
			}
		}
		at := ctxpack.ExtractR0SnippetAt(src, diff, "pkg/p.go:6..7", 4096)
		if at.Form != ctxpack.R0FormFull || at.Body != snippet.Body {
			t.Fatalf("ExtractR0SnippetAt mismatch: %+v", at)
		}
		if again := ctxpack.ExtractR0Snippet(src, diff, path, 6, 6, 4096); again.Body != snippet.Body {
			t.Fatal("ExtractR0Snippet must be deterministic")
		}
	})

	t.Run("budget degrades to changed hunk window with line numbers", func(t *testing.T) {
		oldLines, newLines := makeLongFunctionDiff(100, 55)
		path := "pkg/work.go"
		src := fstest.MapFS{path: {Data: []byte(strings.Join(newLines, "\n") + "\n")}}
		diff := makeReplaceLineDiff(path, oldLines, newLines, 55)
		snippet := ctxpack.ExtractR0Snippet(src, diff, path, 55, 55, 1500)
		if snippet.Form != ctxpack.R0FormWindow {
			t.Fatalf("expected hunk_window form, got %q", snippet.Form)
		}
		if snippet.Truncated {
			t.Fatalf("expected non-truncated window at budget 1500, body=%d bytes", len(snippet.Body))
		}
		assertSnippetBudget(t, snippet.Body, 1500)
		assertContainsR0Markers(t, snippet.Body)
		if strings.Contains(snippet.Body, "   6   ") {
			t.Fatalf("window should not include unchanged far-away function lines:\n%s", snippet.Body)
		}
	})

	t.Run("over-budget window trims deterministically", func(t *testing.T) {
		oldLines, newLines := makeLongFunctionDiff(180, 7)
		path := "pkg/giant.go"
		src := fstest.MapFS{path: {Data: []byte(strings.Join(newLines, "\n") + "\n")}}
		diff := makeReplaceLineDiff(path, oldLines, newLines, 7)
		snippet := ctxpack.ExtractR0Snippet(src, diff, path, 7, 7, 512)
		if snippet.Form != ctxpack.R0FormWindow || !snippet.Truncated {
			t.Fatalf("expected truncated window, got form=%q truncated=%v", snippet.Form, snippet.Truncated)
		}
		assertSnippetBudget(t, snippet.Body, 512)
		assertContainsR0Markers(t, snippet.Body)
		again := ctxpack.ExtractR0Snippet(src, diff, path, 7, 7, 512)
		if again.Body != snippet.Body {
			t.Fatal("trimmed R0 snippet must be deterministic")
		}
	})

	t.Run("non-go and unparseable go degrade to diff window", func(t *testing.T) {
		textOld := []string{"alpha", "old", "omega"}
		textNew := []string{"alpha", "new", "omega"}
		badOld := []string{"package bad", "", "func Broken( {", "\treturn 1", "}"}
		badNew := slicesClone(badOld)
		badNew[3] = "\treturn 2"
		src := fstest.MapFS{
			"docs/notes.txt": {Data: []byte(strings.Join(textNew, "\n") + "\n")},
			"pkg/bad/bad.go": {Data: []byte(strings.Join(badNew, "\n") + "\n")},
		}
		textDiff := makeReplaceLineDiff("docs/notes.txt", textOld, textNew, 2)
		textSnippet := ctxpack.ExtractR0Snippet(src, textDiff, "docs/notes.txt", 1, 3, 4096)
		if textSnippet.Form != ctxpack.R0FormWindow {
			t.Fatalf("non-go form = %q", textSnippet.Form)
		}
		for _, want := range []string{"alpha", "- old", "+ new", "omega"} {
			if !strings.Contains(textSnippet.Body, want) {
				t.Errorf("non-go window missing %q:\n%s", want, textSnippet.Body)
			}
		}
		badDiff := makeReplaceLineDiff("pkg/bad/bad.go", badOld, badNew, 4)
		badSnippet := ctxpack.ExtractR0Snippet(src, badDiff, "pkg/bad/bad.go", 4, 4, 4096)
		if badSnippet.Form != ctxpack.R0FormWindow {
			t.Fatalf("unparseable go form = %q", badSnippet.Form)
		}
		assertContainsR0Markers(t, badSnippet.Body)
	})

	t.Run("tiny budget, missing file, and invalid anchor stay bounded", func(t *testing.T) {
		oldLines := []string{"package p", "", "func F() int {", "\treturn 1", "}"}
		newLines := slicesClone(oldLines)
		newLines[3] = "\treturn 2"
		src := fstest.MapFS{"pkg/f.go": {Data: []byte(strings.Join(newLines, "\n") + "\n")}}
		diff := makeReplaceLineDiff("pkg/f.go", oldLines, newLines, 4)
		tiny := ctxpack.ExtractR0Snippet(src, diff, "pkg/f.go", 4, 4, 12)
		assertSnippetBudget(t, tiny.Body, 12)
		missing := ctxpack.ExtractR0Snippet(src, diff, "pkg/missing.go", 1, 1, 1024)
		if missing.Form != ctxpack.R0FormUnavailable || missing.Body != "" {
			t.Fatalf("missing file should degrade safely: %+v", missing)
		}
		invalid := ctxpack.ExtractR0SnippetAt(src, diff, "bad-anchor", 1024)
		if invalid.Form != ctxpack.R0FormUnavailable {
			t.Fatalf("invalid anchor should degrade safely: %+v", invalid)
		}
	})
}

func TestExtractR0SnippetDeletedFileFallback(t *testing.T) {
	t.Run("deleted go file renders full old scope with deleted markers", func(t *testing.T) {
		oldLines := []string{
			"package del",
			"",
			"func Gone() int {",
			"\treturn 1",
			"}",
		}
		path := "pkg/del/del.go"
		diff := makeDeletedFileDiff(path, oldLines)
		src := fstest.MapFS{}
		snippet := ctxpack.ExtractR0Snippet(src, diff, path, 4, 4, 4096)
		if snippet.Form != ctxpack.R0FormFull || snippet.Truncated {
			t.Fatalf("deleted go file should render full scope, got form=%q truncated=%v body=\n%s", snippet.Form, snippet.Truncated, snippet.Body)
		}
		if snippet.AnchorStart != 4 || snippet.AnchorEnd != 4 {
			t.Fatalf("unexpected anchor range: %+v", snippet)
		}
		if snippet.ScopeStart != 3 || snippet.ScopeEnd != 5 || snippet.Symbol != "Gone" {
			t.Fatalf("unexpected scope metadata: %+v", snippet)
		}
		for _, want := range []string{
			"   3 - func Gone() int {",
			"   4 - \treturn 1",
			"   5 - }",
		} {
			if !strings.Contains(snippet.Body, want) {
				t.Errorf("deleted full scope missing %q:\n%s", want, snippet.Body)
			}
		}
		if strings.Contains(snippet.Body, " + ") {
			t.Fatalf("deleted file snippet must not contain + markers:\n%s", snippet.Body)
		}
		at := ctxpack.ExtractR0SnippetAt(src, diff, path+":4..4", 4096)
		if at.Form != ctxpack.R0FormFull || at.Body != snippet.Body {
			t.Fatalf("ExtractR0SnippetAt mismatch: %+v", at)
		}
	})

	t.Run("deleted non-go file degrades to hunk window", func(t *testing.T) {
		oldLines := []string{"alpha", "old", "omega"}
		path := "docs/removed.txt"
		diff := makeDeletedFileDiff(path, oldLines)
		snippet := ctxpack.ExtractR0Snippet(fstest.MapFS{}, diff, path, 1, 3, 4096)
		if snippet.Form != ctxpack.R0FormWindow || snippet.Truncated {
			t.Fatalf("deleted non-go file should degrade to window, got form=%q truncated=%v body=\n%s", snippet.Form, snippet.Truncated, snippet.Body)
		}
		for _, want := range []string{
			"   1 - alpha",
			"   2 - old",
			"   3 - omega",
		} {
			if !strings.Contains(snippet.Body, want) {
				t.Errorf("deleted window missing %q:\n%s", want, snippet.Body)
			}
		}
	})

	t.Run("deleted go file over budget trims deterministically", func(t *testing.T) {
		oldLines, _ := makeLongFunctionDiff(180, 7)
		path := "pkg/giant.go"
		diff := makeDeletedFileDiff(path, oldLines)
		snippet := ctxpack.ExtractR0Snippet(fstest.MapFS{}, diff, path, 7, 7, 512)
		if snippet.Form != ctxpack.R0FormWindow || !snippet.Truncated {
			t.Fatalf("expected truncated deleted window, got form=%q truncated=%v", snippet.Form, snippet.Truncated)
		}
		assertSnippetBudget(t, snippet.Body, 512)
		if !strings.Contains(snippet.Body, " - ") || strings.Contains(snippet.Body, " + ") {
			t.Fatalf("deleted snippet missing deleted markers:\n%s", snippet.Body)
		}
		again := ctxpack.ExtractR0Snippet(fstest.MapFS{}, diff, path, 7, 7, 512)
		if again.Body != snippet.Body {
			t.Fatal("trimmed deleted R0 snippet must be deterministic")
		}
	})

	t.Run("non-deleted unreadable file stays unavailable", func(t *testing.T) {
		oldLines := []string{"package p", "", "func F() int {", "\treturn 1", "}"}
		newLines := slicesClone(oldLines)
		newLines[3] = "\treturn 2"
		path := "pkg/missing.go"
		diff := makeReplaceLineDiff(path, oldLines, newLines, 4)
		snippet := ctxpack.ExtractR0Snippet(fstest.MapFS{}, diff, path, 4, 4, 4096)
		if snippet.Form != ctxpack.R0FormUnavailable || snippet.Body != "" {
			t.Fatalf("non-deleted unreadable file must remain unavailable: %+v", snippet)
		}
	})
}

func makeDeletedFileDiff(path string, oldLines []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\ndeleted file mode 100644\n--- a/%s\n+++ /dev/null\n@@ -1,%d +0,0 @@\n", path, path, path, len(oldLines))
	for _, line := range oldLines {
		fmt.Fprintf(&b, "-%s\n", line)
	}
	return b.String()
}

func makeLongFunctionDiff(bodyLines, changedLine int) (oldLines, newLines []string) {
	oldLines = append(oldLines, "package p", "", "var x int", "", "func work() int {")
	for i := range bodyLines {
		oldLines = append(oldLines, fmt.Sprintf("\tx += %d", i))
	}
	oldLines = append(oldLines, "\treturn x", "}")
	newLines = slicesClone(oldLines)
	if changedLine >= 1 && changedLine <= len(oldLines) {
		newLines[changedLine-1] = fmt.Sprintf("\tx += %d", 900000+changedLine)
	}
	return oldLines, newLines
}

func assertSnippetBudget(t *testing.T, body string, budget int) {
	t.Helper()
	if len(body) > budget || diffpack.EffectivePromptBytes(body) > budget {
		t.Fatalf("snippet exceeds budget %d: raw=%d eff=%d", budget, len(body), diffpack.EffectivePromptBytes(body))
	}
}

func assertContainsR0Markers(t *testing.T, body string) {
	t.Helper()
	if !strings.Contains(body, "- \t") || !strings.Contains(body, "+ \t") {
		t.Fatalf("snippet missing -/+ diff markers:\n%s", body)
	}
	if !strings.Contains(body, "   ") {
		t.Fatalf("snippet missing line number prefix:\n%s", body)
	}
}
