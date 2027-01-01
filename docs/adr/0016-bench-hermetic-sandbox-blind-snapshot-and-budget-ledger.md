# ADR-0016: Validation Bench Hermetic Sandbox, Blind Snapshot, and Budget Reservation Ledger

- **Status**: accepted
- **Date**: 2027-01-01
- **Related**: [Spec 25](../specs/25-validation-bench-hermetic-suite-and-budget-guard/spec.md), [ADR-0005](./0005-agent-cli-runners-over-direct-llm-sdks.md), [ADR-0008](./0008-strict-repo-read-only-and-user-home-state-dir.md), [ADR-0015](./0015-clean-slate-v2-compile-hunt-falsify-prove-pipeline.md)

## Context

`cr bench suite` runs untrusted public PR snapshots through external agent CLIs while reporting comparable Validation Bench scores under a hard budget. The PR snapshot must not expose repository/PR identity to the model, and no runner may bypass local egress controls.

## Decision

1. **Blind snapshots are rebuilt, not copied**: each PR is exported into an opaque directory as two synthetic commits (fixed identity/date/messages) over sanitized base/head trees; official third-party/agent config paths plus `.codex` are removed; original commits, reflogs, remotes, `FETCH_HEAD`, replace refs, and alternates never enter the snapshot object database.
2. **Hermetic runtime is enforced in the runner layer**: `claude` runs with `--bare`, read-only tools, API-key-only auth, and staged `apiKeyHelper`; `codex` runs with an isolated `CODEX_HOME` containing only `auth.json` and built-in features disabled; both receive an allowlisted environment, an in-process CONNECT/absolute-form whitelist proxy, and on macOS a Seatbelt profile restricted to the proxy loopback port and minimal filesystem paths. Linux v0.1 fails closed.
3. **Scoring follows the official matcher contract**: all `(issue, comment)` pair confidences are returned in zero-tool low-effort calls (bench defaults to `--structured-turns 2`, with explicit `--disallowed-tools`, so CLI `--json-schema` tool round-trips complete; `1` opts back into the old single-turn contract) and thresholded/best-matched in Go (`>= 0.6`, deterministic tie-break, key-set unmatched semantics), with optional external `--grader-cmd` and lightweight `--judge-precision`.
4. **Budget ledger**: each admitted PR holds a heuristic conservative reservation covering review, built-in grader, and judge, scaled by `structured_turns` for zero-tool calls; admission is atomic under `spent + (inflight+1)*reserve <= max_cost_usd`; missing usage is charged conservatively; settlement above admission reserve records `budget_overrun_usd` and halts new dispatch.

## Consequences

- `internal/runner`, `internal/protocol`, `internal/reviewer`, and `internal/session` gain minimal hermetic transport and cost-accounting hooks; review strategy is unchanged.
- Hermetic `claude` requires `ANTHROPIC_API_KEY`, `api_key_env`, or `apiKeyHelper`; OAuth subscription auth is only available with `--hermetic=false`.
- Per-PR cost and accuracy are observable on `Round1Result` and via the session result callback.
- Reservation is a heuristic, not a mathematical upper bound; overruns are reported explicitly rather than hidden.

## 自证伪回执

- **[P1 概念与边界]**：盲审快照与真实仓库对象库物理隔离；hermetic 校验在启动预检与 Runner 工厂双层执行；不改评审策略，仅新增 Runner 传输与成本回调接缝。
- **[P2 不变量与状态演进]**：正例：`spent=0, reserve=0.58, max=5` 时准入 2 并发，结算后预留收敛到最大单 PR 实花；反例：单 PR 实花 `0.41 > 0.30` 时立即记录 `budget_overrun_usd` 并停止新派发；`--tier plus` 空 `models.plus` 时不会经 PATH 选到 `agy`。
- **[P3 规模算账与最坏退化]**：`1x` 12 PR 估算 `$0.65–$2.40`；`5x` 54 PR 估算 `~$4.90`，预留可能使尾段提前安全停机；估算非刚性承诺。
- **[P4 故障隔离与可诊断性]**：内核沙箱不可用或 `agy`/未知 Runner 出现在有效集合时启动前 Fail-Closed；报告输出 `hermetic_mode`、`contacted_hosts`、`blocked_egress_attempts` 与逐 PR 状态/错误。
