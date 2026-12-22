package reviewer

import (
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/lens"
)

func TestBuildLensPromptExecutionOverride(t *testing.T) {
	forbiddenTools := []string{
		"ask_question",
		"AskUserQuestion",
		"invoke_subagent",
		"define_subagent",
		"run_workflow",
	}

	t.Run("appends override strictly after closing lens instructions tag", func(t *testing.T) {
		prompt := BuildLensPrompt(&LensPromptInput{
			Lens: &lens.ResolvedLens{
				ID:           "standards",
				AxisFocus:    "standards",
				SkillContent: "# External Skill\nAsk the user before proceeding.",
			},
			Context: &RepoContextSummary{
				BaseRef: "origin/main",
			},
		})

		lensCloseIdx := strings.Index(prompt, "</cr_lens_instructions>")
		if lensCloseIdx < 0 {
			t.Fatalf("expected </cr_lens_instructions> in prompt:\n%s", prompt)
		}
		overrideOpenIdx := strings.Index(prompt, "<cr_execution_override>")
		if overrideOpenIdx <= lensCloseIdx {
			t.Fatalf("expected <cr_execution_override> (idx=%d) strictly after </cr_lens_instructions> (idx=%d)",
				overrideOpenIdx, lensCloseIdx)
		}
		overrideCloseIdx := strings.Index(prompt, "</cr_execution_override>")
		if overrideCloseIdx <= overrideOpenIdx {
			t.Fatalf("expected </cr_execution_override> after <cr_execution_override>")
		}

		overrideBlock := prompt[overrideOpenIdx:overrideCloseIdx]
		for _, tool := range forbiddenTools {
			if !strings.Contains(overrideBlock, tool) {
				t.Errorf("override block missing forbidden tool %q:\n%s", tool, overrideBlock)
			}
		}
	})

	t.Run("appends override even when SkillContent is empty", func(t *testing.T) {
		prompt := BuildLensPrompt(&LensPromptInput{
			Lens: &lens.ResolvedLens{
				ID:        "correctness",
				AxisFocus: "correctness",
			},
		})

		if strings.Contains(prompt, "</cr_lens_instructions>") {
			t.Fatalf("did not expect </cr_lens_instructions> when SkillContent is empty")
		}
		if !strings.Contains(prompt, "<cr_execution_override>") || !strings.Contains(prompt, "</cr_execution_override>") {
			t.Fatalf("expected <cr_execution_override> closing block even without SkillContent:\n%s", prompt)
		}
		for _, tool := range forbiddenTools {
			if !strings.Contains(prompt, tool) {
				t.Errorf("prompt missing forbidden tool %q", tool)
			}
		}
	})

	t.Run("emits skill_dir and companion_dirs for custom command plus skill", func(t *testing.T) {
		prompt := BuildLensPrompt(&LensPromptInput{
			Lens: &lens.ResolvedLens{
				ID:            "custom_combo",
				Command:       []string{"custom-cli", "-p"},
				ExternalDir:   "/tmp/skills/review",
				CompanionDirs: []string{"/tmp/skills/companion"},
				SkillContent:  "# Custom Skill\nInspect carefully.",
			},
		})

		if !strings.Contains(prompt, "skill_dir: /tmp/skills/review") {
			t.Errorf("expected skill_dir in prompt:\n%s", prompt)
		}
		if !strings.Contains(prompt, "companion_dirs: /tmp/skills/companion") {
			t.Errorf("expected companion_dirs in prompt:\n%s", prompt)
		}
		if !strings.Contains(prompt, "<cr_lens_instructions>") || !strings.Contains(prompt, "<cr_execution_override>") {
			t.Errorf("expected both lens instructions and execution override:\n%s", prompt)
		}
	})
}
