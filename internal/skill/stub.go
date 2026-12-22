package skill

import "strings"

// DefaultName is the default skill name installed by cr skill setup.
const DefaultName = "cr"

// OwnershipMarker identifies SKILL.md files managed by cr skill setup.
const OwnershipMarker = "<!-- managed-by: cr skill setup -->"

// StubContent is the canonical thin, version-decoupled SKILL.md stub.
// A unit test verifies byte-for-byte parity with skills/cr/SKILL.md.
const StubContent = "---\n" +
	"name: cr\n" +
	"description: Run multi-lens, multi-round iterative local code review using the cr CLI. Trigger when the user invokes /cr or asks for a thorough pre-commit, PR, or working-tree code review that converges to approval.\n" +
	"---\n" +
	"\n" +
	"<!-- managed-by: cr skill setup -->\n" +
	"\n" +
	"# cr — Multi-Round Local Code Review\n" +
	"\n" +
	"This is a thin, version-decoupled stub skill. All authoritative flags, JSON schemas, and status rules come directly from the installed `cr` binary.\n" +
	"\n" +
	"## Pre-Flight Check\n" +
	"\n" +
	"1. Run `cr guide` (or `cr guide --json`) before doing anything else to inspect the current binary's contract.\n" +
	"2. If `cr` is not found on `PATH` (command not found), **stop immediately**. Show the user a single-line install command such as:\n" +
	"   `go install github.com/hryang/code-review/cmd/cr@latest`\n" +
	"3. **Never** fabricate a free-text code review as a substitute when `cr` is missing or fails to launch.\n" +
	"\n" +
	"## Review Loop\n" +
	"\n" +
	"Follow the workflow returned by `cr guide`:\n" +
	"\n" +
	"1. Start a session with `cr start --json`.\n" +
	"2. Inspect the exit code and JSON output:\n" +
	"   - `0` (`APPROVED`): stop and summarize the outcome.\n" +
	"   - `10` (`CHANGES_REQUESTED`): address each open or partial blocking Finding by fixing and verifying in the workspace, or rebutting with concrete repo evidence, then submit your response with `cr reply --json` and repeat.\n" +
	"   - `20` (`ESCALATED`): stop immediately and ask a human to resolve the escalated Finding with `cr resolve`.\n" +
	"   - `1` (`RUNTIME_ERROR`): report the error and stop.\n" +
	"\n" +
	"## Learning & Precedents (`cr learn`)\n" +
	"\n" +
	"- Humans manage local staging rules with `cr learn` (PR mining), `cr learn list`, `cr learn accept`, `cr learn reject`, and `cr learn rm`.\n" +
	"- When `warnings` includes `unpromoted_precedents`, treat it as a non-blocking reminder for humans to codify those rules into linters or Git-tracked canonical docs (`CODING_STANDARDS.md`, `GLOSSARY.md`, `docs/adr/`). **Author Agents code strictly against Git-tracked canonical docs and linters, never against local staging precedents under `~/.cr/`.**\n"

// StubContentForName returns the canonical SKILL.md content for the given skill name.
// For DefaultName it matches skills/cr/SKILL.md byte-for-byte; for custom aliases it
// updates only the YAML frontmatter name field to match the installed directory name.
func StubContentForName(name string) string {
	if name == "" || name == DefaultName {
		return StubContent
	}
	return strings.Replace(StubContent, "name: "+DefaultName+"\n", "name: "+name+"\n", 1)
}
