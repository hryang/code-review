// Package snapshot captures zero-intrusion Git tree snapshots using a private
// temporary GIT_INDEX_FILE and computes structured diffs between tree SHAs.
package snapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/hryang/code-review/internal/procgroup"
	"github.com/hryang/code-review/internal/statefs"
)

const (
	// DefaultMaxUntrackedFileBytes is the default 1 MiB threshold above which
	// untracked files are skipped from snapshot tree capture.
	DefaultMaxUntrackedFileBytes int64 = 1048576
	// ReasonExceedsMaxSize records an untracked file skipped due to size limit.
	ReasonExceedsMaxSize = "exceeds_max_size"
	// ReasonBinaryFile records an untracked file skipped because it contains NUL bytes.
	ReasonBinaryFile = "binary_file"

	binaryProbeBytes = 8192
	emptyTreeSHA     = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

var defaultBranchCandidates = []string{
	"origin/main",
	"origin/master",
	"main",
	"master",
}

// CaptureOptions configures a single zero-intrusion workspace snapshot.
type CaptureOptions struct {
	RepoRoot              string
	SessionDir            string
	MaxUntrackedFileBytes int64
	ExcludePrefixes       []string
}

// SkippedFile records metadata for an untracked file excluded from Git object capture.
type SkippedFile struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	Reason    string `json:"reason"`
}

// Snapshot holds the captured Git tree SHA and any skipped untracked files.
type Snapshot struct {
	TreeSHA      string        `json:"tree_sha"`
	SkippedFiles []SkippedFile `json:"skipped_files"`
}

// ResolveBaseRef determines the comparison base ref and tree SHA using priority:
// explicitBase -> merge-base(HEAD, default_branch) -> HEAD (or empty tree for unborn HEAD).
func ResolveBaseRef(ctx context.Context, repoRoot, explicitBase string) (baseRef, baseTreeSHA string, err error) {
	root := filepath.Clean(repoRoot)
	if explicitBase != "" {
		if strings.HasPrefix(explicitBase, "-") {
			return "", "", fmt.Errorf("invalid base ref %q", explicitBase)
		}
		treeSHA, err := revParseTree(ctx, root, explicitBase)
		if err != nil {
			return "", "", fmt.Errorf("resolve base ref %q: %w", explicitBase, err)
		}
		return explicitBase, treeSHA, nil
	}

	headTree, headErr := revParseTree(ctx, root, "HEAD")
	if headErr != nil {
		return "HEAD", emptyTreeSHA, nil //nolint:nilerr // unborn repository has no HEAD commit yet
	}

	currentBranch := currentBranchName(ctx, root)
	for _, candidate := range defaultBranchCandidates {
		if currentBranch != "" && candidate == currentBranch {
			continue
		}
		if _, err := gitOutput(ctx, root, nil, nil, "rev-parse", "--verify", "--quiet", candidate+"^{commit}"); err != nil {
			continue
		}
		mbBytes, err := gitOutput(ctx, root, nil, nil, "merge-base", "HEAD", candidate)
		if err != nil {
			continue
		}
		mbSHA := strings.TrimSpace(string(mbBytes))
		if mbSHA == "" {
			continue
		}
		treeSHA, err := revParseTree(ctx, root, mbSHA)
		if err != nil {
			continue
		}
		return candidate, treeSHA, nil
	}

	return "HEAD", headTree, nil
}

// Capture creates a Git tree object reflecting committed, staged, unstaged, deleted,
// renamed, and qualifying untracked files without modifying the real .git/index, HEAD,
// or working tree.
func Capture(ctx context.Context, opts CaptureOptions) (Snapshot, error) {
	if opts.RepoRoot == "" {
		return Snapshot{}, errors.New("repo root is required")
	}
	root := filepath.Clean(opts.RepoRoot)
	maxBytes := opts.MaxUntrackedFileBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxUntrackedFileBytes
	}

	indexPath, cleanup, err := preparePrivateIndexPath(opts.SessionDir)
	if err != nil {
		return Snapshot{}, err
	}
	defer cleanup()

	env := envWithIndexFile(indexPath)
	if seedErr := seedPrivateIndex(ctx, root, indexPath, env); seedErr != nil {
		return Snapshot{}, seedErr
	}

	if _, addErr := gitOutput(ctx, root, env, nil, "add", "-u"); addErr != nil {
		return Snapshot{}, fmt.Errorf("stage tracked modifications into private index: %w", addErr)
	}

	toAdd, skipped, err := collectUntrackedFiles(ctx, root, env, maxBytes, opts.ExcludePrefixes)
	if err != nil {
		return Snapshot{}, err
	}

	if len(toAdd) > 0 {
		if stageErr := addUntrackedToPrivateIndex(ctx, root, env, toAdd); stageErr != nil {
			return Snapshot{}, stageErr
		}
	}

	treeBytes, err := gitOutput(ctx, root, env, nil, "write-tree")
	if err != nil {
		return Snapshot{}, fmt.Errorf("write snapshot tree: %w", err)
	}
	treeSHA := strings.TrimSpace(string(treeBytes))
	if !isHexSHA(treeSHA) {
		return Snapshot{}, fmt.Errorf("unexpected tree SHA %q", treeSHA)
	}

	if skipped == nil {
		skipped = []SkippedFile{}
	}
	return Snapshot{
		TreeSHA:      treeSHA,
		SkippedFiles: skipped,
	}, nil
}

func preparePrivateIndexPath(sessionDir string) (indexPath string, cleanup func(), err error) {
	if sessionDir != "" {
		cleanDir := filepath.Clean(sessionDir)
		if mkErr := statefs.MkdirAllPath(cleanDir, 0o750); mkErr != nil {
			return "", nil, fmt.Errorf("create session dir %s: %w", cleanDir, mkErr)
		}
		p := filepath.Join(cleanDir, "tmp.index")
		_ = statefs.RemovePath(p)
		return p, func() { _ = statefs.RemovePath(p) }, nil
	}

	tmpDir, err := statefs.TempDir("cr-snapshot-*")
	if err != nil {
		return "", nil, fmt.Errorf("create temp snapshot dir: %w", err)
	}
	p := filepath.Join(tmpDir, "tmp.index")
	return p, func() { _ = statefs.RemoveTempDir(tmpDir) }, nil
}

// seedPrivateIndex initializes tmp.index from a read-only copy of the real index
// (preserving staged new files and staged renames without touching the real index),
// falling back to HEAD or an empty tree when no real index file exists.
func seedPrivateIndex(ctx context.Context, root, indexPath string, env []string) error {
	copied, err := copyRealIndexReadOnly(ctx, root, indexPath)
	if err != nil {
		return err
	}
	if !copied {
		if seedErr := seedFromTreeOrEmpty(ctx, root, env); seedErr != nil {
			return seedErr
		}
	}

	// Ensure local runtime artifacts under .review/ never leak into the snapshot tree
	// even if accidentally staged in the real index.
	_, _ = gitOutput(ctx, root, env, nil, "rm", "--cached", "-r", "-q", "--ignore-unmatch",
		".review/sessions", ".review/candidates", ".review/stats", ".review/.gitignore")
	return nil
}

func seedFromTreeOrEmpty(ctx context.Context, root string, env []string) error {
	if _, headErr := revParseTree(ctx, root, "HEAD"); headErr == nil {
		if _, err := gitOutput(ctx, root, env, nil, "read-tree", "HEAD"); err != nil {
			return fmt.Errorf("read HEAD tree into private index: %w", err)
		}
		return nil
	}
	if _, err := gitOutput(ctx, root, env, nil, "read-tree", "--empty"); err != nil {
		return fmt.Errorf("initialize empty private index: %w", err)
	}
	return nil
}

func copyRealIndexReadOnly(ctx context.Context, root, destIndexPath string) (bool, error) {
	out, err := gitOutput(ctx, root, nil, nil, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return false, nil
	}
	realIndexPath := filepath.Clean(strings.TrimSpace(string(out)))
	if realIndexPath == "" {
		return false, nil
	}
	f, openErr := os.Open(realIndexPath)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("open real git index %s: %w", realIndexPath, openErr)
	}
	defer func() { _ = f.Close() }()
	realInfo, statErr := f.Stat()
	if statErr != nil {
		return false, fmt.Errorf("stat real git index %s: %w", realIndexPath, statErr)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return false, fmt.Errorf("read real git index %s: %w", realIndexPath, err)
	}
	cleanDest := filepath.Clean(destIndexPath)
	// Preserve the real index mtime so Git's built-in racy-git safeguard still
	// detects same-tick, same-size modifications made after the real index was written.
	modTime := realInfo.ModTime()
	if err := statefs.WriteFileWithModTimePath(cleanDest, data, 0o600, modTime); err != nil {
		return false, fmt.Errorf("write private index copy %s: %w", destIndexPath, err)
	}
	return true, nil
}

func collectUntrackedFiles(
	ctx context.Context,
	root string,
	env []string,
	maxBytes int64,
	extraExcludes []string,
) (toAdd []string, skipped []SkippedFile, err error) {
	out, err := gitOutput(ctx, root, env, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, nil, fmt.Errorf("list untracked files: %w", err)
	}

	for raw := range bytes.SplitSeq(out, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		rel := normalizeRelPath(string(raw))
		if rel == "" || isExcludedPath(rel, extraExcludes) {
			continue
		}
		fullPath := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
		info, statErr := os.Lstat(fullPath)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			return nil, nil, fmt.Errorf("stat untracked file %s: %w", rel, statErr)
		}
		if info.IsDir() {
			continue
		}
		if info.Size() > maxBytes {
			skipped = append(skipped, SkippedFile{
				Path:      rel,
				SizeBytes: info.Size(),
				Reason:    ReasonExceedsMaxSize,
			})
			continue
		}
		if info.Mode().IsRegular() {
			isBin, binErr := hasBinaryNullByte(fullPath)
			if binErr != nil {
				return nil, nil, fmt.Errorf("probe untracked file %s: %w", rel, binErr)
			}
			if isBin {
				skipped = append(skipped, SkippedFile{
					Path:      rel,
					SizeBytes: info.Size(),
					Reason:    ReasonBinaryFile,
				})
				continue
			}
		}
		toAdd = append(toAdd, rel)
	}

	return toAdd, skipped, nil
}

func addUntrackedToPrivateIndex(ctx context.Context, root string, env, paths []string) error {
	var stdin bytes.Buffer
	for _, p := range paths {
		stdin.WriteString(p)
		stdin.WriteByte(0)
	}
	if _, err := gitOutput(ctx, root, env, stdin.Bytes(), "add", "--force", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		return fmt.Errorf("stage untracked files into private index: %w", err)
	}
	return nil
}

func hasBinaryNullByte(filePath string) (bool, error) {
	f, err := os.Open(filepath.Clean(filePath))
	if err != nil {
		return false, err
	}
	defer func() {
		_ = f.Close()
	}()

	var buf [binaryProbeBytes]byte
	n, err := io.ReadFull(f, buf[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, err
	}
	return bytes.IndexByte(buf[:n], 0) >= 0, nil
}

func isExcludedPath(rel string, extraExcludes []string) bool {
	if rel == ".review" || strings.HasPrefix(rel, ".review/") {
		return true
	}
	for _, prefix := range extraExcludes {
		norm := strings.TrimSuffix(normalizeRelPath(prefix), "/")
		if norm == "" {
			continue
		}
		if rel == norm || strings.HasPrefix(rel, norm+"/") {
			return true
		}
	}
	return false
}

func normalizeRelPath(p string) string {
	slash := filepath.ToSlash(strings.TrimSpace(p))
	slash = strings.TrimPrefix(slash, "./")
	return slash
}

func revParseTree(ctx context.Context, root, ref string) (string, error) {
	out, err := gitOutput(ctx, root, nil, nil, "rev-parse", "--verify", "--quiet", ref+"^{tree}")
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(string(out))
	if !isHexSHA(sha) {
		return "", fmt.Errorf("invalid tree SHA %q for %q", sha, ref)
	}
	return sha, nil
}

func currentBranchName(ctx context.Context, root string) string {
	out, err := gitOutput(ctx, root, nil, nil, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func isHexSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func envWithIndexFile(indexPath string) []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+1)
	for _, entry := range base {
		if strings.HasPrefix(entry, "GIT_INDEX_FILE=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "GIT_INDEX_FILE="+indexPath)
}

func gitOutput(ctx context.Context, repoRoot string, env []string, stdin []byte, args ...string) ([]byte, error) {
	fullArgs := append([]string{"-c", "core.quotepath=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	procgroup.Configure(cmd, 0)
	cmd.Dir = repoRoot
	if len(env) > 0 {
		cmd.Env = env
	}
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}
