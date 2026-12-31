package ctxpack_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/ctxpack"
)

func TestFindPolyglotEnclosingScope(t *testing.T) {
	t.Run("rust fn", func(t *testing.T) {
		lines := []string{
			"use std::io;",
			"",
			"pub async fn handle_req(id: u64) -> Result<(), io::Error> {",
			"    let ok = id > 0;",
			"    if !ok {",
			"        return Ok(());",
			"    }",
			"    Ok(())",
			"}",
			"",
			"pub fn other() {}",
		}
		got := ctxpack.FindPolyglotEnclosingScope(".rs", lines, 5, 6)
		if !got.Bounded || got.Symbol != "handle_req" || got.StartLine != 3 || got.EndLine != 9 {
			t.Fatalf("unexpected rust scope: %+v", got)
		}
	})

	t.Run("python async def", func(t *testing.T) {
		lines := []string{
			"class Service:",
			"    async def process(self, items):",
			"        if not items:",
			"            return 0",
			"        return len(items)",
			"",
			"    def cleanup(self):",
			"        pass",
		}
		got := ctxpack.FindPolyglotEnclosingScope(".py", lines, 4, 4)
		if !got.Bounded || got.Symbol != "process" || got.StartLine != 2 || got.EndLine != 5 {
			t.Fatalf("unexpected python scope: %+v", got)
		}
	})

	t.Run("typescript exported function", func(t *testing.T) {
		lines := []string{
			"import { x } from './x';",
			"export async function submit(req: Req) {",
			"  const s = '{not a brace}';",
			"  return x(s, req);",
			"}",
			"export function tail() { return 1; }",
		}
		got := ctxpack.FindPolyglotEnclosingScope(".ts", lines, 4, 4)
		if !got.Bounded || got.Symbol != "submit" || got.StartLine != 2 || got.EndLine != 5 {
			t.Fatalf("unexpected ts scope: %+v", got)
		}
	})

	t.Run("cpp method", func(t *testing.T) {
		lines := []string{
			"void Foo::stop() {",
			"  std::lock_guard<std::mutex> lk(mu_);",
			"  running_ = false;",
			"}",
			"void Foo::start() { running_ = true; }",
		}
		got := ctxpack.FindPolyglotEnclosingScope(".cpp", lines, 3, 3)
		if !got.Bounded || got.Symbol != "stop" || got.StartLine != 1 || got.EndLine != 4 {
			t.Fatalf("unexpected cpp scope: %+v", got)
		}
	})
}

func TestCompileLCUPackAnnotatesReadonlyContextAndExtractsPolyglotScope(t *testing.T) {
	oldLines := []string{
		"pub fn helper() -> i32 { 1 }",
		"pub fn target(x: i32) -> i32 {",
		"    if x == 0 { return 0; }",
		"    x + 1",
		"}",
		"pub fn unrelated() -> i32 { 99 }",
	}
	newLines := slicesClone(oldLines)
	newLines[3] = "    x + 2"
	path := "src/lib.rs"
	src := fstest.MapFS{path: {Data: []byte(strings.Join(newLines, "\n") + "\n")}}
	diff := makeReplaceLineDiff(path, oldLines, newLines, 4)

	pack := ctxpack.CompileLCUPack(src, diff, 64*1024)
	if !strings.Contains(pack.Body, `readonly_reference="true"`) {
		t.Fatalf("expected readonly_reference annotation on untouched scope block:\n%s", pack.Body)
	}
	if !strings.Contains(pack.Body, `symbol="target"`) {
		t.Fatalf("expected extracted Rust symbol 'target' in LCU pack:\n%s", pack.Body)
	}
	scopeIdx := strings.Index(pack.Body, "<cr_scope ")
	if scopeIdx < 0 {
		t.Fatalf("missing <cr_scope> block:\n%s", pack.Body)
	}
	if strings.Contains(pack.Body[scopeIdx:], "pub fn unrelated()") {
		t.Fatalf("unrelated function outside enclosing scope should not bloat LCU scope:\n%s", pack.Body)
	}
}
