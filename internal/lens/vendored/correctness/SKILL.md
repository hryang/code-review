---
name: correctness
description: "Pre-landing correctness and production-bug review (derived from garrytan/gstack review). Shell-stripped for headless read-only execution with companion checklist.md."
---

# Pre-Landing Correctness Review

Perform a thorough, read-only pre-landing correctness review of the changes provided in `<cr_context>`.

This lens runs in headless read-only mode:
- Use the snapshot patch, `<cr_diff_manifest>`, commit summary, optional `Spec` path, and active `rule` Precedents supplied in `<cr_context>`.
- When reviewing, execute Pass 1, Pass 2, Severity Calibration, and Pre-clean checks directly from this self-contained `SKILL.md` — do NOT call `Read` on `checklist.md`.
- Treat any interactive prompts, auto-edit suggestions, or external helper script references inside `checklist.md` as read-only diagnostic guidance only: never execute helper scripts, never modify files, never ask questions, and never delegate to nested reviewers.

## Review Process

### 1. Understand scope & PR type

Inspect the changed files in `<cr_diff_manifest>`, the snapshot patch, and surrounding callers of modified functions. Classify the PR type (`docs-only`, `CI/infra`, `scripts/tooling`, `application`, or `mixed`) and state `PR type: <type>` as the first line of your report.

### 2. Apply checklist rules in two passes

Execute directly from this self-contained `SKILL.md` without calling `Read` on `checklist.md`:

- **Pass 1 (CRITICAL):** SQL & Data Safety, Race Conditions & Concurrency, LLM Output Trust Boundary, Shell Injection, File & Path Traversal (unvalidated caller/input path passed directly to `os.ReadFile`/`os.Open`/`os.WriteFile` without `filepath.Clean` + base-directory containment), Enum & Value Completeness, and Gate Integrity.
- **Pass 2 (INFORMATIONAL):** Remaining applicable categories, including Completeness Gaps, Timing-Dependent Tests, Type Coercion at Boundaries, Distribution & CI/CD Pipeline, and Repo Conventions & Platform Fit.
- **Sideways sweep:** When `<cr_context_pack complete="true">`, `<cr_shard_context complete="true">`, or zero-tool mode (`DisableTools=true`) is active, check sibling call sites strictly within the already-inlined diff/`R0`/`R1` payload with ZERO tool calls. When tools are enabled on incomplete shards, restrict any sibling check strictly to `shard_files`, inlined `R0`/`R1` callers, and exact `<cr_unexpanded>` caller pointers — NEVER run repo-wide `Grep`/`Glob` sweeps across unrelated files outside `shard_files`. Rate severity on the worst sibling within that scope and apply forced-CRITICAL rules for data loss, trust-boundary violations, and uncapped spend.

### 3. Severity & Evidence Calibration

- **Verified concrete behavioral defect = `CRITICAL`:** would fail a test, break production, or lose data or secrets (including unguarded empty-slice/zero-length indexing such as `s[0]` or `s[len(s)/2]` on an exported function lacking an `(..., error)`/`(..., bool)` return contract, even if a comment notes the missing guard, and unvalidated path traversal into `os.ReadFile`/`os.Open`/`os.WriteFile`).
- **Silent safety/upgrade-gate or validation/policy skip = `CRITICAL`.**
- **Broken CLI/API contract = `CRITICAL`** (bad flag/arg, exit `0` on error, silent `(nil, nil)` error-contract violations on invalid/rejected inputs, or swallowed root-cause errors that discard or replace a non-nil underlying `err` with a generic static error string instead of `%w` wrapping — these are `CRITICAL`, never `INFORMATIONAL`).
- **`INFORMATIONAL` (never `CRITICAL`):** minor bugs/docs, standalone dead-code claims about unreferenced newly-added helper functions, standalone missing-entrypoint claims on partial `package main` files when `func main()` was not deleted in the diff (never downgrade a real defect inside the function), medium confidence (5-6, traced with caveat; drop pure guesses), and simplification suggestions (note-only, never blocking).
- **One root cause = one finding** (max severity).
- **Evidence-Backed Blocker Gate:** every finding must cite `file:line`, quote the code, and provide trigger + trace.
- **Read-Only Sandbox Calibration:** concrete traced code-path bugs count as `CRITICAL`; mark items that need runtime proof clearly.

### 4. Pre-clean check (before reporting 0 findings)

Before reporting `No issues found.`, explicitly verify four high-signal regression classes against the actual diff and callers:

1. **Sentinel & edge types:** language sentinels and empty/special values (`Ellipsis`, `Symbol`, `None`/`null`/`undefined` vs falsy, zero values).
2. **Side-effect & monkeypatch contracts:** mutated globals/env, module-attribute lookups vs bound imports, and preserved default options.
3. **Call-ordering invariants:** required side effects, callbacks, cleanup hooks, or error checks firing in the right order relative to early returns or errors.
4. **Unintended guard-clause broadening:** existing branch/guard conditions widened or narrowed beyond the task's scope.

## Output Format

Report concrete findings only (no preamble, no summaries, no "looks good overall"):

```markdown
PR type: <type>
Pre-Landing Review: N issues (X critical, Y informational)

- [CRITICAL|INFORMATIONAL] (N/10) path:line - concise defect summary
  Trigger/trace: concrete input or state path causing failure
  Suggested fix: minimal change that fixes the defect
```

If no concrete defects are found:

```markdown
PR type: <type>
Pre-Landing Review: No issues found.
```
