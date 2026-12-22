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
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/snapshot"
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
	BaseRef      string
	SpecPath     string
	NoExecVerify bool
	Orchestrator protocol.ReviewOrchestrator
	NoTelemetry  bool
	Stderr       io.Writer
	Now          func() time.Time
}

// Start acquires workspace.lock, captures a zero-intrusion Round 1 snapshot,
// short-circuits empty diffs, runs Round 1 orchestration, assigns stable Finding IDs,
// and atomically persists session.json.
func Start(ctx context.Context, opts *StartOptions) (env protocol.SessionEnvelope, err error) {
	if opts == nil || opts.RepoRoot == "" {
		return protocol.SessionEnvelope{}, errors.New("repo root is required")
	}
	root := filepath.Clean(opts.RepoRoot)
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	lock, err := AcquireLock(root)
	if err != nil {
		return protocol.SessionEnvelope{}, err
	}
	defer func() {
		_ = lock.Release()
	}()

	cfg, err := config.Load(root, opts.HomeDir)
	if err != nil {
		return protocol.SessionEnvelope{}, err
	}
	rec := telemetry.NewRecorder(root, cfg.Telemetry, opts.NoTelemetry, opts.Stderr, nowFn)

	baseRef, baseTreeSHA, err := snapshot.ResolveBaseRef(ctx, root, opts.BaseRef)
	if err != nil {
		return protocol.SessionEnvelope{}, err
	}

	now := nowFn().UTC()
	sessionID, err := NewSessionID(root, now)
	if err != nil {
		return protocol.SessionEnvelope{}, err
	}
	sessionDir := Dir(root, sessionID)
	removeDir := true
	abortClass := ""
	defer func() {
		if removeDir {
			_ = os.RemoveAll(sessionDir)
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
		return emptyDiffEnvelope(baseRef, snap.TreeSHA, warnings), nil
	}

	if opts.Orchestrator == nil {
		abortClass = "orchestrator_missing"
		return protocol.SessionEnvelope{}, errors.New("review orchestrator not configured")
	}

	if _, _, err = WritePatch(root, sessionID, 1, diff.Patch, ""); err != nil {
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

	if err := Save(root, state); err != nil {
		abortClass = abortStateSaveFailed
		return protocol.SessionEnvelope{}, err
	}
	removeDir = false

	recordStartTelemetry(rec, state, &diff, len(snap.SkippedFiles), snapshotMs, res.Warnings, endedAt)
	return ToEnvelope(state), nil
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
// and returns its wire SessionEnvelope.
func Status(repoRoot, sessionID string) (protocol.SessionEnvelope, error) {
	if repoRoot == "" {
		return protocol.SessionEnvelope{}, errors.New("repo root is required")
	}
	root := filepath.Clean(repoRoot)

	var (
		state *State
		err   error
	)
	if sessionID == "" {
		state, err = LoadLatest(root)
	} else {
		state, err = Load(root, sessionID)
	}
	if err != nil {
		return protocol.SessionEnvelope{}, err
	}
	return ToEnvelope(state), nil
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
