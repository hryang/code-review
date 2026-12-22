// Package verify implements ephemeral TreeSHA sandbox materialization,
// narrow-scope <cr_test_topology> pre-compilation, and the empirical
// verification Review Lens executor.
package verify

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxSanitizedSessionLen = 40
	archiveWaitDelay       = 2 * time.Second
	maxArchiveStderrBytes  = 1024
)

var localDependencyDirs = []string{
	"node_modules",
	".venv",
	"venv",
	"vendor",
}

// MaterializeTree exports the exact Git snapshot identified by treeSHA into a
// disposable temporary directory outside repoRoot, symlinks existing local
// dependency directories not already present in the snapshot, and returns an
// idempotent cleanup function that removes the temporary directory.
func MaterializeTree(ctx context.Context, repoRoot, sessionID string, round int, treeSHA string) (dir string, cleanup func(), err error) {
	noop := func() {}
	cleanRoot := filepath.Clean(strings.TrimSpace(repoRoot))
	if cleanRoot == "" || cleanRoot == "." && strings.TrimSpace(repoRoot) == "" {
		return "", noop, errors.New("repo root is required")
	}
	sha := strings.TrimSpace(treeSHA)
	if sha == "" {
		return "", noop, errors.New("tree SHA is required")
	}
	if strings.HasPrefix(sha, "-") {
		return "", noop, fmt.Errorf("invalid tree SHA %q", sha)
	}
	if round < 1 {
		round = 1
	}

	prefix := fmt.Sprintf("cr-verify-%s-r%d-*", sanitizeSessionID(sessionID), round)
	tmpDir, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", noop, fmt.Errorf("create verification temp dir: %w", err)
	}

	var once sync.Once
	cleanupFn := func() {
		once.Do(func() {
			_ = os.RemoveAll(tmpDir)
		})
	}

	if err := ensureOutsideRepo(cleanRoot, tmpDir); err != nil {
		cleanupFn()
		return "", noop, err
	}

	if err := extractGitArchive(ctx, cleanRoot, sha, tmpDir); err != nil {
		cleanupFn()
		return "", noop, err
	}

	linkLocalDepDirs(cleanRoot, tmpDir)
	return tmpDir, cleanupFn, nil
}

func sanitizeSessionID(sessionID string) string {
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" {
		return "session"
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), maxSanitizedSessionLen))
	lastDash := false
	for _, r := range trimmed {
		if b.Len() >= maxSanitizedSessionLen {
			break
		}
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if isAlphaNum || r == '_' || r == '-' {
			b.WriteRune(r)
			lastDash = r == '-'
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "session"
	}
	return out
}

func ensureOutsideRepo(repoRoot, tmpDir string) error {
	absRepo, err := filepath.Abs(repoRoot)
	if err != nil {
		return fmt.Errorf("resolve repo root %q: %w", repoRoot, err)
	}
	absTmp, err := filepath.Abs(tmpDir)
	if err != nil {
		return fmt.Errorf("resolve temp dir %q: %w", tmpDir, err)
	}
	if realRepo, rErr := filepath.EvalSymlinks(absRepo); rErr == nil {
		absRepo = realRepo
	}
	if realTmp, rErr := filepath.EvalSymlinks(absTmp); rErr == nil {
		absTmp = realTmp
	}
	rel, err := filepath.Rel(absRepo, absTmp)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("verification temp dir %q must be outside repo root %q", absTmp, absRepo)
	}
	return nil
}

func extractGitArchive(ctx context.Context, repoRoot, treeSHA, destDir string) error {
	archiveCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(archiveCtx, "git", "archive", "--format=tar", treeSHA)
	cmd.Dir = repoRoot
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		proc := cmd.Process
		if proc == nil || proc.Pid <= 0 {
			return os.ErrProcessDone
		}
		if killErr := syscall.Kill(-proc.Pid, syscall.SIGKILL); killErr != nil {
			if errors.Is(killErr, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return killErr
		}
		return nil
	}
	cmd.WaitDelay = archiveWaitDelay

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open git archive pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start git archive %q: %w", treeSHA, err)
	}

	extractErr := extractTarStream(stdout, destDir)
	if extractErr != nil {
		cancel()
		_ = stdout.Close()
		_ = cmd.Wait()
		return fmt.Errorf("extract tree %q: %w", treeSHA, extractErr)
	}

	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > maxArchiveStderrBytes {
			msg = msg[:maxArchiveStderrBytes] + "..."
		}
		if msg != "" {
			return fmt.Errorf("git archive %q failed: %w: %s", treeSHA, err, msg)
		}
		return fmt.Errorf("git archive %q failed: %w", treeSHA, err)
	}
	return nil
}

func extractTarStream(r io.Reader, destDir string) error {
	cleanDest := filepath.Clean(destDir)
	tr := tar.NewReader(r)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read tar header: %w", err)
		}
		if err := extractTarEntry(tr, hdr, cleanDest); err != nil {
			return err
		}
	}
}

func extractTarEntry(tr *tar.Reader, hdr *tar.Header, destDir string) error {
	if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
		return nil
	}

	targetPath, err := safeTarTarget(destDir, hdr.Name)
	if err != nil {
		return err
	}

	switch hdr.Typeflag {
	case tar.TypeDir:
		return os.MkdirAll(targetPath, safeDirPerm(hdr.Mode))
	case tar.TypeReg:
		return writeTarRegularFile(tr, targetPath, hdr)
	case tar.TypeSymlink:
		return writeTarSymlink(destDir, targetPath, hdr.Linkname)
	case tar.TypeLink:
		return writeTarHardlink(destDir, targetPath, hdr.Linkname)
	default:
		return nil
	}
}

func safeTarTarget(destDir, rawName string) (string, error) {
	if rawName == "" || strings.ContainsRune(rawName, 0) {
		return "", fmt.Errorf("invalid tar entry name %q", rawName)
	}
	if strings.HasPrefix(rawName, "/") || strings.ContainsRune(rawName, '\\') {
		return "", fmt.Errorf("unsafe tar entry path %q", rawName)
	}
	cleaned := path.Clean(rawName)
	if cleaned == "." {
		return destDir, nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("tar entry escapes root: %q", rawName)
	}

	target := filepath.Join(destDir, filepath.FromSlash(cleaned))
	rel, err := filepath.Rel(destDir, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("tar entry escapes destination: %q", rawName)
	}
	return target, nil
}

func writeTarRegularFile(tr *tar.Reader, targetPath string, hdr *tar.Header) error {
	if hdr.Size < 0 {
		return fmt.Errorf("negative file size for tar entry %q", hdr.Name)
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o750); err != nil {
		return fmt.Errorf("create parent dir for %q: %w", hdr.Name, err)
	}
	file, err := os.OpenFile(filepath.Clean(targetPath), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, safeFilePerm(hdr.Mode))
	if err != nil {
		return fmt.Errorf("create file %q: %w", hdr.Name, err)
	}
	if _, err := io.CopyN(file, tr, hdr.Size); err != nil {
		_ = file.Close()
		return fmt.Errorf("write file %q: %w", hdr.Name, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close file %q: %w", hdr.Name, err)
	}
	return nil
}

func writeTarSymlink(destDir, targetPath, linkName string) error {
	if linkName == "" || strings.ContainsRune(linkName, 0) || filepath.IsAbs(linkName) || strings.HasPrefix(linkName, "/") {
		return fmt.Errorf("unsafe symlink target %q", linkName)
	}
	resolved := filepath.Clean(filepath.Join(filepath.Dir(targetPath), filepath.FromSlash(linkName)))
	rel, err := filepath.Rel(destDir, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("symlink target escapes destination: %q", linkName)
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o750); err != nil {
		return fmt.Errorf("create parent dir for symlink: %w", err)
	}
	_ = os.Remove(targetPath)
	return os.Symlink(linkName, targetPath)
}

func writeTarHardlink(destDir, targetPath, linkName string) error {
	linkTarget, err := safeTarTarget(destDir, linkName)
	if err != nil {
		return fmt.Errorf("unsafe hardlink target: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o750); err != nil {
		return fmt.Errorf("create parent dir for hardlink: %w", err)
	}
	_ = os.Remove(targetPath)
	return os.Link(linkTarget, targetPath)
}

func safeDirPerm(mode int64) os.FileMode {
	masked := mode & 0o777
	if masked <= 0 {
		return 0o750
	}
	return os.FileMode(masked) | 0o700
}

func safeFilePerm(mode int64) os.FileMode {
	masked := mode & 0o777
	if masked <= 0 {
		return 0o600
	}
	return os.FileMode(masked) | 0o600
}

func linkLocalDepDirs(repoRoot, destDir string) {
	absRepo, err := filepath.Abs(repoRoot)
	if err != nil {
		return
	}
	for _, name := range localDependencyDirs {
		src := filepath.Join(absRepo, name)
		info, statErr := os.Stat(src)
		if statErr != nil || !info.IsDir() {
			continue
		}
		dst := filepath.Join(destDir, name)
		if _, lstatErr := os.Lstat(dst); !errors.Is(lstatErr, os.ErrNotExist) {
			continue
		}
		_ = os.Symlink(src, dst)
	}
}
