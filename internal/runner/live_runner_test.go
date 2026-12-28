//go:build live_runner

package runner

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
)

func TestLiveAgyAndCodexReadOnlySmoke(t *testing.T) {
	cases := []struct {
		name    string
		resolve func() (string, error)
		runner  protocol.Runner
	}{
		{name: "agy", resolve: func() (string, error) { return exec.LookPath(DefaultAgyBinary) }, runner: NewAgyRunner("")},
		{name: "codex", resolve: func() (string, error) { return exec.LookPath(DefaultCodexBinary) }, runner: NewCodexRunner("")},
		{name: RunnerNameQoder, resolve: ResolveQoderBinary, runner: NewQoderRunner("")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.resolve(); err != nil {
				t.Skipf("%s binary not available in PATH: %v", tc.name, err)
			}

			repoDir := t.TempDir()
			sampleFile := filepath.Join(repoDir, "sample.txt")
			const initialContent = "hello live runner\n"
			if err := os.WriteFile(sampleFile, []byte(initialContent), 0o600); err != nil {
				t.Fatalf("write sample file: %v", err)
			}

			res, err := tc.runner.Run(t.Context(), protocol.RunRequest{
				Role:        "smoke",
				WorkDir:     repoDir,
				SandboxMode: protocol.SandboxRepoReadOnly,
				Prompt:      "Read sample.txt and reply with the exact single line OK without editing any files.",
				Timeout:     90 * time.Second,
				Ephemeral:   true,
			})
			if err != nil {
				t.Fatalf("%s live run failed: %v", tc.name, err)
			}
			if strings.TrimSpace(res.Output) == "" {
				t.Fatalf("%s live run returned empty output", tc.name)
			}

			afterBytes, err := os.ReadFile(sampleFile)
			if err != nil {
				t.Fatalf("read sample file after run: %v", err)
			}
			if string(afterBytes) != initialContent {
				t.Fatalf("sample.txt was modified by read-only runner: got %q", string(afterBytes))
			}
		})
	}
}

func TestLiveClaudeDisableToolsJSONSchemaSmoke(t *testing.T) {
	if _, err := exec.LookPath(DefaultClaudeBinary); err != nil {
		t.Skipf("claude binary not available in PATH: %v", err)
	}
	workDir := t.TempDir()
	r := NewClaudeRunner("")
	const schema = `{"type":"object","additionalProperties":false,"required":["ok"],"properties":{"ok":{"type":"boolean"}}}`
	res, err := r.Run(t.Context(), protocol.RunRequest{
		Role:         "smoke",
		WorkDir:      workDir,
		SandboxMode:  protocol.SandboxRepoReadOnly,
		Prompt:       "Respond with a JSON object containing only {\"ok\": true}. Do not call any tools.",
		JSONSchema:   schema,
		MaxTurns:     0,
		DisableTools: true,
		Timeout:      90 * time.Second,
		Ephemeral:    true,
	})
	if err != nil {
		t.Fatalf("claude disable-tools json-schema smoke failed: %v", err)
	}
	var got struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(res.JSON, &got); err != nil || !got.OK {
		t.Fatalf("unexpected structured output JSON=%q err=%v", string(res.JSON), err)
	}
}

func TestLiveClaudeMaxTurnsSmoke(t *testing.T) {
	if _, err := exec.LookPath(DefaultClaudeBinary); err != nil {
		t.Skipf("claude binary not available in PATH: %v", err)
	}
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "sample.txt"), []byte("hello from max-turns smoke\n"), 0o600); err != nil {
		t.Fatalf("write sample file: %v", err)
	}
	r := NewClaudeRunner("")
	_, err := r.Run(t.Context(), protocol.RunRequest{
		Role:        "smoke",
		WorkDir:     workDir,
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "You MUST call the Read tool on sample.txt before answering. Do not guess; read the file first, then reply with its exact content.",
		MaxTurns:    1,
		Timeout:     90 * time.Second,
		Ephemeral:   true,
	})
	if !errors.Is(err, ErrMaxTurns) {
		t.Fatalf("expected ErrMaxTurns from real claude max-turns smoke, got %v", err)
	}
}
