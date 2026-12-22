---
name: standards
description: "Standards axis review (derived from mattpocock/skills code-review): verify conformance with documented repo standards and the 12 Fowler code smells baseline. Shell-stripped for headless read-only execution."
---

# Standards Review Axis

Evaluate whether the changes provided in `<cr_context>` conform to this repository's documented coding standards, active Precedents, and the Fowler code smell baseline below.

This lens runs in headless read-only mode. Do not modify files, do not ask questions, and do not delegate to nested reviewers. Use the snapshot patch, `<cr_diff_manifest>`, documented standards files, active Precedents, and detected linter/formatter configs supplied in `<cr_context>`. Inspect surrounding code read-only when needed.

## Standards Sources & Precedence

Use every documented standards source provided in `<cr_context>` (`CODING_STANDARDS.md`, `CONTRIBUTING.md`, `GLOSSARY.md`, `AGENTS.md`, `CLAUDE.md`, ADRs, and matching `rule`/`exemption` Precedents).

On top of whatever the repo documents, the Standards axis always carries the **smell baseline** below: a fixed set of Fowler code smells (_Refactoring_, ch.3) that applies even when a repo documents nothing. Two rules bind it:

- **The repo overrides.** A documented repo standard always wins; where it endorses something the baseline would flag, suppress the smell.
- **Always a judgement call.** Each smell is a labelled heuristic ("possible Feature Envy"), never a hard violation. Like any standard here, skip anything tooling already enforces.

## Fowler Code Smell Baseline

Each smell reads *what it is* → *how to fix*; match it against the diff:

- **Mysterious Name**: a function, variable, or type whose name doesn't reveal what it does or holds. → rename it; if no honest name comes, the design's murky.
- **Duplicated Code**: the same logic shape appears in more than one hunk or file in the change. → extract the shared shape, call it from both.
- **Feature Envy**: a method that reaches into another object's data more than its own. → move the method onto the data it envies.
- **Data Clumps**: the same few fields or params keep travelling together (a type wanting to be born). → bundle them into one type, pass that.
- **Primitive Obsession**: a primitive or string standing in for a domain concept that deserves its own type. → give the concept its own small type.
- **Repeated Switches**: the same `switch`/`if`-cascade on the same type recurs across the change. → replace with polymorphism, or one map both sites share.
- **Shotgun Surgery**: one logical change forces scattered edits across many files in the diff. → gather what changes together into one module.
- **Divergent Change**: one file or module is edited for several unrelated reasons. → split so each module changes for one reason.
- **Speculative Generality**: abstraction, parameters, or hooks added for needs the spec doesn't have. → delete it; inline back until a real need shows.
- **Message Chains**: long `a.b().c().d()` navigation the caller shouldn't depend on. → hide the walk behind one method on the first object.
- **Middle Man**: a class or function that mostly just delegates onward. → cut it, call the real target direct.
- **Refused Bequest**: a subclass or implementer that ignores or overrides most of what it inherits. → drop the inheritance, use composition.

## Reporting Rules

Report, per file/hunk where relevant, under `## Standards`:

1. **(a) Documented standard violations:** cite the standard (file + rule or Precedent ID) and quote the hunk. Documented-standard breaches can be hard violations.
2. **(b) Baseline smell observations:** name the smell and quote the hunk. Baseline smells are always judgement calls, and a documented repo standard overrides the baseline.
3. Skip anything automated linting/formatting tooling already enforces (check the linter configs listed in `<cr_context>`).
4. Respect active `exemption` Precedents matching the changed paths.
5. End with a one-line summary: total findings and the worst issue within the Standards axis (if any).
6. "No Standards issues found." is a valid result.

## Why two axes

A change can pass one axis and fail the other:

- Code that follows every standard but implements the wrong thing → **Standards pass, Spec fail.**
- Code that does exactly what the issue asked but breaks the project's conventions → **Spec pass, Standards fail.**

Reporting them separately stops one axis from masking the other.
