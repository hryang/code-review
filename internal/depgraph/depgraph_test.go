package depgraph

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeDepFixtureFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func TestSummarizeArchitectureImportsPolyglotNoCap20AndCycle(t *testing.T) {
	root := t.TempDir()
	writeDepFixtureFile(t, root, "go.mod", "module example.com/poly\n\ngo 1.24\n")
	writeDepFixtureFile(t, root, "tsconfig.json", "{\n  // comment\n  \"compilerOptions\": { \"paths\": { \"@lib/*\": [\"src/lib/*\"], /* trailing */ }, }\n}\n")
	writeDepFixtureFile(t, root, "Cargo.toml", "[workspace]\nmembers = [\"crates/alpha\", \"crates/beta\"]\n")

	dirs := make([]string, 0, 30)
	// 22 Go packages including a 2-package cycle (g00 <-> g01).
	for i := range 22 {
		dir := fmt.Sprintf("internal/g%02d", i)
		dirs = append(dirs, dir)
		switch i {
		case 0:
			writeDepFixtureFile(t, root, dir+"/g.go", "package g\nimport \"example.com/poly/internal/g01\"\n")
		case 1:
			writeDepFixtureFile(t, root, dir+"/g.go", "package g\nimport \"example.com/poly/internal/g00\"\n")
		default:
			writeDepFixtureFile(t, root, dir+"/g.go", "package g\nimport \"os/exec\"\nvar _ = exec.Command\n")
		}
	}
	// TS, Python, Rust (same crate root), and unsupported C++/Ruby/SQL.
	writeDepFixtureFile(t, root, "src/app/index.ts", "import { x } from '@lib/util'\nexport const y = x\n")
	writeDepFixtureFile(t, root, "src/lib/util.ts", "export const x = 1\n")
	writeDepFixtureFile(t, root, "pypkg/api/view.py", "from ..core import service\n")
	writeDepFixtureFile(t, root, "pypkg/core/service.py", "def run(): pass\n")
	writeDepFixtureFile(t, root, "crates/alpha/src/api/mod.rs", "use crate::util;\n")
	writeDepFixtureFile(t, root, "crates/alpha/src/util/mod.rs", "pub fn ok() {}\n")
	writeDepFixtureFile(t, root, "crates/alpha/Cargo.toml", "[package]\nname = \"alpha\"\n")
	writeDepFixtureFile(t, root, "native/engine.cpp", "#include <vector>\nint main() { return 0; }\n")
	writeDepFixtureFile(t, root, "scripts/job.rb", "puts 'hello'\n")
	dirs = append(dirs, "src/app", "src/lib", "pypkg/api", "pypkg/core", "crates/alpha/src/api", "crates/alpha/src/util", "native", "scripts")

	lines := SummarizeArchitectureImports(root, dirs, MaxArchImportSummaryBytes)
	if len(lines) == 0 {
		t.Fatal("expected non-empty summary lines")
	}
	if !strings.HasPrefix(lines[0], "[cycle] internal/g00 <-> internal/g01") {
		t.Fatalf("expected cycle line first, got lines[0]=%q", lines[0])
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"internal/g21 -> [os/exec]",
		"src/app -> [src/lib]",
		"pypkg/api -> [pypkg/core]",
		"crates/alpha/src/api -> [crates/alpha/src/util]",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("summary missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "cap=20") {
		t.Errorf("must not apply cap=20 truncation:\n%s", joined)
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "native ->") || strings.HasPrefix(line, "scripts ->") {
			t.Errorf("unsupported languages should emit no import entry, got %q", line)
		}
	}
}

func TestBuildGraphUnifiedScannerNoTestPhantomCyclesAndSafePaths(t *testing.T) {
	root := t.TempDir()
	// Co-located test files must NOT inject edges into BuildGraph or clear IsLeaf.
	writeDepFixtureFile(t, root, "src/a/index.ts", "export const a = 1;\n")
	writeDepFixtureFile(t, root, "src/a/index.test.ts", "import { b } from '../b';\n")
	writeDepFixtureFile(t, root, "src/b/index.ts", "import { a } from '../a';\nexport const b = a;\n")

	writeDepFixtureFile(t, root, "py/c/c.py", "def c(): return 1\n")
	writeDepFixtureFile(t, root, "py/c/test_c.py", "from py.d import d\n")
	writeDepFixtureFile(t, root, "py/d/d.py", "from py.c import c\n")

	writeDepFixtureFile(t, root, "rs/Cargo.toml", "[package]\nname = \"rs\"\n")
	writeDepFixtureFile(t, root, "rs/src/e/mod.rs", "pub fn e() {}\n")
	writeDepFixtureFile(t, root, "rs/src/e/e_test.rs", "use crate::f;\n")
	writeDepFixtureFile(t, root, "rs/src/f/mod.rs", "use crate::e;\n")

	g := BuildGraph(root, map[string]bool{
		"./src/a":  true,
		"src/b/":   true,
		"py/c":     true,
		"py/d":     true,
		"rs/src/e": true,
		"rs/src/f": true,
	})
	for _, leaf := range []string{"src/a", "py/c", "rs/src/e"} {
		if !g.IsLeaf[leaf] {
			t.Errorf("expected %s to remain leaf (deps=%v rev=%v)", leaf, g.Deps[leaf], g.RevDeps[leaf])
		}
	}
	if !slices.Equal(g.Deps["py/d"], []string{"py/c"}) {
		t.Errorf("expected PEP 8 absolute Python edge py/d -> py/c, got %v", g.Deps["py/d"])
	}
	for _, comp := range g.SCCs {
		if len(comp) > 1 {
			t.Errorf("unexpected phantom cycle SCC: %v", comp)
		}
	}

	// Unmodified sibling directory import in JS must NOT fabricate reverse parent edge.
	writeDepFixtureFile(t, root, "web/components/btn.ts", "import { u } from '../utils';\nexport const x = u;\n")
	writeDepFixtureFile(t, root, "web/utils/index.ts", "export const u = 1;\n")
	writeDepFixtureFile(t, root, "web/index.ts", "import { x } from './components/btn';\nexport const w = x;\n")
	gw := BuildGraph(root, map[string]bool{"web": true, "web/components": true})
	if slices.Contains(gw.Deps["web/components"], "web") {
		t.Errorf("fabricated reverse parent edge web/components -> web: %+v", gw.Deps)
	}

	// Parent traversal path outside repoRoot must be rejected by SummarizeArchitectureImports.
	outside := filepath.Join(filepath.Dir(root), "secret_outside_pkg")
	if err := os.MkdirAll(outside, 0o750); err == nil {
		t.Cleanup(func() { _ = os.RemoveAll(outside) })
		_ = os.WriteFile(filepath.Join(outside, "leak.go"), []byte("package s\nimport \"os/exec\"\n"), 0o600)
		lines := SummarizeArchitectureImports(root, []string{"../secret_outside_pkg", "", "   "}, MaxArchImportSummaryBytes)
		if len(lines) != 0 {
			t.Fatalf("expected parent traversal and blank dirs ignored, got %v", lines)
		}
	}
}

func TestPythonAbsImportsNoFalseParentCycleAndMultiCrateRust(t *testing.T) {
	root := t.TempDir()
	// Acyclic PEP 8 Python subpackage DAG: pypkg -> pypkg/api -> pypkg/core.
	writeDepFixtureFile(t, root, "pypkg/__init__.py", "from pypkg.api import router\n")
	writeDepFixtureFile(t, root, "pypkg/api/view.py", "from pypkg.core import service\nfrom http.server import HTTPServer\n")
	writeDepFixtureFile(t, root, "pypkg/core/service.py", "def run(): pass\n")
	writeDepFixtureFile(t, root, "http/custom.py", "x = 1\n")

	pyLines := SummarizeArchitectureImports(root, []string{"pypkg", "pypkg/api", "pypkg/core", "http"}, MaxArchImportSummaryBytes)
	pyJoined := strings.Join(pyLines, "\n")
	if strings.Contains(pyJoined, "[cycle]") {
		t.Fatalf("unexpected phantom Python cycle:\n%s", pyJoined)
	}
	if strings.Contains(pyJoined, "pypkg/api -> [http") {
		t.Fatalf("stdlib http.server must not match local http/ dir without http/server.py:\n%s", pyJoined)
	}
	if !strings.Contains(pyJoined, "pypkg/api -> [pypkg/core]") {
		t.Fatalf("missing expected edge pypkg/api -> [pypkg/core]:\n%s", pyJoined)
	}

	// Multi-crate Rust workspace with identical module basenames (api, util).
	writeDepFixtureFile(t, root, "crates/a/Cargo.toml", "[package]\nname = \"a\"\n")
	writeDepFixtureFile(t, root, "crates/a/src/api/mod.rs", "use crate::util;\nuse crate::api::sub;\n")
	writeDepFixtureFile(t, root, "crates/a/src/util/mod.rs", "pub fn ok() {}\n")
	writeDepFixtureFile(t, root, "crates/b/Cargo.toml", "[package]\nname = \"b\"\n")
	writeDepFixtureFile(t, root, "crates/b/src/api/mod.rs", "pub fn ok() {}\n")
	writeDepFixtureFile(t, root, "crates/b/src/util/mod.rs", "use crate::api;\n")

	rsDirs := []string{"crates/a/src/api", "crates/a/src/util", "crates/b/src/api", "crates/b/src/util"}
	rsLines := SummarizeArchitectureImports(root, rsDirs, MaxArchImportSummaryBytes)
	rsJoined := strings.Join(rsLines, "\n")
	if strings.Contains(rsJoined, "[cycle]") {
		t.Fatalf("unexpected cross-crate Rust phantom cycle:\n%s", rsJoined)
	}
	if strings.Contains(rsJoined, "crates/a/src/api -> [crates/a/src/api]") {
		t.Fatalf("unexpected self-import display entry:\n%s", rsJoined)
	}
	if !strings.Contains(rsJoined, "crates/a/src/api -> [crates/a/src/util]") || !strings.Contains(rsJoined, "crates/b/src/util -> [crates/b/src/api]") {
		t.Fatalf("missing intra-crate edges:\n%s", rsJoined)
	}
}

func TestTSAliasesGoModFormsAndCommentStripping(t *testing.T) {
	root := t.TempDir()
	// TS root wildcard "./*", exact alias "@util", and baseUrl "src".
	writeDepFixtureFile(t, root, "tsconfig.json", "{\n  \"compilerOptions\": {\n    \"baseUrl\": \"src\",\n    \"paths\": {\n      \"@/*\": [\"../*\"],\n      \"@util\": [\"util/index.ts\"],\n      \"@lib/*\": [\"lib/*\"],\n    }\n  }\n}\n")
	writeDepFixtureFile(t, root, "pkg/shared/s.ts", "export const s = 1;\n")
	writeDepFixtureFile(t, root, "src/lib/l.ts", "export const l = 1;\n")
	writeDepFixtureFile(t, root, "src/util/index.ts", "export const u = 1;\n")
	writeDepFixtureFile(t, root, "src/app/main.ts", strings.Join([]string{
		"// import { bad } from '../commented'",
		"/* import { bad2 } from '../block' */",
		"import { s } from '@/pkg/shared/s';",
		"import { l } from '@lib/l';",
		"import { u } from '@util';",
		"import { miss } from '@utils/helper';",
	}, "\n"))
	writeDepFixtureFile(t, root, "src/commented/index.ts", "import { x } from '../app/main';\n")
	writeDepFixtureFile(t, root, "src/block/index.ts", "import { x } from '../app/main';\n")

	tsLines := SummarizeArchitectureImports(root, []string{"src/app", "src/commented", "src/block", "src/lib", "src/util", "pkg/shared"}, MaxArchImportSummaryBytes)
	tsJoined := strings.Join(tsLines, "\n")
	if strings.Contains(tsJoined, "[cycle]") {
		t.Fatalf("commented-out JS/TS imports fabricated cycle:\n%s", tsJoined)
	}
	var appLine string
	for _, line := range tsLines {
		if strings.HasPrefix(line, "src/app -> ") {
			appLine = line
		}
	}
	if strings.Contains(appLine, "commented") || strings.Contains(appLine, "block") {
		t.Fatalf("commented-out JS/TS imports must be stripped from src/app:\n%s", appLine)
	}
	if !strings.Contains(appLine, "pkg/shared") || !strings.Contains(appLine, "src/lib") || !strings.Contains(appLine, "src/util") {
		t.Fatalf("missing resolved TS alias targets in src/app:\n%s", appLine)
	}

	// Commented-out Rust import must be ignored.
	writeDepFixtureFile(t, root, "rc/Cargo.toml", "[package]\nname = \"rc\"\n")
	writeDepFixtureFile(t, root, "rc/src/a/mod.rs", "// use crate::b;\n/* use crate::b; */\npub fn a<'x>(v: &'x str) -> &'x str { v }\n")
	writeDepFixtureFile(t, root, "rc/src/b/mod.rs", "use crate::a;\n")
	if rsLines := SummarizeArchitectureImports(root, []string{"rc/src/a", "rc/src/b"}, MaxArchImportSummaryBytes); strings.Contains(strings.Join(rsLines, "\n"), "[cycle]") {
		t.Fatalf("commented Rust import fabricated cycle: %v", rsLines)
	}

	// go.mod with inline comment, quotes, and tab separator.
	for name, content := range map[string]string{
		"comment": "module example.com/app // repo module\n\ngo 1.24\n",
		"quoted":  "module \"example.com/app\"\n\ngo 1.24\n",
		"tab":     "module\texample.com/app\n\ngo 1.24\n",
	} {
		sub := t.TempDir()
		writeDepFixtureFile(t, sub, "go.mod", content)
		writeDepFixtureFile(t, sub, "internal/a/a.go", "package a\nimport \"example.com/app/internal/b\"\n")
		writeDepFixtureFile(t, sub, "internal/b/b.go", "package b\nimport \"example.com/app/internal/a\"\n")
		lines := SummarizeArchitectureImports(sub, []string{"internal/a", "internal/b"}, MaxArchImportSummaryBytes)
		if len(lines) == 0 || !strings.HasPrefix(lines[0], "[cycle] internal/a <-> internal/b") {
			t.Errorf("go.mod form %s failed to detect cycle: %v", name, lines)
		}
	}
}

func TestSummarizeArchitectureImportsByteBudgetOverflow(t *testing.T) {
	root := t.TempDir()
	dirs := make([]string, 0, 250)
	for i := range 250 {
		dir := fmt.Sprintf("internal/very_long_package_name_number_%03d", i)
		writeDepFixtureFile(t, root, dir+"/p.go", "package p\nimport \"os/exec\"\nvar _ = exec.Command\n")
		dirs = append(dirs, dir)
	}

	lines := SummarizeArchitectureImports(root, dirs, MaxArchImportSummaryBytes)
	joined := strings.Join(lines, "\n")
	if len(joined) > MaxArchImportSummaryBytes {
		t.Fatalf("summary exceeded byte budget: len=%d > %d", len(joined), MaxArchImportSummaryBytes)
	}
	last := lines[len(lines)-1]
	if !strings.Contains(last, "omitted; budget=8192B") {
		t.Fatalf("expected omission marker with budget=8192B, got last=%q", last)
	}

	// Oversized first line (>8 KiB) must still emit a truncated entry rather than only the marker.
	hugeRoot := t.TempDir()
	writeDepFixtureFile(t, hugeRoot, "go.mod", "module example.com/huge\n\ngo 1.24\n")
	var imps strings.Builder
	hugeDirs := make([]string, 0, 141)
	hugeDirs = append(hugeDirs, "cmd/app")
	for i := range 140 {
		pkg := fmt.Sprintf("internal/very_long_subpackage_name_for_fanout_test_%03d", i)
		hugeDirs = append(hugeDirs, pkg)
		writeDepFixtureFile(t, hugeRoot, pkg+"/p.go", "package p\n")
		fmt.Fprintf(&imps, "\t\"example.com/huge/%s\"\n", pkg)
	}
	writeDepFixtureFile(t, hugeRoot, "cmd/app/main.go", "package main\nimport (\n"+imps.String()+")\n")
	hugeLines := SummarizeArchitectureImports(hugeRoot, hugeDirs, MaxArchImportSummaryBytes)
	hugeJoined := strings.Join(hugeLines, "\n")
	if len(hugeJoined) > MaxArchImportSummaryBytes {
		t.Fatalf("oversized first line exceeded budget: len=%d > %d", len(hugeJoined), MaxArchImportSummaryBytes)
	}
	if !strings.HasPrefix(hugeLines[0], "cmd/app -> [") {
		t.Fatalf("expected truncated first entry instead of marker-only output, got %v", hugeLines)
	}
	// Exact non-doubled omission count when lines[0] is truncated and additional oversized lines follow.
	overOut := fitLinesWithinByteBudget([]string{
		strings.Repeat("a", MaxArchImportSummaryBytes+50),
		strings.Repeat("b", MaxArchImportSummaryBytes+50),
	}, MaxArchImportSummaryBytes)
	if len(overOut) != 2 || !strings.Contains(overOut[1], "(1 more package import entry(ies) omitted; budget=8192B)") {
		t.Fatalf("expected exact omitted=1 count without double counting, got len=%d tail=%q", len(overOut), overOut[len(overOut)-1])
	}
	if len(strings.Join(overOut, "\n")) > MaxArchImportSummaryBytes {
		t.Fatalf("overOut exceeded budget: %d", len(strings.Join(overOut, "\n")))
	}
	// Short first line followed by an oversized fan-out line should partially include lines[1].
	mixedOut := fitLinesWithinByteBudget([]string{
		"[cycle] internal/a <-> internal/b",
		"cmd/root -> [" + strings.Repeat("example.com/p,", 700) + "]",
	}, MaxArchImportSummaryBytes)
	if len(mixedOut) != 2 || !strings.HasPrefix(mixedOut[1], "cmd/root -> [") || !strings.HasSuffix(mixedOut[1], "...") {
		t.Fatalf("expected oversized second line partially included, got len=%d tail=%q", len(mixedOut), mixedOut[len(mixedOut)-1][:min(60, len(mixedOut[len(mixedOut)-1]))])
	}
	if len(strings.Join(mixedOut, "\n")) > MaxArchImportSummaryBytes {
		t.Fatalf("mixedOut exceeded budget: %d", len(strings.Join(mixedOut, "\n")))
	}
}

func TestBuildGraphKahnAndLeafDetection(t *testing.T) {
	root := t.TempDir()
	writeDepFixtureFile(t, root, "go.mod", "module example.com/g\n\ngo 1.24\n")
	writeDepFixtureFile(t, root, "internal/leaf/l.go", "package leaf\n")
	writeDepFixtureFile(t, root, "internal/mid/m.go", "package mid\nimport \"example.com/g/internal/leaf\"\n")
	writeDepFixtureFile(t, root, "internal/top/t.go", "package top\nimport \"example.com/g/internal/mid\"\n")

	g := BuildGraph(root, map[string]bool{
		"internal/leaf": true,
		"internal/mid":  true,
		"internal/top":  true,
	})
	if !g.IsLeaf["internal/leaf"] || g.IsLeaf["internal/mid"] {
		t.Fatalf("unexpected IsLeaf map: %+v", g.IsLeaf)
	}
	if !slices.Equal(g.Ordered, []string{"internal/leaf", "internal/mid", "internal/top"}) {
		t.Fatalf("unexpected Kahn order: %v", g.Ordered)
	}
}

func TestBuildGraphESMExtensionsAndPolyglotTestExclusion(t *testing.T) {
	root := t.TempDir()
	writeDepFixtureFile(t, root, "esm/core/util.mjs", "export const u = 1;\n")
	writeDepFixtureFile(t, root, "esm/app/index.mts", "import { u } from '../core/util.mjs';\nexport const a = u;\n")
	writeDepFixtureFile(t, root, "esm/cjs/legacy.cjs", "module.exports = {};\n")
	writeDepFixtureFile(t, root, "esm/cli/run.cts", "const x = require('../cjs/legacy.cjs');\n")
	// Test files must NOT create false production dependency edges.
	writeDepFixtureFile(t, root, "esm/core/helper.spec.mts", "import '../app/index.mts';\n")
	writeDepFixtureFile(t, root, "esm/core/CoreTest.cts", "import '../cli/run.cts';\n")

	g := BuildGraph(root, map[string]bool{
		"esm/core": true,
		"esm/app":  true,
		"esm/cjs":  true,
		"esm/cli":  true,
	})
	if !slices.Contains(g.Deps["esm/app"], "esm/core") {
		t.Fatalf("expected esm/app -> esm/core edge for .mts/.mjs, got %+v", g.Deps)
	}
	if !slices.Contains(g.Deps["esm/cli"], "esm/cjs") {
		t.Fatalf("expected esm/cli -> esm/cjs edge for .cts/.cjs, got %+v", g.Deps)
	}
	if slices.Contains(g.Deps["esm/core"], "esm/app") || slices.Contains(g.Deps["esm/core"], "esm/cli") {
		t.Fatalf("test files must not pollute production dependency graph: %+v", g.Deps)
	}
}
