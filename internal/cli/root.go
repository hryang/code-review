// Package cli implements the cr command-line interface, global flag handling,
// and subcommand routing.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/bench"
	"github.com/hryang/code-review/internal/eval"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/upgrade"
)

// Version, Commit, and BuildDate are populated at build time via -ldflags.
var (
	Version   = "0.2.1-dev"
	Commit    = "unknown"
	BuildDate = "unknown"
)

const (
	flagHelp = "--help"
	cmdHelp  = "help"
)

// Dependencies bundles injectable runtime dependencies for CLI execution and testing.
type Dependencies struct {
	WorkDir            string
	HomeDir            string
	CRHome             string
	ConfigPath         string
	Runner             protocol.Runner
	RunnerFactory      func(name string) (protocol.Runner, error)
	EvalRunnerFactory  eval.RunnerFactory
	VerificationRunner reviewer.VerificationExecutor
	// SandboxProbe overrides nested kernel sandbox detection in tests.
	// Supported: func() bool, func() (bool, string), func() verify.SandboxProbeResult.
	SandboxProbe         any
	SandboxLauncher      bench.SandboxLauncher
	ProxyUpstreamDial    func(network, addr string) (net.Conn, error)
	GitRemoteURLTemplate string
	GraderTimeout        time.Duration
	Orchestrator         protocol.ReviewOrchestrator
	Version              string
	ConfigureUpgrade     func(opts *upgrade.Options)
	NoTelemetry          bool
	Now                  func() time.Time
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
	crHome, err := statefs.ResolveCRHome("", home)
	if err != nil {
		crHome = ""
	}
	return Dependencies{
		WorkDir:    wd,
		HomeDir:    home,
		CRHome:     crHome,
		ConfigPath: strings.TrimSpace(os.Getenv("CR_CONFIG")),
		Now:        time.Now,
	}
}

type commandFunc func(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, deps *Dependencies) int

var subcommands = map[string]commandFunc{
	"guide":         runGuide,
	"skill":         runSkill,
	"start":         runStart,
	"status":        runStatus,
	"reply":         runReply,
	"resolve":       runResolve,
	"learn":         runLearn,
	"precedent":     runPrecedent,
	"lens":          runLens,
	"stats":         runStats,
	"doctor":        runDoctor,
	evalCommandName: runEval,
	"bench":         runBench,
	"upgrade":       runUpgrade,
	"version":       runVersion,
}

// Execute parses global flags, dispatches the requested cr subcommand,
// and returns one of the semantic exit codes defined in internal/protocol.
func Execute(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, deps Dependencies) int { //nolint:gocritic // value param matches public CLI entry signature
	if deps.Now == nil {
		deps.Now = time.Now
	}

	filtered, noTelemetry, configPath, parseErr := extractGlobalFlags(args)
	if parseErr != nil {
		_, _ = fmt.Fprintf(stderr, "cr: %v\n", parseErr)
		return protocol.ExitRuntimeError
	}
	if noTelemetry {
		deps.NoTelemetry = true
	}
	if configPath != "" {
		deps.ConfigPath = configPath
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
	case "--version":
		return runVersion(ctx, nil, stdin, stdout, stderr, &deps)
	}

	handler, ok := subcommands[cmd]
	if !ok {
		_, _ = fmt.Fprintf(stderr, "unknown command %q; run 'cr --help' for usage\n", cmd)
		return protocol.ExitRuntimeError
	}

	return handler(ctx, cmdArgs, stdin, stdout, stderr, &deps)
}

func extractGlobalFlags(args []string) (filtered []string, noTelemetry bool, configPath string, err error) {
	filtered = make([]string, 0, len(args))
	afterDoubleDash := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if afterDoubleDash {
			filtered = append(filtered, arg)
			continue
		}
		switch {
		case arg == "--":
			afterDoubleDash = true
			filtered = append(filtered, arg)
		case arg == "--no-telemetry":
			noTelemetry = true
		case arg == "--config":
			if i+1 >= len(args) {
				return nil, false, "", errors.New("flag --config requires a value (<path>)")
			}
			i++
			configPath = args[i]
		case strings.HasPrefix(arg, "--config="):
			val := strings.TrimPrefix(arg, "--config=")
			if strings.TrimSpace(val) == "" {
				return nil, false, "", errors.New("flag --config requires a non-empty path")
			}
			configPath = val
		default:
			filtered = append(filtered, arg)
		}
	}

	return filtered, noTelemetry, configPath, nil
}

func crHomeFromDeps(deps *Dependencies) (string, error) {
	var explicit, home string
	if deps != nil {
		explicit = deps.CRHome
		home = deps.HomeDir
	}
	return statefs.ResolveCRHome(explicit, home)
}

func printRootHelp(w io.Writer) {
	_, _ = fmt.Fprintf(w, `cr - multi-lens, multi-round local code review CLI

Usage:
  cr [--config <path>] [--no-telemetry] <command> [flags]

Commands:
  guide       Print the Author Agent protocol guide (--json for structured output)
  skill       Install or remove the thin /cr host skill adapter
  start       Start a new Review Session against the current workspace
  status      Inspect the active or specified Review Session
  reply       Submit structured Author Agent responses for the next round
  resolve     Resolve an escalated Finding (human arbitration)
  learn       Mine PR rules and manage local staging precedents (list/accept/reject/rm)
  lens        Inspect resolved Review Lenses and compatibility warnings
  stats       Show local Review Session telemetry and attribution stats
  doctor      Run pure read-only environment and runner diagnostics
  eval        Run golden evaluation suite and print report strictly to stdout
  bench       Run single-pass Validation Bench review or bench suite preset evaluation
  upgrade     Check for or install a verified static binary release
  version     Print CLI version, commit, build date, and schema version

Global Flags:
  --config <path>  Explicit path to config YAML (overrides CR_CONFIG and <CR_HOME>/config.yaml)
  --no-telemetry   Disable local telemetry writes for this invocation
  -h, --help       Show help
`)
}
