package lens

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
)

func TestClaudeSkillsDiscoveryPrecedence(t *testing.T) {
	roots := []struct {
		base   string
		subdir string
		source protocol.LensResolvedSource
	}{
		{base: "repo", subdir: ".agents/skills", source: protocol.LensResolvedRepo},
		{base: "repo", subdir: ".claude/skills", source: protocol.LensResolvedRepo},
		{base: "repo", subdir: ".qoder/skills", source: protocol.LensResolvedRepo},
		{base: "home", subdir: ".agents/skills", source: protocol.LensResolvedExternal},
		{base: "home", subdir: ".claude/skills", source: protocol.LensResolvedExternal},
		{base: "home", subdir: ".qoder/skills", source: protocol.LensResolvedExternal},
	}
	for cut := range roots {
		t.Run(fmt.Sprintf("winner_is_%s_%s", roots[cut].base, roots[cut].subdir), func(t *testing.T) {
			repoRoot := t.TempDir()
			homeDir := t.TempDir()
			wantOrigin := ""
			for i := cut; i < len(roots); i++ {
				base := repoRoot
				if roots[i].base == "home" {
					base = homeDir
				}
				dir := filepath.Join(base, filepath.FromSlash(roots[i].subdir), "shared-skill")
				writeTestFile(t, filepath.Join(dir, "SKILL.md"), fmt.Sprintf("---\nname: shared-skill\n---\nMARKER_%d\n", i))
				if i == cut {
					wantOrigin = filepath.Join(dir, "SKILL.md")
				}
			}
			cfg := config.Default()
			spec := cfg.Lenses["spec"]
			spec.Skill = "shared-skill"
			cfg.Lenses["spec"] = spec

			lenses, err := ResolveAll(repoRoot, homeDir, t.TempDir(), &cfg)
			if err != nil {
				t.Fatalf("ResolveAll: %v", err)
			}
			got := indexByID(lenses)["spec"]
			if got.OriginPath != wantOrigin {
				t.Fatalf("spec origin = %q, want %q", got.OriginPath, wantOrigin)
			}
			if got.ResolvedSource != roots[cut].source {
				t.Fatalf("spec source = %q, want %q", got.ResolvedSource, roots[cut].source)
			}
		})
	}

	t.Run("missing skill error lists claude paths", func(t *testing.T) {
		cfg := config.Default()
		spec := cfg.Lenses["spec"]
		spec.Skill = "missing-claude-skill"
		cfg.Lenses["spec"] = spec
		_, err := ResolveAll(t.TempDir(), t.TempDir(), t.TempDir(), &cfg)
		if err == nil {
			t.Fatal("expected missing skill error")
		}
		for _, needle := range []string{".claude/skills/missing-claude-skill/SKILL.md", "~/.claude/skills/missing-claude-skill/SKILL.md"} {
			if !strings.Contains(err.Error(), needle) {
				t.Errorf("error %q missing %q", err.Error(), needle)
			}
		}
	})
}
