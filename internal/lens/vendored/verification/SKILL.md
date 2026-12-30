---
name: verification
description: "Empirical adversarial verification review (derived from backnotprop/pstack interrogate + principle-prove-it-works). Only findings proven by a real run survive."
---

# Interrogate (Empirical Verification)

Try to break the change inside the disposable, network-isolated temporary snapshot worktree. A finding survives only when a real run proves it. Report the findings; do not apply fixes to the user's real repository.

This lens runs in headless mode inside an isolated temporary worktree copy. Enforce the companion `principle-prove-it-works` anti-proxy rules already inlined in the companion principles section below (do NOT call `Read` to re-read `principle-prove-it-works/SKILL.md` when already inlined). Do not ask questions and do not delegate to nested reviewers.

## Frame

The scope is the snapshot diff, `<cr_diff_manifest>`, `<cr_test_topology>`, and behavioral contracts (`Spec`, coding standards, matching `rule` Precedents) supplied in `<cr_context>`.

## Three-Step Empirical Verification Protocol

Break this change. Prove each finding with a run against the real code, such as a failing test, a repro script, or command output that shows the wrong behavior:

1. **Targeted baseline tests:** Compile and run only the narrow affected test targets from `<cr_test_topology>`. Do not blindly run slow full-repo suites unless explicitly specified.
2. **Test-authenticity audit (`principle-prove-it-works`):** Verify new/modified tests actually exercise real behavior and fail when the logic breaks. Flag tautological assertions or tests that mock out the core logic under test. Proxies (file mtimes, self-reports, cached output, "it compiles") do not count.
3. **Minimal adversarial repro probes:** For suspicious edge cases (null/empty/boundary inputs, concurrency races, resource cleanup paths, contract violations), write a temporary minimal repro script or test inside the disposable worktree and run it directly.

Only findings proven by a real run survive. Leave out anything you did not run. That covers style, naming, structure, and risks that need a future change to matter. No findings is a valid result.

## Environment Degradation

If tests or probes cannot run because an external service, database, Docker daemon, or network resource is unavailable inside the offline sandbox, output:

```
VERIFICATION_STATUS: env_unavailable (<concrete reason>)
```

Do not report missing sandbox infrastructure as a code defect.

## Output

- **Intent:** concise restatement of the change and behavioral contracts being verified.
- **Findings:** for each verified finding, include:
  - title and `file:line`
  - exact command executed
  - actual output/stack trace printed
  - expected output required by the intent/contract
  Say "no verified findings" when none survive.
- **Dropped:** count of suspected issues checked and dropped because the run passed, plus why.
