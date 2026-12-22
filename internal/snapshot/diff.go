package snapshot

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// LineRange represents an inclusive 1-based line interval in a file's target version.
type LineRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// ChangedFile summarizes per-file diff statistics and exact changed line ranges.
type ChangedFile struct {
	Path          string      `json:"path"`
	Status        string      `json:"status"`
	AddedLines    int         `json:"added_lines"`
	DeletedLines  int         `json:"deleted_lines"`
	ChangedRanges []LineRange `json:"changed_ranges"`
}

// DiffResult holds the unified patch text and structured file/range summaries between two trees.
type DiffResult struct {
	Patch        string
	Files        []ChangedFile
	TotalAdded   int
	TotalDeleted int
	Empty        bool
}

// ChangedPaths returns all changed file paths in sorted order.
func (d DiffResult) ChangedPaths() []string {
	paths := make([]string, len(d.Files))
	for i, f := range d.Files {
		paths[i] = f.Path
	}
	return paths
}

// TotalChangedLines returns the sum of added and deleted lines across all files.
func (d DiffResult) TotalChangedLines() int {
	return d.TotalAdded + d.TotalDeleted
}

// RangesForFile returns exact changed line ranges for the given slash-normalized path.
func (d DiffResult) RangesForFile(path string) []LineRange {
	norm := normalizeRelPath(path)
	for _, f := range d.Files {
		if f.Path == norm {
			return f.ChangedRanges
		}
	}
	return nil
}

// DiffTrees computes a unified patch, changed file entries (A/M/D/R), line counts,
// and exact changed line ranges between two Git tree SHAs.
func DiffTrees(ctx context.Context, repoRoot, fromTreeSHA, toTreeSHA string) (DiffResult, error) {
	if fromTreeSHA == toTreeSHA {
		return DiffResult{Files: []ChangedFile{}, Empty: true}, nil
	}
	root := filepath.Clean(repoRoot)

	statusOut, err := gitOutput(ctx, root, nil, nil,
		"diff-tree", "-r", "-M", "--no-commit-id", "--name-status", "-z", fromTreeSHA, toTreeSHA)
	if err != nil {
		return DiffResult{}, fmt.Errorf("diff-tree name-status: %w", err)
	}
	files := parseNameStatus(statusOut)

	patchOut, err := gitOutput(ctx, root, nil, nil,
		"diff-tree", "-r", "-M", "--no-commit-id", "-p", "--unified=3", fromTreeSHA, toTreeSHA)
	if err != nil {
		return DiffResult{}, fmt.Errorf("diff-tree patch: %w", err)
	}
	patch := string(patchOut)

	parsed := parseUnifiedPatch(patch)
	fileMap := make(map[string]*ChangedFile, len(files))
	for i := range files {
		fileMap[files[i].Path] = &files[i]
	}

	var totalAdded, totalDeleted int
	for path, stats := range parsed {
		totalAdded += stats.added
		totalDeleted += stats.deleted
		if cf, ok := fileMap[path]; ok {
			cf.AddedLines = stats.added
			cf.DeletedLines = stats.deleted
			cf.ChangedRanges = coalesceRanges(stats.ranges)
		}
	}

	slices.SortFunc(files, func(a, b ChangedFile) int {
		return strings.Compare(a.Path, b.Path)
	})

	empty := len(files) == 0 && strings.TrimSpace(patch) == ""
	return DiffResult{
		Patch:        patch,
		Files:        files,
		TotalAdded:   totalAdded,
		TotalDeleted: totalDeleted,
		Empty:        empty,
	}, nil
}

func parseNameStatus(raw []byte) []ChangedFile {
	tokens := bytes.Split(raw, []byte{0})
	files := make([]ChangedFile, 0)
	for i := 0; i < len(tokens); i++ {
		if len(tokens[i]) == 0 {
			continue
		}
		code := string(tokens[i])
		switch code[0] {
		case 'R', 'C':
			if i+2 >= len(tokens) {
				return files
			}
			newPath := normalizeRelPath(string(tokens[i+2]))
			status := "R"
			if code[0] == 'C' {
				status = "A"
			}
			files = append(files, ChangedFile{
				Path:          newPath,
				Status:        status,
				ChangedRanges: []LineRange{},
			})
			i += 2
		default:
			if i+1 >= len(tokens) {
				return files
			}
			p := normalizeRelPath(string(tokens[i+1]))
			status := normalizeStatus(code)
			files = append(files, ChangedFile{
				Path:          p,
				Status:        status,
				ChangedRanges: []LineRange{},
			})
			i++
		}
	}
	return files
}

func normalizeStatus(code string) string {
	switch code[0] {
	case 'A':
		return "A"
	case 'D':
		return "D"
	case 'R':
		return "R"
	default:
		return "M"
	}
}

type patchFileStats struct {
	added   int
	deleted int
	ranges  []LineRange
}

func parseUnifiedPatch(patch string) map[string]*patchFileStats {
	result := make(map[string]*patchFileStats)
	var current *patchFileStats
	var oldPath, newPath string
	inHunk := false
	newLine := 0
	hunkDeleted := false
	hunkAdded := false

	finalizeHunk := func() {
		if inHunk && current != nil && hunkDeleted && !hunkAdded {
			pos := max(1, newLine)
			current.ranges = append(current.ranges, LineRange{Start: pos, End: pos})
		}
		inHunk = false
		hunkDeleted = false
		hunkAdded = false
	}

	for line := range strings.SplitSeq(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			finalizeHunk()
			current = nil
			oldPath, newPath = parseDiffGitHeader(line)
			if target := pickDiffTargetPath(oldPath, newPath); target != "" {
				current = ensureStats(result, target)
			}
		case strings.HasPrefix(line, "--- "):
			if p := trimDiffPathPrefix(strings.TrimPrefix(line, "--- "), "a/"); p != "" {
				oldPath = p
			}
		case strings.HasPrefix(line, "+++ "):
			if p := trimDiffPathPrefix(strings.TrimPrefix(line, "+++ "), "b/"); p != "" {
				newPath = p
				current = ensureStats(result, newPath)
			} else if oldPath != "" {
				current = ensureStats(result, oldPath)
			}
		case strings.HasPrefix(line, "@@ "):
			finalizeHunk()
			if start, ok := parseHunkNewStart(line); ok {
				inHunk = true
				newLine = start
			}
		case inHunk && current != nil:
			newLine, hunkAdded, hunkDeleted = applyHunkLine(line, current, newLine, hunkAdded, hunkDeleted)
		}
	}
	finalizeHunk()
	return result
}

func ensureStats(m map[string]*patchFileStats, path string) *patchFileStats {
	if s, ok := m[path]; ok {
		return s
	}
	s := &patchFileStats{}
	m[path] = s
	return s
}

func applyHunkLine(
	line string,
	stats *patchFileStats,
	newLine int,
	hunkAdded, hunkDeleted bool,
) (nextLine int, added, deleted bool) {
	if line == "" || strings.HasPrefix(line, `\`) {
		return newLine, hunkAdded, hunkDeleted
	}
	switch line[0] {
	case '+':
		stats.added++
		pos := max(1, newLine)
		stats.ranges = append(stats.ranges, LineRange{Start: pos, End: pos})
		return newLine + 1, true, hunkDeleted
	case '-':
		stats.deleted++
		return newLine, hunkAdded, true
	case ' ':
		if hunkDeleted && !hunkAdded {
			pos := max(1, newLine)
			stats.ranges = append(stats.ranges, LineRange{Start: pos, End: pos})
		}
		return newLine + 1, false, false
	default:
		return newLine, hunkAdded, hunkDeleted
	}
}

func parseDiffGitHeader(line string) (oldPath, newPath string) {
	rest := strings.TrimPrefix(line, "diff --git ")
	oldPart, newPart, ok := strings.Cut(rest, " b/")
	if !ok {
		return "", ""
	}
	oldPath = normalizeRelPath(strings.TrimPrefix(oldPart, "a/"))
	newPath = normalizeRelPath(newPart)
	return oldPath, newPath
}

func pickDiffTargetPath(oldPath, newPath string) string {
	if newPath != "" {
		return newPath
	}
	return oldPath
}

func trimDiffPathPrefix(raw, prefix string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "/dev/null" {
		return ""
	}
	return normalizeRelPath(strings.TrimPrefix(trimmed, prefix))
}

func parseHunkNewStart(line string) (int, bool) {
	_, rest, ok := strings.Cut(line, " +")
	if !ok {
		return 0, false
	}
	endIdx := strings.IndexAny(rest, ", ")
	if endIdx < 0 {
		return 0, false
	}
	start, err := strconv.Atoi(rest[:endIdx])
	if err != nil {
		return 0, false
	}
	return start, true
}

func coalesceRanges(ranges []LineRange) []LineRange {
	if len(ranges) == 0 {
		return []LineRange{}
	}
	slices.SortFunc(ranges, func(a, b LineRange) int {
		if a.Start != b.Start {
			return a.Start - b.Start
		}
		return a.End - b.End
	})
	merged := []LineRange{ranges[0]}
	for _, r := range ranges[1:] {
		last := &merged[len(merged)-1]
		if r.Start <= last.End+1 {
			if r.End > last.End {
				last.End = r.End
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged
}
