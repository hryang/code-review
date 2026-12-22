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
	abortSnapshotFailed   = "snapshot_failed"
	abortDiffFailed       = "diff_failed"
	abortPatchWriteFailed = "patch_write_failed"
	abortStateSaveFailed  = "state_save_failed"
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
		emptyEnv := emptyDiffEnvelope(baseRef, snap.TreeSHA, warnings)
		emptyEnv.Warnings = withLiveUnpromotedWarning(stateRoot, root, emptyEnv.Warnings)
		return emptyEnv, nil
	}

	if opts.Orchestrator == nil {
		abortClass = "orchestrator_missing"
		return protocol.SessionEnvelope{}, errors.New("review orchestrator not configured")
	}

	if _, _, err = WritePatch(stateRoot, sessionID, 1, diff.Patch, ""); err != nil {
		abortClass = abortPatchWriteFailed
		return protocol.SessionEnvelope{}, err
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
		abortClass = "round1_failed"
		return protocol.SessionEnvelope{}, fmt.Errorf("round 1 review: %w", err)
	}

	findings, nextSeq := assignRound1Findings(res.Output.NewFindings)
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
		ResumeToken:           res.ResumeToken,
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

	if err := Save(stateRoot, state); err != nil {
		abortClass = abortStateSaveFailed
		return protocol.SessionEnvelope{}, err
	}
	removeDir = false

	recordStartTelemetry(rec, state, &diff, len(snap.SkippedFiles), snapshotMs, res.Warnings, endedAt)
	out := ToEnvelope(state)
	out.Warnings = withLiveUnpromotedWarning(stateRoot, root, out.Warnings)
	return out, nil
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

func assignRound1Findings(raw []protocol.LeadNewFinding) (findings []protocol.Finding, nextSeq int) {
	findings = make([]protocol.Finding, 0, len(raw))
	seq := 1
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
			RequiresVerification: item.RequiresVerification,
		})
		seq++
	}
	return findings, seq
}

func evaluateSessionOutcome(sessionID string, counts protocol.Counts) (status protocol.SessionStatus, exitCode int, hint string) {
	if counts.BlockingOpen == 0 && counts.BlockingEscalated == 0 {
		return protocol.SessionStatusApproved,
			protocol.ExitApproved,
			"Review approved with zero open blocking Findings."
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
