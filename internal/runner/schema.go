package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
)

// SchemaRunResult extends protocol.RunResult with retry metadata.
type SchemaRunResult struct {
	protocol.RunResult

	Retried bool
}

// RunWithSchemaRetry invokes r with req and validates res.JSON against req.JSONSchema
// when a schema is specified. On malformed or missing JSON, it retries at most once
// with the validation error appended to the prompt; a second failure returns ErrSchemaValidation.
func RunWithSchemaRetry(ctx context.Context, r protocol.Runner, req protocol.RunRequest) (SchemaRunResult, error) { //nolint:gocritic // mirrors protocol.Runner.Run value parameter
	if r == nil {
		return SchemaRunResult{}, errors.New("runner must not be nil")
	}

	schema := strings.TrimSpace(req.JSONSchema)
	if schema == "" {
		res, err := r.Run(ctx, req)
		return SchemaRunResult{RunResult: res}, err
	}

	required, err := parseRequiredFields(schema)
	if err != nil {
		return SchemaRunResult{}, fmt.Errorf("%w: invalid schema definition: %w", ErrSchemaValidation, err)
	}
	shouldCleanOrphans := (req.Ephemeral || req.CleanOrphanRetry) && strings.TrimSpace(req.ResumeToken) == ""

	first, err := r.Run(ctx, req)
	if err != nil {
		if shouldCleanOrphans && first.ResumeToken != "" {
			cleanOrphanConversation(ctx, r, first.ResumeToken)
			first.ResumeToken = ""
		}
		return SchemaRunResult{RunResult: first}, err
	}

	valErr := validateObjectPayload(first.JSON, required)
	if valErr == nil {
		return SchemaRunResult{RunResult: first}, nil
	}

	retryReq := req
	retryReq.Prompt = fmt.Sprintf(
		"%s\n\n[SCHEMA_VALIDATION_ERROR]\nYour previous output failed JSON schema validation: %s\nRespond with ONLY a valid JSON object matching the required schema.",
		req.Prompt,
		valErr.Error(),
	)

	second, err := r.Run(ctx, retryReq)
	second.Tokens.InputTokens += first.Tokens.InputTokens
	second.Tokens.UncachedInputTokens += first.Tokens.UncachedInputTokens
	second.Tokens.CacheWriteTokens += first.Tokens.CacheWriteTokens
	second.Tokens.CachedInputTokens += first.Tokens.CachedInputTokens
	second.Tokens.OutputTokens += first.Tokens.OutputTokens
	second.Tokens.NumTurns += first.Tokens.NumTurns
	second.Tokens.CostUSD += first.Tokens.CostUSD
	if second.Tokens.CostAccuracy == "" {
		second.Tokens.CostAccuracy = first.Tokens.CostAccuracy
	}
	second.Duration += first.Duration
	if shouldCleanOrphans {
		if first.ResumeToken != "" && first.ResumeToken != second.ResumeToken {
			cleanOrphanConversation(ctx, r, first.ResumeToken)
		}
		if err != nil && second.ResumeToken != "" {
			cleanOrphanConversation(ctx, r, second.ResumeToken)
			second.ResumeToken = ""
		}
	}
	if err != nil {
		return SchemaRunResult{RunResult: second, Retried: true}, err
	}

	if retryValErr := validateObjectPayload(second.JSON, required); retryValErr != nil {
		if shouldCleanOrphans && second.ResumeToken != "" {
			cleanOrphanConversation(ctx, r, second.ResumeToken)
			second.ResumeToken = ""
		}
		return SchemaRunResult{RunResult: second, Retried: true}, fmt.Errorf("%w: after retry: %w", ErrSchemaValidation, retryValErr)
	}
	return SchemaRunResult{RunResult: second, Retried: true}, nil
}

func cleanOrphanConversation(ctx context.Context, r protocol.Runner, id string) {
	if id == "" {
		return
	}
	if cleaner, ok := r.(protocol.ConversationCleaner); ok {
		_ = cleaner.CleanConversations(ctx, []string{id})
	}
}

// ValidateJSONSchema checks that payload is a single valid JSON object containing
// all top-level required properties declared in schemaStr.
func ValidateJSONSchema(payload []byte, schemaStr string) error {
	required, err := parseRequiredFields(schemaStr)
	if err != nil {
		return fmt.Errorf("%w: invalid schema definition: %w", ErrSchemaValidation, err)
	}
	if err := validateObjectPayload(payload, required); err != nil {
		return fmt.Errorf("%w: %w", ErrSchemaValidation, err)
	}
	return nil
}

type jsonSchemaEnvelope struct {
	Type     string   `json:"type"`
	Required []string `json:"required"`
}

func parseRequiredFields(schemaStr string) ([]string, error) {
	var parsed jsonSchemaEnvelope
	if err := json.Unmarshal([]byte(schemaStr), &parsed); err != nil {
		return nil, err
	}
	return parsed.Required, nil
}

func validateObjectPayload(payload []byte, required []string) error {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return errors.New("empty JSON output")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil {
		return fmt.Errorf("invalid JSON object: %w", err)
	}
	if obj == nil {
		return errors.New("expected JSON object, got null")
	}

	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing tokens after JSON object")
	}

	for _, field := range required {
		if _, ok := obj[field]; !ok {
			return fmt.Errorf("missing required property %q", field)
		}
	}
	return nil
}
