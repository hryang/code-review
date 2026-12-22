package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
)

type (
	precedentListEnvelope   = learnListEnvelope
	precedentAcceptEnvelope = learnAcceptEnvelope
	precedentRejectEnvelope = learnRejectEnvelope
)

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

// runPrecedent is a thin compatibility alias delegating lifecycle subcommands to runLearn.
func runPrecedent(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintf(stderr, "precedent: missing subcommand (expected list, accept, reject, or rm)\n")
		return protocol.ExitRuntimeError
	}

	switch args[0] {
	case "-h", flagHelp, cmdHelp:
		printPrecedentHelp(stdout)
		return protocol.ExitApproved
	case "list", "accept", "reject", "rm":
		return runLearn(ctx, args, stdin, stdout, stderr, deps)
	default:
		_, _ = fmt.Fprintf(stderr, "precedent: unknown subcommand %q (expected list, accept, reject, or rm)\n", args[0])
		return protocol.ExitRuntimeError
	}
}

func printPrecedentHelp(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Usage (alias for 'cr learn'):
  cr precedent list [--candidates] [--active] [--json]
  cr precedent accept <id> [--kind rule|exemption] [--scope <glob>]... [--json]
  cr precedent reject <id> [--json]
  cr precedent rm [<id>] [--orphans] [--all] [--dry-run] [--json]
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
