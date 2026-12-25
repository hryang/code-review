package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/statefs"
)

const (
	// CoverageFileName is the out-of-repo file-level blob cursor ledger filename.
	CoverageFileName = "batch_coverage.json"

	priorDigestMaxBytes     = 4096
	priorDigestP1CapBytes   = 2800
	priorDigestP2MinBytes   = 1024
	priorDigestHeaderBudget = 120
	priorDigestP1ItemMax    = 320
	priorDigestP1RatMax     = 180
	priorDigestP2ItemMax    = 160
	priorArchDigestMaxBytes = 4096
)

// BatchCoverage persists monotonic per-file approved blob cursors and compact
// cross-session ruling/advisory digests under CR_HOME worktree state.
type BatchCoverage struct {
	SchemaVersion       int                          `json:"schema_version"`
	UpdatedAt           string                       `json:"updated_at"`
	LastSessionID       string                       `json:"last_session_id,omitempty"`
	HolisticFinalDone   bool                         `json:"holistic_final_done"`
	DeferArchToHolistic *bool                        `json:"defer_arch_to_holistic,omitempty"`
	Files               map[string]FileCoverageEntry `json:"files"`
	PriorDigestItems    []PriorDigestItem            `json:"prior_digest_items,omitempty"`
	PriorArchItems      []PriorArchItem              `json:"prior_arch_items,omitempty"`
}

// PriorArchItem captures a compact architecture-lens Finding or ruling summary
// rolled forward from package_batch passes into holistic_final.
type PriorArchItem struct {
	SessionID string                 `json:"session_id"`
	FindingID string                 `json:"finding_id"`
	BaseBlob  string                 `json:"base_blob,omitempty"`
	Status    protocol.FindingStatus `json:"status"`
	File      string                 `json:"file"`
	Title     string                 `json:"title"`
	Summary   string                 `json:"summary,omitempty"`
}

// FileCoverageEntry tracks base and last approved blob SHAs for one file path.
// Empty string denotes an absent or deleted file.
type FileCoverageEntry struct {
	BaseBlob         string `json:"base_blob"`
	ApprovedBlob     string `json:"approved_blob"`
	ArchReviewedBlob string `json:"arch_reviewed_blob,omitempty"`
}

// PriorDigestItem stores a compact ruling or open advisory signature used to
// reconstruct <cr_prior_batches_digest> across batch resets and resumed sessions.
type PriorDigestItem struct {
	SessionID string                 `json:"session_id"`
	FindingID string                 `json:"finding_id"`
	BaseBlob  string                 `json:"base_blob,omitempty"`
	Tier      *int                   `json:"tier,omitempty"`
	IsLeaf    bool                   `json:"is_leaf"`
	Status    protocol.FindingStatus `json:"status"`
	File      string                 `json:"file"`
	Title     string                 `json:"title"`
	Rationale string                 `json:"rationale,omitempty"`
}

// PendingFile describes one file whose current blob differs from its approved cursor.
type PendingFile struct {
	Path         string
	BaseBlob     string
	ApprovedBlob string
	CurrentBlob  string
	Lines        int
	Diff         snapshot.DiffResult
}

// ReconciledCoverage captures the result of reconciling working-tree blobs against batch_coverage.json.
type ReconciledCoverage struct {
	Clean                  map[string]FileCoverageEntry
	Pending                []PendingFile
	TotalChangedFiles      int
	PendingLines           int
	HasMatchingPriorRecord bool
	ResetOccurred          bool
}

// EmptyBatchCoverage returns a freshly initialized schema v1 coverage ledger.
func EmptyBatchCoverage(now time.Time) BatchCoverage {
	return BatchCoverage{
		SchemaVersion:    protocol.SchemaVersion,
		UpdatedAt:        now.UTC().Format(time.RFC3339),
		Files:            make(map[string]FileCoverageEntry),
		PriorDigestItems: []PriorDigestItem{},
		PriorArchItems:   []PriorArchItem{},
	}
}

// LoadBatchCoverage reads batch_coverage.json from worktree state. Corrupt JSON or
// mismatched schema_version safely degrades to an empty ledger with a warning.
func LoadBatchCoverage(stateRoot *statefs.RepoRoot, now time.Time) (BatchCoverage, []protocol.Warning) {
	if stateRoot == nil {
		return EmptyBatchCoverage(now), nil
	}
	rel := stateRoot.WorktreeRel(CoverageFileName)
	data, err := stateRoot.ReadFile(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return EmptyBatchCoverage(now), nil
		}
		return EmptyBatchCoverage(now), []protocol.Warning{{
			Code:    protocol.WarningCorruptBatchCoverage,
			Message: fmt.Sprintf("failed to read %s (%v); resetting cursor to base_blob", CoverageFileName, err),
		}}
	}

	var cov BatchCoverage
	if err := json.Unmarshal(data, &cov); err != nil {
		return EmptyBatchCoverage(now), []protocol.Warning{{
			Code:    protocol.WarningCorruptBatchCoverage,
			Message: fmt.Sprintf("invalid JSON in %s (%v); resetting cursor to base_blob (or pass --batch-reset)", CoverageFileName, err),
		}}
	}
	if cov.SchemaVersion != protocol.SchemaVersion {
		return EmptyBatchCoverage(now), []protocol.Warning{{
			Code:    protocol.WarningCorruptBatchCoverage,
			Message: fmt.Sprintf("unsupported schema_version %d in %s; resetting cursor to base_blob", cov.SchemaVersion, CoverageFileName),
		}}
	}
	if cov.Files == nil {
		cov.Files = make(map[string]FileCoverageEntry)
	}
	return cov, nil
}

// SaveBatchCoverage atomically writes batch_coverage.json inside CR_HOME.
func SaveBatchCoverage(stateRoot *statefs.RepoRoot, cov *BatchCoverage, now time.Time) error {
	if stateRoot == nil {
		return errors.New("statefs repo root is required")
	}
	if cov == nil {
		return errors.New("batch coverage is nil")
	}
	cov.SchemaVersion = protocol.SchemaVersion
	cov.UpdatedAt = now.UTC().Format(time.RFC3339)
	if cov.Files == nil {
		cov.Files = make(map[string]FileCoverageEntry)
	}
	data, err := json.MarshalIndent(cov, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", CoverageFileName, err)
	}
	data = append(data, '\n')
	return stateRoot.WriteFileAtomic(stateRoot.WorktreeRel(CoverageFileName), data, 0o600)
}

// ReconcileCoverage compares baseBlobs and curBlobs against cov, handling base drift,
// missing GC-pruned approved_blob objects, reverted files, batched diffs, and holistic_final_done reset.
func ReconcileCoverage(
	ctx context.Context,
	repoRoot string,
	cov *BatchCoverage,
	baseBlobs, curBlobs map[string]string,
) (ReconciledCoverage, []protocol.Warning, error) {
	return ReconcileCoverageWithTreeDiff(ctx, repoRoot, cov, baseBlobs, curBlobs, nil)
}

// ReconcileCoverageWithTreeDiff behaves like ReconcileCoverage, fast-pathing any
// pending file whose approved_blob == base_blob from the precomputed base..cur tree diff
// to avoid O(N) per-file git diff subprocesses.
func ReconcileCoverageWithTreeDiff(
	ctx context.Context,
	repoRoot string,
	cov *BatchCoverage,
	baseBlobs, curBlobs map[string]string,
	baseTreeDiff *snapshot.DiffResult,
) (ReconciledCoverage, []protocol.Warning, error) {
	if cov.Files == nil {
		cov.Files = make(map[string]FileCoverageEntry)
	}
	if err := ctx.Err(); err != nil {
		return ReconciledCoverage{}, nil, err
	}

	paths := collectReconcilePaths(cov.Files, baseBlobs, curBlobs)
	shas := make([]string, 0, len(cov.Files))
	for _, p := range paths {
		if entry, ok := cov.Files[p]; ok && entry.BaseBlob == baseBlobs[p] {
			shas = append(shas, entry.ApprovedBlob)
		}
	}
	existsMap, err := snapshot.CheckBlobsExist(ctx, repoRoot, shas)
	if err != nil {
		return ReconciledCoverage{}, nil, err
	}

	res := ReconciledCoverage{Clean: make(map[string]FileCoverageEntry)}
	var warnings []protocol.Warning
	var missingPaths []string
	var pendingPairs []snapshot.BlobPair
	var pendingMeta []PendingFile

	for _, p := range paths {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ReconciledCoverage{}, nil, ctxErr
		}
		baseBlob, curBlob := baseBlobs[p], curBlobs[p]
		if baseBlob == curBlob {
			if pruneRevertedCursor(cov, p, baseBlob) {
				res.ResetOccurred = true
			}
			continue
		}
		res.TotalChangedFiles++
		approvedBlob, matchedPrior, resetFile, missing := resolveApprovedCursor(cov, p, baseBlob, curBlob, existsMap)
		res.HasMatchingPriorRecord = res.HasMatchingPriorRecord || matchedPrior
		res.ResetOccurred = res.ResetOccurred || resetFile
		if missing {
			missingPaths = append(missingPaths, p)
		}
		if approvedBlob == curBlob {
			res.Clean[p] = cleanCoverageEntry(cov, p, baseBlob, approvedBlob)
			continue
		}
		pendingPairs = append(pendingPairs, snapshot.BlobPair{Path: p, OldBlob: approvedBlob, NewBlob: curBlob})
		pendingMeta = append(pendingMeta, PendingFile{
			Path:         p,
			BaseBlob:     baseBlob,
			ApprovedBlob: approvedBlob,
			CurrentBlob:  curBlob,
		})
	}

	if err := populatePendingDiffs(ctx, repoRoot, pendingPairs, pendingMeta, baseTreeDiff, &res); err != nil {
		return ReconciledCoverage{}, nil, err
	}
	pruneAllStaleBaseDigestItems(cov, baseBlobs)

	warnings = finalizeReconcileFlags(cov, &res, missingPaths)
	return res, warnings, nil
}

func cleanCoverageEntry(cov *BatchCoverage, relPath, baseBlob, approvedBlob string) FileCoverageEntry {
	entry := FileCoverageEntry{BaseBlob: baseBlob, ApprovedBlob: approvedBlob}
	if prev, ok := cov.Files[relPath]; ok && prev.BaseBlob == baseBlob && prev.ArchReviewedBlob == approvedBlob {
		entry.ArchReviewedBlob = prev.ArchReviewedBlob
	}
	return entry
}

func finalizeReconcileFlags(cov *BatchCoverage, res *ReconciledCoverage, missingPaths []string) []protocol.Warning {
	var warnings []protocol.Warning
	if len(missingPaths) > 0 {
		warnings = append(warnings, protocol.Warning{
			Code:    protocol.WarningMissingApprovedBlob,
			Message: fmt.Sprintf("Reset %d file cursor(s) whose approved_blob was pruned by git gc: %s", len(missingPaths), strings.Join(missingPaths, ", ")),
		})
	}
	if !res.HasMatchingPriorRecord || (cov.HolisticFinalDone && (len(res.Pending) > 0 || res.ResetOccurred)) {
		cov.DeferArchToHolistic = nil
	}
	prunePendingNonRulingArchItems(cov, res.Pending)
	if len(res.Pending) > 0 || res.ResetOccurred {
		cov.HolisticFinalDone = false
	}
	return warnings
}

func prunePendingNonRulingArchItems(cov *BatchCoverage, pending []PendingFile) {
	if cov == nil || len(pending) == 0 || len(cov.PriorArchItems) == 0 {
		return
	}
	pendSet := make(map[string]bool, len(pending))
	for i := range pending {
		pendSet[pending[i].Path] = true
	}
	cov.PriorArchItems = slices.DeleteFunc(cov.PriorArchItems, func(it PriorArchItem) bool {
		return pendSet[it.File] && !isArchRulingStatus(it.Status)
	})
}

func populatePendingDiffs(ctx context.Context, repoRoot string, pairs []snapshot.BlobPair, meta []PendingFile, baseTreeDiff *snapshot.DiffResult, res *ReconciledCoverage) error {
	if len(pairs) == 0 {
		return nil
	}
	var baseDiffs map[string]snapshot.DiffResult
	if baseTreeDiff != nil && baseTreeDiff.Patch != "" {
		baseDiffs = splitCombinedDiff(*baseTreeDiff)
	}
	var incPairs []snapshot.BlobPair
	resolved := make(map[string]snapshot.DiffResult, len(meta))
	for i := range meta {
		pf := &meta[i]
		if pf.ApprovedBlob == pf.BaseBlob && baseDiffs != nil {
			if d, ok := baseDiffs[pf.Path]; ok {
				resolved[pf.Path] = d
				continue
			}
		}
		incPairs = append(incPairs, pairs[i])
	}
	if len(incPairs) > 0 {
		combined, err := snapshot.DiffBlobPairs(ctx, repoRoot, incPairs)
		if err != nil {
			return err
		}
		maps.Copy(resolved, splitCombinedDiff(combined))
	}
	for i := range meta {
		pf := meta[i]
		pf.Diff = resolved[pf.Path]
		pf.Lines = pf.Diff.TotalChangedLines()
		res.PendingLines += pf.Lines
		res.Pending = append(res.Pending, pf)
	}
	return nil
}

func collectReconcilePaths(covFiles map[string]FileCoverageEntry, baseBlobs, curBlobs map[string]string) []string {
	var paths []string
	seen := make(map[string]bool, len(baseBlobs)+len(curBlobs)+len(covFiles))
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	for p, b := range baseBlobs {
		if b != curBlobs[p] {
			add(p)
		}
	}
	for p, c := range curBlobs {
		if baseBlobs[p] != c {
			add(p)
		}
	}
	for p := range covFiles {
		add(p)
	}
	slices.Sort(paths)
	return paths
}

func splitCombinedDiff(combined snapshot.DiffResult) map[string]snapshot.DiffResult {
	out := make(map[string]snapshot.DiffResult, len(combined.Files))
	fileByPath := make(map[string]snapshot.ChangedFile, len(combined.Files))
	for i := range combined.Files {
		f := combined.Files[i]
		fileByPath[f.Path] = f
	}
	var curPath string
	var buf strings.Builder
	flush := func() {
		if curPath == "" {
			return
		}
		cf := fileByPath[curPath]
		out[curPath] = snapshot.DiffResult{
			Patch:        buf.String(),
			Files:        []snapshot.ChangedFile{cf},
			TotalAdded:   cf.AddedLines,
			TotalDeleted: cf.DeletedLines,
			Empty:        false,
		}
		buf.Reset()
	}
	trimmed := strings.TrimSuffix(combined.Patch, "\n")
	if trimmed != "" {
		for line := range strings.SplitSeq(trimmed, "\n") {
			if rest, ok := strings.CutPrefix(line, "diff --git a/"); ok {
				flush()
				curPath = parseSymmetricDiffPath(rest, fileByPath)
			}
			if curPath != "" {
				buf.WriteString(line)
				buf.WriteByte('\n')
			}
		}
	}
	flush()
	return out
}

func parseSymmetricDiffPath(rest string, known map[string]snapshot.ChangedFile) string {
	// Combined diffs come from DiffBlobPairs, so headers are always symmetrical: `<p> b/<p>`.
	const sep = " b/"
	if len(rest) > len(sep) && (len(rest)-len(sep))%2 == 0 {
		half := (len(rest) - len(sep)) / 2
		if rest[half:half+len(sep)] == sep && rest[:half] == rest[half+len(sep):] {
			return rest[:half]
		}
	}
	for p := range known {
		if rest == p+sep+p {
			return p
		}
	}
	return ""
}

func resolveApprovedCursor(cov *BatchCoverage, relPath, baseBlob, curBlob string, existsMap map[string]bool) (approvedBlob string, matchedPrior, resetFile, missing bool) {
	entry, existed := cov.Files[relPath]
	if !existed {
		return baseBlob, false, false, false
	}
	if entry.BaseBlob != baseBlob {
		cov.Files[relPath] = FileCoverageEntry{BaseBlob: baseBlob, ApprovedBlob: baseBlob}
		pruneDigestForBaseDrift(cov, relPath, baseBlob)
		return baseBlob, false, true, false
	}
	if !existsMap[strings.TrimSpace(entry.ApprovedBlob)] {
		cov.Files[relPath] = FileCoverageEntry{BaseBlob: baseBlob, ApprovedBlob: baseBlob}
		return baseBlob, false, true, true
	}
	matched := entry.ApprovedBlob == curBlob || entry.ApprovedBlob != baseBlob
	return entry.ApprovedBlob, matched, false, false
}

func pruneRevertedCursor(cov *BatchCoverage, relPath, baseBlob string) bool {
	entry, existed := cov.Files[relPath]
	if !existed {
		return false
	}
	if entry.BaseBlob != baseBlob {
		pruneDigestForBaseDrift(cov, relPath, baseBlob)
	}
	pruneAllDigestsForFile(cov, relPath)
	delete(cov.Files, relPath)
	return true
}

func pruneAllDigestsForFile(cov *BatchCoverage, relPath string) {
	if cov == nil {
		return
	}
	cov.PriorDigestItems = slices.DeleteFunc(cov.PriorDigestItems, func(it PriorDigestItem) bool {
		return it.File == relPath
	})
	cov.PriorArchItems = slices.DeleteFunc(cov.PriorArchItems, func(it PriorArchItem) bool {
		return it.File == relPath
	})
}

func pruneAllStaleBaseDigestItems(cov *BatchCoverage, baseBlobs map[string]string) {
	if cov == nil {
		return
	}
	cov.PriorDigestItems = slices.DeleteFunc(cov.PriorDigestItems, func(it PriorDigestItem) bool {
		return it.BaseBlob != baseBlobs[it.File]
	})
	cov.PriorArchItems = slices.DeleteFunc(cov.PriorArchItems, func(it PriorArchItem) bool {
		return it.BaseBlob != baseBlobs[it.File]
	})
}

func pruneDigestForBaseDrift(cov *BatchCoverage, relPath, newBaseBlob string) {
	if cov == nil {
		return
	}
	cov.PriorDigestItems = slices.DeleteFunc(cov.PriorDigestItems, func(it PriorDigestItem) bool {
		return it.File == relPath && it.BaseBlob != newBaseBlob
	})
	cov.PriorArchItems = slices.DeleteFunc(cov.PriorArchItems, func(it PriorArchItem) bool {
		return it.File == relPath && it.BaseBlob != newBaseBlob
	})
}

func isArchRulingStatus(status protocol.FindingStatus) bool {
	return status == protocol.FindingStatusRebuttalAccepted ||
		status == protocol.FindingStatusOverruled ||
		status == protocol.FindingStatusExempted
}

func pruneSupersededArchItemsForFiles(cov *BatchCoverage, files []string, currentSessionID string) {
	if cov == nil || len(files) == 0 || len(cov.PriorArchItems) == 0 {
		return
	}
	fileSet := make(map[string]bool, len(files))
	for _, f := range files {
		fileSet[f] = true
	}
	cov.PriorArchItems = slices.DeleteFunc(cov.PriorArchItems, func(it PriorArchItem) bool {
		return fileSet[it.File] && it.SessionID != currentSessionID && !isArchRulingStatus(it.Status)
	})
}

// UpsertPriorDigestItem inserts, replaces, or (for FindingStatusFixed) removes a digest
// entry keyed by (SessionID, FindingID).
func UpsertPriorDigestItem(cov *BatchCoverage, item *PriorDigestItem) {
	if cov == nil || item == nil || item.FindingID == "" {
		return
	}
	if item.Status == protocol.FindingStatusFixed {
		kept := cov.PriorDigestItems[:0]
		for i := range cov.PriorDigestItems {
			cur := cov.PriorDigestItems[i]
			if cur.SessionID == item.SessionID && cur.FindingID == item.FindingID {
				continue
			}
			kept = append(kept, cur)
		}
		cov.PriorDigestItems = kept
		return
	}
	copied := *item
	copied.Title = sanitizeDigestText(copied.Title, 120)
	copied.Rationale = sanitizeDigestText(copied.Rationale, priorDigestP1RatMax)
	for i := range cov.PriorDigestItems {
		cur := &cov.PriorDigestItems[i]
		if cur.SessionID == copied.SessionID && cur.FindingID == copied.FindingID {
			*cur = copied
			return
		}
	}
	cov.PriorDigestItems = append(cov.PriorDigestItems, copied)
}

// FormatPriorBatchesDigest renders a deterministic <= 4,096-byte UTF-8-safe digest
// reserving >= 1,024 B for Priority-2 open advisory deduplication so Priority-1
// rulings cannot starve it. Fixed blocking findings are always excluded.
func FormatPriorBatchesDigest(items []PriorDigestItem, currentBatchDirs []string) string {
	if len(items) == 0 {
		return ""
	}
	multiSession := hasMultipleSessions(items)
	curTopDirs := topDirSet(currentBatchDirs)

	var rulings, advisories []PriorDigestItem
	for i := range items {
		it := items[i]
		switch it.Status {
		case protocol.FindingStatusRebuttalAccepted, protocol.FindingStatusOverruled, protocol.FindingStatusExempted:
			rulings = append(rulings, it)
		case protocol.FindingStatusOpen:
			advisories = append(advisories, it)
		case protocol.FindingStatusPartial, protocol.FindingStatusFixed, protocol.FindingStatusEscalated:
		}
	}
	if len(rulings) == 0 && len(advisories) == 0 {
		return ""
	}

	rLines, rOmitted := packPriority1Rulings(rulings, multiSession, priorDigestP1CapBytes)
	p1Bytes := byteLenLines(rLines)
	if rOmitted > 0 {
		p1Bytes += len(fmt.Sprintf("... (%d older rulings omitted)\n", rOmitted))
	}
	p2Budget := max(priorDigestP2MinBytes, priorDigestMaxBytes-priorDigestHeaderBudget-p1Bytes)
	aLines, aOmitted := packPriority2Advisories(advisories, curTopDirs, multiSession, p2Budget)

	var b strings.Builder
	b.WriteString("<cr_prior_batches_digest>\n")
	if len(rLines) > 0 || rOmitted > 0 {
		b.WriteString("rulings (inherit; do not re-block):\n")
		for _, line := range rLines {
			b.WriteString(line)
			b.WriteByte('\n')
		}
		if rOmitted > 0 {
			_, _ = fmt.Fprintf(&b, "... (%d older rulings omitted)\n", rOmitted)
		}
	}
	if len(aLines) > 0 || aOmitted > 0 {
		b.WriteString("open_advisories (deduplicate):\n")
		for _, line := range aLines {
			b.WriteString(line)
			b.WriteByte('\n')
		}
		if aOmitted > 0 {
			_, _ = fmt.Fprintf(&b, "... (%d older advisories omitted)\n", aOmitted)
		}
	}
	b.WriteString("</cr_prior_batches_digest>\n")

	out := b.String()
	if len(out) > priorDigestMaxBytes {
		return truncateDigestAtLineBoundary(out, priorDigestMaxBytes)
	}
	return out
}

func packPriority1Rulings(rulings []PriorDigestItem, multiSession bool, budget int) (lines []string, omittedCount int) {
	if len(rulings) == 0 {
		return nil, 0
	}
	// Eviction order: regular non-leaf oldest -> leaf oldest -> tier==0 oldest.
	type indexed struct {
		line  string
		class int // 0 = regular, 1 = leaf, 2 = tier 0 (protected longest)
	}
	entries := make([]indexed, 0, len(rulings))
	used := 0
	for i := range rulings {
		it := rulings[i]
		cls := 0
		if it.Tier != nil && *it.Tier == 0 {
			cls = 2
		} else if it.IsLeaf {
			cls = 1
		}
		id := formatDigestID(it.SessionID, it.FindingID, multiSession)
		title := sanitizeDigestText(it.Title, 120)
		rationale := sanitizeDigestText(it.Rationale, priorDigestP1RatMax)
		raw := fmt.Sprintf("- [%s] %s (%s) %s | %s", it.Status, id, sanitizeDigestText(it.File, 120), title, rationale)
		line := truncateUTF8Bytes(raw, priorDigestP1ItemMax)
		entries = append(entries, indexed{line: line, class: cls})
		used += len(line) + 1
	}

	omitted := make([]bool, len(entries))
	totalWithNotice := func() int {
		if omittedCount == 0 {
			return used
		}
		return used + len(fmt.Sprintf("... (%d older rulings omitted)\n", omittedCount))
	}

	for cls := 0; cls <= 2 && totalWithNotice() > budget; cls++ {
		for i := 0; i < len(entries) && totalWithNotice() > budget; i++ {
			if entries[i].class == cls && !omitted[i] {
				omitted[i] = true
				used -= len(entries[i].line) + 1
				omittedCount++
			}
		}
	}

	lines = make([]string, 0, len(entries)-omittedCount)
	for i := range entries {
		if !omitted[i] {
			lines = append(lines, entries[i].line)
		}
	}
	return lines, omittedCount
}

func packPriority2Advisories(advisories []PriorDigestItem, curTopDirs map[string]bool, multiSession bool, budget int) (lines []string, omitted int) {
	if len(advisories) == 0 {
		return nil, 0
	}
	type scored struct {
		idx     int
		sameTop bool
		line    string
	}
	list := make([]scored, 0, len(advisories))
	for i := range advisories {
		it := advisories[i]
		id := formatDigestID(it.SessionID, it.FindingID, multiSession)
		raw := fmt.Sprintf("- %s %s %s", id, sanitizeDigestText(it.File, 120), sanitizeDigestText(it.Title, 120))
		list = append(list, scored{
			idx:     i,
			sameTop: curTopDirs[groupPrefixForFile(it.File)],
			line:    truncateUTF8Bytes(raw, priorDigestP2ItemMax),
		})
	}
	// Prefer same top-level directory first, then newest entries.
	slices.SortFunc(list, func(a, b scored) int {
		if a.sameTop != b.sameTop {
			if a.sameTop {
				return -1
			}
			return 1
		}
		return b.idx - a.idx
	})

	reserveOmit := len(fmt.Sprintf("... (%d older advisories omitted)\n", len(advisories)))
	used := 0
	kept := make([]scored, 0, len(list))
	for _, s := range list {
		need := len(s.line) + 1
		if used+need+reserveOmit > budget {
			omitted++
			continue
		}
		kept = append(kept, s)
		used += need
	}
	slices.SortFunc(kept, func(a, b scored) int {
		return a.idx - b.idx
	})
	lines = make([]string, len(kept))
	for i, k := range kept {
		lines[i] = k.line
	}
	return lines, omitted
}

func hasMultipleSessions(items []PriorDigestItem) bool {
	return hasMultipleDistinctSessions(items, func(it *PriorDigestItem) string { return it.SessionID })
}

func hasMultipleDistinctSessions[T any](items []T, getSession func(*T) string) bool {
	first := ""
	for i := range items {
		sess := getSession(&items[i])
		if sess == "" {
			continue
		}
		if first == "" {
			first = sess
			continue
		}
		if sess != first {
			return true
		}
	}
	return false
}

func formatDigestID(sessionID, findingID string, multiSession bool) string {
	if multiSession && sessionID != "" {
		return sessionID + ":" + findingID
	}
	return findingID
}

func topDirSet(dirs []string) map[string]bool {
	m := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		m[groupPrefixForDir(d)] = true
	}
	return m
}

func groupPrefixForFile(relPath string) string {
	norm := strings.TrimPrefix(path.Clean(strings.ReplaceAll(relPath, `\`, "/")), "./")
	return groupPrefixForDir(path.Dir(norm))
}

func groupPrefixForDir(dir string) string {
	norm := strings.TrimPrefix(path.Clean(strings.ReplaceAll(dir, `\`, "/")), "./")
	if norm == "" || norm == "." {
		return "."
	}
	parts := strings.Split(norm, "/")
	if len(parts) >= 2 {
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}

func sanitizeDigestText(s string, maxBytes int) string {
	r := strings.NewReplacer("\r", " ", "\n", " ", "\t", " ", "<", "&lt;", ">", "&gt;")
	flat := strings.Join(strings.Fields(r.Replace(s)), " ")
	return truncateUTF8Bytes(flat, maxBytes)
}

func byteLenLines(lines []string) int {
	n := 0
	for _, l := range lines {
		n += len(l) + 1
	}
	return n
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func truncateDigestAtLineBoundary(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	closing := "</cr_prior_batches_digest>\n"
	limit := max(0, maxBytes-len(closing))
	cut := strings.LastIndexByte(s[:limit], '\n')
	if cut < 0 {
		return truncateUTF8Bytes(s, limit) + "\n" + closing
	}
	return s[:cut+1] + closing
}

// UpsertPriorArchItem inserts or replaces one architecture-attributed finding
// summary keyed by (SessionID, FindingID), pruning superseded prior-session
// non-ruling entries for the same file when a non-ruling item is recorded.
func UpsertPriorArchItem(cov *BatchCoverage, item *PriorArchItem) {
	if cov == nil || item == nil || item.FindingID == "" {
		return
	}
	copied := *item
	copied.Title = sanitizeDigestText(copied.Title, 120)
	copied.Summary = sanitizeDigestText(copied.Summary, 160)
	if !isArchRulingStatus(copied.Status) && copied.File != "" {
		cov.PriorArchItems = slices.DeleteFunc(cov.PriorArchItems, func(cur PriorArchItem) bool {
			return cur.File == copied.File && cur.SessionID != copied.SessionID && !isArchRulingStatus(cur.Status)
		})
	}
	for i := range cov.PriorArchItems {
		cur := &cov.PriorArchItems[i]
		if cur.SessionID == copied.SessionID && cur.FindingID == copied.FindingID {
			*cur = copied
			return
		}
	}
	cov.PriorArchItems = append(cov.PriorArchItems, copied)
}

// FormatPriorArchDigest renders a deterministic <= 4,096-byte UTF-8-safe summary
// of architecture findings and rulings accumulated across package_batch passes.
func FormatPriorArchDigest(items []PriorArchItem) string {
	if len(items) == 0 {
		return ""
	}
	const openTag = "<cr_prior_arch_digest>\n"
	const closeTag = "</cr_prior_arch_digest>\n"

	multiSession := hasMultipleDistinctSessions(items, func(it *PriorArchItem) string { return it.SessionID })

	var b strings.Builder
	b.WriteString(openTag)
	used := len(openTag) + len(closeTag)
	omitted := 0
	for i := len(items) - 1; i >= 0; i-- {
		it := &items[i]
		id := formatDigestID(it.SessionID, it.FindingID, multiSession)
		raw := fmt.Sprintf("- [%s] %s (%s) %s", it.Status, id, sanitizeDigestText(it.File, 120), sanitizeDigestText(it.Title, 120))
		if it.Summary != "" {
			raw += " | " + sanitizeDigestText(it.Summary, 160)
		}
		line := truncateUTF8Bytes(raw, priorDigestP1ItemMax) + "\n"
		omitReserve := 0
		if i > 0 {
			omitReserve = len(fmt.Sprintf("... (%d older architecture entries omitted)\n", i))
		}
		if used+len(line)+omitReserve > priorArchDigestMaxBytes {
			omitted = i + 1
			break
		}
		b.WriteString(line)
		used += len(line)
	}
	if omitted > 0 {
		_, _ = fmt.Fprintf(&b, "... (%d older architecture entries omitted)\n", omitted)
	}
	b.WriteString(closeTag)
	return b.String()
}
