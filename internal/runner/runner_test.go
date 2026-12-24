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
	Args         []string `json:"args"`
	StdinLen     int      `json:"stdin_len"`
	StdinSHA256  string   `json:"stdin_sha256"`
	Cwd          string   `json:"cwd"`
	AddDirReads  []string `json:"add_dir_reads"`
	SchemaExists bool     `json:"schema_exists"`
	SchemaBody   string   `json:"schema_body"`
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

func makeLargePrompt(size int) (prompt, shaHex string) {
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

	prompt, _ := makeLargePrompt(600 * 1024)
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

	prompt, wantSHA := makeLargePrompt(600 * 1024)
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
	for _, want := range []string{"exec", "--skip-git-repo-check", "-s", "read-only", "-C", workDir, "--add-dir", refDir, "resume", "-m", "o3", "--json", "-o", "--output-schema", "thr-prev"} {
		if !slices.Contains(capData.Args, want) {
			t.Errorf("missing expected arg %q in %v", want, capData.Args)
		}
	}
	// Ensure sandbox flags precede "resume".
	if slices.Index(capData.Args, "-s") > slices.Index(capData.Args, "resume") {
		t.Errorf("expected -s before resume subcommand: %v", capData.Args)
	}
	if !slices.Equal(capData.AddDirReads, []string{"codex-ref"}) {
		t.Errorf("unexpected --add-dir reads: %v", capData.AddDirReads)
	}
	if !capData.SchemaExists || capData.SchemaBody != schema {
		t.Errorf("schema file mismatch: exists=%v body=%q", capData.SchemaExists, capData.SchemaBody)
	}
	if res.ResumeToken != "thr-456" {
		t.Errorf("ResumeToken = %q, want thr-456", res.ResumeToken)
	}
	if res.Tokens.InputTokens != 300 || res.Tokens.OutputTokens != 90 {
		t.Errorf("Tokens = %+v, want {300 90}", res.Tokens)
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
	if slices.Contains(capData.Args, "--output-schema") {
		t.Fatalf("unexpected --output-schema in raw markdown mode: %v", capData.Args)
	}
	if res.Output != "## Findings\n- none" {
		t.Fatalf("Output = %q", res.Output)
	}
	if res.ResumeToken != "thr-md" {
		t.Fatalf("ResumeToken = %q, want thr-md", res.ResumeToken)
	}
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
