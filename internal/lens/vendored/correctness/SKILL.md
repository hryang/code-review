---
name: correctness
description: "Pre-landing correctness and production-bug review (derived from garrytan/gstack review). Shell-stripped for headless read-only execution with companion checklist.md."
---

# Pre-Landing Correctness Review

Perform a thorough, read-only pre-landing correctness review of the changes provided in `<cr_context>`.

This lens runs in headless read-only mode:
- Use the snapshot patch, `<cr_diff_manifest>`, commit summary, optional `Spec` path, and active `rule` Precedents supplied in `<cr_context>`.
- Read `checklist.md` from the read-only mounted lens asset directory before finishing your review and apply every applicable category verbatim.
- Treat any interactive prompts, auto-edit suggestions, or external helper script references inside `checklist.md` as read-only diagnostic guidance only: never execute helper scripts, never modify files, never ask questions, and never delegate to nested reviewers.

## Review Process

### 1. Understand scope & PR type

Inspect the changed files in `<cr_diff_manifest>`, the snapshot patch, and surrounding callers of modified functions. Classify the PR type (`docs-only`, `CI/infra`, `scripts/tooling`, `application`, or `mixed`) and state `PR type: <type>` as the first line of your report.

### 2. Apply `checklist.md` in two passes

Read `checklist.md` in full from the mounted lens directory and execute:

- **Pass 1 (CRITICAL):** SQL & Data Safety, Race Conditions & Concurrency, LLM Output Trust Boundary, Shell Injection, Enum & Value Completeness, and Gate Integrity.
- **Pass 2 (INFORMATIONAL):** Remaining applicable categories, including Completeness Gaps, Timing-Dependent Tests, Type Coercion at Boundaries, Distribution & CI/CD Pipeline, and Repo Conventions & Platform Fit.
- **Sideways sweep:** For every finding, grep sibling call sites and rate severity on the worst sibling. Apply forced-CRITICAL rules for data loss, trust-boundary violations, and uncapped spend.

### 3. Severity & Evidence Calibration

- **Verified concrete behavioral defect = `CRITICAL`:** would fail a test, break production, or lose data or secrets.
- **Silent safety/upgrade-gate or validation/policy skip = `CRITICAL`.**
- **Broken CLI/API contract = `CRITICAL`** (bad flag/arg, exit `0` on error).
- **`INFORMATIONAL` (never `CRITICAL`):** minor bugs/docs, medium confidence (5-6, traced with caveat; drop pure guesses), and simplification suggestions (note-only, never blocking).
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
