package reviewer

import (
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/runner"
)

func TestNewOrchestratorDefaultFactoryCachesConfiguredClaudeRunner(t *testing.T) {
	cfg := config.Default()
	keyEnvName := "DEEPSEEK" + "_API_KEY"
	cfg.Runners.Claude = config.ClaudeRunnerConfig{
		Settings:       "~/claude-settings.json",
		APIKeyEnv:      keyEnvName,
		Env:            map[string]string{"ANTHROPIC_BASE_URL": "https://api.deepseek.com/anthropic"},
		Bare:           true,
		MaxConcurrency: 3,
	}
	o := NewOrchestrator(&OrchestratorOptions{Config: &cfg})

	r1, err := o.runnerFactory("claude")
	if err != nil {
		t.Fatalf("runnerFactory(claude): %v", err)
	}
	r2, err := o.runnerFactory("CLAUDE")
	if err != nil {
		t.Fatalf("runnerFactory(CLAUDE): %v", err)
	}
	cr, ok := r1.(*runner.ClaudeRunner)
	if !ok {
		t.Fatalf("runnerFactory(claude) = %T, want *runner.ClaudeRunner", r1)
	}
	if r1 != r2 {
		t.Fatalf("runnerFactory returned distinct ClaudeRunner instances across calls")
	}
	if !cr.Options.Bare || cr.Options.MaxConcurrency != 3 ||
		cr.Options.Settings != "~/claude-settings.json" ||
		cr.Options.APIKeyEnv != keyEnvName ||
		cr.Options.Env["ANTHROPIC_BASE_URL"] != "https://api.deepseek.com/anthropic" {
		t.Fatalf("ClaudeRunner options not populated from config: %+v", cr.Options)
	}
}
