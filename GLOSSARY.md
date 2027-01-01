# Code Review

面向本地编码闭环的多视角、多轮次代码评审上下文，旨在让独立的评审方结合仓库领域规范与历史判例，与编码方对齐代码实现并持续沉淀领域认知。

## Language

**Author Agent**:
负责在目标代码库中实现需求，并根据评审反馈修改代码、提供验证证据或提交 **Rebuttal** 的编码智能体。
_Avoid_: Coding Agent, Writer, 编码器

**Review Lens**:
聚焦于单一正交评审维度（如需求符合度、编码规范、缺陷风险或精简验证）的独立评审视角。每个 **Review Lens** 在隔离上下文中审视代码变更并产出原始发现。
_Avoid_: Review Skill, Checker, Plugin, 子评审器

**Lead Reviewer**:
汇总各 **Review Lens** 的原始发现、依据仓库规范与 **Precedent** 消解视角冲突，并在 **Review Session** 中代表评审方与 **Author Agent** 进行多轮对齐的无状态主审角色。
_Avoid_: Review Agent, Orchestrator, 聚合器

**Review Session**:
围绕一次代码变更从发起初审到最终通过或触发 **Escalation** 的完整多轮对齐生命周期。
_Avoid_: Review Thread, Conversation, 评审任务

**Review Round**:
在 **Review Session** 内，**Author Agent** 提交当前代码变更快照并接收 **Lead Reviewer** 统一裁决反馈的一次完整对齐交互。
_Avoid_: Batch Turn, Iteration, 单批轮次

**Review Shard**:
在单次 **Review Round** 内，为避免大规模变更稀释审查注意力而按模块内聚性切分出的独立并行审查范围，供各 **Review Lens** 分别审视后交由 **Lead Reviewer** 统一汇总。
_Avoid_: Stop Batch, Chunk, 串行批次

**Finding**:
经 **Lead Reviewer** 确认的、指向具体代码变更位置与预期差距的评审问题单，按约束力区分为必须闭环的阻塞项与仅供参考的建议项。
_Avoid_: Issue, Comment, Bug, 评审意见

**Rebuttal**:
**Author Agent** 针对某条阻塞 **Finding** 提交的、附带仓库规范、历史决策或客观实测依据的正式抗辩。
_Avoid_: Reply, Excuse, 解释, 申诉

**Escalation**:
当某条 **Finding** 陷入持续无进展停滞、抗辩僵局或触及未决架构取舍时，挂起当前 **Review Session** 并移交人类裁决的状态。
_Avoid_: Fallback, Handoff, 报错中断

**Precedent**:
从人类对 **Escalation** 的裁决或历史评审反馈中提炼出的、绑定特定模块或路径作用域的评审判例（含必查规则与豁免例外），用于指导后续评审并在成熟后晋升为正式规范。
_Avoid_: Memory, Feedback Log, 历史评论

**Validation Bench**:
以公开 PR 与标注缺陷为任务的离线基准套件；在 `cr` 中由 `cr bench`（单 PR）与 `cr bench suite`（预设子集批量评测）适配。
_Avoid_: Harbor, Benchmark Harness

**Hermetic Sandbox**:
评测时阻断服务端搜索工具与本地非白名单出网、限制子进程文件访问与环境的隔离执行模式；v0.1 在 macOS 使用 Seatbelt，Linux 默认 Fail-Closed。
_Avoid_: Offline Mode, No-Network Flag

**Budget Reservation Ledger**:
并发评测调度中在派发前预留每 PR 保守额度、结算时以实测成本记账并在超预留时停机的预算账本。
_Avoid_: Cost Cap, Token Quota

**Tri-state Falsification**:
**Lead Reviewer** 对输入候选簇给出的三种终态裁决：`confirmed`（触发链可达，保留）、`plausible`（无守卫机制真实存在但触发依赖运行期条件，保留）与 `refuted`（引用可验证源码守卫、类型保证或未改 ADR/Spec 权衡后丢弃）。
_Avoid_: Binary Killed/Kept, 二元证伪

**Stage Diagnostics**:
`cr v2` 零 Token 采集的 Stage 1/2a/2b 与 Advisory 裁剪计数、明细与闭合轨迹，供 `cr bench suite --out` 落盘为有界的 `stage_diagnostics.json`。
_Avoid_: Funnel Log, 调试日志
