package lens

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
)

func TestResolveAllCustomLensesInheritModelsTiers(t *testing.T) {
	repoRoot := t.TempDir()
	homeDir := t.TempDir()
	crHome := t.TempDir()

	writeTestFile(t, filepath.Join(crHome, "lenses", "custom.md"), "# Custom Lens\nCheck invariants.\n")
	writeTestFile(t, filepath.Join(crHome, "lenses", "custom_model.md"), "---\nmodel: deepseek-reasoner\n---\n# Custom Model Lens\n")
	writeTestFile(t, filepath.Join(crHome, "lenses", "custom_runner.md"), "---\nrunner: codex\n---\n# Custom Runner Lens\n")
	writeTestFile(t, filepath.Join(crHome, "lenses", "architecture.md"), "# Architecture Override\n")
	writeTestFile(t, filepath.Join(crHome, "config.yaml"), `
models:
  heavy:
    runner: claude
    model: deepseek-reasoner
  light:
    runner: claude
    model: deepseek-chat
`)

	t.Setenv("CR_CONFIG", "")
	cfg, err := config.Load(config.LoadOptions{CRHome: crHome})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	lenses, err := ResolveAll(repoRoot, homeDir, crHome, &cfg)
	if err != nil {
		t.Fatalf("ResolveAll() error = %v", err)
	}
	byID := indexByID(lenses)

	if got := byID["custom"]; got.Runner != "claude" || got.Model != "deepseek-chat" {
		t.Errorf("custom runner/model = %q/%q, want claude/deepseek-chat", got.Runner, got.Model)
	}
	if got := byID["custom_model"]; got.Runner != "claude" || got.Model != "deepseek-reasoner" {
		t.Errorf("custom_model runner/model = %q/%q, want claude/deepseek-reasoner", got.Runner, got.Model)
	}
	if got := byID["custom_runner"]; got.Runner != "codex" || got.Model != "" {
		t.Errorf("custom_runner runner/model = %q/%q, want codex/\"\"", got.Runner, got.Model)
	}
	if got := byID["architecture"]; got.Runner != "claude" || got.Model != "deepseek-reasoner" {
		t.Errorf("architecture runner/model = %q/%q, want claude/deepseek-reasoner", got.Runner, got.Model)
	}
}

func TestResolveAllRejectsHeavyFrontmatterSmallContextWindow(t *testing.T) {
	repoRoot := t.TempDir()
	homeDir := t.TempDir()
	crHome := t.TempDir()
	writeTestFile(t, filepath.Join(crHome, "lenses", "architecture.md"), "---\nmodel: gpt-3.5-turbo\n---\n# Architecture\n")
	cfg := config.Default()
	_, err := ResolveAll(repoRoot, homeDir, crHome, &cfg)
	if err == nil {
		t.Fatal("expected heavy frontmatter <64k rejection")
	}
	for _, needle := range []string{"architecture", "gpt-3.5-turbo", "< 64k", "16384"} {
		if !strings.Contains(err.Error(), needle) {
			t.Errorf("error %q missing %q", err.Error(), needle)
		}
	}
}
