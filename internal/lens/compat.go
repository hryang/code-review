package lens

import (
	"fmt"
	"regexp"

	"github.com/hryang/code-review/internal/protocol"
)

// Compatibility warning codes emitted by CheckCompatibility.
const (
	CompatHardcodedScriptCall   = "hardcoded_script_call"
	CompatInteractivePromptTool = "interactive_prompt_tool"
	CompatInPlaceFileEdit       = "in_place_file_edit"
	CompatNestedSubagentSpawn   = "nested_subagent_spawn"
)

type compatRule struct {
	code    string
	pattern *regexp.Regexp
	summary string
}

var compatRules = []compatRule{
	{
		code:    CompatHardcodedScriptCall,
		pattern: regexp.MustCompile(`(?i)(?:bin/gstack-|~/\.claude/skills/[^\s"'` + "`" + `]+/bin/|\bgstack-(?:diff-scope|config|review-read|telemetry-log|skill-load|skill-start|skill-contract|review-log|review-precision|gate-diff|codex-probe|approval-classes|decision-search|pregate)\b)`),
		summary: "references hardcoded helper script path or private runtime binary",
	},
	{
		code:    CompatInteractivePromptTool,
		pattern: regexp.MustCompile(`(?i)(?:\bAskUserQuestion\b|\bask the user\b|\bask user\b|\bwait for user confirmation\b)`),
		summary: "contains interactive user-prompting instructions that may stall headless runs",
	},
	{
		code:    CompatInPlaceFileEdit,
		pattern: regexp.MustCompile(`(?i)(?:\bAUTO-FIX(?:ED)?\b|\bedit files in place\b|\bapply fixes directly\b|\bmodify files directly\b)`),
		summary: "instructs in-place file edits incompatible with read-only review sandboxes",
	},
	{
		code:    CompatNestedSubagentSpawn,
		pattern: regexp.MustCompile(`(?i)(?:\bspawn\b[^\n.]{0,60}\bsub-?agents?\b|\bparallel sub-?agents?\b|\bsub-?agents?\b[^\n.]{0,40}\bparallel\b|\bdispatch\b[^\n.]{0,40}\bsub-?agents?\b)`),
		summary: "requests spawning nested sub-agents inside an already isolated lens runner",
	},
}

// CheckCompatibility statically scans SKILL.md content for patterns that conflict
// with headless read-only Review Lens execution. Warnings are non-blocking.
func CheckCompatibility(skillContent string) []protocol.CompatibilityWarning {
	warnings := make([]protocol.CompatibilityWarning, 0)
	if skillContent == "" {
		return warnings
	}

	for _, rule := range compatRules {
		match := rule.pattern.FindString(skillContent)
		if match == "" {
			continue
		}
		warnings = append(warnings, protocol.CompatibilityWarning{
			Code:    rule.code,
			Message: fmt.Sprintf("%s (matched %q); runtime <cr_execution_override> mitigates this, or remove \"skill:\" to use the built-in vendored baseline", rule.summary, match),
		})
	}
	return warnings
}
