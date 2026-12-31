package runner

import "testing"

func TestResolveModelContextWindow(t *testing.T) {
	tests := []struct {
		runner string
		model  string
		want   int
	}{
		{runner: "agy", model: "gemini-4-carbon-high", want: 1000000},
		{runner: "agy", model: "gemini-helium-high", want: 1000000},
		{runner: "claude", model: "claude-sonnet-4-5", want: 200000},
		{runner: "claude", model: "claude-opus-4-1", want: 200000},
		{runner: "codex", model: "gpt-4.1", want: 200000},
		{runner: "codex", model: "gpt-5", want: 200000},
		{runner: "codex", model: "gpt-6.2-sol", want: 200000},
		{runner: "codex", model: "gpt-6.3-astra", want: 200000},
		{runner: "codex", model: "o3-mini", want: 200000},
		{runner: "codex", model: "o4-mini", want: 200000},
		{runner: "claude", model: "deepseek-chat", want: 131072},
		{runner: "claude", model: "deepseek-reasoner", want: 131072},
		{runner: "claude", model: "deepseek-v4.1-flash", want: 131072},
		{runner: "claude", model: "deepseek-v4.1-pro-1214", want: 131072},
		{runner: "claude", model: "custom-private-model", want: 131072},
		{runner: "claude", model: "custom-32k", want: 32768},
		{runner: "claude", model: "my-model-64k", want: 65536},
		{runner: "claude", model: "My-Model-64K", want: 65536},
		{runner: "claude", model: "foo-16k", want: 16384},
		{runner: "claude", model: "bar-4k", want: 4096},
		{runner: "claude", model: "baz-8k", want: 8192},
		{runner: "codex", model: "gpt-3.5-turbo", want: 16384},
		{runner: "codex", model: "gpt-4-0613", want: 8192},
		{runner: "codex", model: "gpt-4-32k", want: 32768},
		{runner: "claude", model: "foo32k", want: 131072},
		{runner: "claude", model: "claude-sonnet-4-5-64k", want: 65536},
		{runner: "agy", model: "gemini-4-carbon-64k", want: 65536},
		{runner: "claude", model: "opus", want: 200000},
		{runner: "claude", model: "sonnet", want: 200000},
		{runner: "claude", model: "haiku", want: 200000},
		{runner: "claude", model: "opusplan", want: 200000},
		{runner: "claude", model: "opus[1m]", want: 1000000},
		{runner: "claude", model: "sonnet[1m]", want: 1000000},
		{runner: "claude", model: "claude-sonnet-4-5[1m]", want: 1000000},
	}

	for _, tc := range tests {
		t.Run(tc.model, func(t *testing.T) {
			if got := ResolveModelContextWindow(tc.runner, tc.model); got != tc.want {
				t.Fatalf("ResolveModelContextWindow(%q, %q) = %d, want %d", tc.runner, tc.model, got, tc.want)
			}
		})
	}
}
