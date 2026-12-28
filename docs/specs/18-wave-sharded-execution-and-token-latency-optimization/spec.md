# 18: 单轮并发分片（Wave Sweep）、无状态账本主审与 Token/耗时数量级优化

**Status:** ready-for-agent

## Problem Statement

基于本仓 `stats/events.jsonl` 的真实运行期遥测（累计 `261` 次非跳过调用，**`22,583,076` input + `4,088,512` output = `26.67M` Tokens**，总耗时 `31,441s`），在 `54` 文件 / `~3,500` 行规模的多 `Spec` 变更（本仓基于 `0fd065c` 的 `Spec 16–17` 阶段性变更，合入 `0fd065c..b018081`；对照已完成 `16` 轮收敛的 `c44c50a..0fd065c` 实测 `59` 次调用 = **`6.44M` Tokens** / `8,166s`）上，评审开销被**四重结构性乘数**放大至 **`~9.0M` 内部 Tokens（外加外层 Agent 巡检与多批往返 `~2.5M` Tokens）与 `75～85 min` 端到端墙钟耗时**：

1. **串行停顿分批乘数（`Stop-Per-Batch`）**：原 [Spec 10](../10-tracked-batch-review-for-large-diffs/spec.md) 将 `20` 文件 / `1,200` 行的上下文切分单元同时当作与 **Author Agent** 交互停顿的单元，`54` 个文件被切为 `9` 个串行批次并停顿 `9` 次返回 `exit 10`——并发池在单批内大量闲置，前批修改公共函数还会触发后批 `spillover` 返工，同时引入了 `batch_coverage.json`、`defer_arch_to_holistic`、`holistic_final`、`pending_advance` 等逾 `1,500` 行高耦合双状态机。
2. **主审 `--resume` 二次方历史重放与高价过度思考**：`lead_reviewer` 全历史独占 **`8.76M` Tokens（`32.8%`）**（在 `c44c50a..0fd065c` 中占 **`36.9%`**，单次均值 `118k in / 31k out`）。[ADR-0002（已由 ADR-0009 替代）](../../adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md) 旧方案将领域状态绑定在底层 CLI `--conversation` / `--resume` 聊天历史上，而提示词又重复塞入 `<findings_ledger>` 与全量 `<net_diff>`，导致第 16 轮单次飙至 **`244k in / 45k out`**；更严重的是 `gemini-4-carbon-high` 仅做报告归并去重（可见 JSON 仅 `14.1 KB ≈ 3.5k tok`）却空想了 `~28k` 隐藏思考 Token，串行干等 **`388.7s`**。
3. **重型透镜重复拉起与无约束工具轮次放大**：`4` 篇未固定 `Spec` + Go 代码超 `128 KiB` 将 `defer_arch_to_holistic` 单向锁死为 `false`，迫使后续每个纯代码小批重复串行拉起 Carbon `architecture`（`330～502s`/次）与完整 `/tmp/cr-verify-*` 沙箱 `verification`（`98～106s`/次）；同时纯文档批次仍在运行纯代码透镜（`correctness` + `simplification` 在基于 `0fd065c` 的 `Spec 16–17` 变更 Round 1 白耗 **`261k` Tokens**），且常规只读透镜允许 `5` 轮工具探索导致 `10～17 KB` 提示词放大 **`34x～66x`**（如 `r5 correctness` 仅 `10.5 KiB` Prompt 却消耗 `178,457` input tokens）。
4. **外层 Agent 轮询空转**：缺少内置确定性结构硬护栏，外层 **Author Agent** 被迫每 `45～120s` 定时唤醒重发整段 `100k～200k` 主会话上下文巡检模型路由与异常文件泄露，白白叠加数百万监控 Token。

## Solution

在不降低评审质量、不违背 [ADR-0007](../../adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md)（严格保持 `1 Review Lens = 1 Skill`、零极性互搏缝合）、且 **零存量兼容包袱**的前提下，全面切换至 **“单轮内部并发分片（`Wave Sweep`）+ 账本驱动无状态主审（[ADR-0009](../../adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md)）+ 内置确定性护栏”** 的极简单一状态机——在 `54` 文件 / `~150 KiB` 基准上将内部 Token 从 `~9.0M` 压至 **`~820k`（降低 `90.9%`，含外层零轮询总计降低 `~92.8%`）**，墙钟耗时从 `75～85 min` 压至 **`~6.5～8 min`（降低 `~90%`）**：

- **彻底删除旧跨轮停顿分批状态机，统一为单一 `Round 1 -> DeltaDiff Reply` 状态机**：
  - 将 [GLOSSARY.md](../../../GLOSSARY.md) 中新确立的 **Review Shard** 纯粹定义为 Round 1 内部的并发静态审查切分单元（默认 `session.shard_max_diff_bytes: 65536`［`64 KiB` 有效字节］、`session.shard_max_files: 45`、`concurrency: 10`，沿用既有四层物理切批边界绝不混装 `Tier 0` 设计文档、`Tier 1` 源码、`Tier 2` 清单配置与 `Tier 3` 普通文档）。
  - 删除 `batch_coverage.json`、`defer_arch_to_holistic`、`holistic_final`、`pending_advance`、`spillover_diff`、`SessionEnvelope.batch` 以及 `batch_max_files` / `batch_max_lines` / `batch_spillover_inline_max_lines` 配置键。
  - Round 1 在单一 **Review Round** 内并发扫完所有 **Review Shard**，合并产出唯一一份统一的阻塞 **Finding** 清单并一次性返回 `exit 10` 交由 **Author Agent** 通盘修复，彻底消除跨批返工与多道串行停顿屏障。
- **严守 `1 Review Lens = 1 Skill` 与统一满血 `gemini-helium-high`，用精确领域跳过与 `3` 轮工具预算降本**：
  - 保留全部内置透镜独立进程与统一 `gemini-helium-high` 默认模型（经实测核算 `helium-medium` 仅省 `~2%` Token 且代码 PR 墙钟省 `0s`，`standards+simplification` 合批仅多省 `1.8%` Token 且墙钟省 `0s` 却引发指令极性互搏，均已证伪剔除）。
  - **纯文档分片自动跳过纯代码透镜**：对仅含文档/说明（`Tier 0` 设计文档或 `Tier 3` 普通文档、零源码/清单变更）的 **Review Shard**，`correctness`、`simplification`、`security` 与 `verification` 自动记录 `skip_reason: "no_code_changes"` 跳过（`54` 文件 Round 1 立省 `~261k` Tokens）。
  - **收紧常规只读透镜工具轮数预算**：将默认非 `architecture` 静态透镜的批量只读工具预算提示从 `5` 轮收紧至 **`3` 轮**（并要求每轮并行打包查阅，第 `4` 轮强制输出自由 Markdown 报告）。
- **全局单实例 `spec`、单沙箱 `verification`（Go 零 Token 预跑基线 + `5～6` 轮自愈探针）与自适应并发 Carbon `architecture`**：
  - **`spec`（波次全局 `1` 次）**：按全分支变更与规格路径核对需求覆盖度，与各分片并行起跑。
  - **`verification`（波次全局 `1` 次隔离沙箱）**：避免多代码分片并发物化多份 `/tmp/cr-verify-*` 踩踏 CPU/内存；先由 Go 引擎在隔离沙箱内**零 Token** 预跑受影响包窄范围既有测试并注入 `<cr_baseline_test_run>`，再将全部 **`5～6` 轮自愈探针预算**留给 `verification` **Review Lens** 编写对抗性边界探针证伪真 Bug（纯文档/纯注释变更跳过）。
  - **`architecture`（全局自适应并发 Carbon）**：当全分支非样板 `T0 + T1` Diff `<= 160 KiB eff / 240 KiB raw` 时，仅与常规分片**并发**启动 **`1` 次** `gemini-4-carbon-high`（彻底消除按小批串行重复跑 Carbon）；当超过 `160 KiB eff / 240 KiB raw` 时（如 `5x` 巨型重构），按包拓扑切为 `ceil(eff / 140 KiB)` 个 **`<= 140 KiB eff / 210 KiB raw`** 并发分片（每片均 `complete="true"` 完整内联并支持超时零工具单轮兜底重试）。
- **账本驱动无状态 `Lead Reviewer`（零 `--resume` + 已 `fixed` 折叠 + 按结构化风险动态路由 + 分组并行归并）**：
  - 所有 `Lead Reviewer` 调用均设为 **`Ephemeral: true`、`ResumeToken: ""`**（零 `--conversation` / `--resume` 历史滚雪球），领域状态唯一由 `session.json` 承载（每条 `Finding` 记录 `history[]` 保存历轮状态与精简问答原文）。
  - **Round 1 分组并行归并（防 `5x` 超大报告截断）**：汇总报告总字节 `<= 96 KiB` 时单次调用 `gemini-4-carbon-medium`（保留 Carbon 仲裁智商与上位 `ADR` 权衡免疫判断力，砍掉 `carbon-high` `388s` 过度空想）；超过 `96 KiB` 时按 `<= 80 KiB` 切为多组并行执行 `map` 归并，再由 Go 确定性去重合并并分配 `F-xxx` ID。
  - **Round 2..N（`cr reply`）无损折叠与零盲区风险路由**：将已 `fixed` 项折叠为单行回归锚点，完整无损保留所有 `open` / `partial` 项全字段 + `history[]` 原文 + `<author_responses>` + `<delta_diff>`（`<= 64 KiB` 内联，绝不重发全量 `<net_diff>`，保留只读工具按需查阅现态）+ `<empirical_test_run>`。默认 `agy` 下执行严格结构化路由（用户显式配置 `lead_reviewer.model` 时尊重用户配置）：
    - 仅当**全部**待验收未闭环项均不含 `"architecture"` 来源、全为 `action: "fix"`（零 **Rebuttal**）、`<delta_diff>` 未触碰 `Tier 0` 设计/治理文档、`AnalyzeArchitecture(DeltaDiff)` 零新架构信号、未删改测试断言且沙箱实跑全绿时，路由至 **`gemini-helium-high`**；
    - 含 `"architecture"` 项、触碰 `Tier 0` 文档、增量触发新架构信号或实跑失败时，路由至 **`gemini-4-carbon-medium`**；
    - 含任一 **Rebuttal**（抗辩上位法/权衡边界）或触发重度改写终检（`final_check: true`）时，升级至 **`gemini-4-carbon-high`**。
- **单快照会话检查点（`wave_checkpoint/`）与内置前置结构硬熔断（外层零轮询）**：
  - 在 `worktrees/<wt-hash8>/wave_checkpoint/` 下按**全仓完整快照指纹** `(whole_repo_TreeSHA, base_tree_sha, precedents_sha, config_sha, shard_id, lens_id)` 原子缓存本快照内已成功完成的透镜原始输出；`TreeSHA` 或指纹任一字节变化立即清空旧目录（或 `--no-cache` 强制刷新），仅拯救同一工作区快照下偶发单路超时/限流/中断重跑，零跨快照假绿风险。
  - 启动任何 Runner 子进程前 `< 5ms` 执行**零误差结构硬熔断**（违例直接报错退出 `1`）：① 未显式覆写配置时常规透镜禁调 `*carbon*` 模型；② `architecture` 内联区 `0` 普通说明文档、`0` 锁文件；③ 单波次 Carbon `architecture` 分片数 `<= max(1, ceil(UncoveredEff / 140 KiB))`。Token 消耗与放大倍数（`actual_in / est_prompt_tokens`）写入 `events.jsonl` 并在异常高倍放大时发出非阻塞 `warnings[].code = "high_token_amplification"`；另提供可选 `session.max_input_tokens`（默认 `0` 关闭，仅用户显式设正值时超限转 `exit 20` `ESCALATED` 交人裁决）。

## User Stories

1. 作为评审 `50+` 文件多模块重构的 **Author Agent**，我希望 `cr start --json` 在单个 **Review Round** 内按内聚 `64 KiB` **Review Shard** 并发扫完整个工作区并一次性返回全部阻塞 **Finding**，以便我通盘一次修复、只跑一次构建测试并在 `~6.5～8 min` 内收敛，不再经历 `9` 次串行停顿与跨批返工。
2. 作为日常提交 `5～15` 文件变更的开发者，我希望工作区自然落入 `1` 个 **Review Shard** 且全程沿用同一套 `Round 1 -> DeltaDiff Reply` 状态机，无需理解复杂的分批游标或 `holistic_final` 阶段切换。
3. 作为评审包含中文 `Spec` 与协议文档分支的开发者，我希望仅含设计文档或普通说明文档的 **Review Shard** 自动跳过 `correctness`、`simplification`、`security` 与 `verification` 并明确记录 `skip_reason: "no_code_changes"`，避免在零代码分片上白烧数十万 Tokens。
4. 作为注重缺陷与架构质量的技术负责人，我希望所有 Helium 透镜保持统一满血 `gemini-helium-high` 且 `standards` 与 `simplification` 继续严格独立进程运行（恪守 [ADR-0007](../../adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md)），确保指令极性互不污染、`cr stats` 各透镜信噪比归因完全纯净。
5. 作为处理 `72+` 文件或 `250` 文件超巨型重构的维护者，我希望当非样板 `T0 + T1` Diff 超过 `160 KiB eff` 时，`architecture` 自动按拓扑切为多个 `<= 140 KiB eff` 并发 Carbon 分片（零盲区、不串行排队）；当汇总透镜报告总长超过 `96 KiB` 时，`Lead Reviewer` 自动按 `<= 80 KiB` 分组并行归并，绝不截断输出 JSON 或撑爆上下文。
6. 作为关注实证验证能力的开发者，我希望 `verification` 在每波次仅拉起 `1` 个隔离 `/tmp/cr-verify-*` 沙箱，先由 Go 引擎零 Token 预跑受影响包基线单测并注入真实输出，再保留充裕的 `5～6` 轮自愈探针预算给大模型编写对抗性边界探针（绝不因硬卡 `2` 轮而丧失抓出流式边界等深层 Bug 的能力）。
7. 作为经历 `5+` 轮深度修复对齐的 **Author Agent**，我希望 `Lead Reviewer` 不再通过 `--resume` 累加几十万历史思考 Token 或在非终检轮重复发送全量 `<net_diff>`，而是基于 `session.json` 账本无状态执行：将已 `fixed` 项折叠为单行回归锚点，并 `100%` 无损保留未闭环项原文、`history[]` 问答与 `<delta_diff>`。
8. 作为防范“弱主审误判强专家”的架构师，我希望 Round 1 `Lead Reviewer` 固定使用 `gemini-4-carbon-medium`（既保留 Carbon 级上位 `ADR` 权衡免疫与冲突仲裁判断力，又砍掉 `carbon-high` 过度空想的数分钟延迟），而在 Round 2..N 中仅当全部待验收项满足严格纯代码 `fix` 条件时才降级为 `gemini-helium-high`，一旦涉及 `architecture` 项、`Tier 0` 文档、增量架构信号或 **Rebuttal** 立即自动升回 `gemini-4-carbon-medium/high`。
9. 作为在 `config.yaml` 中显式配置了 `lead_reviewer.model` 的团队（含使用 `codex` / `qoder` 的用户），我希望系统尊重我显式指定的模型，仅在默认 `agy` 且未显式覆写时启用自动风险分级路由。
10. 作为遭遇单路透镜偶发超时或网络中断的开发者，我希望在**未改动工作区**直接重跑 `cr start` 时，`wave_checkpoint/` 自动复用本快照内已成功完成的其余分片与透镜结果（`0` Token 秒级恢复）；一旦工作区哪怕改动 `1` 字节或判例/配置发生变更，检查点立即自动失效清空，绝不发生跨快照漏报假绿。
11. 作为需要强制重新执行全量评审的维护者，我希望传入 `--no-cache` 标志即可忽略并清空现有 `wave_checkpoint/` 重新拉起全部透镜。
12. 作为外层调用 `cr` 的 **Author Agent**，我希望 `cr` 在启动任何 LLM 子进程前 `< 5ms` 确定性拦截结构违例（模型错配、普通说明文档/锁文件混入 Carbon、Carbon 分片数超限）并直接报错退出，以便我只需一次后台等待进程结束而**无需定时轮询监控（外层监控 Token 归零）**。
13. 作为控制成本的团队负责人，我希望 `events.jsonl` 持续记录实际 Prompt 字节与放大倍数并在异常高放大时输出非阻塞 `high_token_amplification` 告警；同时我可选在 `config.yaml` 中显式设置 `session.max_input_tokens` 作为硬上限（默认 `0` 不强杀正常评审），超限后安全转入 `exit 20` `ESCALATED` 交由人类决定是否继续。
14. 作为需要保持系统极简可维护的 `cr` 开发者，我希望彻底删除旧 `Stop-Per-Batch` 状态机及 `batch_coverage.json`、`defer_arch_to_holistic`、`holistic_final`、`pending_advance`、`spillover_diff` 等全部冗余概念与代码，使核心评审引擎只保留唯一一套清晰的状态流转。
15. 作为业务仓库维护者，我希望新引入的 `wave_checkpoint/` 与所有临时分片补丁全部经由 `*os.Root` 严格收口在 `<CR_HOME>/repos/<repo-slug>-<hash8>/worktrees/<wt-hash8>/` 内，被审业务仓库及 `.git/` 始终保持 `100%` 物理零写入，且随 Spec 14 孤儿 worktree 回收机制自动清理。

## Implementation Decisions

- **零存量兼容清理清单（删除旧跨轮分批状态机）**：
  - 移除 `batch_coverage.json` 持久化结构、读写/对账逻辑与 `"corrupt_batch_coverage"` / `"missing_approved_blob"` 告警枚举。
  - 移除 `defer_arch_to_holistic`、`holistic_final`、`pending_advance`、`rounds_without_batch_advance`、`batch_start_blob`、`batch_arch_blobs`、`spec_pinned` 分批延迟标记、`spillover_diff` / `round-<k>.spillover.patch` 以及 `SessionEnvelope.batch` 输出字段。
  - 移除 `lens_runs[].skip_reason` 中的 `"deferred_to_holistic_final"` 与 `"handled_in_package_batch"`，统一保留 `"no_code_changes"`、`"no_architectural_signals"`、`"path_filter"` 等精确跳过原因。
  - 移除 `config.yaml` 中的 `session.batch_max_files`、`session.batch_max_lines`、`session.batch_spillover_inline_max_lines` 及 CLI 旧分批重置标志。

- **配置键树与默认值更新**：
  - `session.shard_max_diff_bytes`：整数，默认 `65536`（`64 KiB` 有效字节，校验 `> 0`）。
  - `session.shard_max_files`：整数，默认 `45`（校验 `> 0`）。
  - `session.max_input_tokens`：64 位整数，默认 `0`（`0` 表示仅遥测告警不强杀；正值时累计会话 `input_tokens` 触顶后转 `ESCALATED` 退出码 `20`，`escalation_reason: "token_budget_exceeded"`）。
  - `concurrency`：默认值由 `7` 上调至 `10`（覆盖 `1` 文档分片 + `2` 代码分片并发常规透镜 + 全局 `spec` / `verification` / `architecture`）。
  - `lead_reviewer.model`：默认 `agy` 下由 `gemini-4-carbon-high` 调整为 `gemini-4-carbon-medium`（未在配置文件显式锁定 `lead_reviewer.model` 时启用下方结构化风险动态路由；显式配置时按配置值锁定）。
  - 所有 Built-in Helium 透镜保持统一 `DefaultLensModel = "gemini-helium-high"`，`architecture` 保持 `gemini-4-carbon-high`。
  - CLI 新增 `--no-cache` 布尔标志（仅对 `cr start` 有效，跳过读取并重建 `wave_checkpoint/`）。

- **Round 1 `Wave Sweep` 分片规划与全局并发调度协议**：
  - **四层物理切批边界**：沿用语言无关四层严格切批规则——`Tier 0`（权威设计与治理文档）→ `Tier 1`（业务源码、配对测试、测试夹具与运行时/技能文档资产，按 `depgraph` 包拓扑自底向上聚合）→ `Tier 2`（跨语言 Manifest/Lockfile 与 CI/根目录配置）→ `Tier 3`（普通/豁免非设计文档）；跨层绝不混装。
  - **内聚分片装箱**：同层内以“源码 + 同目录配对测试”为最小内聚单元，按 `shard_max_diff_bytes`（`64 KiB` 有效字节）与 `shard_max_files`（`45`）贪心切分为 `M` 个 **Review Shard**；当 `M == 1` 且仅含单层时直接复用 `round-1.patch`；`M > 1` 时落盘私有 `sessions/<id>/round-1.shard-<m>.patch`。
  - **分片级与波次全局任务派发矩阵（共享 `concurrency: 10` 信号量并发执行）**：
    - `standards`：每个非 `Tier 3` 分片各 `1` 次；`Tier 3` 普通文档分片跳过（`path_filter` / `no_code_changes`）或仅当全仓唯一改动为文档时按规则处理。
    - `correctness`、`simplification`、`security`（命中敏感路径 Glob 时）：仅在含代码/清单/测试的 `Tier 1`/`Tier 2` 分片运行；纯文档 `Tier 0`/`Tier 3` 分片自动记录 `skip_reason: "no_code_changes"` 跳过。
    - `spec`：波次全局仅 `1` 次（全分支维度核对规格覆盖度）。
    - `verification`：波次全局仅 `1` 次隔离 `/tmp/cr-verify-*` 沙箱执行；启动 LLM 前先由 Go 引擎零 Token 预跑受影响包窄范围既有测试并注入 `<cr_baseline_test_run>`，保留 LLM **`5～6` 轮**自愈对抗探针工具预算（纯文档/纯注释变更跳过并记录 `no_code_changes`）。
    - `architecture`：先对全分支执行确定性信号分析（保留既有 4 类信号与硬剔除普通非设计文档规则）。若未触发信号则全局记录 `no_architectural_signals` 跳过；若触发且非样板 `T0 + T1` Diff `<= 160 KiB eff / 240 KiB raw`，则全局并发运行 **`1` 次** Carbon（`complete="true"`）；若超过双上限，则按包拓扑切分为 `ceil(eff / 140 KiB)` 个均满足 `<= 140 KiB eff / 210 KiB raw` 的并发 Carbon 分片（每片独立支持超时零工具单轮兜底重试）。
  - **常规只读透镜工具预算**：非 `architecture` 静态透镜提示词硬工具轮数预算从 `5` 轮收紧至 **`3` 轮**批量并行只读查证（第 `4` 轮禁调工具直接输出 Markdown）。

- **账本驱动无状态 `Lead Reviewer` 与 `> 96 KiB` 分组并行归并**：
  - **无状态执行**：Round 1 与 Round 2..N 调用 `Lead Reviewer` 统一设置 `Ephemeral: true`、`ResumeToken: ""`（不再持久化或复用 `runner_conversations` 中的 `Lead Reviewer` 会话 ID）。
  - **Round 1 分组并行归并**：当全部成功透镜报告拼接字节总和 `<= 96 KiB` 时，单次调用 `gemini-4-carbon-medium` 输出 `new_findings` 与 `suppressed_by_precedent`；超过 `96 KiB`（如 `5x` `250` 文件超巨型重构）时，按 `<= 80 KiB` 稳定切分为 `K` 组报告包并发执行 `Lead Reviewer` 归并，再由 Go 引擎按 `(file, overlapping_line_range, normalized_title)` 确定性合并去重（合并 `lenses[]`、保留最高 `severity` 与 `verification_level`、拼接去重 `evidence`）并统一分配 `F-xxx` ID。
  - **Round 2..N（`cr reply`）账本无损折叠与结构化路由**：
    - `session.json` 内每条 `Finding` 新增可选 `history[]`（记录 `{ round, action, author_summary, reviewer_note, next_status }`，单轮文本无损留存）。
    - 构造 Round 2..N Prompt 时：所有已 `fixed` / `rebuttal_accepted` / `overruled` / `exempted` 闭环项折叠为单行回归锚点（`F-xxx [status] file:start-end title`）；所有 `open` / `partial` / `escalated` 未闭环项**`100%` 原文无损保留**全字段与 `history[]`；仅注入 `<author_responses>`、`<delta_diff>`（`<= 64 KiB` 内联，超限给行号索引由主审只读按需查阅，非 `final_check` 绝不重发全量 `<net_diff>`）与 `<empirical_test_run>`。
    - 默认 `agy`（未显式配置 `lead_reviewer.model`）按以下确定性谓词路由 Round 2..N 模型：
      1. 任一待处理响应为 `action: "rebut"`，或触发重度改写终检（`final_check == true`） → **`gemini-4-carbon-high`**；
      2. 否则，任一待验收未闭环 `Finding.lenses` 含 `"architecture"`，或 `<delta_diff>` 触碰任一 `Tier 0` 设计/治理文档，或 `AnalyzeArchitecture(DeltaDiff)` 触发任一新架构信号，或 `<delta_diff>` 删除了既有测试文件/测试函数断言，或 `<empirical_test_run>` 含真实失败（非 `env_unavailable`） → **`gemini-4-carbon-medium`**；
      3. 否则（纯非 `architecture` 代码 `fix` 且沙箱实跑全绿） → **`gemini-helium-high`**。

- **单快照 `wave_checkpoint/` 检查点与前置结构硬熔断**：
  - **目录布局与原子失效**：位于 `worktrees/<wt-hash8>/wave_checkpoint/`，包含 `manifest.json`（记录当前绑定的 `whole_repo_tree_sha`、`base_tree_sha`、`precedents_sha`、`config_sha`）与按 `<fingerprint_hex>.json` 命名的单个任务原始结果。`cr start` 启动时（或传入 `--no-cache`）若 `manifest.json` 缺失、JSON 损坏或任一指纹字段不匹配，立即原子清空重建该目录；**绝不跨 `TreeSHA` 复用结果**。
  - **前置确定性结构硬熔断（启动任何 LLM 子进程前 `< 5ms` 执行，违例返回 `exit 1`）**：
    1. 默认 `agy` 下未被用户在 `config.yaml` 显式覆写模型的 6 路常规透镜试图使用包含 `"carbon"` 或 `"opus"` 的模型标识时立即阻断；
    2. `architecture` 最终打包内联体 `<cr_inline_production_diff>` 中包含任何非设计普通文档（`Tier 3` 豁免/无标记叙述文档）或锁文件（`T2A`）时立即阻断；
    3. 单波次实际待派发的 Carbon `architecture` 分片数大于 `max(1, ceil(uncovered_eff_bytes / (140 * 1024)))` 时立即阻断。
  - **软性 Token 遥测与可选配额**：每次非跳过 Runner 调用后计算放大比 `actual_input_tokens / max(1, prompt_bytes / 4)`；当常规非 `verification` 透镜单次 `input_tokens > 120000` 且放大比 `> 20x` 时，记录非阻塞 `warnings[].code = "high_token_amplification"`；当 `session.max_input_tokens > 0` 且本会话累计 `input_tokens` 超限时，立即终止后续调用并将当前会话标为 `ESCALATED`（`escalation_reason: "token_budget_exceeded"`，`exit 20`）。

## Testing Decisions

- **好测试的核心判准**：
  - `100%` 离线、零真实大模型调用、零 `time.Sleep`，仅在最高层外部边界断言可观测行为（`cli.Execute` 退出码、`SessionEnvelope` JSON 载荷、`Runner` 替身实际收到的调用次数/模型名/Prompt 文本/标志、`wave_checkpoint/` 磁盘状态与被审仓库字节哈希 `100%` 零写入）。
- **唯一主测试接缝（Primary Seam）**：
  - 复用 `cli.Execute` + `testutil.NewRepoFixture` + 记录全部 `RunRequest` 的确定性 `Runner` 替身，覆盖以下 5 组核心端到端场景：
    1. **`1x` 54 文件单波次收敛与调用计数断言**：构造含 `4` 篇设计文档、`49` 个多包 Go 源码/测试文件与 `README.md` 的临时仓库，验证 `cr start --json` 在单个 **Review Round** 内切为 `3` 个 `Review Shard`（`Tier 0` 文档片 + `2` 个 `Tier 1` 代码片 + 独立 `Tier 3` `README.md`）：断言纯文档分片跳过 `correctness`/`simplification`/`security`/`verification`（`no_code_changes`）、`spec` / `verification` / Carbon `architecture` 各自仅调用 **`1` 次**、Round 1 `Lead Reviewer` 固定使用 `gemini-4-carbon-medium` 且 `Ephemeral: true` / `ResumeToken: ""`、一次性返回全仓阻塞项、`SessionEnvelope.batch` 已不存在。
    2. **`5x` 超大 Diff 并发 `architecture` 分片与 `> 96 KiB` 主审分组归并**：构造 `> 160 KiB eff` 源码 Diff 与总长 `> 96 KiB` 的透镜伪报告，断言 `architecture` 并发切分为多个 `<= 140 KiB eff` 分片（无遗漏文件）、`Lead Reviewer` 并发切分为 `<= 80 KiB` 分组归并并由 Go 确定性去重合并 `lenses[]` 与 `F-xxx` 编号（跨组重叠问题不重复立单）。
    3. **Round 2..N 无状态折叠与结构化风险路由（含 `Verifier >= Finder` 防倒挂）**：在同一会话连续驱动多轮 `cr reply --json`，断言 `ResumeToken` 恒为空、已 `fixed` 项折叠为单行锚点、`open`/`partial` 项与 `history[]` 完整保留、非终检 Prompt 不含全量 `<net_diff>`；逐一验证三种路由矩阵——纯非架构 `fix` + 沙箱全绿走 `gemini-helium-high`、含 `"architecture"` 项或触碰 `Tier 0` 文档或增量触发架构信号或测试失败走 `gemini-4-carbon-medium`、含 `Rebuttal` 或重度改写终检走 `gemini-4-carbon-high`（同时验证用户显式配置 `lead_reviewer.model` 时不被覆写）。
    4. **`wave_checkpoint/` 同快照恢复与零跨快照假绿**：首跑 `cr start` 时注入单个分片透镜超时失败，断言已成功透镜落盘于 `wave_checkpoint/`；未改工作区重跑 `cr start` 断言已完成透镜 `0` 次重复调用直接命中复用（仅补跑失败透镜），而改动任意 `1` 个文件、`precedents/`、`config.yaml` 或传入 `--no-cache` 后重跑立即清空旧检查点并全量重新执行。
    5. **前置结构硬熔断、软性放大告警与 `max_input_tokens` 配额升级**：分别注入默认配置下常规透镜试图调用 Carbon、`architecture` 内联区混入 `README.md`、以及 Carbon 分片数超上限，断言均在启动子进程前返回 `exit 1` 且明确指明违例原因；注入常规透镜高输入 Token 低 Prompt 字节场景验证发出 `high_token_amplification` 告警但不强杀；显式配置 `session.max_input_tokens` 较小正值验证触顶后安全返回 `exit 20`（`escalation_reason: "token_budget_exceeded"`）。
- **既有测试先例（Prior Art）**：
  - 复用现有 CLI 层大规模多包仓库夹具、`cmd_arch_scale_test.go`、`e2e_chaos_test.go` 及 `internal/reviewer` 分批与架构提示词回归测试套件；迁移原依赖 `batch_coverage.json` / `SessionEnvelope.batch` 的旧测试至 `Wave Sweep` 单状态机契约。

## Out of Scope

以下设想已在本轮 `/grill-with-docs` 中经实测数据与四平面自证伪明确证伪或拒绝，**严禁实施**：

- **为常规透镜构建重型预打包 `Evidence Pack` 与纯 Go Tree-sitter（`gotreesitter`）K-Hop 调用图预切片**：基于 `0fd065c` 的 `Spec 16–17` 变更同批次实测对照表明，在 `agy` 自带 `~25～30k`/轮底座与 Prompt Cache 下，已全文内联 `69 KB` 的 `architecture`（`86,487 in`）与未内联仅传路径的 `simplification`（`88,556 in`）输入 Token 仅差 **`2.3%`**（Batch 1 中未内联 `correctness` `118,327 in` 甚至低于已内联 `architecture` `122,101 in`），预塞未用外围代码反而浪费未缓存首轮 Token。
- **合并 `standards + simplification` 为单进程（修订 `ADR-0007`）**：在 `concurrency: 10` 并行池下墙钟收益为 **`0s`**，在 `54` 文件基准上相对 `~9.0M` 基线仅多省 **`1.8%` Token**，却将“捍卫规范红线（`Blocking`）”与“激进删减包装（`Advisory`）”两种相反指令极性混入同一窗口并破坏透镜级故障隔离与 `cr stats` 归因。
- **新增 `--effort` 配置键或将 Helium 透镜降为 `gemini-helium-medium`**：实测 `agy models` 推理强度已编码于模型名中（新增键会产生 `2×2` 冗余冲突）；实测 `standards`/`simplification` 隐藏思考仅 `~9.5k` tokens，切 `medium` 在代码 PR 并行池上墙钟省 **`0s`**、整场 Token 仅省 **`~1.5%～2.1%`**。
- **靠自由 Markdown 哨兵行（如 `CR_LENS_VERDICT: CLEAN`）跳过 `Lead Reviewer`**：外部挂载原生 `SKILL.md` 不认识私有哨兵，存在严重假绿漏报风险。
- **跨 `TreeSHA` 的全局分片结果缓存**：修改上游签名/判例时未改动下游分片会命中陈旧缓存造成静默假绿。
- **向后兼容旧 `batch_coverage.json` / `batch_max_*` 配置与 `SessionEnvelope.batch` 字段**（按决策采用最简洁单一状态机）。

## Further Notes

- 实施本规格时，需按顺序先拆解工单（`/to-tickets spec18`）再分批推进；建议在实施 Spec 18 前先决定是否将当前工作区已通过验证的 Spec 14/16/17 改动提交入库。
- 关联文档：[ADR-0009](../../adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md)（替代旧 `ADR-0002`）、[ADR-0007](../../adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md)（保持不变）、[GLOSSARY.md](../../../GLOSSARY.md)（新增 `Review Round` 与 `Review Shard`）、[architecture-blueprint.md](../../architecture-blueprint.md) 与 [protocol-and-config-schema.md](../../protocol-and-config-schema.md)。

## 自证伪回执

- **[P1 概念与边界]**：通过新增 `Review Round` / `Review Shard` 正交术语彻底删除 `Stop-Per-Batch`、`batch_coverage.json`、`defer_arch_to_holistic`、`holistic_final`、`pending_advance`、`spillover_diff` 等冗杂状态；实测 `agy models` 证实推理等级已编码在模型名内，砍掉冗余 `effort` 字段；算账证伪 `standards+simplification` 合批与 `helium-medium` 降级（均省 `0s` 墙钟、`< 2.1%` Token），原封保留 `ADR-0007` 纯净边界。
- **[P2 不变量与状态演进]**：① 证伪跨 `TreeSHA` 局部缓存（上游改契约/判例会漏报下游假绿），收敛为严格绑定全仓指纹的会话内 `wave_checkpoint/`（任一字节变动即清空）；② 证伪“按 `Arbiter >= Max(Source)` 让 Round 1 主审用 Helium”（无法拦截未触发架构信号但牵涉上位 `ADR`/权衡免疫边界的争议），锁死 Round 1 主审固定 `gemini-4-carbon-medium`、仅在结构化条件全闭合的 Round 2..N 使用 `gemini-helium-high`；③ 证伪 `300B` LLM 摘要与自由文本哨兵跳过主审，改为已 `fixed` 单行折叠 + 未闭环原文与 `history[]` `100%` 无损保留；④ 撤回 `spec` 透镜降级与 `verification` `2` 轮紧箍咒，保住复杂逻辑核对与对抗探针自愈能力。
- **[P3 规模算账与最坏退化]**：`1x`（`54` 文件 / `~150 KiB`，`3` 分片：`1` 纯文档跳过代码透镜 + `2` 代码片）：Round 1 `~765k` Tokens（并行 `~5.5 min`）+ Round 2 `~55k`（`~55s`）= **`~820k` Tokens（较 `9.0M` 降 `90.9%`） / `~6.5～8 min`（较 `75 min` 降 `~90%`）**；`5x`（`250` 文件 / `~600 KiB`）下用 `concurrency: 10` 信号量限流防 `429`、`architecture` 按 `140 KiB` 并发切分防超窗、主审报告 `> 96 KiB` 按 `<= 80 KiB` 分组并行归并防输出 JSON 截断，并取消 `> 1` 沙箱并发编译踩踏（波次全局单沙箱 `verification`）。
- **[P4 故障隔离与可诊断性]**：摒弃拍脑袋线性 Token 硬杀公式（`agy` 底座与多轮修复波动 `3x～5x` 会误杀），硬熔断仅拦截零估算误差的 3 类结构违例（`< 5ms` 报 `exit 1`），Token 放大比改为非阻塞 `high_token_amplification` 告警（可选 `session.max_input_tokens` 默认 `0`）；单路超时由 `wave_checkpoint/` 隔离续跑，绝不浪费已完成分片 Token；外层 **Author Agent** 零定时轮询。
- **已免疫显式权衡（Fixed Point）**：接受 `250` 文件超巨型 PR 首轮需完整并行扫完再一次性返回（`~9～12 min`）而非像旧版扫完前 `4` 个文件就停顿汇报，换取零跨批 `spillover` 返工、零多轮外层上下文重放及单一极简状态机；同时保留默认满血 `gemini-helium-high` 与 `1 Lens = 1 Skill`，放弃 `~2%` 边际 Token 换取零指令极性污染。
