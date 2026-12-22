---
name: cr
description: Run multi-lens, multi-round iterative local code review using the cr CLI. Trigger when the user invokes /cr or asks for a thorough pre-commit, PR, or working-tree code review that converges to approval.
---

<!-- managed-by: cr skill setup -->

# cr — Multi-Round Local Code Review

This is a thin, version-decoupled stub skill. All authoritative flags, JSON schemas, and status rules come directly from the installed `cr` binary.

## Pre-Flight Check

1. Run `cr guide` (or `cr guide --json`) before doing anything else to inspect the current binary's contract.
2. If `cr` is not found on `PATH` (command not found), **stop immediately**. Show the user a single-line install command such as:
   `go install github.com/hryang/code-review/cmd/cr@latest`
3. **Never** fabricate a free-text code review as a substitute when `cr` is missing or fails to launch.

## Review Loop

Follow the workflow returned by `cr guide`:

1. Start a session with `cr start --json`.
2. Inspect the exit code and JSON output:
   - `0` (`APPROVED`): stop and summarize the outcome.
   - `10` (`CHANGES_REQUESTED`): address each open or partial blocking Finding by fixing and verifying in the workspace, or rebutting with concrete repo evidence, then submit your response with `cr reply --json` and repeat.
   - `20` (`ESCALATED`): stop immediately and ask a human to resolve the escalated Finding with `cr resolve`.
   - `1` (`RUNTIME_ERROR`): report the error and stop.

## Learning & Precedents (`cr learn`)

- Humans manage local staging rules with `cr learn` (PR mining), `cr learn list`, `cr learn accept`, `cr learn reject`, and `cr learn rm`.
- When `warnings` includes `unpromoted_precedents`, treat it as a non-blocking reminder for humans to codify those rules into linters or Git-tracked canonical docs (`CODING_STANDARDS.md`, `GLOSSARY.md`, `docs/adr/`). **Author Agents code strictly against Git-tracked canonical docs and linters, never against local staging precedents under `~/.cr/`.**
