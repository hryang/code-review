// Package testutil provides shared offline test fixtures for cr's primary CLI seam.
package testutil

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/statefs"
)

// GitStateSnapshot records the real .git/index SHA-256, HEAD commit SHA, and
// a full tree digest of RepoDir (excluding .git/objects loose content blobs).
type GitStateSnapshot struct {
	IndexSHA256 string
	IndexExists bool
	HeadSHA     string
	HeadExists  bool
	TreeEntries map[string]string
}

// RepoFixture manages an isolated temporary Git repository, HOME directory, and CR_HOME.
type RepoFixture struct {
	RepoDir       string
	HomeDir       string
	CRHome        string
	GitConfigPath string

	tb       testing.TB
	snapshot *GitStateSnapshot
}

// NewRepoFixture creates a real temporary Git repository with an isolated HOME,
// isolated CR_HOME, isolated Git config, and an initial commit on main.
func NewRepoFixture(tb testing.TB) *RepoFixture {
	tb.Helper()

	root := tb.TempDir()
	repoDir := filepath.Join(root, "repo")
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr-home")
	gitConfigPath := filepath.Join(root, "gitconfig")

	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		tb.Fatalf("create repo dir: %v", err)
	}
	if err := os.MkdirAll(homeDir, 0o750); err != nil {
		tb.Fatalf("create home dir: %v", err)
	}
	if err := os.MkdirAll(crHome, 0o700); err != nil {
		tb.Fatalf("create cr-home dir: %v", err)
	}
	if err := os.WriteFile(gitConfigPath, []byte(""), 0o600); err != nil {
		tb.Fatalf("create gitconfig: %v", err)
	}

	f := &RepoFixture{
		RepoDir:       repoDir,
		HomeDir:       homeDir,
		CRHome:        crHome,
		GitConfigPath: gitConfigPath,
		tb:            tb,
	}

	f.RunGit("init", "-b", "main")
	f.RunGit("config", "user.name", "CR Test User")
	f.RunGit("config", "user.email", "cr-test@example.com")
	f.RunGit("config", "commit.gpgsign", "false")
	f.WriteFile("README.md", []byte("# Test Repo\n"))
	f.CommitAll("initial commit")

	return f
}

// Layout resolves the CR_HOME statefs.Layout for RepoDir.
func (f *RepoFixture) Layout() statefs.Layout {
	f.tb.Helper()
	layout, err := statefs.ResolveLayout(f.tb.Context(), f.CRHome, f.RepoDir)
	if err != nil {
		f.tb.Fatalf("ResolveLayout: %v", err)
	}
	return layout
}

// RepoStateDir returns the CR_HOME repository state directory for RepoDir.
func (f *RepoFixture) RepoStateDir() string {
	f.tb.Helper()
	return f.Layout().RepoStateDir
}

// OpenRepoRoot opens (creating if needed) the statefs.RepoRoot for RepoDir
// and registers Close with tb.Cleanup.
func (f *RepoFixture) OpenRepoRoot() *statefs.RepoRoot {
	f.tb.Helper()
	rr, err := statefs.OpenRepoRoot(f.Layout())
	if err != nil {
		f.tb.Fatalf("OpenRepoRoot: %v", err)
	}
	f.tb.Cleanup(func() { _ = rr.Close() })
	return rr
}

// WritePrecedent formats and writes an accepted Precedent under CR_HOME precedents/.
func (f *RepoFixture) WritePrecedent(p memory.Precedent) string { //nolint:gocritic // value param matches test helper ergonomics
	f.tb.Helper()
	data, err := memory.FormatPrecedent(&p)
	if err != nil {
		f.tb.Fatalf("FormatPrecedent(%s): %v", p.ID, err)
	}
	rr := f.OpenRepoRoot()
	rel := filepath.Join("precedents", p.ID+".md")
	if err := rr.WriteFileAtomic(rel, data, 0o600); err != nil {
		f.tb.Fatalf("write precedent %s: %v", p.ID, err)
	}
	return filepath.Join(rr.Layout().RepoStateDir, rel)
}

// WriteCandidate formats and writes a candidate Precedent under CR_HOME candidates/.
func (f *RepoFixture) WriteCandidate(p memory.Precedent) string { //nolint:gocritic // value param matches test helper ergonomics
	f.tb.Helper()
	rr := f.OpenRepoRoot()
	pPath, err := memory.DraftCandidate(rr, p)
	if err != nil {
		f.tb.Fatalf("DraftCandidate(%s): %v", p.ID, err)
	}
	return pPath
}

// WriteConfig writes <CRHome>/config.yaml with content.
func (f *RepoFixture) WriteConfig(content string) string {
	f.tb.Helper()
	cfgPath := filepath.Join(f.CRHome, "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		f.tb.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		f.tb.Fatalf("write config.yaml: %v", err)
	}
	return cfgPath
}

// WriteFile creates or overwrites a file relative to RepoDir.
func (f *RepoFixture) WriteFile(relPath string, content []byte) {
	f.tb.Helper()

	fullPath := filepath.Join(f.RepoDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o750); err != nil {
		f.tb.Fatalf("mkdir for %s: %v", relPath, err)
	}
	if err := os.WriteFile(fullPath, content, 0o600); err != nil {
		f.tb.Fatalf("write %s: %v", relPath, err)
	}
}

// RemoveFile deletes a file relative to RepoDir.
func (f *RepoFixture) RemoveFile(relPath string) {
	f.tb.Helper()

	fullPath := filepath.Join(f.RepoDir, filepath.FromSlash(relPath))
	if err := os.Remove(fullPath); err != nil {
		f.tb.Fatalf("remove %s: %v", relPath, err)
	}
}

// RunGit executes a git command inside RepoDir using the isolated HOME and Git config.
func (f *RepoFixture) RunGit(args ...string) string {
	f.tb.Helper()

	ctx := f.tb.Context()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = f.RepoDir
	cmd.Env = f.isolatedEnv()

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		f.tb.Fatalf("git %s failed: %v\nstderr: %s\nstdout: %s",
			strings.Join(args, " "), err, stderr.String(), stdout.String())
	}
	return strings.TrimSpace(stdout.String())
}

// AddBranch creates and checks out a new branch in RepoDir.
func (f *RepoFixture) AddBranch(name string) {
	f.tb.Helper()
	f.RunGit("checkout", "-b", name)
}

// CommitAll stages all changes and creates a commit with the provided message.
func (f *RepoFixture) CommitAll(message string) {
	f.tb.Helper()
	f.RunGit("add", "-A")
	f.RunGit("commit", "-m", message)
}

// SnapshotRealGitState records the raw SHA-256 digest of .git/index and the HEAD SHA.
func (f *RepoFixture) SnapshotRealGitState() GitStateSnapshot {
	f.tb.Helper()

	snap := f.readGitState()
	copied := snap
	f.snapshot = &copied
	return snap
}

// AssertGitIndexAndHeadUntouched verifies that .git/index raw bytes and HEAD SHA match
// the provided snapshot, or the latest snapshot taken by SnapshotRealGitState.
func (f *RepoFixture) AssertGitIndexAndHeadUntouched(snap ...GitStateSnapshot) {
	f.tb.Helper()

	var expected GitStateSnapshot
	switch {
	case len(snap) > 0:
		expected = snap[0]
	case f.snapshot != nil:
		expected = *f.snapshot
	default:
		f.tb.Fatalf("AssertGitIndexAndHeadUntouched called before SnapshotRealGitState")
		return
	}

	got := f.readGitState()
	if got.IndexExists != expected.IndexExists || got.IndexSHA256 != expected.IndexSHA256 {
		f.tb.Fatalf("real .git/index changed: expected exists=%v sha256=%s, got exists=%v sha256=%s",
			expected.IndexExists, expected.IndexSHA256, got.IndexExists, got.IndexSHA256)
	}
	if got.HeadExists != expected.HeadExists || got.HeadSHA != expected.HeadSHA {
		f.tb.Fatalf("HEAD changed: expected exists=%v sha=%s, got exists=%v sha=%s",
			expected.HeadExists, expected.HeadSHA, got.HeadExists, got.HeadSHA)
	}
}

// AssertWorkspaceUntouched verifies that .git/index raw bytes, HEAD SHA, and the
// full RepoDir file tree match the snapshot, and that no .review directory exists.
func (f *RepoFixture) AssertWorkspaceUntouched(snap ...GitStateSnapshot) {
	f.tb.Helper()

	var expected GitStateSnapshot
	switch {
	case len(snap) > 0:
		expected = snap[0]
	case f.snapshot != nil:
		expected = *f.snapshot
	default:
		f.tb.Fatalf("AssertWorkspaceUntouched called before SnapshotRealGitState")
		return
	}

	got := f.readGitState()
	if got.IndexExists != expected.IndexExists || got.IndexSHA256 != expected.IndexSHA256 {
		f.tb.Fatalf("real .git/index changed: expected exists=%v sha256=%s, got exists=%v sha256=%s",
			expected.IndexExists, expected.IndexSHA256, got.IndexExists, got.IndexSHA256)
	}
	if got.HeadExists != expected.HeadExists || got.HeadSHA != expected.HeadSHA {
		f.tb.Fatalf("HEAD changed: expected exists=%v sha=%s, got exists=%v sha=%s",
			expected.HeadExists, expected.HeadSHA, got.HeadExists, got.HeadSHA)
	}
	if _, err := os.Stat(filepath.Join(f.RepoDir, ".review")); !errors.Is(err, os.ErrNotExist) {
		f.tb.Fatalf("unexpected .review directory/file under RepoDir (err=%v)", err)
	}
	assertTreeEqual(f.tb, expected.TreeEntries, got.TreeEntries)
}

func assertTreeEqual(tb testing.TB, want, got map[string]string) {
	tb.Helper()
	var diffs []string
	for k, wv := range want {
		if gv, ok := got[k]; !ok {
			diffs = append(diffs, "removed: "+k)
		} else if gv != wv {
			diffs = append(diffs, "modified: "+k)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			diffs = append(diffs, "created: "+k)
		}
	}
	if len(diffs) > 0 {
		sort.Strings(diffs)
		tb.Fatalf("RepoDir tree changed unexpectedly:\n  %s", strings.Join(diffs, "\n  "))
	}
}

func (f *RepoFixture) snapshotTreeEntries() map[string]string {
	f.tb.Helper()
	repoRoot, openErr := os.OpenRoot(f.RepoDir)
	if openErr != nil {
		f.tb.Fatalf("open RepoDir root: %v", openErr)
	}
	defer func() { _ = repoRoot.Close() }()
	entries := make(map[string]string)
	err := filepath.WalkDir(f.RepoDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(f.RepoDir, p)
		if relErr != nil || rel == "." {
			return relErr
		}
		slash := filepath.ToSlash(rel)
		if slash == ".git/objects" || strings.HasPrefix(slash, ".git/objects/") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			entries[slash] = "dir"
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			entries[slash] = "symlink:" + target
			return nil
		}
		data, err := repoRoot.ReadFile(rel)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		entries[slash] = "file:" + hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		f.tb.Fatalf("walk RepoDir for snapshot: %v", err)
	}
	return entries
}

func (f *RepoFixture) readGitState() GitStateSnapshot {
	f.tb.Helper()

	var snap GitStateSnapshot

	indexPath := filepath.Clean(filepath.Join(f.RepoDir, ".git", "index"))
	indexBytes, err := os.ReadFile(indexPath)
	switch {
	case err == nil:
		sum := sha256.Sum256(indexBytes)
		snap.IndexExists = true
		snap.IndexSHA256 = hex.EncodeToString(sum[:])
	case errors.Is(err, os.ErrNotExist):
		snap.IndexExists = false
	default:
		f.tb.Fatalf("read .git/index: %v", err)
	}

	ctx := f.tb.Context()
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "HEAD")
	cmd.Dir = f.RepoDir
	cmd.Env = f.isolatedEnv()
	out, err := cmd.Output()
	if err == nil {
		snap.HeadExists = true
		snap.HeadSHA = strings.TrimSpace(string(out))
	} else {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			snap.HeadExists = false
		} else {
			f.tb.Fatalf("read HEAD: %v", err)
		}
	}

	snap.TreeEntries = f.snapshotTreeEntries()
	return snap
}

func (f *RepoFixture) isolatedEnv() []string {
	env := make([]string, 0, len(os.Environ())+4)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "HOME=") ||
			strings.HasPrefix(entry, "CR_HOME=") ||
			strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") ||
			strings.HasPrefix(entry, "GIT_CONFIG_NOSYSTEM=") ||
			strings.HasPrefix(entry, "GIT_INDEX_FILE=") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"HOME="+f.HomeDir,
		"CR_HOME="+f.CRHome,
		"GIT_CONFIG_GLOBAL="+f.GitConfigPath,
		"GIT_CONFIG_NOSYSTEM=1",
	)
	return env
}
