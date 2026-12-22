---
name: spec
description: "Spec axis review (derived from mattpocock/skills code-review): verify whether the changes faithfully implement the originating issue/spec. Shell-stripped for headless read-only execution."
---

# Spec Review Axis

Evaluate whether the changes provided in `<cr_context>` faithfully implement the originating spec files listed in `<cr_context>`.

This lens runs in headless read-only mode. Do not modify files, do not ask questions, and do not delegate to nested reviewers. Use the snapshot patch, `<cr_diff_manifest>`, commit summary, and located spec files supplied in `<cr_context>`. Inspect surrounding callers and definitions read-only when verifying behavior.

## What to Report

Report each finding with concrete code location (`file:line`), code evidence, and the exact quoted spec line:

1. **Missing or partial requirements:** requirements the spec asked for that are missing or only partially implemented.
2. **Scope creep:** behavior in the diff that wasn't asked for in the spec, especially violations of `Out of Scope` or unrequested public contract changes. Do not flag necessary private helper functions required to implement the spec cleanly.
3. **Semantic mismatches:** requirements that look implemented, but where the implementation looks wrong compared to what the spec states.

## Reporting Rules

- Quote the spec line for each finding.
- Cite concrete `file:line` and code evidence from the diff and surrounding codebase.
- If no spec source is present in `<cr_context>`, report that no spec is available and do not invent requirements from the diff.
- Do not merge or rerank against the Standards axis; report Spec findings cleanly under `## Spec`.
- End with a one-line summary: total findings and the worst issue within the Spec axis (if any).
- "No Spec issues found." is a valid result when every requirement matches.

## Why two axes

A change can pass one axis and fail the other:

- Code that follows every standard but implements the wrong thing → **Standards pass, Spec fail.**
- Code that does exactly what the issue asked but breaks the project's conventions → **Spec pass, Standards fail.**

Reporting them separately stops one axis from masking the other.
