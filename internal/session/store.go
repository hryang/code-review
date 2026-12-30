package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/statefs"
)

const stateFileName = "session.json"

// ErrSessionNotFound is returned when the requested or latest session cannot be found.
var ErrSessionNotFound = errors.New("review session not found")

// State is the full persisted Review Session ledger stored in session.json.
type State struct {
	SchemaVersion                  int                           `json:"schema_version"`
	SessionID                      string                        `json:"session_id"`
	SessionStatus                  protocol.SessionStatus        `json:"session_status"`
	ExitCode                       int                           `json:"exit_code"`
	Round                          int                           `json:"round"`
	BaseRef                        string                        `json:"base_ref"`
	BaseTreeSHA                    string                        `json:"base_tree_sha"`
	TreeSHA                        string                        `json:"tree_sha"`
	RoundTreeSHAs                  []string                      `json:"round_tree_shas"`
	Round1NetLines                 int                           `json:"round1_net_lines"`
	Round1Files                    []string                      `json:"round1_files,omitempty"`
	FilesChangedAfterRound1        []string                      `json:"files_changed_after_round1,omitempty"`
	CumulativeDeltaLines           int                           `json:"cumulative_delta_lines"`
	FinalCheckDone                 bool                          `json:"final_check_done"`
	EmptyDiff                      bool                          `json:"empty_diff"`
	ResolvedSpecPath               string                        `json:"resolved_spec_path"`
	ResolvedSpecPaths              []string                      `json:"resolved_spec_paths,omitempty"`
	NoExecVerify                   bool                          `json:"no_exec_verify"`
	ResumeToken                    string                        `json:"resume_token"`
	RunnerConversations            []string                      `json:"runner_conversations,omitempty"`
	EscalationReason               *string                       `json:"escalation_reason"`
	PendingEmpiricalFailure        bool                          `json:"pending_empirical_failure"`
	EmpiricalFailureTargets        []string                      `json:"empirical_failure_targets,omitempty"`
	PendingEmpiricalFailureStrikes int                           `json:"pending_empirical_failure_strikes,omitempty"`
	Findings                       []protocol.Finding            `json:"findings"`
	SuppressedByPrecedent          []protocol.SuppressedFinding  `json:"suppressed_by_precedent"`
	CandidatePrecedents            []protocol.CandidatePrecedent `json:"candidate_precedents"`
	LensRuns                       []protocol.LensRunSummary     `json:"lens_runs"`
	Warnings                       []protocol.Warning            `json:"warnings"`
	SkippedFiles                   []snapshot.SkippedFile        `json:"skipped_files"`
	NextFindingSeq                 int                           `json:"next_finding_seq"`
	NextActionHint                 string                        `json:"next_action_hint"`
	CumulativeInputTokens          int64                         `json:"cumulative_input_tokens,omitempty"`
	CumulativeOutputTokens         int64                         `json:"cumulative_output_tokens,omitempty"`
	TokenBudgetResetInputs         int64                         `json:"token_budget_reset_input_tokens,omitempty"`
	CreatedAt                      time.Time                     `json:"created_at"`
	UpdatedAt                      time.Time                     `json:"updated_at"`
}

// Rel returns the RepoStateDir-relative path for the given session ID.
func Rel(root *statefs.RepoRoot, sessionID string) string {
	return root.WorktreeRel(sessionsDirName, sessionID)
}

// Dir returns the absolute CR_HOME directory path for the given session ID.
func Dir(root *statefs.RepoRoot, sessionID string) string {
	return filepath.Join(root.Layout().RepoStateDir, filepath.FromSlash(Rel(root, sessionID)))
}

// NewSessionID generates a sequential session ID in the form sess_YYYYMMDD_NN.
// The sequence is shared across all worktrees of the repository so the same
// session ID can never collide in the repository-level telemetry ledgers.
func NewSessionID(root *statefs.RepoRoot, now time.Time) (string, error) {
	if root == nil {
		return "", errors.New("statefs repo root is required")
	}
	prefix := fmt.Sprintf("sess_%s_", now.UTC().Format("20060102"))
	maxSeq, err := maxSessionSequenceInDir(root, root.WorktreeRel(sessionsDirName), prefix)
	if err != nil {
		return "", err
	}
	worktreesRel := "worktrees"
	entries, err := root.ReadDir(worktreesRel)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read worktrees dir %s: %w", worktreesRel, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sessionsRel := path.Join(worktreesRel, entry.Name(), sessionsDirName)
		seq, seqErr := maxSessionSequenceInDir(root, sessionsRel, prefix)
		if seqErr != nil {
			return "", seqErr
		}
		if seq > maxSeq {
			maxSeq = seq
		}
	}
	return fmt.Sprintf("%s%02d", prefix, maxSeq+1), nil
}

func maxSessionSequenceInDir(root *statefs.RepoRoot, sessionsRel, prefix string) (int, error) {
	entries, err := root.ReadDir(sessionsRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("read sessions dir %s: %w", sessionsRel, err)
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
		seq, parseErr := strconv.Atoi(strings.TrimPrefix(name, prefix))
		if parseErr == nil && seq > maxSeq {
			maxSeq = seq
		}
	}
	return maxSeq, nil
}

// Save atomically persists state to worktrees/<wt-hash8>/sessions/<session-id>/session.json.
func Save(root *statefs.RepoRoot, state *State) error {
	if root == nil {
		return errors.New("statefs repo root is required")
	}
	if state == nil {
		return errors.New("session state is nil")
	}
	if err := validateSessionID(state.SessionID); err != nil {
		return err
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal session state: %w", err)
	}
	data = append(data, '\n')

	destRel := path.Join(Rel(root, state.SessionID), stateFileName)
	return root.WriteFileAtomic(destRel, data, 0o600)
}

// Load reads and parses session.json for the specified sessionID.
func Load(root *statefs.RepoRoot, sessionID string) (*State, error) {
	if root == nil {
		return nil, ErrSessionNotFound
	}
	if err := validateSessionID(sessionID); err != nil {
		return nil, err
	}
	destRel := path.Join(Rel(root, sessionID), stateFileName)
	data, err := root.ReadFile(destRel)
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
	for i := range state.Findings {
		f := &state.Findings[i]
		f.VerificationLevel, f.RequiresVerification = protocol.NormalizeVerification(f.VerificationLevel, f.RequiresVerification)
	}
	state.ResolvedSpecPaths = EffectiveResolvedSpecPaths(state.ResolvedSpecPath, state.ResolvedSpecPaths)
	if state.ResolvedSpecPath == "" && len(state.ResolvedSpecPaths) > 0 {
		state.ResolvedSpecPath = state.ResolvedSpecPaths[0]
	}
	return &state, nil
}

// LoadLatest returns the most recently updated persisted Review Session.
func LoadLatest(root *statefs.RepoRoot) (*State, error) {
	return LoadLatestWithDiag(root, nil)
}

// LoadLatestWithDiag returns the most recently updated valid persisted Review Session,
// skipping unreadable or corrupt session entries and emitting at most one single-line
// diagnostic to stderr when any corrupt sessions were skipped.
func LoadLatestWithDiag(root *statefs.RepoRoot, stderr io.Writer) (*State, error) {
	if root == nil {
		return nil, ErrSessionNotFound
	}
	sessionsRel := root.WorktreeRel(sessionsDirName)
	entries, err := root.ReadDir(sessionsRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrSessionNotFound
		}
		return nil, fmt.Errorf("read sessions dir %s: %w", sessionsRel, err)
	}

	var (
		latest  *State
		corrupt []string
	)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		st, loadErr := Load(root, entry.Name())
		if loadErr != nil {
			if errors.Is(loadErr, ErrSessionNotFound) {
				continue
			}
			corrupt = append(corrupt, singleLineDiag(fmt.Sprintf("%s: %s", entry.Name(), loadErr.Error())))
			continue
		}
		if latest == nil || isNewerState(st, latest) {
			latest = st
		}
	}
	if len(corrupt) > 0 && stderr != nil {
		_, _ = fmt.Fprintf(stderr, "session: skipped %d corrupt session(s) (%s)\n", len(corrupt), corrupt[0])
	}
	if latest == nil {
		return nil, ErrSessionNotFound
	}
	return latest, nil
}

// WritePatch atomically writes round-<k>.patch and, when round >= 2,
// round-<k>.delta.patch inside the session directory under CR_HOME.
func WritePatch(root *statefs.RepoRoot, sessionID string, round int, netDiff, deltaDiff string) (netPath, deltaPath string, err error) {
	netPath, err = writeRoundPatchFile(root, sessionID, round, fmt.Sprintf("round-%d.patch", round), netDiff)
	if err != nil {
		return "", "", err
	}
	if round >= 2 {
		deltaPath, err = writeRoundPatchFile(root, sessionID, round, fmt.Sprintf("round-%d.delta.patch", round), deltaDiff)
		if err != nil {
			return "", "", err
		}
	}
	return netPath, deltaPath, nil
}

func writeRoundPatchFile(root *statefs.RepoRoot, sessionID string, round int, fileName, content string) (string, error) {
	if root == nil {
		return "", errors.New("statefs repo root is required")
	}
	if err := validateSessionID(sessionID); err != nil {
		return "", err
	}
	if round < 1 {
		return "", fmt.Errorf("invalid round number %d", round)
	}
	rel := path.Join(Rel(root, sessionID), fileName)
	if err := root.WriteFileAtomic(rel, []byte(content), 0o600); err != nil {
		return "", err
	}
	return filepath.Join(root.Layout().RepoStateDir, filepath.FromSlash(rel)), nil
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
		SchemaVersion:                  state.SchemaVersion,
		SessionID:                      state.SessionID,
		SessionStatus:                  state.SessionStatus,
		ExitCode:                       state.ExitCode,
		Round:                          state.Round,
		BaseRef:                        state.BaseRef,
		TreeSHA:                        state.TreeSHA,
		EmptyDiff:                      state.EmptyDiff,
		ResolvedSpecPath:               state.ResolvedSpecPath,
		ResolvedSpecPaths:              EffectiveResolvedSpecPaths(state.ResolvedSpecPath, state.ResolvedSpecPaths),
		Counts:                         ComputeCounts(findings),
		EscalationReason:               state.EscalationReason,
		PendingEmpiricalFailure:        state.PendingEmpiricalFailure,
		EmpiricalFailureTargets:        slices.Clone(state.EmpiricalFailureTargets),
		PendingEmpiricalFailureStrikes: state.PendingEmpiricalFailureStrikes,
		Findings:                       findings,
		SuppressedByPrecedent:          suppressed,
		CandidatePrecedents:            candidates,
		LensRuns:                       lensRuns,
		Warnings:                       warnings,
		NextActionHint:                 state.NextActionHint,
	}
}

// EffectiveResolvedSpecPaths returns the normalized resolved Spec path list,
// falling back to the legacy single resolved_spec_path value for older sessions.
func EffectiveResolvedSpecPaths(single string, many []string) []string {
	out := make([]string, 0, len(many)+1)
	seen := make(map[string]bool, len(many)+1)
	add := func(raw string) {
		norm := normalizeSpecPath(raw)
		if norm == "" || seen[norm] {
			return
		}
		seen[norm] = true
		out = append(out, norm)
	}
	for _, p := range many {
		add(p)
	}
	add(single)
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeSpecPath(raw string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	if trimmed == "" {
		return ""
	}
	trimmed = strings.TrimPrefix(trimmed, "./")
	cleaned := path.Clean(trimmed)
	if cleaned == "." {
		return ""
	}
	return cleaned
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

// BudgetInputTokens returns the input token consumption since the last
// session-level token budget uphold reset, while CumulativeInputTokens keeps
// the full-session total used for outcomes.jsonl ledger equality.
func (s *State) BudgetInputTokens() int64 {
	if s == nil {
		return 0
	}
	return max(0, s.CumulativeInputTokens-s.TokenBudgetResetInputs)
}

// RecordResumeToken sets the active ResumeToken and appends it to RunnerConversations if new.
func (s *State) RecordResumeToken(token string) {
	if s == nil {
		return
	}
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return
	}
	s.ResumeToken = trimmed
	if !slices.Contains(s.RunnerConversations, trimmed) {
		s.RunnerConversations = append(s.RunnerConversations, trimmed)
	}
}

// RetireResumeToken clears the active ResumeToken and returns it for best-effort cleanup
// unless keep is true.
func (s *State) RetireResumeToken(keep bool) []string {
	if s == nil {
		return nil
	}
	old := strings.TrimSpace(s.ResumeToken)
	s.ResumeToken = ""
	if keep || old == "" {
		return nil
	}
	s.RunnerConversations = slices.DeleteFunc(s.RunnerConversations, func(id string) bool {
		return strings.TrimSpace(id) == old
	})
	return []string{old}
}

// DrainRunnerConversations clears all tracked Lead Reviewer conversation IDs and returns
// them for best-effort cleanup unless keep is true.
func (s *State) DrainRunnerConversations(keep bool) []string {
	if s == nil || keep {
		return nil
	}
	seen := make(map[string]bool, len(s.RunnerConversations)+1)
	var out []string
	add := func(raw string) {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, id := range s.RunnerConversations {
		add(id)
	}
	add(s.ResumeToken)
	s.RunnerConversations = nil
	s.ResumeToken = ""
	return out
}

func cleanOrchestratorConversations(ctx context.Context, orch protocol.ReviewOrchestrator, ids []string) {
	if len(ids) == 0 || orch == nil {
		return
	}
	if cleaner, ok := orch.(protocol.SessionConversationCleaner); ok {
		cleaner.CleanSessionConversations(ctx, ids)
	}
}

func validateSessionID(id string) error {
	if id == "" || strings.Contains(id, "/") || strings.Contains(id, `\`) || strings.Contains(id, "..") {
		return fmt.Errorf("invalid session id %q", id)
	}
	return nil
}

func singleLineDiag(msg string) string {
	s := strings.ReplaceAll(msg, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.Join(strings.Fields(s), " ")
}
