# 06: 本地零外发遥测事件流、终态归因账本与 `cr stats` 可观测契约

**Status:** ready-for-agent

## Problem Statement

随着 `cr` 引入多视角并发 **Review Lens**、`/tmp` 隔离沙箱动手证伪与 5+ 轮渐进收敛状态机，缺乏统一的本地遥测与聚合报表能力会带来三类实际痛点：
1. **黑盒耗时与故障难排障**：一次会话涉及工作区快照、上下文与测试拓扑预编译、多路外部 `Runner` 子进程以及结构化仲裁；若仅在会话顺利完结时写一条汇总记录，一旦出现单轮变慢、某路 **Review Lens** 频繁超时、结构化输出重试或会话中途异常终止，开发者与维护者将毫无运行期现场数据可查。
2. **缺乏客观信噪比与判例效用反馈**：团队持续使用期间，需要量化看清哪路 **Review Lens** 真正产出了被修复的有效缺陷、哪路总是被 **Rebuttal** 撤回或被人类 `overrule`、哪条 **Precedent** 正在高频拦截误报、哪条长期零命中已成僵尸规则；若只落盘原始 JSONL 而没有内置聚合命令，数据很难转化为改进动作。
3. **代码评审工具的数据隐私红线**：被审仓库常包含核心商业源码与未公开架构；任何默认向外部服务器静默外发（Zero Phone-Home 违规）或在统计日志中留存源码明文片段的遥测实现，都会直接触碰安全合规底线。

## Solution

构建“**100% 纯本地零外发（Zero Phone-Home） + 双流 JSONL 账本（运行期 `events.jsonl` 事件流 + 终态 `outcomes.jsonl` 归因账本） + 零阻塞容错写入与体积轮转 + Phase 1 原生 `cr stats` 离线报表**”可观测体系：
- 所有遥测数据仅追加写入仓外 `~/.cr/repos/<repo-slug>-<hash8>/stats/`（支持 `CR_HOME` 重定向，由 `*os.Root` 硬锁，被审仓库物理零写入），**严禁任何网络外发**，**严禁记录业务源码、完整 Diff、完整提示词或环境变量明文**，并支持通过配置或 CLI 标志一键关闭。
- 通过 `events.jsonl` 逐轮逐次记录运行期耗时、Token 用量、子进程状态、超时/环境缺失降级、结构化输出重试、状态机护栏拦截与中途终止原因；通过 `outcomes.jsonl` 在会话闭环终态记录每条 **Finding**、每个 **Review Lens** 与每条 **Precedent** 的真实归因。
- 提供只读的 `cr stats` 子命令（支持时间窗口、透镜过滤、最近会话数与 `--json` 输出），一键输出收敛摘要、P50/P95 耗时与 Token 画像、各透镜 `Precision @ Blocking` 信噪比及 **Precedent** 命中健康度。

## User Stories

1. 作为人类开发者，我希望 `cr` 的全部遥测数据 100% 仅保存在仓外本地 `~/.cr/repos/<key>/stats/` 目录中，绝不向任何外部服务器发送任何网络请求，以便放心在私有商业仓库中使用。
2. 作为人类开发者，我希望 `cr` 写入的所有本地遥测记录严格剥离业务源码片段、完整 Diff、完整提示词与环境变量明文，仅保存指标数值、标识、耗时、枚举状态与规则/判例编号，以便即便日志被分享排障也不会泄露源码机密。
3. 作为人类开发者，我希望能在 `config.yaml`（`~/.cr/config.yaml` 或 `--config <path>`）中设置 `telemetry.enabled: false`，或在单次命令中传入 `--no-telemetry` 关闭遥测记录，以便在极端受限环境下完全不产生统计写入。
4. 作为 **Author Agent**，我希望当 `stats/` 目录因磁盘只读或权限受限导致遥测写入失败时，`cr` 仅向 `stderr` 输出一条非阻塞告警而绝不中断评审流程或篡改 `0 / 10 / 20` 语义退出码，以便遥测故障永远不会阻塞研发交付。
5. 作为 `cr` 维护者，我希望每一轮 `cr start` 与 `cr reply` 在完成快照构建与上下文/测试拓扑预编译后立即向 `events.jsonl` 追加 `round_lifecycle` 事件（含 `snapshot_ms`、`context_compile_ms`、变更文件数、变更增删行数及跳过的大/二进制文件数），以便快速定位非模型侧的本地性能瓶颈。
6. 作为 `cr` 维护者，我希望每次外部 `Runner` 调用结束（含成功、跳过、超时、异常、`env_unavailable` 或结构化输出重试）都立即向 `events.jsonl` 追加 `runner_invocation` 事件（含角色标识、来源层级、沙箱模式、目标 `Runner` 与模型名、`duration_ms`、`prompt_bytes`、`output_bytes` 及状态码），以便精确统计各路 **Review Lens** 的延迟与稳定性。
7. 作为人类开发者，我希望当底层 `agy` 或 `codex` 的结构化 JSON 响应原生携带 Token 消耗字段时，`runner_invocation` 事件自动提取并记录 `input_tokens`、`output_tokens` 与 `cached_tokens`（缺失时留空且绝不额外发请求查询），以便在无额外成本前提下跟踪模型开销。
8. 作为 `cr` 维护者，我希望每当引擎护栏生效拦截动作（如缺少验证证据拦截 `fix`、空依据拦截 **Rebuttal**、增量复核锁拦截越界新增 **Finding**（含 `blocking` 与 `advisory`）、重度改写超过 `40%` 触发终审补验、单点停滞触发 **Escalation** 或 `spec_source_not_found` 跳过）时，实时写入 `guardrail_triggered` 事件，以便评估各道护栏的实际触发频率。
9. 作为人类开发者，我希望即便某场 **Review Session** 在运行中途因超时、外部全败（退出码 `1`）或收到中断信号而中止，`events.jsonl` 依然完整保留已发生的事件并追加一条 `session_aborted` 状态记录，以便排障时还原崩溃现场。
10. 作为人类开发者，我希望每场 **Review Session** 抵达闭环终态（`APPROVED`、`ABORTED` 或经 `cr resolve` 完成全部裁决）时，系统自动向 `outcomes.jsonl` 追加一条去重的终态归因记录（总轮数、总耗时、已知 Token 合计、各 **Finding** 终态归因、**Precedent** 压制命中次数及草拟候选判例数），以便零人工打标积累客观质量数据。
11. 作为人类开发者，我希望 `events.jsonl` 与 `outcomes.jsonl` 各自受体积上限保护（默认 `20 MiB`，可配置），超限时自动轮转为同名 `.1` 单份历史备份且不删除旧备份前的正常读取能力，以便长期使用的仓库磁盘占用始终有界。
12. 作为人类开发者，我希望运行 `cr stats` 时能看到清晰紧凑的四段终端诊断报表：① 会话收敛总览（总场数、通过/升级/中止分布、平均与 P95 收敛轮数）；② 耗时与 Token 画像（快照/预编译、各透镜与 **Lead Reviewer** 的 P50/P95 耗时、超时率、`env_unavailable` 率与 Schema 重试率）；③ 各 **Review Lens** 信噪比（`blocking` 总数、`fixed` / `upheld_then_fixed` / `rebuttal_accepted` / `overruled` / `exempted` 分布与 `Precision @ Blocking`）；④ **Precedent** 健康度（每条已生效判例的压制命中次数及长期零命中提示）。
13. 作为人类开发者或自动化脚本，我希望 `cr stats` 支持 `--since <duration|YYYY-MM-DD>`（如 `7d`、`30d`）、`--lens <id>`、`--last <N>` 以及严格单对象 `--json` 输出，以便按时间窗或指定透镜切片分析并接入脚本。
14. 作为新仓库开发者，我希望在尚无任何历史评审数据时运行 `cr stats`（含 `--json`）能优雅展示空状态提示并返回退出码 `0`，而不是报错退出。
15. 作为人类开发者，我希望在开启 `cr stats` 查询时，程序完全只读离线聚合 `~/.cr/repos/<key>/stats/` 目录（含当前文件与 `.1` 备份），绝不触发任何子进程、外部 `Runner` 或网络请求。
16. 作为人类开发者，我希望多进程并发写 `stats/`（如并发子进程收尾）时单行 JSON 记录不会交错撕裂，且解析器对偶发损坏尾行具备容错跳过能力并记录统计告警，以便确保报表长期可用。

## Implementation Decisions

- **隐私、零外发与非阻塞容错硬契约**：
  - 全部统计与事件文件统一落盘于 `~/.cr/repos/<repo-slug>-<hash8>/stats/`（绝不向被审仓库写入任何文件）。
  - **零外发红线**：不引入任何外部遥测 SDK、HTTP 上报端或匿名使用量统计。
  - **零源码明文红线**：所有遥测事件严格采用字段白名单结构化序列化，严禁写入代码内容、Diff 正文、提示词正文、原始报错堆栈全文或环境变量值；`reason` / `error_class` 字段仅允许短枚举码或受长度上限截断且不含源码片段的分类标签。
  - **开关与降级**：支持配置文件 `telemetry.enabled: true|false`（默认 `true`）与单次 CLI 全局标志 `--no-telemetry`；任意写入、建目录或轮转失败均按 best-effort 处理，仅向 `stderr` 打印单行告警，**绝不改变主命令语义退出码**。

- **双流 JSONL 存储模型与 Schema 契约**：
  - **文件一：`events.jsonl`（运行期增量事件流）**
    - 每行一个 JSON 对象，公共必填头字段：`schema_version`（整数，起始为 `1`）、`ts`（RFC3339 UTC 时间戳）、`session_id`、可选 `worktree_id`（仓库在 `~/.cr` 内的 Worktree 短哈希，用于区分不同 Worktree 可能重复的日期序号会话）、`round`、`event_type`。
    - 四类标准 `event_type` 载荷：
      1. `round_lifecycle`：记录 `phase`（`start | reply | resolve | aborted`）、`snapshot_ms`、`context_compile_ms`、`diff_files`、`diff_added_lines`、`diff_deleted_lines`、`skipped_large_or_binary_count`、`resolved_spec_found`（布尔值）以及可选 `abort_reason`；
      2. `runner_invocation`：记录 `role`（如 `lens:spec`、`lens:verification`、`lead_reviewer`）、`lens_source`（`repo | external | vendored | native_cmd | n/a`）、`sandbox_mode`（`repo-read-only | ephemeral-worktree-exec`）、`runner`、`model`、`status`（`ok | skipped | timeout | error | env_unavailable | schema_retry_ok | schema_retry_failed`）、`skip_or_error_code`（短枚举码）、`duration_ms`、`prompt_bytes`、`output_bytes` 及可选 `input_tokens`、`output_tokens`、`cached_tokens`；
      3. `guardrail_triggered`：记录 `guardrail`（`missing_verification_evidence | empty_rebuttal_rejected | delta_scope_lock_filtered | heavy_rewrite_final_sweep | stall_rebuttal_escalated | stall_fix_escalated | max_rounds_escalated | spec_source_not_found`）、`finding_id`（可选）与 `count`；
      4. `session_aborted`：当会话因 `exit 1` 或收到中断信号未能正常落盘状态推进时，记录 `exit_code` 与短错误分类。
  - **文件二：`outcomes.jsonl`（终态归因账本，承接并完整规范 Spec 03）**
    - 在会话首次抵达终态（`APPROVED`、`ABORTED` 或 `cr resolve` 闭环）时追加单行记录；若后续通过人工补判更新终态，支持追加新记录并在 `cr stats` 聚合时按 `(worktree_id, session_id)` 以最新时间戳为准去重（`session_id` 跨 Worktree 全局递增，旧记录缺少 `worktree_id` 时保持向后兼容）。
    - 核心字段：`schema_version`、`session_id`、可选 `worktree_id`、`ended_at`、`final_status`、`total_rounds`、`total_duration_ms`、`total_input_tokens`、`total_output_tokens`、`candidate_precedents_drafted`、`findings` 数组（每条含 `id`、`lenses`、`severity`、`resolution` [`fixed | rebuttal_accepted | upheld_then_fixed | overruled | exempted | advisory_informational | open_aborted`]、`rounds_open`、可选 `rule_ref`）以及 `precedent_hits` 映射（判例 ID → 压制次数）。

- **原子单行追加与定量体积轮转契约**：
  - 每次写入前先将完整单行 JSON（含末尾 `\n`）序列化到内存缓冲，再通过文件互斥锁或 `O_APPEND` 单次写入确保并发下不出现半行交错。
  - 支持在 `config.yaml` 配置 `telemetry.max_file_bytes`（默认 `20 MiB`）；当目标文件写入前已达上限时，将其原子重命名为 `<name>.1`（覆盖旧 `.1`），再新建同名活跃文件继续写入。

- **`cr stats` 只读聚合命令契约**：
  - 支持标志位：`--since <duration|YYYY-MM-DD>`、`--lens <id>`、`--last <N>`、`--session <id>`、`--top <N>`（默认 `10`，仅用于 `--session`）、`--json`；`--session` 与 `--last` 互斥。
  - `--session <id>` 单会话剖析视图：在当前 Worktree 下匹配该会话的事件与终态（`worktree_id` 相同或旧记录为空；当前 Worktree 无匹配时回退到其他 Worktree 的同名会话），输出四桶计费（未缓存输入、缓存写入、缓存命中、输出，各含 tokens 与计价成本 + 记录成本）、可见输出字节 vs `output_tokens` 思考比（`estimated_visible_tokens = visible_output_bytes / 4`、`estimated_thinking_ratio`）、按 `ctxpack_complete`（`true`/`false`/`unset`）分组统计与 Top-N 最贵调用。
  - 数据源读取顺序：同时扫描 `events.jsonl.1` + `events.jsonl` 与 `outcomes.jsonl.1` + `outcomes.jsonl`，按 `session_id` 去重终态记录并容错跳过偶发损坏行（损坏行数计入响应的 `warnings`）。
  - 核心指标计算口径：
    - `Precision @ Blocking = (fixed + upheld_then_fixed) / (fixed + upheld_then_fixed + rebuttal_accepted + overruled + exempted)`（分母为 `0` 时输出 `null` / `N/A`）；
    - 耗时分位数（`p50_ms`、`p95_ms`）按实际执行的调用样本（排除 `skipped`）计算；
    - **Precedent** 健康度：联合读取当前仓库对应的 `<CR_HOME>/repos/<key>/precedents/*.md` 清单与统计账本中的 `precedent_hits`，标记在统计窗口内命中为 `0` 的潜在僵尸判例（不自动删除）。
  - 无任何统计文件或过滤后样本为空时，输出清晰的空状态 JSON/文本并返回退出码 `0`。

## Testing Decisions

- **好测试的核心判准**：
  - 只验证最高层 CLI 对外可观测行为（`<CR_HOME>/repos/<key>/stats/` 目录下的真实 JSONL 记录结构与隐私边界、`cr stats` 的 stdout JSON/文本与退出码 `0`、以及只读故障注入下主流程 `cr start/reply` 行为零退化），不绑定内部计数缓冲器私有实现。
- **被测模块与测试接缝（Primary Seam）**：
  - 复用 **Spec 01 ～ Spec 05** 的 **CLI 入口 + 确定性 `Runner` 替身** 主接缝，在真实临时 Git 仓库与隔离临时 `CR_HOME` 上端到端验证：
    1. **双流完整度与零隐私泄漏测试**：跑通包含多轮修复、一次缺验证证据拦截、一次抗辩采纳、一次 `cr resolve` 与判例压制的会话后，校验 `events.jsonl` 与 `outcomes.jsonl` 精确包含各轮生命周期、各透镜耗时/Token/状态、护栏事件与终态归因，使用特征字符串扫描**断言全部遥测文件中 0 处业务源码、Diff 或提示词明文出现**，且被审仓库 `git status --porcelain` 100% 零变化；
    2. **异常中止与降级事件测试**：注入单透镜超时、`env_unavailable`、**Lead Reviewer** Schema 损坏重试及全败（退出码 `1`）场景，断言即便会话未达 `APPROVED`，`events.jsonl` 仍完整记录故障事件且 `cr stats --json` 精确反映超时率与重试率；
    3. **容错降级与关闭开关测试**：将 `<CR_HOME>/repos/<key>/stats/` 设为只读权限验证 `cr start` 仍按正常退出码完成且仅 `stderr` 输出告警；验证 `telemetry.enabled: false` 与 `--no-telemetry` 下零事件写入；
    4. **体积轮转、过滤切片与空状态测试**：以小阈值配置触发 `.1` 备份轮转后运行 `cr stats --json`，断言跨 `.1` + 当前文件聚合零丢数；验证 `--since`、`--lens`、`--last` 筛选、`session_id` 去重、损坏尾行容错跳过、僵尸零命中判例标记以及空仓库返回退出码 `0`。
- **既有测试先例（Prior Art）**：
  - 统一复用 **Spec 01 ～ Spec 05** 的真实临时 Git 仓库 + 顶层 CLI 驱动表驱动测试夹具。

## Out of Scope

- 向远端 OpenTelemetry Collector、SaaS 平台或自建中心化服务端推送遥测数据（Phase 1 严守 100% 纯本地零外发）。
- 跨多个业务仓库聚合的中心化看板或 Web 可视化 UI。
- 涉及评审质量真机回归的黄金样本集与多轮对抗跑分器（归属 **Spec 04**）。

## Further Notes

- 本规格统一收口并补全了 [Spec 03](../03-escalation-precedents-and-attribution/spec.md) 中原有的 `outcomes.jsonl` 归因数据层，并将 `cr stats` 只读报表提前至 **Phase 1** 交付，使本地观测与调优闭环在 MVP 阶段即可独立运转。
- 全局四层测试策略与共享测试夹具见 [docs/test-plan.md](../../test-plan.md)。
