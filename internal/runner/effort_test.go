package runner

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
)

func TestCodexRunnerEffortTranslation(t *testing.T) {
	tests := []struct {
		name       string
		effort     protocol.ReasoningEffort
		wantEffort string
	}{
		{name: "none", effort: protocol.ReasoningEffortNone, wantEffort: `model_reasoning_effort="low"`},
		{name: "medium", effort: protocol.ReasoningEffortMedium, wantEffort: `model_reasoning_effort="medium"`},
		{name: "high", effort: protocol.ReasoningEffortHigh, wantEffort: `model_reasoning_effort="high"`},
		{name: "xhigh", effort: protocol.ReasoningEffortXHigh, wantEffort: `model_reasoning_effort="xhigh"`},
		{name: "empty", effort: "", wantEffort: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeCLI(t)
			capturePath := filepath.Join(t.TempDir(), "capture.json")
			t.Setenv("GO_WANT_HELPER_PROCESS", "1")
			t.Setenv("CR_HELPER_CAPTURE", capturePath)
			t.Setenv("CR_HELPER_STDOUT", `{"type":"thread.started","thread_id":"thr-eff"}`)

			r := NewCodexRunner(fake)
			if _, err := r.Run(t.Context(), protocol.RunRequest{
				WorkDir:     t.TempDir(),
				SandboxMode: protocol.SandboxRepoReadOnly,
				Prompt:      "check",
				Effort:      tc.effort,
				Timeout:     10 * time.Second,
			}); err != nil {
				t.Fatalf("CodexRunner.Run: %v", err)
			}
			args := readCapture(t, capturePath).Args
			if tc.wantEffort == "" {
				for i := range len(args) - 1 {
					if args[i] == "-c" && strings.HasPrefix(args[i+1], "model_reasoning_effort") {
						t.Fatalf("args must omit reasoning effort override: %v", args)
					}
				}
				return
			}
			if !hasArgPair(args, "-c", tc.wantEffort) {
				t.Errorf("missing -c %s in args %v", tc.wantEffort, args)
			}
		})
	}
}

func TestQoderRunnerIgnoresEffort(t *testing.T) {
	fake := newFakeCLI(t)
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_CAPTURE", capturePath)
	t.Setenv("CR_HELPER_STDOUT", `{"session_id":"qs-eff","is_error":false,"result":"ok"}`)

	r := NewQoderRunner(fake)
	if _, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "check",
		Effort:      protocol.ReasoningEffortHigh,
		Timeout:     10 * time.Second,
	}); err != nil {
		t.Fatalf("QoderRunner.Run: %v", err)
	}
	args := readCapture(t, capturePath).Args
	if slices.Contains(args, "--effort") || slices.Contains(args, "--thinking") {
		t.Fatalf("qoder args must not include effort/thinking flags: %v", args)
	}
}

func TestAgyRunnerEffortTranslation(t *testing.T) {
	tests := []struct {
		name       string
		effort     protocol.ReasoningEffort
		model      string
		wantEffort string
	}{
		{name: "none", effort: protocol.ReasoningEffortNone, model: "gemini-helium-high", wantEffort: "none"},
		{name: "medium with matching model suffix", effort: protocol.ReasoningEffortMedium, model: "gemini-4-carbon-medium", wantEffort: "medium"},
		{name: "medium without suffix", effort: protocol.ReasoningEffortMedium, model: "gemini-4-carbon", wantEffort: "medium"},
		{name: "medium skipped when model pins high", effort: protocol.ReasoningEffortMedium, model: "gemini-helium-high", wantEffort: ""},
		{name: "high", effort: protocol.ReasoningEffortHigh, model: "gemini-4-carbon-high", wantEffort: "high"},
		{name: "xhigh", effort: protocol.ReasoningEffortXHigh, model: "gemini-4-carbon", wantEffort: "xhigh"},
		{name: "empty", effort: "", model: "gemini-helium-high", wantEffort: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeCLI(t)
			capturePath := filepath.Join(t.TempDir(), "capture.json")
			t.Setenv("GO_WANT_HELPER_PROCESS", "1")
			t.Setenv("CR_HELPER_CAPTURE", capturePath)
			t.Setenv("CR_HELPER_STDOUT", `{"conversation_id":"conv-eff","result":"ok","usage":{"input_tokens":10,"output_tokens":5}}`)

			r := NewAgyRunner(fake)
			if _, err := r.Run(t.Context(), protocol.RunRequest{
				WorkDir:     t.TempDir(),
				SandboxMode: protocol.SandboxRepoReadOnly,
				Prompt:      "check",
				Model:       tc.model,
				Effort:      tc.effort,
				Timeout:     10 * time.Second,
			}); err != nil {
				t.Fatalf("AgyRunner.Run: %v", err)
			}
			args := readCapture(t, capturePath).Args
			if tc.wantEffort == "" {
				if slices.Contains(args, "--effort") {
					t.Fatalf("args must omit --effort: %v", args)
				}
				return
			}
			if !hasArgPair(args, "--effort", tc.wantEffort) {
				t.Errorf("missing --effort %s in args %v", tc.wantEffort, args)
			}
		})
	}
}
