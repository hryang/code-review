package session

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/snapshot"
)

type specDeltaInfo struct {
	specPaths      []string
	changedPaths   []string
	delta          snapshot.DiffResult
	expandedRanges map[string][]snapshot.LineRange
	triggered      bool
}

var (
	markdownHeadingRE = regexp.MustCompile(`^\s{0,3}(#{1,6})(?:\s|$)`)
	specClauseRefRE   = regexp.MustCompile(`([A-Za-z0-9_][A-Za-z0-9_./@+\-]*):L?(\d+)(?:\s*[-–—~]\s*L?(\d+))?`)
)

func detectSpecDelta(
	ctx context.Context,
	repoRoot string,
	state *State,
	prevTreeSHA, curTreeSHA string,
	capturedDelta snapshot.DiffResult,
	cfg *config.Config,
) (*specDeltaInfo, []protocol.Warning) {
	info := &specDeltaInfo{
		delta:          snapshot.DiffResult{Files: []snapshot.ChangedFile{}, Empty: true},
		expandedRanges: map[string][]snapshot.LineRange{},
	}
	if state == nil || strings.TrimSpace(repoRoot) == "" {
		return info, nil
	}

	changedFiles := capturedDelta.ChangedPaths()
	candidates := specCandidatePaths(repoRoot, state, changedFiles, cfg)
	prevBlobs, curBlobs, blobsOK, warnings := loadSpecTreeBlobs(ctx, repoRoot, prevTreeSHA, curTreeSHA)
	if !blobsOK {
		info.changedPaths = changedSpecCandidates(repoRoot, candidates, changedFiles)
		info.specPaths = slices.Clone(candidates)
		info.delta = filterDeltaDiffForPaths(capturedDelta, info.changedPaths)
		info.expandedRanges = expandSpecDeltaSections(ctx, repoRoot, curTreeSHA, info.delta)
		info.triggered = len(info.changedPaths) > 0
		return info, warnings
	}

	info.changedPaths = diffSpecBlobPaths(candidates, prevBlobs, curBlobs)
	info.specPaths = existingSpecPaths(candidates, curBlobs)
	info.triggered = len(info.changedPaths) > 0
	if !info.triggered {
		return info, warnings
	}

	delta, err := snapshot.DiffBlobPairs(ctx, repoRoot, specBlobPairs(info.changedPaths, prevBlobs, curBlobs))
	if err != nil {
		warnings = append(warnings, protocol.Warning{
			Code:    protocol.WarningSpecBlobCompareFailed,
			Message: fmt.Sprintf("compute Spec delta diff: %v", err),
		})
		delta = filterDeltaDiffForPaths(capturedDelta, info.changedPaths)
	}
	info.delta = delta
	info.expandedRanges = expandSpecDeltaSections(ctx, repoRoot, curTreeSHA, info.delta)
	return info, warnings
}

func specCandidatePaths(repoRoot string, state *State, changedFiles []string, cfg *config.Config) []string {
	candidates := make([]string, 0, len(state.ResolvedSpecPaths)+len(changedFiles))
	seen := make(map[string]bool)
	addCandidate := func(raw string) {
		norm := normalizeSpecCandidate(repoRoot, raw)
		if norm == "" || seen[norm] {
			return
		}
		seen[norm] = true
		candidates = append(candidates, norm)
	}
	for _, p := range EffectiveResolvedSpecPaths(state.ResolvedSpecPath, state.ResolvedSpecPaths) {
		addCandidate(p)
	}
	if cfg != nil {
		for _, p := range cfg.SpecPaths {
			addCandidate(p)
		}
	}
	for _, p := range reviewer.DiscoverTouchedSpecPaths(repoRoot, changedFiles) {
		addCandidate(p)
	}
	return candidates
}

func loadSpecTreeBlobs(ctx context.Context, repoRoot, prevTreeSHA, curTreeSHA string) (prev, cur map[string]string, ok bool, warnings []protocol.Warning) {
	prev, prevErr := snapshot.TreeBlobs(ctx, repoRoot, prevTreeSHA)
	if prevErr != nil {
		warnings = append(warnings, protocol.Warning{
			Code:    protocol.WarningSpecBlobCompareFailed,
			Message: fmt.Sprintf("read previous round tree %s while comparing Spec blobs: %v", prevTreeSHA, prevErr),
		})
		prev = map[string]string{}
	}
	cur, curErr := snapshot.TreeBlobs(ctx, repoRoot, curTreeSHA)
	if curErr != nil {
		warnings = append(warnings, protocol.Warning{
			Code:    protocol.WarningSpecBlobCompareFailed,
			Message: fmt.Sprintf("read current round tree %s while comparing Spec blobs: %v", curTreeSHA, curErr),
		})
		cur = map[string]string{}
	}
	return prev, cur, prevErr == nil && curErr == nil, warnings
}

func changedSpecCandidates(repoRoot string, candidates, changedFiles []string) []string {
	changedSet := make(map[string]bool, len(changedFiles))
	for _, p := range changedFiles {
		if norm := normalizeSpecCandidate(repoRoot, p); norm != "" {
			changedSet[norm] = true
		}
	}
	out := make([]string, 0, len(candidates))
	for _, p := range candidates {
		if changedSet[p] {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func diffSpecBlobPaths(candidates []string, prev, cur map[string]string) []string {
	out := make([]string, 0, len(candidates))
	for _, p := range candidates {
		if prev[p] != cur[p] {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func specBlobPairs(paths []string, prev, cur map[string]string) []snapshot.BlobPair {
	pairs := make([]snapshot.BlobPair, 0, len(paths))
	for _, p := range paths {
		pairs = append(pairs, snapshot.BlobPair{Path: p, OldBlob: prev[p], NewBlob: cur[p]})
	}
	return pairs
}

func normalizeSpecCandidate(repoRoot, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if filepath.IsAbs(trimmed) {
		if rel, err := filepath.Rel(repoRoot, filepath.Clean(trimmed)); err == nil && !strings.HasPrefix(rel, "..") {
			trimmed = rel
		}
	}
	norm := normalizeSpecPath(trimmed)
	if strings.HasPrefix(norm, "../") || norm == ".." {
		return ""
	}
	return norm
}

func existingSpecPaths(candidates []string, curBlobs map[string]string) []string {
	out := make([]string, 0, len(candidates))
	for _, p := range candidates {
		if curBlobs[p] != "" {
			out = append(out, p)
		}
	}
	return out
}

func filterDeltaDiffForPaths(delta snapshot.DiffResult, changedPaths []string) snapshot.DiffResult {
	changed := make(map[string]bool, len(changedPaths))
	for _, p := range changedPaths {
		changed[p] = true
	}
	files := make([]snapshot.ChangedFile, 0, len(changedPaths))
	added, deleted := 0, 0
	for i := range delta.Files {
		f := delta.Files[i]
		if !changed[f.Path] {
			continue
		}
		files = append(files, f)
		added += f.AddedLines
		deleted += f.DeletedLines
	}
	var patch strings.Builder
	slicesList := diffpack.SplitUnifiedDiff(delta.Patch, nil)
	for i := range slicesList {
		slice := &slicesList[i]
		if changed[slice.Path] {
			patch.WriteString(slice.RawPatch)
		}
	}
	p := patch.String()
	return snapshot.DiffResult{
		Patch:        p,
		Files:        files,
		TotalAdded:   added,
		TotalDeleted: deleted,
		Empty:        len(files) == 0 && strings.TrimSpace(p) == "",
	}
}

func expandSpecDeltaSections(ctx context.Context, repoRoot, curTreeSHA string, delta snapshot.DiffResult) map[string][]snapshot.LineRange {
	out := make(map[string][]snapshot.LineRange, len(delta.Files))
	var treeFS *snapshot.TreeFS
	if strings.TrimSpace(curTreeSHA) != "" {
		if opened, err := snapshot.OpenTreeFS(ctx, repoRoot, curTreeSHA); err == nil {
			treeFS = opened
			defer func() { _ = treeFS.Close() }()
		}
	}
	for i := range delta.Files {
		f := &delta.Files[i]
		raw := slices.Clone(f.ChangedRanges)
		if len(raw) == 0 {
			continue
		}
		content, ok := readTreeOrWorkspaceFile(treeFS, repoRoot, f.Path)
		if !ok {
			out[f.Path] = raw
			continue
		}
		expanded := expandRangesToMarkdownSections(content, raw)
		if len(expanded) == 0 {
			expanded = raw
		}
		out[f.Path] = expanded
	}
	return out
}

func readTreeOrWorkspaceFile(treeFS *snapshot.TreeFS, repoRoot, rel string) (string, bool) {
	if treeFS != nil {
		data, err := fs.ReadFile(treeFS, rel)
		if err == nil {
			return string(data), true
		}
	}
	data, err := os.ReadFile(filepath.Join(filepath.Clean(repoRoot), filepath.FromSlash(rel)))
	if err != nil {
		return "", false
	}
	return string(data), true
}

type markdownSection struct {
	start int
	end   int
}

func expandRangesToMarkdownSections(content string, ranges []snapshot.LineRange) []snapshot.LineRange {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = nil
	}
	total := len(lines)
	if total == 0 {
		return nil
	}
	sections := markdownSections(lines)
	if len(sections) == 0 {
		return []snapshot.LineRange{{Start: 1, End: total}}
	}
	out := make([]snapshot.LineRange, 0, len(ranges))
	for _, r := range ranges {
		start := clampLine(r.Start, total)
		end := clampLine(r.End, total)
		end = max(end, start)
		var lo, hi int
		for line := start; line <= end; line++ {
			sec, ok := minimalSectionForLine(sections, line, total)
			if !ok {
				continue
			}
			if lo == 0 || sec.start < lo {
				lo = sec.start
			}
			if sec.end > hi {
				hi = sec.end
			}
		}
		if lo > 0 {
			out = append(out, snapshot.LineRange{Start: lo, End: hi})
		}
	}
	return coalesceLineRanges(out)
}

func clampLine(line, total int) int {
	if line < 1 {
		return 1
	}
	if line > total {
		return total
	}
	return line
}

func markdownSections(lines []string) []markdownSection {
	type heading struct {
		line  int
		level int
	}
	var headings []heading
	inFence := false
	fenceMarker := ""
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			marker := trimmed[:3]
			if !inFence {
				inFence = true
				fenceMarker = marker
			} else if marker == fenceMarker {
				inFence = false
				fenceMarker = ""
			}
			continue
		}
		if inFence {
			continue
		}
		m := markdownHeadingRE.FindStringSubmatch(line)
		if len(m) < 2 {
			continue
		}
		headings = append(headings, heading{line: i + 1, level: len(m[1])})
	}
	if len(headings) == 0 {
		return nil
	}
	sections := make([]markdownSection, 0, len(headings)+1)
	if headings[0].line > 1 {
		sections = append(sections, markdownSection{start: 1, end: headings[0].line - 1})
	}
	for i := range headings {
		end := len(lines)
		for j := i + 1; j < len(headings); j++ {
			if headings[j].level <= headings[i].level {
				end = headings[j].line - 1
				break
			}
		}
		sections = append(sections, markdownSection{start: headings[i].line, end: end})
	}
	return sections
}

func minimalSectionForLine(sections []markdownSection, line, total int) (markdownSection, bool) {
	var best markdownSection
	found := false
	for _, sec := range sections {
		if line < sec.start || line > sec.end {
			continue
		}
		if !found || sec.start > best.start || (sec.start == best.start && sec.end < best.end) {
			best = sec
			found = true
		}
	}
	if found {
		return best, true
	}
	return markdownSection{start: 1, end: total}, false
}

func coalesceLineRanges(ranges []snapshot.LineRange) []snapshot.LineRange {
	if len(ranges) == 0 {
		return nil
	}
	slices.SortFunc(ranges, func(a, b snapshot.LineRange) int {
		if a.Start != b.Start {
			return a.Start - b.Start
		}
		return a.End - b.End
	})
	out := []snapshot.LineRange{ranges[0]}
	for _, r := range ranges[1:] {
		last := &out[len(out)-1]
		if r.Start <= last.End+1 {
			if r.End > last.End {
				last.End = r.End
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

func applySpecDeltaToState(state *State, info *specDeltaInfo) {
	if state == nil || info == nil {
		return
	}
	merged := EffectiveResolvedSpecPaths(state.ResolvedSpecPath, state.ResolvedSpecPaths)
	seen := make(map[string]bool, len(merged)+len(info.changedPaths))
	for _, p := range merged {
		seen[p] = true
	}
	for _, p := range info.changedPaths {
		norm := normalizeSpecPath(p)
		if norm != "" && !seen[norm] {
			seen[norm] = true
			merged = append(merged, norm)
		}
	}
	if len(merged) == 0 {
		return
	}
	state.ResolvedSpecPaths = merged
	if state.ResolvedSpecPath == "" {
		state.ResolvedSpecPath = merged[0]
	}
}

func findingHasSpecSource(lenses []string) bool {
	for _, lensID := range lenses {
		if strings.EqualFold(strings.TrimSpace(lensID), "spec") {
			return true
		}
	}
	return false
}

func specClauseIntersectsDelta(ruleOrSpecRef, evidence string, expanded map[string][]snapshot.LineRange) bool {
	if len(expanded) == 0 {
		return false
	}
	text := ruleOrSpecRef + "\n" + evidence
	for _, m := range specClauseRefRE.FindAllStringSubmatch(text, -1) {
		if len(m) < 3 {
			continue
		}
		refPath := normalizeSpecPath(strings.TrimPrefix(m[1], "./"))
		start, _ := strconv.Atoi(m[2])
		end := start
		if len(m) >= 4 && m[3] != "" {
			if parsed, err := strconv.Atoi(m[3]); err == nil {
				end = parsed
			}
		}
		if start <= 0 {
			continue
		}
		if end < start {
			end = start
		}
		for _, candidate := range specRefPathCandidates(refPath) {
			ranges, ok := expanded[candidate]
			if !ok {
				continue
			}
			if rangesOverlap(start, end, ranges) {
				return true
			}
		}
	}
	return false
}

func specClauseMentionsSpec(ruleOrSpecRef, evidence string, specDelta *specDeltaInfo) bool {
	if specDelta == nil {
		return false
	}
	known := make(map[string]bool, len(specDelta.specPaths)+len(specDelta.expandedRanges)+len(specDelta.changedPaths))
	addPath := func(raw string) {
		if norm := normalizeSpecPath(raw); norm != "" {
			known[norm] = true
		}
	}
	for _, p := range specDelta.specPaths {
		addPath(p)
	}
	for p := range specDelta.expandedRanges {
		addPath(p)
	}
	for _, p := range specDelta.changedPaths {
		addPath(p)
	}
	if len(known) == 0 {
		return false
	}
	text := ruleOrSpecRef + "\n" + evidence
	for _, m := range specClauseRefRE.FindAllStringSubmatch(text, -1) {
		if len(m) < 3 {
			continue
		}
		refPath := normalizeSpecPath(strings.TrimPrefix(m[1], "./"))
		for _, candidate := range specRefPathCandidates(refPath) {
			if known[candidate] {
				return true
			}
		}
	}
	return false
}

func specRefPathCandidates(refPath string) []string {
	base := normalizeSpecPath(refPath)
	if base == "" {
		return nil
	}
	out := []string{base}
	for _, prefix := range []string{"a/", "b/"} {
		if trimmed, ok := strings.CutPrefix(base, prefix); ok {
			out = append(out, trimmed)
		}
	}
	if cleaned := path.Clean(base); cleaned != base && cleaned != "." {
		out = append(out, cleaned)
	}
	return out
}

func specDeltaRequestFields(info *specDeltaInfo, state *State) (specPaths, rerunPaths []string, deltaPatch string) {
	if info != nil {
		specPaths = slices.Clone(info.specPaths)
		if info.triggered {
			rerunPaths = slices.Clone(info.changedPaths)
		}
		return specPaths, rerunPaths, info.delta.Patch
	}
	if state != nil {
		specPaths = EffectiveResolvedSpecPaths(state.ResolvedSpecPath, state.ResolvedSpecPaths)
	}
	return specPaths, nil, ""
}

func deltaFindingInScope(df *protocol.LeadDeltaFinding, deltaDiff snapshot.DiffResult, specDelta *specDeltaInfo) bool {
	if df == nil {
		return false
	}
	if rangesOverlap(df.StartLine, df.EndLine, deltaDiff.RangesForFile(df.File)) {
		return true
	}
	specMode := findingHasSpecSource(df.Lenses) || (specDelta != nil && specDelta.triggered)
	if specMode {
		if specDelta != nil && specClauseIntersectsDelta(df.RuleOrSpecRef, df.Evidence, specDelta.expandedRanges) {
			return true
		}
		if df.IsDownstreamBreakage && !specClauseMentionsSpec(df.RuleOrSpecRef, df.Evidence, specDelta) {
			return true
		}
		return false
	}
	return df.IsDownstreamBreakage
}
