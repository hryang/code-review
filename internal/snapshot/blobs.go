package snapshot

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// EmptyBlobSHA is the canonical Git empty blob object hash used for added/deleted file diffs.
const EmptyBlobSHA = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"

// BlobPair identifies a single file's before/after blob SHAs ("" represents absent/deleted).
type BlobPair struct {
	Path    string
	OldBlob string
	NewBlob string
}

// TreeBlobs lists all blob entries under treeSHA keyed by slash-normalized repo-relative path.
func TreeBlobs(ctx context.Context, repoRoot, treeSHA string) (map[string]string, error) {
	blobs := make(map[string]string)
	if strings.TrimSpace(treeSHA) == "" || treeSHA == emptyTreeSHA {
		return blobs, nil
	}
	root := filepath.Clean(repoRoot)
	out, err := gitOutput(ctx, root, nil, nil, "ls-tree", "-r", "-z", treeSHA)
	if err != nil {
		return nil, fmt.Errorf("ls-tree %s: %w", treeSHA, err)
	}
	for entry := range bytes.SplitSeq(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, relPath, ok := bytes.Cut(entry, []byte{'\t'})
		if !ok {
			continue
		}
		fields := strings.Fields(string(meta))
		if len(fields) < 3 || fields[1] != gitObjectTypeBlob {
			continue
		}
		norm := normalizeRelPath(string(relPath))
		if norm != "" {
			blobs[norm] = fields[2]
		}
	}
	return blobs, nil
}

// CheckBlobsExist verifies existence of all given blob SHAs in a single
// `git cat-file --batch-check` call. Empty string and EmptyBlobSHA are treated
// as present sentinels; context cancellation and git execution errors are returned.
func CheckBlobsExist(ctx context.Context, repoRoot string, shas []string) (map[string]bool, error) {
	result := make(map[string]bool, len(shas))
	var toQuery []string
	var stdin strings.Builder
	for _, raw := range shas {
		sha := strings.TrimSpace(raw)
		if _, seen := result[sha]; seen {
			continue
		}
		if sha == "" || sha == EmptyBlobSHA {
			result[sha] = true
			continue
		}
		result[sha] = false
		toQuery = append(toQuery, sha)
		stdin.WriteString(sha)
		stdin.WriteByte('\n')
	}
	if len(toQuery) == 0 {
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root := filepath.Clean(repoRoot)
	out, err := gitOutput(ctx, root, nil, []byte(stdin.String()), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, fmt.Errorf("cat-file --batch-check: %w", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	for i, line := range lines {
		if i >= len(toQuery) {
			break
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == "blob" {
			result[toQuery[i]] = true
		}
	}
	return result, nil
}

// BlobExists reports whether blobSHA exists as a blob object in the repository.
// Empty string and EmptyBlobSHA are treated as present sentinels.
func BlobExists(ctx context.Context, repoRoot, blobSHA string) bool {
	res, err := CheckBlobsExist(ctx, repoRoot, []string{blobSHA})
	if err != nil {
		return false
	}
	return res[strings.TrimSpace(blobSHA)]
}

// DiffBlobPairs generates a combined unified diff with normalized repo-relative
// path headers (never SHA headers, never mixing empty-tree with blob objects).
func DiffBlobPairs(ctx context.Context, repoRoot string, pairs []BlobPair) (DiffResult, error) {
	if len(pairs) == 0 {
		return DiffResult{Files: []ChangedFile{}, Empty: true}, nil
	}
	root := filepath.Clean(repoRoot)
	sorted := slices.Clone(pairs)
	slices.SortFunc(sorted, func(a, b BlobPair) int {
		return strings.Compare(normalizeRelPath(a.Path), normalizeRelPath(b.Path))
	})

	var patchBuf strings.Builder
	files := make([]ChangedFile, 0, len(sorted))
	seen := make(map[string]bool, len(sorted))
	var totalAdded, totalDeleted int

	for i := range sorted {
		p := &sorted[i]
		norm := normalizeRelPath(p.Path)
		if norm == "" || seen[norm] || p.OldBlob == p.NewBlob {
			continue
		}
		seen[norm] = true
		cf, filePatch, err := diffOneBlobPair(ctx, root, norm, p.OldBlob, p.NewBlob)
		if err != nil {
			return DiffResult{}, err
		}
		if filePatch == "" {
			continue
		}
		patchBuf.WriteString(filePatch)
		if !strings.HasSuffix(filePatch, "\n") {
			patchBuf.WriteByte('\n')
		}
		totalAdded += cf.AddedLines
		totalDeleted += cf.DeletedLines
		files = append(files, cf)
	}

	patch := patchBuf.String()
	return DiffResult{
		Patch:        patch,
		Files:        files,
		TotalAdded:   totalAdded,
		TotalDeleted: totalDeleted,
		Empty:        len(files) == 0 && strings.TrimSpace(patch) == "",
	}, nil
}

func diffOneBlobPair(ctx context.Context, root, norm, oldBlob, newBlob string) (ChangedFile, string, error) {
	if oldBlob == EmptyBlobSHA {
		oldBlob = ""
	}
	if newBlob == EmptyBlobSHA {
		newBlob = ""
	}
	if oldBlob == "" || newBlob == "" {
		return diffBlobAgainstEmpty(ctx, root, norm, oldBlob, newBlob)
	}
	raw, err := gitOutput(ctx, root, nil, nil, "diff", "--no-color", "--no-ext-diff", "--unified=3", oldBlob, newBlob)
	if err != nil {
		return ChangedFile{}, "", fmt.Errorf("diff blobs for %s (%s..%s): %w", norm, oldBlob, newBlob, err)
	}
	filePatch := rewriteBlobDiffHeaders(string(raw), norm)
	if strings.TrimSpace(filePatch) == "" {
		return ChangedFile{}, "", nil
	}
	parsed := parseUnifiedPatch(filePatch)
	cf := ChangedFile{
		Path:          norm,
		Status:        "M",
		ChangedRanges: []LineRange{},
	}
	if stats, ok := parsed[norm]; ok {
		cf.AddedLines = stats.added
		cf.DeletedLines = stats.deleted
		cf.ChangedRanges = coalesceRanges(stats.ranges)
	}
	return cf, filePatch, nil
}

// diffBlobAgainstEmpty synthesizes a standard unified diff when one side is absent,
// avoiding passing EmptyBlobSHA to `git diff` (it may not be materialized in the ODB).
func diffBlobAgainstEmpty(ctx context.Context, root, norm, oldBlob, newBlob string) (ChangedFile, string, error) {
	isAdd := oldBlob == ""
	sha, status, sign := oldBlob, "D", '-'
	oldHeader, newHeader := "--- a/"+norm, "+++ /dev/null"
	modeLine := "deleted file mode 100644"
	if isAdd {
		sha, status, sign = newBlob, "A", '+'
		oldHeader, newHeader = "--- /dev/null", "+++ b/"+norm
		modeLine = "new file mode 100644"
	}
	if sha == "" || sha == EmptyBlobSHA {
		patch := fmt.Sprintf("diff --git a/%s b/%s\n%s\n", norm, norm, modeLine)
		return ChangedFile{Path: norm, Status: status, ChangedRanges: []LineRange{}}, patch, nil
	}

	content, err := gitOutput(ctx, root, nil, nil, "cat-file", "blob", sha)
	if err != nil {
		return ChangedFile{}, "", fmt.Errorf("read blob %s for %s: %w", sha, norm, err)
	}
	if bytes.IndexByte(content, 0) >= 0 {
		patch := fmt.Sprintf("diff --git a/%s b/%s\n%s\nBinary files %s and %s differ\n",
			norm, norm, modeLine, oldHeader[4:], newHeader[4:])
		return ChangedFile{Path: norm, Status: status, ChangedRanges: []LineRange{}}, patch, nil
	}

	lines, hasNoEOL := splitBlobLines(string(content))
	n := len(lines)
	if n == 0 {
		patch := fmt.Sprintf("diff --git a/%s b/%s\n%s\n", norm, norm, modeLine)
		return ChangedFile{Path: norm, Status: status, ChangedRanges: []LineRange{}}, patch, nil
	}

	var b strings.Builder
	short := sha
	if len(short) > 7 {
		short = short[:7]
	}
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n%s\n", norm, norm, modeLine)
	if isAdd {
		fmt.Fprintf(&b, "index 0000000..%s\n", short)
	} else {
		fmt.Fprintf(&b, "index %s..0000000\n", short)
	}
	fmt.Fprintf(&b, "%s\n%s\n", oldHeader, newHeader)
	if isAdd {
		fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", n)
	} else {
		fmt.Fprintf(&b, "@@ -1,%d +0,0 @@\n", n)
	}
	for _, line := range lines {
		b.WriteRune(sign)
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if hasNoEOL {
		b.WriteString("\\ No newline at end of file\n")
	}

	cf := ChangedFile{
		Path:          norm,
		Status:        status,
		ChangedRanges: []LineRange{},
	}
	if isAdd {
		cf.AddedLines = n
		cf.ChangedRanges = []LineRange{{Start: 1, End: n}}
	} else {
		cf.DeletedLines = n
		// Emit a synthetic line-1 anchor matching parseUnifiedPatch so Delta Scope Lock
		// keeps findings on deleted spillover files.
		cf.ChangedRanges = []LineRange{{Start: 1, End: 1}}
	}
	return cf, b.String(), nil
}

func splitBlobLines(content string) (lines []string, hasNoTrailingNewline bool) {
	if content == "" {
		return nil, false
	}
	if trimmed, ok := strings.CutSuffix(content, "\n"); ok {
		return strings.Split(trimmed, "\n"), false
	}
	return strings.Split(content, "\n"), true
}

// UnionDiffRanges merges two DiffResults' changed line ranges per file for Delta Scope Lock.
func UnionDiffRanges(a, b DiffResult) DiffResult {
	byPath := make(map[string][]LineRange, len(a.Files)+len(b.Files))
	addAll := func(d DiffResult) {
		for i := range d.Files {
			f := &d.Files[i]
			if len(f.ChangedRanges) > 0 {
				byPath[f.Path] = append(byPath[f.Path], f.ChangedRanges...)
			}
		}
	}
	addAll(a)
	addAll(b)

	files := make([]ChangedFile, 0, len(byPath))
	for p, ranges := range byPath {
		files = append(files, ChangedFile{
			Path:          p,
			Status:        "M",
			ChangedRanges: coalesceRanges(ranges),
		})
	}
	slices.SortFunc(files, func(x, y ChangedFile) int {
		return strings.Compare(x.Path, y.Path)
	})
	return DiffResult{
		Files: files,
		Empty: len(files) == 0,
	}
}

func rewriteBlobDiffHeaders(raw, relPath string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	headerDone := false
	for _, line := range lines {
		if headerDone {
			out = append(out, line)
			continue
		}
		switch {
		case strings.HasPrefix(line, "diff --git "):
			out = append(out, "diff --git a/"+relPath+" b/"+relPath)
		case strings.HasPrefix(line, "Binary files "):
			out = append(out, "Binary files a/"+relPath+" and b/"+relPath+" differ")
			headerDone = true
		case strings.HasPrefix(line, "--- "):
			out = append(out, "--- a/"+relPath)
		case strings.HasPrefix(line, "+++ "):
			out = append(out, "+++ b/"+relPath)
			headerDone = true
		case strings.HasPrefix(line, "@@ "):
			headerDone = true
			out = append(out, line)
		default:
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}
