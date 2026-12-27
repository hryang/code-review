package statefs

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init", "-b", "main")
	run("config", "user.name", "Test")
	run("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	run("add", "README.md")
	run("commit", "-m", "init")
}

func TestResolveCRHomePrecedence(t *testing.T) {
	t.Setenv("CR_HOME", "/tmp/env-cr-home")

	got, err := ResolveCRHome("/tmp/explicit-cr-home", "/tmp/user-home")
	if err != nil {
		t.Fatalf("explicit ResolveCRHome: %v", err)
	}
	if got != "/tmp/explicit-cr-home" {
		t.Errorf("got %q, want /tmp/explicit-cr-home", got)
	}

	got, err = ResolveCRHome("", "/tmp/user-home")
	if err != nil {
		t.Fatalf("env ResolveCRHome: %v", err)
	}
	if got != "/tmp/env-cr-home" {
		t.Errorf("got %q, want /tmp/env-cr-home", got)
	}

	userHome := filepath.Join(t.TempDir(), "user-home")
	t.Setenv("CR_HOME", "")
	got, err = ResolveCRHome("", userHome)
	if err != nil {
		t.Fatalf("default ResolveCRHome: %v", err)
	}
	if got != filepath.Join(userHome, ".cr") {
		t.Errorf("got %q, want %q", got, filepath.Join(userHome, ".cr"))
	}
}

func TestResolveLayoutMultiWorktreeSharing(t *testing.T) {
	base := t.TempDir()
	mainRepo := filepath.Join(base, "my-app")
	if err := os.MkdirAll(mainRepo, 0o750); err != nil {
		t.Fatalf("mkdir main repo: %v", err)
	}
	initTestGitRepo(t, mainRepo)

	wtDir := filepath.Join(base, "my-app-wt")
	cmd := exec.CommandContext(t.Context(), "git", "-C", mainRepo, "worktree", "add", "-b", "feat", wtDir, "main")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, string(out))
	}

	crHome := filepath.Join(base, "cr-home")
	mainLayout, err := ResolveLayout(t.Context(), crHome, mainRepo)
	if err != nil {
		t.Fatalf("ResolveLayout(main): %v", err)
	}
	wtLayout, err := ResolveLayout(t.Context(), crHome, wtDir)
	if err != nil {
		t.Fatalf("ResolveLayout(wt): %v", err)
	}

	if mainLayout.RepoKey != wtLayout.RepoKey || mainLayout.RepoStateDir != wtLayout.RepoStateDir {
		t.Fatalf("expected shared RepoStateDir across worktrees: main=%q wt=%q", mainLayout.RepoStateDir, wtLayout.RepoStateDir)
	}
	if mainLayout.WorktreeKey == wtLayout.WorktreeKey || mainLayout.WorktreeStateDir == wtLayout.WorktreeStateDir {
		t.Fatalf("expected isolated WorktreeStateDir across worktrees: main=%q wt=%q", mainLayout.WorktreeStateDir, wtLayout.WorktreeStateDir)
	}
	if !strings.HasPrefix(mainLayout.RepoKey, "my-app-") {
		t.Errorf("expected slug prefix my-app-, got %q", mainLayout.RepoKey)
	}
}

func TestRepoRootConfinesWritesAndBlocksEscapes(t *testing.T) {
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	initTestGitRepo(t, repoDir)

	crHome := filepath.Join(base, "cr-home")
	layout, err := ResolveLayout(t.Context(), crHome, repoDir)
	if err != nil {
		t.Fatalf("ResolveLayout: %v", err)
	}

	// ReadOnly before creation fails cleanly without creating directories.
	if _, roErr := OpenRepoRootReadOnly(layout); roErr == nil {
		t.Fatal("expected OpenRepoRootReadOnly to fail before RepoStateDir exists")
	}

	rr, err := OpenRepoRoot(layout)
	if err != nil {
		t.Fatalf("OpenRepoRoot: %v", err)
	}
	defer func() { _ = rr.Close() }()

	// Atomic write, read, append, rename, remove inside root.
	if writeErr := rr.WriteFileAtomic("candidates/test.md", []byte("draft"), 0o600); writeErr != nil {
		t.Fatalf("WriteFileAtomic: %v", writeErr)
	}
	if renameErr := rr.Rename("candidates/test.md", "precedents/test.md"); renameErr != nil {
		t.Fatalf("Rename: %v", renameErr)
	}
	data, err := rr.ReadFile("precedents/test.md")
	if err != nil || string(data) != "draft" {
		t.Fatalf("ReadFile = %q, %v", string(data), err)
	}

	// Verify escape attempts are rejected.
	if escErr := rr.WriteFileAtomic("../escape.txt", []byte("bad"), 0o600); escErr == nil {
		t.Fatal("expected ../escape.txt write to be rejected")
	}
	absTarget := filepath.Join(repoDir, "pwned.txt")
	if absErr := rr.WriteFileAtomic(absTarget, []byte("bad"), 0o600); absErr == nil {
		t.Fatal("expected absolute path write to be rejected")
	}

	// Verify outward symlink inside RepoStateDir cannot mutate outsideFile via os.Root.
	outsideFile := filepath.Join(repoDir, "outside.txt")
	if outErr := os.WriteFile(outsideFile, []byte("original"), 0o600); outErr != nil {
		t.Fatalf("write outside file: %v", outErr)
	}
	linkPath := filepath.Join(layout.RepoStateDir, "link.txt")
	if linkErr := os.Symlink(outsideFile, linkPath); linkErr != nil {
		t.Fatalf("create outward symlink: %v", linkErr)
	}
	if appendFile, symAppendErr := rr.OpenAppend("link.txt", 0o600); symAppendErr == nil {
		_ = appendFile.Close()
		t.Fatal("expected OpenAppend through outward symlink to be rejected by os.Root")
	}
	if symWriteErr := rr.WriteFileAtomic("link.txt", []byte("replaced"), 0o600); symWriteErr != nil {
		t.Fatalf("WriteFileAtomic replacing symlink failed: %v", symWriteErr)
	}
	after, err := os.ReadFile(outsideFile)
	if err != nil || string(after) != "original" {
		t.Fatalf("outside file mutated: %q, %v", string(after), err)
	}
	if rmErr := rr.Remove("precedents/test.md"); rmErr != nil {
		t.Fatalf("Remove: %v", rmErr)
	}
}

func TestOpenDirRootAndRemoveTempDirConfinement(t *testing.T) {
	if _, err := OpenDirRoot(os.TempDir()); err == nil { //nolint:usetesting // intentionally verifies OpenDirRoot rejects os.TempDir() itself
		t.Fatal("expected OpenDirRoot to reject os.TempDir() itself")
	}
	if err := RemoveTempDir(os.TempDir()); err == nil { //nolint:usetesting // intentionally verifies RemoveTempDir rejects os.TempDir() itself
		t.Fatal("expected RemoveTempDir to reject os.TempDir() itself")
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	if _, openErr := OpenDirRoot(homeDir); openErr == nil {
		t.Fatalf("expected OpenDirRoot to reject path outside os.TempDir(): %s", homeDir)
	}
	if rmErr := RemoveTempDir(homeDir); rmErr == nil {
		t.Fatalf("expected RemoveTempDir to reject path outside os.TempDir(): %s", homeDir)
	}

	tmpDir, err := NewTempDir("cr-statefs-test-*")
	if err != nil {
		t.Fatalf("NewTempDir: %v", err)
	}
	root, err := OpenDirRoot(tmpDir)
	if err != nil {
		_ = RemoveTempDir(tmpDir)
		t.Fatalf("OpenDirRoot(tmpDir): %v", err)
	}
	if writeErr := WriteDirFile(root, "sub/ok.txt", []byte("ok"), 0o600); writeErr != nil {
		_ = root.Close()
		_ = RemoveTempDir(tmpDir)
		t.Fatalf("WriteDirFile: %v", writeErr)
	}
	if closeErr := root.Close(); closeErr != nil {
		t.Fatalf("root.Close: %v", closeErr)
	}
	if rmErr := RemoveTempDir(tmpDir); rmErr != nil {
		t.Fatalf("RemoveTempDir(tmpDir): %v", rmErr)
	}
}

func TestRejectCRHomeInsideRepoRoot(t *testing.T) {
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	initTestGitRepo(t, repoDir)

	insideCRHome := filepath.Join(repoDir, ".cr-inside")
	if _, err := ResolveLayout(t.Context(), insideCRHome, repoDir); err == nil {
		t.Fatal("expected ResolveLayout to reject CR_HOME inside repo root")
	}
	if _, err := ProbeStateDirWritable(insideCRHome, insideCRHome, repoDir); err == nil {
		t.Fatal("expected ProbeStateDirWritable to reject state directory inside repo root")
	}
	if _, err := os.Stat(insideCRHome); !os.IsNotExist(err) {
		t.Fatalf("expected %s not to be created, stat err=%v", insideCRHome, err)
	}

	if _, err := OpenRepoRoot(Layout{
		CRHome:       filepath.Join(base, "cr-home"),
		RepoRoot:     repoDir,
		RepoStateDir: filepath.Join(repoDir, "escape"),
	}); err == nil {
		t.Fatal("expected OpenRepoRoot to reject RepoStateDir outside CR_HOME / inside repo root")
	}
}

func TestLiveWorktreeKeys(t *testing.T) {
	base := t.TempDir()
	mainRepo := filepath.Join(base, "main-repo")
	if err := os.MkdirAll(mainRepo, 0o750); err != nil {
		t.Fatalf("mkdir main repo: %v", err)
	}
	initTestGitRepo(t, mainRepo)

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", mainRepo}, args...)...) //nolint:gosec // G204: test helper runs git in temp repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	crHome := filepath.Join(base, "cr-home")
	mainLayout, err := ResolveLayout(t.Context(), crHome, mainRepo)
	if err != nil {
		t.Fatalf("ResolveLayout(main): %v", err)
	}

	// Linked worktree created via symlinked parent to verify canonical hash inclusion.
	realLinkedDir := filepath.Join(base, "linked-real")
	if err = os.MkdirAll(realLinkedDir, 0o750); err != nil {
		t.Fatalf("mkdir realLinkedDir: %v", err)
	}
	linkParent := filepath.Join(base, "linked-sym")
	if err = os.Symlink(realLinkedDir, linkParent); err != nil {
		t.Fatalf("symlink linked-sym: %v", err)
	}
	symWT := filepath.Join(linkParent, "wt-sym")
	runGit("worktree", "add", "-b", "feat-sym", symWT, "main")

	removedWT := filepath.Join(base, "wt-removed")
	runGit("worktree", "add", "-b", "feat-rm", removedWT, "main")

	unprunedWT := filepath.Join(base, "wt-unpruned")
	runGit("worktree", "add", "-b", "feat-unpruned", unprunedWT, "main")

	symLayout, err := ResolveLayout(t.Context(), crHome, symWT)
	if err != nil {
		t.Fatalf("ResolveLayout(symWT): %v", err)
	}
	removedLayout, err := ResolveLayout(t.Context(), crHome, removedWT)
	if err != nil {
		t.Fatalf("ResolveLayout(removedWT): %v", err)
	}
	unprunedLayout, err := ResolveLayout(t.Context(), crHome, unprunedWT)
	if err != nil {
		t.Fatalf("ResolveLayout(unprunedWT): %v", err)
	}

	// Remove one cleanly with git worktree remove, delete another only on disk (unpruned).
	runGit("worktree", "remove", removedWT)
	if err = os.RemoveAll(unprunedWT); err != nil {
		t.Fatalf("RemoveAll unprunedWT: %v", err)
	}

	live, err := LiveWorktreeKeys(t.Context(), mainRepo, "current-key")
	if err != nil {
		t.Fatalf("LiveWorktreeKeys: %v", err)
	}
	if !live["current-key"] {
		t.Errorf("expected current-key in live set")
	}
	if !live[mainLayout.WorktreeKey] {
		t.Errorf("expected main worktree key %q in live set", mainLayout.WorktreeKey)
	}
	if !live[symLayout.WorktreeKey] {
		t.Errorf("expected canonical symlink worktree key %q in live set", symLayout.WorktreeKey)
	}
	if live[removedLayout.WorktreeKey] {
		t.Errorf("did not expect removed worktree key %q in live set", removedLayout.WorktreeKey)
	}
	if live[unprunedLayout.WorktreeKey] {
		t.Errorf("did not expect unpruned deleted worktree key %q in live set", unprunedLayout.WorktreeKey)
	}

	// Querying via symlinked worktree root also resolves canonical hashes cleanly.
	symLive, err := LiveWorktreeKeys(t.Context(), symWT, "")
	if err != nil {
		t.Fatalf("LiveWorktreeKeys(symWT): %v", err)
	}
	if !symLive[symLayout.WorktreeKey] || !symLive[mainLayout.WorktreeKey] {
		t.Errorf("expected symlinked query to include canonical symWT and main keys: %v", symLive)
	}

	// Invalid repo roots fail closed with an error.
	notARepo := filepath.Join(base, "not-a-repo")
	if err := os.MkdirAll(notARepo, 0o750); err != nil {
		t.Fatalf("mkdir not-a-repo: %v", err)
	}
	if _, err := LiveWorktreeKeys(t.Context(), notARepo, ""); err == nil {
		t.Errorf("expected error for non-git directory")
	}
	if _, err := LiveWorktreeKeys(t.Context(), "", ""); err == nil {
		t.Errorf("expected error for empty repoRoot")
	}
}

func TestOpenExistingLockFile(t *testing.T) {
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	initTestGitRepo(t, repoDir)

	crHome := filepath.Join(base, "cr-home")
	layout, err := ResolveLayout(t.Context(), crHome, repoDir)
	if err != nil {
		t.Fatalf("ResolveLayout: %v", err)
	}
	rr, err := OpenRepoRoot(layout)
	if err != nil {
		t.Fatalf("OpenRepoRoot: %v", err)
	}
	defer func() { _ = rr.Close() }()

	missingDir := rr.WorktreeRel("missing-sessions")
	if f, openErr := rr.OpenExistingLockFile(missingDir, "state.lock", 0o600); openErr == nil {
		_ = f.Close()
		t.Fatal("expected error when lock directory does not exist")
	}
	if _, statErr := rr.Stat(missingDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected missing dir not to be created, stat err=%v", statErr)
	}

	existingDir := rr.WorktreeRel("sessions")
	if err = rr.MkdirAll(existingDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for _, badName := range []string{"sub/state.lock", `sub\state.lock`, "..", "a..b.lock", ".", ""} {
		if f, openErr := rr.OpenExistingLockFile(existingDir, badName, 0o600); openErr == nil {
			_ = f.Close()
			t.Errorf("expected invalid lock file name %q to be rejected", badName)
		}
	}

	lockFile, err := rr.OpenExistingLockFile(existingDir, "state.lock", 0o600)
	if err != nil {
		t.Fatalf("OpenExistingLockFile on existing dir: %v", err)
	}
	if err := lockFile.Close(); err != nil {
		t.Fatalf("lockFile.Close: %v", err)
	}
	if _, err := rr.Stat(existingDir + "/state.lock"); err != nil {
		t.Fatalf("expected lock file to exist inside %s: %v", existingDir, err)
	}
}
