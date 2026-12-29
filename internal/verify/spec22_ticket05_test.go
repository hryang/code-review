package verify

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
)

func ticket05WriteGoMod(t *testing.T, module string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+module+"\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	return dir
}

func TestSpec22Ticket05StructuredScopesRawStreamParsing(t *testing.T) {
	dir := ticket05WriteGoMod(t, "example.com/t05")

	t.Run("pkg A passed and pkg B failed across untruncated stream", func(t *testing.T) {
		c := newScopeCollector(dir, "impacted_packages", "go", "go test ./...")
		var stream strings.Builder
		// More than outputHeadBytes + outputTailBytes of filler must not hide summaries.
		for i := range 6000 {
			_, _ = stream.WriteString("    filler diagnostic line padding ")
			_, _ = stream.WriteString(strings.Repeat("x", 12))
			_ = i
			stream.WriteByte('\n')
		}
		stream.WriteString("ok  \texample.com/t05/pkg/a\t0.120s\n")
		stream.WriteString("?   \texample.com/t05/pkg/c\t[no test files]\n")
		stream.WriteString("FAIL\texample.com/t05/pkg/b\t0.340s\n")
		if _, err := c.Write([]byte(stream.String())); err != nil {
			t.Fatalf("collector write: %v", err)
		}
		passed, failed, unattributed := c.finish(1, false)
		if !slices.Equal(passed, []string{"pkg/a", "pkg/c"}) {
			t.Fatalf("PassedScopes = %v, want [pkg/a pkg/c]", passed)
		}
		if !slices.Equal(failed, []string{"pkg/b"}) {
			t.Fatalf("FailedScopes = %v, want [pkg/b]", failed)
		}
		if unattributed {
			t.Fatal("attributed package failure must not set UnattributedFailure")
		}
	})

	t.Run("compile build failure fail-closed", func(t *testing.T) {
		c := newScopeCollector(dir, "impacted_packages", "go", "go test ./pkg/b")
		if _, err := c.Write([]byte("# example.com/t05/pkg/b\npkg/b/b.go:4: undefined: Missing\nFAIL\texample.com/t05/pkg/b [build failed]\n")); err != nil {
			t.Fatalf("collector write: %v", err)
		}
		_, failed, unattributed := c.finish(1, false)
		if !slices.Equal(failed, []string{"pkg/b"}) {
			t.Fatalf("FailedScopes = %v, want [pkg/b]", failed)
		}
		if !unattributed {
			t.Fatal("build failure must set UnattributedFailure")
		}
	})

	t.Run("explicit test command failure is unattributed", func(t *testing.T) {
		c := newScopeCollector(dir, "explicit_test_cmd", "sh", "go test ./pkg/a")
		if _, err := c.Write([]byte("FAIL\texample.com/t05/pkg/a\t0.2s\n")); err != nil {
			t.Fatalf("collector write: %v", err)
		}
		_, _, unattributed := c.finish(1, false)
		if !unattributed {
			t.Fatal("explicit_test_cmd failure must set UnattributedFailure")
		}
	})

	t.Run("non-Go parse error fail-closed", func(t *testing.T) {
		c := newScopeCollector(dir, "changed_tests", "pytest", "pytest -q")
		if _, err := c.Write([]byte("Traceback (most recent call last):\n  SyntaxError: invalid syntax\n")); err != nil {
			t.Fatalf("collector write: %v", err)
		}
		_, _, unattributed := c.finish(1, false)
		if !unattributed {
			t.Fatal("non-Go parse error must set UnattributedFailure")
		}
	})

	t.Run("timeout fails closed", func(t *testing.T) {
		c := newScopeCollector(dir, "impacted_packages", "go", "go test ./pkg/a")
		_, _, unattributed := c.finish(1, true)
		if !unattributed {
			t.Fatal("timeout must set UnattributedFailure")
		}
	})

	t.Run("scope mapping Go import path and directory", func(t *testing.T) {
		cases := []struct {
			raw, module, want string
		}{
			{raw: "example.com/t05/pkg/a", module: "example.com/t05", want: "pkg/a"},
			{raw: "./pkg/a", module: "example.com/t05", want: "pkg/a"},
			{raw: "pkg/a", module: "example.com/t05", want: "pkg/a"},
			{raw: "example.com/t05", module: "example.com/t05", want: "."},
			{raw: "example.com/t05/cmd/tool", module: "example.com/t05", want: "cmd/tool"},
		}
		for _, tc := range cases {
			if got := normalizeGoScope(tc.raw, tc.module); got != tc.want {
				t.Errorf("normalizeGoScope(%q, %q) = %q, want %q", tc.raw, tc.module, got, tc.want)
			}
		}
	})

	t.Run("multi-layer aggregation exposes passed failed and unattributed", func(t *testing.T) {
		layers := []reviewer.ReplyTestLayerResult{
			{Layer: layerChangedTests, ExitCode: 0, PassedScopes: []string{"pkg/a"}},
			{Layer: "impacted_packages", ExitCode: 1, PassedScopes: []string{"pkg/a", "pkg/b"}, FailedScopes: []string{"pkg/b"}, UnattributedFailure: true},
		}
		passed, failed, unattributed := aggregateReplyScopes(layers)
		if !slices.Equal(passed, []string{"pkg/a"}) || !slices.Equal(failed, []string{"pkg/b"}) || !unattributed {
			t.Fatalf("aggregate = (%v, %v, %v), want ([pkg/a], [pkg/b], true)", passed, failed, unattributed)
		}
	})
}

func TestSpec22NonGoStructuredScopeParsing(t *testing.T) {
	dir := t.TempDir()
	for _, path := range []string{"src/sync/checkpoint.py", "web/app.ts", "src/lib.rs", "tests/smoke.rs"} {
		full := filepath.Join(dir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(full, []byte("// source\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	t.Run("pytest verbose pass maps target and paired scopes", func(t *testing.T) {
		c := newScopeCollector(dir, layerChangedTests, "pytest", "pytest -v tests/test_checkpoint.py")
		if _, err := c.Write([]byte("tests/test_checkpoint.py::test_smoke PASSED [100%]\n1 passed in 0.01s\n")); err != nil {
			t.Fatalf("collector write: %v", err)
		}
		passed, failed, unattributed := c.finish(0, false)
		if unattributed || len(failed) != 0 {
			t.Fatalf("pytest pass finish = (%v,%v,%t)", passed, failed, unattributed)
		}
		for _, want := range []string{"tests", "src/sync"} {
			if !slices.Contains(passed, want) {
				t.Errorf("pytest PassedScopes = %v, missing %q", passed, want)
			}
		}
		finding := &protocol.Finding{ID: "F-001", File: "src/sync/checkpoint.py"}
		if !reviewer.VerificationScopesPassed(&reviewer.ReplyVerificationOutcome{Status: reviewer.ReplyVerifyPassed, PassedScopes: passed}, finding) {
			t.Fatalf("pytest green scopes should satisfy non-Go finding gating: %v", passed)
		}
	})

	t.Run("pytest failure attributes failed scope", func(t *testing.T) {
		c := newScopeCollector(dir, layerChangedTests, "pytest", "pytest -v tests/test_checkpoint.py")
		if _, err := c.Write([]byte("tests/test_checkpoint.py::test_smoke FAILED [ 50%]\nFAILED tests/test_checkpoint.py::test_smoke - AssertionError\n")); err != nil {
			t.Fatalf("collector write: %v", err)
		}
		_, failed, unattributed := c.finish(1, false)
		if unattributed || !slices.Contains(failed, "tests") {
			t.Fatalf("pytest failed scopes = %v unattributed=%t, want attributed tests failure", failed, unattributed)
		}
	})

	t.Run("unparseable pytest green stays fail-closed", func(t *testing.T) {
		c := newScopeCollector(dir, layerChangedTests, "pytest", "pytest -q")
		if _, err := c.Write([]byte("......\n2 passed in 0.02s\n")); err != nil {
			t.Fatalf("collector write: %v", err)
		}
		passed, failed, unattributed := c.finish(0, false)
		if unattributed || len(passed) != 0 || len(failed) != 0 {
			t.Fatalf("unparseable pytest finish = (%v,%v,%t)", passed, failed, unattributed)
		}
		finding := &protocol.Finding{ID: "F-001", File: "src/sync/checkpoint.py"}
		if reviewer.VerificationScopesPassed(&reviewer.ReplyVerificationOutcome{Status: reviewer.ReplyVerifyPassed, PassedScopes: passed}, finding) {
			t.Fatal("unparseable non-Go green output must remain fail-closed partial")
		}
	})

	t.Run("cargo running file maps rust scope", func(t *testing.T) {
		c := newScopeCollector(dir, layerChangedTests, runnerCargo, "cargo test -p crate --tests")
		if _, err := c.Write([]byte("Running unittests src/lib.rs (target/debug/deps/crate-abc)\n" + "running 1 test\n" + "test foo::bar ... ok\n")); err != nil {
			t.Fatalf("collector write: %v", err)
		}
		passed, failed, unattributed := c.finish(0, false)
		if unattributed || len(failed) != 0 || !slices.Contains(passed, "src") {
			t.Fatalf("cargo passed = %v failed=%v unattributed=%t, want src", passed, failed, unattributed)
		}
		c2 := newScopeCollector(dir, layerChangedTests, runnerCargo, "cargo test -p crate --tests")
		if _, err := c2.Write([]byte("Running unittests src/lib.rs (target/debug/deps/crate-abc)\ntest foo::bar ... ok\nRunning tests/smoke.rs (target/debug/deps/smoke-abc)\ntest smoke ... ok\n")); err != nil {
			t.Fatalf("collector write: %v", err)
		}
		passed2, _, _ := c2.finish(0, false)
		finding := &protocol.Finding{ID: "F-002", File: "src/lib.rs"}
		if !reviewer.VerificationScopesPassed(&reviewer.ReplyVerificationOutcome{Status: reviewer.ReplyVerifyPassed, PassedScopes: passed2}, finding) {
			t.Fatalf("cargo unit+integration test scopes should satisfy rust src finding: %v", passed2)
		}
	})

	t.Run("jest pass line maps __tests__ and source scopes", func(t *testing.T) {
		c := newScopeCollector(dir, layerChangedTests, "jest", "jest --verbose")
		if _, err := c.Write([]byte("PASS web/__tests__/app.test.ts\n")); err != nil {
			t.Fatalf("collector write: %v", err)
		}
		passed, _, unattributed := c.finish(0, false)
		if unattributed {
			t.Fatalf("jest pass marked unattributed: %v", passed)
		}
		for _, want := range []string{"web/__tests__", "web"} {
			if !slices.Contains(passed, want) {
				t.Errorf("jest PassedScopes = %v, missing %q", passed, want)
			}
		}
		finding := &protocol.Finding{ID: "F-003", File: "web/app.ts"}
		if !reviewer.VerificationScopesPassed(&reviewer.ReplyVerificationOutcome{Status: reviewer.ReplyVerifyPassed, PassedScopes: passed}, finding) {
			t.Fatal("jest green scopes should satisfy ts finding")
		}
	})
}
