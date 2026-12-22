package snapshot

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/testutil"
)

func TestResolveBaseRef(t *testing.T) {
	ctx := t.Context()
	f := testutil.NewRepoFixture(t)

	// On default branch main without remote, falls back to HEAD.
	ref, tree, err := ResolveBaseRef(ctx, f.RepoDir, "")
	if err != nil {
		t.Fatalf("ResolveBaseRef on main: %v", err)
	}
	if ref != "HEAD" {
		t.Fatalf("expected HEAD fallback on main, got %q", ref)
	}
	if !isHexSHA(tree) {
		t.Fatalf("expected valid tree SHA, got %q", tree)
	}

	// Create feature branch with a commit -> resolves merge-base against main.
	mainTree := tree
	f.AddBranch("feat/snapshot")
	f.WriteFile("feat.txt", []byte("feature line\n"))
	f.CommitAll("feature commit")

	ref, tree, err = ResolveBaseRef(ctx, f.RepoDir, "")
	if err != nil {
		t.Fatalf("ResolveBaseRef on feature branch: %v", err)
	}
	if ref != "main" {
		t.Fatalf("expected base ref main, got %q", ref)
	}
	if tree != mainTree {
		t.Fatalf("expected main tree %s, got %s", mainTree, tree)
	}

	// Explicit --base overrides merge-base.
	headTree := f.RunGit("rev-parse", "HEAD^{tree}")
	ref, tree, err = ResolveBaseRef(ctx, f.RepoDir, "HEAD")
	if err != nil {
		t.Fatalf("ResolveBaseRef explicit HEAD: %v", err)
	}
	if ref != "HEAD" || tree != headTree {
		t.Fatalf("expected HEAD/%s, got %s/%s", headTree, ref, tree)
	}

	// Reject flag-like ref and nonexistent ref.
	if _, _, err := ResolveBaseRef(ctx, f.RepoDir, "--bad"); err == nil {
		t.Fatalf("expected error for flag-like base ref")
	}
	if _, _, err := ResolveBaseRef(ctx, f.RepoDir, "does-not-exist"); err == nil {
		t.Fatalf("expected error for missing base ref")
	}
}

func TestCaptureSixRoundsMixedStateZeroIntrusion(t *testing.T) {
	ctx := t.Context()
	f := testutil.NewRepoFixture(t)

	// Seed tracked files on main.
	f.WriteFile(".gitignore", []byte("ignored.log\n"))
	f.WriteFile("keep.txt", []byte("line1\nline2\nline3\nline4\nline5\n"))
	f.WriteFile("delete_me.txt", []byte("remove without git rm\n"))
	f.WriteFile("old_name.txt", []byte("rename me\n"))
	f.WriteFile("staged_edit.txt", []byte("before staged\n"))
	f.CommitAll("seed tracked files")

	// Branch fork with committed change.
	f.AddBranch("feat/mixed")
	f.WriteFile("committed.txt", []byte("committed change\n"))
	f.CommitAll("branch commit")

	// Mix staged, unstaged, deleted-without-git-rm, renamed, ignored, .review, >1MiB, binary.
	f.WriteFile("staged_edit.txt", []byte("after staged\n"))
	f.WriteFile("staged_new.txt", []byte("brand new staged file\n"))
	f.RunGit("add", "staged_edit.txt", "staged_new.txt")
	f.RunGit("mv", "old_name.txt", "new_name.txt")
	f.WriteFile("keep.txt", []byte("line1\nline2 modified\nline3\nline4\nline5\n"))
	f.RemoveFile("delete_me.txt")
	f.WriteFile("untracked.txt", []byte("hello untracked\n"))
	f.WriteFile("ignored.log", []byte("should stay ignored\n"))
	f.WriteFile(".review/.gitignore", []byte("sessions/\ncandidates/\nstats/\n*.lock\n"))
	f.WriteFile(".review/sessions/s1/session.json", []byte(`{"x":1}`))
	f.WriteFile(".review/candidates/c1.md", []byte("candidate"))
	f.WriteFile(".review/stats/events.jsonl", []byte("{}\n"))
	f.WriteFile("huge.bin", bytes.Repeat([]byte("a"), int(DefaultMaxUntrackedFileBytes)+1))
	f.WriteFile("nullbyte.dat", []byte("header\x00binary"))

	// Snapshot real git state AFTER staging user work — cr must never alter it.
	realState := f.SnapshotRealGitState()

	baseRef, baseTree, err := ResolveBaseRef(ctx, f.RepoDir, "")
	if err != nil {
		t.Fatalf("ResolveBaseRef: %v", err)
	}
	if baseRef != "main" {
		t.Fatalf("expected main, got %s", baseRef)
	}

	sessionDir := filepath.Join(f.RepoDir, ".review", "sessions", "test-6-rounds")
	var (
		prevTree     string
		untrackedBuf strings.Builder
	)
	untrackedBuf.WriteString("hello untracked\n")
	for round := 1; round <= 6; round++ {
		if round > 1 {
			fmt.Fprintf(&untrackedBuf, "round %d\n", round)
			f.WriteFile("untracked.txt", []byte(untrackedBuf.String()))
		}
		snap, err := Capture(ctx, CaptureOptions{
			RepoRoot:   f.RepoDir,
			SessionDir: sessionDir,
		})
		if err != nil {
			t.Fatalf("round %d Capture: %v", round, err)
		}
		if !isHexSHA(snap.TreeSHA) {
			t.Fatalf("round %d invalid tree SHA %q", round, snap.TreeSHA)
		}
		if _, statErr := os.Stat(filepath.Join(sessionDir, "tmp.index")); !os.IsNotExist(statErr) {
			t.Fatalf("round %d leaked tmp.index", round)
		}

		assertSkippedReason(t, snap.SkippedFiles, "huge.bin", ReasonExceedsMaxSize)
		assertSkippedReason(t, snap.SkippedFiles, "nullbyte.dat", ReasonBinaryFile)

		netDiff, err := DiffTrees(ctx, f.RepoDir, baseTree, snap.TreeSHA)
		if err != nil {
			t.Fatalf("round %d NetDiff: %v", round, err)
		}
		if netDiff.Empty {
			t.Fatalf("round %d expected non-empty net diff", round)
		}
		if round == 1 {
			assertRound1NetDiff(t, netDiff)
		} else {
			deltaDiff, deltaErr := DiffTrees(ctx, f.RepoDir, prevTree, snap.TreeSHA)
			if deltaErr != nil {
				t.Fatalf("round %d DeltaDiff: %v", round, deltaErr)
			}
			assertRoundDelta(t, round, deltaDiff)
		}
		prevTree = snap.TreeSHA
		f.AssertWorkspaceUntouched(realState)
	}
}

func assertRound1NetDiff(t *testing.T, netDiff DiffResult) {
	t.Helper()
	statusByPath := make(map[string]string, len(netDiff.Files))
	for _, cf := range netDiff.Files {
		statusByPath[cf.Path] = cf.Status
	}
	for path, wantStatus := range map[string]string{
		"committed.txt":   "A",
		"staged_edit.txt": "M",
		"staged_new.txt":  "A",
		"new_name.txt":    "R",
		"keep.txt":        "M",
		"delete_me.txt":   "D",
		"untracked.txt":   "A",
	} {
		if got := statusByPath[path]; got != wantStatus {
			t.Fatalf("file %s: expected status %q, got %q (all=%v)", path, wantStatus, got, statusByPath)
		}
	}
	for _, forbidden := range []string{"ignored.log", "huge.bin", "nullbyte.dat", ".review/.gitignore", ".review/sessions/s1/session.json", ".review/candidates/c1.md", ".review/stats/events.jsonl"} {
		if _, found := statusByPath[forbidden]; found {
			t.Fatalf("forbidden file %s leaked into NetDiff", forbidden)
		}
	}
	ranges := netDiff.RangesForFile("keep.txt")
	if len(ranges) != 1 || ranges[0].Start != 2 || ranges[0].End != 2 {
		t.Fatalf("expected exact keep.txt changed range [{2 2}], got %+v", ranges)
	}
}

func assertRoundDelta(t *testing.T, round int, deltaDiff DiffResult) {
	t.Helper()
	if len(deltaDiff.Files) != 1 || deltaDiff.Files[0].Path != "untracked.txt" {
		t.Fatalf("round %d expected delta on untracked.txt only, got %+v", round, deltaDiff.Files)
	}
	ranges := deltaDiff.RangesForFile("untracked.txt")
	if len(ranges) != 1 || ranges[0].Start != round || ranges[0].End != round {
		t.Fatalf("round %d expected untracked.txt range [{%d %d}], got %+v", round, round, round, ranges)
	}
	if !strings.Contains(deltaDiff.Patch, fmt.Sprintf("+round %d", round)) {
		t.Fatalf("round %d delta patch missing +round %d:\n%s", round, round, deltaDiff.Patch)
	}
}

func TestDiffTreesSameTreeAndPureDeletion(t *testing.T) {
	ctx := t.Context()
	f := testutil.NewRepoFixture(t)

	f.WriteFile("lines.txt", []byte("a\nb\nc\nd\ne\n"))
	f.CommitAll("add lines")
	baseTree := f.RunGit("rev-parse", "HEAD^{tree}")

	emptyDiff, err := DiffTrees(ctx, f.RepoDir, baseTree, baseTree)
	if err != nil {
		t.Fatalf("DiffTrees identical: %v", err)
	}
	if !emptyDiff.Empty || len(emptyDiff.Files) != 0 {
		t.Fatalf("expected empty diff, got %+v", emptyDiff)
	}

	f.WriteFile("lines.txt", []byte("a\nb\nd\ne\n"))
	snap, err := Capture(ctx, CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("Capture after deletion: %v", err)
	}
	diff, err := DiffTrees(ctx, f.RepoDir, baseTree, snap.TreeSHA)
	if err != nil {
		t.Fatalf("DiffTrees pure deletion: %v", err)
	}
	if diff.TotalDeleted != 1 || diff.TotalAdded != 0 {
		t.Fatalf("expected +0/-1, got +%d/-%d", diff.TotalAdded, diff.TotalDeleted)
	}
	ranges := diff.RangesForFile("lines.txt")
	if len(ranges) != 1 || ranges[0].Start != 3 || ranges[0].End != 3 {
		t.Fatalf("expected deletion range [{3 3}], got %+v", ranges)
	}
}

func assertSkippedReason(t *testing.T, skipped []SkippedFile, path, wantReason string) {
	t.Helper()
	for _, s := range skipped {
		if s.Path == path {
			if s.Reason != wantReason {
				t.Fatalf("skipped file %s: expected reason %q, got %q", path, wantReason, s.Reason)
			}
			return
		}
	}
	t.Fatalf("expected %s to be skipped with reason %q, got %+v", path, wantReason, skipped)
}
