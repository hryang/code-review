# 13: 无头 `agy` 会话自动回收与生命周期治理

**Status:** ready-for-agent

## Problem Statement

`agy -p=` 默认将每次无头调用持久化为本地 `conversation_id`（目前 `agy` CLI 无 `--ephemeral` / `--no-save` 参数）。当前 `cr` 仅在单批次 `Lead Reviewer` 跨轮复用 `ResumeToken`，存在三类会话泄露路径：
1. **一次性无状态调用用完即弃**：7 路 **Review Lens**（含 `verification`）、`cr learn` distiller 以及 `live_runner_test.go` 每次执行都会新建独立 `conversation_id`，拿到报告落盘到 `~/.cr` 后直接丢弃 ID，永不复用也不清理。
2. **失败/超时与 Schema 重试孤儿会话**：流式输出首帧已下发 `init.conversation_id`，随后超时或 JSON Schema 校验失败触发重试时，首次失败的 `conversation_id` 会变成 `(untitled)` 或孤儿记录。
3. **跨批次轮换与终态结案未回收**：分批评审切换批次重置 `ResumeToken`、或会话到达终态 `APPROVED` 后，退役的 `Lead Reviewer` 会话永久滞留在本地磁盘与 Agent View 中。单次多批次评审会累积约 15–20 个冗余会话，长期使用会膨胀至上百个。

## Solution

在默认零人工干预的前提下，基于 `agy conversations clean -y <id...>` 建立覆盖全调用路径的自动回收机制，同时保留显式排障开关：
- **配置开关 `session.keep_runner_sessions`（默认 `false`）**：设为 `true` 时保留全部 Runner 会话及 `session.json` 的 `runner_conversations` 账本以便离线排查。
- **一次性调用即用即删（`RunRequest.Ephemeral = true`）**：所有 Skill/Verification **Review Lens**、`cr learn` distiller 及 `live_runner_test.go` 在 `keep_runner_sessions == false` 时，由 `AgyRunner.Run` 在解析完 stdout（无论成功、超时还是非零退出）后立即执行 best-effort `agy conversations clean -y <id>` 并清空返回的 `ResumeToken`。
- **Schema 重试与新建会话失败孤儿回收（`RunRequest.CleanOrphanRetry = true`）**：`RunWithSchemaRetry` 在首次调用新建会话（`req.ResumeToken == ""`）且重试生成了不同 `second.ResumeToken` 时回收首次会话 ID；`StartRound1` / 新建 `ReplyRound` 若在 runner 返回后 JSON 反序列化失败，同样回收该新建孤儿 ID。**当 `req.ResumeToken != ""` 且 `ReplyRound` 失败（如 429/网络超时）时严禁删除既有 `Lead Reviewer` 会话**，保障安全重试。
- **`Lead Reviewer` 随状态机追踪与回收（`session.State.RunnerConversations`）**：
  - 在 `session.json` 内部字段 `runner_conversations` 记录本会话关联过的 `Lead Reviewer` `conversation_id`（不改变 `--json` `SessionEnvelope` 输出契约）。
  - 切批推进（`PendingAdvance` / `runBatchRound1` 重置）时回收旧 `ResumeToken`。
  - 仅在终态 `APPROVED` 时排空并回收全部 `runner_conversations` 与 `resume_token`；`ACTIVE` 与 `ESCALATED`（可能经 `cr resolve --action uphold` 恢复）期间必须保留活跃会话。
  - 先原子落盘 `session.json`，再执行 best-effort Runner 清理，保证账本状态与本地磁盘一致。

## Implementation Decisions

- **可选协议接口（`internal/protocol`）**：
  - `RunRequest` 新增 `Ephemeral bool` 与 `CleanOrphanRetry bool`。
  - 新增可选接口 `ConversationCleaner`（`CleanConversations(ctx context.Context, ids []string) error`）与 `SessionConversationCleaner`（`CleanSessionConversations(ctx context.Context, ids []string)`），非 `agy` Runner（如 `codex`）及测试 stub 无需强制实现。
- **输入校验、并发串行与故障隔离（`internal/runner` 的 `agy` 适配）**：
  - 会话 ID 严格通过白名单正则 `^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$` 校验与去重，彻底杜绝空串、空白及前导 `-` 触发 CLI Flag 注入（如 `--older-than=0s`）。
  - 包级互斥锁 `agyCleanMu` 串行化并发 **Review Lens** 结束时的 `agy conversations clean` 调用，避免竞争 `agy` 本地存储锁。
  - 清理子进程使用 `context.WithoutCancel(ctx)` + `10s` 独立超时预算，确保外层任务超时/取消时仍能完成回收；清理失败一律静默降级（best-effort），绝不阻断评审、`cr resolve` 或 `cr learn`。
- **配置与 Schema（`internal/config`, `docs/protocol-and-config-schema.md`, `README.md`）**：
  - `session.keep_runner_sessions` 默认 `false`，支持通过 `config.yaml` 覆盖为 `true`。
  - `session.json` 新增 `runner_conversations`（`omitempty`），不修改 `SessionEnvelope` 线协议。
- **跨命令一致接线**：
  - `internal/reviewer`: `executeSkillLens` / `executeVerificationLens`（经 `internal/verify` 的 executor 透传 `Ephemeral`）、`runLeadRound1` / `ReplyRound`（`CleanOrphanRetry` 及仅新建会话反序列化失败回收）、实现 `CleanSessionConversations`。
  - `internal/learn` / `internal/cli` 的 `learn` 命令入口: `Options.KeepRunnerSessions` 透传自 `cfg.Session.KeepRunnerSessions`，distiller 设置 `Ephemeral` 与 `CleanOrphanRetry`。
  - `internal/session`: `State` 提供 `RecordResumeToken`、`RetireResumeToken`、`DrainRunnerConversations`；接线至 `service.go`、`batch_engine.go`、`reply.go` 与 `resolve.go`（`cmd_resolve.go` 注入 `CleanConversationsFn`）。

## Testing Decisions

1. **Runner 单元测试（`internal/runner/runner_test.go`）**：
   - `Ephemeral: true` 成功与超时/非零退出（含流式 `init.conversation_id`）均触发 `conversations clean -y <id>` 且清空 `res.ResumeToken`；
   - `Ephemeral: false` 不触发 `conversations clean`；
   - `CleanConversations` 拦截 `--older-than=0s`、`../bad` 与空串并去重合法 ID；
   - `RunWithSchemaRetry` 开启 `CleanOrphanRetry` 时清理被替换的首次孤儿会话。
2. **Orchestrator 与 Learn 单元测试（`internal/reviewer/reviewer_test.go`, `internal/learn/learn_test.go`）**：
   - 默认 `Ephemeral: true`，`keep_runner_sessions: true` 时为 `false`；
   - `CleanSessionConversations` 尊重 `keep_runner_sessions: true`。
3. **Session 状态机测试（`internal/session/session_test.go`）**：
   - 单批 `Start` 直接 `APPROVED` 与 `ACTIVE -> Reply APPROVED` 均回收 `Lead Reviewer` token；
   - 多批推进切换时回收旧批 token 并保留新批 token，`APPROVED` 时回收最终 token；
   - `ESCALATED` 保留 token 以便 `cr resolve --action uphold` 后继续 `cr reply`，`cr resolve --action overrule` 达成 `APPROVED` 后回收；
   - `keep_runner_sessions: true` 保留 `runner_conversations` 且零清理调用。
4. **Config 测试（`internal/config/config_test.go`）**：验证默认 `false` 与 YAML `true` 覆盖。
5. **实机 Dogfood 零泄露验证**：在 `cr start --spec docs/specs/13-.../spec.md` 至 `APPROVED` 前后比对 `agy conversations list --limit 0 --sort age`，确认零新增滞留 `<cr_...>` 会话。

## Out of Scope

- 自动批量删除非 `cr` 创建的交互式 `agy` 会话或未由本会话记录的历史遗留会话。
- 修改 `agy` CLI 本身增加 `--ephemeral` 参数。

## 自证伪回执

- **[P1 语义与边界]**：`Ephemeral` 与 `CleanOrphanRetry` 严格隔离——仅当 `strings.TrimSpace(req.ResumeToken) == ""`（新建会话）时回收失败/被替换的孤儿 ID，绝不删除既有 `Lead Reviewer` 活跃会话（保障 429/网络超时可安全重试）；`ESCALATED` 期间保留会话以支持 `cr resolve --action uphold` 后继续 `cr reply`。
- **[P2 原子顺序]**：所有退役/结案 `conversation_id` 均遵守「先原子落盘 `session.json`，再执行 best-effort Runner 清理」不变量；`runBatchRound1` 仅在 `StartRound1` 成功且 `persistBatchCheckpoint` 落盘后回收旧批 token。
- **[P3 并发与取消]**：`agyCleanSem` 有界信号量替代不可取消的 `sync.Mutex`，等待锁时响应调用方 `ctx.Done()` 与 `agyCleanTimeout`，避免 7 路并发结束或 Ctrl-C 时串行阻塞；会话 ID 通过白名单正则校验与去重，阻断 CLI Flag 注入。
- **[P4 故障可观测]**：`CleanSessionConversations` 统一经 `statefs.ResolveCRHome(o.crHome, o.homeDir)` 解析配置目录（避免 `Config == nil && CRHome == ""` 时误忽略 `keep_runner_sessions: true`），清理失败仍保持非致命但向 `o.stderr` 输出简洁诊断告警。
