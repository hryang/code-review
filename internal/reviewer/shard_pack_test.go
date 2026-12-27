package reviewer

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

func makeLinearGoDiff(path string, lineCount, changedLine int) (diff, source string) {
	lines := make([]string, 0, 5+lineCount+2)
	lines = append(lines, "package p", "", "var x int", "", "func work() int {")
	for i := range lineCount {
		lines = append(lines, fmt.Sprintf("\tx += %d", i))
	}
	lines = append(lines, "\treturn x", "}")
	newLines := append([]string(nil), lines...)
	newLines[changedLine-1] = "\tx += 99999"
	start := max(1, changedLine-3)
	end := min(len(lines), changedLine+3)
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n", path, path, path, path)
	fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", start, end-start+1, start, end-start+1)
	for i := start; i <= end; i++ {
		if i == changedLine {
			fmt.Fprintf(&b, "-%s\n+%s\n", lines[i-1], newLines[i-1])
			continue
		}
		fmt.Fprintf(&b, " %s\n", lines[i-1])
	}
	return b.String(), strings.Join(newLines, "\n") + "\n"
}

func TestPackReviewShardsSplitsMultiFileNeedsSplit(t *testing.T) {
	diffA, srcA := makeLinearGoDiff("pkg/a.go", 100, 50)
	diffB, srcB := makeLinearGoDiff("pkg/b.go", 100, 50)
	shard := ReviewShard{
		Index: 1,
		Tier:  1,
		Files: []string{"pkg/a.go", "pkg/b.go"},
		Patch: diffA + diffB,
	}
	src := fstest.MapFS{
		"pkg/a.go": {Data: []byte(srcA)},
		"pkg/b.go": {Data: []byte(srcB)},
	}
	// Budget fits one hunk window but not both floors together.
	shards := compileReviewShardRecursive(src, &shard, 1800)
	if len(shards) != 2 {
		t.Fatalf("expected split into 2 shards, got %d", len(shards))
	}
	seen := map[string]bool{}
	for i := range shards {
		if len(shards[i].Files) != 1 {
			t.Fatalf("shard %d files=%v, want single file", i, shards[i].Files)
		}
		if shards[i].Pack == nil {
			t.Fatalf("shard %d missing compiled pack", i)
		}
		seen[shards[i].Files[0]] = true
	}
	if !seen["pkg/a.go"] || !seen["pkg/b.go"] {
		t.Fatalf("split lost files: %v", seen)
	}
}

func TestPackReviewShardsSingleFileHunkWindowFallback(t *testing.T) {
	diffA, srcA := makeLinearGoDiff("pkg/a.go", 200, 100)
	shard := ReviewShard{Index: 1, Tier: 1, Files: []string{"pkg/a.go"}, Patch: diffA}
	src := fstest.MapFS{"pkg/a.go": {Data: []byte(srcA)}}
	shards := compileReviewShardRecursive(src, &shard, 2048)
	if len(shards) != 1 || shards[0].Pack == nil {
		t.Fatalf("expected single degraded shard, got %+v", shards)
	}
	pack := shards[0].Pack
	if pack.Complete || !strings.Contains(pack.Body, `<cr_shard_context complete="false">`) || !strings.Contains(pack.Body, `form="hunk_window"`) {
		t.Fatalf("expected incomplete hunk_window fallback:\n%s", pack.Body)
	}
	if strings.Contains(pack.Body, "full range") == false {
		t.Fatalf("expected full-range pointer for giant function:\n%s", pack.Body)
	}
}
