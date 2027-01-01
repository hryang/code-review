package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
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

	metrics := telemetry.ComputeOutcomeMetrics(state.Findings)
	nearPairs := metrics.NearDuplicatePairs
	nearRate := metrics.NearDuplicateRate
	archCrossRate := metrics.ArchCrossBoundaryRate
	lateBlocking := metrics.LateBlockingFindings
	return &telemetry.Outcome{
		SchemaVersion:              protocol.SchemaVersion,
		SessionID:                  state.SessionID,
		EndedAt:                    endedUTC.Format(time.RFC3339Nano),
		FinalStatus:                state.SessionStatus,
		TotalRounds:                state.Round,
		TotalDurationMs:            totalDurationMs,
		TotalInputTokens:           state.CumulativeInputTokens,
		TotalOutputTokens:          state.CumulativeOutputTokens,
		CandidatePrecedentsDrafted: len(state.CandidatePrecedents),
		Findings:                   findings,
		PrecedentHits:              hits,
		NearDuplicatePairs:         &nearPairs,
		NearDuplicateRate:          &nearRate,
		ArchCrossBoundaryRate:      &archCrossRate,
		LateBlockingFindings:       &lateBlocking,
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

	findingByID := indexFindings(state.Findings)
	if valErr := validateReplyCompleteness(findingByID, opts.Payload.Responses); valErr != nil {
		return protocol.SessionEnvelope{}, valErr
	}

	return executeReplyRound(ctx, stateRoot, root, rec, opts, state, &cfg, findingByID, nextRound, nowFn, &abortClass)
}

func executeReplyRound(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root string,
	rec *telemetry.Recorder,
	opts *ReplyOptions,
	state *State,
	cfg *config.Config,
	findingByID map[string]*protocol.Finding,
	nextRound int,
	nowFn func() time.Time,
	abortClass *string,
) (protocol.SessionEnvelope, error) {
	priorInputTokens, priorOutputTokens := state.CumulativeInputTokens, state.CumulativeOutputTokens
	preflight := applyPreflightGates(rec, state.SessionID, nextRound, findingByID, opts.Payload.Responses)

	captured, abortCode, err := captureReplySnapshot(ctx, stateRoot, root, state, nextRound, cfg.Session.MaxUntrackedFileBytes, nowFn)
	if err != nil {
		*abortClass = abortCode
		return protocol.SessionEnvelope{}, err
	}
	specDelta, specWarnings := detectSpecDelta(ctx, root, state, captured.prevTreeSHA, captured.treeSHA, captured.deltaDiff, cfg)
	captured.specDelta = specDelta
	state.Warnings = append(state.Warnings, specWarnings...)
	applySpecDeltaToState(state, specDelta)

	escalateReasons := append([]string(nil), preflight.escalateReasons...)
	budgetExceeded := false
	verificationOnly := false
	if len(preflight.eligible) > 0 || state.PendingEmpiricalFailure {
		zeroDelta := len(captured.deltaDiff.Files) == 0 && strings.TrimSpace(captured.deltaDiff.Patch) == ""
		verificationOnly = len(preflight.eligible) == 0 && state.PendingEmpiricalFailure && zeroDelta
		updateReasons, exceeded, replyAbort, replyErr := runEligibleReplyRound(ctx, stateRoot, root, rec, opts, state, cfg, findingByID, &preflight, &captured, verificationOnly)
		if replyErr != nil {
			if persistErr := persistConsumedTokensOnError(stateRoot, state, priorInputTokens, priorOutputTokens); persistErr != nil {
				*abortClass = replyAbort
				return protocol.SessionEnvelope{}, fmt.Errorf("%w (persist consumed tokens: %w)", replyErr, persistErr)
			}
			*abortClass = replyAbort
			return protocol.SessionEnvelope{}, replyErr
		}
		budgetExceeded = exceeded
		escalateReasons = append(escalateReasons, updateReasons...)
	}

	if !budgetExceeded && !verificationOnly {
		var sweepExceeded bool
		if sweepExceeded, err = maybeRunHeavyRewriteSweep(ctx, rec, opts, state, &cfg.Session, &captured, &captured.netDiff, &captured.deltaDiff, captured.netPath); err != nil {
			if persistErr := persistConsumedTokensOnError(stateRoot, state, priorInputTokens, priorOutputTokens); persistErr != nil {
				*abortClass = "final_check_failed"
				return protocol.SessionEnvelope{}, fmt.Errorf("%w (persist consumed tokens: %w)", err, persistErr)
			}
			*abortClass = "final_check_failed"
			return protocol.SessionEnvelope{}, err
		}
		budgetExceeded = sweepExceeded
	}

	stallReasons := applyStallBreaker(rec, state, nextRound, &cfg.Session)
	escalateReasons = append(escalateReasons, stallReasons...)

	finalizeReplyState(state, escalateReasons, cfg.Session.StalledFixLimit)
	if (budgetExceeded || (cfg.Session.MaxInputTokens > 0 && state.BudgetInputTokens() > cfg.Session.MaxInputTokens)) && state.SessionStatus != protocol.SessionStatusApproved {
		applyTokenBudgetEscalation(state, cfg.Session.MaxInputTokens)
	}

	endedAt := nowFn().UTC()
	state.UpdatedAt = endedAt
	return persistReplyOutcome(ctx, stateRoot, root, rec, opts.Orchestrator, state, cfg.Session.KeepRunnerSessions, &captured, nextRound, endedAt, abortClass)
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
		ResolvedSpecFound:         len(EffectiveResolvedSpecPaths(state.ResolvedSpecPath, state.ResolvedSpecPaths)) > 0,
	})
	if state.SessionStatus == protocol.SessionStatusApproved {
		rec.RecordOutcome(BuildOutcome(state, endedAt))
	}

	out := ToEnvelope(state)
	out.Warnings = withLiveUnpromotedWarning(stateRoot, root, out.Warnings)
	return out, nil
}

type replySnapshot struct {
	treeSHA         string
	prevTreeSHA     string
	netPath         string
	netDiff         snapshot.DiffResult
	deltaDiff       snapshot.DiffResult
	skipped         []snapshot.SkippedFile
	snapshotMs      int64
	specDelta       *specDeltaInfo
	specRerunReport string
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
	state.FilesChangedAfterRound1 = appendUniquePaths(state.FilesChangedAfterRound1, deltaDiff.ChangedPaths())
	state.CumulativeDeltaLines += deltaDiff.TotalChangedLines()
	state.SkippedFiles = snap.SkippedFiles
	if len(snap.SkippedFiles) > 0 {
		state.Warnings = append(state.Warnings, buildSkippedWarnings(snap.SkippedFiles)...)
	}

	return replySnapshot{
		treeSHA:     snap.TreeSHA,
		prevTreeSHA: prevTreeSHA,
		netPath:     netPath,
		netDiff:     netDiff,
		deltaDiff:   deltaDiff,
		skipped:     snap.SkippedFiles,
		snapshotMs:  snapshotMs,
	}, "", nil
}

func runEligibleReplyRound(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root string,
	rec *telemetry.Recorder,
	opts *ReplyOptions,
	state *State,
	cfg *config.Config,
	findingByID map[string]*protocol.Finding,
	preflight *preflightResult,
	captured *replySnapshot,
	verificationOnly bool,
) (reasons []string, budgetExceeded bool, abortCode string, err error) {
	if opts.Orchestrator == nil {
		return nil, false, "reply_orchestrator_missing", errors.New("review orchestrator not configured")
	}
	findingTestTouched, testVerifyDiff := computeFindingTestTouched(ctx, root, state, findingByID, preflight.eligible, captured)
	specPaths, rerunPaths, specDeltaPatch := specDeltaRequestFields(captured.specDelta, state)
	res, err := opts.Orchestrator.ReplyRound(ctx, protocol.ReplyRoundRequest{
		RepoRoot:                   root,
		SessionID:                  state.SessionID,
		Round:                      state.Round,
		BaseRef:                    state.BaseRef,
		TreeSHA:                    captured.treeSHA,
		NetDiff:                    captured.netDiff.Patch,
		DeltaDiff:                  captured.deltaDiff.Patch,
		PatchPath:                  captured.netPath,
		ResolvedSpecPath:           state.ResolvedSpecPath,
		ResolvedSpecPaths:          specPaths,
		SpecRerunPaths:             rerunPaths,
		SpecDeltaDiff:              specDeltaPatch,
		Findings:                   snapshotFindings(state.Findings),
		Responses:                  preflight.eligible,
		ResumeToken:                "",
		IsFinalCheck:               false,
		NoExecVerify:               state.NoExecVerify,
		TestVerifyDiff:             testVerifyDiff,
		FindingTestTouched:         findingTestTouched,
		ForceEmpiricalVerification: state.PendingEmpiricalFailure,
		VerificationOnly:           verificationOnly,
		EmpiricalFailureTargets:    slices.Clone(state.EmpiricalFailureTargets),
		PriorInputTokens:           state.BudgetInputTokens(),
		MaxInputTokens:             cfg.Session.MaxInputTokens,
	})
	if err != nil {
		accumulateReplyTokens(state, &res)
		return nil, false, "reply_round_failed", fmt.Errorf("round %d review: %w", state.Round, err)
	}

	mergeReplyMetadata(state, &res)
	applyEmpiricalRoundState(state, &res, captured)
	captured.specRerunReport = res.SpecRerunReport
	updateReasons := applyFindingUpdates(
		stateRoot,
		state,
		findingByID,
		preflight.eligibleByID,
		preflight.blockedByPreflight,
		res.Output.FindingUpdates,
		opts.DraftCandidateFn,
	)
	applyDeltaNewFindings(rec, state, captured.deltaDiff, res.Output.DeltaNewFindings, true, captured.specDelta, nil)
	return updateReasons, res.BudgetExceeded, "", nil
}

func applyEmpiricalRoundState(state *State, res *protocol.ReplyRoundResult, captured *replySnapshot) {
	if state == nil || res == nil {
		return
	}
	if !res.EmpiricalVerificationPerformed {
		// A pending empirical failure must not deadlock on repeated
		// ReplyVerifySkipped outcomes (e.g. targets "unattributed" with no
		// changed files). Fail closed by advancing the strike counter so the
		// session eventually escalates instead of staying ACTIVE forever.
		if state.PendingEmpiricalFailure {
			applyEmpiricalFailureState(state, nil, captured)
		}
		return
	}
	if res.EmpiricalVerificationPassed && !res.EmpiricalFailure {
		state.PendingEmpiricalFailure = false
		state.EmpiricalFailureTargets = nil
		state.PendingEmpiricalFailureStrikes = 0
		return
	}
	if !res.EmpiricalFailure {
		// Environment-unavailable (or otherwise non-failing) verification
		// must not create pending empirical failures or increment strikes.
		return
	}
	applyEmpiricalFailureState(state, res, captured)
}

func applyEmpiricalFailureState(state *State, res *protocol.ReplyRoundResult, captured *replySnapshot) {
	state.PendingEmpiricalFailure = true
	state.PendingEmpiricalFailureStrikes++
	var targets []string
	if res != nil {
		targets = res.EmpiricalFailureTargets
		if len(targets) == 0 {
			targets = res.FailedScopes
		}
	}
	if len(targets) == 0 || (len(targets) == 1 && targets[0] == "unattributed") {
		fallback := empiricalFallbackTargets(state, captured)
		if len(fallback) > 0 {
			targets = fallback
		}
	}
	if len(targets) == 0 {
		if len(state.EmpiricalFailureTargets) > 0 {
			targets = state.EmpiricalFailureTargets
		} else {
			targets = []string{"unattributed"}
		}
	}
	copied := make([]string, len(targets))
	copy(copied, targets)
	state.EmpiricalFailureTargets = copied
}

func empiricalFallbackTargets(state *State, captured *replySnapshot) []string {
	var files []string
	if captured != nil {
		files = appendUniquePaths(files, captured.deltaDiff.ChangedPaths())
	}
	for i := range state.Findings {
		if f := state.Findings[i].File; f != "" {
			files = appendUniquePaths(files, []string{f})
		}
	}
	return files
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
			appendFindingHistory(f, round, resp.Action, resp.Summary, note, f.Status)
			out.blockedByPreflight[f.ID] = true
			out.escalateReasons = append(out.escalateReasons, f.ID+": author requested escalation")
		case protocol.ReplyActionFix:
			if f.RequiresVerification && !hasVerificationEvidence(resp.Verification) {
				f.Status = protocol.FindingStatusPartial
				note := "missing verification evidence"
				f.LastReviewerNote = &note
				f.StalledFixCount++
				appendFindingHistory(f, round, resp.Action, resp.Summary, note, f.Status)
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
				appendFindingHistory(f, round, resp.Action, resp.Summary, note, f.Status)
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
		appendFindingHistory(f, state.Round, resp.Action, resp.Summary, upd.ReviewerNote, f.Status)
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

func appendFindingHistory(f *protocol.Finding, round int, action protocol.ReplyAction, authorSummary, reviewerNote string, nextStatus protocol.FindingStatus) {
	if f == nil {
		return
	}
	f.History = append(f.History, protocol.FindingHistoryEntry{
		Round:         round,
		Action:        action,
		AuthorSummary: authorSummary,
		ReviewerNote:  reviewerNote,
		NextStatus:    nextStatus,
	})
}

type lateDowngradePolicy struct {
	round1Files  map[string]bool
	changedAfter map[string]bool
}

func finalCheckLateDowngradePolicy(state *State) *lateDowngradePolicy {
	if state == nil {
		return nil
	}
	round1 := make(map[string]bool, len(state.Round1Files))
	for _, p := range state.Round1Files {
		if norm := diffpack.NormalizeRepoPath(p); norm != "" {
			round1[norm] = true
		}
	}
	if len(round1) == 0 {
		return nil
	}
	changed := make(map[string]bool, len(state.FilesChangedAfterRound1))
	for _, p := range state.FilesChangedAfterRound1 {
		if norm := diffpack.NormalizeRepoPath(p); norm != "" {
			changed[norm] = true
		}
	}
	return &lateDowngradePolicy{round1Files: round1, changedAfter: changed}
}

func (p *lateDowngradePolicy) shouldDowngrade(df *protocol.LeadDeltaFinding, severity protocol.FindingSeverity) bool {
	if p == nil || df == nil || severity != protocol.SeverityBlocking {
		return false
	}
	norm := diffpack.NormalizeRepoPath(df.File)
	if norm == "" || !p.round1Files[norm] || p.changedAfter[norm] {
		return false
	}
	return !lateFindingIsSecurityOrDataLoss(df)
}

var lateDowngradeExemptTokens = []string{
	"security", "vulnerab", "cve-", "secret", "credential", "authentication",
	"authorization", "authn", "authz", "auth bypass", "injection", "xss", "csrf", "ssrf",
	"path traversal", "privilege", "permission bypass", "sandbox escape",
	"data loss", "data-loss", "lose data", "lost data", "data corruption",
	"corrupt", "\u6570\u636e\u4e22\u5931", "\u5b89\u5168", "\u6cc4\u9732", "\u8d8a\u6743",
}

func lateFindingIsSecurityOrDataLoss(df *protocol.LeadDeltaFinding) bool {
	if df == nil {
		return false
	}
	for _, lens := range df.Lenses {
		if strings.EqualFold(strings.TrimSpace(lens), "security") {
			return true
		}
	}
	haystack := strings.ToLower(strings.Join([]string{
		df.Title, df.Summary, df.Evidence, df.RuleOrSpecRef,
	}, "\n"))
	haystack = strings.ReplaceAll(haystack, "non-security", " ")
	haystack = strings.ReplaceAll(haystack, "non-data-loss", " ")
	haystack = strings.ReplaceAll(haystack, "non-data loss", " ")
	for _, tok := range lateDowngradeExemptTokens {
		if strings.Contains(haystack, tok) {
			return true
		}
	}
	return false
}

func appendUniquePaths(existing, additions []string) []string {
	seen := make(map[string]bool, len(existing)+len(additions))
	out := make([]string, 0, len(existing)+len(additions))
	for _, raw := range slices.Concat(existing, additions) {
		norm := diffpack.NormalizeRepoPath(raw)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	return out
}

//nolint:gocognit,gocyclo // full-session advisory rerank reconciles existing active, closed and delta findings explicitly
func applyDeltaNewFindings(
	rec *telemetry.Recorder,
	state *State,
	deltaDiff snapshot.DiffResult,
	raw []protocol.LeadDeltaFinding,
	enforceScopeLock bool,
	specDelta *specDeltaInfo,
	latePolicy *lateDowngradePolicy,
) {
	type pendingFinding struct {
		finding      protocol.LeadDeltaFinding
		severity     protocol.FindingSeverity
		lateBlocking bool
	}
	pending := make([]pendingFinding, 0, len(raw))
	for i := range raw {
		df := &raw[i]
		severity := df.Severity
		if !severity.Valid() {
			severity = protocol.SeverityAdvisory
		}
		if enforceScopeLock && !deltaFindingInScope(df, deltaDiff, specDelta) {
			rec.RecordGuardrail(state.SessionID, state.Round, telemetry.GuardrailPayload{
				Guardrail: telemetry.GuardrailDeltaScopeLockFiltered,
				Count:     1,
			})
			continue
		}
		lateBlocking := latePolicy.shouldDowngrade(df, severity)
		if lateBlocking {
			severity = protocol.SeverityAdvisory
		}
		pending = append(pending, pendingFinding{finding: *df, severity: severity, lateBlocking: lateBlocking})
	}

	// Build combined active-advisory candidates (existing active advisories + new active deltas).
	type activeRef struct {
		existingIdx int
		pendingIdx  int
	}
	var activeCandidates []reviewer.AdvisoryCandidate
	var activeRefs []activeRef
	existingActiveIdx := make(map[int]bool)
	for i := range state.Findings {
		f := &state.Findings[i]
		if !isActiveAdvisoryFinding(f) {
			continue
		}
		existingActiveIdx[i] = true
		activeCandidates = append(activeCandidates, reviewer.AdvisoryCandidate{
			Lenses:               f.Lenses,
			File:                 f.File,
			StartLine:            f.StartLine,
			EndLine:              f.EndLine,
			Title:                f.Title,
			Evidence:             f.Evidence,
			RuleOrSpecRef:        f.RuleOrSpecRef,
			SourceHunters:        f.SourceHunters,
			ClusterMaxPriority:   f.ClusterMaxPriority,
			ClusterMaxConfidence: f.ClusterMaxConfidence,
		})
		activeRefs = append(activeRefs, activeRef{existingIdx: i, pendingIdx: -1})
	}
	for i := range pending {
		if pending[i].severity != protocol.SeverityAdvisory || pending[i].lateBlocking {
			continue
		}
		df := &pending[i].finding
		activeCandidates = append(activeCandidates, reviewer.AdvisoryCandidateFromDeltaFinding(df))
		activeRefs = append(activeRefs, activeRef{existingIdx: -1, pendingIdx: i})
	}

	var order []int
	if len(activeCandidates) > 0 {
		order = reviewer.AdvisoryOrder(activeCandidates)
	}
	limit := min(len(order), reviewer.AdvisorySessionCap)
	keptActivePending := make(map[int]bool, len(pending))
	keptCount := 0
	for _, refIdx := range order {
		if keptCount >= reviewer.AdvisorySessionCap {
			break
		}
		if refIdx < 0 || refIdx >= len(activeRefs) {
			continue
		}
		ref := activeRefs[refIdx]
		if ref.pendingIdx >= 0 {
			keptActivePending[ref.pendingIdx] = true
		}
		keptCount++
	}

	// Build surviving new findings in original delta order (keeps stable new IDs).
	newFindingByPending := make(map[int]protocol.Finding, len(pending))
	newNonActive := make([]protocol.Finding, 0, len(pending))
	for i := range pending {
		item := &pending[i]
		isActiveAdvisory := item.severity == protocol.SeverityAdvisory && !item.lateBlocking
		if isActiveAdvisory && !keptActivePending[i] {
			continue
		}
		df := &item.finding
		lenses := df.Lenses
		if lenses == nil {
			lenses = []string{}
		}
		lvl, reqVerify := protocol.NormalizeVerification(df.VerificationLevel, df.RequiresVerification)
		f := protocol.Finding{
			ID:                   FormatFindingID(state.NextFindingSeq),
			Severity:             item.severity,
			Status:               protocol.FindingStatusOpen,
			Lenses:               lenses,
			File:                 df.File,
			StartLine:            df.StartLine,
			EndLine:              df.EndLine,
			Title:                df.Title,
			Summary:              df.Summary,
			FailureScenario:      df.FailureScenario,
			Evidence:             df.Evidence,
			RuleOrSpecRef:        df.RuleOrSpecRef,
			RequiresVerification: reqVerify,
			VerificationLevel:    lvl,
			OpenedRound:          max(1, state.Round),
			LateBlocking:         item.lateBlocking,
			LensTier:             df.LensTier,
		}
		if df.Priority != nil {
			p := *df.Priority
			f.ClusterMaxPriority = &p
		}
		if df.Confidence != nil {
			c := *df.Confidence
			f.ClusterMaxConfidence = &c
		}
		state.NextFindingSeq++
		if isActiveAdvisory {
			newFindingByPending[i] = f
		} else {
			newNonActive = append(newNonActive, f)
		}
	}

	// Build ranked active advisory Findings (existing survivors + new active survivors).
	ranked := make([]protocol.Finding, 0, limit)
	rankedCount := 0
	for _, refIdx := range order {
		if rankedCount >= reviewer.AdvisorySessionCap {
			break
		}
		if refIdx < 0 || refIdx >= len(activeRefs) {
			continue
		}
		ref := activeRefs[refIdx]
		if ref.existingIdx >= 0 {
			ranked = append(ranked, state.Findings[ref.existingIdx])
		} else if f, ok := newFindingByPending[ref.pendingIdx]; ok {
			ranked = append(ranked, f)
		}
		rankedCount++
	}

	// Reconstruct state.Findings: non-active findings keep relative order; active
	// advisory slots are filled with the globally ranked active list; extras append.
	out := make([]protocol.Finding, 0, len(state.Findings)+len(pending))
	nextRanked := 0
	for i := range state.Findings {
		f := state.Findings[i]
		if existingActiveIdx[i] {
			if nextRanked < len(ranked) {
				out = append(out, ranked[nextRanked])
				nextRanked++
			}
			continue
		}
		out = append(out, f)
	}
	for nextRanked < len(ranked) {
		out = append(out, ranked[nextRanked])
		nextRanked++
	}
	out = append(out, newNonActive...)
	state.Findings = out
}

func isActiveAdvisoryFinding(f *protocol.Finding) bool {
	if f == nil || f.Severity != protocol.SeverityAdvisory || f.LateBlocking {
		return false
	}
	return f.Status == protocol.FindingStatusOpen || f.Status == protocol.FindingStatusPartial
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
	captured *replySnapshot,
	netDiff, deltaDiff *snapshot.DiffResult,
	patchPath string,
) (bool, error) {
	counts := ComputeCounts(state.Findings)
	if counts.BlockingOpen != 0 || counts.BlockingEscalated != 0 || state.FinalCheckDone || state.PendingEmpiricalFailure {
		return false, nil
	}
	if state.Round1NetLines <= 0 || cfg.HeavyRewriteRatio <= 0 {
		return false, nil
	}
	ratio := float64(state.CumulativeDeltaLines) / float64(state.Round1NetLines)
	if ratio <= cfg.HeavyRewriteRatio {
		return false, nil
	}

	rec.RecordGuardrail(state.SessionID, state.Round, telemetry.GuardrailPayload{
		Guardrail: telemetry.GuardrailHeavyRewriteFinalSweep,
		Count:     1,
	})
	state.FinalCheckDone = true

	if opts.Orchestrator == nil {
		return false, errors.New("review orchestrator not configured for final sweep")
	}

	specPaths, rerunPaths, specDeltaPatch := specDeltaRequestFields(captured.specDelta, state)
	var carriedReport string
	if captured != nil {
		if captured.specRerunReport != "" {
			rerunPaths = nil
		}
		carriedReport = captured.specRerunReport
	}
	finalRes, err := opts.Orchestrator.ReplyRound(ctx, protocol.ReplyRoundRequest{
		RepoRoot:          filepath.Clean(opts.RepoRoot),
		SessionID:         state.SessionID,
		Round:             state.Round,
		BaseRef:           state.BaseRef,
		TreeSHA:           state.TreeSHA,
		NetDiff:           netDiff.Patch,
		DeltaDiff:         deltaDiff.Patch,
		PatchPath:         patchPath,
		ResolvedSpecPath:  state.ResolvedSpecPath,
		ResolvedSpecPaths: specPaths,
		SpecRerunPaths:    rerunPaths,
		SpecDeltaDiff:     specDeltaPatch,
		SpecRerunReport:   carriedReport,
		Findings:          snapshotFindings(state.Findings),
		Responses:         []protocol.FindingResponse{},
		ResumeToken:       "",
		IsFinalCheck:      true,
		NoExecVerify:      state.NoExecVerify,
		TestVerifyDiff:    netDiff.Patch,
		PriorInputTokens:  state.BudgetInputTokens(),
		MaxInputTokens:    cfg.MaxInputTokens,
	})
	if err != nil {
		accumulateReplyTokens(state, &finalRes)
		return false, fmt.Errorf("heavy-rewrite final sweep: %w", err)
	}

	mergeReplyMetadata(state, &finalRes)
	// Final sweep reviews the entire latest NetDiff, so skip Delta Scope Lock.
	applyDeltaNewFindings(rec, state, *deltaDiff, finalRes.Output.DeltaNewFindings, false, nil, finalCheckLateDowngradePolicy(state))
	return finalRes.BudgetExceeded, nil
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

func finalizeReplyState(state *State, escalateReasons []string, stalledFixLimit int) {
	counts := ComputeCounts(state.Findings)
	switch {
	case state.PendingEmpiricalFailure && stalledFixLimit > 0 && state.PendingEmpiricalFailureStrikes >= stalledFixLimit:
		state.SessionStatus = protocol.SessionStatusEscalated
		state.ExitCode = protocol.ExitEscalated
		reason := protocol.EscalationReasonEmpiricalVerificationStalled
		state.EscalationReason = &reason
		state.NextActionHint = fmt.Sprintf(
			"Session escalated (%s: %d strike(s), limit %d); fix the failing tests or ask a human to run 'cr resolve %s --action uphold|overrule|exempt'.",
			reason, state.PendingEmpiricalFailureStrikes, stalledFixLimit, state.SessionID,
		)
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
	case state.PendingEmpiricalFailure:
		state.SessionStatus = protocol.SessionStatusActive
		state.ExitCode = protocol.ExitChangesRequested
		state.EscalationReason = nil
		state.NextActionHint = empiricalPendingNextActionHint(state)
	default:
		state.SessionStatus = protocol.SessionStatusApproved
		state.ExitCode = protocol.ExitApproved
		state.EscalationReason = nil
		state.NextActionHint = approvedNextActionHint
	}
}

func empiricalPendingNextActionHint(state *State) string {
	targets := ""
	if state != nil && len(state.EmpiricalFailureTargets) > 0 {
		targets = " (" + strings.Join(state.EmpiricalFailureTargets, ", ") + ")"
	}
	sessionID := ""
	if state != nil {
		sessionID = state.SessionID
	}
	return fmt.Sprintf(
		"Empirical verification failed%s; fix the failing tests, then submit cr reply %s --input '{\"responses\":[]}' to re-run sandbox verification.",
		targets, sessionID,
	)
}

func mergeReplyMetadata(state *State, res *protocol.ReplyRoundResult) {
	accumulateReplyTokens(state, res)
	state.LensRuns = append(state.LensRuns, res.LensRuns...)
	state.Warnings = append(state.Warnings, res.Warnings...)
	state.SuppressedByPrecedent = append(state.SuppressedByPrecedent, res.Output.SuppressedByPrecedent...)
}

func accumulateReplyTokens(state *State, res *protocol.ReplyRoundResult) {
	if state == nil || res == nil {
		return
	}
	state.CumulativeInputTokens += res.TotalInputTokens
	state.CumulativeOutputTokens += res.TotalOutputTokens
}

// persistConsumedTokensOnError persists token totals consumed by a failed reply
// round without committing unrelated in-memory snapshot/finding mutations.
func persistConsumedTokensOnError(stateRoot *statefs.RepoRoot, state *State, priorInput, priorOutput int64) error {
	if stateRoot == nil || state == nil {
		return nil
	}
	consumedInput := state.CumulativeInputTokens - priorInput
	consumedOutput := state.CumulativeOutputTokens - priorOutput
	if consumedInput <= 0 && consumedOutput <= 0 {
		return nil
	}
	persisted, err := Load(stateRoot, state.SessionID)
	if err != nil {
		return err
	}
	persisted.CumulativeInputTokens += consumedInput
	persisted.CumulativeOutputTokens += consumedOutput
	return Save(stateRoot, persisted)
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
