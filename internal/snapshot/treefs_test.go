package snapshot

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"testing"

	"github.com/hryang/code-review/internal/testutil"
)

func TestTreeFSReadsSnapshotContentAndDirectories(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nconst V = 1\n"))
	f.WriteFile("README.md", []byte("# Snapshot\n"))
	f.WriteFile("bin.dat", []byte{0x00, 0x01, 0x02, 0xff})
	f.CommitAll("base")

	snap, err := Capture(t.Context(), CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	tree, err := OpenTreeFS(t.Context(), f.RepoDir, snap.TreeSHA)
	if err != nil {
		t.Fatalf("OpenTreeFS: %v", err)
	}
	defer func() { _ = tree.Close() }()

	got, err := fs.ReadFile(tree, "pkg/a/a.go")
	if err != nil {
		t.Fatalf("read pkg/a/a.go: %v", err)
	}
	if string(got) != "package a\n\nconst V = 1\n" {
		t.Fatalf("unexpected file content: %q", string(got))
	}

	bin, err := fs.ReadFile(tree, "bin.dat")
	if err != nil {
		t.Fatalf("read binary file: %v", err)
	}
	if !slices.Equal(bin, []byte{0x00, 0x01, 0x02, 0xff}) {
		t.Fatalf("binary content mismatch: %v", bin)
	}

	entries, err := fs.ReadDir(tree, "pkg")
	if err != nil {
		t.Fatalf("ReadDir pkg: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "a" || !entries[0].IsDir() {
		t.Fatalf("unexpected pkg entries: %+v", entries)
	}
	rootEntries, err := fs.ReadDir(tree, ".")
	if err != nil {
		t.Fatalf("ReadDir .: %v", err)
	}
	rootNames := make([]string, 0, len(rootEntries))
	for _, entry := range rootEntries {
		rootNames = append(rootNames, entry.Name())
	}
	slices.Sort(rootNames)
	if !slices.Equal(rootNames, []string{"README.md", "bin.dat", "pkg"}) {
		t.Fatalf("unexpected root entries: %v", rootNames)
	}
	info, err := fs.Stat(tree, "pkg/a/a.go")
	if err != nil {
		t.Fatalf("Stat pkg/a/a.go: %v", err)
	}
	if info.IsDir() || info.Size() != int64(len("package a\n\nconst V = 1\n")) {
		t.Fatalf("unexpected file info: %+v", info)
	}
	dirInfo, err := fs.Stat(tree, "pkg")
	if err != nil || !dirInfo.IsDir() {
		t.Fatalf("Stat pkg: info=%+v err=%v", dirInfo, err)
	}

	// The snapshot view must not follow concurrent working-tree edits.
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nconst V = 999\n"))
	again, err := fs.ReadFile(tree, "pkg/a/a.go")
	if err != nil {
		t.Fatalf("re-read snapshot file: %v", err)
	}
	if string(again) != "package a\n\nconst V = 1\n" {
		t.Fatalf("TreeFS leaked working-tree edit: %q", string(again))
	}

	if _, err := fs.ReadFile(tree, "missing.go"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing path error=%v, want fs.ErrNotExist", err)
	}
}

func TestTreeFSReusesBatchProcessAndCloses(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("a.txt", []byte("alpha\n"))
	f.WriteFile("b.txt", []byte("beta\n"))
	f.CommitAll("base")
	snap, err := Capture(t.Context(), CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	tree, err := OpenTreeFS(t.Context(), f.RepoDir, snap.TreeSHA)
	if err != nil {
		t.Fatalf("OpenTreeFS: %v", err)
	}
	if _, err := fs.ReadFile(tree, "a.txt"); err != nil {
		t.Fatalf("read a.txt: %v", err)
	}
	if tree.cmd == nil || tree.cmd.Process == nil {
		t.Fatal("expected git cat-file --batch process to start on first read")
	}
	pid := tree.cmd.Process.Pid
	if _, err := fs.ReadFile(tree, "b.txt"); err != nil {
		t.Fatalf("read b.txt: %v", err)
	}
	if tree.cmd.Process.Pid != pid {
		t.Fatalf("batch process restarted: pid %d -> %d", pid, tree.cmd.Process.Pid)
	}
	if err := tree.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := tree.Close(); err != nil {
		t.Fatalf("second Close should be idempotent: %v", err)
	}
	if tree.cmd.ProcessState == nil {
		t.Fatal("expected cat-file process to be waited and reaped on Close")
	}
	if _, err := fs.ReadFile(tree, "a.txt"); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("read after Close error=%v, want fs.ErrClosed", err)
	}
}

func TestTreeFSSkippedUntrackedFilesAreNotVisibleAndReadIsZeroWrite(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("tracked.go", []byte("package p\n"))
	f.CommitAll("base")
	f.WriteFile("big-untracked.txt", []byte("0123456789abcdef"))

	snap, err := Capture(t.Context(), CaptureOptions{RepoRoot: f.RepoDir, MaxUntrackedFileBytes: 4})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	foundSkipped := false
	for i := range snap.SkippedFiles {
		if snap.SkippedFiles[i].Path == "big-untracked.txt" {
			foundSkipped = true
		}
	}
	if !foundSkipped {
		t.Fatalf("expected big-untracked.txt in skipped files: %+v", snap.SkippedFiles)
	}

	tree, err := OpenTreeFS(t.Context(), f.RepoDir, snap.TreeSHA)
	if err != nil {
		t.Fatalf("OpenTreeFS: %v", err)
	}
	defer func() { _ = tree.Close() }()

	stateSnap := f.SnapshotRealGitState()
	if _, readErr := fs.ReadFile(tree, "tracked.go"); readErr != nil {
		t.Fatalf("read tracked.go: %v", readErr)
	}
	entries, err := fs.ReadDir(tree, ".")
	if err != nil {
		t.Fatalf("ReadDir .: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !slices.Contains(names, "tracked.go") || slices.Contains(names, "big-untracked.txt") {
		t.Fatalf("unexpected snapshot root entries: %v", names)
	}
	if _, err := fs.ReadFile(tree, "big-untracked.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("skipped untracked file error=%v, want fs.ErrNotExist", err)
	}
	if err := tree.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	f.AssertWorkspaceUntouched(stateSnap)
}

func TestTreeFSCanceledContextFailsReadAndClose(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("a.txt", []byte("alpha\n"))
	f.CommitAll("base")
	snap, err := Capture(t.Context(), CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	tree, err := OpenTreeFS(ctx, f.RepoDir, snap.TreeSHA)
	if err != nil {
		t.Fatalf("OpenTreeFS: %v", err)
	}
	if _, err := fs.ReadFile(tree, "a.txt"); err != nil {
		t.Fatalf("initial read: %v", err)
	}
	cancel()
	if _, err := fs.ReadFile(tree, "a.txt"); err == nil {
		t.Fatal("expected read to fail after context cancellation")
	}
	if err := tree.Close(); err != nil {
		t.Fatalf("Close after cancel: %v", err)
	}
}
