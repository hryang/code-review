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
	"slices"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/procgroup"
)

const (
	defaultCRDirName    = ".cr"
	metaFileName        = "meta.json"
	reposDirName        = "repos"
	worktreesDirName    = "worktrees"
	lensesDirName       = "lenses"
	cacheDirName        = "cache"
	configFileName      = "config.yaml"
	hashPrefixLen       = 8
	worktreeListTimeout = 5 * time.Second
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
	if within, _, checkErr := isWithinDir(resolvedHome, canonicalRepo); checkErr != nil {
		return Layout{}, fmt.Errorf("validate CR_HOME %q against repo root %q: %w", resolvedHome, canonicalRepo, checkErr)
	} else if within {
		return Layout{}, fmt.Errorf("CR_HOME %s must not reside inside reviewed repository %s", resolvedHome, canonicalRepo)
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
	if strings.TrimSpace(layout.CRHome) == "" {
		return nil, errors.New("CR_HOME is required")
	}
	if strings.TrimSpace(layout.RepoStateDir) == "" {
		return nil, errors.New("repo state directory is required")
	}
	if _, strictSub, err := isWithinDir(layout.RepoStateDir, layout.CRHome); err != nil {
		return nil, fmt.Errorf("validate repo state dir %s: %w", layout.RepoStateDir, err)
	} else if !strictSub {
		return nil, fmt.Errorf("repo state dir %s must be a strict subdirectory of CR_HOME %s", layout.RepoStateDir, layout.CRHome)
	}
	if strings.TrimSpace(layout.RepoRoot) != "" {
		if within, _, err := isWithinDir(layout.RepoStateDir, layout.RepoRoot); err != nil {
			return nil, fmt.Errorf("validate repo state dir %s against repo root %s: %w", layout.RepoStateDir, layout.RepoRoot, err)
		} else if within {
			return nil, fmt.Errorf("repo state dir %s must not reside inside reviewed repository %s", layout.RepoStateDir, layout.RepoRoot)
		}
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

// OpenExistingLockFile opens or creates a single lock file inside an existing
// directory under RepoStateDir without creating missing directories.
func (r *RepoRoot) OpenExistingLockFile(dirRel, fileName string, perm os.FileMode) (*os.File, error) {
	cleanDir, err := sanitizeRelPath(dirRel)
	if err != nil {
		return nil, err
	}
	if strings.ContainsAny(fileName, `/\`) || strings.Contains(fileName, "..") {
		return nil, fmt.Errorf("lock file name %q must be a single base name", fileName)
	}
	cleanFile, err := sanitizeRelPath(fileName)
	if err != nil {
		return nil, err
	}
	if cleanFile == "." || strings.Contains(cleanFile, "/") {
		return nil, fmt.Errorf("lock file name %q must be a single base name", fileName)
	}
	info, err := r.root.Stat(filepath.FromSlash(cleanDir))
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("lock directory %s is not a directory", cleanDir)
	}
	return r.root.OpenFile(filepath.FromSlash(path.Join(cleanDir, cleanFile)), os.O_CREATE|os.O_RDWR, perm)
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
// It refuses to remove os.TempDir() itself or any path outside os.TempDir().
func RemoveTempDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	clean, err := ensureStrictSubdirOfTemp(dir)
	if err != nil {
		return err
	}
	return os.RemoveAll(clean)
}

// OpenDirRoot opens a Go 1.27 os.Root scoped strictly to a subdirectory inside os.TempDir().
func OpenDirRoot(dir string) (*os.Root, error) {
	clean, err := ensureStrictSubdirOfTemp(dir)
	if err != nil {
		return nil, err
	}
	return os.OpenRoot(clean)
}

// WriteDirFile creates missing parent directories and writes rel inside root.
func WriteDirFile(root *os.Root, rel string, data []byte, perm os.FileMode) error {
	if root == nil {
		return errors.New("nil os.Root")
	}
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

// ProbeStateDirWritable verifies that dir (or its nearest existing parent) is
// writable without modifying any reviewed repository path. It confines probes
// to paths under os.TempDir() or crHome using Go 1.27 *os.Root.
func ProbeStateDirWritable(dir, crHome, repoRoot string) (string, error) {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." && strings.TrimSpace(dir) == "" {
		return "", errors.New("state directory path is required")
	}
	if err := ensureAllowedProbeTarget(clean, crHome, repoRoot); err != nil {
		return "", err
	}

	info, err := os.Stat(clean)
	if err == nil {
		if !info.IsDir() {
			return "", fmt.Errorf("%s exists but is not a directory", clean)
		}
		if probeErr := probeRootWritable(clean); probeErr != nil {
			return "", fmt.Errorf("%s is not writable: %w", clean, probeErr)
		}
		return clean + " is writable", nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("stat %s: %w", clean, err)
	}

	ancestor, ancErr := findExistingAncestor(clean)
	if ancErr != nil {
		return "", fmt.Errorf("%s does not exist and no accessible parent found: %w", clean, ancErr)
	}
	if strings.TrimSpace(repoRoot) != "" {
		if within, _, checkErr := isWithinDir(ancestor, repoRoot); checkErr != nil {
			return "", fmt.Errorf("validate parent %s against repo root %s: %w", ancestor, repoRoot, checkErr)
		} else if within {
			return "", fmt.Errorf("state directory %s parent %s must not reside inside reviewed repository %s", clean, ancestor, repoRoot)
		}
	}
	if probeErr := probeRootWritable(ancestor); probeErr != nil {
		return "", fmt.Errorf("%s does not exist and parent %s is not writable: %w", clean, ancestor, probeErr)
	}
	return fmt.Sprintf("%s does not exist yet; parent %s is writable", clean, ancestor), nil
}

func ensureStrictSubdirOfTemp(dir string) (string, error) {
	clean, err := cleanAbsPath(dir)
	if err != nil {
		return "", fmt.Errorf("resolve temp dir %q: %w", dir, err)
	}
	tempDir := os.TempDir()
	_, strictSub, err := isWithinDir(clean, tempDir)
	if err != nil {
		return "", fmt.Errorf("validate temp dir %q: %w", clean, err)
	}
	if !strictSub {
		return "", fmt.Errorf("path %s must be a strict subdirectory of temp dir %s", clean, tempDir)
	}
	return clean, nil
}

func ensureAllowedProbeTarget(dir, crHome, repoRoot string) error {
	if strings.TrimSpace(repoRoot) != "" {
		if within, _, err := isWithinDir(dir, repoRoot); err != nil {
			return fmt.Errorf("validate state directory %s against repo root %s: %w", dir, repoRoot, err)
		} else if within {
			return fmt.Errorf("state directory %s must not reside inside reviewed repository %s", dir, repoRoot)
		}
	}
	inTemp, _, tempErr := isWithinDir(dir, os.TempDir())
	if tempErr != nil {
		return fmt.Errorf("validate state directory %s against temp dir: %w", dir, tempErr)
	}
	if inTemp {
		return nil
	}
	if strings.TrimSpace(crHome) != "" {
		inHome, _, homeErr := isWithinDir(dir, crHome)
		if homeErr != nil {
			return fmt.Errorf("validate state directory %s against CR_HOME %s: %w", dir, crHome, homeErr)
		}
		if inHome {
			return nil
		}
	}
	return fmt.Errorf("state directory %s must reside under temp dir or CR_HOME", dir)
}

func probeRootWritable(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	probeName := fmt.Sprintf(".cr-doctor-probe-%d", time.Now().UnixNano())
	if err := root.Mkdir(probeName, 0o700); err != nil {
		return err
	}
	return root.Remove(probeName)
}

func findExistingAncestor(dir string) (string, error) {
	cur := dir
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("reached filesystem root without finding existing directory for %s", dir)
		}
		cur = parent
		info, err := os.Stat(cur)
		if err == nil {
			if !info.IsDir() {
				return "", fmt.Errorf("parent %s is not a directory", cur)
			}
			return cur, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
}

// LiveWorktreeKeys returns the set of short worktree hashes for all existing
// Git worktrees registered under repoRoot, always including currentKey when non-empty.
// Worktrees deleted on disk (os.ErrNotExist) are omitted even if unpruned in Git metadata;
// other stat errors are treated fail-safely as live.
func LiveWorktreeKeys(ctx context.Context, repoRoot, currentKey string) (map[string]bool, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return nil, errors.New("repo root is required")
	}
	listCtx, cancel := context.WithTimeout(ctx, worktreeListTimeout)
	defer cancel()

	cmd := exec.CommandContext(listCtx, "git", "-C", repoRoot, "worktree", "list", "--porcelain")
	procgroup.Configure(cmd, 0)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return nil, fmt.Errorf("list git worktrees for %s: %w", repoRoot, err)
		}
		return nil, fmt.Errorf("list git worktrees for %s: %w: %s", repoRoot, err, msg)
	}

	live := make(map[string]bool)
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if !strings.HasPrefix(line, "worktree ") {
			continue
		}
		wtPath := strings.TrimPrefix(line, "worktree ")
		if wtPath == "" {
			continue
		}
		if !filepath.IsAbs(wtPath) {
			wtPath = filepath.Join(repoRoot, wtPath)
		}
		addWorktreeKeyHashes(live, wtPath)
	}
	if currentKey != "" {
		live[currentKey] = true
	}
	return live, nil
}

func addWorktreeKeyHashes(live map[string]bool, wtPath string) {
	_, statErr := os.Stat(wtPath)
	if errors.Is(statErr, os.ErrNotExist) {
		return
	}
	live[shortHash(filepath.Clean(wtPath))] = true
	if absPath, err := cleanAbsPath(wtPath); err == nil {
		live[shortHash(absPath)] = true
	}
	if canonPath, err := canonicalPath(wtPath); err == nil {
		live[shortHash(canonPath)] = true
	}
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
	procgroup.Configure(cmd, 0)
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
	var tail []string
	cur := abs
	for {
		resolved, evalErr := filepath.EvalSymlinks(cur)
		if evalErr == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for _, seg := range slices.Backward(tail) {
				parts = append(parts, seg)
			}
			return filepath.Clean(filepath.Join(parts...)), nil
		}
		if !errors.Is(evalErr, fs.ErrNotExist) {
			return "", evalErr
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isWithinDir(target, base string) (within, strictSubdir bool, err error) {
	canonTarget, err := canonicalPath(target)
	if err != nil {
		return false, false, err
	}
	canonBase, err := canonicalPath(base)
	if err != nil {
		return false, false, err
	}
	rel, err := filepath.Rel(canonBase, canonTarget)
	if err != nil {
		return false, false, err
	}
	if rel == "." {
		return true, false, nil
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false, false, nil
	}
	return true, true, nil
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
