package reviewer

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/lens"
)

type historicalBenchRange struct {
	name       string
	base       string
	head       string
	wantFiles  int
	treeSHA    string
	maxShards  int
	maxTinyRun int
	note       string
}

var historicalBenchRanges = []historicalBenchRange{
	{
		name: "sample-B-spec20-large-diff", base: "0fd065c", head: "9ce96d3", wantFiles: 142, maxShards: 96, maxTinyRun: 10,
		treeSHA: "1693154c0700f23175d294d56e57b086dcbd9d7f",
		note:    "committed 0fd065c..9ce96d3 (142 files) over real head-tree content, not the 80-file Round 1 workspace snapshot",
	},
	{
		name: "sample-A-spec21-final", base: "221cfd1", head: "c7345f9", wantFiles: 88, maxShards: 60, maxTinyRun: 8,
		treeSHA: "83ff7aeec744d7067f283beaba8eec3116ca36d7",
		note:    "committed 221cfd1..c7345f9 (88 files) over real head-tree content, not the 97-file 192cc7d..c7345f9 range",
	},
}

func gitObjectExists(ctx context.Context, repoRoot, object string) bool {
	cmd := exec.CommandContext(ctx, "git", "-C", repoRoot, "cat-file", "-e", object)
	return cmd.Run() == nil
}

func gitOutput(t *testing.T, repoRoot string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repoRoot}, args...)...) //nolint:gosec // G204: fixed git args over committed benchmark ranges
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return string(out)
}

func requireHistoricalRange(t *testing.T, repoRoot string, r *historicalBenchRange) {
	t.Helper()
	missing := make([]string, 0, 3)
	for _, object := range []string{r.base + "^{commit}", r.head + "^{commit}", r.treeSHA + "^{tree}"} {
		if !gitObjectExists(t.Context(), repoRoot, object) {
			missing = append(missing, object)
		}
	}
	if len(missing) == 0 {
		return
	}
	if strings.TrimSpace(os.Getenv("CR_REQUIRE_HISTORY_BENCH")) == "1" {
		t.Fatalf("CR_REQUIRE_HISTORY_BENCH=1 requires full git history for %s (%s): missing objects %v; shallow/partial clones must fetch full history before running the historical large-diff benchmark",
			r.name, r.note, missing)
	}
	t.Skipf("skipping historical large-diff benchmark %s (%s): git history objects unavailable in shallow clone (%v); set CR_REQUIRE_HISTORY_BENCH=1 to fail instead of skip",
		r.name, r.note, missing)
}

// historicalTreeFS materializes the real committed snapshot tree for treeish
// into an in-memory fs.FS so completeness, R0/R1, and merge behavior are
// exercised exactly as in production rather than against placeholders.
func historicalTreeFS(t *testing.T, repoRoot, treeish string) fstest.MapFS {
	t.Helper()
	type treeBlob struct {
		path string
		sha  string
	}
	rawTree := gitOutput(t, repoRoot, "ls-tree", "-r", "-z", treeish)
	var blobs []treeBlob
	for rawTree != "" {
		entry, rest, ok := strings.Cut(rawTree, "\x00")
		if !ok {
			break
		}
		rawTree = rest
		meta, path, found := strings.Cut(entry, "\t")
		if !found {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 || fields[1] != "blob" || fields[0] == "120000" {
			continue
		}
		blobs = append(blobs, treeBlob{path: path, sha: fields[2]})
	}
	if len(blobs) == 0 {
		t.Fatalf("historical tree %s has no blobs", treeish)
	}
	hashes := make([]string, len(blobs))
	for i := range blobs {
		hashes[i] = blobs[i].sha
	}
	cmd := exec.CommandContext(t.Context(), "git", "-C", repoRoot, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(strings.Join(hashes, "\n") + "\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git cat-file --batch for %s: %v", treeish, err)
	}
	src := fstest.MapFS{}
	for _, blob := range blobs {
		nl := bytes.IndexByte(out, '\n')
		if nl < 0 {
			t.Fatalf("malformed git cat-file header for %s", treeish)
		}
		header := string(out[:nl])
		out = out[nl+1:]
		fields := strings.Fields(header)
		if len(fields) < 3 {
			t.Fatalf("malformed git cat-file header %q for %s", header, treeish)
		}
		size, convErr := strconv.Atoi(fields[len(fields)-1])
		if convErr != nil || size < 0 || size > len(out) {
			t.Fatalf("malformed git cat-file size %q for %s", header, treeish)
		}
		content := out[:size]
		out = out[size:]
		if len(out) > 0 && out[0] == '\n' {
			out = out[1:]
		}
		src[blob.path] = &fstest.MapFile{Data: append([]byte(nil), content...)}
	}
	return src
}

func runHistoricalPlanWithSafetyTimeout(
	t *testing.T,
	src fstest.MapFS,
	repoRoot, diff string,
	changedFiles []string,
	profile PackingProfile,
) ([]ReviewShard, shardPlanStats) {
	t.Helper()
	type planOutcome struct {
		shards []ReviewShard
		stats  shardPlanStats
	}
	done := make(chan planOutcome, 1)
	go func() {
		shards, stats := planShardsWithProfileStats(src, repoRoot, diff, changedFiles, config.Default().Session, profile)
		done <- planOutcome{shards: shards, stats: stats}
	}()
	select {
	case out := <-done:
		return out.shards, out.stats
	case <-time.After(20 * time.Second):
		t.Fatalf("historical context compile exceeded 20s safety timeout")
		return nil, shardPlanStats{}
	}
}

func TestSpec22Ticket06HistoricalLargeDiffTierABenchmark(t *testing.T) {
	repoRoot := prepassModuleRoot(t)
	lensesList := []lens.ResolvedLens{
		{ID: lensIDCorrectness, Enabled: true, Model: "deepseek-v4.1-flash"},
		{ID: lensIDStandards, Enabled: true, Model: "deepseek-v4.1-flash"},
		{ID: lensIDSimplification, Enabled: true, Model: "deepseek-v4.1-flash"},
		{ID: lensIDSecurity, Enabled: true, Model: "deepseek-v4.1-flash"},
	}
	profile := SharedPackingProfile(lensesList, config.Default().Session)
	if profile.Tier != PackingTierA || profile.SoftBytes != 48*1024 || profile.HardBytes != 64*1024 || profile.SoftFiles != 8 {
		t.Fatalf("benchmark profile = %+v, want Tier A 48/64 KiB / 8 files", profile)
	}
	for _, r := range historicalBenchRanges {
		t.Run(r.name, func(t *testing.T) {
			requireHistoricalRange(t, repoRoot, &r)
			diff := gitOutput(t, repoRoot, "diff", "--no-color", r.base, r.head)
			changedFiles := strings.Fields(gitOutput(t, repoRoot, "diff", "--name-only", r.base, r.head))
			slices.Sort(changedFiles)
			if len(changedFiles) != r.wantFiles {
				t.Fatalf("range %s..%s changed files = %d, want %d (%s)", r.base, r.head, len(changedFiles), r.wantFiles, r.note)
			}
			goChanged := 0
			for _, p := range changedFiles {
				if strings.HasSuffix(p, ".go") {
					goChanged++
				}
			}
			src := historicalTreeFS(t, repoRoot, r.treeSHA)
			shards, stats := runHistoricalPlanWithSafetyTimeout(t, src, repoRoot, diff, changedFiles, profile)
			if len(shards) > r.maxShards {
				t.Fatalf("%s Tier A shards = %d, want <= %d", r.name, len(shards), r.maxShards)
			}
			tinyRun, maxTinyRun := 0, 0
			prevTier := -1
			for i := range shards {
				if shards[i].EffBytes < 16*1024 {
					if shards[i].Tier == prevTier {
						tinyRun++
					} else {
						tinyRun = 1
					}
					if tinyRun > maxTinyRun {
						maxTinyRun = tinyRun
					}
				} else {
					tinyRun = 0
				}
				prevTier = shards[i].Tier
				if shards[i].Pack == nil {
					t.Fatalf("shard %d missing compiled Pack", i+1)
				}
				if shards[i].Pack.NeedsSplit {
					t.Fatalf("shard %d compiled Pack unexpectedly NeedsSplit", i+1)
				}
			}
			if maxTinyRun > r.maxTinyRun {
				t.Fatalf("%s has %d consecutive <16 KiB fragments in the same tier, want <= %d", r.name, maxTinyRun, r.maxTinyRun)
			}
			// Deterministic single-pass compile counts replace wall-clock context_compile_ms.
			if stats.ChangedFiles != len(changedFiles) {
				t.Fatalf("planner changed files = %d, want %d", stats.ChangedFiles, len(changedFiles))
			}
			if stats.CompileCalls <= 0 || stats.CompileCalls > 3*len(changedFiles)+16 {
				t.Fatalf("planner compile calls = %d, want linear <= %d", stats.CompileCalls, 3*len(changedFiles)+16)
			}
			if stats.CompileCalls != stats.CompileStats.CompileCalls {
				t.Fatalf("planner/runtime compile call mismatch: %d vs %d", stats.CompileCalls, stats.CompileStats.CompileCalls)
			}
			if stats.ChangedFileASTParses <= 0 || stats.ChangedFileASTParses > goChanged {
				t.Fatalf("changed Go AST parses = %d, want 1..%d (one pass per changed Go file)", stats.ChangedFileASTParses, goChanged)
			}
			if stats.ChangedSnapshotReads > len(changedFiles) {
				t.Fatalf("changed snapshot reads = %d > changed files %d", stats.ChangedSnapshotReads, len(changedFiles))
			}
			if stats.SnapshotIndexFilesRead > stats.SnapshotGoFiles {
				t.Fatalf("snapshot index reads = %d > snapshot Go files %d", stats.SnapshotIndexFilesRead, stats.SnapshotGoFiles)
			}
			if stats.SnapshotIndexFilesParsed > stats.SnapshotGoFiles {
				t.Fatalf("snapshot index AST parses = %d > snapshot Go files %d", stats.SnapshotIndexFilesParsed, stats.SnapshotGoFiles)
			}
			t.Logf("%s Tier A shards=%d/%d stats=%+v", r.name, len(shards), r.maxShards, stats)
		})
	}
}

// TestSpec22SinglePassCompilationComplexityLinear exercises a multi-shard
// session with real Go AST/scope parsing and asserts every snapshot file is
// parsed at most once across all shard compiles (no O(N^2) recompilation).
func TestSpec22SinglePassCompilationComplexityLinear(t *testing.T) {
	src := fstest.MapFS{
		"go.mod": &fstest.MapFile{Data: []byte("module example.com/complexity\n\ngo 1.27\n")},
	}
	const packages = 12
	patches := make([]string, 0, packages)
	for i := range packages {
		pkg := fmt.Sprintf("pkg/p%02d", i)
		callerPkg := fmt.Sprintf("pkg/c%02d", i)
		defPath := pkg + "/def.go"
		callerPath := callerPkg + "/caller.go"
		newDef := fmt.Sprintf("package p%02d\n\nfunc Value(limit int) int { return limit + %d }\n", i, i)
		src[defPath] = &fstest.MapFile{Data: []byte(newDef)}
		src[callerPath] = &fstest.MapFile{Data: []byte(fmt.Sprintf("package c%02d\n\nimport \"example.com/complexity/%s\"\n\nfunc Use() int { return p%02d.Value(%d) }\n", i, pkg, i, i))}
		patches = append(patches, fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -3,1 +3,1 @@\n-func Value() int { return %d }\n+func Value(limit int) int { return limit + %d }\n", defPath, defPath, defPath, defPath, i, i))
	}
	compiler := ctxpack.NewCompiler(src)
	baseline := compiler.Compile(strings.Join(patches, ""), 64*1024)
	if baseline.Body == "" {
		t.Fatal("baseline compile produced empty pack")
	}
	before := compiler.Stats()
	if before.SnapshotGoFiles != packages*2 {
		t.Fatalf("snapshot go files = %d, want %d", before.SnapshotGoFiles, packages*2)
	}
	if before.SnapshotIndexFilesParsed != packages*2 {
		t.Fatalf("snapshot index AST parses = %d, want one per snapshot Go file (%d)", before.SnapshotIndexFilesParsed, packages*2)
	}
	if before.ChangedFileASTParses != packages {
		t.Fatalf("changed Go AST parses = %d, want %d", before.ChangedFileASTParses, packages)
	}

	// Compile each changed package as a separate shard using the same Compiler:
	// no snapshot or changed file may be reparsed across shards.
	for _, patch := range patches {
		pack := compiler.Compile(patch, 64*1024)
		if pack.Body == "" {
			t.Fatal("shard compile produced empty pack")
		}
	}
	after := compiler.Stats()
	if after.CompileCalls != packages+1 {
		t.Fatalf("compile calls = %d, want %d", after.CompileCalls, packages+1)
	}
	if after.SnapshotIndexFilesParsed != packages*2 {
		t.Fatalf("snapshot index AST parses grew to %d across shards, want %d (single pass)", after.SnapshotIndexFilesParsed, packages*2)
	}
	if after.ChangedFileASTParses != packages {
		t.Fatalf("changed Go AST parses grew to %d across shards, want %d (single pass)", after.ChangedFileASTParses, packages)
	}
	if after.SnapshotIndexFilesRead != packages*2 {
		t.Fatalf("snapshot index reads grew to %d across shards, want %d", after.SnapshotIndexFilesRead, packages*2)
	}
}
