package ctxpack_test

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/ctxpack"
)

func TestCompileSelfContainedArtifactsComplete(t *testing.T) {
	kb := 1024
	tests := []struct {
		name string
		path string
		old  []string
		new  []string
	}{
		{
			name: "markdown modified",
			path: "docs/guide.md",
			old:  []string{"# Guide", "", "SENTINEL_MD_FULL_BODY", "Old line."},
			new:  []string{"# Guide", "", "SENTINEL_MD_FULL_BODY", "New line."},
		},
		{
			name: "yaml modified",
			path: "config/app.yaml",
			old:  []string{"name: demo", "nested:", "  SENTINEL_YAML_FULL_BODY: true", "  enabled: false"},
			new:  []string{"name: demo", "nested:", "  SENTINEL_YAML_FULL_BODY: true", "  enabled: true"},
		},
		{
			name: "json modified",
			path: "config/app.json",
			old:  []string{"{", "  \"name\": \"demo\",", "  \"SENTINEL_JSON_FULL_BODY\": true,", "  \"v\": 1", "}"},
			new:  []string{"{", "  \"name\": \"demo\",", "  \"SENTINEL_JSON_FULL_BODY\": true,", "  \"v\": 2", "}"},
		},
		{
			name: "manifest modified",
			path: "go.mod",
			old:  []string{"module example.com/m", "", "// SENTINEL_MANIFEST_FULL_BODY", "go 1.24"},
			new:  []string{"module example.com/m", "", "// SENTINEL_MANIFEST_FULL_BODY", "go 1.25"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src := fstest.MapFS{tc.path: {Data: []byte(strings.Join(tc.new, "\n") + "\n")}}
			diff := makeReplaceLineDiff(tc.path, tc.old, tc.new, len(tc.new))
			pack := ctxpack.Compile(src, diff, 64*kb)
			if !pack.Complete {
				t.Fatalf("expected Complete=true for full self-contained artifact: usage=%+v\n%s", pack.Usage, pack.Body)
			}
			if !strings.Contains(pack.Body, `<cr_shard_context complete="true">`) {
				t.Fatalf("pack missing complete=true marker:\n%s", pack.Body)
			}
			if !strings.Contains(pack.Body, `form="full"`) {
				t.Fatalf("pack missing full scope:\n%s", pack.Body)
			}
			sentinel := strings.TrimSpace(tc.new[2])
			if !strings.Contains(pack.Body, sentinel) {
				t.Fatalf("full body sentinel %q missing:\n%s", sentinel, pack.Body)
			}
			if strings.Contains(pack.Body, "<cr_unexpanded>") {
				t.Fatalf("complete artifact pack must not contain unexpanded pointers:\n%s", pack.Body)
			}
		})
	}
}

func TestCompileNonASTSourcePreloadsFullBodyButStaysIncomplete(t *testing.T) {
	t.Run("modified TypeScript preloads full body", func(t *testing.T) {
		old := []string{
			"// SENTINEL_TS_FULL_BODY",
			"export function run() {",
			"\treturn 1",
			"}",
			"export function helper() { return 2 }",
			"export function other() { return 3 }",
			"export function extra() { return 4 }",
			"export function more() { return 5 }",
			"export function tail() { return 6 }",
			"export function changed() { return 7 }",
		}
		newLines := slicesClone(old)
		newLines[9] = "export function changed() { return 8 }"
		path := "web/app.ts"
		src := fstest.MapFS{path: {Data: []byte(strings.Join(newLines, "\n") + "\n")}}
		diff := makeReplaceLineDiff(path, old, newLines, 10)
		if strings.Contains(diff, "SENTINEL_TS_FULL_BODY") {
			t.Fatalf("fixture diff unexpectedly contains remote sentinel:\n%s", diff)
		}
		pack := ctxpack.Compile(src, diff, 64*1024)
		if pack.Complete {
			t.Fatalf("non-AST source must always fail closed to Complete=false:\n%s", pack.Body)
		}
		if !strings.Contains(pack.Body, `<cr_shard_context complete="false">`) {
			t.Fatalf("expected complete=false:\n%s", pack.Body)
		}
		if !strings.Contains(pack.Body, `form="full"`) || !strings.Contains(pack.Body, "SENTINEL_TS_FULL_BODY") {
			t.Fatalf("non-AST source must preload full body when within budget:\n%s", pack.Body)
		}
	})

	t.Run("added Python preloads full body", func(t *testing.T) {
		path := "py/api/view.py"
		content := "def handle():\n    # SENTINEL_PY_FULL_BODY\n    return 1\n"
		src := fstest.MapFS{path: {Data: []byte(content)}}
		diff := spec22NewFileDiff(path, content)
		pack := ctxpack.Compile(src, diff, 64*1024)
		if pack.Complete {
			t.Fatalf("added non-AST source must fail closed to Complete=false:\n%s", pack.Body)
		}
		if !strings.Contains(pack.Body, `form="full"`) || !strings.Contains(pack.Body, "SENTINEL_PY_FULL_BODY") {
			t.Fatalf("added non-AST source must preload full body:\n%s", pack.Body)
		}
	})
}

func TestCompileAddedGoFileCompletenessUsesRepoStaticSymbolIndex(t *testing.T) {
	newPath := "pkg/a/a.go"
	newSrc := "package a\n\nfunc ExportedValue() int { return 1 }\n"
	newDiff := spec22NewFileDiff(newPath, newSrc)

	t.Run("no external references is Complete=true", func(t *testing.T) {
		src := fstest.MapFS{
			"go.mod":     {Data: []byte("module example.com/m\n\ngo 1.24\n")},
			newPath:      {Data: []byte(newSrc)},
			"pkg/a/b.go": {Data: []byte("package a\n\nfunc internalOnly() int { return 2 }\n")},
		}
		pack := ctxpack.Compile(src, newDiff, 64*1024)
		if !pack.Complete {
			t.Fatalf("new Go file without external refs should be Complete=true: usage=%+v\n%s", pack.Usage, pack.Body)
		}
		if !strings.Contains(pack.Body, `form="full"`) {
			t.Fatalf("new Go file must inline full body:\n%s", pack.Body)
		}
	})

	t.Run("untouched external caller fails closed", func(t *testing.T) {
		src := fstest.MapFS{
			"go.mod": {Data: []byte("module example.com/m\n\ngo 1.24\n")},
			newPath:  {Data: []byte(newSrc)},
			"pkg/b/b.go": {Data: []byte(strings.Join([]string{
				"package b",
				"",
				"import \"example.com/m/pkg/a\"",
				"",
				"func Use() int { return a.ExportedValue() }",
			}, "\n") + "\n")},
		}
		pack := ctxpack.Compile(src, newDiff, 64*1024)
		if pack.Complete {
			t.Fatalf("new Go file referenced by untouched external file must fail closed:\n%s", pack.Body)
		}
		if !strings.Contains(pack.Body, `<cr_shard_context complete="false">`) {
			t.Fatalf("expected complete=false:\n%s", pack.Body)
		}
		if !strings.Contains(pack.Body, `form="full"`) {
			t.Fatalf("new Go file should still inline its full R0 body:\n%s", pack.Body)
		}
	})
}

func spec22NewFileDiff(path, content string) string {
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\nnew file mode 100644\nindex 0000000..1111111\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,%d @@\n", path, path, path, len(lines))
	for _, line := range lines {
		fmt.Fprintf(&b, "+%s\n", line)
	}
	return b.String()
}
