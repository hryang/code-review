package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func loadModelsConfig(t *testing.T, yaml string) Config {
	t.Helper()
	t.Setenv("CR_CONFIG", "")
	crHome := t.TempDir()
	writeTestFile(t, filepath.Join(crHome, "config.yaml"), yaml)
	cfg, err := Load(LoadOptions{CRHome: crHome})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

func TestModelsLightRoutesLightLensesOnly(t *testing.T) {
	cfg := loadModelsConfig(t, `
models:
  light:
    runner: claude
    model: deepseek-chat
`)

	if cfg.Models.Light.Runner != "claude" || cfg.Models.Light.Model != "deepseek-chat" {
		t.Fatalf("Models.Light = %+v, want claude/deepseek-chat", cfg.Models.Light)
	}
	for _, id := range []string{"spec", "standards", "correctness", "simplification", "verification", "security"} {
		l := cfg.Lenses[id]
		if l.Runner != "claude" || l.Model != "deepseek-chat" {
			t.Errorf("lenses.%s runner/model = %q/%q, want claude/deepseek-chat", id, l.Runner, l.Model)
		}
		if l.ModelExplicit {
			t.Errorf("lenses.%s.ModelExplicit = true, want false (inherited from models.light)", id)
		}
	}
	arch := cfg.Lenses["architecture"]
	if arch.Runner != "agy" || arch.Model != DefaultArchitectureModel {
		t.Errorf("architecture runner/model = %q/%q, want agy/%q", arch.Runner, arch.Model, DefaultArchitectureModel)
	}
	if cfg.LeadReviewer.Runner != "agy" || cfg.LeadReviewer.Model != DefaultLeadModel || cfg.LeadReviewer.ModelExplicit {
		t.Errorf("LeadReviewer = %+v, want untouched agy/%q dynamic default", cfg.LeadReviewer, DefaultLeadModel)
	}
}

func TestModelsLightRunnerOnlyClearsAgyDefaultModel(t *testing.T) {
	cfg := loadModelsConfig(t, "models:\n  light:\n    runner: codex\n")
	for _, id := range []string{"spec", "standards", "correctness", "simplification", "verification", "security"} {
		l := cfg.Lenses[id]
		if l.Runner != "codex" || l.Model != "" {
			t.Errorf("lenses.%s runner/model = %q/%q, want codex/\"\"", id, l.Runner, l.Model)
		}
	}
	if arch := cfg.Lenses["architecture"]; arch.Runner != "agy" || arch.Model != DefaultArchitectureModel {
		t.Errorf("architecture = %+v, want untouched agy/%s", arch, DefaultArchitectureModel)
	}
}

func TestModelsPricingOverrideParsesFromYAML(t *testing.T) {
	cfg := loadModelsConfig(t, `
models:
  heavy:
    runner: agy
    model: gemini-4-carbon-high
    pricing:
      input_per_1m: 3.00
      cache_read_per_1m: 0.30
      cache_write_per_1m: 3.75
      output_per_1m: 15.00
`)
	p := cfg.Models.Heavy.Pricing
	if p == nil {
		t.Fatal("Models.Heavy.Pricing = nil, want parsed override")
	}
	if p.InputPer1M != 3.00 || p.CacheReadPer1M != 0.30 || p.CacheWritePer1M != 3.75 || p.OutputPer1M != 15.00 {
		t.Fatalf("Models.Heavy.Pricing = %+v, want 3.00/0.30/3.75/15.00", *p)
	}
	if errs := cfg.Validate(); len(errs) != 0 {
		t.Fatalf("Validate() errors = %v, want none", errs)
	}
}

func TestModelsHeavyRoutesArchitectureAndLeadReviewer(t *testing.T) {
	cfg := loadModelsConfig(t, `
models:
  heavy:
    runner: claude
    model: deepseek-reasoner
`)

	if cfg.Models.Heavy.Runner != "claude" || cfg.Models.Heavy.Model != "deepseek-reasoner" {
		t.Fatalf("Models.Heavy = %+v, want claude/deepseek-reasoner", cfg.Models.Heavy)
	}
	arch := cfg.Lenses["architecture"]
	if arch.Runner != "claude" || arch.Model != "deepseek-reasoner" {
		t.Errorf("architecture runner/model = %q/%q, want claude/deepseek-reasoner", arch.Runner, arch.Model)
	}
	if cfg.LeadReviewer.Runner != "claude" || cfg.LeadReviewer.Model != "deepseek-reasoner" {
		t.Errorf("LeadReviewer = %+v, want claude/deepseek-reasoner", cfg.LeadReviewer)
	}
	spec := cfg.Lenses["spec"]
	if spec.Runner != "agy" || spec.Model != DefaultLensModel {
		t.Errorf("spec runner/model = %q/%q, want agy/%q", spec.Runner, spec.Model, DefaultLensModel)
	}
}

func TestModelsRoutingPriorityAndTierOverride(t *testing.T) {
	cfg := loadModelsConfig(t, `
models:
  heavy:
    runner: claude
    model: deepseek-reasoner
  light:
    runner: claude
    model: deepseek-chat
lead_reviewer:
  runner: codex
  model: o3
lenses:
  spec:
    model: deepseek-reasoner
  security:
    tier: heavy
  correctness:
    runner: codex
  simplification:
    runner: codex
    model: o3-mini
`)

	if cfg.LeadReviewer.Runner != "codex" || cfg.LeadReviewer.Model != "o3" || !cfg.LeadReviewer.ModelExplicit {
		t.Errorf("LeadReviewer = %+v, want explicit codex/o3", cfg.LeadReviewer)
	}
	spec := cfg.Lenses["spec"]
	if spec.Runner != "claude" || spec.Model != "deepseek-reasoner" || !spec.ModelExplicit {
		t.Errorf("spec = %+v, want claude/deepseek-reasoner (explicit model, tier runner)", spec)
	}
	security := cfg.Lenses["security"]
	if security.Runner != "claude" || security.Model != "deepseek-reasoner" {
		t.Errorf("security = %+v, want claude/deepseek-reasoner via tier heavy", security)
	}
	correctness := cfg.Lenses["correctness"]
	if correctness.Runner != "codex" || correctness.Model != "" {
		t.Errorf("correctness runner/model = %q/%q, want codex/empty (explicit runner clears model)", correctness.Runner, correctness.Model)
	}
	simplification := cfg.Lenses["simplification"]
	if simplification.Runner != "codex" || simplification.Model != "o3-mini" {
		t.Errorf("simplification runner/model = %q/%q, want codex/o3-mini", simplification.Runner, simplification.Model)
	}
}

func TestModelsTierValidation(t *testing.T) {
	cfg := loadModelsConfig(t, `
lenses:
  spec:
    tier: medium
`)
	errs := cfg.Validate()
	if !containsSubstring(errs, "lenses.spec.tier") {
		t.Fatalf("Validate() errors = %v, want lenses.spec.tier invalid", errs)
	}
}

func TestValidateRejectsHeavyRolesWithSmallContextWindow(t *testing.T) {
	tests := []struct {
		name       string
		yaml       string
		wantRoles  []string
		wantModel  string
		wantWindow string
	}{
		{
			name:       "models.heavy routes small window to lead reviewer and architecture",
			yaml:       "models:\n  heavy:\n    runner: claude\n    model: gpt-3.5-turbo\n",
			wantRoles:  []string{"models.heavy", "lead_reviewer", "lenses.architecture"},
			wantModel:  "gpt-3.5-turbo",
			wantWindow: "16384",
		},
		{
			name:       "models.heavy custom 32k suffix",
			yaml:       "models:\n  heavy:\n    runner: claude\n    model: custom-32k\n",
			wantRoles:  []string{"models.heavy", "lead_reviewer", "lenses.architecture"},
			wantModel:  "custom-32k",
			wantWindow: "32768",
		},
		{
			name:       "explicit lead_reviewer small model",
			yaml:       "lead_reviewer:\n  model: gpt-4-32k\n",
			wantRoles:  []string{"lead_reviewer"},
			wantModel:  "gpt-4-32k",
			wantWindow: "32768",
		},
		{
			name:       "explicit architecture small model",
			yaml:       "lenses:\n  architecture:\n    model: gpt-4-0613\n",
			wantRoles:  []string{"lenses.architecture"},
			wantModel:  "gpt-4-0613",
			wantWindow: "8192",
		},
		{
			name:       "tier heavy lens small model",
			yaml:       "lenses:\n  security:\n    tier: heavy\n    model: gpt-3.5-turbo\n",
			wantRoles:  []string{"lenses.security"},
			wantModel:  "gpt-3.5-turbo",
			wantWindow: "16384",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadModelsConfig(t, tc.yaml)
			errs := cfg.Validate()
			for _, role := range tc.wantRoles {
				found := false
				for _, err := range errs {
					if strings.Contains(err, role) && strings.Contains(err, tc.wantModel) && strings.Contains(err, tc.wantWindow) && strings.Contains(err, "< 64k") {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("Validate() errors = %v, want error for role %q naming model %q and window %s (< 64k)", errs, role, tc.wantModel, tc.wantWindow)
				}
			}
		})
	}
}

func TestValidateAllowsHeavyRoleAt64kOrAboveAndSkipsCommandLens(t *testing.T) {
	t.Run("64k model is allowed for heavy", func(t *testing.T) {
		cfg := loadModelsConfig(t, "models:\n  heavy:\n    runner: claude\n    model: custom-64k\n")
		if errs := cfg.Validate(); len(errs) != 0 {
			t.Fatalf("Validate() errors = %v, want none for 64k heavy model", errs)
		}
	})

	t.Run("unknown model conservatively 128k is allowed", func(t *testing.T) {
		cfg := loadModelsConfig(t, "models:\n  heavy:\n    runner: claude\n    model: custom-private\n")
		if errs := cfg.Validate(); len(errs) != 0 {
			t.Fatalf("Validate() errors = %v, want none for unknown 128k fallback", errs)
		}
	})

	t.Run("native command lens tier heavy is exempt", func(t *testing.T) {
		cfg := loadModelsConfig(t, "lenses:\n  security:\n    tier: heavy\n    command: [\"custom\", \"review\"]\n    model: gpt-3.5-turbo\n")
		for _, err := range cfg.Validate() {
			if strings.Contains(err, "lenses.security") && strings.Contains(err, "64k") {
				t.Fatalf("Validate() errors = %v, native command lens must be exempt", cfg.Validate())
			}
		}
	})

	t.Run("direct config mutation without Load still validates models.heavy", func(t *testing.T) {
		cfg := Default()
		cfg.Models.Heavy.Model = "gpt-3.5-turbo"
		errs := cfg.Validate()
		if !containsSubstring(errs, "models.heavy") || !containsSubstring(errs, "gpt-3.5-turbo") || !containsSubstring(errs, "< 64k") {
			t.Fatalf("Validate() errors = %v, want models.heavy small-window rejection", errs)
		}
	})
}

func containsSubstring(items []string, sub string) bool {
	for _, item := range items {
		if strings.Contains(item, sub) {
			return true
		}
	}
	return false
}

func TestModelsHeavyAgyPreservesLeadDynamicAndTierInheritance(t *testing.T) {
	cfg := loadModelsConfig(t, `
models:
  heavy:
    runner: agy
    model: gemini-4-neon-high
lenses:
  security:
    tier: heavy
    runner: agy
`)
	if cfg.LeadReviewer.Runner != "agy" || cfg.LeadReviewer.Model != "gemini-4-neon-high" {
		t.Fatalf("LeadReviewer = %+v, want agy/gemini-4-neon-high", cfg.LeadReviewer)
	}
	if cfg.LeadReviewer.ModelExplicit {
		t.Fatalf("Models.Heavy must not lock LeadReviewer.ModelExplicit when lead_reviewer is not explicitly configured")
	}
	sec := cfg.Lenses["security"]
	if sec.Runner != "agy" || sec.Model != "gemini-4-neon-high" || !sec.ConfigModelExplicit {
		t.Fatalf("security tier-heavy explicit-runner inheritance = %+v, want agy/gemini-4-neon-high authorized", sec)
	}
}
