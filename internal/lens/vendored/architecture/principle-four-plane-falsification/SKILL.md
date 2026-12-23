---
name: principle-four-plane-falsification
description: Four-plane architectural falsification (Concepts & Boundaries, Invariants & State Lifecycle, Scale Math & Worst-Case Complexity, Faults & Diagnosability) and fixed-point convergence laws.
disable-model-invocation: true
---

# Four-Plane Architectural Falsification & Fixed-Point Convergence

本文件是本仓库**四平面架构证伪与不动点收敛方法论**的唯一真相源（Single Source of Truth），同时服务于两种工作模式：

- **设计态（Authoring Mode）**：人类或 **Author Agent** 在撰写新 `Spec`、`ADR` 或重大结构性方案时，用于输出前强制自证伪并在文末附 **3～6 行《自证伪回执》**（参见 `CODING_STANDARDS.md §1.4`）。
- **无头评审态（Review Lens Mode）**：`cr` 内置 `architecture` **Review Lens** 经 `go:embed` 随单二进制打包，在运行期直接内联注入 `<cr_companion_principles>`（零额外工具轮次）并通过 `--add-dir` 只读挂载同源伴生副本（`principle-four-plane-falsification/SKILL.md`，由单测强制校验正文一致），用于对任意外部仓库的设计文档与多包代码演进执行非交互式反例证伪。

---

## 一、四个正交证伪平面（The 4 Orthogonal Planes）

严禁把本表当成“是非打钩清单”。对每一个适用平面，必须尝试构造一个**真实可触发的具体反例（`Trigger -> State Trace -> Broken Invariant`）**；未被击穿的平面保持静默略过，禁止输出“本平面通过”流水账。

| 平面 | 核心拷问 | 典型反例钻探靶点（Falsification Drills） |
| :--- | :--- | :--- |
| **P1. 概念与边界**<br>*(Concepts & Boundaries)* | 新增概念/字段/状态能否删减？维度是否正交？依赖是否单向？ | 尝试删掉新字段或画 `2×2` 正交矩阵暴露冗余/非法组合；检查包依赖 DAG 是否反向倒置或成环；检查是否把内部复杂度转嫁给外层 **Author Agent** 或调用方。 |
| **P2. 不变量与状态演进**<br>*(Invariants & State Lifecycle)* | 空间上有没有漏网路径？沿时间轴推进、重置、崩溃或升级时会丢什么？ | 写明核心不变量并沿 `$T_0 \to \text{多轮演进} \to \text{重置/中断/rebase/人工裁决/版本升级}$` 推演：查孤儿/越界逃逸路径、切批/缓存重置丢语义共识、非原子写盘半成品、旧版持久化 Schema 解析崩溃，以及新改设计文档的“自我豁免”漏洞。 |
| **P3. 规模算账与最坏退化**<br>*(Scale Math & Worst-Case Complexity)* | 每个阈值/容量/超时常数是怎么算出来的？“模块独立”假设崩塌时会怎样？ | **零无推导魔数**：对每个常数写出 `单条开销 × 1x 常规规模` 与 `× 5x 峰值规模` 算式；推演最坏耦合（如一次接口重构波及全仓模块）是否引发 $O(N^2)$ 雪崩重做；核查触顶时是否采用结构化折叠/淘汰/反压而非暴力截尾。 |
| **P4. 故障隔离与可诊断性**<br>*(Faults & Diagnosability)* | 局部依赖超时、权限受限或数据损坏时爆炸半径多大？报错能不能一步定位根因？ | 推演部分子任务超时、只读挂载、磁盘无权限或 JSON 损坏时的降级行为；核查错误链与遥测是否保留具体根因摘要（严禁吞错返回笼统失败消息）；检查清理路径是否遗留孤儿进程或陈旧锁。 |

---

## 二、四条执行与不动点收敛停机律（Execution & Fixed-Point Laws）

1. **现实包络锚定（Bounded Plausibility Envelope）**：
   - 所有反例必须严格落在仓库 `TrustBoundary` 与 `1x～10x` 现实操作包络内（如真实 Git rebase、子进程超时、跨包重构、版本升级）。
   - 严禁编造脱离实际的科幻稻草人反例（如“假设 SHA-256 碰撞”“假设单机百万并发进程”）；构造不出具体触发路径的担忧一律静默丢弃。
2. **高危补丁二阶增量重检（Delta Re-Falsification）**：
   - 每当为修补漏洞而新引入 **`Reset（重置）`、`Cache（缓存）`、`Shard（分片）`、`Cap（限额）`** 四类高危机制之一，必须立刻对该补丁机制本身再执行一次 `P1～P4` 增量重检，防止“修一个洞顺手埋下二阶洞”。
3. **占优直修 vs 权衡亮牌 & 明牌权衡免疫（Trade-off Routing & Immunity）**：
   - **帕累托严格占优**的纯技术漏洞：设计态在输出前直接修正，评审态输出 `blocking`。
   - **非占优工程权衡**（堵 A 损 B，如串行小上下文 vs 并发低墙钟时长）：设计态显式列出权衡分叉、量化代价与推荐项交由人类拍板；评审态标注为架构权衡，供 **Author Agent** 通过 **Escalation**（`exit 20`）交人类 `cr resolve` 裁决。
   - **明牌权衡免疫律**：凡已在 `ADR`、`Spec`（`Considered Options` / `Out of Scope`）、生效 **Precedent**、已采纳 **Rebuttal** 或代码 `shortcut:` 注释中显式声明并承接前提条件的权衡，只要当前现实规模未击穿其声明包络，其固有反面代价自动免疫，严禁跨轮左右互搏。
4. **净复杂度收益与不动点停机（Net-Complexity Payoff & Fixed-Point Halting）**：
   - 仅当 **`真实触发概率 × 故障破坏力 > 修复引入的概念与维护复杂度`** 时才新增机制。对低频且安全退出的边缘故障（不丢数据、不破坏仓库、不静默假绿），优先保留显式 Fail-Safe 报错或重置出口（如 `--batch-reset`），严禁为此叠床架屋。
   - 当第 1 轮全平面扫描与第 2 轮高危补丁增量重检后，不再存在**未声明权衡的 `blocking` 破洞**与**正净收益的高价值改进**，即宣告抵达**工程不动点（Fixed Point）**，立即停机输出。

---

## 三、双模式输出契约

- **设计态（撰写 `Spec` / `ADR` / 重大方案）**：文末附 3～6 行 **《自证伪回执》**，逐项列出草稿阶段自己抓出并已封堵的反例（标注 `[P1..P4]`）及显式保留的已免疫权衡。
- **无头评审态（`cr` `architecture` 透镜）**：每条发现必须包含 `[P1|P2|P3|P4]` 标签、精确文件与行号、`Trigger -> State Trace -> Broken Invariant` 证伪链及最小修复建议；无符合门槛的发现时直接输出“No architectural issues found.”。
