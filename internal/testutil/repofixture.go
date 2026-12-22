// Package testutil provides shared offline test fixtures for cr's primary CLI seam.
package testutil

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// GitStateSnapshot records the real .git/index SHA-256 and HEAD commit SHA.
type GitStateSnapshot struct {
	IndexSHA256 string
	IndexExists bool
	HeadSHA     string
	HeadExists  bool
}

// RepoFixture manages an isolated temporary Git repository and HOME directory.
type RepoFixture struct {
	RepoDir       string
	HomeDir       string
	GitConfigPath string

	tb       testing.TB
	snapshot *GitStateSnapshot
}

// NewRepoFixture creates a real temporary Git repository with an isolated HOME,
// isolated Git config, and an initial commit on main.
func NewRepoFixture(tb testing.TB) *RepoFixture {
	tb.Helper()

	root := tb.TempDir()
	repoDir := filepath.Join(root, "repo")
	homeDir := filepath.Join(root, "home")
	gitConfigPath := filepath.Join(root, "gitconfig")

	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		tb.Fatalf("create repo dir: %v", err)
	}
	if err := os.MkdirAll(homeDir, 0o750); err != nil {
		tb.Fatalf("create home dir: %v", err)
	}
	if err := os.WriteFile(gitConfigPath, []byte(""), 0o600); err != nil {
		tb.Fatalf("create gitconfig: %v", err)
	}

	f := &RepoFixture{
		RepoDir:       repoDir,
		HomeDir:       homeDir,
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

// AssertWorkspaceUntouched verifies that .git/index raw bytes and HEAD SHA match
// the provided snapshot, or the latest snapshot taken by SnapshotRealGitState.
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

	return snap
}

func (f *RepoFixture) isolatedEnv() []string {
	env := make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "HOME=") ||
			strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") ||
			strings.HasPrefix(entry, "GIT_CONFIG_NOSYSTEM=") ||
			strings.HasPrefix(entry, "GIT_INDEX_FILE=") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"HOME="+f.HomeDir,
		"GIT_CONFIG_GLOBAL="+f.GitConfigPath,
		"GIT_CONFIG_NOSYSTEM=1",
	)
	return env
}
