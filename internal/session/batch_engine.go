package session

import (
	"context"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/statefs"
)

func shouldEnableBatchMode(opts *StartOptions, cfg *config.SessionConfig, recCov *ReconciledCoverage) bool {
	if opts.BatchMode {
		return true
	}
	if opts.NoBatch || recCov.TotalChangedFiles == 0 {
		return false
	}
	if len(recCov.Pending) > cfg.BatchMaxFiles || recCov.PendingLines > cfg.BatchMaxLines {
		return true
	}
	return recCov.HasMatchingPriorRecord
}

func isBatchActive(state *State) bool {
	return state != nil && state.Batch != nil && state.Batch.Active
}

func captureBatchBlobs(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root, sessionID, baseTreeSHA string,
	maxUntrackedBytes int64,
) (snap snapshot.Snapshot, baseBlobs, curBlobs map[string]string, err error) {
	sessionDir := Dir(stateRoot, sessionID)
	snap, err = snapshot.Capture(ctx, snapshot.CaptureOptions{
		RepoRoot:              root,
		SessionDir:            sessionDir,
		MaxUntrackedFileBytes: maxUntrackedBytes,
	})
	if err != nil {
		return snapshot.Snapshot{}, nil, nil, err
	}
	baseBlobs, err = snapshot.TreeBlobs(ctx, root, baseTreeSHA)
	if err != nil {
		return snapshot.Snapshot{}, nil, nil, err
	}
	curBlobs, err = snapshot.TreeBlobs(ctx, root, snap.TreeSHA)
	if err != nil {
		return snapshot.Snapshot{}, nil, nil, err
	}
	return snap, baseBlobs, curBlobs, nil
}

func buildBatchSnapshotMaps(recCov *ReconciledCoverage) (cleanPaths map[string]bool, pendingByPath map[string]PendingFile) {
	cleanPaths = make(map[string]bool, len(recCov.Clean))
	for p := range recCov.Clean {
		cleanPaths[p] = true
	}
	pendingByPath = make(map[string]PendingFile, len(recCov.Pending))
	for i := range recCov.Pending {
		pf := recCov.Pending[i]
		pendingByPath[pf.Path] = pf
	}
	return cleanPaths, pendingByPath
}

func computeSpillover(
	ctx context.Context,
	repoRoot string,
	state *State,
	cov *BatchCoverage,
	curBlobs map[string]string,
) (paths []string, diff snapshot.DiffResult, err error) {
	if !isBatchActive(state) || len(state.BatchStartBlobs) == 0 {
		return nil, snapshot.DiffResult{Files: []snapshot.ChangedFile{}, Empty: true}, nil
	}
	batchSet := make(map[string]bool, len(state.Batch.BatchFiles))
	for _, bf := range state.Batch.BatchFiles {
		batchSet[bf] = true
	}

	var pairs []snapshot.BlobPair
	for p, startBlob := range state.BatchStartBlobs {
		if batchSet[p] {
			continue
		}
		entry, ok := cov.Files[p]
		if !ok || entry.ApprovedBlob != startBlob {
			continue
		}
		curBlob := curBlobs[p]
		if curBlob == startBlob {
			continue
		}
		paths = append(paths, p)
		pairs = append(pairs, snapshot.BlobPair{
			Path:    p,
			OldBlob: startBlob,
			NewBlob: curBlob,
		})
	}
	slices.Sort(paths)
	if len(pairs) == 0 {
		return nil, snapshot.DiffResult{Files: []snapshot.ChangedFile{}, Empty: true}, nil
	}
	diff, err = snapshot.DiffBlobPairs(ctx, repoRoot, pairs)
	if err != nil {
		return nil, snapshot.DiffResult{}, err
	}
	return paths, diff, nil
}

func snapshotBatchStartBlobs(baseBlobs, curBlobs map[string]string, cov *BatchCoverage, batchFiles []string) map[string]string {
	out := make(map[string]string, len(cov.Files)+len(batchFiles))
	// Record the actual blob at batch start (not ApprovedBlob) so already-pending
	// future-batch files are never misclassified as spillover of the current batch.
	for p := range cov.Files {
		out[p] = curBlobs[p]
	}
	for _, p := range batchFiles {
		if _, exists := out[p]; !exists {
			out[p] = baseBlobs[p]
		}
	}
	return out
}

type digestPlacement struct {
	tier   *int
	isLeaf bool
}

func resolveDigestPlacement(existing map[string]digestPlacement, plan *BatchPlan, key, file string) digestPlacement {
	out := digestPlacement{tier: new(1)}
	if prev, ok := existing[key]; ok {
		if prev.tier != nil {
			t := *prev.tier
			out.tier = &t
		}
		out.isLeaf = prev.isLeaf
	}
	if plan != nil {
		dir := path.Dir(file)
		if t, ok := plan.PkgTier[dir]; ok {
			out.tier = new(t)
			// Preserve protected isLeaf on partial-graph re-plans lacking importers;
			// clear only when the package actively gained intra-repo dependencies.
			if !out.isLeaf || len(plan.PkgDeps[dir]) > 0 {
				out.isLeaf = plan.IsLeafPkg[dir]
			}
		}
	} else if _, hadPrev := existing[key]; !hadPrev {
		out.tier = new(classifyPathTier(file))
	}
	return out
}

func isFileEligibleForDigest(cov *BatchCoverage, state *State, file string, baseBlobs map[string]string) bool {
	if entry, ok := cov.Files[file]; ok {
		return entry.BaseBlob == baseBlobs[file]
	}
	if state.Batch != nil {
		counts := ComputeCounts(state.Findings)
		return (counts.BlockingOpen > 0 || counts.BlockingEscalated > 0) && slices.Contains(state.Batch.BatchFiles, file)
	}
	return len(cov.Files) == 0
}

func recordDigestFromFindings(cov *BatchCoverage, state *State, plan *BatchPlan, baseBlobs map[string]string) {
	if cov == nil || state == nil {
		return
	}
	existing := make(map[string]digestPlacement, len(cov.PriorDigestItems))
	for i := range cov.PriorDigestItems {
		it := &cov.PriorDigestItems[i]
		existing[it.SessionID+"::"+it.FindingID] = digestPlacement{tier: it.Tier, isLeaf: it.IsLeaf}
	}
	for i := range state.Findings {
		f := &state.Findings[i]
		if f.Status == protocol.FindingStatusFixed {
			UpsertPriorDigestItem(cov, &PriorDigestItem{
				SessionID: state.SessionID,
				FindingID: f.ID,
				Status:    f.Status,
			})
			continue
		}
		isAdvisory := f.Severity == protocol.SeverityAdvisory && f.Status == protocol.FindingStatusOpen
		isRuling := f.Status == protocol.FindingStatusRebuttalAccepted ||
			f.Status == protocol.FindingStatusOverruled ||
			f.Status == protocol.FindingStatusExempted
		if !isAdvisory && !isRuling {
			continue
		}
		if !isFileEligibleForDigest(cov, state, f.File, baseBlobs) {
			continue
		}
		place := resolveDigestPlacement(existing, plan, state.SessionID+"::"+f.ID, f.File)
		rationale := ""
		if isRuling {
			rationale = rulingRationale(f)
		}
		UpsertPriorDigestItem(cov, &PriorDigestItem{
			SessionID: state.SessionID,
			FindingID: f.ID,
			BaseBlob:  baseBlobs[f.File],
			Tier:      place.tier,
			IsLeaf:    place.isLeaf,
			Status:    f.Status,
			File:      f.File,
			Title:     f.Title,
			Rationale: rationale,
		})
	}
}

func rulingRationale(f *protocol.Finding) string {
	if f.HumanGuidance != nil && *f.HumanGuidance != "" {
		return *f.HumanGuidance
	}
	if f.LastReviewerNote != nil && *f.LastReviewerNote != "" {
		return *f.LastReviewerNote
	}
	return ""
}

func hasSuccessfulArchRun(runs []protocol.LensRunSummary) bool {
	for i := range runs {
		if runs[i].Lens == "architecture" && runs[i].Status == "ok" {
			return true
		}
	}
	return false
}

func collectBranchChangedPaths(clean map[string]bool, pending map[string]PendingFile) []string {
	out := make([]string, 0, len(clean)+len(pending))
	for p := range clean {
		out = append(out, p)
	}
	for p := range pending {
		if !clean[p] {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func collectArchCoveredFiles(cov *BatchCoverage, baseBlobs, curBlobs map[string]string, changedFiles []string) []string {
	if cov == nil || len(cov.Files) == 0 || len(changedFiles) == 0 {
		return nil
	}
	var covered []string
	for _, p := range changedFiles {
		entry, ok := cov.Files[p]
		if !ok || entry.BaseBlob != baseBlobs[p] || entry.ArchReviewedBlob == "" || entry.ArchReviewedBlob != curBlobs[p] {
			continue
		}
		covered = append(covered, p)
	}
	slices.Sort(covered)
	return covered
}

func snapshotBlobsForPaths(curBlobs map[string]string, paths []string) map[string]string {
	if len(paths) == 0 {
		return nil
	}
	out := make(map[string]string, len(paths))
	for _, p := range paths {
		out[p] = curBlobs[p]
	}
	return out
}

func advanceFilesToCurBlobs(cov *BatchCoverage, paths []string, baseBlobs, curBlobs, archBlobs map[string]string) {
	var changedWithoutArch []string
	for _, p := range paths {
		if curBlobs != nil && curBlobs[p] == baseBlobs[p] {
			pruneRevertedCursor(cov, p, baseBlobs[p])
			continue
		}
		prev, hadPrev := cov.Files[p]
		archBlob := resolveAdvancedArchBlob(prev, hadPrev, baseBlobs[p], curBlobs[p], archBlobs, p)
		if archBlobs == nil && hadPrev && prev.ApprovedBlob != curBlobs[p] {
			changedWithoutArch = append(changedWithoutArch, p)
		}
		cov.Files[p] = FileCoverageEntry{
			BaseBlob:         baseBlobs[p],
			ApprovedBlob:     curBlobs[p],
			ArchReviewedBlob: archBlob,
		}
	}
	if len(changedWithoutArch) > 0 {
		pruneSupersededArchItemsForFiles(cov, changedWithoutArch, "")
	}
}

func resolveAdvancedArchBlob(prev FileCoverageEntry, hadPrev bool, baseBlob, curBlob string, archBlobs map[string]string, p string) string {
	if archBlobs != nil {
		if reviewedBlob, reviewed := archBlobs[p]; reviewed && reviewedBlob == curBlob {
			return reviewedBlob
		}
	}
	if hadPrev && prev.BaseBlob == baseBlob && prev.ArchReviewedBlob == curBlob {
		return prev.ArchReviewedBlob
	}
	return ""
}

func writeHeartbeat(stderr io.Writer, msg string) {
	if stderr == nil {
		return
	}
	_, _ = fmt.Fprintln(stderr, msg)
}

func pendingAdvanceHint(sessionID string) string {
	return fmt.Sprintf(
		"Batch cleared; advance remaining batches via: echo '{\"responses\":[]}' | cr reply %s --input - --json",
		sessionID,
	)
}

type batchLoopParams struct {
	stateRoot     *statefs.RepoRoot
	repoRoot      string
	state         *State
	cov           *BatchCoverage
	cfg           *config.SessionConfig
	orch          protocol.ReviewOrchestrator
	stderr        io.Writer
	nowFn         func() time.Time
	initialSnap   *snapshot.Snapshot
	initialDiff   *snapshot.DiffResult
	initialBase   map[string]string
	initialCur    map[string]string
	initialRecCov *ReconciledCoverage
	onCheckpoint  func()
}

func runBatchAdvanceLoop(ctx context.Context, params *batchLoopParams) error {
	var snap snapshot.Snapshot
	var baseBlobs, curBlobs map[string]string
	var err error
	if params.initialSnap != nil && params.initialBase != nil && params.initialCur != nil {
		snap = *params.initialSnap
		baseBlobs = params.initialBase
		curBlobs = params.initialCur
	} else {
		snap, baseBlobs, curBlobs, err = captureBatchBlobs(ctx, params.stateRoot, params.repoRoot, params.state.SessionID, params.state.BaseTreeSHA, params.cfg.MaxUntrackedFileBytes)
		if err != nil {
			return err
		}
	}

	batchIndex := batchIndexOf(params.state.Batch)
	pendingRecCov := params.initialRecCov
	curTreeSHA := snap.TreeSHA
	curTreeDiff := params.initialDiff
	for {
		recCov, nextDiff, recErr := reconcileLoopStep(ctx, params, &snap, baseBlobs, curBlobs, pendingRecCov, curTreeDiff)
		if recErr != nil {
			return recErr
		}
		pendingRecCov = nil
		curTreeDiff = nextDiff

		if len(recCov.Pending) == 0 {
			return finishPendingEmpty(ctx, params, &snap, &recCov, baseBlobs, curBlobs, curTreeDiff)
		}
		if policyErr := ensureDeferArchPolicy(ctx, params.repoRoot, params.state.BaseTreeSHA, snap.TreeSHA, curTreeDiff, params.cov); policyErr != nil {
			return policyErr
		}

		plan := PlanBatches(params.repoRoot, recCov.Pending, *params.cfg)
		batchIndex++
		cleared, runErr := runOnePackageBatch(ctx, params, &snap, &recCov, &plan, baseBlobs, curBlobs, batchIndex)
		if runErr != nil {
			return runErr
		}
		if !cleared {
			return nil
		}

		snap, baseBlobs, curBlobs, err = captureBatchBlobs(ctx, params.stateRoot, params.repoRoot, params.state.SessionID, params.state.BaseTreeSHA, params.cfg.MaxUntrackedFileBytes)
		if err != nil {
			return err
		}
		if snap.TreeSHA != curTreeSHA {
			curTreeSHA = snap.TreeSHA
			curTreeDiff = nil
		}
	}
}

func reconcileLoopStep(
	ctx context.Context,
	params *batchLoopParams,
	snap *snapshot.Snapshot,
	baseBlobs, curBlobs map[string]string,
	pendingRecCov *ReconciledCoverage,
	curTreeDiff *snapshot.DiffResult,
) (ReconciledCoverage, *snapshot.DiffResult, error) {
	if pendingRecCov != nil {
		return *pendingRecCov, curTreeDiff, nil
	}
	if curTreeDiff == nil {
		td, tdErr := snapshot.DiffTrees(ctx, params.repoRoot, params.state.BaseTreeSHA, snap.TreeSHA)
		if tdErr != nil {
			return ReconciledCoverage{}, nil, tdErr
		}
		curTreeDiff = &td
	}
	recCov, recWarns, recErr := ReconcileCoverageWithTreeDiff(ctx, params.repoRoot, params.cov, baseBlobs, curBlobs, curTreeDiff)
	if recErr != nil {
		return ReconciledCoverage{}, curTreeDiff, recErr
	}
	if len(recWarns) > 0 {
		params.state.Warnings = append(params.state.Warnings, recWarns...)
	}
	return recCov, curTreeDiff, nil
}

func ensureDeferArchPolicy(
	ctx context.Context,
	repoRoot, baseTreeSHA, curTreeSHA string,
	fullDiff *snapshot.DiffResult,
	cov *BatchCoverage,
) error {
	if cov == nil || (cov.DeferArchToHolistic != nil && !*cov.DeferArchToHolistic) {
		return nil
	}
	var patch string
	if fullDiff != nil {
		patch = fullDiff.Patch
	} else {
		td, err := snapshot.DiffTrees(ctx, repoRoot, baseTreeSHA, curTreeSHA)
		if err != nil {
			return err
		}
		patch = td.Patch
	}
	t0t1 := diffpack.TotalT0T1Bytes(diffpack.SplitUnifiedDiff(patch, nil))
	deferArch := t0t1 <= diffpack.BatchDeferArchMaxBytes
	cov.DeferArchToHolistic = &deferArch
	return nil
}

func recordArchDigestFromFindings(cov *BatchCoverage, state *State, baseBlobs map[string]string) {
	if cov == nil || state == nil {
		return
	}
	for i := range state.Findings {
		f := &state.Findings[i]
		if !slices.Contains(f.Lenses, "architecture") {
			continue
		}
		entry, ok := cov.Files[f.File]
		if !ok || entry.BaseBlob != baseBlobs[f.File] || (!isArchRulingStatus(f.Status) && entry.ArchReviewedBlob == "") {
			continue
		}
		summary := rulingRationale(f)
		if summary == "" {
			summary = f.Summary
		}
		UpsertPriorArchItem(cov, &PriorArchItem{
			SessionID: state.SessionID,
			FindingID: f.ID,
			BaseBlob:  baseBlobs[f.File],
			Status:    f.Status,
			File:      f.File,
			Title:     f.Title,
			Summary:   summary,
		})
	}
}

func finishPendingEmpty(
	ctx context.Context,
	params *batchLoopParams,
	snap *snapshot.Snapshot,
	recCov *ReconciledCoverage,
	baseBlobs, curBlobs map[string]string,
	fullDiff *snapshot.DiffResult,
) error {
	ranHolistic := !params.cov.HolisticFinalDone
	done := !ranHolistic
	var retired []string
	if ranHolistic {
		if err := ensureDeferArchPolicy(ctx, params.repoRoot, params.state.BaseTreeSHA, snap.TreeSHA, fullDiff, params.cov); err != nil {
			return err
		}
		var finalErr error
		done, retired, finalErr = runHolisticFinalPass(ctx, params, snap, recCov, baseBlobs, curBlobs, fullDiff)
		if finalErr != nil {
			return finalErr
		}
	}
	if done {
		if err := persistAndCleanBatchComplete(ctx, params.stateRoot, params.orch, params.state, params.cov, params.cfg.KeepRunnerSessions, recCov.TotalChangedFiles, params.nowFn().UTC(), params.onCheckpoint, retired...); err != nil {
			return err
		}
		if ranHolistic {
			writeHeartbeat(params.stderr, "[holistic_final approved; review complete]")
		}
		return nil
	}
	if err := persistBatchCheckpoint(params.stateRoot, params.state, params.cov, params.nowFn().UTC(), params.onCheckpoint); err != nil {
		return err
	}
	cleanOrchestratorConversations(ctx, params.orch, retired)
	return nil
}

func persistAndCleanBatchComplete(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	orch protocol.ReviewOrchestrator,
	state *State,
	cov *BatchCoverage,
	keepRunnerSessions bool,
	totalFiles int,
	now time.Time,
	onCheckpoint func(),
	extraRetired ...string,
) error {
	markBatchComplete(state, cov, totalFiles, now)
	retired := slices.Concat(extraRetired, state.DrainRunnerConversations(keepRunnerSessions))
	if err := persistBatchCheckpoint(stateRoot, state, cov, now, onCheckpoint); err != nil {
		return err
	}
	cleanOrchestratorConversations(ctx, orch, retired)
	return nil
}

type batchRound1Spec struct {
	phase            protocol.BatchPhase
	label            string
	batchIndex       int
	totalEst         int
	batchFiles       []string
	changedFiles     []string
	patch            string
	patchPath        string
	overview         string
	digest           string
	archDigest       string
	archCoveredFiles []string
	branchFiles      []string
	approved         int
	remaining        int
	totalChanged     int
}

func runBatchRound1(
	ctx context.Context,
	params *batchLoopParams,
	snap *snapshot.Snapshot,
	baseBlobs, curBlobs map[string]string,
	spec *batchRound1Spec,
) (cleared bool, retiredBefore []string, err error) {
	nextRound := max(1, params.state.Round+1)
	params.state.Round = nextRound
	params.state.TreeSHA = snap.TreeSHA
	params.state.RoundTreeSHAs = append(params.state.RoundTreeSHAs, snap.TreeSHA)
	params.state.SkippedFiles = snap.SkippedFiles
	oldToken := params.state.ResumeToken
	params.state.ResumeToken = ""
	params.state.BatchStartBlobs = snapshotBatchStartBlobs(baseBlobs, curBlobs, params.cov, spec.batchFiles)
	params.state.Batch = &protocol.BatchState{
		Active:                    true,
		Phase:                     spec.phase,
		BatchIndex:                spec.batchIndex,
		TotalBatchesEstimated:     spec.totalEst,
		BatchFiles:                spec.batchFiles,
		ApprovedFiles:             spec.approved,
		TotalChangedFiles:         spec.totalChanged,
		RemainingFiles:            spec.remaining,
		PendingAdvance:            false,
		RoundsWithoutBatchAdvance: 0,
		HolisticFinalDone:         false,
	}

	if params.orch == nil {
		params.state.ResumeToken = oldToken
		return false, nil, fmt.Errorf("%s: review orchestrator not configured", spec.label)
	}
	req := protocol.Round1Request{
		RepoRoot:             params.repoRoot,
		SessionID:            params.state.SessionID,
		Round:                nextRound,
		BaseRef:              params.state.BaseRef,
		TreeSHA:              snap.TreeSHA,
		NetDiff:              spec.patch,
		PatchPath:            spec.patchPath,
		SpecPath:             params.state.ResolvedSpecPath,
		ChangedFiles:         spec.changedFiles,
		NoExecVerify:         params.state.NoExecVerify,
		BatchPhase:           spec.phase,
		GlobalChangeOverview: spec.overview,
		PriorBatchesDigest:   spec.digest,
		DeferArchToHolistic:  params.cov.DeferArchToHolistic != nil && *params.cov.DeferArchToHolistic,
		PriorArchDigest:      spec.archDigest,
		ArchCoveredFiles:     spec.archCoveredFiles,
		BranchChangedFiles:   spec.branchFiles,
	}
	if spec.phase == protocol.BatchPhasePackageBatch {
		req.BatchIndex = spec.batchIndex
		req.TotalBatches = spec.totalEst
		req.BatchFiles = spec.batchFiles
	}
	res, err := params.orch.StartRound1(ctx, req)
	if err != nil {
		params.state.ResumeToken = oldToken
		return false, nil, err
	}

	params.state.ResumeToken = oldToken
	retiredBefore = params.state.RetireResumeToken(params.cfg.KeepRunnerSessions)
	if res.ResumeToken != "" && len(retiredBefore) > 0 && retiredBefore[0] == strings.TrimSpace(res.ResumeToken) {
		retiredBefore = nil
	}

	if hasSuccessfulArchRun(res.LensRuns) {
		params.state.BatchArchBlobs = snapshotBlobsForPaths(curBlobs, req.ChangedFiles)
	} else {
		params.state.BatchArchBlobs = nil
	}
	if spec.phase == protocol.BatchPhasePackageBatch {
		pruneSupersededArchItemsForFiles(params.cov, spec.batchFiles, params.state.SessionID)
	}

	newFindings, nextSeq := assignRound1Findings(res.Output.NewFindings, max(1, params.state.NextFindingSeq), nextRound)
	params.state.Findings = append(params.state.Findings, newFindings...)
	params.state.NextFindingSeq = nextSeq
	params.state.SuppressedByPrecedent = append(params.state.SuppressedByPrecedent, res.Output.SuppressedByPrecedent...)
	params.state.LensRuns = res.LensRuns
	params.state.Warnings = append(params.state.Warnings, res.Warnings...)
	if res.ResolvedSpecPath != "" {
		params.state.ResolvedSpecPath = res.ResolvedSpecPath
	}
	params.state.RecordResumeToken(res.ResumeToken)

	counts := ComputeCounts(params.state.Findings)
	if counts.BlockingOpen > 0 || counts.BlockingEscalated > 0 {
		params.state.SessionStatus = protocol.SessionStatusActive
		params.state.ExitCode = protocol.ExitChangesRequested
		params.state.NextActionHint = fmt.Sprintf(
			"%s: fix %d open blocking Finding(s) and submit via 'cr reply %s --input <payload>'.",
			spec.label, counts.BlockingOpen, params.state.SessionID,
		)
		return false, retiredBefore, nil
	}
	return true, retiredBefore, nil
}

func runOnePackageBatch(
	ctx context.Context,
	params *batchLoopParams,
	snap *snapshot.Snapshot,
	recCov *ReconciledCoverage,
	plan *BatchPlan,
	baseBlobs, curBlobs map[string]string,
	batchIndex int,
) (cleared bool, err error) {
	batch := plan.Batches[0]
	batchFiles := make([]string, 0, len(batch.Files))
	batchFileSet := make(map[string]bool, len(batch.Files))
	batchDirList := make([]string, 0, len(batch.Files))
	var patchBuf strings.Builder
	for i := range batch.Files {
		pf := &batch.Files[i]
		batchFiles = append(batchFiles, pf.Path)
		batchFileSet[pf.Path] = true
		batchDirList = append(batchDirList, path.Dir(pf.Path))
		patchBuf.WriteString(pf.Diff.Patch)
		if pf.Diff.Patch != "" && !strings.HasSuffix(pf.Diff.Patch, "\n") {
			patchBuf.WriteByte('\n')
		}
	}
	batchPatch := patchBuf.String()
	nextRound := max(1, params.state.Round+1)
	patchPath, err := WriteBatchPatch(params.stateRoot, params.state.SessionID, nextRound, "batch", batchPatch)
	if err != nil {
		return false, err
	}

	cleanPaths, pendingByPath := buildBatchSnapshotMaps(recCov)
	overviewPlan := plan
	if len(cleanPaths) > 0 && len(cleanPaths)+len(pendingByPath) > 40 {
		full := BuildFullPackageGraph(params.repoRoot, cleanPaths, pendingByPath)
		overviewPlan = &full
	}
	totalEst := batchIndex + max(0, len(plan.Batches)-1)
	cleared, retiredBefore, err := runBatchRound1(ctx, params, snap, baseBlobs, curBlobs, &batchRound1Spec{
		phase:        protocol.BatchPhasePackageBatch,
		label:        fmt.Sprintf("Batch %d/%d", batchIndex, totalEst),
		batchIndex:   batchIndex,
		totalEst:     totalEst,
		batchFiles:   batchFiles,
		changedFiles: batchFiles,
		patch:        batchPatch,
		patchPath:    patchPath,
		overview:     FormatGlobalChangeOverview(overviewPlan, batchFileSet, cleanPaths, pendingByPath),
		digest:       FormatPriorBatchesDigest(params.cov.PriorDigestItems, batchDirList),
		branchFiles:  collectBranchChangedPaths(cleanPaths, pendingByPath),
		approved:     len(recCov.Clean),
		remaining:    len(recCov.Pending),
		totalChanged: recCov.TotalChangedFiles,
	})
	if err != nil {
		return false, err
	}
	if !cleared {
		if pErr := persistBatchCheckpoint(params.stateRoot, params.state, params.cov, params.nowFn().UTC(), params.onCheckpoint); pErr != nil {
			return false, pErr
		}
		cleanOrchestratorConversations(ctx, params.orch, retiredBefore)
		return false, nil
	}

	// Zero blocking in this batch -> advance cursors, persist intermediate ACTIVE checkpoint, heartbeat.
	advanceFilesToCurBlobs(params.cov, batchFiles, baseBlobs, curBlobs, params.state.BatchArchBlobs)
	recordDigestFromFindings(params.cov, params.state, plan, baseBlobs)
	recordArchDigestFromFindings(params.cov, params.state, baseBlobs)
	retired := slices.Concat(retiredBefore, params.state.RetireResumeToken(params.cfg.KeepRunnerSessions))
	params.state.Batch.ApprovedFiles = len(recCov.Clean) + len(batchFiles)
	params.state.Batch.RemainingFiles = max(0, len(recCov.Pending)-len(batchFiles))
	params.state.Batch.PendingAdvance = true
	params.state.Batch.RoundsWithoutBatchAdvance = 0
	params.state.SessionStatus = protocol.SessionStatusActive
	params.state.ExitCode = protocol.ExitChangesRequested
	params.state.NextActionHint = pendingAdvanceHint(params.state.SessionID)
	if err := persistBatchCheckpoint(params.stateRoot, params.state, params.cov, params.nowFn().UTC(), params.onCheckpoint); err != nil {
		return false, err
	}
	cleanOrchestratorConversations(ctx, params.orch, retired)
	writeHeartbeat(params.stderr, fmt.Sprintf("[batch %d/%d approved; %d files remaining]", batchIndex, totalEst, params.state.Batch.RemainingFiles))
	return true, nil
}

func runHolisticFinalPass(
	ctx context.Context,
	params *batchLoopParams,
	snap *snapshot.Snapshot,
	recCov *ReconciledCoverage,
	baseBlobs, curBlobs map[string]string,
	precomputedDiff *snapshot.DiffResult,
) (approved bool, retired []string, err error) {
	var fullDiff snapshot.DiffResult
	if precomputedDiff != nil {
		fullDiff = *precomputedDiff
	} else {
		fullDiff, err = snapshot.DiffTrees(ctx, params.repoRoot, params.state.BaseTreeSHA, snap.TreeSHA)
		if err != nil {
			return false, nil, err
		}
	}
	nextRound := max(1, params.state.Round+1)
	netPath, _, err := WritePatch(params.stateRoot, params.state.SessionID, nextRound, fullDiff.Patch, "")
	if err != nil {
		return false, nil, err
	}

	cleanPaths, pendingByPath := buildBatchSnapshotMaps(recCov)
	fullGraph := BuildFullPackageGraph(params.repoRoot, cleanPaths, pendingByPath)
	return runBatchRound1(ctx, params, snap, baseBlobs, curBlobs, &batchRound1Spec{
		phase:            protocol.BatchPhaseHolisticFinal,
		label:            "holistic_final",
		batchIndex:       max(1, batchIndexOf(params.state.Batch)),
		totalEst:         max(1, totalBatchesOf(params.state.Batch)),
		batchFiles:       []string{},
		changedFiles:     fullDiff.ChangedPaths(),
		patch:            fullDiff.Patch,
		patchPath:        netPath,
		overview:         FormatGlobalChangeOverview(&fullGraph, map[string]bool{}, cleanPaths, pendingByPath),
		digest:           FormatPriorBatchesDigest(params.cov.PriorDigestItems, nil),
		archDigest:       FormatPriorArchDigest(params.cov.PriorArchItems),
		archCoveredFiles: collectArchCoveredFiles(params.cov, baseBlobs, curBlobs, fullDiff.ChangedPaths()),
		approved:         recCov.TotalChangedFiles,
		remaining:        0,
		totalChanged:     recCov.TotalChangedFiles,
	})
}

func markBatchComplete(state *State, cov *BatchCoverage, totalFiles int, now time.Time) {
	if len(state.BatchArchBlobs) > 0 {
		for p, entry := range cov.Files {
			if reviewedBlob, ok := state.BatchArchBlobs[p]; ok && reviewedBlob == entry.ApprovedBlob {
				entry.ArchReviewedBlob = reviewedBlob
				cov.Files[p] = entry
			}
		}
	}
	cov.HolisticFinalDone = true
	cov.LastSessionID = state.SessionID
	state.Batch = &protocol.BatchState{
		Active:                    true,
		Phase:                     protocol.BatchPhaseComplete,
		BatchIndex:                max(1, batchIndexOf(state.Batch)),
		TotalBatchesEstimated:     max(1, totalBatchesOf(state.Batch)),
		BatchFiles:                []string{},
		ApprovedFiles:             totalFiles,
		TotalChangedFiles:         totalFiles,
		RemainingFiles:            0,
		PendingAdvance:            false,
		RoundsWithoutBatchAdvance: 0,
		HolisticFinalDone:         true,
	}
	state.SessionStatus = protocol.SessionStatusApproved
	state.ExitCode = protocol.ExitApproved
	state.NextActionHint = approvedNextActionHint
	state.UpdatedAt = now
}

func persistBatchCheckpoint(stateRoot *statefs.RepoRoot, state *State, cov *BatchCoverage, now time.Time, onCheckpoint func()) error {
	cov.LastSessionID = state.SessionID
	state.UpdatedAt = now
	if err := SaveBatchCoverage(stateRoot, cov, now); err != nil {
		return err
	}
	if err := Save(stateRoot, state); err != nil {
		return err
	}
	if onCheckpoint != nil {
		onCheckpoint()
	}
	return nil
}

func batchIndexOf(b *protocol.BatchState) int {
	if b == nil {
		return 0
	}
	return b.BatchIndex
}

func totalBatchesOf(b *protocol.BatchState) int {
	if b == nil {
		return 0
	}
	return b.TotalBatchesEstimated
}
