package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
)

func runLens(_ context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintf(stderr, "lens: missing subcommand (expected list)\n")
		return protocol.ExitRuntimeError
	}

	sub := args[0]
	subArgs := args[1:]

	switch sub {
	case "-h", flagHelp, cmdHelp:
		printLensHelp(stdout)
		return protocol.ExitApproved
	case "list":
		return runLensList(subArgs, stdout, stderr, deps)
	default:
		_, _ = fmt.Fprintf(stderr, "lens: unknown subcommand %q (expected list)\n", sub)
		return protocol.ExitRuntimeError
	}
}

func runLensList(args []string, stdout, stderr io.Writer, deps *Dependencies) int {
	fs := flag.NewFlagSet("lens list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output structured JSON")
	if err := fs.Parse(args); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "lens list: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	repoRoot, err := repoRootFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "lens list: %v\n", err)
		return protocol.ExitRuntimeError
	}

	homeDir := ""
	configPath := ""
	if deps != nil {
		homeDir = deps.HomeDir
		configPath = deps.ConfigPath
	}

	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "lens list: %v\n", err)
		return protocol.ExitRuntimeError
	}

	cfg, err := config.Load(config.LoadOptions{CRHome: crHome, ConfigPath: configPath})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "lens list: %v\n", err)
		return protocol.ExitRuntimeError
	}

	resolved, err := lens.ResolveAll(repoRoot, homeDir, crHome, &cfg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "lens list: %v\n", err)
		return protocol.ExitRuntimeError
	}

	env := lens.ToListEnvelope(resolved)
	if *asJSON {
		if err := writeJSON(stdout, env); err != nil {
			_, _ = fmt.Fprintf(stderr, "lens list: %v\n", err)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	printLensListText(stdout, &env)
	return protocol.ExitApproved
}

func printLensListText(w io.Writer, env *protocol.LensListEnvelope) {
	_, _ = fmt.Fprintf(w, "%-16s %-7s %-11s %-10s %-14s %-24s %s\n",
		"ID", "ENABLED", "SOURCE", "AXIS", "RUNNER/MODEL", "SANDBOX", "PATHS")

	var warningLines []string
	for i := range env.Lenses {
		l := &env.Lenses[i]
		axis := l.AxisFocus
		if axis == "" {
			axis = "-"
		}
		runnerModel := l.Runner
		if runnerModel == "" {
			runnerModel = "-"
		}
		if l.Model != "" {
			runnerModel = runnerModel + "/" + l.Model
		}
		pathsText := "always"
		if !l.Always {
			if len(l.Paths) > 0 {
				pathsText = strings.Join(l.Paths, ",")
			} else {
				pathsText = "-"
			}
		}

		_, _ = fmt.Fprintf(w, "%-16s %-7t %-11s %-10s %-14s %-24s %s\n",
			l.ID, l.Enabled, l.ResolvedSource, axis, runnerModel, l.SandboxMode, pathsText)

		for _, warn := range l.CompatibilityWarnings {
			warningLines = append(warningLines, fmt.Sprintf("  - [%s] %s: %s", l.ID, warn.Code, warn.Message))
		}
	}

	if len(warningLines) > 0 {
		_, _ = fmt.Fprintf(w, "\nCompatibility Warnings (%d):\n", len(warningLines))
		for _, line := range warningLines {
			_, _ = fmt.Fprintln(w, line)
		}
		_, _ = fmt.Fprintln(w, "Hint: runtime <cr_execution_override> mitigates these warnings; remove \"skill:\" in <CR_HOME>/config.yaml (or <CR_HOME>/lenses/<id>.md) to use the built-in vendored baseline.")
	}
}

func printLensHelp(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Usage:
  cr lens list [--json]
`)
}
