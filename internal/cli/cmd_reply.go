package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/session"
)

func runReply(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	opts, showHelp, err := parseReplyArgs(args)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reply: %v\n", err)
		return protocol.ExitRuntimeError
	}
	if showHelp {
		printReplyHelp(stdout)
		return protocol.ExitApproved
	}

	raw, err := readReplyInput(opts.inputPath, stdin)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reply: %v\n", err)
		return protocol.ExitRuntimeError
	}

	var payload protocol.ReplyPayload
	if err = json.Unmarshal(raw, &payload); err != nil {
		_, _ = fmt.Fprintf(stderr, "reply: invalid JSON payload: %v\n", err)
		return protocol.ExitRuntimeError
	}

	repoRoot, err := repoRootFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reply: %v\n", err)
		return protocol.ExitRuntimeError
	}

	orch := deps.Orchestrator
	if orch == nil {
		orch, err = defaultOrchestrator(repoRoot, deps, stderr)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "reply: %v\n", err)
			return protocol.ExitRuntimeError
		}
	}

	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reply: %v\n", err)
		return protocol.ExitRuntimeError
	}

	env, err := session.Reply(ctx, &session.ReplyOptions{
		RepoRoot:         repoRoot,
		HomeDir:          deps.HomeDir,
		CRHome:           crHome,
		ConfigPath:       deps.ConfigPath,
		SessionID:        opts.sessionID,
		Payload:          payload,
		Orchestrator:     orch,
		DraftCandidateFn: session.DraftCandidateFromNomination,
		NoTelemetry:      deps.NoTelemetry,
		Stderr:           stderr,
		Now:              deps.Now,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reply: %v\n", err)
		return protocol.ExitRuntimeError
	}

	if opts.asJSON {
		if err := writeJSON(stdout, env); err != nil {
			_, _ = fmt.Fprintf(stderr, "reply: %v\n", err)
			return protocol.ExitRuntimeError
		}
		return env.ExitCode
	}

	printSessionSummary(stdout, &env)
	return env.ExitCode
}

type replyCLIArgs struct {
	sessionID string
	inputPath string
	asJSON    bool
}

func parseReplyArgs(args []string) (parsed replyCLIArgs, showHelp bool, err error) {
	var positional []string
	afterDoubleDash := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if afterDoubleDash {
			positional = append(positional, arg)
			continue
		}
		if arg == "--" {
			afterDoubleDash = true
			continue
		}
		if arg == "-h" || arg == flagHelp || (len(positional) == 0 && arg == cmdHelp) {
			return replyCLIArgs{}, true, nil
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			nextIdx, flagErr := parseReplyFlag(args, i, &parsed)
			if flagErr != nil {
				return replyCLIArgs{}, false, flagErr
			}
			i = nextIdx
			continue
		}
		positional = append(positional, arg)
	}

	if len(positional) == 0 {
		return replyCLIArgs{}, false, errors.New("session-id is required")
	}
	if len(positional) > 1 {
		return replyCLIArgs{}, false, fmt.Errorf("expected exactly one session-id, got: %s", strings.Join(positional, " "))
	}
	if parsed.inputPath == "" {
		return replyCLIArgs{}, false, errors.New("--input <file|-> is required")
	}
	parsed.sessionID = positional[0]
	return parsed, false, nil
}

func parseReplyFlag(args []string, i int, parsed *replyCLIArgs) (int, error) {
	arg := args[i]
	switch {
	case arg == "--json" || arg == "-json" || arg == "--json=true":
		parsed.asJSON = true
	case arg == "--json=false":
		parsed.asJSON = false
	case arg == "--input" || arg == "-input":
		if i+1 >= len(args) {
			return i, errors.New("flag --input requires a value (<file|->)")
		}
		i++
		parsed.inputPath = args[i]
	case strings.HasPrefix(arg, "--input="):
		parsed.inputPath = strings.TrimPrefix(arg, "--input=")
	case strings.HasPrefix(arg, "-input="):
		parsed.inputPath = strings.TrimPrefix(arg, "-input=")
	default:
		return i, fmt.Errorf("unknown flag %q", arg)
	}
	return i, nil
}

func readReplyInput(inputPath string, stdin io.Reader) ([]byte, error) {
	if inputPath == "-" {
		if stdin == nil {
			return nil, errors.New("stdin is not available for --input -")
		}
		data, err := io.ReadAll(stdin)
		if err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		return data, nil
	}
	data, err := os.ReadFile(filepath.Clean(inputPath))
	if err != nil {
		return nil, fmt.Errorf("read input file %s: %w", inputPath, err)
	}
	return data, nil
}

func printReplyHelp(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Usage:
  cr reply <session-id> --input <file|-> [--json]

Flags:
  --input <file|->  Path to JSON ReplyPayload file, or '-' to read from stdin
  --json            Output structured JSON session envelope
  -h, --help        Show help
`)
}
