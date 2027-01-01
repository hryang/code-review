# ADR-0017: 状态生命周期五视角审查、三态举证倒置证伪器与漏斗归因

- **Status**: accepted
- **Date**: 2027-01-02
- **Refines**: [ADR-0015](./0015-clean-slate-v2-compile-hunt-falsify-prove-pipeline.md)
- **Extends**: [ADR-0016](./0016-bench-hermetic-sandbox-blind-snapshot-and-budget-ledger.md)
- **Related**: [Spec 26](../specs/26-state-lifecycle-contract-tracing-and-three-state-falsification/spec.md)

## Context

在外部 Validation Bench 分布式后端实测复盘中，`26` 个未命中（`6` 个 P1 + `20` 个 P2）里有 **`25/26`（包含全部 `6/6` 个 P1）已经在 ground-truth 文件上产生了评审评论**；其中可追溯并登记 issue ID 的为 `24` 例（`6` P1 + `18` P2）；其余 `2` 个 P2 因原始报告未提供可追溯 issue ID，明确**跳过**，不纳入覆盖门禁。覆盖与验收口径统一为可追溯的 `24/24`（不宣称 `26/26`）。对照 Claude Code `/code-review`（`high` / `max` / `silent-failure-hunter`）提示词机制后可以确认：当前 `cr v2`（[ADR-0015](./0015-clean-slate-v2-compile-hunt-falsify-prove-pipeline.md)）的核心短板并非文件扫描范围不足，而是以下五项结构性问题导致“已定位文件却漏掉深层缺陷或被后置环节吞没”：

1. Stage 1 单遍负向停机契约诱导 Hunter 抓到 1 个表层症状即早停，且泛化的 `<cr_scope>` 禁令抑制了对被改函数内部未改行及 1–2 跳上下游契约的深挖；
2. `20` 行传递闭包聚类与证伪器宽泛合并指令把同函数内独立分支压成一条，二元“证不出必现即砍”又误杀了依赖运行期时序、崩溃窗口或宏展开阶段才显性的真缺陷；
3. 缺少结构化 `failure_scenario` 与 `Fix:` 反事实闭环自检，`400` 字节摘要硬截尾小于官方 Grader 的 `800` 字符窗口，导致只修下游症状或被截断的建议无法通过匹配判据；
4. 200K+ 档位重型 LCU 上限过宽（`18 files / 88 KiB`、固定 `MaxTurns = 6`）放大了多文件 PR 的注意力稀释与跨次波动，单猎手下按文件路径字典序裁剪 `advisory`（上限 `10`）则系统性误裁靠后文件；
5. `session.json` 与 `cr bench suite --out`（[ADR-0016](./0016-bench-hermetic-sandbox-blind-snapshot-and-budget-ledger.md)）缺少阶段漏斗与逐对打分 `pair_scores`，无法区分“未提出 / 门禁过滤 / 证伪误杀或合并 / 裁剪 / `0.55` 擦边惜败”。

## Decision

在保留 [ADR-0015](./0015-clean-slate-v2-compile-hunt-falsify-prove-pipeline.md) 四阶段强类型流水线、零写仓快照锁与 `0` 候选 `0` Token 短路的前提下，作出以下五项精化与扩展（详见 [Spec 26](../specs/26-state-lifecycle-contract-tracing-and-three-state-falsification/spec.md)）：

1. **同上下文五视角审查 + 同函数重暴露范围（`+0` 额外子代理扇出）**：以五视角取代 `ADR-0015` Stage 1 的单遍负向停机契约——**Angle A** 四态资源/连接/持久性生命周期（初始化/空配置/默认值 → 部分态/half-close/resize/部分上报 status → 异常/early-return/失败重试 → 关闭清理/崩溃恢复，明确刷缓冲/mmap ≠ 持久化元数据或文件长度）；**Angle B** 删除行 `-` 与守卫/导出字段/清理逻辑在所有出口路径的重建审计；**Angle C** 上游生产 → 改动点 → 下游消费 1–2 跳契约链；**Angle D** 静默失败与有毒回退（`unknown`/`0`/默认值/目标 spec 冒充生效 status 与读属性副作用）；**Angle E** 对已产生候选的函数执行二遍 Gap Sweep。明确允许标记被改函数内部因改动而重新暴露的未改行及直接联动 1–2 跳调用方/被调方，同时仍严格排除与本次变更毫无因果关系的老代码。
2. **收紧聚类（`dist: 20 -> 6`）+ 三态举证倒置证伪器（`CONFIRMED` / `PLAUSIBLE` / `REFUTED`）+ 独立根因免合并**：同文件行距聚类阈值由 `20` 缩至 `6`；仅当 `(缺陷机制, 触发条件, 代码修复)` 三要素全部重合时才允许合并（Lead 输出 `merges[]` 三个 `*_same` 必须全为 `true`），否则保留为独立 **Finding**；`<= 6` 行同簇不同机制仍须由证伪器拆出多条 Finding。`LeadRound1JSONSchema` 输出闭合覆盖：`new_findings[]` 必填 `failure_scenario`、`verdict`（`confirmed|plausible`）、`impact`（`crash|data_loss|security|correctness|maintainability`）、`source_cluster_ids`（恰好 1 个 anchor cluster ID；同一 anchor 可拆多条 finding）；`refutations[]` 必填 `cluster_id`、`basis`（`guard_line|type_guarantee|adr_quote|no_mechanism`）与条件 `guard_ref`（前三种必须为可验证 `file:line`/`adr:path:line`/`spec:path:line`）；`merges[]` 必填 `target_cluster_id`（须解析到本批恰好一条保留 anchor Finding，拆分多条 Finding 的 anchor 不可作 target，且不得来自被 refuted/merged/suppressed 的 cluster）与 `source_cluster_ids`（不含 target，三要素布尔全真）；`suppressed_by_precedent[]` 带 `cluster_id`；四类终态集合两两互斥且并集覆盖全部输入 cluster，缺失/重复/多源绕过/全 merge 无 target 均为契约失败。Go 侧按来源 cluster `MaxPriority` 与 `verdict`/`impact` 确定性归一化 `severity`（`confirmed`: `MaxPriority<=1 -> blocking`, `P2 -> advisory`；`plausible`: `impact ∈ {crash,data_loss,security} -> blocking`, 其余 `advisory`）；`hasEmpiricalFailure` 时合成 `C-EMPIRICAL` 输入 cluster（追加到第一个 falsifier batch；计入 `stage2_synthetic_*` 计数），确保真实失败测试即使与 Hunter 候选同批也可被覆盖；`0` 候选 `0` Token 短路 `APPROVED` 保持不变。
3. **结构化 `failure_scenario` + `Fix:` 反事实闭环自检 + `750B` 摘要窗口**：要求 Hunter 与 **Lead Reviewer** Round 1 输出非空 `failure_scenario` 与含 `Fix:` 的 `summary`（Go 校验失败按 schema 重试/零工具收尾处理），执行反事实闭环自检；摘要 UTF-8 安全截断上限由 `400B` 扩至 `750B`，`Fix:` 尾段 `<=300` 字节，`failure_scenario <=300` 字节（Round 2 delta 可选缺省）；基准 `comments[].body` 顺序为 `**title** -> summary 非 Fix 前缀 -> Failure scenario -> Fix: 尾段 -> Evidence`，匹配关键段（title + labels + failure_scenario + Fix 尾段）最坏 `80+~40+300+300=720 <= 800` Unicode 字符完整保留，summary 前缀按剩余预算截断，evidence 置于 800 窗口之后另设上限。
4. **聚焦重型 LCU 装箱与非字典序优先级 Advisory 裁剪**：200K+ 档位重型 LCU 由 `18 files / 88 KiB` 收紧为 `8 files / 64 KiB`（保留显式更严格 `session.shard_max_*` 向下钳位），重型 Hunter（primary 与显式 `models.plus[]`）`MaxTurns` 自适应取 `min(10, max(5, 4 + len(lcu.Files)))`；light 保持既有 `normalizedStructuredTurns(StructuredMaxTurns)`（默认 1，bench 默认 2）、`spec_contract` 3、falsifier 4；prompt 渲染实际轮次；`<=8` 文件且有效 diff `<=64 KiB` 才单重型 LCU，10–15 文件字节允许时 2 片（否则继续按 8 文件/64 KiB 拆分）；bench 预留按 `projected_heavy_units=max(1,ceil(changed_files/8))` 与 `adaptive_turn_factor=max(1, ceil(adaptiveMaxTurns/6.0))` 放大 heavy 预算。；`AdvisorySessionCap` 由 `10` 提升至 `15`，排序数据取自 source cluster 元数据：`跨猎手共识数（Hunters 去重并集） > 维度权重（security > correctness > architecture > spec > standards）> 优先级（cluster MaxPriority）与置信度（cluster max confidence）> 具体引证 > 规范路径与行号`；排序在 Round 1 与 Reply 均按会话**活跃 advisory**（`open|partial`；closed 与 `lateBlocking` 保留不参与）重排取前 15 条；被挤出者从 `state.Findings` 活跃列表移除；Round 2 delta 使用 fallback 键（consensus=1、lenses 维度权重、可选 `priority` 默认 2、可选 `confidence` 默认 0.5），输出顺序按排序后顺序，废除单猎手下纯路径字典序淘汰。
5. **零 Token 阶段漏斗留痕（`stage_diagnostics.json`）与逐对打分持久化（`pair_scores` / `issue_best_matches`）**：`Round1Result.StageDiagnostics`（不写入 `session.json`/`cr start --json`，由 bench 回调落盘）与 `prs/<task>/stage_diagnostics.json` 记录 Stage 1 候选数、Stage 2a 丢弃（`invalid_file`/`missing_content`/`off_diff`/`precedent`）、独立 `stage2_synthetic_clusters/candidates`、Stage 2b `stage2b_dropped`（`refuted_with_guard` 非空 `guard_ref` 或 `refuted_no_mechanism`）、`stage2b_merged`、`stage2b_suppressed` 与 `stage2b_kept_*` 计数、`advisory_trimmed` 与最终计数，满足闭合：`stage1_candidates == stage2a_dropped_count + stage2a_surviving_candidates`、`stage2a_clusters + stage2_synthetic_clusters == refuted_clusters + merged_clusters + suppressed_clusters + kept_clusters`、`stage2a_surviving_candidates + stage2_synthetic_candidates == refuted_candidates + merged_candidates + suppressed_candidates + kept_candidates`、`final_kept_findings_emitted == final_findings + advisory_trimmed_findings`；字符串摘要 `<=120` runes、JSON `<=16 KiB`（超限截断明细并置 `truncated:true`，计数不截断）。`grading.json` 保留既有 `unmatchedComments`/`issueResults` 并新增 `pair_scores_source`（`builtin|external_best_only|external_unavailable`）、`pair_scores[]`（按 `(issue_index, comment_index)` 排序；外部 grader 为 `null`）与 `issue_best_matches[]`（`issue_id`、可空 `best_comment_index`/`best_confidence`、`matched`；builtin `matched==(best_confidence!=null && >=0.6)`，external 按 `found` 并由 `confidence`/`matchedComment` 精确反查最小下标），保留单 PR `cr bench` `stdout` 契约。

## Considered Options

- **复刻 Claude Code `max` 档位的 `25–50` 个子代理冷启动扇出**：单 PR 成本飙升至 `$2.5–$6.0`，严重超出团队成本目标与 `$5.00` Validation Bench 预算门槛，予以拒绝。
- **全局放宽 Stage 2a `on_diff` 去扫描未改动历史文件**：无法解决 `25/26` 已命中文件上的漏检问题，反而导致精确率大幅塌缩，予以拒绝。
- **保留 `ADR-0015` 二元证伪器与 `20` 行聚类，仅微调提示词措辞**：仍会把同函数内相邻独立分支折叠吞并，并在有限轮次内误杀崩溃窗口/宏展开阶段缺陷，予以拒绝。

## Consequences

- `ADR-0015` 保持为 `cr v2` 架构基线历史记录不被原地篡改；本 ADR 显式精化其 Stage 1 与 Stage 2 裁决契约，并扩展 `ADR-0016` 的基准可观测性产物。
- `internal/reviewer`、`internal/protocol`、`internal/bench` 与 `internal/cli`（`cr eval --case` 逗号多选与 `Finding.FailureScenario` 检索面）需同步更新提示词、Schema 字段（`failure_scenario`、`verdict`、`impact`、`source_cluster_ids`、`refutations`、`merges`）、聚类/装箱参数、Adaptive MaxTurns、Advisory 排序、漏斗诊断及逐对打分落盘，并配套 [Spec 26](../specs/26-state-lifecycle-contract-tracing-and-three-state-falsification/spec.md) 的洁净室「诱饵 + 目标」双锚点同构回归矩阵；既有 27 条黄金用例测试替身需适配新必填字段但行为期望保持不变。
- 活文档 [protocol-and-config-schema.md](../protocol-and-config-schema.md)、[architecture-blueprint.md](../architecture-blueprint.md) 与 [test-plan.md](../test-plan.md) 同步对齐本决策；`cr` 自审注入 `docs/adr/` 仅包含相对路径名（约 `+78 B`），对运行时 Token 几乎零增量。

## 自证伪回执

- **[P1 概念与边界]**：通过同上下文五视角与三态反证替代多子代理扇出，不放宽无关老代码 `on_diff` 过滤，不改变单 PR `cr bench` `stdout` JSON 协议与多轮会话退出码语义。
- **[P2 不变量与状态演进]**：正例（滚段后长度相等 early-return 漏 fsync、上游旧值聚合覆盖失效、末尾文件凭据泄露）经 `dist=6`、`PLAUSIBLE` 保留、`750B` `Fix:` 闭环与非字典序裁剪完整保活；反例（Clean 等价重构）因无真实缺陷机制仍由 `0` 候选 `0` Token 短路 `APPROVED` 与 `REFUTED` 守卫引用兜底零阻塞误报。
- **[P3 规模算账与最坏退化]**：`1x`（`distributed-12`）仅 12 文件 PR 由 `1 -> 2` 重 LCU（`+1` 次调用），估算 `~$0.98` 评审 + `~$0.15` 打分（`<< $5.00`）；`5x`（`80` 文件大 PR）重 LCU 由 `~5` 增至 `~7–8` 片（`+$0.12~$0.25`），`distributed-54` 估算 `~$5.10` 且仍受 `--max-cost-usd` 预留熔断保护；漏斗与 `pair_scores` 为纯 Go（`+0` Token、`< 2 ms/PR`）。
- **[P4 故障隔离与可诊断性]**：`stage_diagnostics.json`（计数闭合 + 16 KiB 有界）与 `grading.json`（`pair_scores`、`issue_best_matches`，含外部 grader 退化口径）打通“Stage 1 未提出 / Stage 2a 门禁过滤 / Stage 2b 证伪误杀或合并 / Advisory 裁剪 / grader `0.55` 擦边惜败”的归因闭环，并明确 24 例可追溯漏检清单（另 2 个无 ID 的 P2 明确跳过，覆盖与验收统一按 24/24）。
