// Package runner executes headless external Agent CLI runners and native
// read-only review commands inside isolated process groups.
package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hryang/code-review/internal/procgroup"
	"github.com/hryang/code-review/internal/protocol"
)

const (
	// RunnerNameQoder is the canonical runner name for Qoder CLI.
	RunnerNameQoder = "qoder"
	// DefaultQoderCLIBinary is the preferred official executable name for Qoder CLI.
	DefaultQoderCLIBinary = "qodercli"
	// FallbackQoderBinary is the fallback executable name when qodercli is not on PATH.
	FallbackQoderBinary = "qoder"

	defaultWaitDelay   = 2 * time.Second
	maxStderrErrorSize = 1024
	// MaxErrorDetailBytes caps sanitized single-line error summaries.
	MaxErrorDetailBytes = 512
)

// Sentinel errors returned by runners so callers can classify failures accurately.
var (
	// ErrTimeout indicates a subprocess exceeded its configured timeout deadline.
	ErrTimeout = errors.New("runner timed out")
	// ErrSchemaValidation indicates output did not satisfy the requested JSON Schema.
	ErrSchemaValidation = errors.New("runner JSON schema validation failed")
	// ErrRunnerUnavailable indicates the target runner binary could not be located or executed.
	ErrRunnerUnavailable = errors.New("runner binary unavailable")
	// ErrNonZeroExit indicates the subprocess exited with a non-zero status code.
	ErrNonZeroExit = errors.New("runner exited with non-zero status")
	// ErrMaxTurns indicates the runner stopped because it reached its configured turn cap.
	ErrMaxTurns = errors.New("runner reached max turns")
	// ErrSandboxUnavailable indicates the runner cannot enforce the requested sandbox mode safely.
	ErrSandboxUnavailable = errors.New("runner sandbox unavailable")
)

type execSpec struct {
	Binary  string
	Args    []string
	Dir     string
	Stdin   string
	Env     []string
	Timeout time.Duration
}

type execOutput struct {
	Stdout   []byte
	Stderr   []byte
	Duration time.Duration
}

// CanonicalName trims and lowercases name and normalizes "qodercli" to "qoder".
func CanonicalName(name string) string {
	normalized := strings.ToLower(strings.TrimSpace(name))
	if normalized == DefaultQoderCLIBinary {
		return RunnerNameQoder
	}
	return normalized
}

// ResolveQoderBinary locates the Qoder CLI executable on PATH, preferring
// "qodercli" and falling back to "qoder".
func ResolveQoderBinary() (string, error) {
	for _, candidate := range []string{DefaultQoderCLIBinary, FallbackQoderBinary} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("%w: neither %q nor %q found in PATH", ErrRunnerUnavailable, DefaultQoderCLIBinary, FallbackQoderBinary)
}

// ResolveBinary resolves the executable path on PATH for a configured runner name.
func ResolveBinary(name string) (string, error) {
	switch CanonicalName(name) {
	case DefaultAgyBinary:
		path, err := exec.LookPath(DefaultAgyBinary)
		if err != nil {
			return "", fmt.Errorf("%w: %s: %w", ErrRunnerUnavailable, DefaultAgyBinary, err)
		}
		return path, nil
	case DefaultCodexBinary:
		path, err := exec.LookPath(DefaultCodexBinary)
		if err != nil {
			return "", fmt.Errorf("%w: %s: %w", ErrRunnerUnavailable, DefaultCodexBinary, err)
		}
		return path, nil
	case RunnerNameQoder:
		return ResolveQoderBinary()
	case RunnerNameClaude:
		path, err := exec.LookPath(DefaultClaudeBinary)
		if err != nil {
			return "", fmt.Errorf("%w: %s: %w", ErrRunnerUnavailable, DefaultClaudeBinary, err)
		}
		return path, nil
	default:
		return "", fmt.Errorf("unsupported runner %q (expected %q, %q, %q, or %q)", name, DefaultAgyBinary, DefaultCodexBinary, RunnerNameQoder, RunnerNameClaude)
	}
}

// NewByName constructs a protocol.Runner for the given configured runner name.
func NewByName(name string) (protocol.Runner, error) {
	switch CanonicalName(name) {
	case DefaultAgyBinary:
		return NewAgyRunner(""), nil
	case DefaultCodexBinary:
		return NewCodexRunner(""), nil
	case RunnerNameQoder:
		return NewQoderRunner(""), nil
	case RunnerNameClaude:
		return NewClaudeRunner(""), nil
	default:
		return nil, fmt.Errorf("unsupported runner %q (expected %q, %q, %q, or %q)", name, DefaultAgyBinary, DefaultCodexBinary, RunnerNameQoder, RunnerNameClaude)
	}
}

func execCommand(ctx context.Context, spec *execSpec) (execOutput, error) {
	binary := strings.TrimSpace(spec.Binary)
	if binary == "" {
		return execOutput{}, fmt.Errorf("%w: empty binary name", ErrRunnerUnavailable)
	}

	if _, err := exec.LookPath(binary); err != nil {
		return execOutput{}, fmt.Errorf("%w: %s: %w", ErrRunnerUnavailable, binary, err)
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if spec.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, spec.Timeout)
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, binary, spec.Args...)
	cmd.Dir = spec.Dir
	if len(spec.Env) > 0 {
		cmd.Env = spec.Env
	}
	cmd.Stdin = strings.NewReader(spec.Stdin)
	procgroup.Configure(cmd, defaultWaitDelay)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	runErr := cmd.Run()
	duration := time.Since(start)

	out := execOutput{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		Duration: duration,
	}

	if runErr == nil {
		return out, nil
	}

	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return out, fmt.Errorf("%w: %s after %s: %w", ErrTimeout, binary, duration.Round(time.Millisecond), runCtx.Err())
	}
	if errors.Is(runCtx.Err(), context.Canceled) {
		return out, fmt.Errorf("runner %s canceled: %w", binary, runCtx.Err())
	}
	if errors.Is(runErr, exec.ErrNotFound) {
		return out, fmt.Errorf("%w: %s: %w", ErrRunnerUnavailable, binary, runErr)
	}

	snippet := truncateForError(stderr.Bytes(), maxStderrErrorSize)
	if snippet != "" {
		return out, fmt.Errorf("%w: %s (%s): %w", ErrNonZeroExit, binary, snippet, runErr)
	}
	return out, fmt.Errorf("%w: %s: %w", ErrNonZeroExit, binary, runErr)
}

func writeTempFile(pattern, content string) (path string, cleanup func(), err error) {
	tmp, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", nil, fmt.Errorf("create temp file %s: %w", pattern, err)
	}
	path = tmp.Name()
	cleanup = func() {
		_ = os.Remove(path)
	}
	if content != "" {
		if _, err := tmp.WriteString(content); err != nil {
			_ = tmp.Close()
			cleanup()
			return "", nil, fmt.Errorf("write temp file %s: %w", path, err)
		}
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("close temp file %s: %w", path, err)
	}
	return path, cleanup, nil
}

func truncateForError(data []byte, limit int) string {
	text := strings.TrimSpace(string(data))
	if limit <= 0 || len(text) <= limit {
		return text
	}
	return text[:limit] + "..."
}

// SanitizeErrorDetail collapses runs of whitespace/newlines into single spaces,
// trims surrounding whitespace, and truncates to at most MaxErrorDetailBytes
// bytes on a valid UTF-8 rune boundary.
func SanitizeErrorDetail(raw string) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	if len(collapsed) <= MaxErrorDetailBytes {
		return collapsed
	}
	const ellipsis = "..."
	cut := MaxErrorDetailBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(collapsed[cut]) {
		cut--
	}
	return strings.TrimRight(collapsed[:cut], " ") + ellipsis
}

func formatNonZeroExitError(binary string, err error, detail string) error {
	cleaned := SanitizeErrorDetail(detail)
	if cleaned == "" {
		return err
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return fmt.Errorf("%w: %s (%s): %w", ErrNonZeroExit, strings.TrimSpace(binary), cleaned, exitErr)
	}
	return fmt.Errorf("%w: %s (%s): %w", ErrNonZeroExit, strings.TrimSpace(binary), cleaned, err)
}

func extractJSONErrorMessage(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		ShortError string `json:"short_error"`
		Message    string `json:"message"`
		Error      string `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		for _, candidate := range []string{obj.ShortError, obj.Message, obj.Error} {
			if trimmedCandidate := strings.TrimSpace(candidate); trimmedCandidate != "" {
				return trimmedCandidate
			}
		}
	}
	return ""
}

func resolveSandboxMode(mode protocol.SandboxMode) (protocol.SandboxMode, error) {
	if mode == "" {
		return protocol.SandboxRepoReadOnly, nil
	}
	if !mode.Valid() {
		return "", fmt.Errorf("invalid sandbox mode %q", mode)
	}
	return mode, nil
}

func nonEmptyDirs(dirs []string) []string {
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		trimmed := strings.TrimSpace(dir)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

type rawTokenUsage struct {
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	CachedTokens      int64 `json:"cached_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
}
