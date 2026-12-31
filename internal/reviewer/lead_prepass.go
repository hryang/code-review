package reviewer

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/replay"
)

const (
	leadBatchMaxEffectiveBytes     = 64 * 1024
	leadBatchMaxDecisionItems      = 15
	leadClusterBatchOverhead       = 256
	leadClusterBudgetBytes         = leadBatchMaxEffectiveBytes - leadClusterBatchOverhead
	leadClusterR0BudgetBytes       = 6 * 1024
	leadClusterR0TagOverhead       = 32
	leadClusterNearLineWindow      = 20
	leadModuleLevelPackage         = "."
	devNullPath                    = "/dev/null"
	tripleDash                     = "---"
	leadCandidateSnapshotVersion   = 2
	leadCandidateSnapshotV1        = 1
	leadSharedEvidenceMaxEffective = leadBatchMaxEffectiveBytes
)

// LeadPrepassOptions configures the pure Go zero-token Lead Reviewer preprocessing
// pipeline. TreeFS is the read-only TreeSHA view and OldTreeFS is the read-only
// base tree view used to validate citations on deleted files.
type LeadPrepassOptions struct {
	TreeFS     fs.FS
	OldTreeFS  fs.FS
	NetDiff    string
	Precedents []memory.Precedent
	LensTiers  map[string]string
	DesignDocs []string
	// Round 1 prompt prefix inputs. Supplying them lets batch packing reserve
	// the exact prompt prefix budget so full evidence stays within 64 KiB eff.
	BaseRef            string
	TreeSHA            string
	SnapshotPatchPath  string
	ResolvedSpecPath   string
	SpecPaths          []string
	ModifiedDesignDocs []string
	ExcludedPaths      []string
	CanonicalDocs      memory.CanonicalDocs
	LensRuns           []protocol.LensRunSummary
	StaticDiagnostics  string
}

// LeadPrepassFunnel summarizes candidate normalization and validation drops.
type LeadPrepassFunnel struct {
	RawCandidates        int `json:"raw_candidates"`
	ValidCandidates      int `json:"valid_candidates"`
	Clusters             int `json:"clusters"`
	DroppedEmptyEvidence int `json:"dropped_empty_evidence,omitempty"`
	CitationUnverified   int `json:"citation_unverified,omitempty"`
	AdvisoryDropped      int `json:"advisory_dropped,omitempty"`
}

// LeadCandidateBatch is one <=64 KiB effective Lead Reviewer Round 1 batch.
// ClusterIDs is the source of truth for the hard never-split-cluster invariant.
type LeadCandidateBatch struct {
	BatchID         string   `json:"batch_id"`
	PrimaryPackages []string `json:"primary_packages"`
	ClusterIDs      []string `json:"cluster_ids"`
	EffectiveBytes  int      `json:"effective_bytes"`
	DecisionItems   int      `json:"decision_items,omitempty"`
}

// LeadPrepassResult is both the orchestrator's preprocessing artifact and the
// zero-token offline replay result over captured raw Lens reports.
type LeadPrepassResult struct {
	Round         int                  `json:"round,omitempty"`
	RawCandidates []RawCandidate       `json:"raw_candidates"`
	Candidates    []RawCandidate       `json:"candidates"`
	Clusters      []CandidateCluster   `json:"clusters"`
	Batches       []LeadCandidateBatch `json:"batches"`
	Funnel        LeadPrepassFunnel    `json:"funnel"`
}

// LeadSharedR0Slice is one deduplicated R0 source excerpt persisted in the
// top-level shared_r0 table of candidate-clusters.json snapshot_version 2.
type LeadSharedR0Slice struct {
	ID         string `json:"id"`
	Path       string `json:"path"`
	Lines      string `json:"lines"`
	StartLine  int    `json:"start_line"`
	EndLine    int    `json:"end_line"`
	Form       string `json:"form,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	Body       string `json:"body"`
	Effective  int    `json:"effective_bytes,omitempty"`
	AnchorLine int    `json:"-"`
}

// Ref renders the readable foreign key id@path:start-end for this R0 slice.
func (s *LeadSharedR0Slice) Ref() string {
	return sharedEvidenceRef(s.ID, s.Path, s.StartLine, s.EndLine)
}

// LeadCandidateClusterSnapshot is the v2 cluster entry referencing top-level
// shared_r0 slices instead of embedding redundant R0 bodies per cluster.
type LeadCandidateClusterSnapshot struct {
	ClusterID         string             `json:"cluster_id"`
	PrimaryPackage    string             `json:"primary_package"`
	Candidates        []RawCandidate     `json:"candidates"`
	MatchedPrecedents []memory.Precedent `json:"matched_precedents,omitempty"`
	R0Refs            []string           `json:"r0_refs,omitempty"`
	RequiresHeavy     bool               `json:"requires_heavy"`
}

// LeadPrepassSnapshot is the compact candidate-cluster artifact persisted into
// replay/round-<k>/candidate-clusters.json for zero-token offline comparison.
type LeadPrepassSnapshot struct {
	SnapshotVersion int                            `json:"snapshot_version"`
	Round           int                            `json:"round,omitempty"`
	Funnel          LeadPrepassFunnel              `json:"funnel"`
	SharedR0        []LeadSharedR0Slice            `json:"shared_r0"`
	Clusters        []LeadCandidateClusterSnapshot `json:"clusters"`
	Batches         []LeadCandidateBatch           `json:"batches"`
}

// Snapshot returns the compact replay capture view of this prepass result.
func (r *LeadPrepassResult) Snapshot() LeadPrepassSnapshot {
	if r == nil {
		return LeadPrepassSnapshot{SnapshotVersion: leadCandidateSnapshotVersion, SharedR0: []LeadSharedR0Slice{}, Clusters: []LeadCandidateClusterSnapshot{}, Batches: []LeadCandidateBatch{}}
	}
	catalog := newLeadSharedR0Catalog()
	clusterRefs := make([]string, len(r.Clusters))
	for i := range r.Clusters {
		clusterRefs[i] = catalog.addClusterR0(&r.Clusters[i])
	}
	clusters := make([]LeadCandidateClusterSnapshot, 0, len(r.Clusters))
	for i := range r.Clusters {
		c := &r.Clusters[i]
		var refs []string
		if clusterRefs[i] != "" {
			refs = []string{clusterRefs[i]}
		}
		clusters = append(clusters, LeadCandidateClusterSnapshot{
			ClusterID:         c.ClusterID,
			PrimaryPackage:    c.PrimaryPackage,
			Candidates:        c.Candidates,
			MatchedPrecedents: c.MatchedPrecedents,
			R0Refs:            refs,
			RequiresHeavy:     c.RequiresHeavy,
		})
	}
	shared := catalog.entries
	if shared == nil {
		shared = []LeadSharedR0Slice{}
	}
	batches := r.Batches
	if batches == nil {
		batches = []LeadCandidateBatch{}
	}
	return LeadPrepassSnapshot{
		SnapshotVersion: leadCandidateSnapshotVersion,
		Round:           r.Round,
		Funnel:          r.Funnel,
		SharedR0:        shared,
		Clusters:        clusters,
		Batches:         batches,
	}
}

func sharedEvidenceRef(id, filePath string, start, end int) string {
	return fmt.Sprintf("%s@%s:%s", id, filePath, formatSharedLineRange(start, end))
}

func formatSharedLineRange(start, end int) string {
	if start <= 0 {
		start = 1
	}
	if end < start {
		end = start
	}
	return fmt.Sprintf("%d-%d", start, end)
}

func sharedLineSpanText(start, end int) string {
	return formatSharedLineRange(start, end)
}

// RunLeadPrepass normalizes raw Lens reports, validates citations deterministically,
// binds path-scoped Precedents, clusters connected components, and packs batches.
func RunLeadPrepass(reports []LensReport, opts *LeadPrepassOptions) LeadPrepassResult {
	return runLeadPrepassWithFunnel(reports, opts, true)
}

// runLeadPrepassWithFunnel runs the full zero-token preprocessing pipeline.
// Tests use applyFunnel=false to inspect candidate clusters before the
// risk-preserving advisory funnel drops any noise clusters.
func runLeadPrepassWithFunnel(reports []LensReport, opts *LeadPrepassOptions, applyFunnel bool) LeadPrepassResult {
	if opts == nil {
		opts = &LeadPrepassOptions{}
	}
	raw := NormalizeLensReports(reports, opts)
	diffIdx := parseLeadDiffIndex(opts.NetDiff)
	related := buildLeadRelatedRanges(opts.TreeFS, opts.NetDiff)
	oldRelated := buildLeadRelatedRanges(opts.OldTreeFS, opts.NetDiff)
	funnel := LeadPrepassFunnel{RawCandidates: len(raw)}
	valid := make([]RawCandidate, 0, len(raw))
	for i := range raw {
		cand := raw[i]
		if strings.TrimSpace(cand.Evidence) == "" {
			funnel.DroppedEmptyEvidence++
			continue
		}
		validateLeadCandidate(&cand, opts.TreeFS, opts.OldTreeFS, diffIdx, related, oldRelated)
		if cand.CitationUnverified {
			funnel.CitationUnverified++
		}
		valid = append(valid, cand)
	}
	for i := range valid {
		valid[i].MatchedExemptionIDs = matchCandidateExemptionIDs(&valid[i], opts.Precedents)
	}
	clusters := clusterLeadCandidates(valid, opts.TreeFS, opts.NetDiff, opts.Precedents, opts.DesignDocs)
	advisoryDropped := 0
	if applyFunnel {
		clusters, advisoryDropped = applyLeadAdvisoryFunnel(clusters)
	}
	for i := range clusters {
		clusters[i].ClusterID = fmt.Sprintf("cluster-%03d", i+1)
	}
	funnel.AdvisoryDropped = advisoryDropped
	batches := packLeadCandidateBatchesWithPrefix(clusters, leadPrepassPromptPrefixEff(opts, reports))
	funnel.ValidCandidates = len(valid)
	funnel.Clusters = len(clusters)
	return LeadPrepassResult{
		RawCandidates: raw,
		Candidates:    valid,
		Clusters:      clusters,
		Batches:       batches,
		Funnel:        funnel,
	}
}

// ReplayLeadPrepass recomputes clusters purely in memory from one captured
// replay round without invoking any Runner or model (zero-token verification).
func ReplayLeadPrepass(round *replay.RoundBundle, opts *LeadPrepassOptions) (LeadPrepassResult, error) {
	if round == nil {
		return LeadPrepassResult{}, errors.New("replay round bundle is required")
	}
	reports := make([]LensReport, 0, len(round.LensReports))
	for i := range round.LensReports {
		lr := &round.LensReports[i]
		reports = append(reports, LensReport{
			LensID:          lr.LensID,
			Source:          protocol.LensResolvedSource(lr.Source),
			Report:          lr.Report,
			UnverifiedRetry: lr.UnverifiedRetry,
			ZeroTool:        lr.ZeroTool,
			LensTier:        lr.LensTier,
			AbsorbedLenses:  slices.Clone(lr.AbsorbedLenses),
			SecuritySignals: slices.Clone(lr.SecuritySignals),
		})
	}
	result := RunLeadPrepass(reports, opts)
	result.Round = round.Round
	return result, nil
}

// ReplayLeadPrepassRound loads one round from a captured replay Bundle and
// recomputes candidate normalization, validation, and clustering offline.
func ReplayLeadPrepassRound(bundle *replay.Bundle, round int, opts *LeadPrepassOptions) (LeadPrepassResult, error) {
	if bundle == nil {
		return LeadPrepassResult{}, errors.New("replay bundle is required")
	}
	for i := range bundle.Rounds {
		if bundle.Rounds[i].Round == round {
			return ReplayLeadPrepass(&bundle.Rounds[i], opts)
		}
	}
	return LeadPrepassResult{}, fmt.Errorf("replay round %d not found", round)
}

var (
	hunkHeaderRE           = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)
	advisoryStemNonAlnumRE = regexp.MustCompile(`[^a-z0-9]+`)
)

const leadAdvisoryFunnelLimit = 2 * AdvisorySessionCap

func matchCandidateExemptionIDs(cand *RawCandidate, precedents []memory.Precedent) []string {
	if cand == nil || strings.TrimSpace(cand.File) == "" || len(precedents) == 0 {
		return nil
	}
	ids := make([]string, 0)
	for i := range precedents {
		p := &precedents[i]
		if p.Kind != protocol.PrecedentKindExemption {
			continue
		}
		windowStart, windowEnd, hasWindow, matched := exemptionWindowForFile(p, cand.File)
		if !matched {
			continue
		}
		if hasWindow {
			ok, start, end := normalizedCandidateRange(cand)
			if !ok || start > windowEnd || end < windowStart {
				continue
			}
		}
		if id := strings.TrimSpace(p.ID); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func exemptionWindowForFile(p *memory.Precedent, file string) (start, end int, hasWindow, matched bool) {
	if p == nil {
		return 0, 0, false, false
	}
	ws, we, window, ok := memory.MatchPrecedentLineWindow(p, file)
	if !ok {
		return 0, 0, false, false
	}
	if window {
		return ws, we, true, true
	}
	var (
		found    bool
		anchorLo int
		anchorHi int
	)
	normFile := normalizeRepoPath(file)
	for _, anchor := range findPathAnchors(p.Body) {
		if normalizeRepoPath(anchor.Path) != normFile {
			continue
		}
		if !found {
			found = true
			anchorLo, anchorHi = anchor.StartLine, anchor.EndLine
			continue
		}
		anchorLo = min(anchorLo, anchor.StartLine)
		anchorHi = max(anchorHi, anchor.EndLine)
	}
	if found {
		return anchorLo, anchorHi, true, true
	}
	if !precedentHasGlobScope(p.Scope) {
		if ls, le, ok := memory.LineAnchorFromBody(p.Body); ok {
			return ls, le, true, true
		}
	}
	return 0, 0, false, true
}

func precedentHasGlobScope(scopes []string) bool {
	for _, pat := range scopes {
		if strings.ContainsAny(pat, "*?[") {
			return true
		}
	}
	return false
}

func applyLeadAdvisoryFunnel(clusters []CandidateCluster) (kept []CandidateCluster, dropped int) {
	if len(clusters) == 0 {
		return clusters, 0
	}
	protected := make([]CandidateCluster, 0, len(clusters))
	unprotected := make([]CandidateCluster, 0, len(clusters))
	for i := range clusters {
		if clusterIsRiskProtected(&clusters[i]) {
			protected = append(protected, clusters[i])
			continue
		}
		unprotected = append(unprotected, clusters[i])
	}
	if len(unprotected) == 0 {
		return clusters, 0
	}
	bestIndex := make(map[string]int, len(unprotected))
	deduped := make([]CandidateCluster, 0, len(unprotected))
	for i := range unprotected {
		cluster := unprotected[i]
		key := advisoryClusterDedupKey(&cluster)
		if key == "" {
			deduped = append(deduped, cluster)
			continue
		}
		idx, exists := bestIndex[key]
		if !exists {
			bestIndex[key] = len(deduped)
			deduped = append(deduped, cluster)
			continue
		}
		if advisoryClusterCompleteness(&cluster) > advisoryClusterCompleteness(&deduped[idx]) {
			deduped[idx] = cluster
		}
		dropped++
	}
	if len(deduped) > leadAdvisoryFunnelLimit {
		sort.SliceStable(deduped, func(i, j int) bool {
			si, sj := advisoryClusterCompleteness(&deduped[i]), advisoryClusterCompleteness(&deduped[j])
			if si != sj {
				return si > sj
			}
			if cmp := compareClusterFirstCandidate(&deduped[i], &deduped[j]); cmp != 0 {
				return cmp < 0
			}
			return deduped[i].ClusterID < deduped[j].ClusterID
		})
		dropped += len(deduped) - leadAdvisoryFunnelLimit
		deduped = deduped[:leadAdvisoryFunnelLimit]
	}
	out := make([]CandidateCluster, 0, len(protected)+len(deduped))
	out = append(out, protected...)
	out = append(out, deduped...)
	sortLeadClusters(out)
	return out, dropped
}

func clusterIsRiskProtected(cluster *CandidateCluster) bool {
	if cluster == nil || len(cluster.Candidates) == 0 {
		return true
	}
	lenses := make(map[string]bool)
	for i := range cluster.Candidates {
		cand := &cluster.Candidates[i]
		if !isAdvisorySeverity(cand.SeverityHint) {
			return true
		}
		lensID := strings.ToLower(strings.TrimSpace(cand.LensID))
		if lensID != lensIDSimplification && lensID != lensIDStandards {
			return true
		}
		lenses[lensID] = true
	}
	return len(lenses) != 1
}

func advisoryClusterDedupKey(cluster *CandidateCluster) string {
	if cluster == nil || len(cluster.Candidates) == 0 {
		return ""
	}
	cand := &cluster.Candidates[0]
	rule := normalizeAdvisoryStem(cand.RuleOrSpecRef)
	title := normalizeAdvisoryStem(cand.Claim)
	if rule == "" && title == "" {
		return ""
	}
	return rule + "\x00" + title
}

func normalizeAdvisoryStem(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return ""
	}
	return strings.Trim(advisoryStemNonAlnumRE.ReplaceAllString(lower, "-"), "-")
}

func advisoryClusterCompleteness(cluster *CandidateCluster) int {
	if cluster == nil {
		return 0
	}
	best := 0
	for i := range cluster.Candidates {
		if score := advisoryCandidateCompleteness(&cluster.Candidates[i]); score > best {
			best = score
		}
	}
	return best + len(cluster.Candidates)
}

func advisoryCandidateCompleteness(cand *RawCandidate) int {
	if cand == nil {
		return 0
	}
	score := 0
	if strings.TrimSpace(cand.RuleOrSpecRef) != "" {
		score += 100
	}
	evidence := strings.TrimSpace(cand.Evidence)
	score += min(diffpack.EffectivePromptBytes(evidence), 2000)
	if advisoryEvidencePathLineRE.MatchString(evidence) {
		score += 500
	}
	if strings.ContainsAny(evidence, "`\"") {
		score += 50
	}
	score += min(len(strings.Fields(cand.Claim))*10, 200)
	return score
}

type candidateLineRange struct {
	start int
	end   int
}

type diffHunkFile struct {
	path       string
	oldPath    string
	status     string
	newRanges  []candidateLineRange
	oldRanges  []candidateLineRange
	hunks      []diffHunkSpan
	oldToNew   map[int]int
	oldMaxLine int
	oldCursor  int
	newCursor  int
	inHunk     bool
}

type diffHunkSpan struct {
	oldStart int
	oldCount int
	newStart int
	newCount int
}

type leadDiffIndex struct {
	files   map[string]*diffHunkFile
	aliases map[string]string
}

func parseLeadDiffIndex(netDiff string) leadDiffIndex {
	idx := leadDiffIndex{files: make(map[string]*diffHunkFile), aliases: make(map[string]string)}
	if strings.TrimSpace(netDiff) == "" {
		return idx
	}
	var cur *diffHunkFile
	var oldPath, newPath string
	flush := func() {
		if cur == nil {
			return
		}
		cur.path = pickDiffPath(cur, newPath, oldPath)
		if cur.path != "" {
			cur.oldPath = oldPath
			buildDiffFileStatus(cur, newPath, oldPath)
			idx.files[cur.path] = cur
			if oldPath != "" && oldPath != cur.path {
				idx.aliases[oldPath] = cur.path
			}
		}
		cur = nil
	}
	for line := range strings.SplitSeq(netDiff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			flush()
			oldPath, newPath = diffpack.ParseGitDiffPaths(line)
			cur = &diffHunkFile{}
		case cur == nil:
			continue
		case !cur.inHunk && strings.HasPrefix(line, "--- "):
			oldPath = parseDiffMarkerPathSide(line[len("--- "):], oldPath, "a/")
		case !cur.inHunk && strings.HasPrefix(line, "+++ "):
			newPath = parseDiffMarkerPathSide(line[len("+++ "):], newPath, "b/")
		case hunkHeaderRE.MatchString(line):
			applyHunkHeader(cur, line)
		case cur.inHunk:
			advanceHunkOldLine(cur, line)
		}
	}
	flush()
	return idx
}

func pickDiffPath(cur *diffHunkFile, newPath, oldPath string) string {
	if newPath != "" && newPath != devNullPath {
		return normalizeRepoPath(newPath)
	}
	if oldPath != "" && oldPath != devNullPath {
		return normalizeRepoPath(oldPath)
	}
	return cur.path
}

func buildDiffFileStatus(cur *diffHunkFile, newPath, oldPath string) {
	switch {
	case newPath == "" || newPath == devNullPath:
		cur.status = "D"
	case oldPath == "" || oldPath == devNullPath:
		cur.status = "A"
	case oldPath != newPath:
		cur.status = "R"
	default:
		cur.status = "M"
	}
}

func parseDiffMarkerPath(raw, fallback string) string {
	return parseDiffMarkerPathSide(raw, fallback, "")
}

func parseDiffMarkerPathSide(raw, fallback, prefix string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fallback
	}
	token := decodeDiffMarkerToken(trimmed)
	if token == "" {
		return fallback
	}
	if token == devNullPath {
		return ""
	}
	if prefix != "" {
		token = strings.TrimPrefix(token, prefix)
	} else {
		switch {
		case strings.HasPrefix(token, "a/"):
			token = strings.TrimPrefix(token, "a/")
		case strings.HasPrefix(token, "b/"):
			token = strings.TrimPrefix(token, "b/")
		}
	}
	if token == devNullPath {
		return ""
	}
	return normalizeRepoPath(token)
}

func decodeDiffMarkerToken(trimmed string) string {
	if strings.HasPrefix(trimmed, `"`) {
		for i := 1; i < len(trimmed); i++ {
			if trimmed[i] == '\\' && i+1 < len(trimmed) {
				i++
				continue
			}
			if trimmed[i] == '"' {
				raw := trimmed[:i+1]
				if unquoted, err := strconv.Unquote(raw); err == nil {
					return unquoted
				}
				return raw[1 : len(raw)-1]
			}
		}
		return strings.Trim(trimmed, `"`)
	}
	if tab := strings.IndexByte(trimmed, '\t'); tab >= 0 {
		trimmed = trimmed[:tab]
	}
	return strings.TrimSpace(trimmed)
}

func applyHunkHeader(cur *diffHunkFile, line string) {
	m := hunkHeaderRE.FindStringSubmatch(line)
	if m == nil {
		return
	}
	oldStart, oldCount := parseHunkSpan(m[1], m[2])
	newStart, newCount := parseHunkSpan(m[3], m[4])
	cur.hunks = append(cur.hunks, diffHunkSpan{
		oldStart: oldStart,
		oldCount: oldCount,
		newStart: newStart,
		newCount: newCount,
	})
	if oldCount > 0 {
		cur.oldRanges = append(cur.oldRanges, candidateLineRange{start: oldStart, end: oldStart + oldCount - 1})
	}
	if newCount > 0 {
		cur.newRanges = append(cur.newRanges, candidateLineRange{start: newStart, end: newStart + newCount - 1})
	}
	cur.oldCursor = oldStart
	cur.newCursor = newStart
	cur.inHunk = true
}

func parseHunkSpan(startRaw, countRaw string) (start, count int) {
	_, _ = fmt.Sscanf(startRaw, "%d", &start)
	count = 1
	if countRaw != "" {
		_, _ = fmt.Sscanf(countRaw, "%d", &count)
	}
	return start, count
}

func advanceHunkOldLine(cur *diffHunkFile, line string) {
	switch {
	case strings.HasPrefix(line, "+"):
		cur.newCursor++
	case strings.HasPrefix(line, "-"):
		cur.markHunkOldLine(cur.oldCursor, cur.newCursor)
		cur.oldCursor++
	case strings.HasPrefix(line, " "):
		cur.markHunkOldLine(cur.oldCursor, cur.newCursor)
		cur.oldCursor++
		cur.newCursor++
	}
}

func (f *diffHunkFile) markHunkOldLine(oldLine, newLine int) {
	if oldLine <= 0 {
		return
	}
	if oldLine > f.oldMaxLine {
		f.oldMaxLine = oldLine
	}
	if f.oldToNew == nil {
		f.oldToNew = make(map[int]int)
	}
	if _, exists := f.oldToNew[oldLine]; !exists {
		f.oldToNew[oldLine] = max(1, newLine)
	}
}

func (f *diffHunkFile) mapOldToNewRange(start, end int) (newStart, newEnd int) {
	if start <= 0 && end <= 0 {
		return start, end
	}
	if start <= 0 {
		start = end
	}
	if end < start {
		end = start
	}
	newStart = f.mapOldLineToNew(start)
	newEnd = f.mapOldLineToNew(end)
	if newStart > newEnd {
		newStart, newEnd = newEnd, newStart
	}
	return newStart, newEnd
}

func (f *diffHunkFile) mapOldLineToNew(line int) int {
	if line <= 0 {
		return line
	}
	if mapped, ok := f.oldToNew[line]; ok {
		return mapped
	}
	delta := 0
	for _, hunk := range f.hunks {
		if hunk.oldCount <= 0 {
			if line > hunk.oldStart {
				delta += hunk.newCount
			}
			continue
		}
		if line < hunk.oldStart {
			break
		}
		if line < hunk.oldStart+hunk.oldCount {
			offset := line - hunk.oldStart
			if hunk.newCount <= 0 {
				return max(1, hunk.newStart)
			}
			if offset >= hunk.newCount {
				offset = hunk.newCount - 1
			}
			return max(1, hunk.newStart+offset)
		}
		delta += hunk.newCount - hunk.oldCount
	}
	return max(1, line+delta)
}

func (idx *leadDiffIndex) lookup(file string) (*diffHunkFile, bool) {
	norm := normalizeRepoPath(file)
	if norm == "" {
		return nil, false
	}
	if f, ok := idx.files[norm]; ok {
		return f, true
	}
	if target, ok := idx.aliases[norm]; ok {
		if f, found := idx.files[target]; found {
			return f, true
		}
	}
	return nil, false
}

func buildLeadRelatedRanges(src fs.FS, netDiff string) map[string][]candidateLineRange {
	out := make(map[string][]candidateLineRange)
	if src == nil || strings.TrimSpace(netDiff) == "" {
		return out
	}
	for _, edge := range ctxpack.WaveCallEdges(src, netDiff) {
		for i := range edge.Sites {
			site := &edge.Sites[i]
			filePath := normalizeRepoPath(site.Path)
			if filePath == "" || site.StartLine <= 0 {
				continue
			}
			end := max(site.EndLine, site.StartLine)
			out[filePath] = append(out[filePath], candidateLineRange{start: site.StartLine, end: end})
		}
	}
	symbols := ctxpack.ChangedSymbolIndex(src, netDiff)
	for i := range symbols {
		sym := &symbols[i]
		filePath := normalizeRepoPath(sym.Path)
		if filePath == "" || sym.Line <= 0 {
			continue
		}
		if ref, ok := ctxpack.LookupSymbol(src, filePath, sym.Line); ok {
			out[filePath] = append(out[filePath], candidateLineRange{start: ref.StartLine, end: ref.EndLine})
			continue
		}
		out[filePath] = append(out[filePath], candidateLineRange{start: sym.Line, end: sym.Line})
	}
	return out
}

func validateLeadCandidate(
	cand *RawCandidate,
	src fs.FS,
	oldSrc fs.FS,
	diffIdx leadDiffIndex,
	related map[string][]candidateLineRange,
	oldRelated map[string][]candidateLineRange,
) {
	if cand == nil || cand.File == "" {
		return
	}
	originalPath := normalizeRepoPath(cand.File)
	if originalPath == "" {
		return
	}
	info, inDiff := diffIdx.lookup(originalPath)
	currentPath, oldLookupPath := candidateLookupPaths(originalPath, info, inDiff)
	currentLines, oldLines, currentOK, oldOK := resolveCandidateTreeLines(
		src, oldSrc, info, inDiff, currentPath, oldLookupPath,
	)
	useOld := shouldUseOldTreeForCitation(inDiff, info, originalPath, currentPath, currentOK, oldOK)
	if reconcileRenameCandidateLines(cand, info, inDiff, originalPath, currentPath, currentOK) {
		useOld = false
	}
	if !currentOK && !oldOK && !inDiff {
		cand.File = originalPath
		cand.CitationUnverified = true
		return
	}
	lineCount := len(currentLines)
	if useOld {
		lineCount = len(oldLines)
	}
	cand.File = currentPath
	clampCandidateLines(cand, lineCount, currentOK || oldOK)
	relatedForTree := related
	if useOld {
		relatedForTree = oldRelated
	}
	if !candidateInHunkOrRelated(cand, originalPath, currentPath, inDiff, info, useOld, relatedForTree) {
		cand.CitationUnverified = true
	}
	if cand.Symbol == "" && cand.StartLine > 0 {
		cand.Symbol = lookupCandidateSymbol(src, oldSrc, currentPath, oldLookupPath, cand.StartLine, currentOK, oldOK, useOld)
	}
}

func candidateLookupPaths(originalPath string, info *diffHunkFile, inDiff bool) (currentPath, oldLookupPath string) {
	currentPath = originalPath
	oldLookupPath = originalPath
	if !inDiff || info == nil {
		return currentPath, oldLookupPath
	}
	if info.path != "" {
		currentPath = info.path
	}
	if info.oldPath != "" {
		oldLookupPath = info.oldPath
	}
	return currentPath, oldLookupPath
}

func resolveCandidateTreeLines(
	src, oldSrc fs.FS,
	info *diffHunkFile,
	inDiff bool,
	currentPath, oldLookupPath string,
) (currentLines, oldLines []string, currentOK, oldOK bool) {
	currentLines, currentOK = readSnapshotFileLines(src, currentPath)
	oldLines, oldOK = readSnapshotFileLines(oldSrc, oldLookupPath)
	if !oldOK && inDiff && info != nil && info.status == "D" && info.oldMaxLine > 0 {
		oldOK = true
		oldLines = make([]string, info.oldMaxLine)
	}
	return currentLines, oldLines, currentOK, oldOK
}

func reconcileRenameCandidateLines(
	cand *RawCandidate,
	info *diffHunkFile,
	inDiff bool,
	originalPath, currentPath string,
	currentOK bool,
) bool {
	if !inDiff || info == nil || info.status != "R" || originalPath == currentPath || !currentOK {
		return false
	}
	cand.StartLine, cand.EndLine = info.mapOldToNewRange(cand.StartLine, cand.EndLine)
	return true
}

func shouldUseOldTreeForCitation(
	inDiff bool,
	info *diffHunkFile,
	originalPath, currentPath string,
	currentOK, oldOK bool,
) bool {
	if !inDiff || info == nil {
		return !currentOK && oldOK
	}
	if info.status == "D" || !currentOK {
		return true
	}
	if info.status == "R" && originalPath != currentPath && oldOK {
		return true
	}
	return false
}

func clampCandidateLines(cand *RawCandidate, lineCount int, exists bool) {
	if cand.StartLine <= 0 && cand.EndLine > 0 {
		cand.StartLine = cand.EndLine
	}
	if cand.EndLine <= 0 && cand.StartLine > 0 {
		cand.EndLine = cand.StartLine
	}
	if cand.EndLine < cand.StartLine && cand.StartLine > 0 {
		cand.EndLine = cand.StartLine
	}
	if !exists {
		if cand.StartLine > 0 || cand.EndLine > 0 {
			cand.CitationUnverified = true
		}
		return
	}
	if lineCount <= 0 {
		if cand.StartLine > 0 || cand.EndLine > 0 {
			cand.CitationUnverified = true
		}
		return
	}
	if cand.StartLine <= 0 && cand.EndLine <= 0 {
		return
	}
	if cand.StartLine < 1 || cand.EndLine > lineCount {
		cand.CitationUnverified = true
		start := min(max(1, cand.StartLine), lineCount)
		end := min(max(start, cand.EndLine), lineCount)
		cand.StartLine = start
		cand.EndLine = end
	}
}

func candidateInHunkOrRelated(
	cand *RawCandidate,
	originalPath, currentPath string,
	inDiff bool,
	info *diffHunkFile,
	useOld bool,
	related map[string][]candidateLineRange,
) bool {
	if cand.StartLine <= 0 && cand.EndLine <= 0 {
		if inDiff || len(related[currentPath]) > 0 || len(related[originalPath]) > 0 {
			return true
		}
		return false
	}
	if inDiff && info != nil {
		ranges := info.newRanges
		if useOld {
			ranges = info.oldRanges
		}
		if candidateRangesIntersect(ranges, cand.StartLine, cand.EndLine) {
			return true
		}
	}
	for _, lookupPath := range []string{currentPath, originalPath} {
		if candidateRangesIntersect(related[lookupPath], cand.StartLine, cand.EndLine) {
			return true
		}
	}
	return false
}

func candidateRangesIntersect(ranges []candidateLineRange, start, end int) bool {
	if len(ranges) == 0 || start <= 0 {
		return false
	}
	if end < start {
		end = start
	}
	for _, r := range ranges {
		if start <= r.end && end >= r.start {
			return true
		}
	}
	return false
}

func lookupCandidateSymbol(
	src fs.FS,
	oldSrc fs.FS,
	currentPath, oldPath string,
	line int,
	currentOK, oldOK, useOld bool,
) string {
	if useOld && oldOK {
		if ref, ok := ctxpack.LookupSymbol(oldSrc, oldPath, line); ok {
			return ref.Symbol
		}
	}
	if currentOK {
		if ref, ok := ctxpack.LookupSymbol(src, currentPath, line); ok {
			return ref.Symbol
		}
	}
	if oldOK {
		if ref, ok := ctxpack.LookupSymbol(oldSrc, oldPath, line); ok {
			return ref.Symbol
		}
	}
	return ""
}

func readSnapshotFileLines(src fs.FS, relPath string) ([]string, bool) {
	if src == nil || relPath == "" {
		return nil, false
	}
	data, err := fs.ReadFile(src, relPath)
	if err != nil {
		return nil, false
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if text == "" {
		return []string{}, true
	}
	lines := strings.Split(text, "\n")
	if strings.HasSuffix(text, "\n") {
		lines = lines[:len(lines)-1]
	}
	return lines, true
}

type leadUnionFind struct {
	parent []int
}

func newLeadUnionFind(n int) *leadUnionFind {
	parent := make([]int, n)
	for i := range parent {
		parent[i] = i
	}
	return &leadUnionFind{parent: parent}
}

func (u *leadUnionFind) find(x int) int {
	for u.parent[x] != x {
		u.parent[x] = u.parent[u.parent[x]]
		x = u.parent[x]
	}
	return x
}

func (u *leadUnionFind) union(a, b int) {
	ra, rb := u.find(a), u.find(b)
	if ra == rb {
		return
	}
	if ra < rb {
		u.parent[rb] = ra
	} else {
		u.parent[ra] = rb
	}
}

func clusterLeadCandidates(
	cands []RawCandidate,
	src fs.FS,
	netDiff string,
	precedents []memory.Precedent,
	designDocs []string,
) []CandidateCluster {
	if len(cands) == 0 {
		return []CandidateCluster{}
	}
	uf := newLeadUnionFind(len(cands))
	unionSameFileCandidates(cands, uf)
	unionCallEdgeCandidates(cands, src, netDiff, uf)
	components := collectLeadComponents(cands, uf)
	designSet := normalizePathSet(designDocs)
	r0Extractor := ctxpack.NewR0Extractor(src, netDiff)
	clusters := make([]CandidateCluster, 0, len(components))
	for i := range components {
		cluster := buildLeadCluster(cands, components[i], precedents, designSet)
		populateClusterR0(&cluster, r0Extractor)
		clusters = append(clusters, cluster)
	}
	sortLeadClusters(clusters)
	for i := range clusters {
		clusters[i].ClusterID = fmt.Sprintf("cluster-%03d", i+1)
	}
	return clusters
}

func unionSameFileCandidates(cands []RawCandidate, uf *leadUnionFind) {
	groups := make(map[string][]int)
	for i := range cands {
		if cands[i].File == "" {
			continue
		}
		groups[cands[i].File] = append(groups[cands[i].File], i)
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		indices := groups[key]
		for a := range indices {
			for b := range indices {
				if b <= a {
					continue
				}
				ia, ib := indices[a], indices[b]
				sameExemptions := slices.Equal(cands[ia].MatchedExemptionIDs, cands[ib].MatchedExemptionIDs)
				if candidatesNearLineWindow(&cands[ia], &cands[ib], leadClusterNearLineWindow) ||
					(sameExemptions && candidatesShareSymbolScope(&cands[ia], &cands[ib])) {
					uf.union(ia, ib)
				}
			}
		}
	}
}

func candidatesNearLineWindow(a, b *RawCandidate, window int) bool {
	if a == nil || b == nil || a.File == "" || a.File != b.File {
		return false
	}
	okA, startA, endA := normalizedCandidateRange(a)
	okB, startB, endB := normalizedCandidateRange(b)
	if !okA && !okB {
		return true
	}
	if !okA || !okB {
		return false
	}
	return startA <= endB+window && startB <= endA+window
}

func normalizedCandidateRange(c *RawCandidate) (ok bool, start, end int) {
	if c == nil || (c.StartLine <= 0 && c.EndLine <= 0) {
		return false, 0, 0
	}
	start, end = c.StartLine, c.EndLine
	if start <= 0 {
		start = end
	}
	if end < start {
		end = start
	}
	return true, start, end
}

func candidatesShareSymbolScope(a, b *RawCandidate) bool {
	if a == nil || b == nil || a.File == "" || a.File != b.File {
		return false
	}
	symA := strings.TrimSpace(a.Symbol)
	symB := strings.TrimSpace(b.Symbol)
	return symA != "" && symA == symB
}

func unionCallEdgeCandidates(cands []RawCandidate, src fs.FS, netDiff string, uf *leadUnionFind) {
	if src == nil || strings.TrimSpace(netDiff) == "" {
		return
	}
	for _, edge := range ctxpack.WaveCallEdges(src, netDiff) {
		if len(edge.CrossPackageSites()) == 0 {
			continue
		}
		matched := candidateIndicesForCallEdge(cands, &edge)
		for i := 1; i < len(matched); i++ {
			uf.union(matched[0], matched[i])
		}
	}
}

func candidateIndicesForCallEdge(cands []RawCandidate, edge *ctxpack.CallEdge) []int {
	if edge == nil {
		return nil
	}
	matched := make([]int, 0)
	for i := range cands {
		cand := &cands[i]
		if candidateMatchesCallEdgeDef(cand, edge) || candidateMatchesCallEdgeSite(cand, edge) {
			matched = append(matched, i)
		}
	}
	return matched
}

func candidateMatchesCallEdgeDef(cand *RawCandidate, edge *ctxpack.CallEdge) bool {
	if cand == nil || edge == nil || cand.File == "" {
		return false
	}
	if normalizeRepoPath(cand.File) != normalizeRepoPath(edge.DefPath) {
		return false
	}
	sym := strings.TrimSpace(cand.Symbol)
	return sym != "" && (sym == edge.Symbol || sym == edge.SearchName)
}

func candidateMatchesCallEdgeSite(cand *RawCandidate, edge *ctxpack.CallEdge) bool {
	if cand == nil || edge == nil || cand.File == "" {
		return false
	}
	for i := range edge.Sites {
		site := &edge.Sites[i]
		if !site.CrossPackage || normalizeRepoPath(cand.File) != normalizeRepoPath(site.Path) {
			continue
		}
		if site.StartLine <= 0 {
			return true
		}
		end := max(site.EndLine, site.StartLine)
		ok, start, candEnd := normalizedCandidateRange(cand)
		if ok && start <= end && candEnd >= site.StartLine {
			return true
		}
	}
	return false
}

func collectLeadComponents(cands []RawCandidate, uf *leadUnionFind) [][]int {
	rootIndex := make(map[int]int)
	components := make([][]int, 0)
	for i := range cands {
		root := uf.find(i)
		idx, ok := rootIndex[root]
		if !ok {
			idx = len(components)
			rootIndex[root] = idx
			components = append(components, []int{})
		}
		components[idx] = append(components[idx], i)
	}
	return components
}

func buildLeadCluster(
	cands []RawCandidate,
	indices []int,
	precedents []memory.Precedent,
	designSet map[string]bool,
) CandidateCluster {
	cluster := CandidateCluster{Candidates: make([]RawCandidate, 0, len(indices))}
	files := make([]string, 0)
	fileSeen := make(map[string]bool)
	for _, idx := range indices {
		cand := cands[idx]
		cluster.Candidates = append(cluster.Candidates, cand)
		if cand.File != "" && !fileSeen[cand.File] {
			fileSeen[cand.File] = true
			files = append(files, cand.File)
		}
	}
	sort.Strings(files)
	cluster.PrimaryPackage = primaryClusterPackage(cluster.Candidates)
	cluster.MatchedPrecedents = matchClusterPrecedents(precedents, files, cluster.Candidates)
	cluster.RequiresHeavy = clusterRequiresHeavy(cluster.Candidates, designSet, cluster.MatchedPrecedents)
	return cluster
}

func primaryClusterPackage(cands []RawCandidate) string {
	counts := make(map[string]int)
	for i := range cands {
		pkg := candidatePackage(cands[i].File)
		counts[pkg]++
	}
	if len(counts) == 0 {
		return leadModuleLevelPackage
	}
	packages := make([]string, 0, len(counts))
	for pkg := range counts {
		packages = append(packages, pkg)
	}
	sort.Strings(packages)
	best := packages[0]
	for _, pkg := range packages[1:] {
		if counts[pkg] > counts[best] {
			best = pkg
		}
	}
	return best
}

func candidatePackage(file string) string {
	norm := normalizeRepoPath(file)
	if norm == "" {
		return leadModuleLevelPackage
	}
	dir := path.Dir(norm)
	if dir == "" || dir == "." {
		return leadModuleLevelPackage
	}
	return dir
}

func matchClusterPrecedents(precedents []memory.Precedent, files []string, candidates []RawCandidate) []memory.Precedent {
	if len(precedents) == 0 || len(files) == 0 {
		return nil
	}
	active := make([]memory.Precedent, 0, len(precedents))
	for i := range precedents {
		kind := precedents[i].Kind
		if kind == protocol.PrecedentKindRule || kind == protocol.PrecedentKindExemption {
			active = append(active, precedents[i])
		}
	}
	matched := memory.MatchPrecedents(active, files)
	if len(matched) == 0 {
		return nil
	}
	exemptionsByCandidate := make(map[string]bool)
	for i := range candidates {
		for _, id := range candidates[i].MatchedExemptionIDs {
			exemptionsByCandidate[id] = true
		}
	}
	filtered := matched[:0]
	for i := range matched {
		if matched[i].Kind == protocol.PrecedentKindExemption && !exemptionsByCandidate[matched[i].ID] {
			continue
		}
		filtered = append(filtered, matched[i])
	}
	if len(filtered) == 0 {
		return nil
	}
	slices.SortStableFunc(filtered, func(a, b memory.Precedent) int {
		aExempt := a.Kind == protocol.PrecedentKindExemption
		bExempt := b.Kind == protocol.PrecedentKindExemption
		switch {
		case aExempt && !bExempt:
			return -1
		case !aExempt && bExempt:
			return 1
		default:
			return strings.Compare(a.ID, b.ID)
		}
	})
	return filtered
}

func clusterRequiresHeavy(cands []RawCandidate, designSet map[string]bool, matchedPrecedents []memory.Precedent) bool {
	if clusterHasHeavyCandidate(cands) {
		return true
	}
	if clusterHasPolarityConflict(cands) {
		return true
	}
	if len(matchedPrecedents) > 0 {
		return true
	}
	for i := range cands {
		cand := &cands[i]
		if designSet[normalizeRepoPath(cand.File)] || candidateReferencesAuthority(cand) {
			return true
		}
	}
	return false
}

// populateClusterR0 attaches a bounded local R0 snippet from the read-only
// TreeSHA filesystem to the cluster. The snippet keeps -/+ diff markers and is
// capped at <= 6 KiB effective bytes per cluster.
func populateClusterR0(cluster *CandidateCluster, extractor *ctxpack.R0Extractor) {
	if cluster == nil || extractor == nil {
		return
	}
	budget := leadClusterR0BudgetBytes - leadClusterR0TagOverhead
	for i := range cluster.Candidates {
		cand := &cluster.Candidates[i]
		if normalizeRepoPath(cand.File) == "" {
			continue
		}
		start, end := cand.StartLine, cand.EndLine
		if start <= 0 && end <= 0 {
			start, end = 1, 1
		}
		snippet := extractor.Extract(cand.File, start, end, budget)
		if snippet.Form == ctxpack.R0FormUnavailable || strings.TrimSpace(snippet.Body) == "" {
			continue
		}
		body := snippet.Body
		if diffpack.EffectivePromptBytes(body) > budget || len(body) > budget {
			body, _ = diffpack.CutDualCapLineAndUTF8Safe(body, budget, budget)
		}
		r0Path := normalizeRepoPath(snippet.Path)
		if r0Path == "" {
			r0Path = normalizeRepoPath(cand.File)
		}
		r0Start, r0End := snippet.ScopeStart, snippet.ScopeEnd
		if r0Start <= 0 || r0End <= 0 {
			r0Start, r0End = snippet.AnchorStart, snippet.AnchorEnd
		}
		if r0Start <= 0 {
			r0Start, r0End = start, end
		}
		cluster.CodeSnippetR0 = body
		cluster.R0Path = r0Path
		cluster.R0StartLine = r0Start
		cluster.R0EndLine = r0End
		cluster.R0Form = snippet.Form
		cluster.R0Truncated = snippet.Truncated
		return
	}
}

func sortLeadClusters(clusters []CandidateCluster) {
	sort.SliceStable(clusters, func(i, j int) bool {
		a, b := &clusters[i], &clusters[j]
		if a.PrimaryPackage != b.PrimaryPackage {
			return a.PrimaryPackage < b.PrimaryPackage
		}
		return compareClusterFirstCandidate(a, b) < 0
	})
}

func compareClusterFirstCandidate(a, b *CandidateCluster) int {
	if len(a.Candidates) == 0 || len(b.Candidates) == 0 {
		return len(b.Candidates) - len(a.Candidates)
	}
	ca, cb := &a.Candidates[0], &b.Candidates[0]
	for _, pair := range [][2]string{
		{ca.File, cb.File},
		{ca.LensID, cb.LensID},
		{ca.CandidateID, cb.CandidateID},
	} {
		if cmp := strings.Compare(pair[0], pair[1]); cmp != 0 {
			return cmp
		}
	}
	if ca.StartLine != cb.StartLine {
		return ca.StartLine - cb.StartLine
	}
	return 0
}

func leadPrepassPromptPrefixEff(opts *LeadPrepassOptions, reports []LensReport) int {
	if opts == nil {
		return 0
	}
	in := &LeadRound1PromptInput{
		BaseRef:            opts.BaseRef,
		TreeSHA:            opts.TreeSHA,
		NetDiff:            opts.NetDiff,
		SnapshotPatchPath:  opts.SnapshotPatchPath,
		ResolvedSpecPath:   opts.ResolvedSpecPath,
		SpecPaths:          opts.SpecPaths,
		ModifiedDesignDocs: opts.ModifiedDesignDocs,
		ExcludedPaths:      opts.ExcludedPaths,
		CanonicalDocs:      opts.CanonicalDocs,
		Precedents:         opts.Precedents,
		Reports:            reports,
		Clusters:           []CandidateCluster{{}},
		BatchIndex:         1,
		BatchTotal:         1,
		LensRuns:           opts.LensRuns,
		StaticDiagnostics:  opts.StaticDiagnostics,
	}
	zeroToolEff := diffpack.EffectivePromptBytes(leadRound1PromptPrefix(in))
	in.EnableTools = true
	toolEff := diffpack.EffectivePromptBytes(leadRound1PromptPrefix(in))
	if toolEff > zeroToolEff {
		return toolEff
	}
	return zeroToolEff
}

func defaultLeadRound1PromptPrefixEff() int {
	return diffpack.EffectivePromptBytes(leadRound1PromptPrefix(&LeadRound1PromptInput{
		Clusters:   []CandidateCluster{{}},
		BatchIndex: 1,
		BatchTotal: 1,
	}))
}

func packLeadCandidateBatches(clusters []CandidateCluster) []LeadCandidateBatch {
	return packLeadCandidateBatchesWithPrefix(clusters, defaultLeadRound1PromptPrefixEff())
}

func packLeadCandidateBatchesWithPrefix(clusters []CandidateCluster, prefixEff int) []LeadCandidateBatch {
	if len(clusters) == 0 {
		return []LeadCandidateBatch{}
	}
	blockBudget := leadRound1CandidateBlockBudget(prefixEff)
	groups := make([][]CandidateCluster, 0)
	cur := make([]CandidateCluster, 0)
	flush := func() {
		if len(cur) == 0 {
			return
		}
		groups = append(groups, cur)
		cur = make([]CandidateCluster, 0)
	}
	fits := func(candidate []CandidateCluster) bool {
		if len(candidate) == 0 {
			return true
		}
		if blockBudget <= 0 {
			return false
		}
		if len(candidate) > 1 {
			full := renderLeadCandidateClustersFull(candidate, 9999, 9999)
			if diffpack.EffectivePromptBytes(full) > blockBudget {
				return false
			}
		}
		// Conservative batch index/total digits so the final render is <= cap too.
		rendered := renderLeadCandidateClustersWithCap(candidate, 9999, 9999, blockBudget)
		return diffpack.EffectivePromptBytes(rendered) <= blockBudget
	}
	for i := range clusters {
		trial := append(append([]CandidateCluster(nil), cur...), clusters[i])
		if len(cur) > 0 && (len(trial) > leadBatchMaxDecisionItems || !fits(trial)) {
			flush()
			trial = []CandidateCluster{clusters[i]}
		}
		cur = trial
	}
	flush()
	batches := make([]LeadCandidateBatch, 0, len(groups))
	for i := range groups {
		batch := LeadCandidateBatch{DecisionItems: len(groups[i])}
		for j := range groups[i] {
			cluster := &groups[i][j]
			batch.ClusterIDs = append(batch.ClusterIDs, cluster.ClusterID)
			batch.PrimaryPackages = appendUniqueSorted(batch.PrimaryPackages, cluster.PrimaryPackage)
		}
		batch.BatchID = fmt.Sprintf("batch-%03d", i+1)
		budget := max(blockBudget, 1)
		rendered := renderLeadCandidateClustersWithCap(groups[i], i+1, len(groups), budget)
		batch.EffectiveBytes = diffpack.EffectivePromptBytes(rendered)
		batches = append(batches, batch)
	}
	return batches
}

func appendUniqueSorted(items []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return items
	}
	if slices.Contains(items, value) {
		return items
	}
	items = append(items, value)
	sort.Strings(items)
	return items
}
