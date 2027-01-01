# `cr` — Multi-Lens, Multi-Round Local Code Review CLI

`cr` is a zero-CGO static Go CLI that runs parallel, context-isolated **Review Lenses** and a **Lead Reviewer** against local Git diffs so an **Author Agent** can iteratively fix issues, submit evidence-backed **Rebuttals**, and converge on approval without writing a single byte into the target repository.

---

## Core Workflow

```mermaid
flowchart LR
    A["Author Agent"] -->|"cr start"| B["Snapshot Diff (Private GIT_INDEX_FILE)"]
    B --> C["Parallel Isolated Review Lenses"]
    C --> D["Lead Reviewer Arbitration"]
    D -->|"exit 0: APPROVED"| E["Done"]
    D -->|"exit 10: CHANGES_REQUESTED"| F["Fix or Rebuttal (cr reply)"]
    F --> B
    D -->|"exit 20: ESCALATED"| G["Human Arbitration (cr resolve)"]
    G --> E
```

### Semantic Exit Codes

| Exit Code | Meaning | Next Action |
| :---: | :--- | :--- |
| `0` | `APPROVED` / success | Session converged (or read-only/admin command succeeded) |
| `10` | `CHANGES_REQUESTED` | Address `blocking` **Findings** or submit **Rebuttal** via `cr reply` (or `cr eval` below threshold) |
| `20` | `ESCALATED` | Stop automated loop; human resolves via `cr resolve` |
| `1` | `RUNTIME_ERROR` | Fix invalid input, config, checksum mismatch, or runner error |

---

## Zero Repo Writes (`~/.cr/` State Isolation)

`cr` guarantees **100% physical zero writes** to reviewed repositories and `<repo>/.git/`:

- All state lives under `CR_HOME` (defaults to `~/.cr/`), hard-locked per repository via Go 1.27 `*os.Root` (`<CR_HOME>/repos/<repo-slug>-<hash8>/`).
- Multi-round snapshots use a private temporary `GIT_INDEX_FILE` inside `~/.cr/` — real `.git/index`, `HEAD`, `.gitignore`, and working tree files are never modified.
- Config precedence: `CLI flags` > `--config <path>` > `CR_CONFIG` > `<CR_HOME>/config.yaml` > built-in defaults.

---

## Key Capabilities

- **Built-In Runners & Heterogeneous Model Routing**: First-class headless runners support `agy` (default), `codex`, `qoder` (accepts the `qodercli` alias; binary lookup prefers `qodercli` and falls back to `qoder`), and `claude`. `models.heavy` routes `architecture` + **Lead Reviewer** (default `agy` + `gemini-4-carbon-high`), while `models.light` routes the remaining six built-in **Review Lenses** (default `agy` + `gemini-helium-high`); per-role `runner`/`model` and `lenses.<id>.tier` override tiers. Inference effort is scheduled internally (all seven built-in lenses default to `high`; custom lenses `medium`). Switching `runner` away from `agy` or configuring a native `command` without `model` clears inherited `agy` model slugs; explicit `model: ""` uses the Runner CLI default model.
- **Wave Sweep for Large Diffs**: Round 1 partitions changes into tier-isolated, dependency-ordered `64 KiB` **Review Shards** executed concurrently (`concurrency: 10`) with prefix-aligned inline shard diffs, followed by a stateless **Lead Reviewer** arbitration round; per-snapshot wave checkpoints live under `wave_checkpoint/`.
- **Authoritative Verification Levels & Ephemeral Sandbox Runner**: The **Lead Reviewer** assigns `verification_level` (`new_regression_test`, `existing_checks`, or `none`) on every **Finding**, and `cr reply` executes narrow changed tests and impacted packages inside an isolated, networkless `/tmp/cr-verify-*` worktree (`<cr_empirical_test_run>`) before accepting fixes.
- **Ephemeral Session Hygiene & Hard Tool Lockdown**: With `session.keep_runner_sessions: false` (default), `cr` automatically deletes one-shot headless `agy` conversations (Review Lenses, `cr learn`, `cr doctor --probe-runners`, schema-retry orphans) and retired **Lead Reviewer** conversations upon terminal session completion (`APPROVED` / `cr resolve`). For `qoder` (`qodercli`), `cr` runs with `--strict-mcp-config`, `--permission-mode dont_ask`, and explicit `--tools`/`--allowed-tools`/`--disallowed-tools` lockdown (`Read,Grep,Glob` in `repo-read-only`; `ephemeral-worktree-exec` fails closed with `runner.ErrSandboxUnavailable` mapped to `verification_env_unavailable` because `qodercli` lacks a native OS sandbox), passes `--no-session-persistence` for one-shot ephemeral calls (never invoking `--delete-session`), validates `--resume <token>` against a strict allowlist, and surfaces empty-`stderr` `stdout` diagnostics (e.g., `Not logged in · Please run /login`).

---

## Installation

### POSIX One-Line Installer (macOS / Linux)

```sh
curl -fsSL https://raw.githubusercontent.com/hryang/code-review/main/scripts/install.sh | sh
```

Environment overrides: `CR_VERSION` (pin tag), `CR_REPO`, `CR_INSTALL_DIR` (default `$HOME/.local/bin`), `CR_BASE_URL` (mirror / offline test).

### Homebrew

> Template pending enablement: Homebrew Tap publishing is temporarily commented out in [`.goreleaser.yaml`](./.goreleaser.yaml) until the external `hryang/homebrew-tap` repository and `HOMEBREW_TAP_GITHUB_TOKEN` secret are provisioned. Once enabled:

```sh
brew install hryang/tap/cr
```

### Go Install

```sh
CGO_ENABLED=0 go install github.com/hryang/code-review/cmd/cr@latest
```

### npm Thin Wrapper

See [packaging/npm/README.md](./packaging/npm/README.md) for the `@hryang/cr` launcher template.

### GitHub Releases & Self-Upgrade

Download prebuilt `CGO_ENABLED=0` archives (`darwin`, `linux`, `windows` × `amd64`, `arm64`) and `checksums.txt` from GitHub Releases, or upgrade in place with mandatory SHA-256 verification and atomic replacement:

```sh
cr upgrade --check --json
cr upgrade
cr upgrade --version v0.2.0 --force
```

---

## Mount the Thin `/cr` Skill Adapter

```sh
cr skill setup
```

`cr skill setup` installs a decoupled thin `/cr` stub under `~/.agents/skills/cr/SKILL.md` and maintains symlinks in detected host directories (including `~/.qoder/skills/cr`) so host agents invoke `cr` directly. Upgrading the binary never silently overwrites a customized stub. Remove with `cr skill remove`.

When resolving a configured `skill: <name>` **Review Lens**, `cr` searches in order: `.agents/skills/<name>/SKILL.md` → `.qoder/skills/<name>/SKILL.md` → `~/.agents/skills/<name>/SKILL.md` → `~/.qoder/skills/<name>/SKILL.md`.

---

## CLI Command Cheat Sheet

| Command | Purpose |
| :--- | :--- |
| `cr guide` | Print the **Author Agent** protocol, exit codes, workflow loop, and `ReplyPayload` schema (`--json`) |
| `cr start` | Start a new **Review Session** (supports `--base`, `--spec`, `--style`, `--no-exec-verify`, `--no-cache`) |
| `cr reply` | Submit structured **Author Agent** fix/rebuttal responses for the next round |
| `cr status` | Inspect the active or specified **Review Session** |
| `cr resolve` | Human arbitration (`uphold` / `overrule` / `exempt`) for an escalated **Finding** |
| `cr learn` | Mine merged PRs or `list\|accept\|reject\|rm` staged **Precedents** and candidates (`--runner <agy\|codex\|qoder\|claude>`) |
| `cr lens` | Inspect resolved **Review Lenses**, sources, and compatibility warnings |
| `cr stats` | Show local **Review Session** telemetry and attribution metrics |
| `cr doctor` | Diagnose local runner CLIs (canonicalizing `qodercli` → `qoder`, preferring `qodercli` on `PATH`; `--probe-runners` checks deduplicated `(runner, model)` pairs), config, and environment health |
| `cr eval` | Run the offline golden evaluation suite against regression thresholds (`--runner <agy\|codex\|qoder\|claude>`) |
| `cr bench` / `cr bench suite` | Single-PR and preset-suite Validation Bench reviews with blind snapshots, hermetic sandbox (macOS Seatbelt; `--hermetic=false` to opt out), scoring and budget halt |
| `cr upgrade` | Check or self-upgrade `cr` with mandatory SHA-256 verification |
| `cr version` | Print CLI version, commit, build date, and JSON schema version (`--json`) |

Use `--json` for machine-readable stdout payloads (diagnostics go to stderr), `--config <path>` for an explicit config file, and `--no-telemetry` to disable local stats writes.

---

## Built-in SOTA Review Lenses

All 7 built-in **Review Lenses** are vendored directly inside the binary (recorded in [internal/lens/vendored/manifest.json](./internal/lens/vendored/manifest.json)):

| Lens ID | Upstream Repository | License | Pinned Commit | Activation & Sandbox |
| :--- | :--- | :--- | :--- | :--- |
| `spec` | [mattpocock/skills](https://github.com/mattpocock/skills) | MIT | `6634aff3` | `always` · `repo-read-only` |
| `standards` | [mattpocock/skills](https://github.com/mattpocock/skills) | MIT | `6634aff3` | `always` · `repo-read-only` |
| `architecture` | [hryang/code-review](https://github.com/hryang/code-review) (4-plane falsification + `principle-four-plane-falsification`) | MIT | `adfc3644` | 4 structural signals · `repo-read-only` |
| `correctness` | [garrytan/gstack](https://github.com/garrytan/gstack) | MIT | `fab7520e` | `always` · `repo-read-only` |
| `simplification` | [DietrichGebert/ponytail](https://github.com/DietrichGebert/ponytail) | MIT | `c0184881` | `always` · `repo-read-only` |
| `verification` | [backnotprop/pstack](https://github.com/backnotprop/pstack) | MIT | `8dc8b6a4` | `always` · `ephemeral-worktree-exec` |
| `security` | [getsentry/skills](https://github.com/getsentry/skills) | Apache-2.0 | `c6bfe453` | sensitive path globs · `repo-read-only` |

---

## Sample `~/.cr/config.yaml`

`~/.cr/config.yaml` is optional — the snippet below reflects `cr`'s built-in defaults:

```yaml
version: 1
session:
  max_rounds: 12
  heavy_rewrite_ratio: 0.40
  max_untracked_file_bytes: 1048576
  shard_max_diff_bytes: 65536
  shard_max_files: 45
  max_input_tokens: 0
  rebuttal_reject_limit: 2
  stalled_fix_limit: 3
  keep_runner_sessions: false
  max_kept_sessions: 20
  max_sessions_bytes: 67108864
  orphan_worktree_grace: 168h
models:
  heavy:
    runner: agy
    model: gemini-4-carbon-high
  light:
    runner: agy
    model: gemini-helium-high
runners:
  claude:
    max_concurrency: 5
spec_paths: []
concurrency: 10
lead_reviewer:
  runner: agy                         # agy | codex | qoder | claude (qodercli alias accepted)
  model: gemini-4-carbon-medium       # built-in default on agy (inherited by cr learn); auto-cleared on non-agy runner unless set; "" uses CLI default
  timeout: 600s
lenses:
  spec:
    enabled: true
    axis_focus: spec
    sandbox_mode: repo-read-only
    runner: agy                       # agy | codex | qoder | claude (qodercli alias accepted)
    model: gemini-helium-high         # built-in default for the 6 routine and custom agy skill lenses; auto-cleared on non-agy runner/command unless set; "" uses CLI default
    timeout: 300s
    # Optional: opt in to an external skill or custom command (orthogonal)
    # skill: code-review
    # command: ["custom-cli", "-p"]
  architecture:
    enabled: true
    always: false
    paths: []
    sandbox_mode: repo-read-only
    runner: agy
    model: gemini-4-carbon-high       # built-in default for architecture falsification on agy
    timeout: 600s
  security:
    enabled: true
    always: false
    paths: ["**/auth/**", "**/sql/**", "**/api/**", "go.mod", "package.json", "Cargo.toml"]
    sandbox_mode: repo-read-only
  verification:
    enabled: true
    sandbox_mode: ephemeral-worktree-exec
    timeout: 300s
verification:
  test_cmd: ""
  env: {}
  timeout: 300s
telemetry:
  enabled: true
  max_file_bytes: 20971520
```

See [docs/protocol-and-config-schema.md](./docs/protocol-and-config-schema.md) for the complete config and `--json` contract.

Example heterogeneous setup mixing `agy` (Lead Reviewer) with `qoder` (Review Lenses; `qodercli` is normalized to `qoder`):

```yaml
lead_reviewer:
  runner: agy
lenses:
  correctness:
    runner: qoder                     # uses Qoder default model (no -m flag)
  security:
    runner: qodercli                  # alias normalized to qoder; deduplicated in cr doctor
    model: qoder-security-model       # forwarded via -m qoder-security-model
```

---

## Development

Requires **Go 1.27**, `golangci-lint v2.16.0`, and `nilaway`. Run the **Lint-First** gate before tests:

```sh
make lint    # golangci-lint config verify + gofumpt/gci diff + golangci-lint + nilaway
make test    # CGO_ENABLED=0 go test ./... && go test -race ./...
make check   # runs lint then test
make hooks   # enable the versioned pre-push hook in .githooks/
```

See [CODING_STANDARDS.md](./CODING_STANDARDS.md) and [GLOSSARY.md](./GLOSSARY.md) for engineering rules and domain terminology.

## Validation Bench (`cr bench suite`)

`cr bench suite --data-dir <validation-bench-clone> --preset distributed-12 --json` evaluates the built-in Validation Bench v0.1 presets offline. By default `--hermetic=true` rejects `agy`/`qoder` runners, requires `claude` with `ANTHROPIC_API_KEY` (or `apiKeyHelper` settings) / `codex` with `~/.codex/auth.json`, and enforces a local egress allowlist via an in-process proxy plus macOS Seatbelt. To migrate a default `agy` config set all review roles at once:

```yaml
lead_reviewer:
  runner: codex
models:
  heavy:
    runner: codex
  light:
    runner: codex
```

Note: the default built-in grader uses `claude` (`claude-sonnet-5-5`) and therefore also needs Claude credentials under hermetic; codex-only hermetic runs must pass `--grader-cmd` (or provide Claude auth). Use `--hermetic=false` explicitly to run with local subscription auth or unsupported platforms (Linux hermetic is fail-closed in v0.1). `--structured-turns` defaults to `2` for bench zero-tool structured calls (use `1` for the strict single-turn contract). `--max-cost-usd` defaults to `5.0` (`0` means unlimited, explicit); missing usage is charged conservatively and per-PR overruns set `budget_halted_reason: reserve_overrun` with `budget_overrun_usd`.
