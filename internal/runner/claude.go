package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
)

const (
	// RunnerNameClaude is the canonical runner name for Claude Code CLI.
	RunnerNameClaude = "claude"
	// DefaultClaudeBinary is the official executable name for Claude Code CLI.
	DefaultClaudeBinary = "claude"
	// DefaultClaudeMaxConcurrency limits concurrent claude subprocesses by default.
	DefaultClaudeMaxConcurrency = 5

	claudeReadOnlyTools      = "Read,Grep,Glob"
	claudeReadOnlyDisallowed = "Write,Edit,MultiEdit,NotebookEdit,Bash,Agent,TodoWrite,WebFetch,WebSearch"

	flagEffort    = "--effort"
	flagThinking  = "--thinking"
	valueEnabled  = "enabled"
	valueDisabled = "disabled"
)

var claudeSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ClaudeOptions configures endpoint isolation, settings, and concurrency for ClaudeRunner.
type ClaudeOptions struct {
	Settings       string
	APIKeyEnv      string
	Env            map[string]string
	Bare           bool
	MaxConcurrency int
	Hermetic       *HermeticOptions
}

// ClaudeRunner executes headless Review Lens and Lead Reviewer invocations via
// Claude Code CLI in JSON result mode.
type ClaudeRunner struct {
	Binary  string
	Options ClaudeOptions
	sem     chan struct{}
}

// NewClaudeRunner constructs a ClaudeRunner with default concurrency options.
func NewClaudeRunner(binary string) *ClaudeRunner {
	return NewClaudeRunnerWithOptions(binary, ClaudeOptions{MaxConcurrency: DefaultClaudeMaxConcurrency})
}

// NewClaudeRunnerWithOptions constructs a ClaudeRunner with explicit options.
func NewClaudeRunnerWithOptions(binary string, opts ClaudeOptions) *ClaudeRunner {
	trimmed := strings.TrimSpace(binary)
	if trimmed == "" {
		trimmed = DefaultClaudeBinary
	}
	r := &ClaudeRunner{Binary: trimmed, Options: opts}
	if opts.MaxConcurrency > 0 {
		r.sem = make(chan struct{}, opts.MaxConcurrency)
	}
	return r
}

// Run executes req via claude in headless print mode with strict MCP isolation,
// tool-level sandbox locking, and prompts piped strictly over stdin.
func (r *ClaudeRunner) Run(ctx context.Context, req protocol.RunRequest) (protocol.RunResult, error) { //nolint:gocritic // satisfies protocol.Runner interface signature
	sandboxMode, err := resolveSandboxMode(req.SandboxMode)
	if err != nil {
		return protocol.RunResult{}, err
	}
	resumeToken, err := validateClaudeResumeToken(req.ResumeToken)
	if err != nil {
		return protocol.RunResult{}, err
	}
	binary, err := r.resolveBinary()
	if err != nil {
		return protocol.RunResult{}, fmt.Errorf("claude run: %w", err)
	}

	secret := r.apiKeySecret()
	if apiKeyEnv := strings.TrimSpace(r.Options.APIKeyEnv); apiKeyEnv != "" && secret == "" {
		return protocol.RunResult{}, fmt.Errorf("claude run: runners.claude.api_key_env %q is unset or empty", apiKeyEnv)
	}
	envOverrides, err := prepareClaudeSandboxEnv(&req, sandboxMode)
	if err != nil {
		return protocol.RunResult{}, wrapClaudeError(err, secret)
	}
	proxyURL, settingsHasBaseURL, settingsSource, cleanupProxy := r.startThinkingProxy(ctx, &req)
	defer cleanupProxy()
	if proxyURL != "" {
		envOverrides["ANTHROPIC_BASE_URL"] = proxyURL
	}
	settingsPath, cleanupSettings, err := r.prepareSettings(&req, sandboxMode, proxyURL, settingsHasBaseURL, settingsSource)
	if err != nil {
		return protocol.RunResult{}, wrapClaudeError(err, secret)
	}
	defer cleanupSettings()
	if acquireErr := r.acquire(ctx); acquireErr != nil {
		return protocol.RunResult{}, wrapClaudeError(acquireErr, secret)
	}
	defer r.release()

	args := buildClaudeArgs(&req, resumeToken, sandboxMode, settingsPath, r.Options.Bare)
	schema := strings.TrimSpace(req.JSONSchema)
	promptText := buildAgyPrompt(req.Prompt, schema)
	if hermetic := r.Options.Hermetic; hermetic != nil && hermetic.Wrapper != nil {
		binary, args = hermetic.Wrapper(binary, args)
	}
	out, err := execCommand(ctx, &execSpec{
		Binary:  binary,
		Args:    args,
		Dir:     req.WorkDir,
		Stdin:   promptText,
		Env:     r.buildChildEnv(secret, envOverrides),
		Timeout: req.Timeout,
	})
	parsed := parseClaudeOutput(out.Stdout, schema != "")
	if req.Ephemeral && resumeToken == "" {
		parsed.result.ResumeToken = ""
	}
	if parsed.hasUsage {
		applyClaudeTokenCost(&parsed.result.Tokens, claudeCostModel(req.Model, parsed.model), parsed.modelUsage)
	}
	parsed.result.Duration = out.Duration
	if runErr := classifyClaudeRunError(out, &parsed, err, binary, sandboxMode); runErr != nil {
		return parsed.result, wrapClaudeError(runErr, secret)
	}
	return parsed.result, nil
}

func validateClaudeResumeToken(raw string) (string, error) {
	token := strings.TrimSpace(raw)
	if token != "" && !claudeSessionIDPattern.MatchString(token) {
		return "", fmt.Errorf("claude run: invalid resume token %q", token)
	}
	return token, nil
}

func (r *ClaudeRunner) resolveBinary() (string, error) {
	if binary := strings.TrimSpace(r.Binary); binary != "" {
		return binary, nil
	}
	return ResolveBinary(RunnerNameClaude)
}

func (r *ClaudeRunner) apiKeySecret() string {
	apiKeyEnv := strings.TrimSpace(r.Options.APIKeyEnv)
	if apiKeyEnv == "" {
		return ""
	}
	return os.Getenv(apiKeyEnv)
}

func (r *ClaudeRunner) acquire(ctx context.Context) error {
	if r.sem == nil {
		return nil
	}
	select {
	case r.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *ClaudeRunner) release() {
	if r.sem != nil {
		<-r.sem
	}
}

func classifyClaudeRunError(out execOutput, parsed *parsedClaudeOutput, execErr error, binary string, sandboxMode protocol.SandboxMode) error {
	if parsed != nil && strings.EqualFold(strings.TrimSpace(parsed.subtype), "error_max_turns") {
		detail := SanitizeErrorDetail(parsed.errDetail)
		if detail == "" || strings.EqualFold(detail, "error_max_turns") {
			detail = "reached maximum number of turns"
		}
		return fmt.Errorf("%w: %s (%s)", ErrMaxTurns, binary, detail)
	}
	if sandboxMode == protocol.SandboxEphemeralWorktreeExec && (execErr != nil || parsed.isError) {
		if detail := claudeSandboxFailure(out, parsed); detail != "" {
			return fmt.Errorf("%w: %s", ErrSandboxUnavailable, detail)
		}
	}
	if execErr != nil {
		if errors.Is(execErr, ErrNonZeroExit) && strings.TrimSpace(string(out.Stderr)) == "" {
			if detail := extractClaudeStdoutError(out.Stdout, parsed); detail != "" {
				execErr = formatNonZeroExitError(binary, execErr, detail)
			}
		}
		return execErr
	}
	if !parsed.isError {
		return nil
	}
	detail := SanitizeErrorDetail(parsed.errDetail)
	if detail == "" {
		detail = "envelope reported is_error"
	}
	return fmt.Errorf("%w: %s (%s)", ErrNonZeroExit, binary, detail)
}

type redactedError struct {
	err    error
	secret string
}

func (e redactedError) Error() string {
	return strings.ReplaceAll(e.err.Error(), e.secret, "[REDACTED]")
}

func (e redactedError) Unwrap() error {
	return e.err
}

func wrapClaudeError(err error, secret string) error {
	if err == nil {
		return nil
	}
	wrapped := fmt.Errorf("claude run: %w", err)
	if secret == "" {
		return wrapped
	}
	return redactedError{err: wrapped, secret: secret}
}

func (r *ClaudeRunner) buildChildEnv(secret string, overrides map[string]string) []string {
	apiKeyEnv := strings.TrimSpace(r.Options.APIKeyEnv)
	if hermetic := r.Options.Hermetic; hermetic != nil {
		extra := maps.Clone(hermetic.EnvOverrides)
		if extra == nil {
			extra = map[string]string{}
		}
		if apiKeyEnv != "" && secret != "" {
			extra["ANTHROPIC_API_KEY"] = secret
		}
		maps.Copy(extra, overrides)
		return mergeEnv(hermetic.Env, extra)
	}
	if len(r.Options.Env) == 0 && apiKeyEnv == "" && len(overrides) == 0 {
		return nil
	}
	merged := make(map[string]string)
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			merged[key] = value
		}
	}
	maps.Copy(merged, r.Options.Env)
	if apiKeyEnv != "" || strings.TrimSpace(r.Options.Env["ANTHROPIC_BASE_URL"]) != "" {
		delete(merged, "ANTHROPIC_API_KEY")
	}
	maps.Copy(merged, overrides)
	if apiKeyEnv != "" {
		merged["ANTHROPIC_AUTH_TOKEN"] = secret
	}
	keys := make([]string, 0, len(merged))
	for key := range merged {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+merged[key])
	}
	return env
}

func (r *ClaudeRunner) prepareSettings(req *protocol.RunRequest, sandboxMode protocol.SandboxMode, proxyURL string, settingsHasBaseURL bool, settingsSource string) (settingsPath string, cleanup func(), err error) {
	noop := func() {}
	needProxySettings := proxyURL != "" && settingsHasBaseURL
	if sandboxMode != protocol.SandboxEphemeralWorktreeExec && !needProxySettings {
		if configured := strings.TrimSpace(r.Options.Settings); configured != "" {
			return expandUserPath(configured), noop, nil
		}
		return "", noop, nil
	}

	settings, err := loadClaudeSettingsBase(r.Options.Settings, settingsSource, needProxySettings)
	if err != nil {
		return "", noop, err
	}
	if needProxySettings {
		if mergeErr := mergeClaudeSettingsProxyEnv(settings, proxyURL); mergeErr != nil {
			return "", noop, mergeErr
		}
	}
	if sandboxMode == protocol.SandboxEphemeralWorktreeExec {
		sandboxBytes, marshalErr := buildClaudeSandboxSettings(req)
		if marshalErr != nil {
			return "", noop, marshalErr
		}
		settings["sandbox"] = sandboxBytes
	}

	body, err := json.Marshal(settings)
	if err != nil {
		return "", noop, fmt.Errorf("marshal claude settings: %w", err)
	}
	path, cleanupFile, err := writeTempFile("cr-claude-settings-*.json", string(body))
	if err != nil {
		return "", noop, err
	}
	return path, cleanupFile, nil
}

func loadClaudeSettingsBase(configured, fallback string, allowFallback bool) (map[string]json.RawMessage, error) {
	settings := map[string]json.RawMessage{}
	baseSettingsPath := strings.TrimSpace(configured)
	if baseSettingsPath != "" {
		baseSettingsPath = expandUserPath(baseSettingsPath)
	} else if allowFallback {
		baseSettingsPath = fallback
	}
	if baseSettingsPath == "" {
		return settings, nil
	}
	data, readErr := os.ReadFile(baseSettingsPath)
	if readErr != nil {
		return nil, fmt.Errorf("read claude settings %s: %w", baseSettingsPath, readErr)
	}
	if unmarshalErr := json.Unmarshal(data, &settings); unmarshalErr != nil {
		return nil, fmt.Errorf("parse claude settings %s: %w", baseSettingsPath, unmarshalErr)
	}
	if settings == nil {
		return map[string]json.RawMessage{}, nil
	}
	return settings, nil
}

func mergeClaudeSettingsProxyEnv(settings map[string]json.RawMessage, proxyURL string) error {
	envMap := map[string]string{}
	if rawEnv, ok := settings["env"]; ok && len(bytes.TrimSpace(rawEnv)) > 0 {
		if unmarshalErr := json.Unmarshal(rawEnv, &envMap); unmarshalErr != nil {
			return fmt.Errorf("parse claude settings env: %w", unmarshalErr)
		}
	}
	envMap["ANTHROPIC_BASE_URL"] = proxyURL
	envBytes, marshalErr := json.Marshal(envMap)
	if marshalErr != nil {
		return fmt.Errorf("marshal claude settings env: %w", marshalErr)
	}
	settings["env"] = envBytes
	return nil
}

func buildClaudeSandboxSettings(req *protocol.RunRequest) (json.RawMessage, error) {
	allowWrite := []string{canonicalizeClaudePath(req.WorkDir)}
	rawDirs := nonEmptyDirs(req.ReadOnlyDirs)
	denyWrite := make([]string, 0, len(rawDirs))
	for _, dir := range rawDirs {
		denyWrite = append(denyWrite, canonicalizeClaudePath(dir))
	}
	sandboxBytes, marshalErr := json.Marshal(map[string]any{
		valueEnabled:               true,
		"failIfUnavailable":        true,
		"autoAllowBashIfSandboxed": true,
		"allowUnsandboxedCommands": false,
		"filesystem": map[string]any{
			"allowWrite": allowWrite,
			"denyWrite":  denyWrite,
		},
		"network": map[string]any{
			"allowedDomains":    []string{},
			"allowLocalBinding": true,
		},
	})
	if marshalErr != nil {
		return nil, fmt.Errorf("marshal claude sandbox settings: %w", marshalErr)
	}
	return sandboxBytes, nil
}

func canonicalizeClaudePath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(trimmed); err == nil {
		return resolved
	}
	return filepath.Clean(trimmed)
}

func prepareClaudeSandboxEnv(req *protocol.RunRequest, sandboxMode protocol.SandboxMode) (map[string]string, error) {
	if sandboxMode != protocol.SandboxEphemeralWorktreeExec {
		return map[string]string{}, nil
	}
	root := canonicalizeClaudePath(req.WorkDir)
	if root == "" {
		return map[string]string{}, nil
	}
	base := filepath.Join(root, ".cr-sandbox")
	dirs := map[string]string{
		"TMPDIR":         filepath.Join(base, "tmp"),
		"GOCACHE":        filepath.Join(base, "gocache"),
		"XDG_CACHE_HOME": filepath.Join(base, "xdg-cache"),
	}
	for name, dir := range dirs {
		if err := statefs.MkdirAllPath(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create claude sandbox %s dir %s: %w", name, dir, err)
		}
	}
	return dirs, nil
}

func expandUserPath(path string) string {
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return path
	}
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return path
}

func claudeSandboxFailure(out execOutput, parsed *parsedClaudeOutput) string {
	combined := string(out.Stderr) + "\n" + string(out.Stdout)
	if parsed != nil && parsed.errDetail != "" {
		combined += "\n" + parsed.errDetail
	}
	if !isClaudeSandboxFailureText(combined) {
		return ""
	}
	switch {
	case parsed != nil && parsed.errDetail != "":
		return SanitizeErrorDetail(parsed.errDetail)
	case strings.TrimSpace(string(out.Stderr)) != "":
		return SanitizeErrorDetail(string(out.Stderr))
	default:
		return SanitizeErrorDetail(string(out.Stdout))
	}
}

func isClaudeSandboxFailureText(text string) bool {
	lower := strings.ToLower(text)
	if !strings.Contains(lower, "sandbox") {
		return false
	}
	for _, needle := range []string{
		"unavailable",
		"not available",
		"failed to start",
		"cannot start",
		"not supported",
		"initialization failed",
		"bwrap",
		"seatbelt",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func buildClaudeArgs(req *protocol.RunRequest, resumeToken string, sandboxMode protocol.SandboxMode, settingsPath string, bare bool) []string {
	args := []string{
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--no-chrome",
		"--permission-mode", "dontAsk",
		"--permission-prompts", "none",
	}
	if bare {
		args = append(args, "--bare")
	}
	if settingsPath != "" {
		args = append(args, "--settings", settingsPath)
	}
	model := strings.TrimSpace(req.Model)
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, claudeEffortArgs(req.Effort, model)...)
	if req.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(req.MaxTurns))
	}
	if req.DisableTools {
		args = append(args, "--tools", "", "--disallowed-tools", claudeReadOnlyDisallowed)
	} else {
		tools, allowed, disallowed := claudeSandboxToolArgs(sandboxMode)
		args = append(args,
			"--tools", tools,
			"--allowed-tools", allowed,
			"--disallowed-tools", disallowed,
		)
	}
	for _, dir := range nonEmptyDirs(req.ReadOnlyDirs) {
		args = append(args, "--add-dir", dir)
	}
	if resumeToken != "" {
		args = append(args, "--resume", resumeToken)
	} else if req.Ephemeral {
		args = append(args, "--no-session-persistence")
	}
	if schema := strings.TrimSpace(req.JSONSchema); schema != "" {
		args = append(args, "--json-schema", schema)
	}
	args = append(args, "--output-format", "json", "-p")
	return args
}

func claudeEffortArgs(effort protocol.ReasoningEffort, model string) []string {
	switch effort {
	case protocol.ReasoningEffortLow:
		return []string{flagEffort, "low"}
	case protocol.ReasoningEffortNone:
		if strings.Contains(strings.ToLower(model), "reasoner") {
			return nil
		}
		return []string{flagThinking, valueDisabled}
	case protocol.ReasoningEffortMedium:
		return []string{flagThinking, valueEnabled, flagEffort, "medium"}
	case protocol.ReasoningEffortHigh:
		return []string{flagThinking, valueEnabled, flagEffort, "high"}
	case "":
		return nil
	default:
		return nil
	}
}

func claudeSandboxToolArgs(sandboxMode protocol.SandboxMode) (tools, allowed, disallowed string) {
	if sandboxMode == protocol.SandboxEphemeralWorktreeExec {
		verifyTools := "Read,Grep,Glob,Bash"
		return verifyTools, verifyTools, "Write,Edit,MultiEdit,NotebookEdit,Agent,TodoWrite,WebFetch,WebSearch"
	}
	return claudeReadOnlyTools, claudeReadOnlyTools, claudeReadOnlyDisallowed
}

type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
}

type claudeModelUsage struct {
	InputTokens              int64
	CacheCreationInputTokens int64
	CacheReadInputTokens     int64
	OutputTokens             int64
}

type claudeEnvelope struct {
	Type             string                      `json:"type"`
	Subtype          string                      `json:"subtype"`
	IsError          bool                        `json:"is_error"`
	Result           string                      `json:"result"`
	SessionID        string                      `json:"session_id"`
	Model            string                      `json:"model"`
	NumTurns         int                         `json:"num_turns"`
	Error            json.RawMessage             `json:"error"`
	StructuredOutput json.RawMessage             `json:"structured_output"`
	Usage            *claudeUsage                `json:"usage"`
	ModelUsage       map[string]claudeModelUsage `json:"-"`
}

func (e *claudeEnvelope) isEnvelope() bool {
	return e.Type != "" ||
		e.Subtype != "" ||
		e.SessionID != "" ||
		e.Result != "" ||
		e.IsError ||
		e.Usage != nil ||
		hasNonNullJSON(e.Error) ||
		hasNonNullJSON(e.StructuredOutput)
}

type parsedClaudeOutput struct {
	result     protocol.RunResult
	isEnvelope bool
	isError    bool
	hasUsage   bool
	model      string
	modelUsage map[string]claudeModelUsage
	subtype    string
	errDetail  string
}

func parseClaudeOutput(stdout []byte, expectJSON bool) parsedClaudeOutput {
	trimmed := bytes.TrimSpace(stdout)
	out := parsedClaudeOutput{
		result: protocol.RunResult{
			Output: string(stdout),
		},
	}
	if len(trimmed) == 0 {
		return out
	}

	var env claudeEnvelope
	if err := json.Unmarshal(trimmed, &env); err == nil && env.isEnvelope() {
		out.isEnvelope = true
		var raw map[string]json.RawMessage
		if json.Unmarshal(trimmed, &raw) == nil {
			env.ModelUsage = parseClaudeModelUsage(raw["modelUsage"])
		}
		out.hasUsage = env.Usage != nil || len(env.ModelUsage) > 0
		out.model = env.Model
		out.modelUsage = env.ModelUsage
		out.subtype = env.Subtype
		populateFromClaudeEnvelope(&out.result, &env, expectJSON)
		if env.IsError {
			out.isError = true
			out.errDetail = extractClaudeEnvelopeError(&env)
		}
		return out
	}

	if expectJSON {
		out.result.JSON = cleanJSONPayload(trimmed)
	}
	return out
}

func parseClaudeModelUsage(raw json.RawMessage) map[string]claudeModelUsage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var byModel map[string]map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &byModel); err != nil {
		return nil
	}
	out := make(map[string]claudeModelUsage, len(byModel))
	for model, fields := range byModel {
		out[model] = claudeModelUsage{
			InputTokens:              claudeJSONInt64(fields["inputTokens"]),
			CacheCreationInputTokens: claudeJSONInt64(fields["cacheCreationInputTokens"]),
			CacheReadInputTokens:     claudeJSONInt64(fields["cacheReadInputTokens"]),
			OutputTokens:             claudeJSONInt64(fields["outputTokens"]),
		}
	}
	return out
}

func claudeJSONInt64(raw json.RawMessage) int64 {
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0
	}
	return v
}

func aggregateClaudeTokens(env *claudeEnvelope) protocol.TokenUsage {
	var sum claudeUsage
	for _, usage := range env.ModelUsage {
		sum.InputTokens += usage.InputTokens
		sum.CacheCreationInputTokens += usage.CacheCreationInputTokens
		sum.CacheReadInputTokens += usage.CacheReadInputTokens
		sum.OutputTokens += usage.OutputTokens
	}
	var top claudeUsage
	if env.Usage != nil {
		top = *env.Usage
	}
	uncached := max(sum.InputTokens, top.InputTokens)
	cacheWrite := max(sum.CacheCreationInputTokens, top.CacheCreationInputTokens)
	cached := max(sum.CacheReadInputTokens, top.CacheReadInputTokens)
	return protocol.TokenUsage{
		UncachedInputTokens: uncached,
		CacheWriteTokens:    cacheWrite,
		CachedInputTokens:   cached,
		OutputTokens:        max(sum.OutputTokens, top.OutputTokens),
		InputTokens:         uncached + cacheWrite + cached,
		NumTurns:            env.NumTurns,
	}
}

func claudeCostModel(requestModel, envelopeModel string) string {
	if model := strings.TrimSpace(requestModel); model != "" {
		return model
	}
	return strings.TrimSpace(envelopeModel)
}

func applyClaudeTokenCost(tokens *protocol.TokenUsage, fallbackModel string, modelUsage map[string]claudeModelUsage) {
	if len(modelUsage) == 0 {
		quote := pricing.Resolve(RunnerNameClaude, fallbackModel, "", nil)
		tokens.CostUSD = pricing.ComputeCost(quote.Rates, tokens.UncachedInputTokens, tokens.CacheWriteTokens, tokens.CachedInputTokens, tokens.OutputTokens)
		tokens.CostAccuracy = protocol.CostAccuracy(quote.Accuracy)
		return
	}
	var cost float64
	exact := true
	var sumUncached, sumCacheWrite, sumCached, sumOutput int64
	for model, usage := range modelUsage {
		quote := pricing.Resolve(RunnerNameClaude, model, "", nil)
		cost += pricing.ComputeCost(quote.Rates, usage.InputTokens, usage.CacheCreationInputTokens, usage.CacheReadInputTokens, usage.OutputTokens)
		if quote.Accuracy != pricing.AccuracyExact {
			exact = false
		}
		sumUncached += usage.InputTokens
		sumCacheWrite += usage.CacheCreationInputTokens
		sumCached += usage.CacheReadInputTokens
		sumOutput += usage.OutputTokens
	}
	extraUncached := max(int64(0), tokens.UncachedInputTokens-sumUncached)
	extraCacheWrite := max(int64(0), tokens.CacheWriteTokens-sumCacheWrite)
	extraCached := max(int64(0), tokens.CachedInputTokens-sumCached)
	extraOutput := max(int64(0), tokens.OutputTokens-sumOutput)
	if extraUncached > 0 || extraCacheWrite > 0 || extraCached > 0 || extraOutput > 0 {
		quote := pricing.Resolve(RunnerNameClaude, fallbackModel, "", nil)
		cost += pricing.ComputeCost(quote.Rates, extraUncached, extraCacheWrite, extraCached, extraOutput)
		if quote.Accuracy != pricing.AccuracyExact {
			exact = false
		}
	}
	tokens.CostUSD = cost
	if exact {
		tokens.CostAccuracy = protocol.CostAccuracyExact
	} else {
		tokens.CostAccuracy = protocol.CostAccuracyEstimated
	}
}

func populateFromClaudeEnvelope(res *protocol.RunResult, env *claudeEnvelope, expectJSON bool) {
	res.ResumeToken = strings.TrimSpace(env.SessionID)
	res.Tokens = aggregateClaudeTokens(env)

	structured := bytes.TrimSpace(env.StructuredOutput)
	textBody := env.Result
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

func extractClaudeEnvelopeError(env *claudeEnvelope) string {
	if msg := extractJSONErrorMessage(env.Error); msg != "" {
		return msg
	}
	if text := strings.TrimSpace(env.Result); text != "" {
		return text
	}
	if subtype := strings.TrimSpace(env.Subtype); subtype != "" && !strings.EqualFold(subtype, "success") {
		return subtype
	}
	return ""
}

func extractClaudeStdoutError(stdout []byte, parsed *parsedClaudeOutput) string {
	if parsed != nil && parsed.errDetail != "" {
		return SanitizeErrorDetail(parsed.errDetail)
	}
	trimmed := bytes.TrimSpace(stdout)
	if len(trimmed) == 0 {
		return ""
	}
	for line := range strings.SplitSeq(string(trimmed), "\n") {
		if candidate := strings.TrimSpace(line); candidate != "" {
			return SanitizeErrorDetail(candidate)
		}
	}
	return ""
}
