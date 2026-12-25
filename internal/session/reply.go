package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/verify"
)

// DraftCandidateFn drafts a Precedent candidate from a Lead Reviewer nomination
// without introducing a circular dependency on internal/memory.
type DraftCandidateFn func(root *statefs.RepoRoot, nom protocol.LeadPrecedentNomination, findingID, sessionID string) (protocol.CandidatePrecedent, error)

// ReplyOptions configures a multi-round reply step executed via Reply.
type ReplyOptions struct {
	RepoRoot         string
	HomeDir          string
	CRHome           string
	ConfigPath       string
	SessionID        string
	Payload          protocol.ReplyPayload
	Orchestrator     protocol.ReviewOrchestrator
	DraftCandidateFn DraftCandidateFn
	NoTelemetry      bool
	Stderr           io.Writer
	Now              func() time.Time
}

// BuildOutcome constructs a terminal telemetry.Outcome attribution record from
// a persisted session State. Exported so cr resolve (Ticket 09) can reuse it.
func BuildOutcome(state *State, endedAt time.Time) *telemetry.Outcome {
	if state == nil {
		return nil
	}
	endedUTC := endedAt.UTC()
	var totalDurationMs int64
	if !state.CreatedAt.IsZero() && !endedUTC.IsZero() {
		totalDurationMs = elapsedMs(endedUTC.Sub(state.CreatedAt))
	}

	roundsOpen := max(1, state.Round)
	findings := make([]telemetry.FindingOutcome, 0, len(state.Findings))
	for i := range state.Findings {
		f := &state.Findings[i]
		lenses := make([]string, len(f.Lenses))
		copy(lenses, f.Lenses)
		findings = append(findings, telemetry.FindingOutcome{
			ID:         f.ID,
			Lenses:     lenses,
			Severity:   f.Severity,
			Resolution: resolveFindingAttribution(f),
			RoundsOpen: roundsOpen,
			RuleRef:    f.RuleOrSpecRef,
		})
	}

	hits := make(map[string]int, len(state.SuppressedByPrecedent))
	for _, sup := range state.SuppressedByPrecedent {
		if sup.PrecedentID != "" {
			hits[sup.PrecedentID]++
		}
	}

	return &telemetry.Outcome{
		SchemaVersion:              protocol.SchemaVersion,
		SessionID:                  state.SessionID,
		EndedAt:                    endedUTC.Format(time.RFC3339Nano),
		FinalStatus:                state.SessionStatus,
		TotalRounds:                state.Round,
		TotalDurationMs:            totalDurationMs,
		CandidatePrecedentsDrafted: len(state.CandidatePrecedents),
		Findings:                   findings,
		PrecedentHits:              hits,
	}
}

// Reply acquires workspace.lock, enforces all pre-flight and post-review guardrails,
// captures the next zero-intrusion snapshot and dual diffs, invokes the orchestrator
// only for eligible responses, runs the heavy-rewrite final sweep and stall breaker,
// persists session.json atomically, and records telemetry.
func Reply(ctx context.Context, opts *ReplyOptions) (env protocol.SessionEnvelope, err error) {
	if opts == nil || opts.RepoRoot == "" {
		return protocol.SessionEnvelope{}, errors.New("repo root is required")
	}
	if opts.SessionID == "" {
		return protocol.SessionEnvelope{}, errors.New("session id is required")
	}
	root := filepath.Clean(opts.RepoRoot)
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	senv, err := openLockedSessionEnv(ctx, root, opts.CRHome, opts.HomeDir, opts.ConfigPath, opts.NoTelemetry, opts.Stderr, nowFn)
	if err != nil {
		return protocol.SessionEnvelope{}, err
	}
	defer senv.close()
	stateRoot, cfg, rec := senv.stateRoot, senv.cfg, senv.rec

	state, err := Load(stateRoot, opts.SessionID)
	if err != nil {
		return protocol.SessionEnvelope{}, err
	}
	if state.SessionStatus != protocol.SessionStatusActive {
		return protocol.SessionEnvelope{}, fmt.Errorf("session %s is %s; reply requires ACTIVE session", state.SessionID, state.SessionStatus)
	}

	nextRound := state.Round + 1
	abortClass := ""
	defer func() {
		if err != nil && abortClass != "" {
			rec.RecordSessionAborted(state.SessionID, nextRound, telemetry.SessionAbortedPayload{
				ExitCode:   protocol.ExitRuntimeError,
				ErrorClass: abortClass,
			})
		}
	}()

	if isBatchActive(state) && state.Batch.PendingAdvance && len(opts.Payload.Responses) == 0 {
		return replyPendingBatchAdvance(ctx, stateRoot, root, rec, opts, state, &cfg.Session, nowFn, &abortClass)
	}

	findingByID := indexFindings(state.Findings)
	if valErr := validateReplyCompleteness(findingByID, opts.Payload.Responses); valErr != nil {
		return protocol.SessionEnvelope{}, valErr
	}

	return executeReplyRound(ctx, stateRoot, root, rec, opts, state, &cfg.Session, findingByID, nextRound, nowFn, &abortClass)
}

func executeReplyRound(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root string,
	rec *telemetry.Recorder,
	opts *ReplyOptions,
	state *State,
	cfg *config.SessionConfig,
	findingByID map[string]*protocol.Finding,
	nextRound int,
	nowFn func() time.Time,
	abortClass *string,
) (protocol.SessionEnvelope, error) {
	preflight := applyPreflightGates(rec, state.SessionID, nextRound, findingByID, opts.Payload.Responses)

	captured, abortCode, err := captureReplySnapshot(ctx, stateRoot, root, state, nextRound, cfg.MaxUntrackedFileBytes, nowFn)
	if err != nil {
		*abortClass = abortCode
		return protocol.SessionEnvelope{}, err
	}

	bctx, bAbort, bErr := prepareBatchReplyContext(ctx, stateRoot, root, state, cfg, &captured, nextRound, nowFn)
	if bErr != nil {
		*abortClass = bAbort
		return protocol.SessionEnvelope{}, bErr
	}

	escalateReasons := append([]string(nil), preflight.escalateReasons...)
	if len(preflight.eligible) > 0 {
		updateReasons, replyAbort, replyErr := runEligibleReplyRound(ctx, stateRoot, root, rec, opts, state, findingByID, &preflight, &captured)
		if replyErr != nil {
			*abortClass = replyAbort
			return protocol.SessionEnvelope{}, replyErr
		}
		escalateReasons = append(escalateReasons, updateReasons...)
	}

	if !isBatchActive(state) {
		if err = maybeRunHeavyRewriteSweep(ctx, rec, opts, state, cfg, &captured.netDiff, &captured.deltaDiff); err != nil {
			*abortClass = "final_check_failed"
			return protocol.SessionEnvelope{}, err
		}
	}

	breakerRound := nextRound
	if isBatchActive(state) {
		state.Batch.RoundsWithoutBatchAdvance++
		breakerRound = state.Batch.RoundsWithoutBatchAdvance
	}
	stallReasons := applyStallBreaker(rec, state, breakerRound, cfg)
	escalateReasons = append(escalateReasons, stallReasons...)

	finalizeReplyState(state, escalateReasons)

	if isBatchActive(state) && state.SessionStatus == protocol.SessionStatusApproved {
		out, bErr := finalizeClearedBatchReply(ctx, stateRoot, root, rec, opts, state, &bctx.cov, cfg, bctx.baseBlobs, bctx.curBlobs, bctx.spilloverPaths, bctx.spilloverLines, nowFn)
		if bErr != nil {
			*abortClass = "batch_advance_failed"
			return protocol.SessionEnvelope{}, bErr
		}
		rec.RecordRoundLifecycle(state.SessionID, nextRound, &telemetry.RoundLifecyclePayload{
			Phase:                     telemetry.PhaseReply,
			SnapshotMs:                captured.snapshotMs,
			ContextCompileMs:          0,
			DiffFiles:                 len(captured.deltaDiff.Files),
			DiffAddedLines:            captured.deltaDiff.TotalAdded,
			DiffDeletedLines:          captured.deltaDiff.TotalDeleted,
			SkippedLargeOrBinaryCount: len(captured.skipped),
			ResolvedSpecFound:         state.ResolvedSpecPath != "",
		})
		return out, nil
	}

	endedAt := nowFn().UTC()
	state.UpdatedAt = endedAt
	return persistReplyOutcome(ctx, stateRoot, root, rec, opts.Orchestrator, state, cfg.KeepRunnerSessions, &captured, nextRound, endedAt, abortClass)
}

func persistReplyOutcome(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root string,
	rec *telemetry.Recorder,
	orch protocol.ReviewOrchestrator,
	state *State,
	keepRunnerSessions bool,
	captured *replySnapshot,
	nextRound int,
	endedAt time.Time,
	abortClass *string,
) (protocol.SessionEnvelope, error) {
	var retired []string
	if state.SessionStatus == protocol.SessionStatusApproved {
		retired = state.DrainRunnerConversations(keepRunnerSessions)
	}
	if err := Save(stateRoot, state); err != nil {
		*abortClass = abortStateSaveFailed
		return protocol.SessionEnvelope{}, err
	}
	cleanOrchestratorConversations(ctx, orch, retired)

	rec.RecordRoundLifecycle(state.SessionID, nextRound, &telemetry.RoundLifecyclePayload{
		Phase:                     telemetry.PhaseReply,
		SnapshotMs:                captured.snapshotMs,
		ContextCompileMs:          0,
		DiffFiles:                 len(captured.deltaDiff.Files),
		DiffAddedLines:            captured.deltaDiff.TotalAdded,
		DiffDeletedLines:          captured.deltaDiff.TotalDeleted,
		SkippedLargeOrBinaryCount: len(captured.skipped),
		ResolvedSpecFound:         state.ResolvedSpecPath != "",
	})
	if state.SessionStatus == protocol.SessionStatusApproved {
		rec.RecordOutcome(BuildOutcome(state, endedAt))
	}

	out := ToEnvelope(state)
	out.Warnings = withLiveUnpromotedWarning(stateRoot, root, out.Warnings)
	return out, nil
}

type replySnapshot struct {
	treeSHA            string
	netPath            string
	netDiff            snapshot.DiffResult
	deltaDiff          snapshot.DiffResult
	spilloverDiff      snapshot.DiffResult
	spilloverPatchPath string
	batchOverview      string
	batchDigest        string
	skipped            []snapshot.SkippedFile
	snapshotMs         int64
}

func captureReplySnapshot(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root string,
	state *State,
	nextRound int,
	maxUntrackedBytes int64,
	nowFn func() time.Time,
) (replySnapshot, string, error) {
	prevTreeSHA := previousTreeSHA(state)
	sessionDir := Dir(stateRoot, state.SessionID)
	snapStart := nowFn()
	snap, err := snapshot.Capture(ctx, snapshot.CaptureOptions{
		RepoRoot:              root,
		SessionDir:            sessionDir,
		MaxUntrackedFileBytes: maxUntrackedBytes,
	})
	if err != nil {
		return replySnapshot{}, abortSnapshotFailed, err
	}

	netDiff, err := snapshot.DiffTrees(ctx, root, state.BaseTreeSHA, snap.TreeSHA)
	if err != nil {
		return replySnapshot{}, abortDiffFailed, err
	}
	deltaDiff, err := snapshot.DiffTrees(ctx, root, prevTreeSHA, snap.TreeSHA)
	if err != nil {
		return replySnapshot{}, abortDiffFailed, err
	}
	snapshotMs := elapsedMs(nowFn().Sub(snapStart))

	netPath, _, err := WritePatch(stateRoot, state.SessionID, nextRound, netDiff.Patch, deltaDiff.Patch)
	if err != nil {
		return replySnapshot{}, abortPatchWriteFailed, err
	}

	state.Round = nextRound
	state.TreeSHA = snap.TreeSHA
	state.RoundTreeSHAs = append(state.RoundTreeSHAs, snap.TreeSHA)
	state.CumulativeDeltaLines += deltaDiff.TotalChangedLines()
	state.SkippedFiles = snap.SkippedFiles
	if len(snap.SkippedFiles) > 0 {
		state.Warnings = append(state.Warnings, buildSkippedWarnings(snap.SkippedFiles)...)
	}

	return replySnapshot{
		treeSHA:    snap.TreeSHA,
		netPath:    netPath,
		netDiff:    netDiff,
		deltaDiff:  deltaDiff,
		skipped:    snap.SkippedFiles,
		snapshotMs: snapshotMs,
	}, "", nil
}

func runEligibleReplyRound(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root string,
	rec *telemetry.Recorder,
	opts *ReplyOptions,
	state *State,
	findingByID map[string]*protocol.Finding,
	preflight *preflightResult,
	captured *replySnapshot,
) (reasons []string, abortCode string, err error) {
	if opts.Orchestrator == nil {
		return nil, "reply_orchestrator_missing", errors.New("review orchestrator not configured")
	}
	var batchPhase protocol.BatchPhase
	if state.Batch != nil {
		batchPhase = state.Batch.Phase
	}
	findingTestTouched, testVerifyDiff := computeFindingTestTouched(ctx, root, state, findingByID, preflight.eligible, captured)
	res, err := opts.Orchestrator.ReplyRound(ctx, protocol.ReplyRoundRequest{
		RepoRoot:             root,
		SessionID:            state.SessionID,
		Round:                state.Round,
		BaseRef:              state.BaseRef,
		TreeSHA:              captured.treeSHA,
		NetDiff:              captured.netDiff.Patch,
		DeltaDiff:            captured.deltaDiff.Patch,
		PatchPath:            captured.netPath,
		SpilloverDiff:        captured.spilloverDiff.Patch,
		SpilloverPatchPath:   captured.spilloverPatchPath,
		Findings:             snapshotFindings(state.Findings),
		Responses:            preflight.eligible,
		ResumeToken:          state.ResumeToken,
		IsFinalCheck:         false,
		NoExecVerify:         state.NoExecVerify,
		TestVerifyDiff:       testVerifyDiff,
		FindingTestTouched:   findingTestTouched,
		BatchPhase:           batchPhase,
		GlobalChangeOverview: captured.batchOverview,
		PriorBatchesDigest:   captured.batchDigest,
	})
	if err != nil {
		return nil, "reply_round_failed", fmt.Errorf("round %d review: %w", state.Round, err)
	}

	mergeReplyMetadata(state, &res)
	updateReasons := applyFindingUpdates(
		stateRoot,
		state,
		findingByID,
		preflight.eligibleByID,
		preflight.blockedByPreflight,
		res.Output.FindingUpdates,
		opts.DraftCandidateFn,
	)
	scopeDiff := captured.deltaDiff
	if !captured.spilloverDiff.Empty {
		scopeDiff = snapshot.UnionDiffRanges(captured.deltaDiff, captured.spilloverDiff)
	}
	applyDeltaNewFindings(rec, state, scopeDiff, res.Output.DeltaNewFindings, true)
	return updateReasons, "", nil
}

type preflightResult struct {
	eligible           []protocol.FindingResponse
	eligibleByID       map[string]protocol.FindingResponse
	blockedByPreflight map[string]bool
	escalateReasons    []string
}

func indexFindings(findings []protocol.Finding) map[string]*protocol.Finding {
	m := make(map[string]*protocol.Finding, len(findings))
	for i := range findings {
		f := &findings[i]
		m[f.ID] = f
	}
	return m
}

func validateReplyCompleteness(findingByID map[string]*protocol.Finding, responses []protocol.FindingResponse) error {
	seen := make(map[string]bool, len(responses))
	for i := range responses {
		resp := &responses[i]
		if resp.FindingID == "" {
			return errors.New("reply response missing finding_id")
		}
		if !resp.Action.Valid() {
			return fmt.Errorf("invalid action %q for finding %s", resp.Action, resp.FindingID)
		}
		if seen[resp.FindingID] {
			return fmt.Errorf("duplicate response for finding %s", resp.FindingID)
		}
		f, exists := findingByID[resp.FindingID]
		if !exists {
			return fmt.Errorf("unknown finding_id %q", resp.FindingID)
		}
		if f.Severity != protocol.SeverityBlocking {
			return fmt.Errorf("finding %s is %s and does not accept reply responses", f.ID, f.Severity)
		}
		if f.Status != protocol.FindingStatusOpen && f.Status != protocol.FindingStatusPartial {
			return fmt.Errorf("finding %s is already %s and cannot accept reply responses", f.ID, f.Status)
		}
		seen[resp.FindingID] = true
	}

	var missing []string
	for id, f := range findingByID {
		if f.Severity == protocol.SeverityBlocking &&
			(f.Status == protocol.FindingStatusOpen || f.Status == protocol.FindingStatusPartial) &&
			!seen[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("missing responses for open blocking finding(s): %s", strings.Join(missing, ", "))
	}
	return nil
}

func applyPreflightGates(
	rec *telemetry.Recorder,
	sessionID string,
	round int,
	findingByID map[string]*protocol.Finding,
	responses []protocol.FindingResponse,
) preflightResult {
	out := preflightResult{
		eligible:           make([]protocol.FindingResponse, 0, len(responses)),
		eligibleByID:       make(map[string]protocol.FindingResponse, len(responses)),
		blockedByPreflight: make(map[string]bool),
	}

	for i := range responses {
		resp := responses[i]
		f := findingByID[resp.FindingID]
		if f == nil {
			continue
		}
		switch resp.Action {
		case protocol.ReplyActionEscalate:
			f.Status = protocol.FindingStatusEscalated
			note := "author requested escalation"
			if trimmed := strings.TrimSpace(resp.Summary); trimmed != "" {
				note = "author requested escalation: " + trimmed
			}
			f.LastReviewerNote = &note
			out.blockedByPreflight[f.ID] = true
			out.escalateReasons = append(out.escalateReasons, f.ID+": author requested escalation")
		case protocol.ReplyActionFix:
			if f.RequiresVerification && !hasVerificationEvidence(resp.Verification) {
				f.Status = protocol.FindingStatusPartial
				note := "missing verification evidence"
				f.LastReviewerNote = &note
				f.StalledFixCount++
				out.blockedByPreflight[f.ID] = true
				rec.RecordGuardrail(sessionID, round, telemetry.GuardrailPayload{
					Guardrail: telemetry.GuardrailMissingVerificationEvidence,
					FindingID: f.ID,
					Count:     1,
				})
				continue
			}
			out.eligible = append(out.eligible, resp)
			out.eligibleByID[f.ID] = resp
		case protocol.ReplyActionRebut:
			if !hasNonEmptyEvidenceRef(resp.EvidenceRefs) {
				note := "empty rebuttal rejected: evidence_refs required"
				f.LastReviewerNote = &note
				f.RebuttalRejectCount++
				out.blockedByPreflight[f.ID] = true
				rec.RecordGuardrail(sessionID, round, telemetry.GuardrailPayload{
					Guardrail: telemetry.GuardrailEmptyRebuttalRejected,
					FindingID: f.ID,
					Count:     1,
				})
				continue
			}
			out.eligible = append(out.eligible, resp)
			out.eligibleByID[f.ID] = resp
		}
	}
	return out
}

func hasVerificationEvidence(v *protocol.VerificationEvidence) bool {
	if v == nil {
		return false
	}
	hasCmdAndOut := strings.TrimSpace(v.Command) != "" && strings.TrimSpace(v.OutputSummary) != ""
	hasReason := strings.TrimSpace(v.UnverifiedReason) != ""
	return hasCmdAndOut || hasReason
}

func hasNonEmptyEvidenceRef(refs []string) bool {
	for _, ref := range refs {
		if strings.TrimSpace(ref) != "" {
			return true
		}
	}
	return false
}

func computeFindingTestTouched(
	ctx context.Context,
	repoRoot string,
	state *State,
	findingByID map[string]*protocol.Finding,
	eligible []protocol.FindingResponse,
	captured *replySnapshot,
) (touched map[string]bool, verifyDiff string) {
	baseDelta := captured.deltaDiff.Patch
	if strings.TrimSpace(captured.spilloverDiff.Patch) != "" {
		baseDelta += "\n" + captured.spilloverDiff.Patch
	}
	verifyDiff = baseDelta
	touched = make(map[string]bool, len(eligible))
	touchedByOpenRound := make(map[int]bool)
	earliestOpenRound := 0
	earliestCumDiff := ""

	for i := range eligible {
		resp := &eligible[i]
		if resp.Action != protocol.ReplyActionFix {
			continue
		}
		f := findingByID[resp.FindingID]
		if f == nil {
			continue
		}
		lvl, _ := protocol.NormalizeVerification(f.VerificationLevel, f.RequiresVerification)
		if lvl == protocol.VerificationLevelNone {
			continue
		}
		openRound := max(1, f.OpenedRound)
		// Compute cumulative diff since the finding opened so Round 2 tests survive into Round 3.
		if t, ok := touchedByOpenRound[openRound]; ok {
			touched[f.ID] = t
			continue
		}
		cumDiff := resolveFindingCumDiff(ctx, repoRoot, state, openRound, captured.treeSHA, baseDelta)
		isTouched := verify.DiffTouchesTests(cumDiff)
		touchedByOpenRound[openRound] = isTouched
		touched[f.ID] = isTouched
		if openRound < state.Round-1 && cumDiff != "" && (earliestOpenRound == 0 || openRound < earliestOpenRound) {
			earliestOpenRound = openRound
			earliestCumDiff = cumDiff
		}
	}
	if earliestCumDiff != "" {
		verifyDiff = earliestCumDiff
	}
	return touched, verifyDiff
}

func resolveFindingCumDiff(
	ctx context.Context,
	repoRoot string,
	state *State,
	openRound int,
	curTreeSHA, baseDelta string,
) string {
	if openRound >= state.Round-1 || openRound-1 >= len(state.RoundTreeSHAs) {
		return baseDelta
	}
	openTree := state.RoundTreeSHAs[openRound-1]
	if openTree == "" {
		return baseDelta
	}
	if openTree == curTreeSHA {
		return ""
	}
	d, err := snapshot.DiffTrees(ctx, repoRoot, openTree, curTreeSHA)
	if err != nil {
		state.Warnings = append(state.Warnings, protocol.Warning{
			Code:    "cumulative_diff_unavailable",
			Message: fmt.Sprintf("failed to compute cumulative diff from round %d snapshot %s: %v", openRound, openTree, err),
		})
		return baseDelta
	}
	return d.Patch
}

func applyFindingUpdates(
	stateRoot *statefs.RepoRoot,
	state *State,
	findingByID map[string]*protocol.Finding,
	eligibleByID map[string]protocol.FindingResponse,
	blockedByPreflight map[string]bool,
	updates []protocol.LeadFindingUpdate,
	draftFn DraftCandidateFn,
) []string {
	var escalateReasons []string
	for i := range updates {
		upd := &updates[i]
		f, exists := findingByID[upd.FindingID]
		if !exists || blockedByPreflight[f.ID] {
			continue
		}

		resp, isEligible := eligibleByID[f.ID]
		if !isEligible {
			// Detect regression from a previously closed blocking finding back to open/partial.
			if f.Severity == protocol.SeverityBlocking &&
				f.Status.IsClosed() &&
				(upd.NextStatus == protocol.FindingStatusOpen || upd.NextStatus == protocol.FindingStatusPartial) {
				f.Status = upd.NextStatus
				f.StalledFixCount++
				setReviewerNote(f, upd.ReviewerNote)
			}
			continue
		}

		setReviewerNote(f, upd.ReviewerNote)
		switch resp.Action {
		case protocol.ReplyActionRebut:
			reasons := applyRebutUpdate(stateRoot, state, f, upd, draftFn)
			escalateReasons = append(escalateReasons, reasons...)
		case protocol.ReplyActionFix:
			reasons := applyFixUpdate(f, upd)
			escalateReasons = append(escalateReasons, reasons...)
		case protocol.ReplyActionEscalate:
			// Already processed during pre-flight gating.
		}
	}
	return escalateReasons
}

func applyRebutUpdate(
	stateRoot *statefs.RepoRoot,
	state *State,
	f *protocol.Finding,
	upd *protocol.LeadFindingUpdate,
	draftFn DraftCandidateFn,
) []string {
	if upd.NextStatus == protocol.FindingStatusRebuttalAccepted {
		f.Status = protocol.FindingStatusRebuttalAccepted
		if upd.NominatePrecedent != nil && draftFn != nil {
			cand, err := draftFn(stateRoot, *upd.NominatePrecedent, f.ID, state.SessionID)
			if err != nil {
				state.Warnings = append(state.Warnings, protocol.Warning{
					Code:    "candidate_draft_failed",
					Message: fmt.Sprintf("failed to draft candidate precedent for %s: %v", f.ID, err),
				})
			} else {
				state.CandidatePrecedents = append(state.CandidatePrecedents, cand)
			}
		}
		return nil
	}

	f.RebuttalRejectCount++
	switch upd.NextStatus {
	case protocol.FindingStatusOpen, protocol.FindingStatusPartial:
		f.Status = upd.NextStatus
	case protocol.FindingStatusEscalated:
		f.Status = protocol.FindingStatusEscalated
		return []string{f.ID + ": escalated by reviewer during rebuttal review"}
	case protocol.FindingStatusFixed,
		protocol.FindingStatusRebuttalAccepted,
		protocol.FindingStatusOverruled,
		protocol.FindingStatusExempted:
		// Keep open/partial on non-accepted rebuttal status mismatch.
	}
	return nil
}

func applyFixUpdate(f *protocol.Finding, upd *protocol.LeadFindingUpdate) []string {
	switch upd.NextStatus {
	case protocol.FindingStatusFixed:
		f.Status = protocol.FindingStatusFixed
	case protocol.FindingStatusOpen, protocol.FindingStatusPartial:
		f.Status = upd.NextStatus
		f.StalledFixCount++
	case protocol.FindingStatusEscalated:
		f.Status = protocol.FindingStatusEscalated
		return []string{f.ID + ": escalated by reviewer during fix review"}
	case protocol.FindingStatusRebuttalAccepted,
		protocol.FindingStatusOverruled,
		protocol.FindingStatusExempted:
		// A fix response cannot be closed as rebuttal_accepted/overruled/exempted; treat as no progress.
		f.StalledFixCount++
	}
	return nil
}

func setReviewerNote(f *protocol.Finding, note string) {
	if note == "" {
		return
	}
	copied := note
	f.LastReviewerNote = &copied
}

func applyDeltaNewFindings(
	rec *telemetry.Recorder,
	state *State,
	deltaDiff snapshot.DiffResult,
	raw []protocol.LeadDeltaFinding,
	enforceScopeLock bool,
) {
	for i := range raw {
		df := &raw[i]
		severity := df.Severity
		if !severity.Valid() {
			severity = protocol.SeverityAdvisory
		}
		if enforceScopeLock && !df.IsDownstreamBreakage {
			ranges := deltaDiff.RangesForFile(df.File)
			if !rangesOverlap(df.StartLine, df.EndLine, ranges) {
				rec.RecordGuardrail(state.SessionID, state.Round, telemetry.GuardrailPayload{
					Guardrail: telemetry.GuardrailDeltaScopeLockFiltered,
					Count:     1,
				})
				continue
			}
		}
		lenses := df.Lenses
		if lenses == nil {
			lenses = []string{}
		}
		lvl, reqVerify := protocol.NormalizeVerification(df.VerificationLevel, df.RequiresVerification)
		state.Findings = append(state.Findings, protocol.Finding{
			ID:                   FormatFindingID(state.NextFindingSeq),
			Severity:             severity,
			Status:               protocol.FindingStatusOpen,
			Lenses:               lenses,
			File:                 df.File,
			StartLine:            df.StartLine,
			EndLine:              df.EndLine,
			Title:                df.Title,
			Summary:              df.Summary,
			Evidence:             df.Evidence,
			RuleOrSpecRef:        df.RuleOrSpecRef,
			RequiresVerification: reqVerify,
			VerificationLevel:    lvl,
			OpenedRound:          max(1, state.Round),
		})
		state.NextFindingSeq++
	}
}

func rangesOverlap(startLine, endLine int, ranges []snapshot.LineRange) bool {
	if len(ranges) == 0 || (startLine <= 0 && endLine <= 0) {
		return false
	}
	if startLine <= 0 {
		startLine = endLine
	}
	if endLine <= 0 || endLine < startLine {
		endLine = startLine
	}
	for _, r := range ranges {
		if startLine <= r.End && endLine >= r.Start {
			return true
		}
	}
	return false
}

func maybeRunHeavyRewriteSweep(
	ctx context.Context,
	rec *telemetry.Recorder,
	opts *ReplyOptions,
	state *State,
	cfg *config.SessionConfig,
	netDiff, deltaDiff *snapshot.DiffResult,
) error {
	counts := ComputeCounts(state.Findings)
	if counts.BlockingOpen != 0 || counts.BlockingEscalated != 0 || state.FinalCheckDone {
		return nil
	}
	if state.Round1NetLines <= 0 || cfg.HeavyRewriteRatio <= 0 {
		return nil
	}
	ratio := float64(state.CumulativeDeltaLines) / float64(state.Round1NetLines)
	if ratio <= cfg.HeavyRewriteRatio {
		return nil
	}

	rec.RecordGuardrail(state.SessionID, state.Round, telemetry.GuardrailPayload{
		Guardrail: telemetry.GuardrailHeavyRewriteFinalSweep,
		Count:     1,
	})
	state.FinalCheckDone = true

	if opts.Orchestrator == nil {
		return errors.New("review orchestrator not configured for final sweep")
	}

	finalRes, err := opts.Orchestrator.ReplyRound(ctx, protocol.ReplyRoundRequest{
		RepoRoot:       filepath.Clean(opts.RepoRoot),
		SessionID:      state.SessionID,
		Round:          state.Round,
		BaseRef:        state.BaseRef,
		TreeSHA:        state.TreeSHA,
		NetDiff:        netDiff.Patch,
		DeltaDiff:      deltaDiff.Patch,
		Findings:       snapshotFindings(state.Findings),
		Responses:      []protocol.FindingResponse{},
		ResumeToken:    state.ResumeToken,
		IsFinalCheck:   true,
		NoExecVerify:   state.NoExecVerify,
		TestVerifyDiff: netDiff.Patch,
	})
	if err != nil {
		return fmt.Errorf("heavy-rewrite final sweep: %w", err)
	}

	mergeReplyMetadata(state, &finalRes)
	// Final sweep reviews the entire latest NetDiff, so skip Delta Scope Lock.
	applyDeltaNewFindings(rec, state, *deltaDiff, finalRes.Output.DeltaNewFindings, false)
	return nil
}

func applyStallBreaker(
	rec *telemetry.Recorder,
	state *State,
	round int,
	cfg *config.SessionConfig,
) []string {
	var reasons []string
	for i := range state.Findings {
		f := &state.Findings[i]
		if f.Severity != protocol.SeverityBlocking {
			continue
		}
		if f.Status != protocol.FindingStatusOpen && f.Status != protocol.FindingStatusPartial {
			continue
		}
		if cfg.RebuttalRejectLimit > 0 && f.RebuttalRejectCount >= cfg.RebuttalRejectLimit {
			f.Status = protocol.FindingStatusEscalated
			reasons = append(reasons, fmt.Sprintf("%s: rebuttal rejected %d time(s) (limit %d)", f.ID, f.RebuttalRejectCount, cfg.RebuttalRejectLimit))
			rec.RecordGuardrail(state.SessionID, round, telemetry.GuardrailPayload{
				Guardrail: telemetry.GuardrailStallRebuttalEscalated,
				FindingID: f.ID,
				Count:     1,
			})
			continue
		}
		if cfg.StalledFixLimit > 0 && f.StalledFixCount >= cfg.StalledFixLimit {
			f.Status = protocol.FindingStatusEscalated
			reasons = append(reasons, fmt.Sprintf("%s: fix stalled %d time(s) (limit %d)", f.ID, f.StalledFixCount, cfg.StalledFixLimit))
			rec.RecordGuardrail(state.SessionID, round, telemetry.GuardrailPayload{
				Guardrail: telemetry.GuardrailStallFixEscalated,
				FindingID: f.ID,
				Count:     1,
			})
		}
	}

	if cfg.MaxRounds > 0 && round >= cfg.MaxRounds {
		remaining := 0
		for i := range state.Findings {
			f := &state.Findings[i]
			if f.Severity == protocol.SeverityBlocking &&
				(f.Status == protocol.FindingStatusOpen || f.Status == protocol.FindingStatusPartial) {
				f.Status = protocol.FindingStatusEscalated
				remaining++
			}
		}
		if remaining > 0 {
			reasons = append(reasons, fmt.Sprintf("max rounds reached (%d/%d) with %d open blocking Finding(s)", round, cfg.MaxRounds, remaining))
			rec.RecordGuardrail(state.SessionID, round, telemetry.GuardrailPayload{
				Guardrail: telemetry.GuardrailMaxRoundsEscalated,
				Count:     remaining,
			})
		}
	}
	return reasons
}

func finalizeReplyState(state *State, escalateReasons []string) {
	counts := ComputeCounts(state.Findings)
	switch {
	case counts.BlockingEscalated > 0:
		state.SessionStatus = protocol.SessionStatusEscalated
		state.ExitCode = protocol.ExitEscalated
		reason := strings.Join(escalateReasons, "; ")
		if reason == "" {
			reason = fmt.Sprintf("%d blocking Finding(s) escalated", counts.BlockingEscalated)
		}
		state.EscalationReason = &reason
		state.NextActionHint = fmt.Sprintf("Session escalated (%d finding(s)); stop automatic replies and ask a human to run 'cr resolve %s'.", counts.BlockingEscalated, state.SessionID)
	case counts.BlockingOpen > 0:
		state.SessionStatus = protocol.SessionStatusActive
		state.ExitCode = protocol.ExitChangesRequested
		state.EscalationReason = nil
		state.NextActionHint = fmt.Sprintf("Fix %d open blocking Finding(s) and submit verification output or evidence-backed Rebuttal via 'cr reply %s --input <payload>'.", counts.BlockingOpen, state.SessionID)
	default:
		state.SessionStatus = protocol.SessionStatusApproved
		state.ExitCode = protocol.ExitApproved
		state.EscalationReason = nil
		state.NextActionHint = approvedNextActionHint
	}
}

func mergeReplyMetadata(state *State, res *protocol.ReplyRoundResult) {
	state.RecordResumeToken(res.ResumeToken)
	state.LensRuns = append(state.LensRuns, res.LensRuns...)
	state.Warnings = append(state.Warnings, res.Warnings...)
	state.SuppressedByPrecedent = append(state.SuppressedByPrecedent, res.Output.SuppressedByPrecedent...)
}

func previousTreeSHA(state *State) string {
	if n := len(state.RoundTreeSHAs); n > 0 {
		return state.RoundTreeSHAs[n-1]
	}
	return state.TreeSHA
}

func snapshotFindings(findings []protocol.Finding) []protocol.Finding {
	copied := make([]protocol.Finding, len(findings))
	copy(copied, findings)
	return copied
}

func resolveFindingAttribution(f *protocol.Finding) telemetry.FindingResolution {
	if f.Severity == protocol.SeverityAdvisory {
		return telemetry.ResolutionAdvisoryInformational
	}
	switch f.Status {
	case protocol.FindingStatusFixed:
		if f.HumanGuidance != nil && *f.HumanGuidance != "" {
			return telemetry.ResolutionUpheldThenFixed
		}
		return telemetry.ResolutionFixed
	case protocol.FindingStatusRebuttalAccepted:
		return telemetry.ResolutionRebuttalAccepted
	case protocol.FindingStatusOverruled:
		return telemetry.ResolutionOverruled
	case protocol.FindingStatusExempted:
		return telemetry.ResolutionExempted
	case protocol.FindingStatusOpen,
		protocol.FindingStatusPartial,
		protocol.FindingStatusEscalated:
		return telemetry.ResolutionOpenAborted
	default:
		return telemetry.ResolutionOpenAborted
	}
}

func elapsedMs(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return d.Milliseconds()
}

func replyPendingBatchAdvance(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root string,
	rec *telemetry.Recorder,
	opts *ReplyOptions,
	state *State,
	cfg *config.SessionConfig,
	nowFn func() time.Time,
	abortClass *string,
) (protocol.SessionEnvelope, error) {
	now := nowFn().UTC()
	cov, covWarns := LoadBatchCoverage(stateRoot, now)
	state.Warnings = append(state.Warnings, covWarns...)
	snap, baseBlobs, curBlobs, err := captureBatchBlobs(ctx, stateRoot, root, state.SessionID, state.BaseTreeSHA, cfg.MaxUntrackedFileBytes)
	if err != nil {
		*abortClass = abortSnapshotFailed
		return protocol.SessionEnvelope{}, err
	}
	recCov, recWarns, err := ReconcileCoverage(ctx, root, &cov, baseBlobs, curBlobs)
	if err != nil {
		*abortClass = abortDiffFailed
		return protocol.SessionEnvelope{}, err
	}
	state.Warnings = append(state.Warnings, recWarns...)

	if state.Batch.Phase == protocol.BatchPhaseHolisticFinal && len(recCov.Pending) == 0 {
		out, cErr := completeBatchSession(ctx, stateRoot, root, rec, opts.Orchestrator, state, &cov, cfg.KeepRunnerSessions, recCov.TotalChangedFiles, now)
		if cErr != nil {
			*abortClass = abortStateSaveFailed
		}
		return out, cErr
	}

	out, err := advanceBatchAndBuildEnvelope(ctx, stateRoot, root, rec, opts, state, &cov, cfg, nowFn, &snap, baseBlobs, curBlobs)
	if err != nil {
		*abortClass = "batch_advance_failed"
	}
	return out, err
}

func completeBatchSession(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root string,
	rec *telemetry.Recorder,
	orch protocol.ReviewOrchestrator,
	state *State,
	cov *BatchCoverage,
	keepRunnerSessions bool,
	totalFiles int,
	now time.Time,
) (protocol.SessionEnvelope, error) {
	if err := persistAndCleanBatchComplete(ctx, stateRoot, orch, state, cov, keepRunnerSessions, totalFiles, now, nil); err != nil {
		return protocol.SessionEnvelope{}, err
	}
	rec.RecordOutcome(BuildOutcome(state, now))
	out := ToEnvelope(state)
	out.Warnings = withLiveUnpromotedWarning(stateRoot, root, out.Warnings)
	return out, nil
}

func advanceBatchAndBuildEnvelope(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root string,
	rec *telemetry.Recorder,
	opts *ReplyOptions,
	state *State,
	cov *BatchCoverage,
	cfg *config.SessionConfig,
	nowFn func() time.Time,
	initialSnap *snapshot.Snapshot,
	initialBase, initialCur map[string]string,
) (protocol.SessionEnvelope, error) {
	if err := runBatchAdvanceLoop(ctx, &batchLoopParams{
		stateRoot:   stateRoot,
		repoRoot:    root,
		state:       state,
		cov:         cov,
		cfg:         cfg,
		orch:        opts.Orchestrator,
		stderr:      opts.Stderr,
		nowFn:       nowFn,
		initialSnap: initialSnap,
		initialBase: initialBase,
		initialCur:  initialCur,
	}); err != nil {
		return protocol.SessionEnvelope{}, err
	}
	if state.SessionStatus == protocol.SessionStatusApproved {
		rec.RecordOutcome(BuildOutcome(state, nowFn().UTC()))
	}
	out := ToEnvelope(state)
	out.Warnings = withLiveUnpromotedWarning(stateRoot, root, out.Warnings)
	return out, nil
}

type batchReplyContext struct {
	cov            BatchCoverage
	baseBlobs      map[string]string
	curBlobs       map[string]string
	spilloverPaths []string
	spilloverLines int
}

func prepareBatchReplyContext(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root string,
	state *State,
	cfg *config.SessionConfig,
	captured *replySnapshot,
	nextRound int,
	nowFn func() time.Time,
) (bctx batchReplyContext, abortCode string, err error) {
	if !isBatchActive(state) {
		return bctx, "", nil
	}
	var covWarns []protocol.Warning
	bctx.cov, covWarns = LoadBatchCoverage(stateRoot, nowFn())
	state.Warnings = append(state.Warnings, covWarns...)
	bctx.baseBlobs, err = snapshot.TreeBlobs(ctx, root, state.BaseTreeSHA)
	if err != nil {
		return bctx, abortDiffFailed, err
	}
	bctx.curBlobs, err = snapshot.TreeBlobs(ctx, root, captured.treeSHA)
	if err != nil {
		return bctx, abortDiffFailed, err
	}
	// Run ReconcileCoverage before computeSpillover so GC-pruned blobs reset gracefully.
	recCov, recWarns, recErr := ReconcileCoverageWithTreeDiff(ctx, root, &bctx.cov, bctx.baseBlobs, bctx.curBlobs, &captured.netDiff)
	if recErr != nil {
		return bctx, abortDiffFailed, recErr
	}
	state.Warnings = append(state.Warnings, recWarns...)

	var spilloverDiff snapshot.DiffResult
	bctx.spilloverPaths, spilloverDiff, err = computeSpillover(ctx, root, state, &bctx.cov, bctx.curBlobs)
	if err != nil {
		return bctx, abortDiffFailed, err
	}
	bctx.spilloverLines = spilloverDiff.TotalChangedLines()
	// Only expose spillover inline & to Delta Scope Lock when within the inline cap.
	if len(bctx.spilloverPaths) > 0 && bctx.spilloverLines <= cfg.BatchSpilloverInlineMaxLines {
		captured.spilloverDiff = spilloverDiff
		captured.spilloverPatchPath, err = WriteBatchPatch(stateRoot, state.SessionID, nextRound, "spillover", spilloverDiff.Patch)
		if err != nil {
			return bctx, abortPatchWriteFailed, err
		}
	}

	cleanPaths, pendingByPath := buildBatchSnapshotMaps(&recCov)
	bfSet := make(map[string]bool, len(state.Batch.BatchFiles))
	batchDirs := make([]string, 0, len(state.Batch.BatchFiles))
	for _, p := range state.Batch.BatchFiles {
		bfSet[p] = true
		batchDirs = append(batchDirs, path.Dir(p))
	}
	var overviewPlan *BatchPlan
	if len(cleanPaths)+len(pendingByPath) > 40 {
		p := BuildFullPackageGraph(root, cleanPaths, pendingByPath)
		overviewPlan = &p
	}
	captured.batchOverview = FormatGlobalChangeOverview(overviewPlan, bfSet, cleanPaths, pendingByPath)
	captured.batchDigest = FormatPriorBatchesDigest(bctx.cov.PriorDigestItems, batchDirs)
	return bctx, "", nil
}

func tryApproveHolisticFinal(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root string,
	rec *telemetry.Recorder,
	orch protocol.ReviewOrchestrator,
	state *State,
	cov *BatchCoverage,
	keepRunnerSessions bool,
	baseBlobs, curBlobs map[string]string,
	now time.Time,
) (protocol.SessionEnvelope, bool, error) {
	recCov, recWarns, err := ReconcileCoverage(ctx, root, cov, baseBlobs, curBlobs)
	if err != nil {
		return protocol.SessionEnvelope{}, false, err
	}
	state.Warnings = append(state.Warnings, recWarns...)
	if len(recCov.Pending) > 0 {
		return protocol.SessionEnvelope{}, false, nil
	}
	out, err := completeBatchSession(ctx, stateRoot, root, rec, orch, state, cov, keepRunnerSessions, recCov.TotalChangedFiles, now)
	if err != nil {
		return protocol.SessionEnvelope{}, false, err
	}
	return out, true, nil
}

func finalizeClearedBatchReply(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root string,
	rec *telemetry.Recorder,
	opts *ReplyOptions,
	state *State,
	cov *BatchCoverage,
	cfg *config.SessionConfig,
	baseBlobs, curBlobs map[string]string,
	spilloverPaths []string,
	spilloverLines int,
	nowFn func() time.Time,
) (protocol.SessionEnvelope, error) {
	now := nowFn().UTC()
	advanceFilesToCurBlobs(cov, state.Batch.BatchFiles, baseBlobs, curBlobs, state.BatchArchBlobs)
	inlineOK := spilloverLines <= cfg.BatchSpilloverInlineMaxLines
	if inlineOK {
		advanceFilesToCurBlobs(cov, spilloverPaths, baseBlobs, curBlobs, nil)
	}
	recordDigestFromFindings(cov, state, nil, baseBlobs)
	if state.Batch.Phase == protocol.BatchPhasePackageBatch {
		recordArchDigestFromFindings(cov, state, baseBlobs)
	}

	if state.Batch.Phase == protocol.BatchPhaseHolisticFinal && inlineOK {
		if out, done, err := tryApproveHolisticFinal(ctx, stateRoot, root, rec, opts.Orchestrator, state, cov, cfg.KeepRunnerSessions, baseBlobs, curBlobs, now); err != nil || done {
			return out, err
		}
	}

	cov.HolisticFinalDone = false
	retired := state.RetireResumeToken(cfg.KeepRunnerSessions)
	state.Batch.PendingAdvance = true
	state.Batch.RoundsWithoutBatchAdvance = 0
	state.SessionStatus = protocol.SessionStatusActive
	state.ExitCode = protocol.ExitChangesRequested
	state.NextActionHint = pendingAdvanceHint(state.SessionID)
	if err := persistBatchCheckpoint(stateRoot, state, cov, now, nil); err != nil {
		return protocol.SessionEnvelope{}, err
	}
	cleanOrchestratorConversations(ctx, opts.Orchestrator, retired)
	writeHeartbeat(opts.Stderr, fmt.Sprintf("[batch %d/%d approved; advancing]", state.Batch.BatchIndex, state.Batch.TotalBatchesEstimated))
	return advanceBatchAndBuildEnvelope(ctx, stateRoot, root, rec, opts, state, cov, cfg, nowFn, nil, nil, nil)
}
