package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/telemetry"
)

// ResolveOptions configures a human arbitration ruling executed via Resolve.
type ResolveOptions struct {
	RepoRoot             string
	HomeDir              string
	CRHome               string
	ConfigPath           string
	SessionID            string
	FindingID            string
	Action               protocol.ResolveAction
	Note                 string
	Scopes               []string
	DraftPrecedent       bool
	NoTelemetry          bool
	CleanConversationsFn func(ctx context.Context, ids []string)
	Stderr               io.Writer
	Now                  func() time.Time
}

// ResolveResult holds the updated session envelope and any repo-wide Precedent promotion hints.
type ResolveResult struct {
	Envelope       protocol.SessionEnvelope `json:"envelope"`
	PromotionHints []string                 `json:"promotion_hints,omitempty"`
}

// Resolve acquires workspace.lock, applies a human ruling (uphold, overrule, or exempt)
// to one escalated Finding, drafts any resulting candidate Precedent, updates the
// session status, persists session.json atomically, and records telemetry.
func Resolve(ctx context.Context, opts *ResolveOptions) (ResolveResult, error) {
	if err := ctx.Err(); err != nil {
		return ResolveResult{}, err
	}
	if opts == nil || opts.RepoRoot == "" {
		return ResolveResult{}, errors.New("repo root is required")
	}
	if !opts.Action.Valid() {
		return ResolveResult{}, fmt.Errorf("invalid resolve action %q (must be uphold, overrule, or exempt)", opts.Action)
	}

	root := filepath.Clean(opts.RepoRoot)
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	senv, err := openLockedSessionEnv(ctx, root, opts.CRHome, opts.HomeDir, opts.ConfigPath, opts.NoTelemetry, opts.Stderr, nowFn)
	if err != nil {
		return ResolveResult{}, err
	}
	defer senv.close()

	state, err := loadTargetSession(senv.stateRoot, opts.SessionID, opts.Stderr)
	if err != nil {
		return ResolveResult{}, err
	}
	if state.SessionStatus != protocol.SessionStatusEscalated {
		return ResolveResult{}, fmt.Errorf("session %s is %s; resolve requires ESCALATED session", state.SessionID, state.SessionStatus)
	}
	if res, handled, sessionErr := maybeResolveSessionLevel(ctx, &senv, state, opts, nowFn); handled {
		return res, sessionErr
	}

	finding, err := findEscalatedFinding(state, opts.FindingID)
	if err != nil {
		return ResolveResult{}, err
	}

	now := nowFn().UTC()
	hints, err := applyResolveAction(senv.stateRoot, state, finding, opts, now)
	if err != nil {
		return ResolveResult{}, err
	}

	finalizeResolveState(state, senv.cfg.Session.StalledFixLimit)
	state.UpdatedAt = now

	var retired []string
	if state.SessionStatus == protocol.SessionStatusApproved {
		retired = append(retired, state.DrainRunnerConversations(senv.cfg.Session.KeepRunnerSessions)...)
	}

	if err := Save(senv.stateRoot, state); err != nil {
		return ResolveResult{}, err
	}
	if opts.CleanConversationsFn != nil && len(retired) > 0 {
		opts.CleanConversationsFn(ctx, retired)
	}

	senv.rec.RecordRoundLifecycle(state.SessionID, state.Round, &telemetry.RoundLifecyclePayload{
		Phase:             telemetry.PhaseResolve,
		ResolvedSpecFound: state.ResolvedSpecPath != "",
	})
	if state.SessionStatus == protocol.SessionStatusApproved {
		senv.rec.RecordOutcome(BuildOutcome(state, now))
	}

	return ResolveResult{
		Envelope:       ToEnvelope(state),
		PromotionHints: hints,
	}, nil
}

func maybeResolveSessionLevel(
	ctx context.Context,
	senv *lockedSessionEnv,
	state *State,
	opts *ResolveOptions,
	nowFn func() time.Time,
) (ResolveResult, bool, error) {
	if strings.TrimSpace(opts.FindingID) != "" {
		return ResolveResult{}, false, nil
	}
	if state.EscalationReason != nil && *state.EscalationReason == protocol.EscalationReasonTokenBudgetExceeded {
		res, err := resolveSessionLevelTokenBudget(ctx, senv, state, nowFn)
		return res, true, err
	}
	if IsSessionLevelEmpiricalEscalation(state) {
		res, err := resolveSessionLevelEmpiricalFailure(senv, state, opts, nowFn)
		return res, true, err
	}
	return ResolveResult{}, false, nil
}

// IsSessionLevelEmpiricalEscalation reports whether the session is in the
// session-level empirical-verification escalation state without a Finding-level
// escalation.
func IsSessionLevelEmpiricalEscalation(state *State) bool {
	if state == nil {
		return false
	}
	if state.EscalationReason != nil && *state.EscalationReason == protocol.EscalationReasonEmpiricalVerificationStalled {
		return true
	}
	if !state.PendingEmpiricalFailure {
		return false
	}
	for i := range state.Findings {
		if state.Findings[i].Status == protocol.FindingStatusEscalated {
			return false
		}
	}
	return true
}

func resolveSessionLevelEmpiricalFailure(
	senv *lockedSessionEnv,
	state *State,
	opts *ResolveOptions,
	nowFn func() time.Time,
) (ResolveResult, error) {
	now := nowFn().UTC()
	note := strings.TrimSpace(opts.Note)
	switch opts.Action {
	case protocol.ResolveActionUphold:
		state.PendingEmpiricalFailureStrikes = 0
		state.EscalationReason = nil
	case protocol.ResolveActionOverrule, protocol.ResolveActionExempt:
		if note == "" {
			return ResolveResult{}, fmt.Errorf("--note is required to %s a pending empirical verification failure", opts.Action)
		}
		state.PendingEmpiricalFailure = false
		state.EmpiricalFailureTargets = nil
		state.PendingEmpiricalFailureStrikes = 0
		state.EscalationReason = nil
	default:
		return ResolveResult{}, fmt.Errorf("invalid resolve action %q (must be uphold, overrule, or exempt)", opts.Action)
	}
	finalizeResolveState(state, senv.cfg.Session.StalledFixLimit)
	state.UpdatedAt = now
	if err := Save(senv.stateRoot, state); err != nil {
		return ResolveResult{}, err
	}
	senv.rec.RecordRoundLifecycle(state.SessionID, state.Round, &telemetry.RoundLifecyclePayload{
		Phase:             telemetry.PhaseResolve,
		ResolvedSpecFound: state.ResolvedSpecPath != "",
	})
	if state.SessionStatus == protocol.SessionStatusApproved {
		senv.rec.RecordOutcome(BuildOutcome(state, now))
	}
	return ResolveResult{Envelope: ToEnvelope(state)}, nil
}

func resolveSessionLevelTokenBudget(_ context.Context, senv *lockedSessionEnv, state *State, nowFn func() time.Time) (ResolveResult, error) {
	now := nowFn().UTC()
	state.TokenBudgetResetInputs = state.CumulativeInputTokens
	state.EscalationReason = nil
	finalizeResolveState(state, senv.cfg.Session.StalledFixLimit)
	state.UpdatedAt = now
	if err := Save(senv.stateRoot, state); err != nil {
		return ResolveResult{}, err
	}
	senv.rec.RecordRoundLifecycle(state.SessionID, state.Round, &telemetry.RoundLifecyclePayload{
		Phase:             telemetry.PhaseResolve,
		ResolvedSpecFound: state.ResolvedSpecPath != "",
	})
	if state.SessionStatus == protocol.SessionStatusApproved {
		senv.rec.RecordOutcome(BuildOutcome(state, now))
	}
	return ResolveResult{Envelope: ToEnvelope(state)}, nil
}

// DraftCandidateFromNomination drafts a candidate Precedent under CR_HOME candidates/
// from a Lead Reviewer nomination for later human acceptance or rejection.
func DraftCandidateFromNomination(stateRoot *statefs.RepoRoot, nom protocol.LeadPrecedentNomination, findingID, sessionID string) (protocol.CandidatePrecedent, error) {
	id := sanitizeNominationID(nom.SuggestedID)
	if id == "" {
		id = sanitizeEscalationID(fmt.Sprintf("nom-%s-%s", sessionID, findingID))
	}

	kind := nom.Kind
	if kind == "" {
		kind = protocol.PrecedentKindExemption
	}

	scopes := normalizeResolveScopes(nom.SuggestedScope)
	p := memory.Precedent{
		ID:        id,
		Kind:      kind,
		Scope:     scopes,
		Source:    fmt.Sprintf("rebuttal:%s/%s", sessionID, findingID),
		CreatedAt: time.Now().UTC().Format(time.DateOnly),
		Body:      strings.TrimSpace(nom.Rationale),
	}
	if _, err := memory.DraftCandidate(stateRoot, p); err != nil {
		return protocol.CandidatePrecedent{}, err
	}
	return protocol.CandidatePrecedent{
		ID:     p.ID,
		Kind:   p.Kind,
		Scope:  p.Scope,
		Source: p.Source,
	}, nil
}

func loadTargetSession(stateRoot *statefs.RepoRoot, sessionID string, stderr io.Writer) (*State, error) {
	if strings.TrimSpace(sessionID) == "" {
		return LoadLatestWithDiag(stateRoot, stderr)
	}
	return Load(stateRoot, strings.TrimSpace(sessionID))
}

func findEscalatedFinding(state *State, findingID string) (*protocol.Finding, error) {
	target := strings.TrimSpace(findingID)
	if target == "" {
		return nil, errors.New("finding id is required")
	}
	for i := range state.Findings {
		if state.Findings[i].ID == target {
			f := &state.Findings[i]
			if f.Status != protocol.FindingStatusEscalated {
				return nil, fmt.Errorf("finding %s is %s; resolve requires escalated finding", f.ID, f.Status)
			}
			return f, nil
		}
	}
	return nil, fmt.Errorf("finding %s not found in session %s", target, state.SessionID)
}

func applyResolveAction(
	stateRoot *statefs.RepoRoot,
	state *State,
	f *protocol.Finding,
	opts *ResolveOptions,
	now time.Time,
) ([]string, error) {
	note := strings.TrimSpace(opts.Note)
	switch opts.Action {
	case protocol.ResolveActionUphold:
		f.RebuttalRejectCount = 0
		f.StalledFixCount = 0
		f.HumanGuidance = &note
		f.Status = protocol.FindingStatusOpen
		return nil, nil
	case protocol.ResolveActionOverrule:
		f.Status = protocol.FindingStatusOverruled
		f.HumanGuidance = &note
		if !opts.DraftPrecedent {
			return nil, nil
		}
		return draftEscalationCandidate(stateRoot, state, f, opts.Action, opts.Scopes, note, now)
	case protocol.ResolveActionExempt:
		f.Status = protocol.FindingStatusExempted
		f.HumanGuidance = &note
		return draftEscalationCandidate(stateRoot, state, f, opts.Action, opts.Scopes, note, now)
	default:
		return nil, fmt.Errorf("invalid resolve action %q (must be uphold, overrule, or exempt)", opts.Action)
	}
}

func draftEscalationCandidate(
	stateRoot *statefs.RepoRoot,
	state *State,
	f *protocol.Finding,
	action protocol.ResolveAction,
	rawScopes []string,
	note string,
	now time.Time,
) ([]string, error) {
	scopes := normalizeResolveScopes(rawScopes)
	if len(scopes) == 0 {
		scopes = []string{memory.SuggestScope(f.File)}
	}

	candID := sanitizeEscalationID(fmt.Sprintf("esc-%s-%s", state.SessionID, f.ID))
	p := memory.Precedent{
		ID:        candID,
		Kind:      protocol.PrecedentKindExemption,
		Scope:     scopes,
		Source:    "escalation:" + state.SessionID,
		CreatedAt: now.UTC().Format(time.DateOnly),
		Body:      buildEscalationCandidateBody(state.SessionID, f, action, note),
	}
	if _, err := memory.DraftCandidate(stateRoot, p); err != nil {
		return nil, err
	}

	state.CandidatePrecedents = append(state.CandidatePrecedents, protocol.CandidatePrecedent{
		ID:     p.ID,
		Kind:   p.Kind,
		Scope:  p.Scope,
		Source: p.Source,
	})

	if memory.IsRepoWide(p.Scope) {
		if hint := memory.PromotionHint(&p); hint != "" {
			return []string{hint}, nil
		}
	}
	return nil, nil
}

func finalizeResolveState(state *State, stalledFixLimit int) {
	counts := ComputeCounts(state.Findings)
	switch {
	case state.PendingEmpiricalFailure && stalledFixLimit > 0 && state.PendingEmpiricalFailureStrikes >= stalledFixLimit:
		state.SessionStatus = protocol.SessionStatusEscalated
		state.ExitCode = protocol.ExitEscalated
		reason := protocol.EscalationReasonEmpiricalVerificationStalled
		state.EscalationReason = &reason
		state.NextActionHint = fmt.Sprintf(
			"Session escalated (%s); fix failing tests or run 'cr resolve %s --action uphold|overrule|exempt'.",
			reason, state.SessionID,
		)
	case counts.BlockingEscalated > 0:
		state.SessionStatus = protocol.SessionStatusEscalated
		state.ExitCode = protocol.ExitEscalated
		if state.EscalationReason == nil || *state.EscalationReason == "" {
			reason := fmt.Sprintf("%d blocking Finding(s) escalated", counts.BlockingEscalated)
			state.EscalationReason = &reason
		}
		state.NextActionHint = fmt.Sprintf(
			"%d escalated blocking Finding(s) remain; continue with 'cr resolve %s'.",
			counts.BlockingEscalated, state.SessionID,
		)
	case counts.BlockingOpen > 0:
		state.SessionStatus = protocol.SessionStatusActive
		state.ExitCode = protocol.ExitChangesRequested
		state.EscalationReason = nil
		state.NextActionHint = fmt.Sprintf(
			"Human ruling recorded; fix %d open blocking Finding(s) and continue via 'cr reply %s --input <payload>'.",
			counts.BlockingOpen, state.SessionID,
		)
	case state.PendingEmpiricalFailure:
		state.SessionStatus = protocol.SessionStatusActive
		state.ExitCode = protocol.ExitChangesRequested
		state.EscalationReason = nil
		state.NextActionHint = empiricalPendingNextActionHint(state)
	default:
		state.SessionStatus = protocol.SessionStatusApproved
		state.ExitCode = protocol.ExitApproved
		state.EscalationReason = nil
		state.NextActionHint = "All blocking Findings resolved and review approved."
	}
}

func buildEscalationCandidateBody(sessionID string, f *protocol.Finding, action protocol.ResolveAction, note string) string {
	var b strings.Builder
	title := strings.TrimSpace(f.Title)
	if title == "" {
		title = f.ID
	}
	_, _ = fmt.Fprintf(&b, "# %s\n\n", title)
	_, _ = fmt.Fprintf(&b, "- **Session:** %s\n", sessionID)
	_, _ = fmt.Fprintf(&b, "- **Finding:** %s (%s)\n", f.ID, f.File)
	_, _ = fmt.Fprintf(&b, "- **Ruling:** %s\n", action)
	if ref := strings.TrimSpace(f.RuleOrSpecRef); ref != "" {
		_, _ = fmt.Fprintf(&b, "- **Rule/Spec Ref:** %s\n", ref)
	}
	if note != "" {
		_, _ = fmt.Fprintf(&b, "- **Rationale:** %s\n", note)
	}
	if summary := strings.TrimSpace(f.Summary); summary != "" {
		_, _ = fmt.Fprintf(&b, "\n%s\n", summary)
	}
	return strings.TrimSpace(b.String())
}

func normalizeResolveScopes(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		trimmed := strings.TrimSpace(entry)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func sanitizeEscalationID(raw string) string {
	return sanitizeIDWith(raw, func(r rune) bool {
		return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
	})
}

func sanitizeNominationID(raw string) string {
	return sanitizeIDWith(raw, func(r rune) bool {
		return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_'
	})
}

func sanitizeIDWith(raw string, keep func(rune) bool) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	b.Grow(len(lower))
	prevDash := false
	for _, r := range lower {
		if keep(r) {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-_")
}
