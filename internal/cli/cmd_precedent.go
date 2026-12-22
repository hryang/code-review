package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
)

type precedentListEnvelope struct {
	SchemaVersion int                `json:"schema_version"`
	Precedents    []memory.Precedent `json:"precedents"`
	Candidates    []memory.Precedent `json:"candidates"`
	Warnings      []protocol.Warning `json:"warnings"`
}

type precedentAcceptEnvelope struct {
	SchemaVersion int              `json:"schema_version"`
	Precedent     memory.Precedent `json:"precedent"`
	PromotionHint string           `json:"promotion_hint,omitempty"`
}

type precedentRejectEnvelope struct {
	SchemaVersion int    `json:"schema_version"`
	ID            string `json:"id"`
	Rejected      bool   `json:"rejected"`
}

type stringSliceFlag []string

func (f *stringSliceFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *stringSliceFlag) Set(value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return errors.New("scope value must not be empty")
	}
	*f = append(*f, trimmed)
	return nil
}

func runPrecedent(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintf(stderr, "precedent: missing subcommand (expected list, accept, or reject)\n")
		return protocol.ExitRuntimeError
	}

	sub := args[0]
	subArgs := args[1:]

	switch sub {
	case "-h", flagHelp, cmdHelp:
		printPrecedentHelp(stdout)
		return protocol.ExitApproved
	case "list":
		return runPrecedentList(ctx, subArgs, stdout, stderr, deps)
	case "accept":
		return runPrecedentAccept(ctx, subArgs, stdout, stderr, deps)
	case "reject":
		return runPrecedentReject(ctx, subArgs, stdout, stderr, deps)
	default:
		_, _ = fmt.Fprintf(stderr, "precedent: unknown subcommand %q (expected list, accept, or reject)\n", sub)
		return protocol.ExitRuntimeError
	}
}

func runPrecedentList(ctx context.Context, args []string, stdout, stderr io.Writer, deps *Dependencies) int {
	fs := flag.NewFlagSet("precedent list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	onlyCandidates := fs.Bool("candidates", false, "show only pending candidate drafts")
	onlyActive := fs.Bool("active", false, "show only accepted active precedents")
	asJSON := fs.Bool("json", false, "output structured JSON")
	if err := fs.Parse(args); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "precedent list: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	repoRoot, err := repoRootFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "precedent list: %v\n", err)
		return protocol.ExitRuntimeError
	}

	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "precedent list: %v\n", err)
		return protocol.ExitRuntimeError
	}
	layout, err := statefs.ResolveLayout(ctx, crHome, repoRoot)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "precedent list: %v\n", err)
		return protocol.ExitRuntimeError
	}
	stateRoot, openErr := statefs.OpenRepoRootReadOnly(layout)
	if openErr != nil && !errors.Is(openErr, os.ErrNotExist) {
		_, _ = fmt.Fprintf(stderr, "precedent list: %v\n", openErr)
		return protocol.ExitRuntimeError
	}
	if stateRoot != nil {
		defer func() { _ = stateRoot.Close() }()
	}

	showActive := *onlyActive || (!*onlyCandidates && !*onlyActive)
	showCandidates := *onlyCandidates || (!*onlyCandidates && !*onlyActive)

	env := precedentListEnvelope{
		SchemaVersion: protocol.SchemaVersion,
		Precedents:    make([]memory.Precedent, 0),
		Candidates:    make([]memory.Precedent, 0),
		Warnings:      make([]protocol.Warning, 0),
	}

	if showActive {
		precedents, warnings, err := memory.LoadPrecedents(stateRoot, repoRoot)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "precedent list: %v\n", err)
			return protocol.ExitRuntimeError
		}
		env.Precedents = precedents
		env.Warnings = warnings
	}
	if showCandidates {
		candidates, err := memory.LoadCandidates(stateRoot)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "precedent list: %v\n", err)
			return protocol.ExitRuntimeError
		}
		env.Candidates = candidates
	}

	if *asJSON {
		if err := writeJSON(stdout, env); err != nil {
			_, _ = fmt.Fprintf(stderr, "precedent list: %v\n", err)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	printPrecedentListText(stdout, &env, showActive, showCandidates)
	return protocol.ExitApproved
}

func runPrecedentAccept(ctx context.Context, args []string, stdout, stderr io.Writer, deps *Dependencies) int {
	reordered := reorderFlagsBeforePositionals(args, map[string]bool{
		"--kind":  true,
		"--scope": true,
	})

	fs := flag.NewFlagSet("precedent accept", flag.ContinueOnError)
	fs.SetOutput(stderr)
	kindStr := fs.String("kind", "", "override precedent kind (rule|exemption)")
	var scopes stringSliceFlag
	fs.Var(&scopes, "scope", "override scope glob (repeatable)")
	asJSON := fs.Bool("json", false, "output structured JSON")
	if err := fs.Parse(reordered); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintf(stderr, "precedent accept: expected exactly one candidate <id>\n")
		return protocol.ExitRuntimeError
	}

	var overrideKind protocol.PrecedentKind
	if *kindStr != "" {
		overrideKind = protocol.PrecedentKind(strings.TrimSpace(*kindStr))
		if !overrideKind.Valid() {
			_, _ = fmt.Fprintf(stderr, "precedent accept: invalid --kind %q (must be rule or exemption)\n", *kindStr)
			return protocol.ExitRuntimeError
		}
	}

	repoRoot, err := repoRootFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "precedent accept: %v\n", err)
		return protocol.ExitRuntimeError
	}

	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "precedent accept: %v\n", err)
		return protocol.ExitRuntimeError
	}
	layout, err := statefs.ResolveLayout(ctx, crHome, repoRoot)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "precedent accept: %v\n", err)
		return protocol.ExitRuntimeError
	}
	stateRoot, err := statefs.OpenRepoRoot(layout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "precedent accept: %v\n", err)
		return protocol.ExitRuntimeError
	}
	defer func() { _ = stateRoot.Close() }()

	id := fs.Arg(0)
	accepted, err := memory.AcceptCandidate(stateRoot, repoRoot, id, overrideKind, scopes)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "precedent accept: %v\n", err)
		return protocol.ExitRuntimeError
	}

	env := precedentAcceptEnvelope{
		SchemaVersion: protocol.SchemaVersion,
		Precedent:     accepted,
		PromotionHint: memory.PromotionHint(&accepted),
	}

	if *asJSON {
		if err := writeJSON(stdout, env); err != nil {
			_, _ = fmt.Fprintf(stderr, "precedent accept: %v\n", err)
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

func runPrecedentReject(ctx context.Context, args []string, stdout, stderr io.Writer, deps *Dependencies) int {
	reordered := reorderFlagsBeforePositionals(args, nil)

	fs := flag.NewFlagSet("precedent reject", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output structured JSON")
	if err := fs.Parse(reordered); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintf(stderr, "precedent reject: expected exactly one candidate <id>\n")
		return protocol.ExitRuntimeError
	}

	repoRoot, err := repoRootFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "precedent reject: %v\n", err)
		return protocol.ExitRuntimeError
	}

	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "precedent reject: %v\n", err)
		return protocol.ExitRuntimeError
	}
	layout, err := statefs.ResolveLayout(ctx, crHome, repoRoot)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "precedent reject: %v\n", err)
		return protocol.ExitRuntimeError
	}
	stateRoot, err := statefs.OpenRepoRoot(layout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "precedent reject: %v\n", err)
		return protocol.ExitRuntimeError
	}
	defer func() { _ = stateRoot.Close() }()

	id := fs.Arg(0)
	if err := memory.RejectCandidate(stateRoot, id); err != nil {
		_, _ = fmt.Fprintf(stderr, "precedent reject: %v\n", err)
		return protocol.ExitRuntimeError
	}

	if *asJSON {
		env := precedentRejectEnvelope{
			SchemaVersion: protocol.SchemaVersion,
			ID:            id,
			Rejected:      true,
		}
		if err := writeJSON(stdout, env); err != nil {
			_, _ = fmt.Fprintf(stderr, "precedent reject: %v\n", err)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	_, _ = fmt.Fprintf(stdout, "Rejected candidate precedent %s\n", id)
	return protocol.ExitApproved
}

func printPrecedentListText(w io.Writer, env *precedentListEnvelope, showActive, showCandidates bool) {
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

func printPrecedentHelp(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Usage:
  cr precedent list [--candidates] [--active] [--json]
  cr precedent accept <id> [--kind rule|exemption] [--scope <glob>]... [--json]
  cr precedent reject <id> [--json]
`)
}

// reorderFlagsBeforePositionals allows flags to appear after positional <id>
// arguments when parsing with Go's standard flag.FlagSet.
func reorderFlagsBeforePositionals(args []string, valueFlags map[string]bool) []string {
	var flags, positionals []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			flags = append(flags, arg)
			if !strings.Contains(arg, "=") && valueFlags[arg] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		positionals = append(positionals, arg)
	}
	return append(flags, positionals...)
}
