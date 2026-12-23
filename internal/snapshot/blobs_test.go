package snapshot

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/testutil"
)

func TestDiffBlobPairsNormalizedHeadersAndUnionRanges(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("mod.go", []byte("package p\n\nvar A = 1\n"))
	f.WriteFile("del.go", []byte("package p\n\nvar D = 1\n"))
	f.WriteFile("asset.bin", []byte{0x00, 0x01, 0x02, 0x03})
	f.CommitAll("base")

	baseSnap, err := Capture(t.Context(), CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("Capture base: %v", err)
	}
	baseBlobs, err := TreeBlobs(t.Context(), f.RepoDir, baseSnap.TreeSHA)
	if err != nil {
		t.Fatalf("TreeBlobs base: %v", err)
	}

	f.WriteFile("mod.go", []byte("package p\n\nvar A = 2\n"))
	f.WriteFile("add.go", []byte("package p\n\nvar N = 3\n"))
	f.WriteFile("asset.bin", []byte{0x00, 0x01, 0x02, 0x04})
	f.RemoveFile("del.go")

	curSnap, err := Capture(t.Context(), CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("Capture cur: %v", err)
	}
	curBlobs, err := TreeBlobs(t.Context(), f.RepoDir, curSnap.TreeSHA)
	if err != nil {
		t.Fatalf("TreeBlobs cur: %v", err)
	}

	res, err := DiffBlobPairs(t.Context(), f.RepoDir, []BlobPair{
		{Path: "add.go", OldBlob: EmptyBlobSHA, NewBlob: curBlobs["add.go"]},
		{Path: "del.go", OldBlob: baseBlobs["del.go"], NewBlob: ""},
		{Path: "mod.go", OldBlob: baseBlobs["mod.go"], NewBlob: curBlobs["mod.go"]},
		{Path: "./mod.go", OldBlob: baseBlobs["mod.go"], NewBlob: curBlobs["mod.go"]},
		{Path: "asset.bin", OldBlob: baseBlobs["asset.bin"], NewBlob: curBlobs["asset.bin"]},
	})
	if err != nil {
		t.Fatalf("DiffBlobPairs: %v", err)
	}
	if len(res.Files) != 4 {
		t.Fatalf("len(Files) = %d, want 4 (duplicate ./mod.go must be deduped)", len(res.Files))
	}
	for _, want := range []string{
		"diff --git a/add.go b/add.go",
		"--- /dev/null",
		"+++ b/add.go",
		"diff --git a/del.go b/del.go",
		"--- a/del.go",
		"+++ /dev/null",
		"diff --git a/mod.go b/mod.go",
		"--- a/mod.go",
		"+++ b/mod.go",
		"Binary files a/asset.bin and b/asset.bin differ",
	} {
		if !strings.Contains(res.Patch, want) {
			t.Errorf("patch missing header %q:\n%s", want, res.Patch)
		}
	}
	for _, rawSHA := range []string{curBlobs["mod.go"], baseBlobs["asset.bin"], curBlobs["asset.bin"]} {
		if strings.Contains(res.Patch, rawSHA) {
			t.Errorf("patch must not leak raw blob SHA %s:\n%s", rawSHA, res.Patch)
		}
	}
	if got := res.RangesForFile("del.go"); len(got) != 1 || got[0].Start != 1 || got[0].End != 1 {
		t.Fatalf("deleted file must emit line-1 anchor for Delta Scope Lock, got %+v", got)
	}
	if got := res.TotalAdded; got != 4 {
		t.Fatalf("TotalAdded = %d, want 4 (add.go=3 + mod.go=1 without double-counting)", got)
	}

	union := UnionDiffRanges(
		DiffResult{Files: []ChangedFile{{Path: "a.go", ChangedRanges: []LineRange{{Start: 2, End: 4}}}}},
		DiffResult{Files: []ChangedFile{{Path: "a.go", ChangedRanges: []LineRange{{Start: 5, End: 6}}}, {Path: "b.go", ChangedRanges: []LineRange{{Start: 1, End: 1}}}}},
	)
	if got := union.RangesForFile("a.go"); len(got) != 1 || got[0].Start != 2 || got[0].End != 6 {
		t.Fatalf("unexpected merged ranges for a.go: %+v", got)
	}
	if got := union.RangesForFile("b.go"); len(got) != 1 || got[0].Start != 1 {
		t.Fatalf("unexpected ranges for b.go: %+v", got)
	}

	// Verify BlobExists detects missing objects after git gc --prune=now.
	cmd := exec.CommandContext(t.Context(), "git", "hash-object", "-w", "--stdin")
	cmd.Dir = f.RepoDir
	cmd.Stdin = strings.NewReader("ephemeral unreferenced content\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("hash-object: %v", err)
	}
	looseSHA := strings.TrimSpace(string(out))
	if !BlobExists(t.Context(), f.RepoDir, looseSHA) {
		t.Fatalf("expected loose blob %s to exist before gc", looseSHA)
	}
	gcCmd := exec.CommandContext(t.Context(), "git", "gc", "--prune=now", "--quiet")
	gcCmd.Dir = f.RepoDir
	if err := gcCmd.Run(); err != nil {
		t.Fatalf("git gc: %v", err)
	}
	if BlobExists(t.Context(), f.RepoDir, looseSHA) {
		t.Fatalf("expected loose blob %s pruned after git gc --prune=now", looseSHA)
	}
}
