package verify

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
