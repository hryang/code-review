package bench

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hryang/code-review/internal/procgroup"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/statefs"
)

var stripPaths = []string{
	".agents/skills", ".agents/plugins", ".mcp.json",
	".claude/settings.json", ".claude/settings.local.json", ".claude/agents", ".claude/commands",
	"opencode.json", "opencode.jsonc", ".opencode", ".cursor/mcp.json",
	".clinerules", ".clineignore", ".github/copilot-instructions.md", ".github/instructions",
	".gemini/settings.json",
	".coderabbit.yaml", ".coderabbit.yml", ".github/coderabbit.yaml", ".github/coderabbit.yml", ".coderabbit",
	"cubic.yaml", ".cursor/BUGBOT.md", ".qodo", ".pr_agent.toml", ".dsh/skills", "REVIEW.md", ".devin", ".codex",
}

const fixedGitDate = "1970-01-01T00:00:00Z"

const defaultCacheMaxBytes int64 = 2 << 30

// SnapshotOptions controls snapshot materialization.
type SnapshotOptions struct {
	CRHome               string
	GitRemoteURLTemplate string
	Blind                bool
	KeepSnapshots        bool
	Stderr               io.Writer
}

var cacheLocks sync.Map // map[string]*sync.Mutex

func cacheLock(key string) *sync.Mutex {
	value, _ := cacheLocks.LoadOrStore(key, &sync.Mutex{})
	mutex, _ := value.(*sync.Mutex)
	return mutex
}

func resolveBenchCRHome(crHome, homeDir string) (string, error) {
	return statefs.ResolveCRHome(strings.TrimSpace(crHome), homeDir)
}

func gitBaseEnv(gitHome string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + gitHome,
		"TMPDIR=" + os.TempDir(),
		"LANG=C",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=0",
	}
	for _, key := range []string{
		"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "GIT_SSL_CAINFO", "CURL_CA_BUNDLE",
	} {
		if value, ok := os.LookupEnv(key); ok && value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func authorEnv(base []string) []string {
	out := append([]string{}, base...)
	out = append(out,
		"GIT_AUTHOR_NAME=cr-bench",
		"GIT_AUTHOR_EMAIL=snapshot@invalid",
		"GIT_COMMITTER_NAME=cr-bench",
		"GIT_COMMITTER_EMAIL=snapshot@invalid",
		"GIT_AUTHOR_DATE="+fixedGitDate,
		"GIT_COMMITTER_DATE="+fixedGitDate,
	)
	return out
}

func appendEnv(base []string, extra ...string) []string {
	out := append([]string{}, base...)
	out = append(out, extra...)
	return out
}

func runGit(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = env
	}
	procgroup.Configure(cmd, 2*time.Second)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return strings.TrimSpace(stdout.String()), fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func cacheRepoDir(crHome, repo string) string {
	sum := sha256.Sum256([]byte(repo))
	slug := strings.NewReplacer("/", "-", ".", "-", "_", "-").Replace(strings.ToLower(repo))
	return filepath.Join(crHome, "bench", "cache", slug+"-"+hex.EncodeToString(sum[:4]))
}

func remoteURL(task *Task, template string) string {
	if strings.TrimSpace(template) != "" {
		if strings.Contains(template, "{repo}") {
			return strings.ReplaceAll(template, "{repo}", task.Repo)
		}
		return strings.TrimRight(template, "/") + "/" + task.Repo + ".git"
	}
	return "https://github.com/" + task.Repo + ".git"
}

func ensureCacheCommit(ctx context.Context, cacheDir string, task *Task, sha string, env []string, template string, shallow bool) error {
	if _, err := runGit(ctx, cacheDir, env, "cat-file", "-e", sha+"^{commit}"); err == nil {
		return nil
	}
	url := remoteURL(task, template)
	depthArgs := []string{"--no-tags"}
	if shallow {
		depthArgs = []string{"--depth=1", "--no-tags"}
	}
	if _, err := runGit(ctx, cacheDir, env, append([]string{"fetch"}, append(depthArgs, url, sha)...)...); err == nil {
		return nil
	}
	if task.PR > 0 {
		ref := fmt.Sprintf("refs/pull/%d/head", task.PR)
		if _, err := runGit(ctx, cacheDir, env, append([]string{"fetch"}, append(depthArgs, url, ref)...)...); err == nil {
			return nil
		}
	}
	return fmt.Errorf("fetch %s from %s failed", sha, url)
}

func initBareCache(ctx context.Context, cacheDir, gitHome string) error {
	if _, err := runGit(ctx, cacheDir, gitBaseEnv(gitHome), "rev-parse", "--git-dir"); err == nil {
		return nil
	}
	if err := statefs.MkdirAllPath(cacheDir, 0o750); err != nil {
		return err
	}
	_, err := runGit(ctx, cacheDir, gitBaseEnv(gitHome), "init", "--bare", "-q", "--template=")
	return err
}

func opaqueSnapshotDir(crHome string) (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	dir := filepath.Join(crHome, "bench", "snapshots", hex.EncodeToString(raw[:]))
	if err := statefs.MkdirAllPath(dir, 0o750); err != nil {
		return "", err
	}
	return dir, nil
}

// MaterializeTaskSnapshot fetches a task's commits into the CR_HOME cache and
// materializes an isolated snapshot repository.
func MaterializeTaskSnapshot(ctx context.Context, task *Task, opts SnapshotOptions) (snapDir string, cleanup func(), err error) {
	crHome, err := resolveBenchCRHome(opts.CRHome, "")
	if err != nil {
		return "", nil, err
	}
	gitHome := filepath.Join(crHome, "bench", "git-home")
	if mkErr := statefs.MkdirAllPath(gitHome, 0o750); mkErr != nil {
		return "", nil, mkErr
	}
	cacheDir := cacheRepoDir(crHome, task.Repo)
	mutex := cacheLock(cacheDir)
	mutex.Lock()
	defer mutex.Unlock()
	releaseLock, lockErr := statefs.AcquireDirLock(ctx, cacheDir+".lock")
	if lockErr != nil {
		return "", nil, fmt.Errorf("lock cache %s: %w", cacheDir, lockErr)
	}
	defer releaseLock()
	env := gitBaseEnv(gitHome)
	cacheExisted := cacheDirExists(cacheDir)
	errInit := initBareCache(ctx, cacheDir, gitHome)
	errFetchBase := errInit
	errFetchHead := error(nil)
	headOnly := task.Snapshot == "head-only"
	if errFetchBase == nil {
		errFetchBase = ensureCacheCommit(ctx, cacheDir, task, task.MergeBaseSHA, env, opts.GitRemoteURLTemplate, true)
	}
	if errFetchBase == nil {
		errFetchHead = ensureCacheCommit(ctx, cacheDir, task, task.HeadSHA, env, opts.GitRemoteURLTemplate, headOnly)
	}
	if errFetchBase == nil && errFetchHead == nil {
		enforceCacheCap(crHome, cacheDir, defaultCacheMaxBytes)
	} else if !cacheExisted {
		_ = statefs.RemoveAllPath(cacheDir)
	}
	if errFetchBase != nil {
		return "", nil, errFetchBase
	}
	if errFetchHead != nil {
		return "", nil, errFetchHead
	}
	if task.ChangedFiles > 0 && task.ChangedFiles < 300 {
		nameOut, diffErr := runGit(ctx, cacheDir, env, "diff", "--name-only", task.MergeBaseSHA, task.HeadSHA)
		if diffErr != nil {
			return "", nil, diffErr
		}
		count := 0
		for line := range strings.SplitSeq(nameOut, "\n") {
			if strings.TrimSpace(line) != "" {
				count++
			}
		}
		if count != task.ChangedFiles {
			return "", nil, fmt.Errorf("changed_files mismatch for %s: dataset=%d diff=%d", task.Task, task.ChangedFiles, count)
		}
	}
	baseTree, err := runGit(ctx, cacheDir, env, "rev-parse", task.MergeBaseSHA+"^{tree}")
	if err != nil {
		return "", nil, err
	}
	headTree, err := runGit(ctx, cacheDir, env, "rev-parse", task.HeadSHA+"^{tree}")
	if err != nil {
		return "", nil, err
	}
	if opts.Blind {
		return materializeSyntheticSnapshot(ctx, cacheDir, baseTree, headTree, crHome, gitHome, true, opts)
	}
	return materializeOriginalSnapshot(ctx, cacheDir, task, crHome, gitHome, opts)
}

// MaterializeLocalSnapshot captures the local working tree (zero-intrusion) and
// builds an isolated snapshot repository.
func MaterializeLocalSnapshot(ctx context.Context, repoRoot, baseRef string, opts SnapshotOptions) (snapDir string, cleanup func(), err error) {
	crHome, err := resolveBenchCRHome(opts.CRHome, "")
	if err != nil {
		return "", nil, err
	}
	gitHome := filepath.Join(crHome, "bench", "git-home")
	if mkErr := statefs.MkdirAllPath(gitHome, 0o750); mkErr != nil {
		return "", nil, mkErr
	}
	_, baseTree, err := snapshot.ResolveBaseRef(ctx, repoRoot, baseRef)
	if err != nil {
		return "", nil, err
	}
	captured, err := snapshot.Capture(ctx, snapshot.CaptureOptions{RepoRoot: repoRoot})
	if err != nil {
		return "", nil, err
	}
	if !opts.Blind {
		return materializeLocalOriginalSnapshot(ctx, repoRoot, baseRef, crHome, gitHome, opts)
	}
	return materializeSyntheticSnapshot(ctx, repoRoot, baseTree, captured.TreeSHA, crHome, gitHome, false, opts)
}

func materializeLocalOriginalSnapshot(ctx context.Context, repoRoot, baseRef, crHome, gitHome string, opts SnapshotOptions) (snapDir string, cleanup func(), err error) {
	snapDir, err = opaqueSnapshotDir(crHome)
	if err != nil {
		return "", nil, err
	}
	cleanup = func() {}
	if !opts.KeepSnapshots {
		cleanup = func() { _ = statefs.RemoveAllPath(snapDir) }
	}
	env := gitBaseEnv(gitHome)
	if _, err = runGit(ctx, "", env, "clone", "-q", "--no-hardlinks", "file://"+filepath.Clean(repoRoot), snapDir); err != nil {
		cleanup()
		return "", nil, err
	}
	_, _ = runGit(ctx, snapDir, env, "config", "core.logAllRefUpdates", "false")
	_, _ = runGit(ctx, snapDir, env, "config", "gc.auto", "0")
	baseCommitRef := strings.TrimSpace(baseRef)
	if baseCommitRef == "" {
		baseCommitRef = "HEAD"
	}
	if _, err = runGit(ctx, snapDir, env, "tag", "-f", baseTagName, baseCommitRef+"^{commit}"); err != nil {
		cleanup()
		return "", nil, err
	}
	if _, err = runGit(ctx, snapDir, env, "reset", "-q", "--hard", "HEAD"); err != nil {
		cleanup()
		return "", nil, err
	}
	for _, rel := range stripPaths {
		listOut, listErr := runGit(ctx, snapDir, env, "ls-files", "-z", "--", rel)
		if listErr == nil && listOut != "" {
			for path := range strings.SplitSeq(listOut, "\x00") {
				if strings.TrimSpace(path) != "" {
					_, _ = runGit(ctx, snapDir, env, "update-index", "--skip-worktree", "--", path)
				}
			}
		}
		full := filepath.Join(snapDir, filepath.FromSlash(rel))
		if _, statErr := os.Lstat(full); statErr == nil {
			_ = statefs.RemoveAllPath(full)
		}
	}
	_ = statefs.RemovePath(filepath.Join(snapDir, ".git", "FETCH_HEAD"))
	return snapDir, cleanup, nil
}

//nolint:gocyclo // synthetic snapshot build sequence is linear
func materializeSyntheticSnapshot(
	ctx context.Context,
	objectRepo, baseTree, headTree, crHome, gitHome string,
	fromCache bool,
	opts SnapshotOptions,
) (snapDir string, cleanup func(), err error) {
	snapDir, err = opaqueSnapshotDir(crHome)
	if err != nil {
		return "", nil, err
	}
	cleanup = func() {}
	if !opts.KeepSnapshots {
		cleanup = func() { _ = statefs.RemoveAllPath(snapDir) }
	}
	env := gitBaseEnv(gitHome)
	author := authorEnv(env)
	if _, err := runGit(ctx, snapDir, env, "init", "-q", "--template="); err != nil {
		cleanup()
		return "", nil, err
	}
	_, _ = runGit(ctx, snapDir, env, "config", "core.logAllRefUpdates", "false")
	_, _ = runGit(ctx, snapDir, env, "config", "gc.auto", "0")
	_, _ = runGit(ctx, snapDir, env, "config", "maintenance.auto", "false")
	if err := exportTree(ctx, objectRepo, baseTree, snapDir, gitHome); err != nil {
		cleanup()
		return "", nil, err
	}
	if err := stripWorktreePaths(snapDir); err != nil {
		cleanup()
		return "", nil, err
	}
	if _, err := runGit(ctx, snapDir, author, "add", "-A", "-f"); err != nil {
		cleanup()
		return "", nil, err
	}
	if _, err := runGit(ctx, snapDir, author, "commit", "-q", "--allow-empty", "--no-verify", "-m", "base snapshot"); err != nil {
		cleanup()
		return "", nil, err
	}
	if _, err := runGit(ctx, snapDir, env, "tag", "greptile-base"); err != nil {
		cleanup()
		return "", nil, err
	}
	if err := clearWorktree(snapDir); err != nil {
		cleanup()
		return "", nil, err
	}
	if err := exportTree(ctx, objectRepo, headTree, snapDir, gitHome); err != nil {
		cleanup()
		return "", nil, err
	}
	if err := stripWorktreePaths(snapDir); err != nil {
		cleanup()
		return "", nil, err
	}
	if _, err := runGit(ctx, snapDir, author, "add", "-A", "-f"); err != nil {
		cleanup()
		return "", nil, err
	}
	if _, err := runGit(ctx, snapDir, author, "commit", "-q", "--allow-empty", "--no-verify", "-m", "head snapshot"); err != nil {
		cleanup()
		return "", nil, err
	}
	headSHA, _ := runGit(ctx, snapDir, env, "rev-parse", "HEAD")
	if branch, brErr := runGit(ctx, snapDir, env, "symbolic-ref", "--short", "HEAD"); brErr == nil && headSHA != "" {
		_, _ = runGit(ctx, snapDir, env, "update-ref", "--no-deref", "HEAD", headSHA)
		_, _ = runGit(ctx, snapDir, env, "update-ref", "-d", "refs/heads/"+branch)
	}
	for _, rel := range []string{".git/logs", ".git/FETCH_HEAD", ".git/ORIG_HEAD", ".git/shallow", ".git/refs/replace"} {
		_ = statefs.RemoveAllPath(filepath.Join(snapDir, filepath.FromSlash(rel)))
	}
	if _, gcErr := runGit(ctx, snapDir, env, "gc", "-q", "--prune=now"); gcErr != nil {
		cleanup()
		return "", nil, gcErr
	}
	objects, _ := runGit(ctx, snapDir, env, "cat-file", "--batch-check", "--batch-all-objects")
	commitCount := 0
	for line := range strings.SplitSeq(objects, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == "commit" {
			commitCount++
		}
	}
	if commitCount != 2 {
		cleanup()
		return "", nil, fmt.Errorf("synthetic snapshot has %d commits, want 2", commitCount)
	}
	_ = fromCache
	return snapDir, cleanup, nil
}

func exportTree(ctx context.Context, objectRepo, tree, dest, gitHome string) error {
	tmpDir, err := statefs.NewTempDir("cr-bench-index-*")
	if err != nil {
		return err
	}
	defer func() { _ = statefs.RemoveTempDir(tmpDir) }()
	indexPath := filepath.Join(tmpDir, "index")
	env := appendEnv(gitBaseEnv(gitHome), "GIT_INDEX_FILE="+indexPath)
	if _, err := runGit(ctx, objectRepo, env, "read-tree", tree); err != nil {
		return err
	}
	prefix := dest + string(filepath.Separator)
	checkoutEnv := appendEnv(env, "GIT_WORK_TREE="+dest)
	if _, err := runGit(ctx, objectRepo, checkoutEnv, "-c", "core.bare=false", "checkout-index", "--all", "--force", "--prefix="+prefix); err != nil {
		return err
	}
	return stripWorktreePaths(dest)
}

func stripWorktreePaths(root string) error {
	for _, rel := range stripPaths {
		full := filepath.Join(root, filepath.FromSlash(rel))
		relCheck, err := filepath.Rel(root, full)
		if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
			continue
		}
		if _, statErr := os.Lstat(full); statErr == nil {
			if rmErr := statefs.RemoveAllPath(full); rmErr != nil {
				return rmErr
			}
		}
	}
	return nil
}

func clearWorktree(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == ".git" {
			continue
		}
		if rmErr := statefs.RemoveAllPath(filepath.Join(root, entry.Name())); rmErr != nil {
			return rmErr
		}
	}
	return nil
}

func materializeOriginalSnapshot(ctx context.Context, cacheDir string, task *Task, crHome, gitHome string, opts SnapshotOptions) (snapDir string, cleanup func(), err error) {
	base := filepath.Join(crHome, "bench", "snapshots", sanitizeTaskDir(task.Task))
	if err := statefs.MkdirAllPath(base, 0o750); err != nil {
		return "", nil, err
	}
	cleanup = func() {}
	if !opts.KeepSnapshots {
		cleanup = func() { _ = statefs.RemoveAllPath(base) }
	}
	env := gitBaseEnv(gitHome)
	if _, err := runGit(ctx, base, env, "init", "-q", "--template="); err != nil {
		cleanup()
		return "", nil, err
	}
	_, _ = runGit(ctx, base, env, "config", "core.logAllRefUpdates", "false")
	_, _ = runGit(ctx, base, env, "config", "gc.auto", "0")
	if _, err := runGit(ctx, base, env, "fetch", "--depth=1", "--no-tags", "file://"+cacheDir, task.MergeBaseSHA); err != nil {
		cleanup()
		return "", nil, err
	}
	if _, err := runGit(ctx, base, env, "fetch", "--depth=1", "--no-tags", "file://"+cacheDir, task.HeadSHA); err != nil {
		cleanup()
		return "", nil, err
	}
	if _, err := runGit(ctx, base, env, "update-ref", "--no-deref", "HEAD", task.HeadSHA); err != nil {
		cleanup()
		return "", nil, err
	}
	if _, err := runGit(ctx, base, env, "tag", "greptile-base", task.MergeBaseSHA); err != nil {
		cleanup()
		return "", nil, err
	}
	_ = statefs.RemovePath(filepath.Join(base, ".git", "FETCH_HEAD"))
	if _, err := runGit(ctx, base, env, "reset", "-q", "--hard", "HEAD"); err != nil {
		cleanup()
		return "", nil, err
	}
	for _, rel := range stripPaths {
		_, _ = runGit(ctx, base, env, "ls-files", "-z", "--", rel)
		full := filepath.Join(base, filepath.FromSlash(rel))
		if _, statErr := os.Lstat(full); statErr == nil {
			_ = statefs.RemoveAllPath(full)
		}
	}
	return base, cleanup, nil
}

func sanitizeTaskDir(task string) string {
	var b strings.Builder
	for _, r := range task {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "task"
	}
	return out
}

func cacheDirExists(dir string) bool {
	info, err := os.Stat(dir)
	return err == nil && info != nil && info.IsDir()
}

type cacheEntry struct {
	path    string
	size    int64
	modTime time.Time
}

func enforceCacheCap(crHome, currentDir string, maxBytes int64) {
	root := filepath.Join(crHome, "bench", "cache")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	var total int64
	var candidates []cacheEntry
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasSuffix(entry.Name(), ".lock") {
			continue
		}
		full := filepath.Join(root, entry.Name())
		size, newest := directorySize(full)
		total += size
		if full == currentDir || cacheDirExists(full+".lock") {
			continue
		}
		candidates = append(candidates, cacheEntry{path: full, size: size, modTime: newest})
	}
	if total <= maxBytes {
		return
	}
	slices.SortFunc(candidates, func(a, b cacheEntry) int {
		if a.modTime.Before(b.modTime) {
			return -1
		}
		if a.modTime.After(b.modTime) {
			return 1
		}
		return strings.Compare(a.path, b.path)
	})
	for i := range candidates {
		if total <= maxBytes {
			return
		}
		if rmErr := statefs.RemoveAllPath(candidates[i].path); rmErr == nil {
			total -= candidates[i].size
		}
	}
}

func directorySize(dir string) (int64, time.Time) {
	var total int64
	var newest time.Time
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		if !d.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total, newest
}
