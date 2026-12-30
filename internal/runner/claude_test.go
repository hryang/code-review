package runner

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
)

func TestClaudeRunnerRegistration(t *testing.T) {
	if got := CanonicalName("  Claude "); got != RunnerNameClaude {
		t.Fatalf("CanonicalName = %q, want %q", got, RunnerNameClaude)
	}

	r, err := NewByName("CLAUDE")
	if err != nil {
		t.Fatalf("NewByName(CLAUDE): %v", err)
	}
	cr, ok := r.(*ClaudeRunner)
	if !ok {
		t.Fatalf("NewByName(CLAUDE) = %T, want *ClaudeRunner", r)
	}
	if cr.Options.MaxConcurrency != DefaultClaudeMaxConcurrency {
		t.Fatalf("default MaxConcurrency = %d, want %d", cr.Options.MaxConcurrency, DefaultClaudeMaxConcurrency)
	}

	binDir := t.TempDir()
	want := writeExecStub(t, binDir, DefaultClaudeBinary)
	t.Setenv("PATH", binDir)
	got, err := ResolveBinary("claude")
	if err != nil {
		t.Fatalf("ResolveBinary(claude): %v", err)
	}
	if got != want {
		t.Fatalf("ResolveBinary(claude) = %q, want %q", got, want)
	}
}

func TestClaudeRunnerReadOnlyContractStdinAndArgs(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	refDir1 := writeSentinelDir(t, "claude-ref-1")
	refDir2 := writeSentinelDir(t, "claude-ref-2")
	workDir := t.TempDir()

	basePrompt, _ := makeLargePrompt()
	prompt := "/review " + basePrompt
	schema := `{"type":"object","required":["new_findings"]}`
	wantStdin := buildAgyPrompt(prompt, schema)
	wantSum := sha256.Sum256([]byte(wantStdin))

	envelope := `{"type":"result","is_error":false,"result":"` + "```json\\n{\\\"new_findings\\\":[]}\\n```" + `","session_id":"cl-123","usage":{"input_tokens":210,"output_tokens":64}}`
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_STDOUT", envelope)

	r := NewClaudeRunner(fake)
	prevResume := "cl-prev" + "_01.a"
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:      workDir,
		SandboxMode:  protocol.SandboxRepoReadOnly,
		ReadOnlyDirs: []string{refDir1, refDir2},
		Prompt:       prompt,
		JSONSchema:   schema,
		ResumeToken:  prevResume,
		Model:        "deepseek-chat",
		Ephemeral:    true,
		Timeout:      10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ClaudeRunner.Run: %v", err)
	}

	capData := readCapture(t, capturePath)
	if capData.StdinLen != len(wantStdin) || capData.StdinSHA256 != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("stdin mismatch: got len=%d sha=%s, want len=%d sha=%s",
			capData.StdinLen, capData.StdinSHA256, len(wantStdin), hex.EncodeToString(wantSum[:]))
	}
	if strings.Contains(strings.Join(capData.Args, " "), "LINE-OF-DIFF-AND-PROMPT-PAYLOAD") {
		t.Fatalf("prompt leaked into claude argv: %v", capData.Args)
	}
	wantArgs := []string{
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--no-chrome",
		"--permission-mode", "dontAsk",
		"--permission-prompts", "none",
		"--model", "deepseek-chat",
		"--tools", claudeReadOnlyTools,
		"--allowed-tools", claudeReadOnlyTools,
		"--disallowed-tools", claudeReadOnlyDisallowed,
		"--add-dir", refDir1,
		"--add-dir", refDir2,
		"--resume", "cl-prev_01.a",
		"--json-schema", schema,
		"--output-format", "json",
		"-p",
	}
	if !slices.Equal(capData.Args, wantArgs) {
		t.Fatalf("args mismatch:\n got: %v\nwant: %v", capData.Args, wantArgs)
	}
	for _, forbidden := range []string{"-w", "-m"} {
		if slices.Contains(capData.Args, forbidden) {
			t.Fatalf("claude argv must not contain %q: %v", forbidden, capData.Args)
		}
	}
	if slices.Contains(capData.Args, "--no-session-persistence") {
		t.Fatalf("resumed run must not pass --no-session-persistence: %v", capData.Args)
	}
	gotCwd, _ := filepath.EvalSymlinks(capData.Cwd)
	wantCwd, _ := filepath.EvalSymlinks(workDir)
	if gotCwd != wantCwd {
		t.Errorf("child cwd = %q, want %q", gotCwd, wantCwd)
	}
	if !slices.Equal(capData.AddDirReads, []string{"claude-ref-1", "claude-ref-2"}) {
		t.Errorf("unexpected --add-dir reads: %v", capData.AddDirReads)
	}
	if res.ResumeToken != "cl-123" {
		t.Errorf("ResumeToken = %q, want cl-123", res.ResumeToken)
	}
	if res.Tokens.InputTokens != 210 || res.Tokens.OutputTokens != 64 {
		t.Errorf("Tokens = %+v, want {210 64}", res.Tokens)
	}
	if string(bytes.TrimSpace(res.JSON)) != `{"new_findings":[]}` {
		t.Errorf("JSON = %q, want stripped JSON object", string(res.JSON))
	}
}

func TestClaudeRunnerEphemeralOmitsPersistenceAndClearsResumeToken(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	workDir := t.TempDir()

	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_STDOUT", `{"type":"result","is_error":false,"result":"ok","session_id":"cl-eph-9","usage":{"input_tokens":15,"output_tokens":9}}`)

	r := NewClaudeRunner(fake)
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     workDir,
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "run checks",
		Ephemeral:   true,
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ClaudeRunner.Run: %v", err)
	}
	capData := readCapture(t, capturePath)
	if !slices.Contains(capData.Args, "--no-session-persistence") {
		t.Fatalf("expected --no-session-persistence, got %v", capData.Args)
	}
	if slices.Contains(capData.Args, "--json-schema") {
		t.Fatalf("unexpected --json-schema without schema: %v", capData.Args)
	}
	if res.ResumeToken != "" {
		t.Errorf("ResumeToken = %q, want empty for ephemeral run", res.ResumeToken)
	}
	if res.Output != "ok" {
		t.Errorf("Output = %q, want ok", res.Output)
	}
}

func TestClaudeRunnerRejectsInvalidResumeTokenBeforeExec(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "should-not-exist.json")
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)

	r := NewClaudeRunner(fake)
	if _, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "check",
		ResumeToken: "--dangerously-skip-permissions",
		Timeout:     10 * time.Second,
	}); err == nil {
		t.Fatal("expected error for invalid resume token")
	}
	if _, err := os.Stat(capturePath); !os.IsNotExist(err) {
		t.Fatalf("invalid resume token must fail before exec, stat err=%v", err)
	}
}

func TestClaudeRunnerVerificationSandboxSettingsAndToolLocks(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	refDir1 := writeSentinelDir(t, "claude-verify-ref-1")
	refDir2 := writeSentinelDir(t, "claude-verify-ref-2")
	workDir := t.TempDir()

	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_STDOUT", `{"type":"result","is_error":false,"result":"VERIFICATION_STATUS: pass","session_id":"cl-v1"}`)

	r := NewClaudeRunner(fake)
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:      workDir,
		SandboxMode:  protocol.SandboxEphemeralWorktreeExec,
		ReadOnlyDirs: []string{refDir1, refDir2},
		Prompt:       "run checks",
		Ephemeral:    true,
		Timeout:      10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ClaudeRunner.Run: %v", err)
	}
	capData := readCapture(t, capturePath)

	wantPairs := [][2]string{
		{"--permission-mode", "dontAsk"},
		{"--permission-prompts", "none"},
		{"--tools", "Read,Grep,Glob,Bash"},
		{"--allowed-tools", "Read,Grep,Glob,Bash"},
		{"--disallowed-tools", "Write,Edit,MultiEdit,NotebookEdit,Agent,TodoWrite,WebFetch,WebSearch"},
		{"--output-format", "json"},
	}
	for _, pair := range wantPairs {
		if !hasArgPair(capData.Args, pair[0], pair[1]) {
			t.Errorf("missing %s %s in args %v", pair[0], pair[1], capData.Args)
		}
	}
	for _, forbidden := range []string{"-w", "-m", "--bare"} {
		if slices.Contains(capData.Args, forbidden) {
			t.Errorf("verification argv must not contain %q: %v", forbidden, capData.Args)
		}
	}
	for _, dir := range []string{refDir1, refDir2} {
		if !hasArgPair(capData.Args, "--add-dir", dir) {
			t.Errorf("missing --add-dir %s in args %v", dir, capData.Args)
		}
	}
	if !slices.Contains(capData.Args, "--no-session-persistence") {
		t.Errorf("missing --no-session-persistence in args %v", capData.Args)
	}
	settingsIdx := slices.Index(capData.Args, "--settings")
	if settingsIdx < 0 || settingsIdx+1 >= len(capData.Args) {
		t.Fatalf("missing --settings in args %v", capData.Args)
	}
	settingsPath := capData.Args[settingsIdx+1]
	if settingsPath == "" || capData.SettingsPath != settingsPath {
		t.Errorf("settings path arg=%q captured=%q", settingsPath, capData.SettingsPath)
	}
	if capData.SettingsMode != 0o600 {
		t.Errorf("settings file mode = %#o, want 0600", capData.SettingsMode)
	}
	if _, statErr := os.Stat(settingsPath); !os.IsNotExist(statErr) {
		t.Errorf("temp --settings file %s must be removed after run, stat err=%v", settingsPath, statErr)
	}

	settings := decodeJSONMap(t, capData.SettingsBody)
	sb := requireMap(t, settings, "sandbox")
	if sb["enabled"] != true || sb["failIfUnavailable"] != true || sb["autoAllowBashIfSandboxed"] != true || sb["allowUnsandboxedCommands"] != false {
		t.Errorf("sandbox flags = %#v, want enabled/failIfUnavailable/autoAllowBashIfSandboxed true and allowUnsandboxedCommands false", sb)
	}
	fs := requireMap(t, sb, "filesystem")
	wantWorkDir, _ := filepath.EvalSymlinks(workDir)
	wantRef1, _ := filepath.EvalSymlinks(refDir1)
	wantRef2, _ := filepath.EvalSymlinks(refDir2)
	if !slices.Equal(toStringSlice(t, fs["allowWrite"]), []string{wantWorkDir}) {
		t.Errorf("allowWrite = %v, want [%s]", fs["allowWrite"], wantWorkDir)
	}
	if !slices.Equal(toStringSlice(t, fs["denyWrite"]), []string{wantRef1, wantRef2}) {
		t.Errorf("denyWrite = %v, want [%s %s]", fs["denyWrite"], wantRef1, wantRef2)
	}
	netCfg := requireMap(t, sb, "network")
	if len(toStringSlice(t, netCfg["allowedDomains"])) != 0 || netCfg["allowLocalBinding"] != true {
		t.Errorf("network = %#v, want empty allowedDomains and allowLocalBinding true", netCfg)
	}
	if res.ResumeToken != "" {
		t.Errorf("ResumeToken = %q, want empty for ephemeral verification run", res.ResumeToken)
	}
}

func TestClaudeRunnerVerificationSandboxFailureMapsErrSandboxUnavailable(t *testing.T) {
	tests := []struct {
		name   string
		stdout string
		stderr string
		exit   string
	}{
		{
			name:   "is_error envelope",
			stdout: `{"type":"result","is_error":true,"result":"sandbox unavailable: bwrap not found"}`,
		},
		{
			name:   "nonzero exit stderr",
			stderr: "sandbox unavailable: seatbelt initialization failed",
			exit:   "1",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeCLI(t)
			t.Setenv("GO_WANT_HELPER_PROCESS", "1")
			t.Setenv("CR_HELPER_STDOUT", tc.stdout)
			t.Setenv("CR_HELPER_STDERR", tc.stderr)
			t.Setenv("CR_HELPER_EXIT", tc.exit)

			r := NewClaudeRunner(fake)
			_, err := r.Run(t.Context(), protocol.RunRequest{
				WorkDir:     t.TempDir(),
				SandboxMode: protocol.SandboxEphemeralWorktreeExec,
				Prompt:      "run checks",
				Timeout:     10 * time.Second,
			})
			if !errors.Is(err, ErrSandboxUnavailable) {
				t.Fatalf("error = %v, want ErrSandboxUnavailable", err)
			}
		})
	}
}

func TestClaudeRunnerOptionsSettingsBareEnvAndAPIKeyIsolation(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	home := t.TempDir()
	settingsFile := filepath.Join(home, "claude-settings.json")
	if err := os.WriteFile(settingsFile, []byte(`{"model":"claude-sonnet-4-5"}`), 0o600); err != nil {
		t.Fatalf("write settings fixture: %v", err)
	}
	const secret = "sk-secret-claude-key-456"
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_TEST_API_KEY", secret)
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_ENV_KEYS", "ANTHROPIC_AUTH_TOKEN,ANTHROPIC_BASE_URL,CUSTOM_FLAG,PATH")
	t.Setenv("CR_HELPER_STDOUT", `{"type":"result","is_error":false,"result":"ok","session_id":"cl-opt"}`)

	r := NewClaudeRunnerWithOptions(fake, ClaudeOptions{
		Settings:       "~/claude-settings.json",
		APIKeyEnv:      "CLAUDE_TEST_API_KEY",
		Env:            map[string]string{"ANTHROPIC_BASE_URL": "https://api.deepseek.com/anthropic", "CUSTOM_FLAG": "yes"},
		Bare:           true,
		MaxConcurrency: DefaultClaudeMaxConcurrency,
	})
	_, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "check",
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ClaudeRunner.Run: %v", err)
	}

	capData := readCapture(t, capturePath)
	if !slices.Contains(capData.Args, "--bare") {
		t.Errorf("missing --bare in args %v", capData.Args)
	}
	if !hasArgPair(capData.Args, "--settings", settingsFile) {
		t.Errorf("settings path not expanded/passed: args=%v want %s", capData.Args, settingsFile)
	}
	if strings.Contains(strings.Join(capData.Args, " "), secret) {
		t.Fatalf("API key leaked into argv: %v", capData.Args)
	}
	if capData.Env["ANTHROPIC_AUTH_TOKEN"] != secret {
		t.Errorf("ANTHROPIC_AUTH_TOKEN = %q, want injected host env value", capData.Env["ANTHROPIC_AUTH_TOKEN"])
	}
	if capData.Env["ANTHROPIC_BASE_URL"] != "https://api.deepseek.com/anthropic" || capData.Env["CUSTOM_FLAG"] != "yes" {
		t.Errorf("env overrides not applied: %+v", capData.Env)
	}
	if capData.Env["PATH"] == "" {
		t.Errorf("parent environment PATH not inherited: %+v", capData.Env)
	}
}

func TestClaudeRunnerRedactsAPIKeyFromError(t *testing.T) {
	fake := newFakeCLI(t)
	const secret = "sk-secret-claude-key-789"
	t.Setenv("CLAUDE_TEST_API_KEY", secret)
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_STDERR", "authentication failed for "+secret)
	t.Setenv("CR_HELPER_EXIT", "1")

	r := NewClaudeRunnerWithOptions(fake, ClaudeOptions{
		APIKeyEnv:      "CLAUDE_TEST_API_KEY",
		MaxConcurrency: DefaultClaudeMaxConcurrency,
	})
	_, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "check",
		Timeout:     10 * time.Second,
	})
	if err == nil {
		t.Fatal("expected error for non-zero helper exit")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("API key leaked into error: %v", err)
	}
	if !errors.Is(err, ErrNonZeroExit) {
		t.Errorf("error = %v, want errors.Is ErrNonZeroExit preserved after redaction", err)
	}
}

func TestClaudeRunnerVerificationMergesConfiguredSettings(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	home := t.TempDir()
	configured := filepath.Join(home, "settings.json")
	body := `{"model":"claude-sonnet-4-5","permissions":{"allow":["Read"]}}`
	if err := os.WriteFile(configured, []byte(body), 0o600); err != nil {
		t.Fatalf("write configured settings: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_STDOUT", `{"type":"result","is_error":false,"result":"VERIFICATION_STATUS: pass"}`)

	r := NewClaudeRunnerWithOptions(fake, ClaudeOptions{
		Settings:       "~/settings.json",
		MaxConcurrency: DefaultClaudeMaxConcurrency,
	})
	workDir := t.TempDir()
	if _, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     workDir,
		SandboxMode: protocol.SandboxEphemeralWorktreeExec,
		Prompt:      "run checks",
		Ephemeral:   true,
		Timeout:     10 * time.Second,
	}); err != nil {
		t.Fatalf("ClaudeRunner.Run: %v", err)
	}

	capData := readCapture(t, capturePath)
	idx := slices.Index(capData.Args, "--settings")
	if idx < 0 || idx+1 >= len(capData.Args) {
		t.Fatalf("missing --settings in args %v", capData.Args)
	}
	tempPath := capData.Args[idx+1]
	if tempPath == configured {
		t.Fatalf("verification mode must write merged temp --settings, not pass configured file directly")
	}
	if _, statErr := os.Stat(tempPath); !os.IsNotExist(statErr) {
		t.Errorf("temp merged settings file %s must be removed after run, stat err=%v", tempPath, statErr)
	}
	if capData.SettingsMode != 0o600 {
		t.Errorf("merged settings mode = %#o, want 0600", capData.SettingsMode)
	}
	merged := decodeJSONMap(t, capData.SettingsBody)
	perms := requireMap(t, merged, "permissions")
	if merged["model"] != "claude-sonnet-4-5" || !slices.Equal(toStringSlice(t, perms["allow"]), []string{"Read"}) {
		t.Errorf("configured settings were not preserved: %s", capData.SettingsBody)
	}
	sandbox := requireMap(t, merged, "sandbox")
	if sandbox["failIfUnavailable"] != true {
		t.Errorf("sandbox was not injected into merged settings: %s", capData.SettingsBody)
	}
}

func decodeJSONMap(t *testing.T, body string) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("unmarshal settings body %q: %v", body, err)
	}
	return decoded
}

func requireMap(t *testing.T, parent map[string]any, key string) map[string]any {
	t.Helper()
	child, ok := parent[key].(map[string]any)
	if !ok {
		t.Fatalf("expected object at key %q in %#v", key, parent)
	}
	return child
}

func toStringSlice(t *testing.T, value any) []string {
	t.Helper()
	items, ok := value.([]any)
	if !ok {
		t.Fatalf("expected array, got %T (%#v)", value, value)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		str, ok := item.(string)
		if !ok {
			t.Fatalf("expected string array item, got %T (%#v)", item, item)
		}
		out = append(out, str)
	}
	return out
}

func TestClaudeRunnerEnforcesMaxConcurrency(t *testing.T) {
	fake := newFakeCLI(t)
	dir := t.TempDir()
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_MODE", "claude_concurrency")
	t.Setenv("CR_HELPER_CONCURRENCY_DIR", dir)

	r := NewClaudeRunnerWithOptions(fake, ClaudeOptions{MaxConcurrency: 2})
	workDir := t.TempDir()
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for i := range 5 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := r.Run(t.Context(), protocol.RunRequest{
				WorkDir:     workDir,
				SandboxMode: protocol.SandboxRepoReadOnly,
				Prompt:      fmt.Sprintf("concurrency-%d", idx),
				Ephemeral:   true,
				Timeout:     10 * time.Second,
			})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("ClaudeRunner.Run: %v", err)
		}
	}

	maxData, err := os.ReadFile(filepath.Join(dir, "max"))
	if err != nil {
		t.Fatalf("read max concurrency: %v", err)
	}
	peak, err := strconv.Atoi(strings.TrimSpace(string(maxData)))
	if err != nil {
		t.Fatalf("parse max concurrency %q: %v", string(maxData), err)
	}
	if peak > 2 {
		t.Fatalf("peak concurrency = %d, want <= 2", peak)
	}
	if peak < 2 {
		t.Fatalf("peak concurrency = %d, want 2 concurrent workers to prove the cap is exercised", peak)
	}
}

func TestClaudeRunnerIsErrorAndStdoutErrorExtraction(t *testing.T) {
	t.Run("is_error with exit 0 returns error", func(t *testing.T) {
		fake := newFakeCLI(t)
		t.Setenv("GO_WANT_HELPER_PROCESS", "1")
		t.Setenv("CR_HELPER_STDOUT", `{"type":"result","is_error":true,"result":"model rejected the request"}`)
		t.Setenv("CR_HELPER_EXIT", "0")

		r := NewClaudeRunner(fake)
		_, err := r.Run(t.Context(), protocol.RunRequest{
			WorkDir:     t.TempDir(),
			SandboxMode: protocol.SandboxRepoReadOnly,
			Prompt:      "check",
			Timeout:     10 * time.Second,
		})
		if err == nil {
			t.Fatal("expected error when envelope reports is_error=true")
		}
		if !strings.Contains(err.Error(), "model rejected the request") {
			t.Fatalf("error = %v, want envelope error detail", err)
		}
		if !errors.Is(err, ErrNonZeroExit) {
			t.Errorf("error = %v, want errors.Is ErrNonZeroExit", err)
		}
	})

	t.Run("nonzero exit empty stderr extracts single-line stdout root cause", func(t *testing.T) {
		fake := newFakeCLI(t)
		t.Setenv("GO_WANT_HELPER_PROCESS", "1")
		t.Setenv("CR_HELPER_STDOUT", "root cause: invalid model name\nsecond line that must not leak")
		t.Setenv("CR_HELPER_STDERR", "")
		t.Setenv("CR_HELPER_EXIT", "1")

		r := NewClaudeRunner(fake)
		_, err := r.Run(t.Context(), protocol.RunRequest{
			WorkDir:     t.TempDir(),
			SandboxMode: protocol.SandboxRepoReadOnly,
			Prompt:      "check",
			Timeout:     10 * time.Second,
		})
		if err == nil {
			t.Fatal("expected error for non-zero exit")
		}
		if !strings.Contains(err.Error(), "root cause: invalid model name") {
			t.Fatalf("error = %v, want single-line stdout root cause", err)
		}
		if strings.Contains(err.Error(), "second line") {
			t.Fatalf("error = %v, want only first stdout line", err)
		}
		if !errors.Is(err, ErrNonZeroExit) {
			t.Errorf("error = %v, want errors.Is ErrNonZeroExit", err)
		}
	})
}

func TestClaudeRunnerEffortTranslation(t *testing.T) {
	tests := []struct {
		name        string
		effort      protocol.ReasoningEffort
		model       string
		wantThink   string
		wantEffort  string
		noThinkFlag bool
	}{
		{name: "none", effort: protocol.ReasoningEffortNone, model: "deepseek-chat", wantThink: "disabled"},
		{name: "none reasoner skips thinking flags", effort: protocol.ReasoningEffortNone, model: "deepseek-reasoner", noThinkFlag: true},
		{name: "medium", effort: protocol.ReasoningEffortMedium, model: "deepseek-chat", wantThink: "enabled", wantEffort: "medium"},
		{name: "high", effort: protocol.ReasoningEffortHigh, model: "deepseek-chat", wantThink: "enabled", wantEffort: "high"},
		{name: "empty effort emits no flags", effort: "", model: "deepseek-chat", noThinkFlag: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			fake := newFakeCLI(t)
			capturePath := filepath.Join(t.TempDir(), "capture.json")
			t.Setenv("GO_WANT_HELPER_PROCESS", "1")
			t.Setenv("CR_HELPER_CAPTURE", capturePath)
			t.Setenv("CR_HELPER_STDOUT", `{"type":"result","is_error":false,"result":"ok"}`)

			r := NewClaudeRunner(fake)
			if _, err := r.Run(t.Context(), protocol.RunRequest{
				WorkDir:     t.TempDir(),
				SandboxMode: protocol.SandboxRepoReadOnly,
				Prompt:      "check",
				Model:       tc.model,
				Effort:      tc.effort,
				Timeout:     10 * time.Second,
			}); err != nil {
				t.Fatalf("ClaudeRunner.Run: %v", err)
			}
			args := readCapture(t, capturePath).Args
			if tc.noThinkFlag {
				if slices.Contains(args, "--thinking") || slices.Contains(args, "--effort") {
					t.Fatalf("args must omit thinking/effort flags: %v", args)
				}
				return
			}
			if !hasArgPair(args, "--thinking", tc.wantThink) {
				t.Errorf("missing --thinking %s in args %v", tc.wantThink, args)
			}
			if tc.wantEffort == "" {
				if slices.Contains(args, "--effort") {
					t.Errorf("unexpected --effort in args %v", args)
				}
				return
			}
			if !hasArgPair(args, "--effort", tc.wantEffort) {
				t.Errorf("missing --effort %s in args %v", tc.wantEffort, args)
			}
		})
	}
}

func TestClaudeRunnerAggregatesModelUsageAcrossTurnsAndCost(t *testing.T) {
	fake := newFakeCLI(t)
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_STDOUT", `{
		"type":"result","is_error":false,"result":"ok","session_id":"cl-usage","num_turns":4,
		"usage":{"input_tokens":4000,"cache_creation_input_tokens":500,"cache_read_input_tokens":1000,"output_tokens":200},
		"modelUsage":{
			"deepseek-chat":{"inputTokens":20000,"cacheCreationInputTokens":1500,"cacheReadInputTokens":40000,"outputTokens":1000},
			"deepseek-chat-secondary":{"inputTokens":6000,"cacheCreationInputTokens":500,"cacheReadInputTokens":8000,"outputTokens":200}
		}
	}`)

	r := NewClaudeRunner(fake)
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "check",
		Model:       "deepseek-chat",
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ClaudeRunner.Run: %v", err)
	}
	tk := res.Tokens
	if tk.UncachedInputTokens != 26000 || tk.CacheWriteTokens != 2000 || tk.CachedInputTokens != 48000 || tk.OutputTokens != 1200 {
		t.Fatalf("buckets = uncached:%d cacheWrite:%d cached:%d output:%d, want 26000/2000/48000/1200",
			tk.UncachedInputTokens, tk.CacheWriteTokens, tk.CachedInputTokens, tk.OutputTokens)
	}
	if tk.InputTokens != 76000 {
		t.Fatalf("InputTokens = %d, want 76000 (uncached + cache_write + cached)", tk.InputTokens)
	}
	if tk.NumTurns != 4 {
		t.Fatalf("NumTurns = %d, want 4", tk.NumTurns)
	}
	if tk.CostAccuracy != protocol.CostAccuracyExact {
		t.Fatalf("CostAccuracy = %q, want exact", tk.CostAccuracy)
	}
	if want := 0.010128; tk.CostUSD < want-1e-9 || tk.CostUSD > want+1e-9 {
		t.Fatalf("CostUSD = %v, want %v", tk.CostUSD, want)
	}
}

func TestClaudeRunnerTokenBucketsTakePerComponentMaxWithTopLevelUsage(t *testing.T) {
	fake := newFakeCLI(t)
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_STDOUT", `{
		"type":"result","is_error":false,"result":"ok","session_id":"cl-usage-max","num_turns":2,
		"usage":{"input_tokens":30000,"cache_creation_input_tokens":100,"cache_read_input_tokens":60000,"output_tokens":900},
		"modelUsage":{"deepseek-chat":{"inputTokens":10000,"cacheCreationInputTokens":300,"cacheReadInputTokens":40000,"outputTokens":500}}
	}`)

	r := NewClaudeRunner(fake)
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "check",
		Model:       "deepseek-chat",
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ClaudeRunner.Run: %v", err)
	}
	tk := res.Tokens
	if tk.UncachedInputTokens != 30000 || tk.CacheWriteTokens != 300 || tk.CachedInputTokens != 60000 || tk.OutputTokens != 900 {
		t.Fatalf("buckets = uncached:%d cacheWrite:%d cached:%d output:%d, want 30000/300/60000/900",
			tk.UncachedInputTokens, tk.CacheWriteTokens, tk.CachedInputTokens, tk.OutputTokens)
	}
}

func TestNewFactoryCachesInstancesAndAppliesClaudeOptions(t *testing.T) {
	factory := NewFactory(ClaudeOptions{Bare: true, MaxConcurrency: 2})

	r1, err := factory("claude")
	if err != nil {
		t.Fatalf("factory(claude): %v", err)
	}
	r2, err := factory("  CLAUDE ")
	if err != nil {
		t.Fatalf("factory(CLAUDE): %v", err)
	}
	cr, ok := r1.(*ClaudeRunner)
	if !ok {
		t.Fatalf("factory(claude) = %T, want *ClaudeRunner", r1)
	}
	if r1 != r2 {
		t.Fatalf("factory returned distinct ClaudeRunner instances; concurrency semaphore would not be shared")
	}
	if !cr.Options.Bare || cr.Options.MaxConcurrency != 2 {
		t.Fatalf("ClaudeOptions = %+v, want Bare=true MaxConcurrency=2", cr.Options)
	}

	a1, err := factory("agy")
	if err != nil {
		t.Fatalf("factory(agy): %v", err)
	}
	a2, err := factory("AGY")
	if err != nil {
		t.Fatalf("factory(AGY): %v", err)
	}
	if a1 != a2 {
		t.Fatalf("factory returned distinct agy runner instances")
	}
	if _, err := factory("unknown"); err == nil {
		t.Fatal("expected error for unknown runner")
	}
}

func hasArgPair(args []string, flag, value string) bool {
	for i := range len(args) - 1 {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestClaudeRunnerUnsetAPIKeyEnvFailsFast(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "should-not-exist.json")
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	unsetKeyEnv := "CLAUDE_TEST_" + "UNSET_KEY"
	t.Setenv(unsetKeyEnv, "")

	r := NewClaudeRunnerWithOptions(fake, ClaudeOptions{APIKeyEnv: unsetKeyEnv, MaxConcurrency: 1})
	_, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "check",
		Timeout:     10 * time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), unsetKeyEnv) {
		t.Fatalf("expected api_key_env unset error naming env var, got %v", err)
	}
	if _, statErr := os.Stat(capturePath); !os.IsNotExist(statErr) {
		t.Fatalf("unset api_key_env must fail before exec, stat err=%v", statErr)
	}
}

func TestClaudeRunnerScrubsInheritedAnthropicAPIKeyForCustomEndpoint(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	const secret = "sk-test-" + "custom-endpoint-key"
	parentAnthropicKey := "parent-" + "anthropic-key"
	t.Setenv("ANTHROPIC_API_KEY", parentAnthropicKey)
	t.Setenv("CLAUDE_TEST_API_KEY", secret)
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_ENV_KEYS", "ANTHROPIC_API_KEY,ANTHROPIC_AUTH_TOKEN,ANTHROPIC_BASE_URL")
	t.Setenv("CR_HELPER_STDOUT", `{"type":"result","is_error":false,"result":"ok"}`)

	r := NewClaudeRunnerWithOptions(fake, ClaudeOptions{
		APIKeyEnv:      "CLAUDE_TEST_API_KEY",
		Env:            map[string]string{"ANTHROPIC_BASE_URL": "https://custom.example/anthropic"},
		MaxConcurrency: 1,
	})
	if _, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "check",
		Timeout:     10 * time.Second,
	}); err != nil {
		t.Fatalf("ClaudeRunner.Run: %v", err)
	}
	env := readCapture(t, capturePath).Env
	if env["ANTHROPIC_API_KEY"] != "" {
		t.Errorf("inherited ANTHROPIC_API_KEY leaked to custom endpoint: %q", env["ANTHROPIC_API_KEY"])
	}
	if env["ANTHROPIC_AUTH_TOKEN"] != secret {
		t.Errorf("ANTHROPIC_AUTH_TOKEN = %q, want configured api_key_env value", env["ANTHROPIC_AUTH_TOKEN"])
	}
	if env["ANTHROPIC_BASE_URL"] != "https://custom.example/anthropic" {
		t.Errorf("ANTHROPIC_BASE_URL = %q, want custom endpoint", env["ANTHROPIC_BASE_URL"])
	}
}

func TestClaudeRunnerVerificationSandboxRedirectsCacheAndTmpEnv(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	workDir := t.TempDir()
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_ENV_KEYS", "TMPDIR,GOCACHE,XDG_CACHE_HOME")
	t.Setenv("CR_HELPER_STDOUT", `{"type":"result","is_error":false,"result":"VERIFICATION_STATUS: pass"}`)

	r := NewClaudeRunner(fake)
	if _, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     workDir,
		SandboxMode: protocol.SandboxEphemeralWorktreeExec,
		Prompt:      "run checks",
		Ephemeral:   true,
		Timeout:     10 * time.Second,
	}); err != nil {
		t.Fatalf("ClaudeRunner.Run: %v", err)
	}
	wantRoot, _ := filepath.EvalSymlinks(workDir)
	env := readCapture(t, capturePath).Env
	for _, key := range []string{"TMPDIR", "GOCACHE", "XDG_CACHE_HOME"} {
		got, ok := env[key]
		if !ok || !strings.HasPrefix(got, wantRoot) {
			t.Errorf("%s = %q, want path under workDir %q", key, got, wantRoot)
		}
	}
}

func TestClaudeRunnerPricesMultiModelUsagePerModel(t *testing.T) {
	fake := newFakeCLI(t)
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_STDOUT", `{
		"type":"result","is_error":false,"result":"ok","num_turns":2,
		"modelUsage":{
			"claude-opus-4-1":{"inputTokens":1000,"cacheCreationInputTokens":0,"cacheReadInputTokens":0,"outputTokens":500},
			"claude-haiku-4-5":{"inputTokens":1000,"cacheCreationInputTokens":0,"cacheReadInputTokens":0,"outputTokens":500}
		}
	}`)
	r := NewClaudeRunner(fake)
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "check",
		Model:       "claude-sonnet-4-5",
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ClaudeRunner.Run: %v", err)
	}
	want := 0.056
	if res.Tokens.CostAccuracy != protocol.CostAccuracyExact || res.Tokens.CostUSD < want-1e-9 || res.Tokens.CostUSD > want+1e-9 {
		t.Fatalf("cost = %v (%q), want %v exact", res.Tokens.CostUSD, res.Tokens.CostAccuracy, want)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type flushCountingRecorder struct {
	*httptest.ResponseRecorder

	flushes int
}

func (r *flushCountingRecorder) Flush() {
	r.flushes++
	r.ResponseRecorder.Flush()
}

func TestClaudeThinkingDisableProxyHandler(t *testing.T) {
	target, err := url.Parse("https://api.deepseek.com/anthropic")
	if err != nil {
		t.Fatalf("parse target: %v", err)
	}

	t.Run("rewrites path host injects thinking disabled strips output_config and flushes SSE", func(t *testing.T) {
		var gotURL, gotHost string
		var gotBody map[string]any
		var gotContentLen int64
		handler := newThinkingProxyHandler(target, protocol.ReasoningEffortNone, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			gotURL = r.URL.String()
			gotHost = r.Host
			gotContentLen = r.ContentLength
			raw, readErr := io.ReadAll(r.Body)
			if readErr != nil {
				return nil, readErr
			}
			if unmarshalErr := json.Unmarshal(raw, &gotBody); unmarshalErr != nil {
				return nil, unmarshalErr
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: {\"type\":\"ping\"}\n\n")),
			}, nil
		}))

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages?beta=true", strings.NewReader(`{"model":"deepseek-v4.1-flash-1214","output_config":{"effort":"medium"},"messages":[]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := &flushCountingRecorder{ResponseRecorder: httptest.NewRecorder()}
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if gotURL != "https://api.deepseek.com/anthropic/v1/messages?beta=true" {
			t.Errorf("upstream URL = %q, want joined /anthropic/v1/messages?beta=true", gotURL)
		}
		if gotHost != "api.deepseek.com" {
			t.Errorf("upstream Host = %q, want api.deepseek.com", gotHost)
		}
		thinking, ok := gotBody["thinking"].(map[string]any)
		if !ok || thinking["type"] != valueDisabled {
			t.Errorf("thinking = %#v, want {type: disabled}", gotBody["thinking"])
		}
		if _, exists := gotBody["output_config"]; exists {
			t.Errorf("output_config must be stripped when thinking=disabled, got %#v", gotBody)
		}
		if gotContentLen <= 0 {
			t.Errorf("ContentLength = %d, want > 0", gotContentLen)
		}
		if rec.flushes == 0 {
			t.Errorf("expected SSE response flush, got 0 flushes")
		}
	})

	t.Run("EffortNone strips output_config.effort while preserving other fields", func(t *testing.T) {
		var gotBody map[string]any
		handler := newThinkingProxyHandler(target, protocol.ReasoningEffortNone, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, readErr := io.ReadAll(r.Body)
			if readErr != nil {
				return nil, readErr
			}
			if unmarshalErr := json.Unmarshal(raw, &gotBody); unmarshalErr != nil {
				return nil, unmarshalErr
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"id":"ok"}`)),
			}, nil
		}))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"deepseek-v4.1-flash-1214","output_config":{"effort":"high","format":{"type":"json_schema"}},"messages":[]}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		outCfg, ok := gotBody["output_config"].(map[string]any)
		if !ok {
			t.Fatalf("output_config = %#v, want preserved object without effort", gotBody["output_config"])
		}
		if _, exists := outCfg["effort"]; exists {
			t.Errorf("output_config.effort must be stripped, got %#v", outCfg)
		}
		if _, exists := outCfg["format"]; !exists {
			t.Errorf("output_config.format must be preserved, got %#v", outCfg)
		}
	})

	t.Run("EffortMedium injects thinking enabled and merges effort while preserving output_config.format", func(t *testing.T) {
		var gotBody map[string]any
		handler := newThinkingProxyHandler(target, protocol.ReasoningEffortMedium, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, readErr := io.ReadAll(r.Body)
			if readErr != nil {
				return nil, readErr
			}
			if unmarshalErr := json.Unmarshal(raw, &gotBody); unmarshalErr != nil {
				return nil, unmarshalErr
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"id":"ok"}`)),
			}, nil
		}))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"deepseek-v4.1-flash-1214","output_config":{"format":{"type":"json_schema"}},"messages":[]}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		thinking, ok := gotBody["thinking"].(map[string]any)
		if !ok || thinking["type"] != valueEnabled {
			t.Errorf("thinking = %#v, want {type: enabled}", gotBody["thinking"])
		}
		outCfg, ok := gotBody["output_config"].(map[string]any)
		if !ok || outCfg["effort"] != string(protocol.ReasoningEffortMedium) {
			t.Errorf("output_config = %#v, want effort=medium", gotBody["output_config"])
		}
		if _, exists := outCfg["format"]; !exists {
			t.Errorf("output_config.format must be preserved, got %#v", outCfg)
		}
	})

	t.Run("avoids duplicate base path prefix", func(t *testing.T) {
		var gotPath string
		handler := newThinkingProxyHandler(target, protocol.ReasoningEffortNone, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			gotPath = r.URL.Path
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"id":"ok"}`)),
			}, nil
		}))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"deepseek-v4.1-flash-1214"}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if gotPath != "/anthropic/v1/messages" {
			t.Fatalf("path = %q, want /anthropic/v1/messages", gotPath)
		}
	})

	t.Run("retries once with unmodified body on HTTP 400 thinking error", func(t *testing.T) {
		origBody := `{"model":"deepseek-reasoner","messages":[{"role":"user","content":"hi"}]}`
		var bodies []string
		handler := newThinkingProxyHandler(target, protocol.ReasoningEffortNone, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(raw))
			if len(bodies) == 1 {
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"thinking disabled is not supported"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"fallback-ok"}`)),
			}, nil
		}))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(origBody))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != `{"id":"fallback-ok"}` {
			t.Fatalf("fallback response = %d %q, want 200 fallback-ok", rec.Code, rec.Body.String())
		}
		if len(bodies) != 2 {
			t.Fatalf("round trips = %d, want 2", len(bodies))
		}
		if !strings.Contains(bodies[0], `"disabled"`) {
			t.Errorf("first attempt missing thinking=disabled: %s", bodies[0])
		}
		if bodies[1] != origBody {
			t.Errorf("retry body = %q, want unmodified %q", bodies[1], origBody)
		}
	})
	t.Run("retries once with unmodified body on HTTP 400 output_config or effort error", func(t *testing.T) {
		for _, errMsg := range []string{
			`{"error":{"message":"output_config is not supported"}}`,
			`{"error":{"message":"unknown parameter effort"}}`,
		} {
			origBody := `{"model":"compat-model","messages":[{"role":"user","content":"hi"}]}`
			var bodies []string
			handler := newThinkingProxyHandler(target, protocol.ReasoningEffortMedium, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(raw))
				if len(bodies) == 1 {
					return &http.Response{
						StatusCode: http.StatusBadRequest,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(errMsg)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"fallback-ok"}`)),
				}, nil
			}))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(origBody))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || rec.Body.String() != `{"id":"fallback-ok"}` {
				t.Fatalf("fallback response for %s = %d %q, want 200 fallback-ok", errMsg, rec.Code, rec.Body.String())
			}
			if len(bodies) != 2 || !strings.Contains(bodies[0], `"medium"`) || bodies[1] != origBody {
				t.Fatalf("unexpected bodies for %s: %#v", errMsg, bodies)
			}
		}
	})
}

func TestClaudeRunnerEffortNoneActivatesProxyAndOverridesSettingsEnv(t *testing.T) {
	ln, listenErr := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if listenErr != nil {
		t.Skipf("loopback bind unavailable in outer sandbox: %v", listenErr)
	}
	_ = ln.Close()

	settingsFile := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(settingsFile, []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://api.deepseek.com/anthropic","KEEP":"1"}}`), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}

	runCase := func(t *testing.T, model string, effort protocol.ReasoningEffort) (env map[string]string, args []string) {
		t.Helper()
		fake := newFakeCLI(t)
		capturePath := filepath.Join(t.TempDir(), "capture.json")
		t.Setenv("HOME", t.TempDir())
		t.Setenv("GO_WANT_HELPER_PROCESS", "1")
		t.Setenv("CR_HELPER_CAPTURE", capturePath)
		t.Setenv("CR_HELPER_ENV_KEYS", "ANTHROPIC_BASE_URL")
		t.Setenv("CR_HELPER_STDOUT", `{"type":"result","is_error":false,"result":"ok"}`)
		r := NewClaudeRunnerWithOptions(fake, ClaudeOptions{
			Settings: settingsFile,
			Env:      map[string]string{"ANTHROPIC_BASE_URL": "https://api.deepseek.com/anthropic"},
		})
		if _, err := r.Run(t.Context(), protocol.RunRequest{
			WorkDir:     t.TempDir(),
			SandboxMode: protocol.SandboxRepoReadOnly,
			Prompt:      "check",
			Model:       model,
			Effort:      effort,
			Timeout:     10 * time.Second,
		}); err != nil {
			t.Fatalf("ClaudeRunner.Run: %v", err)
		}
		capData := readCapture(t, capturePath)
		return capData.Env, capData.Args
	}

	t.Run("EffortNone deepseek activates proxy and rewrites settings env", func(t *testing.T) {
		env, args := runCase(t, "deepseek-v4.1-flash-1214", protocol.ReasoningEffortNone)
		if !strings.HasPrefix(env["ANTHROPIC_BASE_URL"], "http://127.0.0.1:") {
			t.Fatalf("ANTHROPIC_BASE_URL = %q, want http://127.0.0.1: proxy", env["ANTHROPIC_BASE_URL"])
		}
		if hasArgPair(args, "--settings", settingsFile) {
			t.Fatalf("expected temp --settings overriding env.ANTHROPIC_BASE_URL, got original path %s", settingsFile)
		}
	})

	t.Run("EffortNone reasoner skips proxy", func(t *testing.T) {
		env, args := runCase(t, "deepseek-reasoner", protocol.ReasoningEffortNone)
		if env["ANTHROPIC_BASE_URL"] != "https://api.deepseek.com/anthropic" {
			t.Fatalf("reasoner ANTHROPIC_BASE_URL = %q, want direct upstream", env["ANTHROPIC_BASE_URL"])
		}
		if !hasArgPair(args, "--settings", settingsFile) {
			t.Fatalf("reasoner should reuse original settings path, args=%v", args)
		}
	})

	t.Run("EffortMedium deepseek activates proxy and rewrites settings env", func(t *testing.T) {
		env, args := runCase(t, "deepseek-v4.1-flash-1214", protocol.ReasoningEffortMedium)
		if !strings.HasPrefix(env["ANTHROPIC_BASE_URL"], "http://127.0.0.1:") {
			t.Fatalf("ANTHROPIC_BASE_URL = %q, want http://127.0.0.1: proxy", env["ANTHROPIC_BASE_URL"])
		}
		if hasArgPair(args, "--settings", settingsFile) {
			t.Fatalf("expected temp --settings overriding env.ANTHROPIC_BASE_URL, got original path %s", settingsFile)
		}
	})

	t.Run("native claude model skips proxy for EffortNone and EffortMedium", func(t *testing.T) {
		for _, effort := range []protocol.ReasoningEffort{protocol.ReasoningEffortNone, protocol.ReasoningEffortMedium} {
			env, args := runCase(t, "claude-sonnet-4-6", effort)
			if env["ANTHROPIC_BASE_URL"] != "https://api.deepseek.com/anthropic" {
				t.Fatalf("claude-sonnet-4-6 effort=%s ANTHROPIC_BASE_URL = %q, want direct upstream", effort, env["ANTHROPIC_BASE_URL"])
			}
			if !hasArgPair(args, "--settings", settingsFile) {
				t.Fatalf("claude-sonnet-4-6 effort=%s should reuse original settings path, args=%v", effort, args)
			}
		}
	})

	t.Run("EffortHigh skips proxy", func(t *testing.T) {
		env, args := runCase(t, "deepseek-v4.1-flash-1214", protocol.ReasoningEffortHigh)
		if env["ANTHROPIC_BASE_URL"] != "https://api.deepseek.com/anthropic" {
			t.Fatalf("EffortHigh ANTHROPIC_BASE_URL = %q, want direct upstream", env["ANTHROPIC_BASE_URL"])
		}
		if !hasArgPair(args, "--settings", settingsFile) {
			t.Fatalf("EffortHigh should reuse original settings path, args=%v", args)
		}
	})
}
