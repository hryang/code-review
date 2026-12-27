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

func runStatus(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	reordered := moveFlagsBeforeArgs(args)
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output structured JSON session envelope")
	if err := fs.Parse(reordered); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 1 {
		_, _ = fmt.Fprintf(stderr, "status: expected at most one session-id, got: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	sessionID := ""
	if fs.NArg() == 1 {
		sessionID = fs.Arg(0)
	}

	repoRoot, err := repoRootFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "status: %v\n", err)
		return protocol.ExitRuntimeError
	}

	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "status: %v\n", err)
		return protocol.ExitRuntimeError
	}

	env, err := session.StatusWithStderr(ctx, repoRoot, crHome, sessionID, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "status: %v\n", err)
		return protocol.ExitRuntimeError
	}

	if *asJSON {
		if err := writeJSON(stdout, env); err != nil {
			_, _ = fmt.Fprintf(stderr, "status: %v\n", err)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	printSessionSummary(stdout, &env)
	return protocol.ExitApproved
}

// moveFlagsBeforeArgs lets callers pass `cr status <session-id> --json` or
// `cr status --json <session-id>` identically with Go's standard flag parser.
func moveFlagsBeforeArgs(args []string) []string {
	var flags, positional []string
	afterDoubleDash := false
	for _, arg := range args {
		if afterDoubleDash {
			positional = append(positional, arg)
			continue
		}
		if arg == "--" {
			afterDoubleDash = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			flags = append(flags, arg)
			continue
		}
		positional = append(positional, arg)
	}
	if afterDoubleDash {
		flags = append(flags, "--")
	}
	return append(flags, positional...)
}
