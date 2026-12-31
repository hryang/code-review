package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/session"
)

func runStart(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseRef := fs.String("base", "", "explicit base git ref for diff comparison")
	specPath := fs.String("spec", "", "explicit spec document path")
	noExecVerify := fs.Bool("no-exec-verify", false, "disable ephemeral execution verification lens")
	noCache := fs.Bool("no-cache", false, "bypass and clear wave_checkpoint before running Round 1")
	style := fs.Bool("style", false, "temporarily enable the simplification style lens for this session")
	tierFlag := fs.String("tier", "", "review tier: base (single heavy hunter) or plus (cross-family dual hunters)")
	asJSON := fs.Bool("json", false, "output structured JSON session envelope")
	if err := fs.Parse(args); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "start: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}
	tier := protocol.ReviewTier(strings.TrimSpace(*tierFlag))
	if !tier.Valid() {
		_, _ = fmt.Fprintf(stderr, "start: invalid --tier %q (must be base or plus)\n", *tierFlag)
		return protocol.ExitRuntimeError
	}

	repoRoot, err := repoRootFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "start: %v\n", err)
		return protocol.ExitRuntimeError
	}

	orch := deps.Orchestrator
	if orch == nil {
		orch, err = defaultOrchestrator(repoRoot, deps, stderr)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "start: %v\n", err)
			return protocol.ExitRuntimeError
		}
	}

	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "start: %v\n", err)
		return protocol.ExitRuntimeError
	}

	env, err := session.Start(ctx, &session.StartOptions{
		RepoRoot:     repoRoot,
		HomeDir:      deps.HomeDir,
		CRHome:       crHome,
		ConfigPath:   deps.ConfigPath,
		BaseRef:      *baseRef,
		SpecPath:     *specPath,
		NoExecVerify: *noExecVerify,
		NoCache:      *noCache,
		Style:        *style,
		Tier:         tier,
		Orchestrator: orch,
		NoTelemetry:  deps.NoTelemetry,
		Stderr:       stderr,
		Now:          deps.Now,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "start: %v\n", err)
		return protocol.ExitRuntimeError
	}

	if *asJSON {
		if err := writeJSON(stdout, env); err != nil {
			_, _ = fmt.Fprintf(stderr, "start: %v\n", err)
			return protocol.ExitRuntimeError
		}
		return env.ExitCode
	}

	printSessionSummary(stdout, &env)
	return env.ExitCode
}

func printSessionSummary(w io.Writer, env *protocol.SessionEnvelope) {
	if env.EmptyDiff {
		_, _ = fmt.Fprintf(w, "No changes detected relative to %s (%s). Review approved.\n", env.BaseRef, shortSHA(env.TreeSHA))
		printWarningsText(w, env.Warnings)
		return
	}

	_, _ = fmt.Fprintf(w, "Session: %s  Status: %s  Round: %d  Base: %s (%s)\n",
		env.SessionID, env.SessionStatus, env.Round, env.BaseRef, shortSHA(env.TreeSHA))
	_, _ = fmt.Fprintf(w, "Counts:  blocking_open=%d blocking_fixed=%d blocking_escalated=%d advisory=%d\n",
		env.Counts.BlockingOpen, env.Counts.BlockingFixed, env.Counts.BlockingEscalated, env.Counts.AdvisoryTotal)
	if env.EscalationReason != nil && *env.EscalationReason != "" {
		_, _ = fmt.Fprintf(w, "Escalation: %s\n", *env.EscalationReason)
	}

	if len(env.Findings) > 0 {
		_, _ = fmt.Fprintf(w, "\nFindings:\n")
		for i := range env.Findings {
			f := &env.Findings[i]
			loc := formatFindingLocation(f)
			_, _ = fmt.Fprintf(w, "  %-5s [%-8s] %-17s %s  %s (stalled=%d rebut_rej=%d)\n",
				f.ID, f.Severity, f.Status, loc, f.Title, f.StalledFixCount, f.RebuttalRejectCount)
		}
	}

	printWarningsText(w, env.Warnings)
	if env.NextActionHint != "" {
		_, _ = fmt.Fprintf(w, "\nNext: %s\n", env.NextActionHint)
	}
}

func printWarningsText(w io.Writer, warnings []protocol.Warning) {
	if len(warnings) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "\nWarnings:\n")
	for _, warn := range warnings {
		if warn.Lens != "" {
			_, _ = fmt.Fprintf(w, "  [%s/%s] %s\n", warn.Code, warn.Lens, warn.Message)
			continue
		}
		_, _ = fmt.Fprintf(w, "  [%s] %s\n", warn.Code, warn.Message)
	}
}

func formatFindingLocation(f *protocol.Finding) string {
	switch {
	case f.File == "":
		return "-"
	case f.StartLine > 0 && f.EndLine > f.StartLine:
		return fmt.Sprintf("%s:%d-%d", f.File, f.StartLine, f.EndLine)
	case f.StartLine > 0:
		return fmt.Sprintf("%s:%d", f.File, f.StartLine)
	default:
		return f.File
	}
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
