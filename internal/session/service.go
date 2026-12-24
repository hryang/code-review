package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/telemetry"
)

const (
	abortSnapshotFailed    = "snapshot_failed"
	abortDiffFailed        = "diff_failed"
	abortPatchWriteFailed  = "patch_write_failed"
	abortStateSaveFailed   = "state_save_failed"
	approvedNextActionHint = "Review approved with zero open blocking Findings."
)

// StartOptions configures a new Review Session started via Start.
type StartOptions struct {
	RepoRoot     string
	HomeDir      string
	CRHome       string
	ConfigPath   string
	BaseRef      string
	SpecPath     string
	NoExecVerify bool
	BatchMode    bool
	NoBatch      bool
	BatchReset   bool
	Orchestrator protocol.ReviewOrchestrator
	NoTelemetry  bool
	Stderr       io.Writer
	Now          func() time.Time
}

type lockedSessionEnv struct {
	stateRoot *statefs.RepoRoot
	lock      *Lock
	cfg       config.Config
	rec       *telemetry.Recorder
}

func openLockedSessionEnv(
	ctx context.Context,
	repoRoot, crHomeArg, homeDir, configPath string,
	noTelemetry bool,
	stderr io.Writer,
	nowFn func() time.Time,
) (lockedSessionEnv, error) {
	crHome, err := statefs.ResolveCRHome(crHomeArg, homeDir)
	if err != nil {
		return lockedSessionEnv{}, err
	}
	layout, err := statefs.ResolveLayout(ctx, crHome, repoRoot)
	if err != nil {
		return lockedSessionEnv{}, err
	}
	stateRoot, err := statefs.OpenRepoRoot(layout)
	if err != nil {
		return lockedSessionEnv{}, err
	}
	lock, err := AcquireLock(stateRoot)
	if err != nil {
		_ = stateRoot.Close()
		return lockedSessionEnv{}, err
	}
	cfg, err := config.Load(config.LoadOptions{CRHome: crHome, ConfigPath: configPath})
	if err != nil {
		_ = lock.Release()
		_ = stateRoot.Close()
		return lockedSessionEnv{}, err
	}
	rec := telemetry.NewRecorder(stateRoot, cfg.Telemetry, noTelemetry, stderr, nowFn)
	return lockedSessionEnv{
		stateRoot: stateRoot,
		lock:      lock,
		cfg:       cfg,
		rec:       rec,
	}, nil
}

func (e *lockedSessionEnv) close() {
	if e.lock != nil {
		_ = e.lock.Release()
	}
	if e.stateRoot != nil {
		_ = e.stateRoot.Close()
	}
}

// Start acquires workspace.lock, captures a zero-intrusion Round 1 snapshot,
// short-circuits empty diffs, runs Round 1 orchestration, assigns stable Finding IDs,
// and atomically persists session.json under CR_HOME.
func Start(ctx context.Context, opts *StartOptions) (env protocol.SessionEnvelope, err error) {
	if opts == nil || opts.RepoRoot == "" {
		return protocol.SessionEnvelope{}, errors.New("repo root is required")
	}
	if opts.BatchMode && opts.NoBatch {
		return protocol.SessionEnvelope{}, errors.New("--batch and --no-batch are mutually exclusive")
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

	baseRef, baseTreeSHA, err := snapshot.ResolveBaseRef(ctx, root, opts.BaseRef)
	if err != nil {
		return protocol.SessionEnvelope{}, err
	}

	now := nowFn().UTC()
	sessionID, err := NewSessionID(stateRoot, now)
	if err != nil {
		return protocol.SessionEnvelope{}, err
	}
	sessRel := Rel(stateRoot, sessionID)
	sessionDir := Dir(stateRoot, sessionID)
	removeDir := true
	abortClass := ""
	defer func() {
		if removeDir {
			_ = stateRoot.RemoveAll(sessRel)
		}
		if err != nil && abortClass != "" {
			rec.RecordSessionAborted(sessionID, 1, telemetry.SessionAbortedPayload{
				ExitCode:   protocol.ExitRuntimeError,
				ErrorClass: abortClass,
			})
		}
	}()

	snapStart := nowFn()
	snap, err := snapshot.Capture(ctx, snapshot.CaptureOptions{
		RepoRoot:              root,
		SessionDir:            sessionDir,
		MaxUntrackedFileBytes: cfg.Session.MaxUntrackedFileBytes,
	})
	if err != nil {
		abortClass = abortSnapshotFailed
		return protocol.SessionEnvelope{}, err
	}

	diff, err := snapshot.DiffTrees(ctx, root, baseTreeSHA, snap.TreeSHA)
	if err != nil {
		abortClass = abortDiffFailed
		return protocol.SessionEnvelope{}, err
	}
	snapshotMs := elapsedMs(nowFn().Sub(snapStart))

	warnings := buildSkippedWarnings(snap.SkippedFiles)
	if diff.Empty {
		if opts.BatchReset {
			emptyCov := EmptyBatchCoverage(now)
			if saveErr := SaveBatchCoverage(stateRoot, &emptyCov, now); saveErr != nil {
				abortClass = abortStateSaveFailed
				return protocol.SessionEnvelope{}, saveErr
			}
		}
		emptyEnv := emptyDiffEnvelope(baseRef, snap.TreeSHA, warnings)
		emptyEnv.Warnings = withLiveUnpromotedWarning(stateRoot, root, emptyEnv.Warnings)
		return emptyEnv, nil
	}

	if opts.Orchestrator == nil {
		abortClass = "orchestrator_missing"
		return protocol.SessionEnvelope{}, errors.New("review orchestrator not configured")
	}

	out, sAbort, sErr := dispatchStartFlow(ctx, stateRoot, root, sessionID, baseRef, baseTreeSHA, &snap, &diff, warnings, opts, &cfg.Session, rec, snapshotMs, now, nowFn, func() { removeDir = false })
	if sErr != nil {
		abortClass = sAbort
		return protocol.SessionEnvelope{}, sErr
	}
	removeDir = false
	return out, nil
}

func dispatchStartFlow(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root, sessionID, baseRef, baseTreeSHA string,
	snap *snapshot.Snapshot,
	diff *snapshot.DiffResult,
	warnings []protocol.Warning,
	opts *StartOptions,
	cfg *config.SessionConfig,
	rec *telemetry.Recorder,
	snapshotMs int64,
	now time.Time,
	nowFn func() time.Time,
	onCheckpoint func(),
) (protocol.SessionEnvelope, string, error) {
	if opts.NoBatch {
		if opts.BatchReset {
			emptyCov := EmptyBatchCoverage(now)
			if saveErr := SaveBatchCoverage(stateRoot, &emptyCov, now); saveErr != nil {
				return protocol.SessionEnvelope{}, abortStateSaveFailed, saveErr
			}
		}
		return runStandardStartFlow(ctx, stateRoot, root, sessionID, baseRef, baseTreeSHA, snap, diff, warnings, opts, cfg, rec, snapshotMs, now, nowFn)
	}

	prep, prepAbort, prepErr := prepareStartBatch(ctx, stateRoot, root, baseTreeSHA, snap.TreeSHA, diff, opts, now)
	if prepErr != nil {
		return protocol.SessionEnvelope{}, prepAbort, prepErr
	}
	warnings = append(warnings, prep.warns...)
	if opts.BatchReset {
		if saveErr := SaveBatchCoverage(stateRoot, &prep.cov, now); saveErr != nil {
			return protocol.SessionEnvelope{}, abortStateSaveFailed, saveErr
		}
	}
	if shouldEnableBatchMode(opts, cfg, &prep.recCov) {
		return runBatchStartFlow(ctx, stateRoot, root, sessionID, baseRef, baseTreeSHA, snap, diff, &prep, warnings, opts, cfg, rec, snapshotMs, now, nowFn, onCheckpoint)
	}
	return runStandardStartFlow(ctx, stateRoot, root, sessionID, baseRef, baseTreeSHA, snap, diff, warnings, opts, cfg, rec, snapshotMs, now, nowFn)
}

func runStandardStartFlow(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root, sessionID, baseRef, baseTreeSHA string,
	snap *snapshot.Snapshot,
	diff *snapshot.DiffResult,
	warnings []protocol.Warning,
	opts *StartOptions,
	cfg *config.SessionConfig,
	rec *telemetry.Recorder,
	snapshotMs int64,
	now time.Time,
	nowFn func() time.Time,
) (out protocol.SessionEnvelope, abortCode string, err error) {
	if opts.Orchestrator == nil {
		return protocol.SessionEnvelope{}, "orchestrator_missing", errors.New("review orchestrator not configured")
	}

	if _, _, err = WritePatch(stateRoot, sessionID, 1, diff.Patch, ""); err != nil {
		return protocol.SessionEnvelope{}, abortPatchWriteFailed, err
	}

	res, err := opts.Orchestrator.StartRound1(ctx, protocol.Round1Request{
		RepoRoot:     root,
		SessionID:    sessionID,
		BaseRef:      baseRef,
		TreeSHA:      snap.TreeSHA,
		NetDiff:      diff.Patch,
		SpecPath:     opts.SpecPath,
		ChangedFiles: diff.ChangedPaths(),
		NoExecVerify: opts.NoExecVerify,
	})
	if err != nil {
		return protocol.SessionEnvelope{}, "round1_failed", fmt.Errorf("round 1 review: %w", err)
	}

	findings, nextSeq := assignRound1Findings(res.Output.NewFindings, 1, 1)
	warnings = append(warnings, res.Warnings...)
	counts := ComputeCounts(findings)
	status, exitCode, hint := evaluateSessionOutcome(sessionID, counts)
	endedAt := nowFn().UTC()

	state := &State{
		SchemaVersion:         protocol.SchemaVersion,
		SessionID:             sessionID,
		SessionStatus:         status,
		ExitCode:              exitCode,
		Round:                 1,
		BaseRef:               baseRef,
		BaseTreeSHA:           baseTreeSHA,
		TreeSHA:               snap.TreeSHA,
		RoundTreeSHAs:         []string{snap.TreeSHA},
		Round1NetLines:        diff.TotalChangedLines(),
		CumulativeDeltaLines:  0,
		FinalCheckDone:        false,
		EmptyDiff:             false,
		ResolvedSpecPath:      res.ResolvedSpecPath,
		NoExecVerify:          opts.NoExecVerify,
		EscalationReason:      nil,
		Findings:              findings,
		SuppressedByPrecedent: res.Output.SuppressedByPrecedent,
		CandidatePrecedents:   []protocol.CandidatePrecedent{},
		LensRuns:              res.LensRuns,
		Warnings:              warnings,
		SkippedFiles:          snap.SkippedFiles,
		NextFindingSeq:        nextSeq,
		NextActionHint:        hint,
		CreatedAt:             now,
		UpdatedAt:             endedAt,
	}
	state.RecordResumeToken(res.ResumeToken)

	var retired []string
	if state.SessionStatus == protocol.SessionStatusApproved {
		retired = state.DrainRunnerConversations(cfg.KeepRunnerSessions)
	}

	if err := Save(stateRoot, state); err != nil {
		return protocol.SessionEnvelope{}, abortStateSaveFailed, err
	}
	cleanOrchestratorConversations(ctx, opts.Orchestrator, retired)

	recordStartTelemetry(rec, state, diff, len(snap.SkippedFiles), snapshotMs, res.Warnings, endedAt)
	out = ToEnvelope(state)
	out.Warnings = withLiveUnpromotedWarning(stateRoot, root, out.Warnings)
	return out, "", nil
}

func recordStartTelemetry(
	rec *telemetry.Recorder,
	state *State,
	diff *snapshot.DiffResult,
	skippedCount int,
	snapshotMs int64,
	roundWarnings []protocol.Warning,
	endedAt time.Time,
) {
	rec.RecordRoundLifecycle(state.SessionID, 1, &telemetry.RoundLifecyclePayload{
		Phase:                     telemetry.PhaseStart,
		SnapshotMs:                snapshotMs,
		ContextCompileMs:          0,
		DiffFiles:                 len(diff.Files),
		DiffAddedLines:            diff.TotalAdded,
		DiffDeletedLines:          diff.TotalDeleted,
		SkippedLargeOrBinaryCount: skippedCount,
		ResolvedSpecFound:         state.ResolvedSpecPath != "",
	})
	for _, w := range roundWarnings {
		if w.Code == protocol.WarningSpecSourceNotFound {
			rec.RecordGuardrail(state.SessionID, 1, telemetry.GuardrailPayload{
				Guardrail: telemetry.GuardrailSpecSourceNotFound,
				Count:     1,
			})
		}
	}
	if state.SessionStatus == protocol.SessionStatusApproved {
		rec.RecordOutcome(BuildOutcome(state, endedAt))
	}
}

// Status loads the specified session (or the latest session if sessionID is empty)
// and returns its wire SessionEnvelope with a live unpromoted_precedents warning if applicable.
func Status(ctx context.Context, repoRoot, crHome, sessionID string) (protocol.SessionEnvelope, error) {
	if repoRoot == "" {
		return protocol.SessionEnvelope{}, errors.New("repo root is required")
	}
	root := filepath.Clean(repoRoot)
	resolvedHome, err := statefs.ResolveCRHome(crHome, "")
	if err != nil {
		return protocol.SessionEnvelope{}, err
	}
	layout, err := statefs.ResolveLayout(ctx, resolvedHome, root)
	if err != nil {
		return protocol.SessionEnvelope{}, err
	}
	stateRoot, err := statefs.OpenRepoRootReadOnly(layout)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return protocol.SessionEnvelope{}, ErrSessionNotFound
		}
		return protocol.SessionEnvelope{}, err
	}
	defer func() { _ = stateRoot.Close() }()

	var state *State
	if sessionID == "" {
		state, err = LoadLatest(stateRoot)
	} else {
		state, err = Load(stateRoot, sessionID)
	}
	if err != nil {
		return protocol.SessionEnvelope{}, err
	}
	out := ToEnvelope(state)
	out.Warnings = withLiveUnpromotedWarning(stateRoot, root, out.Warnings)
	return out, nil
}

func withLiveUnpromotedWarning(stateRoot *statefs.RepoRoot, repoRoot string, existing []protocol.Warning) []protocol.Warning {
	out := make([]protocol.Warning, 0, len(existing)+1)
	for _, w := range existing {
		if w.Code == protocol.WarningUnpromotedPrecedents {
			continue
		}
		out = append(out, w)
	}
	if stateRoot == nil {
		return out
	}
	precedents, _, err := memory.LoadPrecedents(stateRoot, repoRoot)
	if err != nil {
		return out
	}
	if warn := memory.UnpromotedWarning(precedents); warn != nil {
		out = append(out, *warn)
	}
	return out
}

func assignRound1Findings(raw []protocol.LeadNewFinding, startSeq, openRound int) (findings []protocol.Finding, nextSeq int) {
	findings = make([]protocol.Finding, 0, len(raw))
	seq := max(1, startSeq)
	effRound := max(1, openRound)
	for i := range raw {
		item := &raw[i]
		lenses := item.Lenses
		if lenses == nil {
			lenses = []string{}
		}
		severity := item.Severity
		if !severity.Valid() {
			severity = protocol.SeverityAdvisory
		}
		lvl, reqVerify := protocol.NormalizeVerification(item.VerificationLevel, item.RequiresVerification)
		findings = append(findings, protocol.Finding{
			ID:                   FormatFindingID(seq),
			Severity:             severity,
			Status:               protocol.FindingStatusOpen,
			Lenses:               lenses,
			File:                 item.File,
			StartLine:            item.StartLine,
			EndLine:              item.EndLine,
			Title:                item.Title,
			Summary:              item.Summary,
			Evidence:             item.Evidence,
			RuleOrSpecRef:        item.RuleOrSpecRef,
			RequiresVerification: reqVerify,
			VerificationLevel:    lvl,
			OpenedRound:          effRound,
		})
		seq++
	}
	return findings, seq
}

type startBatchPrep struct {
	cov       BatchCoverage
	baseBlobs map[string]string
	curBlobs  map[string]string
	recCov    ReconciledCoverage
	warns     []protocol.Warning
}

func prepareStartBatch(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root, baseTreeSHA, curTreeSHA string,
	baseTreeDiff *snapshot.DiffResult,
	opts *StartOptions,
	now time.Time,
) (prep startBatchPrep, abortCode string, err error) {
	if opts.BatchReset {
		prep.cov = EmptyBatchCoverage(now)
	} else {
		var covWarns []protocol.Warning
		prep.cov, covWarns = LoadBatchCoverage(stateRoot, now)
		prep.warns = append(prep.warns, covWarns...)
	}
	prep.baseBlobs, err = snapshot.TreeBlobs(ctx, root, baseTreeSHA)
	if err != nil {
		return prep, abortDiffFailed, err
	}
	prep.curBlobs, err = snapshot.TreeBlobs(ctx, root, curTreeSHA)
	if err != nil {
		return prep, abortDiffFailed, err
	}
	var recWarns []protocol.Warning
	prep.recCov, recWarns, err = ReconcileCoverageWithTreeDiff(ctx, root, &prep.cov, prep.baseBlobs, prep.curBlobs, baseTreeDiff)
	if err != nil {
		return prep, abortDiffFailed, err
	}
	prep.warns = append(prep.warns, recWarns...)
	return prep, "", nil
}

const abortBatchReviewFailed = "batch_review_failed"

func runBatchStartFlow(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	root, sessionID, baseRef, baseTreeSHA string,
	snap *snapshot.Snapshot,
	diff *snapshot.DiffResult,
	prep *startBatchPrep,
	warnings []protocol.Warning,
	opts *StartOptions,
	cfg *config.SessionConfig,
	rec *telemetry.Recorder,
	snapshotMs int64,
	now time.Time,
	nowFn func() time.Time,
	onCheckpoint func(),
) (env protocol.SessionEnvelope, abortCode string, err error) {
	state := &State{
		SchemaVersion:         protocol.SchemaVersion,
		SessionID:             sessionID,
		SessionStatus:         protocol.SessionStatusActive,
		ExitCode:              protocol.ExitChangesRequested,
		Round:                 0,
		BaseRef:               baseRef,
		BaseTreeSHA:           baseTreeSHA,
		TreeSHA:               snap.TreeSHA,
		RoundTreeSHAs:         []string{},
		Round1NetLines:        diff.TotalChangedLines(),
		ResolvedSpecPath:      opts.SpecPath,
		NoExecVerify:          opts.NoExecVerify,
		Findings:              []protocol.Finding{},
		SuppressedByPrecedent: []protocol.SuppressedFinding{},
		CandidatePrecedents:   []protocol.CandidatePrecedent{},
		LensRuns:              []protocol.LensRunSummary{},
		Warnings:              warnings,
		SkippedFiles:          snap.SkippedFiles,
		NextFindingSeq:        1,
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	if err = runBatchAdvanceLoop(ctx, &batchLoopParams{
		stateRoot:     stateRoot,
		repoRoot:      root,
		state:         state,
		cov:           &prep.cov,
		cfg:           cfg,
		orch:          opts.Orchestrator,
		stderr:        opts.Stderr,
		nowFn:         nowFn,
		initialSnap:   snap,
		initialDiff:   diff,
		initialBase:   prep.baseBlobs,
		initialCur:    prep.curBlobs,
		initialRecCov: &prep.recCov,
		onCheckpoint:  onCheckpoint,
	}); err != nil {
		return protocol.SessionEnvelope{}, abortBatchReviewFailed, fmt.Errorf("batch review: %w", err)
	}
	endedAt := nowFn().UTC()
	recordStartTelemetry(rec, state, diff, len(snap.SkippedFiles), snapshotMs, state.Warnings, endedAt)
	out := ToEnvelope(state)
	out.Warnings = withLiveUnpromotedWarning(stateRoot, root, out.Warnings)
	return out, "", nil
}

func evaluateSessionOutcome(sessionID string, counts protocol.Counts) (status protocol.SessionStatus, exitCode int, hint string) {
	if counts.BlockingOpen == 0 && counts.BlockingEscalated == 0 {
		return protocol.SessionStatusApproved,
			protocol.ExitApproved,
			approvedNextActionHint
	}
	return protocol.SessionStatusActive,
		protocol.ExitChangesRequested,
		fmt.Sprintf("Fix %d open blocking Finding(s) and submit verification output or evidence-backed Rebuttal via 'cr reply %s --input <payload>'.",
			counts.BlockingOpen, sessionID)
}

func emptyDiffEnvelope(baseRef, treeSHA string, warnings []protocol.Warning) protocol.SessionEnvelope {
	if warnings == nil {
		warnings = []protocol.Warning{}
	}
	return protocol.SessionEnvelope{
		SchemaVersion:         protocol.SchemaVersion,
		SessionID:             "",
		SessionStatus:         protocol.SessionStatusApproved,
		ExitCode:              protocol.ExitApproved,
		Round:                 0,
		BaseRef:               baseRef,
		TreeSHA:               treeSHA,
		EmptyDiff:             true,
		Findings:              []protocol.Finding{},
		SuppressedByPrecedent: []protocol.SuppressedFinding{},
		CandidatePrecedents:   []protocol.CandidatePrecedent{},
		LensRuns:              []protocol.LensRunSummary{},
		Warnings:              warnings,
		NextActionHint:        "No changes detected relative to base ref; nothing to review.",
	}
}

func buildSkippedWarnings(skipped []snapshot.SkippedFile) []protocol.Warning {
	if len(skipped) == 0 {
		return []protocol.Warning{}
	}
	parts := make([]string, 0, len(skipped))
	for _, s := range skipped {
		parts = append(parts, fmt.Sprintf("%s (%d bytes, %s)", s.Path, s.SizeBytes, s.Reason))
	}
	return []protocol.Warning{
		{
			Code:    protocol.WarningSkippedUntrackedFiles,
			Message: fmt.Sprintf("Skipped %d untracked file(s): %s", len(skipped), strings.Join(parts, ", ")),
		},
	}
}
