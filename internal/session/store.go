package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/snapshot"
)

const stateFileName = "session.json"

// ErrSessionNotFound is returned when the requested or latest session cannot be found.
var ErrSessionNotFound = errors.New("review session not found")

// State is the full persisted Review Session ledger stored in session.json.
type State struct {
	SchemaVersion         int                           `json:"schema_version"`
	SessionID             string                        `json:"session_id"`
	SessionStatus         protocol.SessionStatus        `json:"session_status"`
	ExitCode              int                           `json:"exit_code"`
	Round                 int                           `json:"round"`
	BaseRef               string                        `json:"base_ref"`
	BaseTreeSHA           string                        `json:"base_tree_sha"`
	TreeSHA               string                        `json:"tree_sha"`
	RoundTreeSHAs         []string                      `json:"round_tree_shas"`
	Round1NetLines        int                           `json:"round1_net_lines"`
	CumulativeDeltaLines  int                           `json:"cumulative_delta_lines"`
	FinalCheckDone        bool                          `json:"final_check_done"`
	EmptyDiff             bool                          `json:"empty_diff"`
	ResolvedSpecPath      string                        `json:"resolved_spec_path"`
	NoExecVerify          bool                          `json:"no_exec_verify"`
	ResumeToken           string                        `json:"resume_token"`
	EscalationReason      *string                       `json:"escalation_reason"`
	Findings              []protocol.Finding            `json:"findings"`
	SuppressedByPrecedent []protocol.SuppressedFinding  `json:"suppressed_by_precedent"`
	CandidatePrecedents   []protocol.CandidatePrecedent `json:"candidate_precedents"`
	LensRuns              []protocol.LensRunSummary     `json:"lens_runs"`
	Warnings              []protocol.Warning            `json:"warnings"`
	SkippedFiles          []snapshot.SkippedFile        `json:"skipped_files"`
	NextFindingSeq        int                           `json:"next_finding_seq"`
	NextActionHint        string                        `json:"next_action_hint"`
	CreatedAt             time.Time                     `json:"created_at"`
	UpdatedAt             time.Time                     `json:"updated_at"`
}

// Dir returns the local directory path for the given session ID.
func Dir(repoRoot, sessionID string) string {
	return filepath.Clean(filepath.Join(repoRoot, reviewDirName, sessionsDirName, sessionID))
}

// NewSessionID generates a sequential session ID in the form sess_YYYYMMDD_NN.
func NewSessionID(repoRoot string, now time.Time) (string, error) {
	prefix := fmt.Sprintf("sess_%s_", now.UTC().Format("20060102"))
	sessionsDir := filepath.Join(filepath.Clean(repoRoot), reviewDirName, sessionsDirName)
	entries, err := os.ReadDir(sessionsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read sessions dir %s: %w", sessionsDir, err)
	}

	maxSeq := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		suffix := strings.TrimPrefix(name, prefix)
		seq, parseErr := strconv.Atoi(suffix)
		if parseErr == nil && seq > maxSeq {
			maxSeq = seq
		}
	}
	return fmt.Sprintf("%s%02d", prefix, maxSeq+1), nil
}

// Save atomically persists state to .review/sessions/<session-id>/session.json
// using a same-directory temporary file and os.Rename.
func Save(repoRoot string, state *State) error {
	if state == nil {
		return errors.New("session state is nil")
	}
	if err := validateSessionID(state.SessionID); err != nil {
		return err
	}

	dir := Dir(repoRoot, state.SessionID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create session dir %s: %w", dir, err)
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal session state: %w", err)
	}
	data = append(data, '\n')

	dest := filepath.Join(dir, stateFileName)
	return writeFileAtomic(dest, data)
}

// Load reads and parses session.json for the specified sessionID.
func Load(repoRoot, sessionID string) (*State, error) {
	if err := validateSessionID(sessionID); err != nil {
		return nil, err
	}
	dest := filepath.Clean(filepath.Join(Dir(repoRoot, sessionID), stateFileName))
	data, err := os.ReadFile(dest)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
		}
		return nil, fmt.Errorf("read session %s: %w", sessionID, err)
	}

	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parse session %s: %w", sessionID, err)
	}
	return &state, nil
}

// LoadLatest returns the most recently updated persisted Review Session.
func LoadLatest(repoRoot string) (*State, error) {
	sessionsDir := filepath.Clean(filepath.Join(repoRoot, reviewDirName, sessionsDirName))
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrSessionNotFound
		}
		return nil, fmt.Errorf("read sessions dir %s: %w", sessionsDir, err)
	}

	var latest *State
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		st, loadErr := Load(repoRoot, entry.Name())
		if loadErr != nil {
			if errors.Is(loadErr, ErrSessionNotFound) {
				continue
			}
			return nil, loadErr
		}
		if latest == nil || isNewerState(st, latest) {
			latest = st
		}
	}
	if latest == nil {
		return nil, ErrSessionNotFound
	}
	return latest, nil
}

// WritePatch atomically writes round-<k>.patch and, when round >= 2,
// round-<k>.delta.patch inside the session directory.
func WritePatch(repoRoot, sessionID string, round int, netDiff, deltaDiff string) (netPath, deltaPath string, err error) {
	if err := validateSessionID(sessionID); err != nil {
		return "", "", err
	}
	if round < 1 {
		return "", "", fmt.Errorf("invalid round number %d", round)
	}

	dir := Dir(repoRoot, sessionID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", "", fmt.Errorf("create session dir %s: %w", dir, err)
	}

	netPath = filepath.Join(dir, fmt.Sprintf("round-%d.patch", round))
	if err := writeFileAtomic(netPath, []byte(netDiff)); err != nil {
		return "", "", err
	}

	if round >= 2 {
		deltaPath = filepath.Join(dir, fmt.Sprintf("round-%d.delta.patch", round))
		if err := writeFileAtomic(deltaPath, []byte(deltaDiff)); err != nil {
			return "", "", err
		}
	}
	return netPath, deltaPath, nil
}

// FormatFindingID formats a 1-based sequence number into a stable Finding ID (e.g. F-001).
func FormatFindingID(seq int) string {
	return fmt.Sprintf("F-%03d", seq)
}

// ComputeCounts aggregates blocking and advisory Finding counts using protocol rules.
func ComputeCounts(findings []protocol.Finding) protocol.Counts {
	var counts protocol.Counts
	for i := range findings {
		f := &findings[i]
		switch f.Severity {
		case protocol.SeverityAdvisory:
			counts.AdvisoryTotal++
		case protocol.SeverityBlocking:
			switch f.Status {
			case protocol.FindingStatusOpen, protocol.FindingStatusPartial:
				counts.BlockingOpen++
			case protocol.FindingStatusFixed,
				protocol.FindingStatusRebuttalAccepted,
				protocol.FindingStatusOverruled,
				protocol.FindingStatusExempted:
				counts.BlockingFixed++
			case protocol.FindingStatusEscalated:
				counts.BlockingEscalated++
			}
		}
	}
	return counts
}

// ToEnvelope converts a persisted State into the CLI SessionEnvelope wire payload.
func ToEnvelope(state *State) protocol.SessionEnvelope {
	findings := state.Findings
	if findings == nil {
		findings = []protocol.Finding{}
	}
	suppressed := state.SuppressedByPrecedent
	if suppressed == nil {
		suppressed = []protocol.SuppressedFinding{}
	}
	candidates := state.CandidatePrecedents
	if candidates == nil {
		candidates = []protocol.CandidatePrecedent{}
	}
	lensRuns := state.LensRuns
	if lensRuns == nil {
		lensRuns = []protocol.LensRunSummary{}
	}
	warnings := state.Warnings
	if warnings == nil {
		warnings = []protocol.Warning{}
	}

	return protocol.SessionEnvelope{
		SchemaVersion:         state.SchemaVersion,
		SessionID:             state.SessionID,
		SessionStatus:         state.SessionStatus,
		ExitCode:              state.ExitCode,
		Round:                 state.Round,
		BaseRef:               state.BaseRef,
		TreeSHA:               state.TreeSHA,
		EmptyDiff:             state.EmptyDiff,
		ResolvedSpecPath:      state.ResolvedSpecPath,
		Counts:                ComputeCounts(findings),
		EscalationReason:      state.EscalationReason,
		Findings:              findings,
		SuppressedByPrecedent: suppressed,
		CandidatePrecedents:   candidates,
		LensRuns:              lensRuns,
		Warnings:              warnings,
		NextActionHint:        state.NextActionHint,
	}
}

func isNewerState(candidate, current *State) bool {
	if candidate.UpdatedAt.After(current.UpdatedAt) {
		return true
	}
	if candidate.UpdatedAt.Before(current.UpdatedAt) {
		return false
	}
	return candidate.SessionID > current.SessionID
}

func validateSessionID(id string) error {
	if id == "" || strings.Contains(id, "/") || strings.Contains(id, `\`) || strings.Contains(id, "..") {
		return fmt.Errorf("invalid session id %q", id)
	}
	return nil
}

func writeFileAtomic(destPath string, data []byte) error {
	cleanDest := filepath.Clean(destPath)
	dir := filepath.Dir(cleanDest)
	tmp, err := os.CreateTemp(dir, filepath.Base(cleanDest)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file %s: %w", tmpName, err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, cleanDest); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpName, cleanDest, err)
	}
	cleanup = false
	return nil
}
