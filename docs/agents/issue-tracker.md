# Issue tracker: Local Markdown (Split Spec / Scratch Tickets)

Feature specs for this repo are permanently versioned in Git under `docs/specs/`, while ephemeral implementation tickets live under `.scratch/` (gitignored).

## Conventions

- **Feature spec (versioned design doc)**: `docs/specs/<feature-slug>/spec.md`
- **Implementation issues (ephemeral execution tickets)**: one file per ticket at `.scratch/<feature-slug>/issues/<NN>-<slug>.md`, numbered from `01`, never a single combined tickets file
- Each implementation issue references its spec near the top (`Spec: docs/specs/<feature-slug>/spec.md`)
- Triage / execution state is recorded as a `Status:` line near the top of each file (`ready-for-agent`, `claimed`, `resolved`, `ready-for-human`, `needs-info`, `wontfix`)
- Comments and conversation history append to the bottom of the file under a `## Comments` heading

## When a skill says "publish to the issue tracker"

- When `/to-spec` publishes a **spec**: create or update `docs/specs/<feature-slug>/spec.md` (creating the directory if needed) and include `Status: ready-for-agent` near the top.
- When `/to-tickets` publishes **tickets**: create one file per ticket under `.scratch/<feature-slug>/issues/<NN>-<slug>.md` (creating the directory if needed).

## When a skill says "fetch the relevant ticket"

Read the file at the referenced path (`docs/specs/<feature-slug>/spec.md` for a spec, or `.scratch/<feature-slug>/issues/<NN>-<slug>.md` for an implementation ticket). When `/code-review` looks for the originating spec of a change, check `docs/specs/` (and any active `.scratch/<feature-slug>/issues/` ticket if present).

## Wayfinding operations

Used by `/wayfinder`. The **map** and its **child** tickets live in `.scratch/`.

- **Map**: `.scratch/<effort>/map.md` (the Notes / Decisions-so-far / Fog body).
- **Child ticket**: `.scratch/<effort>/issues/NN-<slug>.md`, numbered from `01`, with the question in the body. A `Type:` line records the ticket type (`research`/`prototype`/`grilling`/`task`); a `Status:` line records `claimed`/`resolved`.
- **Blocking**: a `Blocked by: NN, NN` line near the top. A ticket is unblocked when every file it lists is `resolved`.
- **Frontier**: scan `.scratch/<effort>/issues/` for files that are open, unblocked, and unclaimed; first by number wins.
- **Claim**: set `Status: claimed` and save before any work.
- **Resolve**: append the answer under an `## Answer` heading, set `Status: resolved`, then add a context pointer (gist + link) under the `## Decisions so far` heading in `map.md`.
