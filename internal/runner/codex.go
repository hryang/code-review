package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
)

// DefaultCodexBinary is the default executable name for the codex CLI runner.
const DefaultCodexBinary = "codex"

// CodexRunner executes headless Review Lens and Lead Reviewer invocations via codex.
type CodexRunner struct {
	Binary string
}

// NewCodexRunner constructs a CodexRunner, defaulting to "codex" when binary is empty.
func NewCodexRunner(binary string) *CodexRunner {
	trimmed := strings.TrimSpace(binary)
	if trimmed == "" {
		trimmed = DefaultCodexBinary
	}
	return &CodexRunner{Binary: trimmed}
}

// Run executes req via codex exec with the prompt piped strictly over stdin ("-").
func (r *CodexRunner) Run(ctx context.Context, req protocol.RunRequest) (protocol.RunResult, error) { //nolint:gocritic // satisfies protocol.Runner interface signature
	sandboxMode, err := resolveSandboxMode(req.SandboxMode)
	if err != nil {
		return protocol.RunResult{}, err
	}

	lastMsgPath, cleanupLastMsg, err := writeTempFile("cr-codex-last-*.txt", "")
	if err != nil {
		return protocol.RunResult{}, err
	}
	defer cleanupLastMsg()

	var schemaPath string
	schema := strings.TrimSpace(req.JSONSchema)
	hasSchema := schema != ""
	if hasSchema {
		var cleanupSchema func()
		schemaPath, cleanupSchema, err = writeTempFile("cr-codex-schema-*.json", schema)
		if err != nil {
			return protocol.RunResult{}, err
		}
		defer cleanupSchema()
	}

	args := buildCodexArgs(&req, sandboxMode, lastMsgPath, schemaPath)

	out, err := execCommand(ctx, &execSpec{
		Binary:  r.Binary,
		Args:    args,
		Dir:     req.WorkDir,
		Stdin:   req.Prompt,
		Timeout: req.Timeout,
	})

	lastMsgBytes, readErr := os.ReadFile(filepath.Clean(lastMsgPath))
	if readErr != nil {
		lastMsgBytes = nil
	}

	result := parseCodexOutput(out.Stdout, lastMsgBytes, hasSchema)
	result.Duration = out.Duration
	if err != nil {
		if errors.Is(err, ErrNonZeroExit) && strings.TrimSpace(string(out.Stderr)) == "" {
			if detail := extractCodexStdoutError(out.Stdout); detail != "" {
				err = formatNonZeroExitError(r.Binary, err, detail)
			}
		}
		return result, fmt.Errorf("codex run: %w", err)
	}
	return result, nil
}

func buildCodexArgs(req *protocol.RunRequest, sandboxMode protocol.SandboxMode, lastMsgPath, schemaPath string) []string {
	codexSandbox := "read-only"
	if sandboxMode == protocol.SandboxEphemeralWorktreeExec {
		codexSandbox = "workspace-write"
	}

	// Place sandbox/workspace flags before the optional "resume" subcommand so both
	// fresh and resumed invocations satisfy `codex exec [OPTIONS] <COMMAND>`.
	// In repo-read-only mode, `-s read-only` enforces read-only access while --add-dir
	// exposes mounted reference directories.
	args := []string{"exec", "--skip-git-repo-check", "-s", codexSandbox}
	if workDir := strings.TrimSpace(req.WorkDir); workDir != "" {
		args = append(args, "-C", workDir)
	}
	for _, dir := range nonEmptyDirs(req.ReadOnlyDirs) {
		args = append(args, "--add-dir", dir)
	}

	resumeToken := strings.TrimSpace(req.ResumeToken)
	if resumeToken != "" {
		args = append(args, "resume")
	}
	if model := strings.TrimSpace(req.Model); model != "" {
		args = append(args, "-m", model)
	}
	args = append(args, codexEffortArgs(req.Effort)...)
	args = append(args, "--json", "-o", lastMsgPath)
	if schemaPath != "" {
		args = append(args, "--output-schema", schemaPath)
	}
	if resumeToken != "" {
		args = append(args, resumeToken)
	}
	args = append(args, "-")
	return args
}

func codexEffortArgs(effort protocol.ReasoningEffort) []string {
	switch effort {
	case protocol.ReasoningEffortNone:
		return []string{"-c", `model_reasoning_effort="low"`}
	case protocol.ReasoningEffortMedium:
		return []string{"-c", `model_reasoning_effort="medium"`}
	case protocol.ReasoningEffortHigh:
		return []string{"-c", `model_reasoning_effort="high"`}
	case "":
		return nil
	default:
		return nil
	}
}

type codexEvent struct {
	Type      string          `json:"type"`
	ThreadID  string          `json:"thread_id"`
	SessionID string          `json:"session_id"`
	Message   string          `json:"message"`
	Text      string          `json:"text"`
	Error     json.RawMessage `json:"error"`
	Usage     *rawTokenUsage  `json:"usage"`
	Item      *codexItem      `json:"item"`
}

type codexItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func parseCodexOutput(stdout, lastMsg []byte, expectJSON bool) protocol.RunResult {
	var res protocol.RunResult
	var sawJSONEvent bool
	var lastEventText string

	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev codexEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		sawJSONEvent = true
		if res.ResumeToken == "" {
			if token := strings.TrimSpace(ev.ThreadID); token != "" {
				res.ResumeToken = token
			} else if token := strings.TrimSpace(ev.SessionID); token != "" {
				res.ResumeToken = token
			}
		}
		if ev.Usage != nil {
			res.Tokens.InputTokens += ev.Usage.InputTokens
			res.Tokens.OutputTokens += ev.Usage.OutputTokens
		}
		if text := extractCodexEventText(&ev); text != "" {
			lastEventText = text
		}
	}

	lastMsgText := strings.TrimSpace(string(lastMsg))
	switch {
	case lastMsgText != "":
		res.Output = string(bytes.TrimSpace(lastMsg))
	case lastEventText != "":
		res.Output = lastEventText
	case !sawJSONEvent:
		res.Output = string(stdout)
	default:
		res.Output = ""
	}

	if expectJSON {
		if trimmed := strings.TrimSpace(res.Output); trimmed != "" {
			res.JSON = []byte(trimmed)
		}
	}
	return res
}

func extractCodexEventText(ev *codexEvent) string {
	if ev.Item != nil && ev.Item.Type == "agent_message" && strings.TrimSpace(ev.Item.Text) != "" {
		return ev.Item.Text
	}
	if strings.TrimSpace(ev.Message) != "" {
		return ev.Message
	}
	if strings.TrimSpace(ev.Text) != "" {
		return ev.Text
	}
	return ""
}

func extractCodexStdoutError(stdout []byte) string {
	var lastErr string
	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev codexEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if ev.Type != "error" && ev.Type != "turn.failed" {
			continue
		}
		if msg := strings.TrimSpace(ev.Message); msg != "" {
			lastErr = msg
			continue
		}
		if msg := extractJSONErrorMessage(ev.Error); msg != "" {
			lastErr = msg
		}
	}
	return SanitizeErrorDetail(lastErr)
}
