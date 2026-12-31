package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
)

const (
	qoderReadOnlyTools      = "Read,Grep,Glob"
	qoderReadOnlyDisallowed = "Write,Edit,MultiEdit,NotebookEdit,Bash,Agent,TodoWrite"
	qoderMaxStreamLineBytes = 4 * 1024 * 1024
)

var qoderSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// QoderRunner executes headless Review Lens and Lead Reviewer invocations via qodercli.
// It intentionally does not implement protocol.ConversationCleaner because qodercli's
// --delete-session <index> uses unstable dynamic list indices.
type QoderRunner struct {
	Binary string
}

// NewQoderRunner constructs a QoderRunner. When binary is empty, Run resolves
// "qodercli" first and falls back to "qoder" on PATH.
func NewQoderRunner(binary string) *QoderRunner {
	return &QoderRunner{Binary: strings.TrimSpace(binary)}
}

// SupportsEphemeralWorktreeExec reports that qodercli has no native OS sandbox
// and locks its tools to Read,Grep,Glob only. Verification uses the read-only
// static fallback instead of unlocking Bash/Write.
func (*QoderRunner) SupportsEphemeralWorktreeExec() bool { return false }

// Run executes req via qodercli in headless print mode with strict MCP isolation,
// tool-level sandbox locking, and prompts piped strictly over stdin.
func (r *QoderRunner) Run(ctx context.Context, req protocol.RunRequest) (protocol.RunResult, error) { //nolint:gocritic // satisfies protocol.Runner interface signature
	sandboxMode, err := resolveSandboxMode(req.SandboxMode)
	if err != nil {
		return protocol.RunResult{}, err
	}
	if sandboxMode == protocol.SandboxEphemeralWorktreeExec {
		return protocol.RunResult{}, fmt.Errorf("qoder run: %w: qodercli lacks a native OS sandbox for %s", ErrSandboxUnavailable, sandboxMode)
	}

	resumeToken := strings.TrimSpace(req.ResumeToken)
	if resumeToken != "" && !qoderSessionIDPattern.MatchString(resumeToken) {
		return protocol.RunResult{}, fmt.Errorf("qoder run: invalid resume token %q", resumeToken)
	}

	binary := strings.TrimSpace(r.Binary)
	if binary == "" {
		binary, err = ResolveQoderBinary()
		if err != nil {
			return protocol.RunResult{}, fmt.Errorf("qoder run: %w", err)
		}
	}

	args := buildQoderArgs(&req, resumeToken)
	schema := strings.TrimSpace(req.JSONSchema)
	hasSchema := schema != ""
	promptText := buildAgyPrompt(req.Prompt, schema)

	out, err := execCommand(ctx, &execSpec{
		Binary:  binary,
		Args:    args,
		Dir:     req.WorkDir,
		Stdin:   promptText,
		Timeout: req.Timeout,
	})

	parsed := parseQoderOutput(out.Stdout, hasSchema)
	result := parsed.result
	result.Duration = out.Duration
	if req.Ephemeral && resumeToken == "" {
		result.ResumeToken = ""
	}

	if err != nil {
		if errors.Is(err, ErrNonZeroExit) && strings.TrimSpace(string(out.Stderr)) == "" {
			if detail := extractQoderStdoutError(out.Stdout, &parsed); detail != "" {
				err = formatNonZeroExitError(binary, err, detail)
			}
		}
		return result, fmt.Errorf("qoder run: %w", err)
	}
	if parsed.isError {
		detail := SanitizeErrorDetail(parsed.errDetail)
		if detail == "" {
			detail = "envelope reported is_error"
		}
		return result, fmt.Errorf("qoder run: %w: %s (%s)", ErrNonZeroExit, binary, detail)
	}
	return result, nil
}

func buildQoderArgs(req *protocol.RunRequest, resumeToken string) []string {
	args := []string{
		"--strict-mcp-config",
		"--permission-mode", "dont_ask",
	}
	if workDir := strings.TrimSpace(req.WorkDir); workDir != "" {
		args = append(args, "-w", workDir)
	}
	args = append(args, qoderSandboxToolArgs()...)
	for _, dir := range nonEmptyDirs(req.ReadOnlyDirs) {
		args = append(args, "--add-dir", dir)
	}
	if resumeToken != "" {
		args = append(args, "--resume", resumeToken)
	} else if req.Ephemeral {
		args = append(args, "--no-session-persistence")
	}
	if model := strings.TrimSpace(req.Model); model != "" {
		args = append(args, "-m", model)
	}
	args = append(args, "--output-format", "json", "-p")
	return args
}

func qoderSandboxToolArgs() []string {
	return []string{
		"--tools", qoderReadOnlyTools,
		"--allowed-tools", qoderReadOnlyTools,
		"--disallowed-tools", qoderReadOnlyDisallowed,
	}
}

type qoderEnvelope struct {
	Type             string          `json:"type"`
	SessionID        string          `json:"session_id"`
	ConversationID   string          `json:"conversation_id"`
	ThreadID         string          `json:"thread_id"`
	Status           string          `json:"status"`
	IsError          bool            `json:"is_error"`
	Error            json.RawMessage `json:"error"`
	Message          json.RawMessage `json:"message"`
	Result           string          `json:"result"`
	Response         string          `json:"response"`
	Text             string          `json:"text"`
	Content          string          `json:"content"`
	Output           string          `json:"output"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Usage            *rawTokenUsage  `json:"usage"`
}

func (e *qoderEnvelope) resumeToken() string {
	for _, candidate := range []string{e.SessionID, e.ConversationID, e.ThreadID} {
		if token := strings.TrimSpace(candidate); token != "" {
			return token
		}
	}
	return ""
}

func (e *qoderEnvelope) textBody() string {
	for _, candidate := range []string{e.Result, e.Response, e.Text, e.Content, e.Output} {
		if strings.TrimSpace(candidate) != "" {
			return candidate
		}
	}
	return ""
}

func hasNonNullJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func isKnownQoderEventType(t string) bool {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "system", "assistant", "result", "error":
		return true
	default:
		return false
	}
}

func (e *qoderEnvelope) isErrorStatus() bool {
	return e.IsError ||
		strings.EqualFold(strings.TrimSpace(e.Status), "error") ||
		strings.EqualFold(strings.TrimSpace(e.Type), "error") ||
		extractJSONErrorMessage(e.Error) != ""
}

func (e *qoderEnvelope) isEnvelope() bool {
	return isKnownQoderEventType(e.Type) ||
		strings.TrimSpace(e.SessionID) != "" ||
		strings.TrimSpace(e.ConversationID) != "" ||
		strings.TrimSpace(e.ThreadID) != "" ||
		strings.EqualFold(strings.TrimSpace(e.Status), "error") ||
		e.IsError ||
		hasNonNullJSON(e.Error) ||
		e.Result != "" ||
		e.Response != "" ||
		e.Text != "" ||
		e.Content != "" ||
		e.Output != "" ||
		hasNonNullJSON(e.StructuredOutput) ||
		e.Usage != nil
}

type parsedQoderOutput struct {
	result     protocol.RunResult
	isEnvelope bool
	isError    bool
	errDetail  string
}

func parseQoderOutput(stdout []byte, expectJSON bool) parsedQoderOutput {
	trimmed := bytes.TrimSpace(stdout)
	out := parsedQoderOutput{
		result: protocol.RunResult{
			Output: string(stdout),
		},
	}
	if len(trimmed) == 0 {
		return out
	}

	var single qoderEnvelope
	if err := json.Unmarshal(trimmed, &single); err == nil && single.isEnvelope() {
		out.isEnvelope = true
		populateFromQoderEnvelope(&out.result, &single, expectJSON)
		if single.isErrorStatus() {
			out.isError = true
			out.errDetail = extractQoderEnvelopeError(&single)
		}
		return out
	}

	if streamParsed, ok := parseQoderStreamOutput(trimmed, expectJSON); ok {
		return streamParsed
	}

	if expectJSON {
		out.result.JSON = cleanJSONPayload(trimmed)
	}
	return out
}

type qoderStreamState struct {
	sawEvent          bool
	initSessionID     string
	lastAssistantText string
	lastErrorDetail   string
	resultEnv         *qoderEnvelope
}

func (s *qoderStreamState) ingest(line []byte) {
	var ev qoderEnvelope
	if err := json.Unmarshal(line, &ev); err != nil || !ev.isEnvelope() {
		return
	}
	s.sawEvent = true
	if id := ev.resumeToken(); id != "" && s.initSessionID == "" {
		s.initSessionID = id
	}
	if text := extractQoderStreamText(&ev); text != "" {
		s.lastAssistantText = text
	}
	if ev.Type == streamEventResult {
		envCopy := ev
		s.resultEnv = &envCopy
		return
	}
	if ev.isErrorStatus() {
		if msg := extractQoderEnvelopeError(&ev); msg != "" {
			s.lastErrorDetail = msg
		}
	}
}

func (s *qoderStreamState) finalize(expectJSON bool) parsedQoderOutput {
	out := parsedQoderOutput{isEnvelope: true}
	if s.resultEnv != nil {
		s.applyResultEnv(&out, expectJSON)
	} else {
		s.applyFallback(&out, expectJSON)
	}
	if out.result.ResumeToken == "" {
		out.result.ResumeToken = s.initSessionID
	}
	return out
}

func (s *qoderStreamState) applyResultEnv(out *parsedQoderOutput, expectJSON bool) {
	populateFromQoderEnvelope(&out.result, s.resultEnv, expectJSON)
	if out.result.Output == "" && len(out.result.JSON) == 0 && s.lastAssistantText != "" {
		out.result.Output = s.lastAssistantText
		if expectJSON {
			out.result.JSON = cleanJSONPayload([]byte(s.lastAssistantText))
		}
	}
	if s.resultEnv.isErrorStatus() {
		out.isError = true
		out.errDetail = extractQoderEnvelopeError(s.resultEnv)
	}
	if out.errDetail == "" && s.lastErrorDetail != "" {
		out.isError = true
		out.errDetail = s.lastErrorDetail
	}
}

func (s *qoderStreamState) applyFallback(out *parsedQoderOutput, expectJSON bool) {
	if s.lastAssistantText != "" {
		out.result.Output = s.lastAssistantText
		if expectJSON {
			out.result.JSON = cleanJSONPayload([]byte(s.lastAssistantText))
		}
	}
	if s.lastErrorDetail != "" {
		out.isError = true
		out.errDetail = s.lastErrorDetail
	}
}

func parseQoderStreamOutput(stdout []byte, expectJSON bool) (parsedQoderOutput, bool) {
	var state qoderStreamState
	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	scanner.Buffer(make([]byte, 0, 64*1024), qoderMaxStreamLineBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		state.ingest(line)
	}
	if scanErr := scanner.Err(); scanErr != nil {
		if !state.sawEvent {
			return parsedQoderOutput{}, false
		}
		out := state.finalize(expectJSON)
		out.isError = true
		if out.errDetail == "" {
			out.errDetail = fmt.Sprintf("stream-json scan failed: %v", scanErr)
		}
		return out, true
	}
	if !state.sawEvent {
		return parsedQoderOutput{}, false
	}
	return state.finalize(expectJSON), true
}

func populateFromQoderEnvelope(res *protocol.RunResult, env *qoderEnvelope, expectJSON bool) {
	res.ResumeToken = env.resumeToken()
	if env.Usage != nil {
		res.Tokens = protocol.TokenUsage{
			InputTokens:  env.Usage.InputTokens,
			OutputTokens: env.Usage.OutputTokens,
		}
	}

	structured := bytes.TrimSpace(env.StructuredOutput)
	textBody := env.textBody()
	switch {
	case len(structured) > 0 && !bytes.Equal(structured, []byte("null")):
		res.JSON = append([]byte(nil), structured...)
		if textBody != "" {
			res.Output = textBody
		} else {
			res.Output = string(structured)
		}
	case textBody != "":
		res.Output = textBody
		if expectJSON {
			res.JSON = cleanJSONPayload([]byte(textBody))
		}
	default:
		res.Output = ""
	}
}

func extractQoderStreamText(ev *qoderEnvelope) string {
	if ev.Type != "assistant" {
		return ""
	}
	if text := ev.textBody(); text != "" {
		return text
	}
	trimmedMsg := bytes.TrimSpace(ev.Message)
	if len(trimmedMsg) == 0 {
		return ""
	}
	var msg struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(trimmedMsg, &msg); err != nil {
		return ""
	}
	var parts []string
	for _, block := range msg.Content {
		if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "")
}

func extractQoderEnvelopeError(env *qoderEnvelope) string {
	if msg := extractJSONErrorMessage(env.Error); msg != "" {
		return msg
	}
	if text := strings.TrimSpace(env.Result); text != "" {
		return text
	}
	if msg := extractJSONErrorMessage(env.Message); msg != "" {
		return msg
	}
	return ""
}

func extractQoderStdoutError(stdout []byte, parsed *parsedQoderOutput) string {
	if parsed != nil && parsed.errDetail != "" {
		return SanitizeErrorDetail(parsed.errDetail)
	}
	trimmed := bytes.TrimSpace(stdout)
	if len(trimmed) == 0 {
		return ""
	}
	if parsed != nil && parsed.isEnvelope {
		if text := strings.TrimSpace(parsed.result.Output); text != "" {
			return SanitizeErrorDetail(text)
		}
		if plain := extractNonEnvelopeStdoutError(trimmed); plain != "" {
			return SanitizeErrorDetail(plain)
		}
		return ""
	}
	return SanitizeErrorDetail(string(trimmed))
}

func extractNonEnvelopeStdoutError(stdout []byte) string {
	var lines []string
	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	scanner.Buffer(make([]byte, 0, 64*1024), qoderMaxStreamLineBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev qoderEnvelope
		if err := json.Unmarshal(line, &ev); err == nil && ev.isEnvelope() {
			continue
		}
		lines = append(lines, string(line))
	}
	return strings.Join(lines, " ")
}
