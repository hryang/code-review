package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
)

// DefaultAgyBinary is the default executable name for the agy CLI runner.
const DefaultAgyBinary = "agy"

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

// Run executes req via agy in print mode with the prompt piped strictly over stdin.
func (r *AgyRunner) Run(ctx context.Context, req protocol.RunRequest) (protocol.RunResult, error) { //nolint:gocritic // satisfies protocol.Runner interface signature
	sandboxMode, err := resolveSandboxMode(req.SandboxMode)
	if err != nil {
		return protocol.RunResult{}, err
	}

	agyMode := "plan"
	if sandboxMode == protocol.SandboxEphemeralWorktreeExec {
		agyMode = "accept-edits"
	}

	args := []string{"-p", "--mode", agyMode, "--sandbox", "--disable-slash-commands", "--output-format", "json"}
	for _, dir := range nonEmptyDirs(req.ReadOnlyDirs) {
		args = append(args, "--add-dir", dir)
	}
	if token := strings.TrimSpace(req.ResumeToken); token != "" {
		args = append(args, "--conversation", token)
	}
	if model := strings.TrimSpace(req.Model); model != "" {
		args = append(args, "--model", model)
	}

	schema := strings.TrimSpace(req.JSONSchema)
	hasSchema := schema != ""
	if hasSchema {
		var schemaPath string
		var cleanup func()
		schemaPath, cleanup, err = writeTempFile("cr-agy-schema-*.json", schema)
		if err != nil {
			return protocol.RunResult{}, err
		}
		defer cleanup()
		args = append(args, "--json-schema", schemaPath)
	}

	out, err := execCommand(ctx, &execSpec{
		Binary:  r.Binary,
		Args:    args,
		Dir:     req.WorkDir,
		Stdin:   req.Prompt,
		Timeout: req.Timeout,
	})
	result := parseAgyOutput(out.Stdout, hasSchema)
	result.Duration = out.Duration
	if err != nil {
		return result, fmt.Errorf("agy run: %w", err)
	}
	return result, nil
}

type agyEnvelope struct {
	ConversationID   string          `json:"conversation_id"`
	SessionID        string          `json:"session_id"`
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

	var env agyEnvelope
	if err := json.Unmarshal(trimmed, &env); err == nil && env.isEnvelope() {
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
				res.JSON = []byte(strings.TrimSpace(textBody))
			}
		default:
			res.Output = ""
		}
		return res
	}

	if expectJSON {
		res.JSON = append([]byte(nil), trimmed...)
	}
	return res
}
