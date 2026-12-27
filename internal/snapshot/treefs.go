package snapshot

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hryang/code-review/internal/procgroup"
)

const (
	maxTreeFSBlobBytes = 512 << 20
	fsOpOpen           = "open"
	gitObjectTypeBlob  = "blob"
)

// TreeFS is a read-only fs.FS view of a Git tree SHA backed by a single
// long-lived `git cat-file --batch` process. It never reads the working tree,
// index, or HEAD and only serves paths present in the captured snapshot tree.
type TreeFS struct {
	repoRoot string
	treeSHA  string
	blobs    map[string]string

	cancel context.CancelFunc

	mu       sync.Mutex
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   *bufio.Reader
	stderr   bytes.Buffer
	closed   bool
	closeErr error
}

var (
	_ fs.FS          = (*TreeFS)(nil)
	_ fs.ReadDirFS   = (*TreeFS)(nil)
	_ fs.StatFS      = (*TreeFS)(nil)
	_ fs.ReadDirFile = (*treeDirFile)(nil)
)

// OpenTreeFS opens a read-only fs.FS for treeSHA, listing its blobs once and
// reusing one background `git cat-file --batch` process for all subsequent
// reads. Callers must Close the view to reap the process.
func OpenTreeFS(ctx context.Context, repoRoot, treeSHA string) (*TreeFS, error) {
	trimmedRoot := strings.TrimSpace(repoRoot)
	if trimmedRoot == "" {
		return nil, errors.New("snapshot TreeFS: repo root is required")
	}
	root := filepath.Clean(trimmedRoot)
	blobs, err := TreeBlobs(ctx, root, strings.TrimSpace(treeSHA))
	if err != nil {
		return nil, fmt.Errorf("snapshot TreeFS list tree %q: %w", treeSHA, err)
	}
	tree := &TreeFS{
		repoRoot: root,
		treeSHA:  strings.TrimSpace(treeSHA),
		blobs:    blobs,
	}
	if err := tree.startProcess(ctx); err != nil {
		return nil, err
	}
	return tree, nil
}

func (t *TreeFS) startProcess(ctx context.Context) error {
	procCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(procCtx, "git", "cat-file", "--batch")
	cmd.Dir = t.repoRoot
	procgroup.Configure(cmd, procgroup.DefaultWaitDelay)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return fmt.Errorf("git cat-file --batch stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cancel()
		return fmt.Errorf("git cat-file --batch stdout pipe: %w", err)
	}
	cmd.Stderr = &t.stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		cancel()
		return fmt.Errorf("git cat-file --batch start: %w", err)
	}
	t.cancel = cancel
	t.cmd = cmd
	t.stdin = stdin
	t.stdout = bufio.NewReaderSize(stdoutPipe, 64*1024)
	return nil
}

// Open opens a snapshot file or directory. Skipped untracked files are not in
// the captured tree and therefore return fs.ErrNotExist.
func (t *TreeFS) Open(name string) (fs.File, error) {
	if t == nil {
		return nil, fs.ErrClosed
	}
	clean, err := cleanTreeFSPath(name)
	if err != nil {
		return nil, err
	}
	if err := t.checkOpen(clean); err != nil {
		return nil, err
	}
	if sha, ok := t.blobs[clean]; ok {
		data, readErr := t.readBlob(sha)
		if readErr != nil {
			if errors.Is(readErr, fs.ErrNotExist) {
				return nil, &fs.PathError{Op: fsOpOpen, Path: name, Err: fs.ErrNotExist}
			}
			return nil, readErr
		}
		info := treeFileInfo{name: path.Base(clean), size: int64(len(data)), mode: 0o444}
		return &treeFile{info: info, data: data}, nil
	}
	if t.isDir(clean) {
		return &treeDirFile{tree: t, name: path.Base(clean), path: clean}, nil
	}
	return nil, &fs.PathError{Op: fsOpOpen, Path: name, Err: fs.ErrNotExist}
}

// ReadDir lists immediate children of name in deterministic name order.
func (t *TreeFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if t == nil {
		return nil, fs.ErrClosed
	}
	clean, err := cleanTreeFSPath(name)
	if err != nil {
		return nil, err
	}
	if err := t.checkOpen(clean); err != nil {
		return nil, err
	}
	if _, isFile := t.blobs[clean]; isFile {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	if !t.isDir(clean) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	return t.dirEntries(clean), nil
}

// Stat returns metadata for a snapshot file or directory.
func (t *TreeFS) Stat(name string) (fs.FileInfo, error) {
	if t == nil {
		return nil, fs.ErrClosed
	}
	clean, err := cleanTreeFSPath(name)
	if err != nil {
		return nil, err
	}
	if err := t.checkOpen(clean); err != nil {
		return nil, err
	}
	if sha, ok := t.blobs[clean]; ok {
		data, readErr := t.readBlob(sha)
		if readErr != nil {
			if errors.Is(readErr, fs.ErrNotExist) {
				return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
			}
			return nil, readErr
		}
		return treeFileInfo{name: path.Base(clean), size: int64(len(data)), mode: 0o444}, nil
	}
	if t.isDir(clean) {
		size := int64(0)
		if clean == "." {
			size = int64(len(t.blobs))
		}
		return treeFileInfo{name: path.Base(clean), size: size, mode: fs.ModeDir | 0o555, dir: true}, nil
	}
	return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
}

// Close terminates the background cat-file process and marks the view closed.
// It is idempotent.
func (t *TreeFS) Close() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	if t.closed {
		err := t.closeErr
		t.mu.Unlock()
		return err
	}
	t.closed = true
	stdin := t.stdin
	cancel := t.cancel
	cmd := t.cmd
	t.stdin = nil
	t.stdout = nil
	t.mu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	if cancel != nil {
		cancel()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Wait()
	}
	return nil
}

func (t *TreeFS) checkOpen(clean string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return &fs.PathError{Op: fsOpOpen, Path: clean, Err: fs.ErrClosed}
	}
	return nil
}

func (t *TreeFS) isDir(clean string) bool {
	if clean == "." {
		return true
	}
	prefix := clean + "/"
	for p := range t.blobs {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

func treePathUnderDir(clean, p, prefix string) (string, bool) {
	if clean == "." {
		return p, true
	}
	return strings.CutPrefix(p, prefix)
}

func (t *TreeFS) dirEntries(clean string) []fs.DirEntry {
	type child struct {
		name  string
		isDir bool
		sha   string
	}
	byName := make(map[string]child)
	prefix := clean + "/"
	for p, sha := range t.blobs {
		rest, ok := treePathUnderDir(clean, p, prefix)
		if !ok {
			continue
		}
		seg, _, deeper := strings.Cut(rest, "/")
		if seg == "" {
			continue
		}
		if existing, ok := byName[seg]; ok {
			if deeper {
				existing.isDir = true
				existing.sha = ""
				byName[seg] = existing
			}
			continue
		}
		if deeper {
			byName[seg] = child{name: seg, isDir: true}
		} else {
			byName[seg] = child{name: seg, sha: sha}
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]fs.DirEntry, 0, len(names))
	for _, name := range names {
		c := byName[name]
		out = append(out, &treeDirEntry{info: treeFileInfo{
			name: c.name,
			mode: map[bool]fs.FileMode{true: fs.ModeDir | 0o555, false: 0o444}[c.isDir],
			dir:  c.isDir,
		}, sha: c.sha})
	}
	return out
}

func (t *TreeFS) readBlob(sha string) ([]byte, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, fs.ErrClosed
	}
	if t.cmd == nil || t.stdin == nil || t.stdout == nil {
		return nil, errors.New("git cat-file --batch process is not running")
	}
	if _, err := io.WriteString(t.stdin, sha+"\n"); err != nil {
		return nil, fmt.Errorf("git cat-file --batch write: %w", err)
	}
	header, err := t.stdout.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("git cat-file --batch read header: %w", err)
	}
	header = strings.TrimSuffix(header, "\n")
	if strings.HasSuffix(header, " missing") || header == "missing" {
		return nil, fs.ErrNotExist
	}
	fields := strings.Fields(header)
	if len(fields) < 3 || fields[1] != gitObjectTypeBlob {
		return nil, fmt.Errorf("git cat-file --batch unexpected header %q", header)
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 || size > maxTreeFSBlobBytes {
		return nil, fmt.Errorf("git cat-file --batch invalid blob size %q", fields[2])
	}
	buf := make([]byte, size+1)
	if _, err = io.ReadFull(t.stdout, buf); err != nil {
		return nil, fmt.Errorf("git cat-file --batch read blob: %w", err)
	}
	return buf[:size], nil
}

func cleanTreeFSPath(name string) (string, error) {
	if name == "" || !fs.ValidPath(name) {
		return "", &fs.PathError{Op: fsOpOpen, Path: name, Err: fs.ErrInvalid}
	}
	return path.Clean(name), nil
}

type treeFileInfo struct {
	name string
	size int64
	mode fs.FileMode
	dir  bool
}

func (i treeFileInfo) Name() string      { return i.name }
func (i treeFileInfo) Size() int64       { return i.size }
func (i treeFileInfo) Mode() fs.FileMode { return i.mode }
func (treeFileInfo) ModTime() time.Time  { return time.Time{} }
func (i treeFileInfo) IsDir() bool       { return i.dir }
func (treeFileInfo) Sys() any            { return nil }

type treeFile struct {
	info   treeFileInfo
	data   []byte
	offset int
}

func (f *treeFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *treeFile) Read(p []byte) (int, error) {
	if f.offset >= len(f.data) {
		return 0, io.EOF
	}
	n := copy(p, f.data[f.offset:])
	f.offset += n
	return n, nil
}
func (*treeFile) Close() error { return nil }

type treeDirEntry struct {
	info treeFileInfo
	sha  string
}

func (e *treeDirEntry) Name() string               { return e.info.Name() }
func (e *treeDirEntry) IsDir() bool                { return e.info.IsDir() }
func (e *treeDirEntry) Type() fs.FileMode          { return e.info.Mode().Type() }
func (e *treeDirEntry) Info() (fs.FileInfo, error) { return e.info, nil }

type treeDirFile struct {
	tree   *TreeFS
	name   string
	path   string
	offset int
}

func (d *treeDirFile) Stat() (fs.FileInfo, error) {
	return d.tree.Stat(d.path)
}

func (d *treeDirFile) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.path, Err: fs.ErrInvalid}
}
func (*treeDirFile) Close() error { return nil }
func (d *treeDirFile) ReadDir(n int) ([]fs.DirEntry, error) {
	entries := d.tree.dirEntries(d.path)
	if n <= 0 {
		return entries, nil
	}
	if d.offset >= len(entries) {
		return nil, io.EOF
	}
	end := min(d.offset+n, len(entries))
	out := entries[d.offset:end]
	d.offset = end
	return out, nil
}
