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

const flagDisable = "--disable"

// CodexRunner executes headless Review Lens and Lead Reviewer invocations via codex.
type CodexRunner struct {
	Binary   string
	Hermetic *HermeticOptions
}

// NewCodexRunner constructs a CodexRunner, defaulting to "codex" when binary is empty.
func NewCodexRunner(binary string) *CodexRunner {
	return NewCodexRunnerWithOptions(binary, nil)
}

// NewCodexRunnerWithOptions constructs a CodexRunner with optional hermetic isolation.
func NewCodexRunnerWithOptions(binary string, hermetic *HermeticOptions) *CodexRunner {
	trimmed := strings.TrimSpace(binary)
	if trimmed == "" {
		trimmed = DefaultCodexBinary
	}
	return &CodexRunner{Binary: trimmed, Hermetic: hermetic}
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

	args := buildCodexArgs(&req, sandboxMode, lastMsgPath, schemaPath, r.Hermetic != nil)
	binary := r.Binary
	if r.Hermetic != nil && r.Hermetic.Wrapper != nil {
		binary, args = r.Hermetic.Wrapper(binary, args)
	}
	var env []string
	if r.Hermetic != nil {
		env = mergeEnv(r.Hermetic.Env, r.Hermetic.EnvOverrides)
	}
	out, err := execCommand(ctx, &execSpec{
		Binary:  binary,
		Args:    args,
		Dir:     req.WorkDir,
		Env:     env,
		Stdin:   req.Prompt,
		Timeout: req.Timeout,
	})

	lastMsgBytes, readErr := os.ReadFile(filepath.Clean(lastMsgPath))
	if readErr != nil {
		lastMsgBytes = nil
	}

	result := parseCodexOutput(out.Stdout, lastMsgBytes, hasSchema)
	if req.Ephemeral && strings.TrimSpace(req.ResumeToken) == "" {
		result.ResumeToken = ""
	}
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

func buildCodexArgs(req *protocol.RunRequest, sandboxMode protocol.SandboxMode, lastMsgPath, schemaPath string, hermetic bool) []string {
	codexSandbox := "read-only"
	if sandboxMode == protocol.SandboxEphemeralWorktreeExec {
		codexSandbox = "workspace-write"
	}

	// Place sandbox/workspace and headless review isolation flags before the optional
	// "resume" subcommand so both fresh and resumed invocations satisfy
	// `codex exec [OPTIONS] <COMMAND>`.
	// Do NOT pass --add-dir for ReadOnlyDirs: codex-rs maps --add-dir to
	// additional_writable_roots, which would grant write access under workspace-write.
	args := []string{
		"exec",
		"--skip-git-repo-check",
		"-s", codexSandbox,
		"-c", `approval_policy="never"`,
		"-c", `web_search="disabled"`,
		flagDisable, "collab",
		flagDisable, "multi_agent_v2",
	}
	if hermetic {
		for _, feature := range []string{"browser_use", "computer_use", "apps", "plugins", "hooks", "multi_agent", "image_generation"} {
			args = append(args, flagDisable, feature)
		}
	}
	if workDir := strings.TrimSpace(req.WorkDir); workDir != "" {
		args = append(args, "-C", workDir)
	}

	resumeToken := strings.TrimSpace(req.ResumeToken)
	if resumeToken != "" {
		args = append(args, "resume")
	} else if req.Ephemeral {
		args = append(args, "--ephemeral")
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
	case protocol.ReasoningEffortLow, protocol.ReasoningEffortNone:
		return []string{"-c", `model_reasoning_effort="low"`}
	case protocol.ReasoningEffortMedium:
		return []string{"-c", `model_reasoning_effort="medium"`}
	case protocol.ReasoningEffortHigh:
		return []string{"-c", `model_reasoning_effort="high"`}
	case protocol.ReasoningEffortXHigh:
		return []string{"-c", `model_reasoning_effort="xhigh"`}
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
		if ev.Type == "turn.completed" {
			res.Tokens.NumTurns++
		}
		if ev.Usage != nil {
			res.Tokens.InputTokens += ev.Usage.InputTokens
			res.Tokens.CachedInputTokens += max(ev.Usage.CachedInputTokens, ev.Usage.CachedTokens)
			res.Tokens.CacheWriteTokens += ev.Usage.CacheWriteInputTokens
			res.Tokens.OutputTokens += ev.Usage.OutputTokens
		}
		if text := extractCodexEventText(&ev); text != "" {
			lastEventText = text
		}
	}

	if res.Tokens.InputTokens > 0 || res.Tokens.CachedInputTokens > 0 || res.Tokens.CacheWriteTokens > 0 {
		res.Tokens.UncachedInputTokens = max(int64(0), res.Tokens.InputTokens-res.Tokens.CachedInputTokens-res.Tokens.CacheWriteTokens)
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
			cleaned := cleanJSONPayload([]byte(trimmed))
			res.JSON = extractJSONObjectBytes(cleaned)
		}
	}
	return res
}

func extractJSONObjectBytes(raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || json.Valid(trimmed) {
		return trimmed
	}
	start := bytes.IndexByte(trimmed, '{')
	end := bytes.LastIndexByte(trimmed, '}')
	if start >= 0 && end > start {
		candidate := bytes.TrimSpace(trimmed[start : end+1])
		if json.Valid(candidate) {
			return candidate
		}
	}
	return trimmed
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
