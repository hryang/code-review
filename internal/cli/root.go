// Package cli implements the cr command-line interface, global flag handling,
// and subcommand routing.
package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/hryang/code-review/internal/protocol"
)

// Version is the current CLI version string.
const Version = "0.1.0-dev"

const (
	flagHelp = "--help"
	cmdHelp  = "help"
)

// Dependencies bundles injectable runtime dependencies for CLI execution and testing.
type Dependencies struct {
	WorkDir      string
	HomeDir      string
	Runner       protocol.Runner
	Orchestrator protocol.ReviewOrchestrator
	NoTelemetry  bool
	Now          func() time.Time
}

// DefaultDependencies returns runtime Dependencies populated from the host process environment.
func DefaultDependencies() Dependencies {
	wd, err := os.Getwd()
	if err != nil {
		wd = ""
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	return Dependencies{
		WorkDir: wd,
		HomeDir: home,
		Now:     time.Now,
	}
}

type commandFunc func(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, deps *Dependencies) int

var subcommands = map[string]commandFunc{
	"guide":     runGuide,
	"skill":     runSkill,
	"start":     runStart,
	"status":    runStatus,
	"reply":     runReply,
	"resolve":   runResolve,
	"precedent": runPrecedent,
	"lens":      runLens,
	"stats":     runStats,
}

// Execute parses global flags, dispatches the requested cr subcommand,
// and returns one of the semantic exit codes defined in internal/protocol.
func Execute(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, deps Dependencies) int { //nolint:gocritic // value param matches public CLI entry signature
	if deps.Now == nil {
		deps.Now = time.Now
	}

	filtered, noTelemetry := extractGlobalNoTelemetry(args)
	if noTelemetry {
		deps.NoTelemetry = true
	}

	if len(filtered) == 0 {
		printRootHelp(stdout)
		return protocol.ExitApproved
	}

	cmd := filtered[0]
	cmdArgs := filtered[1:]

	switch cmd {
	case "-h", flagHelp, cmdHelp:
		printRootHelp(stdout)
		return protocol.ExitApproved
	case "version", "--version":
		_, _ = fmt.Fprintf(stdout, "cr %s (schema v%d)\n", Version, protocol.SchemaVersion)
		return protocol.ExitApproved
	}

	handler, ok := subcommands[cmd]
	if !ok {
		_, _ = fmt.Fprintf(stderr, "unknown command %q; run 'cr --help' for usage\n", cmd)
		return protocol.ExitRuntimeError
	}

	return handler(ctx, cmdArgs, stdin, stdout, stderr, &deps)
}

func extractGlobalNoTelemetry(args []string) ([]string, bool) {
	filtered := make([]string, 0, len(args))
	noTelemetry := false
	afterDoubleDash := false

	for _, arg := range args {
		if afterDoubleDash {
			filtered = append(filtered, arg)
			continue
		}
		if arg == "--" {
			afterDoubleDash = true
			filtered = append(filtered, arg)
			continue
		}
		if arg == "--no-telemetry" {
			noTelemetry = true
			continue
		}
		filtered = append(filtered, arg)
	}

	return filtered, noTelemetry
}

func printRootHelp(w io.Writer) {
	_, _ = fmt.Fprintf(w, `cr - multi-lens, multi-round local code review CLI

Usage:
  cr [--no-telemetry] <command> [flags]

Commands:
  guide       Print the Author Agent protocol guide (--json for structured output)
  skill       Install or remove the thin /cr host skill adapter
  start       Start a new Review Session against the current workspace
  status      Inspect the active or specified Review Session
  reply       Submit structured Author Agent responses for the next round
  resolve     Resolve an escalated Finding (human arbitration)
  precedent   List, accept, or reject Precedent candidates and active rules
  lens        Inspect resolved Review Lenses and compatibility warnings
  stats       Show local Review Session telemetry and attribution stats
  version     Print CLI version and schema version

Global Flags:
  --no-telemetry  Disable local telemetry writes for this invocation
  -h, --help      Show help
`)
}
