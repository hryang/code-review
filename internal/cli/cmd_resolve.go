package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/statefs"
)

type resolveJSONEnvelope struct {
	protocol.SessionEnvelope

	PromotionHints []string `json:"promotion_hints,omitempty"`
}

type resolveCLIArgs struct {
	sessionID      string
	findingID      string
	action         protocol.ResolveAction
	note           string
	scopes         stringSliceFlag
	draftPrecedent bool
	asJSON         bool
}

func runResolve(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	opts, showHelp, err := parseResolveArgs(args, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "resolve: %v\n", err)
		return protocol.ExitRuntimeError
	}
	if showHelp {
		printResolveHelp(stdout)
		return protocol.ExitApproved
	}

	repoRoot, err := repoRootFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "resolve: %v\n", err)
		return protocol.ExitRuntimeError
	}

	var res session.ResolveResult
	if opts.action != "" {
		res, err = executeNonInteractiveResolve(ctx, repoRoot, &opts, stderr, deps)
	} else {
		res, err = executeInteractiveResolve(ctx, repoRoot, &opts, stdin, stdout, stderr, deps)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "resolve: %v\n", err)
		return protocol.ExitRuntimeError
	}

	return emitResolveOutput(stdout, stderr, &res, opts.asJSON)
}

func parseResolveArgs(args []string, stderr io.Writer) (resolveCLIArgs, bool, error) {
	if shouldShowResolveHelp(args) {
		return resolveCLIArgs{}, true, nil
	}

	reordered := reorderFlagsBeforePositionals(args, map[string]bool{
		"--finding": true,
		"-finding":  true,
		"--action":  true,
		"-action":   true,
		"--note":    true,
		"-note":     true,
		"--scope":   true,
		"-scope":    true,
	})

	var opts resolveCLIArgs
	fs := flag.NewFlagSet("resolve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	findingID := fs.String("finding", "", "target escalated Finding ID")
	actionStr := fs.String("action", "", "arbitration action (uphold|overrule|exempt)")
	note := fs.String("note", "", "human ruling note or guidance")
	fs.Var(&opts.scopes, "scope", "precedent scope glob (repeatable)")
	draftPrecedent := fs.Bool("draft-precedent", false, "draft a candidate Precedent when overruling")
	asJSON := fs.Bool("json", false, "output structured JSON session envelope")

	if err := fs.Parse(reordered); err != nil {
		return resolveCLIArgs{}, false, err
	}
	if fs.NArg() > 1 {
		return resolveCLIArgs{}, false, fmt.Errorf("expected at most one session-id, got: %s", strings.Join(fs.Args(), " "))
	}
	if fs.NArg() == 1 {
		opts.sessionID = strings.TrimSpace(fs.Arg(0))
	}

	opts.findingID = strings.TrimSpace(*findingID)
	opts.note = *note
	opts.draftPrecedent = *draftPrecedent
	opts.asJSON = *asJSON

	if raw := strings.TrimSpace(*actionStr); raw != "" {
		action := protocol.ResolveAction(strings.ToLower(raw))
		if !action.Valid() {
			return resolveCLIArgs{}, false, fmt.Errorf("invalid --action %q (must be uphold, overrule, or exempt)", raw)
		}
		opts.action = action
	}

	return opts, false, nil
}

func shouldShowResolveHelp(args []string) bool {
	for i, arg := range args {
		if arg == "--" {
			return false
		}
		if arg == "-h" || arg == flagHelp || (i == 0 && arg == cmdHelp) {
			return true
		}
	}
	return false
}

func executeNonInteractiveResolve(
	ctx context.Context,
	repoRoot string,
	opts *resolveCLIArgs,
	stderr io.Writer,
	deps *Dependencies,
) (session.ResolveResult, error) {
	state, err := loadSessionForResolve(ctx, repoRoot, opts.sessionID, stderr, deps)
	if err != nil {
		return session.ResolveResult{}, err
	}
	if state.SessionStatus != protocol.SessionStatusEscalated {
		return session.ResolveResult{}, fmt.Errorf("session %s is %s; resolve requires ESCALATED session", state.SessionID, state.SessionStatus)
	}

	findingID := opts.findingID
	if findingID == "" && !isSessionLevelTokenBudgetEscalation(state) && !isSessionLevelEmpiricalEscalation(state) {
		findingID, err = selectSingleEscalatedID(state)
		if err != nil {
			return session.ResolveResult{}, err
		}
	}

	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		return session.ResolveResult{}, err
	}

	return session.Resolve(ctx, &session.ResolveOptions{
		RepoRoot:             repoRoot,
		HomeDir:              deps.HomeDir,
		CRHome:               crHome,
		ConfigPath:           deps.ConfigPath,
		SessionID:            state.SessionID,
		FindingID:            findingID,
		Action:               opts.action,
		Note:                 opts.note,
		Scopes:               []string(opts.scopes),
		DraftPrecedent:       opts.draftPrecedent,
		NoTelemetry:          deps.NoTelemetry,
		CleanConversationsFn: resolveCleanFn(repoRoot, deps, stderr),
		Stderr:               stderr,
		Now:                  deps.Now,
	})
}

func executeInteractiveResolve(
	ctx context.Context,
	repoRoot string,
	opts *resolveCLIArgs,
	stdin io.Reader,
	stdout, stderr io.Writer,
	deps *Dependencies,
) (session.ResolveResult, error) {
	if stdin == nil {
		return session.ResolveResult{}, errors.New("--action is required when stdin is not available")
	}

	state, err := loadSessionForResolve(ctx, repoRoot, opts.sessionID, stderr, deps)
	if err != nil {
		return session.ResolveResult{}, err
	}
	if state.SessionStatus != protocol.SessionStatusEscalated {
		return session.ResolveResult{}, fmt.Errorf("session %s is %s; resolve requires ESCALATED session", state.SessionID, state.SessionStatus)
	}

	targets, err := escalatedTargets(state, opts.findingID)
	if err != nil {
		return session.ResolveResult{}, err
	}

	promptOut := stdout
	if opts.asJSON {
		promptOut = stderr
	}
	reader := bufio.NewReader(stdin)

	var (
		lastRes  session.ResolveResult
		allHints []string
	)
	for i := range targets {
		f := &targets[i]
		res, stepErr := promptAndResolveFinding(ctx, reader, promptOut, repoRoot, state.SessionID, f, opts, stderr, deps)
		if stepErr != nil {
			return session.ResolveResult{}, stepErr
		}
		lastRes = res
		allHints = append(allHints, res.PromotionHints...)
	}

	lastRes.PromotionHints = allHints
	return lastRes, nil
}

func promptAndResolveFinding(
	ctx context.Context,
	reader *bufio.Reader,
	promptOut io.Writer,
	repoRoot, sessionID string,
	f *protocol.Finding,
	opts *resolveCLIArgs,
	stderr io.Writer,
	deps *Dependencies,
) (session.ResolveResult, error) {
	printEscalatedFindingDetails(promptOut, f)

	action, err := promptAction(reader, promptOut)
	if err != nil {
		return session.ResolveResult{}, err
	}

	note := opts.note
	if note == "" {
		note, err = promptOptionalLine(reader, promptOut, "Note (optional): ")
		if err != nil {
			return session.ResolveResult{}, err
		}
	}

	scopes := []string(opts.scopes)
	if len(scopes) == 0 && (action == protocol.ResolveActionExempt || (action == protocol.ResolveActionOverrule && opts.draftPrecedent)) {
		scopes, err = promptScopes(reader, promptOut, memory.SuggestScope(f.File))
		if err != nil {
			return session.ResolveResult{}, err
		}
	}

	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		return session.ResolveResult{}, err
	}

	return session.Resolve(ctx, &session.ResolveOptions{
		RepoRoot:             repoRoot,
		HomeDir:              deps.HomeDir,
		CRHome:               crHome,
		ConfigPath:           deps.ConfigPath,
		SessionID:            sessionID,
		FindingID:            f.ID,
		Action:               action,
		Note:                 note,
		Scopes:               scopes,
		DraftPrecedent:       opts.draftPrecedent,
		NoTelemetry:          deps.NoTelemetry,
		CleanConversationsFn: resolveCleanFn(repoRoot, deps, stderr),
		Stderr:               stderr,
		Now:                  deps.Now,
	})
}

func resolveCleanFn(repoRoot string, deps *Dependencies, stderr io.Writer) func(context.Context, []string) {
	orch, err := defaultOrchestrator(repoRoot, deps, stderr)
	if err != nil {
		return nil
	}
	cleaner, ok := orch.(protocol.SessionConversationCleaner)
	if !ok {
		return nil
	}
	return cleaner.CleanSessionConversations
}

func promptAction(reader *bufio.Reader, w io.Writer) (protocol.ResolveAction, error) {
	_, _ = fmt.Fprintf(w, "Action [uphold|overrule|exempt]: ")
	line, err := readPromptLine(reader)
	if err != nil {
		return "", fmt.Errorf("read action: %w", err)
	}
	action := protocol.ResolveAction(strings.ToLower(strings.TrimSpace(line)))
	if !action.Valid() {
		return "", fmt.Errorf("invalid action %q (must be uphold, overrule, or exempt)", line)
	}
	return action, nil
}

func promptOptionalLine(reader *bufio.Reader, w io.Writer, prompt string) (string, error) {
	_, _ = fmt.Fprint(w, prompt)
	line, err := readPromptLine(reader)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		return "", fmt.Errorf("read input: %w", err)
	}
	return line, nil
}

func promptScopes(reader *bufio.Reader, w io.Writer, suggested string) ([]string, error) {
	prompt := fmt.Sprintf("Scope glob [%s] (comma-separated, Enter for default): ", suggested)
	line, err := promptOptionalLine(reader, w, prompt)
	if err != nil {
		return nil, err
	}
	if line == "" {
		return []string{suggested}, nil
	}
	parts := strings.Split(line, ",")
	scopes := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			scopes = append(scopes, trimmed)
		}
	}
	if len(scopes) == 0 {
		return []string{suggested}, nil
	}
	return scopes, nil
}

func readPromptLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if errors.Is(err, io.EOF) && line == "" {
		return "", io.EOF
	}
	return strings.TrimSpace(line), nil
}

func loadSessionForResolve(ctx context.Context, repoRoot, sessionID string, stderr io.Writer, deps *Dependencies) (*session.State, error) {
	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		return nil, err
	}
	layout, err := statefs.ResolveLayout(ctx, crHome, repoRoot)
	if err != nil {
		return nil, err
	}
	rr, err := statefs.OpenRepoRootReadOnly(layout)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, session.ErrSessionNotFound
		}
		return nil, err
	}
	defer func() { _ = rr.Close() }()
	if sessionID == "" {
		return session.LoadLatestWithDiag(rr, stderr)
	}
	return session.Load(rr, sessionID)
}

func isSessionLevelTokenBudgetEscalation(state *session.State) bool {
	if state == nil || state.EscalationReason == nil || *state.EscalationReason != protocol.EscalationReasonTokenBudgetExceeded {
		return false
	}
	for i := range state.Findings {
		if state.Findings[i].Status == protocol.FindingStatusEscalated {
			return false
		}
	}
	return true
}

func isSessionLevelEmpiricalEscalation(state *session.State) bool {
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

func selectSingleEscalatedID(state *session.State) (string, error) {
	var ids []string
	for i := range state.Findings {
		if state.Findings[i].Status == protocol.FindingStatusEscalated {
			ids = append(ids, state.Findings[i].ID)
		}
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("session %s has no escalated findings", state.SessionID)
	case 1:
		return ids[0], nil
	default:
		return "", fmt.Errorf("session %s has multiple escalated findings (%s); specify --finding <id>", state.SessionID, strings.Join(ids, ", "))
	}
}

func escalatedTargets(state *session.State, findingID string) ([]protocol.Finding, error) {
	var targets []protocol.Finding
	for i := range state.Findings {
		f := &state.Findings[i]
		if findingID != "" && f.ID == findingID {
			if f.Status != protocol.FindingStatusEscalated {
				return nil, fmt.Errorf("finding %s is %s; resolve requires escalated finding", f.ID, f.Status)
			}
			return []protocol.Finding{*f}, nil
		}
		if findingID == "" && f.Status == protocol.FindingStatusEscalated {
			targets = append(targets, *f)
		}
	}
	if findingID != "" {
		return nil, fmt.Errorf("finding %s not found in session %s", findingID, state.SessionID)
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("session %s has no escalated findings", state.SessionID)
	}
	return targets, nil
}

func printEscalatedFindingDetails(w io.Writer, f *protocol.Finding) {
	_, _ = fmt.Fprintf(w, "\n=== Escalated Finding %s ===\n", f.ID)
	_, _ = fmt.Fprintf(w, "Location: %s\n", formatFindingLocation(f))
	_, _ = fmt.Fprintf(w, "Title:    %s\n", f.Title)
	if f.Summary != "" {
		_, _ = fmt.Fprintf(w, "Summary:  %s\n", f.Summary)
	}
	if f.Evidence != "" {
		_, _ = fmt.Fprintf(w, "Evidence: %s\n", f.Evidence)
	}
	if f.RuleOrSpecRef != "" {
		_, _ = fmt.Fprintf(w, "Ref:      %s\n", f.RuleOrSpecRef)
	}
	_, _ = fmt.Fprintf(w, "Stall:    rebuttal_reject_count=%d stalled_fix_count=%d\n",
		f.RebuttalRejectCount, f.StalledFixCount)
	if f.LastReviewerNote != nil && *f.LastReviewerNote != "" {
		_, _ = fmt.Fprintf(w, "Reviewer: %s\n", *f.LastReviewerNote)
	}
}

func emitResolveOutput(stdout, stderr io.Writer, res *session.ResolveResult, asJSON bool) int {
	if asJSON {
		env := resolveJSONEnvelope{
			SessionEnvelope: res.Envelope,
			PromotionHints:  res.PromotionHints,
		}
		if err := writeJSON(stdout, env); err != nil {
			_, _ = fmt.Fprintf(stderr, "resolve: %v\n", err)
			return protocol.ExitRuntimeError
		}
		return res.Envelope.ExitCode
	}

	printSessionSummary(stdout, &res.Envelope)
	if len(res.Envelope.CandidatePrecedents) > 0 {
		_, _ = fmt.Fprintf(stdout, "\nCandidate Precedents:\n")
		for i := range res.Envelope.CandidatePrecedents {
			c := &res.Envelope.CandidatePrecedents[i]
			_, _ = fmt.Fprintf(stdout, "  - %s (%s) scope=[%s] source=%s\n",
				c.ID, c.Kind, strings.Join(c.Scope, ", "), c.Source)
		}
	}
	for _, hint := range res.PromotionHints {
		_, _ = fmt.Fprintf(stdout, "\nHint: %s\n", hint)
	}
	return res.Envelope.ExitCode
}

func printResolveHelp(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Usage:
  cr resolve [<session-id>] [--finding <id>] [--action uphold|overrule|exempt] [--note <text>] [--scope <glob>]... [--draft-precedent] [--json]

Flags:
  --finding <id>      Target escalated Finding ID (auto-selected if only one)
  --action <action>   Arbitration ruling: uphold, overrule, or exempt
  --note <text>       Human ruling note or guidance for the next round
  --scope <glob>      Precedent scope glob (repeatable; defaults to <dir>/**)
  --draft-precedent   Draft a candidate Precedent when overruling
  --json              Output structured JSON session envelope
  -h, --help          Show help
`)
}
