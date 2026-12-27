package config

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/runner"
)

func TestRunnersClaudeConfigDefaultsAndMerge(t *testing.T) {
	if got := Default().Runners.Claude.MaxConcurrency; got != runner.DefaultClaudeMaxConcurrency {
		t.Fatalf("default runners.claude.max_concurrency = %d, want %d", got, runner.DefaultClaudeMaxConcurrency)
	}

	cfg := loadModelsConfig(t, `
runners:
  claude:
    settings: ~/claude-settings.json
    api_key_env: DEEPSEEK_API_KEY
    env:
      ANTHROPIC_BASE_URL: https://api.deepseek.com/anthropic
    bare: true
    max_concurrency: 3
`)
	claudeCfg := cfg.Runners.Claude
	if claudeCfg.Settings != "~/claude-settings.json" ||
		claudeCfg.APIKeyEnv != "DEEPSEEK_API_KEY" ||
		claudeCfg.Env["ANTHROPIC_BASE_URL"] != "https://api.deepseek.com/anthropic" ||
		!claudeCfg.Bare ||
		claudeCfg.MaxConcurrency != 3 {
		t.Fatalf("runners.claude = %+v, want parsed fields", claudeCfg)
	}
	opts := claudeCfg.ClaudeOptions()
	if opts.Settings != claudeCfg.Settings || opts.APIKeyEnv != claudeCfg.APIKeyEnv ||
		opts.Env["ANTHROPIC_BASE_URL"] != "https://api.deepseek.com/anthropic" ||
		!opts.Bare || opts.MaxConcurrency != 3 {
		t.Fatalf("ClaudeOptions() = %+v, want fields mirrored", opts)
	}
	if errs := cfg.Validate(); len(errs) != 0 {
		t.Fatalf("Validate() errors = %v, want none", errs)
	}

	unlimited := loadModelsConfig(t, "runners:\n  claude:\n    max_concurrency: 0\n")
	if unlimited.Runners.Claude.MaxConcurrency != 0 {
		t.Fatalf("explicit max_concurrency: 0 = %d, want 0", unlimited.Runners.Claude.MaxConcurrency)
	}
	if errs := unlimited.Validate(); len(errs) != 0 {
		t.Fatalf("Validate() errors = %v, want none for unlimited concurrency", errs)
	}
}

func TestRunnersClaudeConfigRejectsNegativeConcurrencyAndUnknownField(t *testing.T) {
	cfg := loadModelsConfig(t, "runners:\n  claude:\n    max_concurrency: -1\n")
	errs := cfg.Validate()
	found := false
	for _, err := range errs {
		if strings.Contains(err, "runners.claude.max_concurrency") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("Validate() errors = %v, want runners.claude.max_concurrency rejection", errs)
	}

	crHome := t.TempDir()
	writeTestFile(t, filepath.Join(crHome, "config.yaml"), "runners:\n  claude:\n    typo_field: true\n")
	if _, err := Load(LoadOptions{CRHome: crHome}); err == nil {
		t.Fatal("expected Load error for unknown runners.claude field")
	}
}
