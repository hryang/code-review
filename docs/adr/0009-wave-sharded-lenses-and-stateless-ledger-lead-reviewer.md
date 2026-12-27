# 首轮按内聚分片并发隔离运行 Review Lens 并由账本驱动的无状态 Lead Reviewer 收敛

> **Supersedes:** [ADR-0002](./0002-parallel-isolated-lenses-with-stateful-lead-reviewer.md)（已删除）。

多视角代码评审必须保持不同审查维度（`spec`、`standards`、`correctness`、`simplification`、`security`、`architecture`、`verification`）的上下文物理隔离（遵循 `1 Review Lens = 1 Skill`），同时在大规模变更与多轮对齐中不能稀释注意力、制造多道串行停顿屏障或让底层会话历史随轮次滚雪球。我们决定将 **Review Session** 拆解为两个正交维度：**Review Shard**（单轮内部并发静态审查切分单元）与 **Review Round**（面向 **Author Agent** 的整仓对齐轮次）——在 Round 1 内按 `64 KiB` 内聚 **Review Shard** 并发隔离运行常规 **Review Lens**，同时并发启动全局单实例 `spec`、单沙箱 `verification`（Go 零 Token 预跑基线单测）与按 `160 KiB` 自适应并发切分的 Carbon `architecture`，一次性产出统一的 `session.json` **Finding** 账本；随后由 **Lead Reviewer** 将领域状态完全收口在 `session.json`（Round 2..N 折叠已 `fixed` 项为单行回归锚点、无损保留 `open`/`partial` 项原文与 `<delta_diff>`），每次均通过**无状态单轮 `Ephemeral: true` 调用**执行仲裁（零 `--resume` 历史重放、零非终检 `<net_diff>` 重放），并按风险分级选择模型（Round 1 固定 `gemini-4-carbon-medium`；Round 2..N 仅在全部待验收项为非 `architecture` 代码缺陷、纯 `fix`、未触碰 `Tier 0` 文档、增量零新架构信号、未删测试断言且沙箱实跑全绿时使用 `gemini-helium-high`，否则升至 `gemini-4-carbon-medium`，含 **Rebuttal** 或重度改写终检时升至 `gemini-4-carbon-high`）。

## Considered Options

- **基于底层 CLI `--resume` 会话恢复的有状态 Lead Reviewer（原 ADR-0002 方案，已废止）**：将领域账本状态与底层 CLI 聊天历史强绑定，实测每轮叠加全量历史提示词与数万隐藏思考 Token，引发 $O(R^2)$ 上下文膨胀（第 16 轮单次达 `244k in / 45k out`，全历史 `lead_reviewer` 独占 `8.76M` Tokens / `32.8%`）。
- **按小批次串行停顿往返（原 Spec 10 `Stop-Per-Batch` + `batch_coverage.json` 方案，已废止）**：将 50+ 文件切成 9 个串行批次逐批返回 `exit 10`，制造 9 道串行墙钟屏障（`75+ min`）、跨批修复 `spillover` 返工与 `1,500+` 行双状态机耦合。
- **单一全能 Prompt 或跨极性缝合多个静态透镜**：破坏 `ADR-0007` 的 `1:1` 上游 Skill 挂载与透镜级信噪比归因，且将“严守规范红线（`standards`）”与“激进删减包装（`simplification`）”两类相反指令极性混入同一窗口会造成注意力稀释与规则互搏（54 文件大 PR 仅多省 `1.8%` Token、墙钟省 `0s`）。
- **正则哨兵跳过 Lead Reviewer 或用弱模型（Helium）担任首轮主审**：自由 Markdown 哨兵存在漏报阻塞缺陷的静默假绿风险；首轮由弱模型裁决强模型（Carbon `architecture`）或上位 `ADR` 权衡免疫边界会出现“弱法官误判强专家”倒挂。

## 自证伪回执

- **[P1 概念与边界]**：以 **Review Shard**（单轮内并发切分）与 **Review Round**（跨轮对齐）两正交维度取代有状态串行分批，保持 `1 Review Lens = 1 Skill` 隔离边界。
- **[P2 不变量与状态演进]**：Lead Reviewer 每次调用恒为 `Ephemeral: true`、`ResumeToken: ""`，领域状态只存 `session.json` 账本，消除 O(R^2) 历史膨胀与 `--resume` 依赖。
- **[P3 规模算账与最坏退化]**：Round 1 按 64 KiB shard 并发执行，报告超过 96 KiB 时按 80 KiB 分组并行归并，避免大 diff 下的串行停顿。
- **[P4 故障隔离与可诊断性]**：单个 shard 超时/失败不阻塞其他 shard；全量失败才返回错误，并通过 `lens_runs` 与 warnings 保留可观测性。
