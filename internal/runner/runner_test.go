package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/hryang/code-review/internal/protocol"
)

type helperCapture struct {
	Args         []string          `json:"args"`
	StdinLen     int               `json:"stdin_len"`
	StdinSHA256  string            `json:"stdin_sha256"`
	Cwd          string            `json:"cwd"`
	AddDirReads  []string          `json:"add_dir_reads"`
	SchemaExists bool              `json:"schema_exists"`
	SchemaBody   string            `json:"schema_body"`
	Env          map[string]string `json:"env,omitempty"`
	SettingsPath string            `json:"settings_path,omitempty"`
	SettingsBody string            `json:"settings_body,omitempty"`
	SettingsMode uint32            `json:"settings_mode,omitempty"`
}

func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}

	args := helperArgs(os.Args)
	stdinBytes, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper read stdin: %v\n", err)
		os.Exit(2)
	}

	sum := sha256.Sum256(stdinBytes)
	cwd, _ := os.Getwd()
	capture := helperCapture{
		Args:        args,
		StdinLen:    len(stdinBytes),
		StdinSHA256: hex.EncodeToString(sum[:]),
		Cwd:         cwd,
	}

	// Read a sentinel file from every --add-dir directory passed on the command line.
	for i := range len(args) - 1 {
		if args[i] == "--add-dir" {
			data, readErr := os.ReadFile(filepath.Join(args[i+1], "sentinel.txt")) //nolint:gosec // test helper reads temp fixture directory
			if readErr == nil {
				capture.AddDirReads = append(capture.AddDirReads, strings.TrimSpace(string(data)))
			}
		}
		if args[i] == "--json-schema" || args[i] == "--output-schema" {
			data, readErr := os.ReadFile(args[i+1]) //nolint:gosec // test helper inspects temp schema file
			if readErr == nil {
				capture.SchemaExists = true
				capture.SchemaBody = string(data)
			}
		}
		if args[i] == "--settings" && i+1 < len(args) {
			settingsPath := args[i+1]
			data, readErr := os.ReadFile(settingsPath) //nolint:gosec // test helper inspects temp settings file
			if readErr == nil {
				capture.SettingsPath = settingsPath
				capture.SettingsBody = string(data)
				if info, statErr := os.Stat(settingsPath); statErr == nil { //nolint:gosec // G703: test helper reads test-controlled temp settings path
					capture.SettingsMode = uint32(info.Mode().Perm())
				}
			}
		}
	}
	if keys := os.Getenv("CR_HELPER_ENV_KEYS"); keys != "" {
		capture.Env = make(map[string]string)
		for key := range strings.SplitSeq(keys, ",") {
			trimmed := strings.TrimSpace(key)
			if trimmed != "" {
				capture.Env[trimmed] = os.Getenv(trimmed)
			}
		}
	}

	if capturePath := os.Getenv("CR_HELPER_CAPTURE"); capturePath != "" {
		encoded, _ := json.Marshal(capture)
		_ = os.WriteFile(capturePath, encoded, 0o600) //nolint:gosec // test helper writes temp capture file
	}

	mode := os.Getenv("CR_HELPER_MODE")
	switch mode {
	case "spawn_grandchild":
		sleepCmd := exec.CommandContext(t.Context(), "sleep", "30")
		if startErr := sleepCmd.Start(); startErr != nil {
			fmt.Fprintf(os.Stderr, "spawn sleep: %v\n", startErr)
			os.Exit(3)
		}
		if pidFile := os.Getenv("CR_HELPER_PID_FILE"); pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(sleepCmd.Process.Pid)), 0o600) //nolint:gosec // test helper writes temp pid file
		}
		// Keep helper alive while grandchild sleeps until process-group SIGKILL arrives.
		_ = sleepCmd.Wait()
		os.Exit(0)
	case "codex_write_last":
		for i := range len(args) - 1 {
			if args[i] == "-o" {
				_ = os.WriteFile(args[i+1], []byte(os.Getenv("CR_HELPER_LAST_MSG")), 0o600) //nolint:gosec // test helper writes temp -o output file
			}
		}
	case "claude_concurrency":
		helperClaudeConcurrency()
		os.Exit(0)
	}

	if stderrText := os.Getenv("CR_HELPER_STDERR"); stderrText != "" {
		_, _ = os.Stderr.WriteString(stderrText)
	}
	if stdoutText := os.Getenv("CR_HELPER_STDOUT"); stdoutText != "" {
		_, _ = os.Stdout.WriteString(stdoutText)
	}
	exitCode := 0
	if rawCode := os.Getenv("CR_HELPER_EXIT"); rawCode != "" {
		if parsed, parseErr := strconv.Atoi(rawCode); parseErr == nil {
			exitCode = parsed
		}
	}
	os.Exit(exitCode)
}

func helperClaudeConcurrency() {
	dir := os.Getenv("CR_HELPER_CONCURRENCY_DIR")
	if dir == "" {
		os.Exit(4)
	}
	lockDir := filepath.Join(dir, "lock")
	acquire := func() {
		deadline := time.Now().Add(10 * time.Second)
		for {
			if err := os.Mkdir(lockDir, 0o700); err == nil { //nolint:gosec // G703: test helper lock dir from test env
				return
			}
			if time.Now().After(deadline) {
				os.Exit(5)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	release := func() { _ = os.Remove(lockDir) } //nolint:gosec // G703: test helper lock dir from test env
	readCount := func(name string) int {
		data, _ := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // G703: test helper count file from test env
		n, _ := strconv.Atoi(strings.TrimSpace(string(data)))
		return n
	}
	writeCount := func(name string, n int) {
		_ = os.WriteFile(filepath.Join(dir, name), []byte(strconv.Itoa(n)), 0o600) //nolint:gosec // G703: test helper count file from test env
	}

	acquire()
	cur := readCount("count") + 1
	writeCount("count", cur)
	if cur > readCount("max") {
		writeCount("max", cur)
	}
	release()

	time.Sleep(150 * time.Millisecond)

	acquire()
	writeCount("count", max(readCount("count")-1, 0))
	release()
}

func helperArgs(fullArgs []string) []string {
	idx := slices.Index(fullArgs, "--")
	if idx < 0 || idx+1 >= len(fullArgs) {
		return nil
	}
	return fullArgs[idx+1:]
}

func newFakeCLI(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	scriptPath := filepath.Join(t.TempDir(), "fake-cli.sh")
	script := fmt.Sprintf("#!/bin/sh\nexec %q -test.run=TestHelperProcess -- \"$@\"\n", exe)
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil { //nolint:gosec // fake CLI wrapper script must be executable
		t.Fatalf("write fake CLI script: %v", err)
	}
	return scriptPath
}

func readCapture(t *testing.T, path string) helperCapture {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read capture %s: %v", path, err)
	}
	var capData helperCapture
	if err := json.Unmarshal(data, &capData); err != nil {
		t.Fatalf("unmarshal capture: %v", err)
	}
	return capData
}

func makeLargePrompt() (prompt, shaHex string) {
	const size = 600 * 1024
	chunk := "LINE-OF-DIFF-AND-PROMPT-PAYLOAD-0123456789ABCDEF\n"
	var b strings.Builder
	b.Grow(size + len(chunk))
	for b.Len() < size {
		b.WriteString(chunk)
	}
	prompt = b.String()
	sum := sha256.Sum256([]byte(prompt))
	return prompt, hex.EncodeToString(sum[:])
}

func writeSentinelDir(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sentinel.txt"), []byte(content), 0o600); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}
	return dir
}

func waitForPIDDead(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("grandchild pid %d is still alive after %s", pid, timeout)
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if parseErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pid file %s was not written within %s", path, timeout)
	return 0
}

func TestNewByName(t *testing.T) {
	r, err := NewByName("agy")
	if err != nil {
		t.Fatalf("NewByName(agy): %v", err)
	}
	if _, ok := r.(*AgyRunner); !ok {
		t.Fatalf("expected *AgyRunner, got %T", r)
	}

	r, err = NewByName("CODEX")
	if err != nil {
		t.Fatalf("NewByName(CODEX): %v", err)
	}
	if _, ok := r.(*CodexRunner); !ok {
		t.Fatalf("expected *CodexRunner, got %T", r)
	}

	for _, name := range []string{"qoder", "QODER", "qodercli", "  QoderCLI "} {
		r, err = NewByName(name)
		if err != nil {
			t.Fatalf("NewByName(%q): %v", name, err)
		}
		if _, ok := r.(*QoderRunner); !ok {
			t.Fatalf("NewByName(%q): expected *QoderRunner, got %T", name, r)
		}
		if _, isCleaner := r.(protocol.ConversationCleaner); isCleaner {
			t.Fatalf("QoderRunner must not implement protocol.ConversationCleaner")
		}
	}

	if _, err := NewByName("unknown"); err == nil {
		t.Fatal("expected error for unknown runner")
	}
}

func TestAgyRunnerLargeStdinAddDirAndEnvelope(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	refDir1 := writeSentinelDir(t, "ref-one")
	refDir2 := writeSentinelDir(t, "ref-two")
	workDir := t.TempDir()

	prompt, _ := makeLargePrompt()
	schema := `{"type":"object","required":["new_findings"]}`
	streamOut := `{"event":"init","conversation_id":"conv-init"}` + "\n" +
		`{"event":"result","result":{"conversation_id":"conv-123","status":"SUCCESS","response":"` + "```json\\n{\\\"new_findings\\\":[]}\\n```" + `","usage":{"input_tokens":120,"output_tokens":45,"cache_read_tokens":30}}}`

	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_STDOUT", streamOut)

	r := NewAgyRunner(fake)
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:      workDir,
		SandboxMode:  protocol.SandboxRepoReadOnly,
		ReadOnlyDirs: []string{refDir1, refDir2},
		Prompt:       prompt,
		JSONSchema:   schema,
		ResumeToken:  "prev-conv",
		Model:        "gemini-pro",
		Timeout:      10 * time.Second,
	})
	if err != nil {
		t.Fatalf("AgyRunner.Run: %v", err)
	}

	capData := readCapture(t, capturePath)
	if capData.StdinLen <= len(prompt) {
		t.Fatalf("expected NDJSON-wrapped stdin larger than prompt: got len=%d, prompt=%d",
			capData.StdinLen, len(prompt))
	}
	joinedArgs := strings.Join(capData.Args, " ")
	if strings.Contains(joinedArgs, "LINE-OF-DIFF-AND-PROMPT-PAYLOAD") {
		t.Fatalf("prompt leaked into argv: %s", joinedArgs)
	}
	for _, flag := range []string{"-p=", "--input-format", "stream-json", "--output-format", "--mode", "plan", "--sandbox", "--conversation", "prev-conv", "--model", "gemini-pro"} {
		if !slices.Contains(capData.Args, flag) {
			t.Errorf("missing expected flag %q in %v", flag, capData.Args)
		}
	}
	for _, forbidden := range []string{"--disable-slash-commands", "--json-schema"} {
		if slices.Contains(capData.Args, forbidden) {
			t.Errorf("unexpected forbidden flag %q in %v", forbidden, capData.Args)
		}
	}
	if !slices.Equal(capData.AddDirReads, []string{"ref-one", "ref-two"}) {
		t.Errorf("unexpected --add-dir reads: %v", capData.AddDirReads)
	}
	if capData.SchemaExists {
		t.Errorf("expected no CLI schema file flag, got schema file %q", capData.SchemaBody)
	}
	if res.ResumeToken != "conv-123" {
		t.Errorf("ResumeToken = %q, want conv-123", res.ResumeToken)
	}
	if res.Tokens.InputTokens != 120 || res.Tokens.OutputTokens != 45 {
		t.Errorf("Tokens = %+v, want {120 45}", res.Tokens)
	}
	if string(bytes.TrimSpace(res.JSON)) != `{"new_findings":[]}` {
		t.Errorf("JSON = %q, want empty new_findings object", string(res.JSON))
	}
}

func TestAgyRunnerEphemeralAndRawMarkdown(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")

	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_STDOUT", "# Lens Report\n\nLooks solid.")

	r := NewAgyRunner(fake)
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxEphemeralWorktreeExec,
		Prompt:      "/review this carefully",
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("AgyRunner.Run: %v", err)
	}

	capData := readCapture(t, capturePath)
	modeIdx := slices.Index(capData.Args, "--mode")
	if modeIdx < 0 || modeIdx+1 >= len(capData.Args) || capData.Args[modeIdx+1] != "auto" {
		t.Fatalf("expected --mode auto, got %v", capData.Args)
	}
	fmtIdx := slices.Index(capData.Args, "--output-format")
	if fmtIdx < 0 || fmtIdx+1 >= len(capData.Args) || capData.Args[fmtIdx+1] != "stream-json" {
		t.Fatalf("expected --output-format stream-json, got %v", capData.Args)
	}
	if slices.Contains(capData.Args, "--json-schema") {
		t.Fatalf("unexpected --json-schema in raw markdown mode: %v", capData.Args)
	}
	if !strings.Contains(res.Output, "# Lens Report") {
		t.Fatalf("unexpected markdown output: %q", res.Output)
	}

	t.Run("parses stream-json result without schema", func(t *testing.T) {
		streamOut := `{"event":"init","conversation_id":"conv-stream-md"}` + "\n" +
			`{"event":"result","result":{"conversation_id":"conv-stream-md","status":"SUCCESS","response":"# Lens Report\n\nAll good.","usage":{"input_tokens":55,"output_tokens":19}}}`
		t.Setenv("CR_HELPER_STDOUT", streamOut)

		envRes, envErr := r.Run(t.Context(), protocol.RunRequest{
			WorkDir:     t.TempDir(),
			SandboxMode: protocol.SandboxEphemeralWorktreeExec,
			Prompt:      "review this",
			Timeout:     10 * time.Second,
		})
		if envErr != nil {
			t.Fatalf("AgyRunner.Run stream-json: %v", envErr)
		}
		if envRes.ResumeToken != "conv-stream-md" {
			t.Errorf("ResumeToken = %q, want conv-stream-md", envRes.ResumeToken)
		}
		if envRes.Tokens.InputTokens != 55 || envRes.Tokens.OutputTokens != 19 {
			t.Errorf("Tokens = %+v, want {55 19}", envRes.Tokens)
		}
		if envRes.Output != "# Lens Report\n\nAll good." {
			t.Errorf("Output = %q, want markdown body", envRes.Output)
		}
		if envRes.JSON != nil {
			t.Errorf("JSON = %q, want nil when no schema requested", string(envRes.JSON))
		}
	})

	t.Run("parses single json envelope fallback without schema", func(t *testing.T) {
		envelope := `{"conversation_id":"conv-md","result":"# Lens Report\n\nFallback ok.","usage":{"input_tokens":12,"output_tokens":7}}`
		t.Setenv("CR_HELPER_STDOUT", envelope)

		envRes, envErr := r.Run(t.Context(), protocol.RunRequest{
			WorkDir:     t.TempDir(),
			SandboxMode: protocol.SandboxEphemeralWorktreeExec,
			Prompt:      "review this",
			Timeout:     10 * time.Second,
		})
		if envErr != nil {
			t.Fatalf("AgyRunner.Run envelope: %v", envErr)
		}
		if envRes.ResumeToken != "conv-md" {
			t.Errorf("ResumeToken = %q, want conv-md", envRes.ResumeToken)
		}
		if envRes.Tokens.InputTokens != 12 || envRes.Tokens.OutputTokens != 7 {
			t.Errorf("Tokens = %+v, want {12 7}", envRes.Tokens)
		}
		if envRes.Output != "# Lens Report\n\nFallback ok." {
			t.Errorf("Output = %q, want markdown body", envRes.Output)
		}
		if envRes.JSON != nil {
			t.Errorf("JSON = %q, want nil when no schema requested", string(envRes.JSON))
		}
	})

	t.Run("guards leading slash in prompt", func(t *testing.T) {
		got := buildAgyPrompt("  /plan do not expand", "")
		if !strings.HasPrefix(got, "Prompt:\n") {
			t.Errorf("expected Prompt: guard prefix, got %q", got)
		}
		unchanged := buildAgyPrompt("regular prompt", "")
		if unchanged != "regular prompt" {
			t.Errorf("unexpected modification of regular prompt: %q", unchanged)
		}
	})
}

func TestCodexRunnerLargeStdinSandboxResumeAndJSONL(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	refDir := writeSentinelDir(t, "codex-ref")
	workDir := t.TempDir()

	prompt, wantSHA := makeLargePrompt()
	schema := `{"type":"object","required":["finding_updates"]}`
	jsonl := strings.Join([]string{
		`{"type":"thread.started","thread_id":"thr-456"}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"fallback"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":300,"cached_input_tokens":80,"output_tokens":90}}`,
	}, "\n")

	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_MODE", "codex_write_last")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_STDOUT", jsonl)
	t.Setenv("CR_HELPER_LAST_MSG", `{"finding_updates":[]}`)

	r := NewCodexRunner(fake)
	res, err := r.Run(t.Context(), protocol.RunRequest{ //nolint:gosec // ResumeToken is a synthetic test thread ID, not a credential
		WorkDir:      workDir,
		SandboxMode:  protocol.SandboxRepoReadOnly,
		ReadOnlyDirs: []string{refDir},
		Prompt:       prompt,
		JSONSchema:   schema,
		ResumeToken:  "thr-prev",
		Model:        "o3",
		Timeout:      10 * time.Second,
	})
	if err != nil {
		t.Fatalf("CodexRunner.Run: %v", err)
	}

	capData := readCapture(t, capturePath)
	if capData.StdinLen != len(prompt) || capData.StdinSHA256 != wantSHA {
		t.Fatalf("stdin mismatch: got len=%d sha=%s, want len=%d sha=%s",
			capData.StdinLen, capData.StdinSHA256, len(prompt), wantSHA)
	}
	if strings.Contains(strings.Join(capData.Args, " "), "LINE-OF-DIFF-AND-PROMPT-PAYLOAD") {
		t.Fatalf("prompt leaked into codex argv: %v", capData.Args)
	}
	if capData.Args[len(capData.Args)-1] != "-" {
		t.Errorf("expected trailing '-' stdin marker, got %v", capData.Args)
	}
	for _, want := range []string{"exec", "--skip-git-repo-check", "-s", "read-only", "-C", workDir, "-c", `approval_policy="never"`, "-c", `web_search="disabled"`, "--disable", "collab", "--disable", "multi_agent_v2", "resume", "-m", "o3", "--json", "-o", "--output-schema", "thr-prev"} {
		if !slices.Contains(capData.Args, want) {
			t.Errorf("missing expected arg %q in %v", want, capData.Args)
		}
	}
	if slices.Contains(capData.Args, "--add-dir") {
		t.Errorf("codex args must never map ReadOnlyDirs to writable --add-dir: %v", capData.Args)
	}
	if slices.Contains(capData.Args, "--ephemeral") {
		t.Errorf("codex args must omit --ephemeral when resuming a session: %v", capData.Args)
	}
	// Ensure sandbox flags precede "resume".
	if slices.Index(capData.Args, "-s") > slices.Index(capData.Args, "resume") {
		t.Errorf("expected -s before resume subcommand: %v", capData.Args)
	}
	if !capData.SchemaExists || capData.SchemaBody != schema {
		t.Errorf("schema file mismatch: exists=%v body=%q", capData.SchemaExists, capData.SchemaBody)
	}
	if res.ResumeToken != "thr-456" {
		t.Errorf("ResumeToken = %q, want thr-456", res.ResumeToken)
	}
	if res.Tokens.InputTokens != 300 || res.Tokens.CachedInputTokens != 80 || res.Tokens.UncachedInputTokens != 220 || res.Tokens.OutputTokens != 90 || res.Tokens.NumTurns != 1 {
		t.Errorf("Tokens = %+v, want input=300 cached=80 uncached=220 out=90 turns=1", res.Tokens)
	}
	if string(bytes.TrimSpace(res.JSON)) != `{"finding_updates":[]}` {
		t.Errorf("JSON = %q, want finding_updates object", string(res.JSON))
	}
}

func TestCodexRunnerEphemeralAndRawMarkdown(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")

	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_MODE", "codex_write_last")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_STDOUT", `{"type":"thread.started","thread_id":"thr-md"}`)
	t.Setenv("CR_HELPER_LAST_MSG", "## Findings\n- none")

	r := NewCodexRunner(fake)
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxEphemeralWorktreeExec,
		Prompt:      "verify",
		Ephemeral:   true,
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("CodexRunner.Run: %v", err)
	}

	capData := readCapture(t, capturePath)
	sIdx := slices.Index(capData.Args, "-s")
	if sIdx < 0 || sIdx+1 >= len(capData.Args) || capData.Args[sIdx+1] != "workspace-write" {
		t.Fatalf("expected -s workspace-write, got %v", capData.Args)
	}
	if !slices.Contains(capData.Args, "--ephemeral") {
		t.Fatalf("expected --ephemeral for fresh ephemeral codex run, got %v", capData.Args)
	}
	if slices.Contains(capData.Args, "--output-schema") {
		t.Fatalf("unexpected --output-schema in raw markdown mode: %v", capData.Args)
	}
	if res.Output != "## Findings\n- none" {
		t.Fatalf("Output = %q", res.Output)
	}
	if res.ResumeToken != "" {
		t.Fatalf("expected cleared ResumeToken on ephemeral run, got %q", res.ResumeToken)
	}
}

func TestCodexRunnerFencedJSONAndCacheClamp(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	jsonl := `{"type":"thread.started","thread_id":"thr-fence"}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":150,"cache_write_input_tokens":20,"output_tokens":40}}`

	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_MODE", "codex_write_last")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_STDOUT", jsonl)
	t.Setenv("CR_HELPER_LAST_MSG", "```json\n{\"findings\":[]}\n```")

	r := NewCodexRunner(fake)
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "review",
		JSONSchema:  `{"type":"object","required":["findings"]}`,
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("CodexRunner.Run: %v", err)
	}
	if string(bytes.TrimSpace(res.JSON)) != `{"findings":[]}` {
		t.Fatalf("expected unfenced JSON, got %q", string(res.JSON))
	}
	if res.Tokens.UncachedInputTokens != 0 || res.Tokens.CachedInputTokens != 150 || res.Tokens.CacheWriteTokens != 20 || res.Tokens.NumTurns != 1 {
		t.Fatalf("unexpected clamped tokens: %+v", res.Tokens)
	}
}

func TestRunWithSchemaRetryAccumulatesAllTokenBuckets(t *testing.T) {
	calls := 0
	runnerStub := &retryTokenStub{run: func() (protocol.RunResult, error) {
		calls++
		if calls == 1 {
			return protocol.RunResult{
				JSON: []byte(`{"bad":true}`),
				Tokens: protocol.TokenUsage{
					InputTokens:         1000,
					UncachedInputTokens: 300,
					CacheWriteTokens:    100,
					CachedInputTokens:   600,
					OutputTokens:        50,
					NumTurns:            2,
					CostUSD:             0.12,
					CostAccuracy:        protocol.CostAccuracyExact,
				},
			}, nil
		}
		return protocol.RunResult{
			JSON: []byte(`{"findings":[]}`),
			Tokens: protocol.TokenUsage{
				InputTokens:         500,
				UncachedInputTokens: 100,
				CacheWriteTokens:    50,
				CachedInputTokens:   350,
				OutputTokens:        25,
				NumTurns:            1,
				CostUSD:             0.05,
			},
		}, nil
	}}
	res, err := RunWithSchemaRetry(t.Context(), runnerStub, protocol.RunRequest{
		JSONSchema: `{"type":"object","required":["findings"]}`,
	})
	if err != nil || !res.Retried {
		t.Fatalf("unexpected result: retried=%v err=%v", res.Retried, err)
	}
	if res.Tokens.InputTokens != 1500 || res.Tokens.UncachedInputTokens != 400 || res.Tokens.CacheWriteTokens != 150 ||
		res.Tokens.CachedInputTokens != 950 || res.Tokens.OutputTokens != 75 || res.Tokens.NumTurns != 3 ||
		res.Tokens.CostAccuracy != protocol.CostAccuracyExact {
		t.Fatalf("retry tokens lost buckets: %+v", res.Tokens)
	}
}

type retryTokenStub struct {
	run func() (protocol.RunResult, error)
}

func (s *retryTokenStub) Run(_ context.Context, _ protocol.RunRequest) (protocol.RunResult, error) { //nolint:gocritic // satisfies protocol.Runner interface
	return s.run()
}

func TestTimeoutKillsGrandchildProcessGroup(t *testing.T) {
	fake := newFakeCLI(t)
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")

	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_MODE", "spawn_grandchild")
	t.Setenv("CR_HELPER_PID_FILE", pidFile)

	r := NewAgyRunner(fake)
	ctx := t.Context()
	done := make(chan error, 1)
	go func() {
		_, err := r.Run(ctx, protocol.RunRequest{
			WorkDir: t.TempDir(),
			Prompt:  "hang forever",
			Timeout: 1500 * time.Millisecond,
		})
		done <- err
	}()

	grandchildPID := waitForPIDFile(t, pidFile, 5*time.Second)

	err := <-done
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("expected ErrTimeout, got %v", err)
	}
	waitForPIDDead(t, grandchildPID, 5*time.Second)
}

func TestNativeCmdRunner(t *testing.T) {
	fake := newFakeCLI(t)
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_STDOUT", "native review output")
	t.Setenv("CR_HELPER_STDERR", "diagnostic log")

	r := NewNativeCmdRunner([]string{fake, "review"})
	res, err := r.Exec(t.Context(), &NativeCmdRequest{
		Command: []string{fake, "review"},
		WorkDir: t.TempDir(),
		Stdin:   "diff payload",
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NativeCmdRunner.Exec: %v", err)
	}
	if res.Stdout != "native review output" || res.Stderr != "diagnostic log" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.Duration <= 0 {
		t.Fatalf("expected positive duration, got %v", res.Duration)
	}

	protoRes, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir: t.TempDir(),
		Prompt:  "diff payload",
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NativeCmdRunner.Run: %v", err)
	}
	if protoRes.Output != "native review output" {
		t.Fatalf("unexpected protocol Output: %q", protoRes.Output)
	}

	// Unavailable binary returns ErrRunnerUnavailable.
	_, err = r.Exec(t.Context(), &NativeCmdRequest{Command: []string{"/no/such/cr-binary"}})
	if !errors.Is(err, ErrRunnerUnavailable) {
		t.Fatalf("expected ErrRunnerUnavailable, got %v", err)
	}

	// Non-zero exit returns ErrNonZeroExit.
	t.Setenv("CR_HELPER_EXIT", "7")
	_, err = r.Exec(t.Context(), &NativeCmdRequest{Command: []string{fake}})
	if !errors.Is(err, ErrNonZeroExit) {
		t.Fatalf("expected ErrNonZeroExit, got %v", err)
	}
}

type scriptedSequenceRunner struct {
	calls   int
	prompts []string
	results []protocol.RunResult
	errs    []error
}

func (s *scriptedSequenceRunner) Run(_ context.Context, req protocol.RunRequest) (protocol.RunResult, error) { //nolint:gocritic // satisfies protocol.Runner interface signature
	idx := s.calls
	s.calls++
	s.prompts = append(s.prompts, req.Prompt)
	var res protocol.RunResult
	var err error
	if idx < len(s.results) {
		res = s.results[idx]
	}
	if idx < len(s.errs) {
		err = s.errs[idx]
	}
	return res, err
}

func TestRunWithSchemaRetry(t *testing.T) {
	schema := `{"type":"object","required":["new_findings"]}`

	t.Run("succeeds on retry after malformed JSON", func(t *testing.T) {
		sr := &scriptedSequenceRunner{
			results: []protocol.RunResult{
				{JSON: []byte("not-json{"), Tokens: protocol.TokenUsage{InputTokens: 10, OutputTokens: 5}, Duration: 50 * time.Millisecond},
				{JSON: []byte(`{"new_findings":[]}`), Tokens: protocol.TokenUsage{InputTokens: 12, OutputTokens: 6}, Duration: 60 * time.Millisecond},
			},
		}
		res, err := RunWithSchemaRetry(t.Context(), sr, protocol.RunRequest{
			Prompt:     "initial prompt",
			JSONSchema: schema,
		})
		if err != nil {
			t.Fatalf("expected success on retry, got %v", err)
		}
		if sr.calls != 2 {
			t.Fatalf("calls = %d, want 2", sr.calls)
		}
		if !res.Retried {
			t.Fatal("expected Retried=true")
		}
		if !strings.Contains(sr.prompts[1], "initial prompt") || !strings.Contains(sr.prompts[1], "SCHEMA_VALIDATION_ERROR") {
			t.Errorf("retry prompt missing error feedback: %q", sr.prompts[1])
		}
		if res.Tokens.InputTokens != 22 || res.Tokens.OutputTokens != 11 {
			t.Errorf("expected summed tokens {22 11}, got %+v", res.Tokens)
		}
	})

	t.Run("fails with ErrSchemaValidation after exactly one retry", func(t *testing.T) {
		sr := &scriptedSequenceRunner{
			results: []protocol.RunResult{
				{JSON: []byte(`{"wrong_key":[]}`)},
				{JSON: []byte(`[]`)},
			},
		}
		res, err := RunWithSchemaRetry(t.Context(), sr, protocol.RunRequest{
			Prompt:     "initial prompt",
			JSONSchema: schema,
		})
		if !errors.Is(err, ErrSchemaValidation) {
			t.Fatalf("expected ErrSchemaValidation, got %v", err)
		}
		if sr.calls != 2 {
			t.Fatalf("calls = %d, want exactly 2", sr.calls)
		}
		if !res.Retried {
			t.Fatal("expected Retried=true")
		}
	})

	t.Run("does not retry on non-schema execution error", func(t *testing.T) {
		sr := &scriptedSequenceRunner{
			errs: []error{ErrTimeout},
		}
		_, err := RunWithSchemaRetry(t.Context(), sr, protocol.RunRequest{
			Prompt:     "initial prompt",
			JSONSchema: schema,
		})
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
		if sr.calls != 1 {
			t.Fatalf("calls = %d, want 1", sr.calls)
		}
	})
}

func TestSanitizeErrorDetail(t *testing.T) {
	got := SanitizeErrorDetail("  line one\n\t line   two\r\nline three  ")
	if got != "line one line two line three" {
		t.Fatalf("SanitizeErrorDetail whitespace = %q", got)
	}

	// Place a 4-byte rune straddling byte 509 to verify UTF-8 boundary safety.
	raw := strings.Repeat("a", 507) + "🚀" + strings.Repeat("b", 700)
	truncated := SanitizeErrorDetail(raw)
	if len(truncated) > MaxErrorDetailBytes {
		t.Fatalf("len(truncated) = %d, want <= %d", len(truncated), MaxErrorDetailBytes)
	}
	if !strings.HasSuffix(truncated, "...") {
		t.Fatalf("expected ellipsis suffix, got %q", truncated[len(truncated)-10:])
	}
	if !utf8.ValidString(truncated) {
		t.Fatalf("truncated string is not valid UTF-8")
	}
	if strings.ContainsAny(truncated, "\r\n\t") {
		t.Fatalf("truncated string contains uncollapsed whitespace")
	}
}

func extractParenDetail(t *testing.T, errMsg string) string {
	t.Helper()
	start := strings.Index(errMsg, "(")
	end := strings.LastIndex(errMsg, ")")
	if start < 0 || end <= start {
		t.Fatalf("expected parenthesized error detail in %q", errMsg)
	}
	return errMsg[start+1 : end]
}

func TestCodexRunnerStdoutErrorExtraction(t *testing.T) {
	fake := newFakeCLI(t)
	r := NewCodexRunner(fake)

	tests := []struct {
		name      string
		stdout    string
		stderr    string
		wantParts []string
		denyParts []string
		checkCap  bool
	}{
		{
			name: "extracts error event message when stderr is empty",
			stdout: `{"type":"thread.started","thread_id":"thr-err-1"}` + "\n" +
				`{"type":"error","message":"401 Unauthorized:\n  InvalidApiKey"}`,
			wantParts: []string{"401", "InvalidApiKey"},
		},
		{
			name: "prefers last turn.failed nested error.message",
			stdout: `{"type":"error","message":"transient retry notice"}` + "\n" +
				`{"type":"turn.failed","error":{"message":"401 InvalidApiKey: token expired"}}`,
			wantParts: []string{"401", "InvalidApiKey", "token expired"},
			denyParts: []string{"transient retry notice"},
		},
		{
			name:      "truncates oversized error message to <= 512 bytes",
			stdout:    fmt.Sprintf(`{"type":"turn.failed","error":{"message":"401 InvalidApiKey %s"}}`, strings.Repeat("detail\\n", 200)),
			wantParts: []string{"401", "InvalidApiKey", "..."},
			checkCap:  true,
		},
		{
			name:      "preserves stderr when non-empty",
			stdout:    `{"type":"error","message":"stdout error should not override"}`,
			stderr:    "fatal: bad flag from stderr",
			wantParts: []string{"fatal: bad flag from stderr"},
			denyParts: []string{"stdout error should not override"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GO_WANT_HELPER_PROCESS", "1")
			t.Setenv("CR_HELPER_EXIT", "1")
			t.Setenv("CR_HELPER_STDOUT", tc.stdout)
			t.Setenv("CR_HELPER_STDERR", tc.stderr)

			_, err := r.Run(t.Context(), protocol.RunRequest{
				WorkDir: t.TempDir(),
				Prompt:  "review",
				Timeout: 5 * time.Second,
			})
			if !errors.Is(err, ErrNonZeroExit) {
				t.Fatalf("expected ErrNonZeroExit, got %v", err)
			}
			msg := err.Error()
			if strings.ContainsAny(msg, "\r\n") {
				t.Fatalf("expected single-line error message, got %q", msg)
			}
			for _, want := range tc.wantParts {
				if !strings.Contains(msg, want) {
					t.Errorf("error %q missing %q", msg, want)
				}
			}
			for _, deny := range tc.denyParts {
				if strings.Contains(msg, deny) {
					t.Errorf("error %q unexpectedly contains %q", msg, deny)
				}
			}
			if tc.checkCap {
				detail := extractParenDetail(t, msg)
				if len(detail) > MaxErrorDetailBytes {
					t.Errorf("detail length = %d, want <= %d", len(detail), MaxErrorDetailBytes)
				}
			}
		})
	}
}

func TestAgyRunnerStdoutErrorExtraction(t *testing.T) {
	fake := newFakeCLI(t)
	r := NewAgyRunner(fake)

	tests := []struct {
		name      string
		stdout    string
		stderr    string
		wantParts []string
		denyParts []string
		checkCap  bool
	}{
		{
			name: "stream-json result.error takes priority over AGY_ERROR line",
			stdout: `AGY_ERROR: {"short_error":"fallback agy error"}` + "\n" +
				`{"event":"result","result":{"status":"ERROR","error":"401 InvalidApiKey\nfrom result"}}`,
			wantParts: []string{"401", "InvalidApiKey", "from result"},
			denyParts: []string{"fallback agy error"},
		},
		{
			name:      "AGY_ERROR json short_error",
			stdout:    `AGY_ERROR: {"short_error":"401 InvalidApiKey","message":"ignored long msg"}`,
			wantParts: []string{"401", "InvalidApiKey"},
			denyParts: []string{"ignored long msg"},
		},
		{
			name:      "AGY_ERROR plain trailing text",
			stdout:    `AGY_ERROR: 401 InvalidApiKey credential missing`,
			wantParts: []string{"401", "InvalidApiKey", "credential missing"},
		},
		{
			name:      "single envelope error field fallback",
			stdout:    `{"conversation_id":"conv-err","error":"401 InvalidApiKey envelope"}`,
			wantParts: []string{"401", "InvalidApiKey", "envelope"},
		},
		{
			name:      "truncates oversized stream-json result.error to <= 512 bytes",
			stdout:    fmt.Sprintf(`{"event":"result","result":{"status":"ERROR","error":"401 InvalidApiKey %s"}}`, strings.Repeat("segment\\n", 200)),
			wantParts: []string{"401", "InvalidApiKey", "..."},
			checkCap:  true,
		},
		{
			name:      "preserves stderr when non-empty",
			stdout:    `{"event":"result","result":{"status":"ERROR","error":"stdout error ignored"}}`,
			stderr:    "agy stderr detail",
			wantParts: []string{"agy stderr detail"},
			denyParts: []string{"stdout error ignored"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GO_WANT_HELPER_PROCESS", "1")
			t.Setenv("CR_HELPER_EXIT", "1")
			t.Setenv("CR_HELPER_STDOUT", tc.stdout)
			t.Setenv("CR_HELPER_STDERR", tc.stderr)

			_, err := r.Run(t.Context(), protocol.RunRequest{
				WorkDir: t.TempDir(),
				Prompt:  "review",
				Timeout: 5 * time.Second,
			})
			if !errors.Is(err, ErrNonZeroExit) {
				t.Fatalf("expected ErrNonZeroExit, got %v", err)
			}
			msg := err.Error()
			if strings.ContainsAny(msg, "\r\n") {
				t.Fatalf("expected single-line error message, got %q", msg)
			}
			for _, want := range tc.wantParts {
				if !strings.Contains(msg, want) {
					t.Errorf("error %q missing %q", msg, want)
				}
			}
			for _, deny := range tc.denyParts {
				if strings.Contains(msg, deny) {
					t.Errorf("error %q unexpectedly contains %q", msg, deny)
				}
			}
			if tc.checkCap {
				detail := extractParenDetail(t, msg)
				if len(detail) > MaxErrorDetailBytes {
					t.Errorf("detail length = %d, want <= %d", len(detail), MaxErrorDetailBytes)
				}
			}
		})
	}
}

type fakeCleanableRunner struct {
	calls   []protocol.RunRequest
	results []protocol.RunResult
	errs    []error
	cleaned [][]string
}

func (f *fakeCleanableRunner) Run(_ context.Context, req protocol.RunRequest) (protocol.RunResult, error) { //nolint:gocritic // satisfies protocol.Runner interface signature
	idx := len(f.calls)
	f.calls = append(f.calls, req)
	var res protocol.RunResult
	if idx < len(f.results) {
		res = f.results[idx]
	}
	var err error
	if idx < len(f.errs) {
		err = f.errs[idx]
	}
	return res, err
}

func (f *fakeCleanableRunner) CleanConversations(_ context.Context, ids []string) error {
	f.cleaned = append(f.cleaned, slices.Clone(ids))
	return nil
}

func TestAgyRunnerEphemeralAndCleanConversations(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "invocations.log")
	script := filepath.Join(dir, "fake-agy")
	body := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
if [ "$1" = "conversations" ]; then
  exit 0
fi
cat >/dev/null
printf '%%s\n' '{"event":"init","conversation_id":"conv-eph-1"}'
if [ "${FAKE_AGY_FAIL:-0}" = "1" ]; then
  printf '%%s\n' '{"event":"result","result":{"conversation_id":"conv-eph-1","status":"ERROR","error":"boom"}}'
  exit 1
fi
printf '%%s\n' '{"event":"result","result":{"conversation_id":"conv-eph-1","status":"SUCCESS","response":"ok"}}'
`, logFile)
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil { //nolint:gosec // test helper stub
		t.Fatalf("write fake-agy: %v", err)
	}

	r := NewAgyRunner(script)

	// 1. Ephemeral success cleans conversation and clears ResumeToken.
	res, err := r.Run(t.Context(), protocol.RunRequest{WorkDir: dir, Prompt: "hi", Ephemeral: true, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("ephemeral Run success: %v", err)
	}
	if res.ResumeToken != "" {
		t.Fatalf("expected cleared ResumeToken, got %q", res.ResumeToken)
	}

	// 2. Ephemeral non-zero exit still cleans init conversation_id.
	t.Setenv("FAKE_AGY_FAIL", "1")
	failRes, failErr := r.Run(t.Context(), protocol.RunRequest{WorkDir: dir, Prompt: "hi", Ephemeral: true, Timeout: 5 * time.Second})
	if failErr == nil || failRes.ResumeToken != "" {
		t.Fatalf("expected error and cleared ResumeToken, got err=%v token=%q", failErr, failRes.ResumeToken)
	}

	// 3. Non-ephemeral preserves ResumeToken and does NOT call conversations clean.
	t.Setenv("FAKE_AGY_FAIL", "0")
	keepRes, keepErr := r.Run(t.Context(), protocol.RunRequest{WorkDir: dir, Prompt: "hi", Ephemeral: false, Timeout: 5 * time.Second})
	if keepErr != nil || keepRes.ResumeToken != "conv-eph-1" {
		t.Fatalf("expected preserved token conv-eph-1, got err=%v token=%q", keepErr, keepRes.ResumeToken)
	}

	// 4. CleanConversations validates allowlist (rejects flags/traversal/empty) and deduplicates.
	if cleanErr := r.CleanConversations(t.Context(), []string{"", "--older-than=0s", "../bad", "conv-a", "conv-a", "conv-b"}); cleanErr != nil {
		t.Fatalf("CleanConversations: %v", cleanErr)
	}
	if cleanErr := r.CleanConversations(t.Context(), []string{"--older-than=0s", "   "}); cleanErr != nil {
		t.Fatalf("CleanConversations empty/invalid: %v", cleanErr)
	}

	rawLog, err := os.ReadFile(filepath.Clean(logFile))
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	var cleanLines []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(rawLog)), "\n") {
		if strings.HasPrefix(line, "conversations clean -y ") {
			cleanLines = append(cleanLines, line)
		}
	}
	want := []string{
		"conversations clean -y conv-eph-1",
		"conversations clean -y conv-eph-1",
		"conversations clean -y conv-a conv-b",
	}
	if !slices.Equal(cleanLines, want) {
		t.Fatalf("clean invocations = %v, want %v", cleanLines, want)
	}
}

func TestRunWithSchemaRetryCleansOrphanFirstAttempt(t *testing.T) {
	fr := &fakeCleanableRunner{
		results: []protocol.RunResult{
			{ResumeToken: "conv-first", JSON: []byte(`{"wrong":true}`)},
			{ResumeToken: "conv-second", JSON: []byte(`{"ok":true}`)},
		},
	}
	res, err := RunWithSchemaRetry(t.Context(), fr, protocol.RunRequest{
		Prompt:           "test",
		JSONSchema:       `{"type":"object","required":["ok"]}`,
		CleanOrphanRetry: true,
	})
	if err != nil || !res.Retried || res.ResumeToken != "conv-second" {
		t.Fatalf("unexpected retry result: err=%v res=%+v", err, res)
	}
	if len(fr.cleaned) != 1 || !slices.Equal(fr.cleaned[0], []string{"conv-first"}) {
		t.Fatalf("expected [conv-first] cleaned, got %v", fr.cleaned)
	}

	// F-002: attempt-1 error, attempt-2 error, and retry schema failure clean newly created orphans.
	t.Run("attempt 1 error cleans orphan", func(t *testing.T) {
		convID := "conv-a1-err"
		r := &fakeCleanableRunner{
			results: []protocol.RunResult{{ResumeToken: convID}},
			errs:    []error{errors.New("timeout")},
		}
		res2, err2 := RunWithSchemaRetry(t.Context(), r, protocol.RunRequest{
			Prompt:           "test",
			JSONSchema:       `{"type":"object","required":["ok"]}`,
			CleanOrphanRetry: true,
		})
		if err2 == nil || res2.ResumeToken != "" {
			t.Fatalf("expected err and cleared token, got err=%v token=%q", err2, res2.ResumeToken)
		}
		if len(r.cleaned) != 1 || !slices.Equal(r.cleaned[0], []string{convID}) {
			t.Fatalf("expected [%s] cleaned, got %v", convID, r.cleaned)
		}
	})

	t.Run("attempt 2 error cleans both orphans", func(t *testing.T) {
		convA1, convA2 := "conv-a1", "conv-a2-err"
		r := &fakeCleanableRunner{
			results: []protocol.RunResult{
				{ResumeToken: convA1, JSON: []byte(`{"bad":1}`)},
				{ResumeToken: convA2},
			},
			errs: []error{nil, errors.New("boom")},
		}
		res2, err2 := RunWithSchemaRetry(t.Context(), r, protocol.RunRequest{
			Prompt:           "test",
			JSONSchema:       `{"type":"object","required":["ok"]}`,
			CleanOrphanRetry: true,
		})
		if err2 == nil || res2.ResumeToken != "" {
			t.Fatalf("expected err and cleared token, got err=%v token=%q", err2, res2.ResumeToken)
		}
		if len(r.cleaned) != 2 || !slices.Equal(r.cleaned[0], []string{convA1}) || !slices.Equal(r.cleaned[1], []string{convA2}) {
			t.Fatalf("expected %s and %s cleaned, got %v", convA1, convA2, r.cleaned)
		}
	})

	t.Run("retry schema failure cleans second orphan", func(t *testing.T) {
		convA1, convA2 := "conv-a1", "conv-a2-bad"
		r := &fakeCleanableRunner{
			results: []protocol.RunResult{
				{ResumeToken: convA1, JSON: []byte(`{"bad":1}`)},
				{ResumeToken: convA2, JSON: []byte(`{"still_bad":1}`)},
			},
		}
		res2, err2 := RunWithSchemaRetry(t.Context(), r, protocol.RunRequest{
			Prompt:           "test",
			JSONSchema:       `{"type":"object","required":["ok"]}`,
			CleanOrphanRetry: true,
		})
		if !errors.Is(err2, ErrSchemaValidation) || res2.ResumeToken != "" {
			t.Fatalf("expected ErrSchemaValidation and cleared token, got err=%v token=%q", err2, res2.ResumeToken)
		}
		if len(r.cleaned) != 2 || !slices.Equal(r.cleaned[1], []string{convA2}) {
			t.Fatalf("expected %s cleaned, got %v", convA2, r.cleaned)
		}
	})

	t.Run("existing non-empty ResumeToken is never deleted", func(t *testing.T) {
		r := &fakeCleanableRunner{
			results: []protocol.RunResult{{ResumeToken: "conv-existing"}},
			errs:    []error{errors.New("429 quota")},
		}
		if _, err2 := RunWithSchemaRetry(t.Context(), r, protocol.RunRequest{
			Prompt:           "test",
			JSONSchema:       `{"type":"object","required":["ok"]}`,
			ResumeToken:      "conv-existing",
			CleanOrphanRetry: true,
		}); err2 == nil {
			t.Fatal("expected error")
		}
		if len(r.cleaned) != 0 {
			t.Fatalf("existing ResumeToken must never be cleaned, got %v", r.cleaned)
		}
	})
}

func TestAgyRunnerEphemeralTimeoutCleansInitConversationAndCancelableLock(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "timeout.log")
	script := filepath.Join(dir, "fake-agy-timeout")
	body := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "conversations" ]; then
  echo "$@" >> %q
  exit 0
fi
printf '%%s\n' '{"event":"init","conversation_id":"conv-timeout-1"}'
exec sleep 5
`, logFile)
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil { //nolint:gosec // test helper stub
		t.Fatalf("write fake-agy-timeout: %v", err)
	}

	r := NewAgyRunner(script)
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:   dir,
		Prompt:    "hang after init",
		Ephemeral: true,
		Timeout:   1500 * time.Millisecond,
	})
	if !errors.Is(err, ErrTimeout) || res.ResumeToken != "" {
		t.Fatalf("expected ErrTimeout and cleared token, got err=%v token=%q", err, res.ResumeToken)
	}
	raw, readErr := os.ReadFile(filepath.Clean(logFile))
	if readErr != nil {
		t.Fatalf("read timeout log: %v", readErr)
	}
	if !strings.Contains(string(raw), "conversations clean -y conv-timeout-1") {
		t.Fatalf("expected init conversation cleaned on timeout/cancel, got %q", string(raw))
	}

	// F-011: already-expired DeadlineExceeded context must still complete cleanup.
	expiredCtx, expireCancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer expireCancel()
	if expErr := r.CleanConversations(expiredCtx, []string{"conv-expired"}); expErr != nil {
		t.Fatalf("expected cleanup to succeed under expired deadline, got %v", expErr)
	}
	rawAfter, readAfterErr := os.ReadFile(filepath.Clean(logFile))
	if readAfterErr != nil || !strings.Contains(string(rawAfter), "conversations clean -y conv-expired") {
		t.Fatalf("expected conv-expired cleaned under expired deadline, got %q err=%v", string(rawAfter), readAfterErr)
	}

	// F-006: caller cancellation while waiting for agyCleanSem returns promptly without blocking.
	agyCleanSem <- struct{}{}
	defer func() { <-agyCleanSem }()
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if cErr := r.CleanConversations(cancelCtx, []string{"conv-queued"}); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("expected context.Canceled waiting on agyCleanSem, got %v", cErr)
	}
}

func writeExecStub(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // test executable stub
		t.Fatalf("write stub %s: %v", p, err)
	}
	return p
}

func TestQoderBinaryResolution(t *testing.T) {
	if got := CanonicalName("  QoderCLI "); got != RunnerNameQoder {
		t.Fatalf("CanonicalName(QoderCLI) = %q, want %q", got, RunnerNameQoder)
	}

	t.Run("prefers qodercli when both exist", func(t *testing.T) {
		binDir := t.TempDir()
		want := writeExecStub(t, binDir, DefaultQoderCLIBinary)
		writeExecStub(t, binDir, FallbackQoderBinary)
		t.Setenv("PATH", binDir)

		got, err := ResolveQoderBinary()
		if err != nil {
			t.Fatalf("ResolveQoderBinary: %v", err)
		}
		if got != want {
			t.Fatalf("ResolveQoderBinary = %q, want %q", got, want)
		}
		gotAlias, err := ResolveBinary("qodercli")
		if err != nil || gotAlias != want {
			t.Fatalf("ResolveBinary(qodercli) = (%q, %v), want %q", gotAlias, err, want)
		}
	})

	t.Run("falls back to qoder when qodercli missing", func(t *testing.T) {
		binDir := t.TempDir()
		want := writeExecStub(t, binDir, FallbackQoderBinary)
		t.Setenv("PATH", binDir)

		got, err := ResolveQoderBinary()
		if err != nil {
			t.Fatalf("ResolveQoderBinary: %v", err)
		}
		if got != want {
			t.Fatalf("ResolveQoderBinary = %q, want %q", got, want)
		}
		gotCanon, err := ResolveBinary("qoder")
		if err != nil || gotCanon != want {
			t.Fatalf("ResolveBinary(qoder) = (%q, %v), want %q", gotCanon, err, want)
		}
	})

	t.Run("returns ErrRunnerUnavailable naming both binaries", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		_, err := ResolveQoderBinary()
		if !errors.Is(err, ErrRunnerUnavailable) {
			t.Fatalf("expected ErrRunnerUnavailable, got %v", err)
		}
		if !strings.Contains(err.Error(), DefaultQoderCLIBinary) || !strings.Contains(err.Error(), FallbackQoderBinary) {
			t.Fatalf("error %q must mention both %q and %q", err.Error(), DefaultQoderCLIBinary, FallbackQoderBinary)
		}
	})
}

func TestQoderRunnerLargeStdinToolLockAndResume(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	refDir1 := writeSentinelDir(t, "qoder-ref-1")
	refDir2 := writeSentinelDir(t, "qoder-ref-2")
	workDir := t.TempDir()

	basePrompt, _ := makeLargePrompt()
	prompt := "/review " + basePrompt
	schema := `{"type":"object","required":["new_findings"]}`
	wantStdin := buildAgyPrompt(prompt, schema)
	wantSum := sha256.Sum256([]byte(wantStdin))
	wantSHA := hex.EncodeToString(wantSum[:])

	envelope := `{"session_id":"qs-123","is_error":false,"result":"` + "```json\\n{\\\"new_findings\\\":[]}\\n```" + `","usage":{"input_tokens":210,"output_tokens":64}}`
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_STDOUT", envelope)

	prevResume := "qs-prev" + "_01.a"
	r := NewQoderRunner(fake)
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:      workDir,
		SandboxMode:  protocol.SandboxRepoReadOnly,
		ReadOnlyDirs: []string{refDir1, refDir2},
		Prompt:       prompt,
		JSONSchema:   schema,
		ResumeToken:  prevResume,
		Model:        "qoder-pro",
		Ephemeral:    true,
		Timeout:      10 * time.Second,
	})
	if err != nil {
		t.Fatalf("QoderRunner.Run: %v", err)
	}

	capData := readCapture(t, capturePath)
	if capData.StdinLen != len(wantStdin) || capData.StdinSHA256 != wantSHA {
		t.Fatalf("stdin mismatch: got len=%d sha=%s, want len=%d sha=%s",
			capData.StdinLen, capData.StdinSHA256, len(wantStdin), wantSHA)
	}
	if strings.Contains(strings.Join(capData.Args, " "), "LINE-OF-DIFF-AND-PROMPT-PAYLOAD") {
		t.Fatalf("prompt leaked into qoder argv: %v", capData.Args)
	}
	wantArgs := []string{
		"--strict-mcp-config",
		"--permission-mode", "dont_ask",
		"-w", workDir,
		"--tools", qoderReadOnlyTools,
		"--allowed-tools", qoderReadOnlyTools,
		"--disallowed-tools", qoderReadOnlyDisallowed,
		"--add-dir", refDir1,
		"--add-dir", refDir2,
		"--resume", "qs-prev_01.a",
		"-m", "qoder-pro",
		"--output-format", "json",
		"-p",
	}
	if !slices.Equal(capData.Args, wantArgs) {
		t.Fatalf("args mismatch:\n got: %v\nwant: %v", capData.Args, wantArgs)
	}
	if slices.Contains(capData.Args, "--no-session-persistence") {
		t.Fatalf("resumed run must not pass --no-session-persistence: %v", capData.Args)
	}
	if !slices.Equal(capData.AddDirReads, []string{"qoder-ref-1", "qoder-ref-2"}) {
		t.Errorf("unexpected --add-dir reads: %v", capData.AddDirReads)
	}
	if res.ResumeToken != "qs-123" {
		t.Errorf("ResumeToken = %q, want qs-123", res.ResumeToken)
	}
	if res.Tokens.InputTokens != 210 || res.Tokens.OutputTokens != 64 {
		t.Errorf("Tokens = %+v, want {210 64}", res.Tokens)
	}
	if string(bytes.TrimSpace(res.JSON)) != `{"new_findings":[]}` {
		t.Errorf("JSON = %q, want stripped JSON object", string(res.JSON))
	}
}

func TestQoderRunnerVerifyModeFailsClosedAndEphemeralStructuredOutput(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	workDir := t.TempDir()

	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_STDOUT", `{"session_id":"qs-eph-99","structured_output":{"verdict":"ok"},"usage":{"input_tokens":15,"output_tokens":9}}`)

	r := NewQoderRunner(fake)
	if _, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     workDir,
		SandboxMode: protocol.SandboxEphemeralWorktreeExec,
		Prompt:      "run checks",
		Ephemeral:   true,
		Timeout:     10 * time.Second,
	}); !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("expected ErrSandboxUnavailable for ephemeral-worktree-exec, got %v", err)
	}
	if _, err := os.Stat(capturePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ephemeral-worktree-exec must fail closed before exec, stat err=%v", err)
	}

	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     workDir,
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "run checks",
		JSONSchema:  `{"type":"object","required":["verdict"]}`,
		Ephemeral:   true,
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("QoderRunner.Run: %v", err)
	}

	capData := readCapture(t, capturePath)
	if !slices.Contains(capData.Args, "--no-session-persistence") {
		t.Fatalf("expected --no-session-persistence, got %v", capData.Args)
	}
	wantToolPairs := [][2]string{
		{"--tools", qoderReadOnlyTools},
		{"--allowed-tools", qoderReadOnlyTools},
		{"--disallowed-tools", qoderReadOnlyDisallowed},
	}
	for _, pair := range wantToolPairs {
		idx := slices.Index(capData.Args, pair[0])
		if idx < 0 || idx+1 >= len(capData.Args) || capData.Args[idx+1] != pair[1] {
			t.Errorf("expected %s %s in %v", pair[0], pair[1], capData.Args)
		}
	}
	if res.ResumeToken != "" {
		t.Errorf("expected empty ResumeToken for ephemeral run, got %q", res.ResumeToken)
	}
	if string(bytes.TrimSpace(res.JSON)) != `{"verdict":"ok"}` {
		t.Errorf("JSON = %q, want structured_output object", string(res.JSON))
	}
}

func TestQoderRunnerRejectsInvalidResumeTokenAndSandboxBeforeExec(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "should-not-exist.json")
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)

	r := NewQoderRunner(fake)
	badTokens := []string{
		"--dangerously-skip-permissions",
		"-flag",
		"../escape",
		"has space",
		"bad/slash",
		strings.Repeat("a", 129),
	}
	for _, tok := range badTokens {
		_, err := r.Run(t.Context(), protocol.RunRequest{
			WorkDir:     t.TempDir(),
			Prompt:      "hi",
			ResumeToken: tok,
			Timeout:     5 * time.Second,
		})
		if err == nil {
			t.Fatalf("expected error for invalid resume token %q", tok)
		}
	}
	if _, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxMode("bogus"),
		Prompt:      "hi",
		Timeout:     5 * time.Second,
	}); err == nil {
		t.Fatal("expected error for invalid sandbox mode")
	}
	if _, err := os.Stat(capturePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("subprocess should never have launched, stat err=%v", err)
	}
}

func TestQoderRunnerStreamJSONLargeLine(t *testing.T) {
	fake := newFakeCLI(t)
	largeText := strings.Repeat("x", 128*1024)
	stream := strings.Join([]string{
		`{"type":"system","session_id":"qs-stream-1"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"interim"}]}}`,
		fmt.Sprintf(`{"type":"result","result":%q,"usage":{"input_tokens":88,"output_tokens":44}}`, largeText),
	}, "\n")

	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_STDOUT", stream)

	r := NewQoderRunner(fake)
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir: t.TempDir(),
		Prompt:  "big output",
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("QoderRunner.Run stream-json: %v", err)
	}
	if res.ResumeToken != "qs-stream-1" {
		t.Errorf("ResumeToken = %q, want qs-stream-1", res.ResumeToken)
	}
	if len(res.Output) != len(largeText) {
		t.Errorf("Output len = %d, want %d", len(res.Output), len(largeText))
	}
	if res.Tokens.InputTokens != 88 || res.Tokens.OutputTokens != 44 {
		t.Errorf("Tokens = %+v, want {88 44}", res.Tokens)
	}
}

func TestQoderRunnerRawJSONAndMetadataResultAndOverlongStreamLine(t *testing.T) {
	// Raw domain JSON objects containing status/type or null error/structured_output must not be wiped as envelopes.
	rawCases := []string{
		`{"status":"pass","findings":[]}`,
		`{"type":"report","verdict":"ok"}`,
		`{"error":null,"findings":[]}`,
		`{"structured_output":null,"findings":[]}`,
	}
	for _, raw := range rawCases {
		parsed := parseQoderOutput([]byte(raw), true)
		if parsed.isEnvelope || parsed.isError {
			t.Fatalf("raw JSON %s misclassified as envelope=%v isError=%v", raw, parsed.isEnvelope, parsed.isError)
		}
		if parsed.result.Output != raw || string(bytes.TrimSpace(parsed.result.JSON)) != raw {
			t.Fatalf("raw JSON %s altered: output=%q json=%q", raw, parsed.result.Output, string(parsed.result.JSON))
		}
	}

	// Metadata-only terminal result event preserves prior assistant text.
	metaStream := strings.Join([]string{
		`{"type":"system","session_id":"qs-meta-1"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"{\"verdict\":\"ok\"}"}]}}`,
		`{"type":"result","session_id":"qs-meta-1","usage":{"input_tokens":11,"output_tokens":7}}`,
	}, "\n")
	metaParsed := parseQoderOutput([]byte(metaStream), true)
	if metaParsed.isError || metaParsed.result.Output != `{"verdict":"ok"}` || string(bytes.TrimSpace(metaParsed.result.JSON)) != `{"verdict":"ok"}` {
		t.Fatalf("metadata-only result dropped assistant text: %+v", metaParsed)
	}

	// Stream line exceeding 4 MiB scanner buffer fails closed instead of silently dropping trailing errors.
	overlong := strings.Join([]string{
		`{"type":"system","session_id":"qs-over"}`,
		fmt.Sprintf(`{"type":"assistant","result":%q}`, strings.Repeat("a", qoderMaxStreamLineBytes+1024)),
		`{"type":"result","is_error":true,"result":"tail error"}`,
	}, "\n")
	overParsed := parseQoderOutput([]byte(overlong), false)
	if !overParsed.isError || !strings.Contains(overParsed.errDetail, "stream-json scan failed") {
		t.Fatalf("expected fail-closed scan error for >4 MiB stream line, got %+v", overParsed)
	}
}

func TestQoderRunnerIsErrorCircuitBreakerAndStdoutErrors(t *testing.T) {
	fake := newFakeCLI(t)
	r := NewQoderRunner(fake)

	tests := []struct {
		name      string
		exitCode  string
		stdout    string
		stderr    string
		wantParts []string
		denyParts []string
	}{
		{
			name:      "exit 0 single JSON is_error fails closed",
			exitCode:  "0",
			stdout:    `{"session_id":"qs-err","is_error":true,"result":"API rate limit exceeded"}`,
			wantParts: []string{"API rate limit exceeded"},
		},
		{
			name:      "exit 0 single type error object fails closed",
			exitCode:  "0",
			stdout:    `{"type":"error","error":{"message":"Not logged in"}}`,
			wantParts: []string{"Not logged in"},
		},
		{
			name:      "exit 0 single bare error object fails closed",
			exitCode:  "0",
			stdout:    `{"error":{"message":"rate limit exceeded"}}`,
			wantParts: []string{"rate limit exceeded"},
		},
		{
			name:      "exit 0 status error object fails closed",
			exitCode:  "0",
			stdout:    `{"status":"error","error":{"message":"Quota exceeded"}}`,
			wantParts: []string{"Quota exceeded"},
		},
		{
			name:     "exit 0 stream-json result is_error fails closed",
			exitCode: "0",
			stdout: `{"type":"system","session_id":"qs-s-err"}` + "\n" +
				`{"type":"result","is_error":true,"result":"Session corrupted"}`,
			wantParts: []string{"Session corrupted"},
		},
		{
			name:     "exit 0 stream-json result preserves prior error detail",
			exitCode: "0",
			stdout: `{"type":"system","session_id":"qs-s-err2"}` + "\n" +
				`{"type":"error","error":{"message":"Upstream auth failed"}}` + "\n" +
				`{"type":"result","is_error":true}`,
			wantParts: []string{"Upstream auth failed"},
		},
		{
			name:     "exit 0 stream-json prior error fails closed even if result omits is_error",
			exitCode: "0",
			stdout: `{"type":"system","session_id":"qs-s-err3"}` + "\n" +
				`{"type":"error","error":{"message":"Token expired"}}` + "\n" +
				`{"type":"result","session_id":"qs-s-err3"}`,
			wantParts: []string{"Token expired"},
		},
		{
			name:      "exit 1 empty stderr extracts plain stdout login hint",
			exitCode:  "1",
			stdout:    "Not logged in · Please run /login\n",
			wantParts: []string{"Not logged in", "Please run /login"},
		},
		{
			name:     "exit 1 empty stderr extracts plain line after system event",
			exitCode: "1",
			stdout: `{"type":"system","session_id":"qs-sys"}` + "\n" +
				"Not logged in · Please run /login\n",
			wantParts: []string{"Not logged in", "Please run /login"},
		},
		{
			name:      "exit 1 empty stderr extracts envelope result text without is_error",
			exitCode:  "1",
			stdout:    `{"type":"result","session_id":"qs-sys","result":"Fatal auth failure"}`,
			wantParts: []string{"Fatal auth failure"},
		},
		{
			name:      "exit 1 empty stderr extracts json error",
			exitCode:  "1",
			stdout:    `{"is_error":true,"error":"Unauthorized token"}`,
			wantParts: []string{"Unauthorized token"},
		},
		{
			name:      "exit 1 non-empty stderr takes precedence",
			exitCode:  "1",
			stdout:    "Not logged in · Please run /login",
			stderr:    "fatal: invalid flag",
			wantParts: []string{"fatal: invalid flag"},
			denyParts: []string{"Not logged in"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GO_WANT_HELPER_PROCESS", "1")
			t.Setenv("CR_HELPER_EXIT", tc.exitCode)
			t.Setenv("CR_HELPER_STDOUT", tc.stdout)
			t.Setenv("CR_HELPER_STDERR", tc.stderr)

			_, err := r.Run(t.Context(), protocol.RunRequest{
				WorkDir: t.TempDir(),
				Prompt:  "review",
				Timeout: 5 * time.Second,
			})
			if !errors.Is(err, ErrNonZeroExit) {
				t.Fatalf("expected ErrNonZeroExit, got %v", err)
			}
			msg := err.Error()
			if strings.ContainsAny(msg, "\r\n") {
				t.Fatalf("expected single-line error, got %q", msg)
			}
			for _, want := range tc.wantParts {
				if !strings.Contains(msg, want) {
					t.Errorf("error %q missing %q", msg, want)
				}
			}
			for _, deny := range tc.denyParts {
				if strings.Contains(msg, deny) {
					t.Errorf("error %q unexpectedly contains %q", msg, deny)
				}
			}
		})
	}
}

func TestQoderRunnerTimeoutKillsGrandchildProcessGroup(t *testing.T) {
	fake := newFakeCLI(t)
	pidFile := filepath.Join(t.TempDir(), "qoder-grandchild.pid")

	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_MODE", "spawn_grandchild")
	t.Setenv("CR_HELPER_PID_FILE", pidFile)

	r := NewQoderRunner(fake)
	done := make(chan error, 1)
	go func() {
		_, err := r.Run(t.Context(), protocol.RunRequest{
			WorkDir: t.TempDir(),
			Prompt:  "hang",
			Timeout: 1500 * time.Millisecond,
		})
		done <- err
	}()

	grandchildPID := waitForPIDFile(t, pidFile, 5*time.Second)
	err := <-done
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("expected ErrTimeout, got %v", err)
	}
	waitForPIDDead(t, grandchildPID, 5*time.Second)
}
