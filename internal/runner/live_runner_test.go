//go:build live_runner

package runner

import (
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
		name   string
		binary string
		runner protocol.Runner
	}{
		{name: "agy", binary: DefaultAgyBinary, runner: NewAgyRunner("")},
		{name: "codex", binary: DefaultCodexBinary, runner: NewCodexRunner("")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := exec.LookPath(tc.binary); err != nil {
				t.Skipf("%s binary not available in PATH: %v", tc.binary, err)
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
