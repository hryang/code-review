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
	"time"

	"github.com/hryang/code-review/internal/protocol"
)

// DefaultAgyBinary is the default executable name for the agy CLI runner.
const DefaultAgyBinary = "agy"

const (
	agySchemaContractHeader = "\n\n[JSON_SCHEMA_CONTRACT]\n" +
		"Do NOT call exit_plan_mode or any editing tool. Respond directly in your final message " +
		"with ONLY a single valid JSON object conforming to this JSON Schema (no markdown code fences, no commentary):\n"
	agyMaxStreamLineBytes = 4 * 1024 * 1024
	agyErrorPrefix        = "AGY_ERROR:"
	agyCleanTimeout       = 10 * time.Second
)

var (
	agyConvIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	// agyCleanSem serializes concurrent lens cleanups across distinct AgyRunner instances
	// while remaining cancelable via caller ctx.
	agyCleanSem = make(chan struct{}, 1)
)

var _ protocol.ConversationCleaner = (*AgyRunner)(nil)

// AgyRunner executes headless Review Lens and Lead Reviewer invocations via agy.
type AgyRunner struct {
	Binary string
}

// NewAgyRunner constructs an AgyRunner, defaulting to "agy" when binary is empty.
func NewAgyRunner(binary string) *AgyRunner {
	trimmed := strings.TrimSpace(binary)
	if trimmed == "" {
		trimmed = DefaultAgyBinary
	}
	return &AgyRunner{Binary: trimmed}
}

type agyStreamInput struct {
	Event   string                `json:"event"`
	Message agyStreamInputMessage `json:"message"`
}

type agyStreamInputMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type agyStreamEvent struct {
	Event          string       `json:"event"`
	ConversationID string       `json:"conversation_id"`
	Result         *agyEnvelope `json:"result"`
}

// Run executes req via agy in stream-json mode with the prompt streamed strictly over stdin NDJSON.
func (r *AgyRunner) Run(ctx context.Context, req protocol.RunRequest) (protocol.RunResult, error) { //nolint:gocritic // satisfies protocol.Runner interface signature
	sandboxMode, err := resolveSandboxMode(req.SandboxMode)
	if err != nil {
		return protocol.RunResult{}, err
	}

	agyMode := "plan"
	if sandboxMode == protocol.SandboxEphemeralWorktreeExec {
		// accept-edits rejects run_command in headless -p= mode without a TTY;
		// auto lets verification run tests/probes inside --sandbox.
		agyMode = "auto"
	}

	// agy v1.6+ requires `-p=` with `--input-format stream-json --output-format stream-json`
	// to stream arbitrarily large prompts on stdin. Omit `--disable-slash-commands` because
	// it disables `--mode plan`; guard leading slashes in the prompt payload instead.
	args := []string{
		"-p=",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--mode", agyMode,
		"--sandbox",
	}
	for _, dir := range nonEmptyDirs(req.ReadOnlyDirs) {
		args = append(args, "--add-dir", dir)
	}
	if token := strings.TrimSpace(req.ResumeToken); token != "" {
		args = append(args, "--conversation", token)
	}
	model := strings.TrimSpace(req.Model)
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, agyEffortArgs(req.Effort, model)...)

	schema := strings.TrimSpace(req.JSONSchema)
	hasSchema := schema != ""
	promptText := buildAgyPrompt(req.Prompt, schema)

	stdinLine, err := json.Marshal(agyStreamInput{
		Event: "user",
		Message: agyStreamInputMessage{
			Role:    "user",
			Content: promptText,
		},
	})
	if err != nil {
		return protocol.RunResult{}, fmt.Errorf("encode agy stream input: %w", err)
	}
	stdinLine = append(stdinLine, '\n')

	out, err := execCommand(ctx, &execSpec{
		Binary:  r.Binary,
		Args:    args,
		Dir:     req.WorkDir,
		Stdin:   string(stdinLine),
		Timeout: req.Timeout,
	})
	result := parseAgyOutput(out.Stdout, hasSchema)
	result.Duration = out.Duration
	if req.Ephemeral && result.ResumeToken != "" {
		_ = r.CleanConversations(ctx, []string{result.ResumeToken})
		result.ResumeToken = ""
	}
	if err != nil {
		if errors.Is(err, ErrNonZeroExit) && strings.TrimSpace(string(out.Stderr)) == "" {
			if detail := extractAgyStdoutError(out.Stdout); detail != "" {
				err = formatNonZeroExitError(r.Binary, err, detail)
			}
		}
		return result, fmt.Errorf("agy run: %w", err)
	}
	return result, nil
}

// CleanConversations deletes persisted headless agy conversations by ID on a
// best-effort basis after strict allowlist validation to prevent CLI flag injection.
func (r *AgyRunner) CleanConversations(ctx context.Context, ids []string) error {
	cleanIDs := sanitizeAgyConversationIDs(ids)
	if len(cleanIDs) == 0 {
		return nil
	}
	args := make([]string, 0, 3+len(cleanIDs))
	args = append(args, "conversations", "clean", "-y")
	args = append(args, cleanIDs...)

	waitBase := ctx
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		waitBase = context.WithoutCancel(ctx)
	}
	waitCtx, waitCancel := context.WithTimeout(waitBase, agyCleanTimeout)
	defer waitCancel()
	select {
	case agyCleanSem <- struct{}{}:
		defer func() { <-agyCleanSem }()
	case <-waitCtx.Done():
		return waitCtx.Err()
	}

	_, err := execCommand(context.WithoutCancel(ctx), &execSpec{
		Binary:  r.Binary,
		Args:    args,
		Timeout: agyCleanTimeout,
	})
	return err
}

func sanitizeAgyConversationIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if !agyConvIDPattern.MatchString(id) || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func agyEffortArgs(effort protocol.ReasoningEffort, model string) []string {
	switch effort {
	case protocol.ReasoningEffortNone:
		return []string{flagEffort, "none"}
	case protocol.ReasoningEffortMedium:
		if strings.HasSuffix(strings.ToLower(strings.TrimSpace(model)), "-high") {
			return nil
		}
		return []string{flagEffort, "medium"}
	case protocol.ReasoningEffortHigh:
		return []string{flagEffort, "high"}
	case protocol.ReasoningEffortXHigh:
		return []string{flagEffort, "xhigh"}
	case "":
		return nil
	default:
		return nil
	}
}

func buildAgyPrompt(prompt, schema string) string {
	promptText := prompt
	if strings.HasPrefix(strings.TrimLeft(promptText, " \t\r\n"), "/") {
		promptText = "Prompt:\n" + promptText
	}
	if schema != "" {
		promptText += agySchemaContractHeader + schema
	}
	return promptText
}

type agyEnvelope struct {
	ConversationID   string          `json:"conversation_id"`
	SessionID        string          `json:"session_id"`
	Status           string          `json:"status"`
	Error            json.RawMessage `json:"error"`
	Result           string          `json:"result"`
	Response         string          `json:"response"`
	Text             string          `json:"text"`
	Content          string          `json:"content"`
	Output           string          `json:"output"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Usage            *rawTokenUsage  `json:"usage"`
}

func (e *agyEnvelope) resumeToken() string {
	if token := strings.TrimSpace(e.ConversationID); token != "" {
		return token
	}
	return strings.TrimSpace(e.SessionID)
}

func (e *agyEnvelope) textBody() string {
	for _, candidate := range []string{e.Result, e.Response, e.Text, e.Content, e.Output} {
		if strings.TrimSpace(candidate) != "" {
			return candidate
		}
	}
	return ""
}

func (e *agyEnvelope) isEnvelope() bool {
	return e.ConversationID != "" ||
		e.SessionID != "" ||
		e.Result != "" ||
		e.Response != "" ||
		e.Text != "" ||
		e.Content != "" ||
		e.Output != "" ||
		len(bytes.TrimSpace(e.StructuredOutput)) > 0 ||
		e.Usage != nil
}

func parseAgyOutput(stdout []byte, expectJSON bool) protocol.RunResult {
	trimmed := bytes.TrimSpace(stdout)
	res := protocol.RunResult{
		Output: string(stdout),
	}
	if len(trimmed) == 0 {
		return res
	}

	if parsed, ok := parseAgyStreamOutput(trimmed, expectJSON); ok {
		return parsed
	}

	var env agyEnvelope
	if err := json.Unmarshal(trimmed, &env); err == nil && env.isEnvelope() {
		populateFromAgyEnvelope(&res, &env, expectJSON)
		return res
	}

	if expectJSON {
		res.JSON = cleanJSONPayload(trimmed)
	}
	return res
}

const streamEventResult = "result"

func parseAgyStreamOutput(stdout []byte, expectJSON bool) (protocol.RunResult, bool) {
	var res protocol.RunResult
	var sawStreamEvent bool
	var initConvID string
	var resultEnv *agyEnvelope

	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	scanner.Buffer(make([]byte, 0, 64*1024), agyMaxStreamLineBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev agyStreamEvent
		if err := json.Unmarshal(line, &ev); err != nil || ev.Event == "" {
			continue
		}
		sawStreamEvent = true
		if id := strings.TrimSpace(ev.ConversationID); id != "" && initConvID == "" {
			initConvID = id
		}
		if ev.Event == streamEventResult && ev.Result != nil {
			envCopy := *ev.Result
			resultEnv = &envCopy
		}
	}
	if !sawStreamEvent {
		return protocol.RunResult{}, false
	}
	if resultEnv != nil {
		populateFromAgyEnvelope(&res, resultEnv, expectJSON)
	}
	if res.ResumeToken == "" {
		res.ResumeToken = initConvID
	}
	return res, true
}

func populateFromAgyEnvelope(res *protocol.RunResult, env *agyEnvelope, expectJSON bool) {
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

func extractAgyStdoutError(stdout []byte) string {
	trimmed := bytes.TrimSpace(stdout)
	if len(trimmed) == 0 {
		return ""
	}

	var streamResultErr string
	var agyErrLine string

	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 0, 64*1024), agyMaxStreamLineBytes)
	for scanner.Scan() {
		rawLine := bytes.TrimSpace(scanner.Bytes())
		if len(rawLine) == 0 {
			continue
		}
		var ev agyStreamEvent
		if err := json.Unmarshal(rawLine, &ev); err == nil && ev.Event == streamEventResult && ev.Result != nil {
			if msg := extractJSONErrorMessage(ev.Result.Error); msg != "" {
				streamResultErr = msg
			}
		}
		if msg := extractAgyErrorLine(string(rawLine)); msg != "" {
			agyErrLine = msg
		}
	}

	if streamResultErr != "" {
		return SanitizeErrorDetail(streamResultErr)
	}
	if agyErrLine != "" {
		return SanitizeErrorDetail(agyErrLine)
	}

	var env agyEnvelope
	if err := json.Unmarshal(trimmed, &env); err == nil {
		if msg := extractJSONErrorMessage(env.Error); msg != "" {
			return SanitizeErrorDetail(msg)
		}
	}
	return ""
}

func extractAgyErrorLine(line string) string {
	_, tail, ok := strings.Cut(line, agyErrorPrefix)
	if !ok {
		return ""
	}
	tail = strings.TrimSpace(tail)
	if tail == "" {
		return ""
	}
	if msg := extractJSONErrorMessage(json.RawMessage(tail)); msg != "" {
		return msg
	}
	return tail
}

func cleanJSONPayload(raw []byte) []byte {
	trimmed := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(trimmed, "```") {
		return []byte(trimmed)
	}
	_, after, ok := strings.Cut(trimmed, "\n")
	if !ok {
		return []byte(trimmed)
	}
	inner := strings.TrimSpace(after)
	if before, ok := strings.CutSuffix(inner, "```"); ok {
		return []byte(strings.TrimSpace(before))
	}
	return []byte(trimmed)
}
