package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/learn"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/statefs"
)

type learnListEnvelope struct {
	SchemaVersion int                `json:"schema_version"`
	RepoStateDir  string             `json:"repo_state_dir"`
	Precedents    []memory.Precedent `json:"precedents"`
	Candidates    []memory.Precedent `json:"candidates"`
	Warnings      []protocol.Warning `json:"warnings"`
}

type learnAcceptEnvelope struct {
	SchemaVersion int              `json:"schema_version"`
	Precedent     memory.Precedent `json:"precedent"`
	PromotionHint string           `json:"promotion_hint,omitempty"`
}

type learnRejectEnvelope struct {
	SchemaVersion int    `json:"schema_version"`
	ID            string `json:"id"`
	Rejected      bool   `json:"rejected"`
}

type learnRemoveEnvelope struct {
	SchemaVersion int      `json:"schema_version"`
	DryRun        bool     `json:"dry_run"`
	RemovedIDs    []string `json:"removed_ids"`
	MissingIDs    []string `json:"missing_ids"`
}

func runLearn(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		if len(args) > 0 && (args[0] == "-h" || args[0] == flagHelp) {
			printLearnHelp(stdout)
			return protocol.ExitApproved
		}
		return runLearnMine(ctx, args, stdout, stderr, deps)
	}

	sub := args[0]
	subArgs := args[1:]

	const cmdList = "list"
	switch sub {
	case cmdHelp:
		printLearnHelp(stdout)
		return protocol.ExitApproved
	case cmdList:
		return runLearnList(ctx, subArgs, stdout, stderr, deps)
	case "accept":
		return runLearnAccept(ctx, subArgs, stdout, stderr, deps)
	case "reject":
		return runLearnReject(ctx, subArgs, stdout, stderr, deps)
	case "rm":
		return runLearnRemove(ctx, subArgs, stdout, stderr, deps)
	default:
		_, _ = fmt.Fprintf(stderr, "learn: unknown subcommand %q (expected list, accept, reject, or rm, or flags for PR mining)\n", sub)
		return protocol.ExitRuntimeError
	}
}

func runLearnMine(ctx context.Context, args []string, stdout, stderr io.Writer, deps *Dependencies) int {
	fs := flag.NewFlagSet("learn", flag.ContinueOnError)
	fs.SetOutput(stderr)
	limit := fs.Int("limit", learn.DefaultLimit, "maximum number of merged PRs to scan (1..100)")
	since := fs.String("since", "", "include PRs merged at or after date/duration (RFC3339, YYYY-MM-DD, 7d, 24h)")
	repo := fs.String("repo", "", "GitHub repository slug (<owner>/<name>) for gh mode")
	inputPath := fs.String("input", "", "offline JSON file containing merged PR records")
	runnerName := fs.String("runner", "", "override distiller runner (agy|codex|qoder|claude; accepts qodercli alias)")
	model := fs.String("model", "", "override distiller model")
	dryRun := fs.Bool("dry-run", false, "preview distilled candidates without writing to candidates/")
	asJSON := fs.Bool("json", false, "output structured JSON")
	if err := fs.Parse(args); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "learn: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	repoRoot, layout, err := resolveLearnLayout(ctx, deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "learn: %v\n", err)
		return protocol.ExitRuntimeError
	}

	stateRoot, openErr := openLearnStateRoot(&layout, *dryRun)
	if openErr != nil {
		_, _ = fmt.Fprintf(stderr, "learn: %v\n", openErr)
		return protocol.ExitRuntimeError
	}
	if stateRoot != nil {
		defer func() { _ = stateRoot.Close() }()
	}

	cfg, err := loadLearnConfig(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "learn: %v\n", err)
		return protocol.ExitRuntimeError
	}

	distillRunner, resolvedModel, err := resolveLearnRunner(deps, &cfg, *runnerName, *model)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "learn: %v\n", err)
		return protocol.ExitRuntimeError
	}

	opts := learn.Options{
		RepoRoot:           repoRoot,
		StateRoot:          stateRoot,
		Limit:              *limit,
		Since:              *since,
		Repo:               *repo,
		InputPath:          *inputPath,
		Runner:             distillRunner,
		Model:              resolvedModel,
		Timeout:            cfg.LeadReviewer.Timeout.Std(),
		DryRun:             *dryRun,
		KeepRunnerSessions: cfg.Session.KeepRunnerSessions,
	}
	if deps != nil && deps.Now != nil {
		opts.Now = deps.Now
	}

	summary, err := learn.Run(ctx, &opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "learn: %v\n", err)
		return protocol.ExitRuntimeError
	}

	if *asJSON {
		if writeErr := writeJSON(stdout, summary); writeErr != nil {
			_, _ = fmt.Fprintf(stderr, "learn: %v\n", writeErr)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	printLearnMineText(stdout, &summary)
	return protocol.ExitApproved
}

func runLearnList(ctx context.Context, args []string, stdout, stderr io.Writer, deps *Dependencies) int {
	fs := flag.NewFlagSet("learn list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	onlyCandidates := fs.Bool("candidates", false, "show only pending candidate drafts")
	onlyActive := fs.Bool("active", false, "show only accepted active precedents")
	asJSON := fs.Bool("json", false, "output structured JSON")
	if err := fs.Parse(args); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "learn list: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	repoRoot, layout, err := resolveLearnLayout(ctx, deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "learn list: %v\n", err)
		return protocol.ExitRuntimeError
	}

	stateRoot, openErr := statefs.OpenRepoRootReadOnly(layout)
	if openErr != nil && !errors.Is(openErr, os.ErrNotExist) {
		_, _ = fmt.Fprintf(stderr, "learn list: %v\n", openErr)
		return protocol.ExitRuntimeError
	}
	if stateRoot != nil {
		defer func() { _ = stateRoot.Close() }()
	}

	showActive := *onlyActive || (!*onlyCandidates && !*onlyActive)
	showCandidates := *onlyCandidates || (!*onlyCandidates && !*onlyActive)

	env := learnListEnvelope{
		SchemaVersion: protocol.SchemaVersion,
		RepoStateDir:  layout.RepoStateDir,
		Precedents:    make([]memory.Precedent, 0),
		Candidates:    make([]memory.Precedent, 0),
		Warnings:      make([]protocol.Warning, 0),
	}

	if showActive {
		precedents, warnings, loadErr := memory.LoadPrecedents(stateRoot, repoRoot)
		if loadErr != nil {
			_, _ = fmt.Fprintf(stderr, "learn list: %v\n", loadErr)
			return protocol.ExitRuntimeError
		}
		env.Precedents = precedents
		env.Warnings = warnings
	}
	if showCandidates {
		candidates, loadErr := memory.LoadCandidates(stateRoot)
		if loadErr != nil {
			_, _ = fmt.Fprintf(stderr, "learn list: %v\n", loadErr)
			return protocol.ExitRuntimeError
		}
		env.Candidates = candidates
	}

	if *asJSON {
		if writeErr := writeJSON(stdout, env); writeErr != nil {
			_, _ = fmt.Fprintf(stderr, "learn list: %v\n", writeErr)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	printLearnListText(stdout, &env, showActive, showCandidates)
	return protocol.ExitApproved
}

func runLearnAccept(ctx context.Context, args []string, stdout, stderr io.Writer, deps *Dependencies) int {
	reordered := reorderFlagsBeforePositionals(args, map[string]bool{
		"--kind":  true,
		"--scope": true,
	})

	fs := flag.NewFlagSet("learn accept", flag.ContinueOnError)
	fs.SetOutput(stderr)
	kindStr := fs.String("kind", "", "override precedent kind (rule|exemption)")
	var scopes stringSliceFlag
	fs.Var(&scopes, "scope", "override scope glob (repeatable)")
	asJSON := fs.Bool("json", false, "output structured JSON")
	if err := fs.Parse(reordered); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintf(stderr, "learn accept: expected exactly one candidate <id>\n")
		return protocol.ExitRuntimeError
	}

	var overrideKind protocol.PrecedentKind
	if *kindStr != "" {
		overrideKind = protocol.PrecedentKind(strings.TrimSpace(*kindStr))
		if !overrideKind.Valid() {
			_, _ = fmt.Fprintf(stderr, "learn accept: invalid --kind %q (must be rule or exemption)\n", *kindStr)
			return protocol.ExitRuntimeError
		}
	}

	repoRoot, layout, err := resolveLearnLayout(ctx, deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "learn accept: %v\n", err)
		return protocol.ExitRuntimeError
	}
	stateRoot, err := statefs.OpenRepoRoot(layout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "learn accept: %v\n", err)
		return protocol.ExitRuntimeError
	}
	defer func() { _ = stateRoot.Close() }()

	id := fs.Arg(0)
	accepted, err := memory.AcceptCandidate(stateRoot, repoRoot, id, overrideKind, scopes)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "learn accept: %v\n", err)
		return protocol.ExitRuntimeError
	}

	env := learnAcceptEnvelope{
		SchemaVersion: protocol.SchemaVersion,
		Precedent:     accepted,
		PromotionHint: memory.PromotionHint(&accepted),
	}

	if *asJSON {
		if writeErr := writeJSON(stdout, env); writeErr != nil {
			_, _ = fmt.Fprintf(stderr, "learn accept: %v\n", writeErr)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	_, _ = fmt.Fprintf(stdout, "Accepted precedent %s (%s) scope=[%s] -> %s\n",
		accepted.ID, accepted.Kind, strings.Join(accepted.Scope, ", "), accepted.FilePath)
	if env.PromotionHint != "" {
		_, _ = fmt.Fprintf(stdout, "Hint: %s\n", env.PromotionHint)
	}
	return protocol.ExitApproved
}

func runLearnReject(ctx context.Context, args []string, stdout, stderr io.Writer, deps *Dependencies) int {
	reordered := reorderFlagsBeforePositionals(args, nil)

	fs := flag.NewFlagSet("learn reject", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output structured JSON")
	if err := fs.Parse(reordered); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintf(stderr, "learn reject: expected exactly one candidate <id>\n")
		return protocol.ExitRuntimeError
	}

	_, layout, err := resolveLearnLayout(ctx, deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "learn reject: %v\n", err)
		return protocol.ExitRuntimeError
	}
	stateRoot, err := statefs.OpenRepoRoot(layout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "learn reject: %v\n", err)
		return protocol.ExitRuntimeError
	}
	defer func() { _ = stateRoot.Close() }()

	id := fs.Arg(0)
	if rejErr := memory.RejectCandidate(stateRoot, id); rejErr != nil {
		_, _ = fmt.Fprintf(stderr, "learn reject: %v\n", rejErr)
		return protocol.ExitRuntimeError
	}

	if *asJSON {
		env := learnRejectEnvelope{
			SchemaVersion: protocol.SchemaVersion,
			ID:            id,
			Rejected:      true,
		}
		if writeErr := writeJSON(stdout, env); writeErr != nil {
			_, _ = fmt.Fprintf(stderr, "learn reject: %v\n", writeErr)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	_, _ = fmt.Fprintf(stdout, "Rejected candidate precedent %s\n", id)
	return protocol.ExitApproved
}

func runLearnRemove(ctx context.Context, args []string, stdout, stderr io.Writer, deps *Dependencies) int {
	reordered := reorderFlagsBeforePositionals(args, nil)

	fs := flag.NewFlagSet("learn rm", flag.ContinueOnError)
	fs.SetOutput(stderr)
	orphans := fs.Bool("orphans", false, "remove all active precedents whose scope paths no longer exist")
	all := fs.Bool("all", false, "remove all active precedents")
	dryRun := fs.Bool("dry-run", false, "preview precedents that would be removed without deleting files")
	asJSON := fs.Bool("json", false, "output structured JSON")
	if err := fs.Parse(reordered); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 1 {
		_, _ = fmt.Fprintf(stderr, "learn rm: expected at most one <id>, got: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	opts := memory.RemoveOptions{
		Orphans: *orphans,
		All:     *all,
		DryRun:  *dryRun,
	}
	if fs.NArg() == 1 {
		opts.ID = fs.Arg(0)
	}

	repoRoot, layout, err := resolveLearnLayout(ctx, deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "learn rm: %v\n", err)
		return protocol.ExitRuntimeError
	}

	stateRoot, openErr := openLearnStateRoot(&layout, *dryRun)
	if openErr != nil {
		_, _ = fmt.Fprintf(stderr, "learn rm: %v\n", openErr)
		return protocol.ExitRuntimeError
	}
	if stateRoot != nil {
		defer func() { _ = stateRoot.Close() }()
	}

	res, err := memory.RemovePrecedents(stateRoot, repoRoot, opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "learn rm: %v\n", err)
		return protocol.ExitRuntimeError
	}

	env := learnRemoveEnvelope{
		SchemaVersion: protocol.SchemaVersion,
		DryRun:        *dryRun,
		RemovedIDs:    res.RemovedIDs,
		MissingIDs:    res.MissingIDs,
	}
	if *asJSON {
		if writeErr := writeJSON(stdout, env); writeErr != nil {
			_, _ = fmt.Fprintf(stderr, "learn rm: %v\n", writeErr)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	action := "Removed"
	if *dryRun {
		action = "Would remove"
	}
	_, _ = fmt.Fprintf(stdout, "%s %d precedent(s): [%s]\n", action, len(env.RemovedIDs), strings.Join(env.RemovedIDs, ", "))
	return protocol.ExitApproved
}

func resolveLearnLayout(ctx context.Context, deps *Dependencies) (repoRoot string, layout statefs.Layout, err error) {
	repoRoot, err = repoRootFromDeps(deps)
	if err != nil {
		return "", layout, err
	}
	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		return "", layout, err
	}
	layout, err = statefs.ResolveLayout(ctx, crHome, repoRoot)
	if err != nil {
		return "", layout, err
	}
	return repoRoot, layout, nil
}

func openLearnStateRoot(layout *statefs.Layout, readOnly bool) (*statefs.RepoRoot, error) {
	if readOnly {
		rr, err := statefs.OpenRepoRootReadOnly(*layout)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil //nolint:nilnil // absent state dir is valid for read-only/dry-run invocations
		}
		return rr, err
	}
	return statefs.OpenRepoRoot(*layout)
}

func loadLearnConfig(deps *Dependencies) (config.Config, error) {
	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		return config.Config{}, err
	}
	configPath := ""
	if deps != nil {
		configPath = deps.ConfigPath
	}
	return config.Load(config.LoadOptions{CRHome: crHome, ConfigPath: configPath})
}

func resolveLearnRunner(deps *Dependencies, cfg *config.Config, runnerOverride, modelOverride string) (r protocol.Runner, model string, err error) {
	var baseRunner, baseModel string
	if cfg != nil {
		baseRunner = strings.TrimSpace(cfg.LeadReviewer.Runner)
		baseModel = cfg.LeadReviewer.Model
	}

	name := strings.TrimSpace(runnerOverride)
	if name == "" {
		name = baseRunner
	}
	if name == "" {
		name = config.DefaultRunner
	}
	name = config.CanonicalRunnerName(name)

	var modelPtr *string
	if trimmedModel := strings.TrimSpace(modelOverride); trimmedModel != "" {
		modelPtr = &trimmedModel
	}
	model = config.ReconcileRunnerModel(config.ModelPatchInput{
		PrevRunner: baseRunner,
		PrevModel:  baseModel,
		NewRunner:  &name,
		NewModel:   modelPtr,
		DefaultFor: config.DefaultLeadModel,
	})

	if deps != nil && deps.Runner != nil {
		return deps.Runner, model, nil
	}
	if deps != nil && deps.RunnerFactory != nil {
		r, err = deps.RunnerFactory(name)
		return r, model, err
	}
	if cfg != nil {
		r, err = runner.NewFactory(cfg.Runners.Claude.ClaudeOptions())(name)
		return r, model, err
	}
	r, err = runner.NewByName(name)
	return r, model, err
}

func printLearnMineText(w io.Writer, summary *learn.Summary) {
	_, _ = fmt.Fprintf(w, "PR Learn (%s): scanned=%d threads=%d/%d dry_run=%t\n",
		summary.SourceMode, summary.PRsScanned, summary.ThreadsFiltered, summary.ThreadsTotal, summary.DryRun)
	_, _ = fmt.Fprintf(w, "Candidates (%d):\n", len(summary.Candidates))
	for i := range summary.Candidates {
		c := &summary.Candidates[i]
		_, _ = fmt.Fprintf(w, "  - %s (%s) hint=%s scope=[%s] source=%s\n",
			c.ID, c.Kind, c.EnforcementHint, strings.Join(c.Scope, ", "), c.Source)
	}
	if len(summary.SkippedDuplicates) > 0 {
		_, _ = fmt.Fprintf(w, "Skipped duplicates (%d): %s\n",
			len(summary.SkippedDuplicates), strings.Join(summary.SkippedDuplicates, ", "))
	}
}

func printLearnListText(w io.Writer, env *learnListEnvelope, showActive, showCandidates bool) {
	if showActive {
		_, _ = fmt.Fprintf(w, "Active Precedents (%d):\n", len(env.Precedents))
		for i := range env.Precedents {
			p := &env.Precedents[i]
			orphanTag := ""
			if p.Orphan {
				orphanTag = " [ORPHAN]"
			}
			_, _ = fmt.Fprintf(w, "  - %s (%s)%s scope=[%s] source=%s created=%s\n",
				p.ID, p.Kind, orphanTag, strings.Join(p.Scope, ", "), p.Source, p.CreatedAt)
		}
	}
	if showCandidates {
		if showActive {
			_, _ = fmt.Fprintln(w)
		}
		_, _ = fmt.Fprintf(w, "Candidate Precedents (%d):\n", len(env.Candidates))
		for i := range env.Candidates {
			c := &env.Candidates[i]
			_, _ = fmt.Fprintf(w, "  - %s (%s) scope=[%s] source=%s created=%s\n",
				c.ID, c.Kind, strings.Join(c.Scope, ", "), c.Source, c.CreatedAt)
		}
	}
	if len(env.Warnings) > 0 {
		_, _ = fmt.Fprintf(w, "\nWarnings (%d):\n", len(env.Warnings))
		for _, warn := range env.Warnings {
			_, _ = fmt.Fprintf(w, "  - [%s] %s\n", warn.Code, warn.Message)
		}
	}
}

func printLearnHelp(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Usage:
  cr learn [--limit <N>] [--since <date|dur>] [--repo <owner/name>] [--input <prs.json>] [--runner <agy|codex|qoder|claude>] [--model <name>] [--dry-run] [--json]
  cr learn list [--candidates] [--active] [--json]
  cr learn accept <id> [--kind rule|exemption] [--scope <glob>]... [--json]
  cr learn reject <id> [--json]
  cr learn rm [<id>] [--orphans] [--all] [--dry-run] [--json]
`)
}
