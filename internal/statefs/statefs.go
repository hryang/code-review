// Package statefs confines all cr runtime state writes to CR_HOME (~/.cr/)
// using Go 1.27 os.Root capability handles so the reviewed repository remains
// strictly read-only.
package statefs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultCRDirName = ".cr"
	metaFileName     = "meta.json"
	reposDirName     = "repos"
	worktreesDirName = "worktrees"
	lensesDirName    = "lenses"
	cacheDirName     = "cache"
	configFileName   = "config.yaml"
	hashPrefixLen    = 8
)

// Layout describes all resolved CR_HOME paths for a repository and worktree.
type Layout struct {
	CRHome           string
	ConfigPath       string
	GlobalLensesDir  string
	LensCacheDir     string
	RepoKey          string
	RepoStateDir     string
	WorktreeKey      string
	WorktreeStateDir string
	RepoRoot         string
	GitCommonDir     string
}

type repoMeta struct {
	RepoRoot     string `json:"repo_root"`
	GitCommonDir string `json:"git_common_dir"`
	UpdatedAt    string `json:"updated_at"`
}

// RepoRoot wraps a Go 1.27 os.Root handle anchored strictly at Layout.RepoStateDir.
type RepoRoot struct {
	layout Layout
	root   *os.Root
}

// ResolveCRHome resolves the CR_HOME root directory using precedence:
// explicitCRHome > CR_HOME env var > filepath.Join(homeDir, ".cr").
func ResolveCRHome(explicitCRHome, homeDir string) (string, error) {
	if trimmed := strings.TrimSpace(explicitCRHome); trimmed != "" {
		return cleanAbsPath(trimmed)
	}
	if env := strings.TrimSpace(os.Getenv("CR_HOME")); env != "" {
		return cleanAbsPath(env)
	}
	home := strings.TrimSpace(homeDir)
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory for CR_HOME: %w", err)
		}
	}
	return cleanAbsPath(filepath.Join(home, defaultCRDirName))
}

// ResolveLayout computes the repository and worktree state layout under crHome
// using read-only git inspection of repoRoot.
func ResolveLayout(ctx context.Context, crHome, repoRoot string) (Layout, error) {
	resolvedHome, err := cleanAbsPath(crHome)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve CR_HOME: %w", err)
	}
	if strings.TrimSpace(repoRoot) == "" {
		return Layout{}, errors.New("repo root is required")
	}
	canonicalRepo, err := canonicalPath(repoRoot)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve repo root %q: %w", repoRoot, err)
	}

	commonDir, err := resolveGitCommonDir(ctx, canonicalRepo)
	if err != nil {
		return Layout{}, err
	}
	canonicalCommon, err := canonicalPath(commonDir)
	if err != nil {
		canonicalCommon = filepath.Clean(commonDir)
	}

	slugBase := filepath.Base(canonicalCommon)
	if slugBase == ".git" {
		slugBase = filepath.Base(filepath.Dir(canonicalCommon))
	}
	slug := sanitizeSlug(slugBase)
	repoKey := slug + "-" + shortHash(canonicalCommon)
	wtKey := shortHash(canonicalRepo)

	repoStateDir := filepath.Join(resolvedHome, reposDirName, repoKey)
	wtStateDir := filepath.Join(repoStateDir, worktreesDirName, wtKey)

	return Layout{
		CRHome:           resolvedHome,
		ConfigPath:       filepath.Join(resolvedHome, configFileName),
		GlobalLensesDir:  filepath.Join(resolvedHome, lensesDirName),
		LensCacheDir:     filepath.Join(resolvedHome, cacheDirName, lensesDirName),
		RepoKey:          repoKey,
		RepoStateDir:     repoStateDir,
		WorktreeKey:      wtKey,
		WorktreeStateDir: wtStateDir,
		RepoRoot:         canonicalRepo,
		GitCommonDir:     canonicalCommon,
	}, nil
}

// OpenRepoRoot ensures layout.RepoStateDir exists, opens an os.Root handle anchored
// to it, and atomically records meta.json.
func OpenRepoRoot(layout Layout) (*RepoRoot, error) { //nolint:gocritic // value param matches public statefs API
	if strings.TrimSpace(layout.RepoStateDir) == "" {
		return nil, errors.New("repo state directory is required")
	}
	if err := os.MkdirAll(layout.RepoStateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create repo state dir %s: %w", layout.RepoStateDir, err)
	}
	root, err := os.OpenRoot(layout.RepoStateDir)
	if err != nil {
		return nil, fmt.Errorf("open repo state root %s: %w", layout.RepoStateDir, err)
	}
	rr := &RepoRoot{layout: layout, root: root}
	metaBytes, err := json.MarshalIndent(repoMeta{
		RepoRoot:     layout.RepoRoot,
		GitCommonDir: layout.GitCommonDir,
		UpdatedAt:    time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	if err == nil {
		metaBytes = append(metaBytes, '\n')
		_ = rr.WriteFileAtomic(metaFileName, metaBytes, 0o600)
	}
	return rr, nil
}

// OpenRepoRootReadOnly opens an existing layout.RepoStateDir without creating
// directories or updating meta.json.
func OpenRepoRootReadOnly(layout Layout) (*RepoRoot, error) { //nolint:gocritic // value param matches public statefs API
	if strings.TrimSpace(layout.RepoStateDir) == "" {
		return nil, errors.New("repo state directory is required")
	}
	root, err := os.OpenRoot(layout.RepoStateDir)
	if err != nil {
		return nil, fmt.Errorf("open repo state root %s: %w", layout.RepoStateDir, err)
	}
	return &RepoRoot{layout: layout, root: root}, nil
}

// Layout returns the resolved Layout backing this RepoRoot handle.
func (r *RepoRoot) Layout() Layout {
	return r.layout
}

// WorktreeRel builds a slash-separated path relative to RepoStateDir under the
// current worktree's isolated subdirectory.
func (r *RepoRoot) WorktreeRel(elem ...string) string {
	parts := make([]string, 0, len(elem)+2)
	parts = append(parts, worktreesDirName, r.layout.WorktreeKey)
	for _, e := range elem {
		trimmed := strings.TrimSpace(filepath.ToSlash(e))
		if trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return path.Join(parts...)
}

// MkdirAll creates rel and any missing parent directories inside RepoStateDir.
func (r *RepoRoot) MkdirAll(rel string, perm os.FileMode) error {
	clean, err := sanitizeRelPath(rel)
	if err != nil {
		return err
	}
	if clean == "." {
		return nil
	}
	if err := r.root.MkdirAll(filepath.FromSlash(clean), perm); err != nil {
		return fmt.Errorf("mkdir %s: %w", clean, err)
	}
	return nil
}

// Open opens rel read-only inside RepoStateDir.
func (r *RepoRoot) Open(rel string) (*os.File, error) {
	clean, err := sanitizeRelPath(rel)
	if err != nil {
		return nil, err
	}
	return r.root.Open(filepath.FromSlash(clean))
}

// ReadFile reads rel inside RepoStateDir.
func (r *RepoRoot) ReadFile(rel string) ([]byte, error) {
	clean, err := sanitizeRelPath(rel)
	if err != nil {
		return nil, err
	}
	return r.root.ReadFile(filepath.FromSlash(clean))
}

// ReadDir reads directory entries for rel inside RepoStateDir.
func (r *RepoRoot) ReadDir(rel string) ([]os.DirEntry, error) {
	clean, err := sanitizeRelPath(rel)
	if err != nil {
		return nil, err
	}
	f, err := r.root.Open(filepath.FromSlash(clean))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.ReadDir(-1)
}

// Stat returns file info for rel inside RepoStateDir.
func (r *RepoRoot) Stat(rel string) (os.FileInfo, error) {
	clean, err := sanitizeRelPath(rel)
	if err != nil {
		return nil, err
	}
	return r.root.Stat(filepath.FromSlash(clean))
}

// WriteFileAtomic writes data to a temporary sibling file inside RepoStateDir
// and atomically renames it over rel.
func (r *RepoRoot) WriteFileAtomic(rel string, data []byte, perm os.FileMode) error {
	clean, err := sanitizeRelPath(rel)
	if err != nil {
		return err
	}
	dir := path.Dir(clean)
	if dir != "." && dir != "" {
		if mkErr := r.root.MkdirAll(filepath.FromSlash(dir), 0o700); mkErr != nil {
			return fmt.Errorf("create parent %s: %w", dir, mkErr)
		}
	}

	base := path.Base(clean)
	tmpRel := path.Join(dir, fmt.Sprintf(".%s.tmp-%d", base, time.Now().UnixNano()))
	tmpFile, err := r.root.OpenFile(filepath.FromSlash(tmpRel), os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return fmt.Errorf("create temp file %s: %w", tmpRel, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = r.root.Remove(filepath.FromSlash(tmpRel))
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp file %s: %w", tmpRel, err)
	}
	if err := tmpFile.Chmod(perm); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod temp file %s: %w", tmpRel, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpRel, err)
	}
	if err := r.root.Rename(filepath.FromSlash(tmpRel), filepath.FromSlash(clean)); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpRel, clean, err)
	}
	cleanup = false
	return nil
}

// OpenAppend opens rel for append-only writes inside RepoStateDir, creating missing parents.
func (r *RepoRoot) OpenAppend(rel string, perm os.FileMode) (*os.File, error) {
	clean, err := sanitizeRelPath(rel)
	if err != nil {
		return nil, err
	}
	dir := path.Dir(clean)
	if dir != "." && dir != "" {
		if err := r.root.MkdirAll(filepath.FromSlash(dir), 0o700); err != nil {
			return nil, fmt.Errorf("create parent %s: %w", dir, err)
		}
	}
	return r.root.OpenFile(filepath.FromSlash(clean), os.O_CREATE|os.O_APPEND|os.O_WRONLY, perm)
}

// OpenLockFile opens or creates rel for advisory file locking inside RepoStateDir.
func (r *RepoRoot) OpenLockFile(rel string, perm os.FileMode) (*os.File, error) {
	clean, err := sanitizeRelPath(rel)
	if err != nil {
		return nil, err
	}
	dir := path.Dir(clean)
	if dir != "." && dir != "" {
		if err := r.root.MkdirAll(filepath.FromSlash(dir), 0o700); err != nil {
			return nil, fmt.Errorf("create parent %s: %w", dir, err)
		}
	}
	return r.root.OpenFile(filepath.FromSlash(clean), os.O_CREATE|os.O_RDWR, perm)
}

// Rename atomically renames oldRel to newRel within RepoStateDir.
func (r *RepoRoot) Rename(oldRel, newRel string) error {
	cleanOld, err := sanitizeRelPath(oldRel)
	if err != nil {
		return err
	}
	cleanNew, err := sanitizeRelPath(newRel)
	if err != nil {
		return err
	}
	newDir := path.Dir(cleanNew)
	if newDir != "." && newDir != "" {
		if err := r.root.MkdirAll(filepath.FromSlash(newDir), 0o700); err != nil {
			return fmt.Errorf("create parent %s: %w", newDir, err)
		}
	}
	return r.root.Rename(filepath.FromSlash(cleanOld), filepath.FromSlash(cleanNew))
}

// Remove deletes rel within RepoStateDir.
func (r *RepoRoot) Remove(rel string) error {
	clean, err := sanitizeRelPath(rel)
	if err != nil {
		return err
	}
	return r.root.Remove(filepath.FromSlash(clean))
}

// RemoveAll recursively removes rel within RepoStateDir.
func (r *RepoRoot) RemoveAll(rel string) error {
	clean, err := sanitizeRelPath(rel)
	if err != nil {
		return err
	}
	return r.root.RemoveAll(filepath.FromSlash(clean))
}

// Close releases the underlying os.Root directory file descriptor.
func (r *RepoRoot) Close() error {
	if r == nil || r.root == nil {
		return nil
	}
	return r.root.Close()
}

// NewTempDir creates a temporary directory under os.TempDir().
func NewTempDir(pattern string) (string, error) {
	return os.MkdirTemp("", pattern)
}

// RemoveTempDir removes a temporary directory created by NewTempDir.
func RemoveTempDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	return os.RemoveAll(dir)
}

// OpenDirRoot opens a Go 1.27 os.Root scoped strictly to dir.
func OpenDirRoot(dir string) (*os.Root, error) {
	return os.OpenRoot(dir)
}

// WriteDirFile creates missing parent directories and writes rel inside root.
func WriteDirFile(root *os.Root, rel string, data []byte, perm os.FileMode) error {
	clean, err := sanitizeRelPath(rel)
	if err != nil {
		return err
	}
	dir := path.Dir(clean)
	if dir != "." && dir != "" {
		if err := root.MkdirAll(filepath.FromSlash(dir), 0o750); err != nil {
			return fmt.Errorf("create dir %s: %w", dir, err)
		}
	}
	return root.WriteFile(filepath.FromSlash(clean), data, perm)
}

func resolveGitCommonDir(ctx context.Context, repoRoot string) (string, error) {
	out, err := runGitRevParse(ctx, repoRoot, "--path-format=absolute", "--git-common-dir")
	if err == nil && out != "" {
		return out, nil
	}
	// Fallback for older Git versions lacking --path-format=absolute.
	out, err = runGitRevParse(ctx, repoRoot, "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("resolve git common dir for %s: %w", repoRoot, err)
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(repoRoot, out)
	}
	return filepath.Clean(out), nil
}

func runGitRevParse(ctx context.Context, repoRoot string, args ...string) (string, error) {
	fullArgs := append([]string{"-C", repoRoot, "rev-parse"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return "", err
		}
		return "", fmt.Errorf("%w: %s", err, msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func cleanAbsPath(p string) (string, error) {
	abs, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	return abs, nil
}

func canonicalPath(p string) (string, error) {
	abs, err := cleanAbsPath(p)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return abs, nil
		}
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:hashPrefixLen]
}

func sanitizeSlug(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	b.Grow(len(lower))
	prevDash := false
	for _, r := range lower {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "repo"
	}
	if len(slug) > 32 {
		slug = strings.TrimRight(slug[:32], "-")
	}
	return slug
}

func sanitizeRelPath(rel string) (string, error) {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" {
		return "", errors.New("relative path must not be empty")
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "\\") {
		return "", fmt.Errorf("absolute path %q is not allowed in statefs", rel)
	}
	slashed := strings.ReplaceAll(trimmed, "\\", "/")
	cleaned := path.Clean(slashed)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("path %q escapes statefs root", rel)
	}
	return cleaned, nil
}
