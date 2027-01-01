# 26: 状态生命周期追踪、三态反证证伪器与漏检同构回归体系

**Status:** ready-for-agent

## Problem Statement

基于外部 Validation Bench 分布式后端实测复盘（`26` 个未命中 = `6` 个 P1 + `20` 个 P2，其中 **`25/26`——包含全部 `6/6` 个 P1——在 ground-truth 文件上已经产生评审评论**），并对照本机 Claude Code `/code-review`（`high` / `max` / `silent-failure-hunter`）提示词机制，可以确认当前 `cr v2`（[Spec 24](../24-cr-v2-typed-compile-hunt-falsify-prove-engine/spec.md) / [ADR-0015](../../adr/0015-clean-slate-v2-compile-hunt-falsify-prove-pipeline.md)）的核心短板**不是文件扫描范围太窄**，而是五项机制性漏洞导致“找到相关文件却止步于表层症状或被后置环节吞掉”：

1. **Hunter 单遍早停与 `<cr_scope>` 过度禁令抑制同函数深挖**：现有单遍负向停机契约（`SINGLE-PASS NEGATIVE HALTING CONTRACT`）诱导模型抓到 1 个表层缺陷后即跳过同函数其余分支；同时对未改动 `<cr_scope>` 的笼统禁令吓退了对**被改函数内部未改行**以及**上下游 1–2 跳契约**的联动追踪（如 Kafka `vb-975` 追了同步抛异常跳过清理，却漏了滚段后长度相等提前返回跳过同步、刷 mmap 不等于持久化文件长度）。
2. **`20` 行传递闭包聚类 + 证伪器“合并成 1 条”与二元“证不出必现即砍杀”**：同函数内 `<= 20` 行的独立缺陷被折叠进同一 `<cluster>`，再经证伪器合并指令压成一条评论（如 Envoy `vb-984` 的 half-close EOF、Cilium `vb-1940..2443`、Kubernetes 5 个独立聚合检查）；二元举证倒置（`Assume FALSE until you prove`）也在有限轮次内误杀了依赖运行期时序、崩溃窗口或宏展开阶段才显性的真缺陷（如 Rust `vb-1085`、Kafka `vb-975`）。
3. **缺少 `failure_scenario` + `Fix:` 根因闭环反证与 `400B` 摘要硬截尾**：缺少结构化失败状态链与“仅按 `Fix:` 修改是否仍留漏洞”的反事实自检，导致仅修下游症状的建议（如 vLLM `vb-2270` 只把注册前移却未校验 `unknown` ID、Kubernetes `vb-2519` 只修覆盖条件却漏掉上游已消费旧内存值）无法通过 Validation Bench 单一修复判据（`confidence >= 0.6`）；且 `400` 字节摘要截断小于官方 grader 的 `800` 字符窗口，裁掉了关键边界描述。
4. **重型 LCU 文件上限偏宽（`MaxFiles = 18`、固定 `MaxTurns = 6`）与 `advisory` 字典序误裁**：`10–15` 文件 PR 挤在单个会话内易出现跨次采样波动（如 Daft `vb-1526`），而单猎手下按文件路径字典序 `aPath < bPath` 裁剪超限 P2（上限 `10`），系统性淘汰位于字母序靠后的文件（如 Daft `vb-1861` 唯一未定位文件的凭据泄露）。
5. **四阶段漏斗与逐对打分归因盲区**：`session.json` 与 `cr bench suite --out`（[Spec 25](../25-validation-bench-hermetic-suite-and-budget-guard/spec.md)）均未留存“Stage 1 未提出 / Stage 2a 门禁丢弃 / Stage 2b 证伪误杀或合并 / Advisory 裁剪”的逐候选轨迹，也未保存 `grading.json` 的逐对置信度 `pair_scores`，无法区分 `0.55` 擦边惜败（如 Envoy `vb-984`、vLLM `vb-2270`）与 `0.10` 完全漏报。

**漏检清单状态（供验收口径对齐）**：原始复盘共 `26` 例（`6` P1 + `20` P2），其中可追溯并列出 issue ID 的为 `24` 例（`6` P1 + `18` P2，见 Further Notes）；其余 `2` 个 P2 因原始报告未提供可追溯 issue ID，明确**跳过**，不纳入覆盖矩阵、探针或验收统计。本 Spec 与 Ticket 01/05 的覆盖口径统一为 `24/24`（`6` P1 + `18` P2），不得宣称 `26/26`。

## Solution

吸收 Claude Code `/code-review` 的高召回认知结构、同时坚决拒绝其 `max` 档位 `25–50` 次独立子代理冷启动的成本爆炸，在不放宽 `on_diff` 历史老代码过滤前提下，实施五项正交改进与一套同构洁净室回归体系：

1. **Hunter 同上下文 5 视角 + 同函数二遍 Gap Sweep（`+0` 额外调用）**：
   - 明确声明**被改函数内部的未改行**以及**被改值的直接上游生产者 / 下游消费者（1–2 跳）**在改动重新暴露或消费时均属于审查范围；
   - **Angle A — 四态资源与连接生命周期矩阵**：凡涉及文件/mmap、连接/流、锁/租约、对账缓存或引用计数，逐态推演 `① 首次初始化/空配置/默认值 → ② 部分态（half-closed / 缩容 resize / 部分上报 status） → ③ 异常/提前返回（early-return）/失败后重试 → ④ 关闭清理/崩溃恢复（刷内存缓冲 ≠ 持久化元数据或文件长度）`；
   - **Angle B — 删除行与守卫审计**：逐条核对 `-` 删除/替换的条件、字段或清理逻辑，确认原不变量在**所有出口路径**均已重建；
   - **Angle C — 上游生产 $\to$ 改动点 $\to$ 下游消费契约链（1–2 跳）**：向上游核查入参是否已被旧状态聚合或处于宏展开前阶段，向下游核查返回值/URI 是否携带凭据泄露、分配 ID 是否与硬编码契约失配、导出字段删除是否破坏调用方；
   - **Angle D — 静默失败与有毒回退审计**：核查查找/解析/注册失败时静默回退 `unknown`、`0`、默认值或以目标 `spec` 冒充生效 `status`，以及读取属性产生共享状态副作用；
   - **Angle E — 同函数二遍 Gap Sweep（反“抓一漏二”）**：明确“某函数发现第 1 个缺陷代表此处缺陷密度高，绝不是跳过该函数的理由”，输出 JSON 前重扫已出候选的函数，核对兄弟分支与另一条关闭/失败路径。
2. **收紧聚类半径（`20 -> 6` 行）+ 三态反证证伪器（`CONFIRMED` / `PLAUSIBLE` / `REFUTED`）+ 独立根因免合并**：
   - 将行距聚类阈值从 `20` 缩至 `6`，防止同函数不同分支被传递闭包压扁；同簇内独立机制仍须由证伪器按三要素规则保留为独立 Finding；
   - 仅当 `(同一缺陷机制, 同一触发条件, 同一代码修复)` 三要素全部重合时才允许合并，否则必须保留为独立 **Finding**；
   - **Lead Reviewer** 证伪器由二元“证不出即砍”改为三态举证倒置：
     - `CONFIRMED`（触发链明确可达）：保留（按来源候选簇最高优先级 P0/P1 $\to$ `blocking`，P2 $\to$ `advisory`）；
     - `PLAUSIBLE`（源码中缺陷机制真实存在且无守卫，仅运行期时序/崩溃窗口/配置触发不确定）：**保留不丢弃**（`impact` 为 `crash`/`data_loss`/`security` 保留 `blocking`，其余归 `advisory`）；
     - `REFUTED`：**必须引用源码中真实守卫行、类型保证或未改 ADR/Spec 权衡原文**方可丢弃；源码不存在对应缺陷机制的纯臆测仍判 `REFUTED`。
3. **结构化 `failure_scenario` + `Fix:` 反事实闭环自检 + 摘要窗口扩至 `750B`**：
   - 要求 Hunter 与 **Lead Reviewer** Round 1 输出具体 `failure_scenario` 与以 `Fix:` 结尾的修复范围，并执行反事实自检：*“假设作者只按所写 `Fix:` 修改，重新推演 `failure_scenario`——若上游旧值仍流入或查找失败仍回退 `unknown`，必须将上游/校验一并纳入当前 **Finding** 与 `Fix:`。”*
   - 将摘要截断上限由 `400B` 提升至 `750B`，在基准 `comments[].body` 中完整拼入 `failure_scenario` 与 `Fix:`，并保证匹配关键字段位于官方 Grader `800` 字符窗口内。
4. **聚焦重型 LCU 装箱（`MaxFiles: 18 -> 8`、`HardBytes: 88 KiB -> 64 KiB`、自适应重型 `MaxTurns = min(10, max(5, 4 + len(Files)))`）+ 优先级感知 Advisory 裁剪（上限 `10 -> 15`）**：
   - `<= 8` 文件常规 PR 仍维持单重型 Hunter 零额外拆片，`10–15` 文件且有效 diff 字节允许时拆为 2 个高专注度单元（否则按 8 文件/64 KiB 继续拆分）以收敛采样波动；
   - 废弃单猎手下按文件路径字典序 `aPath < bPath` 淘汰规则，改为按 `跨猎手共识 > security/correctness 维度 > 优先级与置信度 > 具体引证 > 路径` 排序，避免后半段文件（如凭据泄露）被误裁。
5. **零 Token 四阶段漏斗留痕（`stage_diagnostics.json`）与逐对打分落盘（`pair_scores`）**：
   - 记录 Stage 1 原始候选、Stage 2a 门禁丢弃（含 `off_diff` / `precedent` 原因）、Stage 2b 证伪丢弃/合并轨迹与 Advisory 裁剪清单；
   - 在 `grading.json` 中落盘全量 `pair_scores` 以及每条未命中 Ground Truth 的最高匹配评论与 `confidence`，彻底打通归因边界。

**正反例状态链**：
- **正例链（持久性 + 上游旧值闭包）**：`Trigger`：Diff 修改索引关闭/同步或 Pod 缩容资源覆盖 $\to$ `State Trace`：Angle A 沿异常跳过与滚段后长度相等 early-return 双路径追踪并区分刷 mmap 与持久化文件长度，Angle C + `Fix:` 反证追出上游聚合已消费旧内存值，Angle E 复扫补齐兄弟分支；`dist=6` 聚类与三态证伪器以 `PLAUSIBLE`/`CONFIRMED` 保留全部独立 **Finding**（`<= 750B` 完整 `Fix:`）$\to$ `Consequence`：命中 Grader 单一修复判据（`confidence >= 0.6`）。
- **反例链（Clean 等价重构防噪）**：`Trigger`：纯函数提取等价重构且原有守卫完整保留 $\to$ `State Trace`：Angle B 验证原不变量在全部出口重建，无真实缺陷机制，Hunter 输出 `{"findings":[]}` $\to$ `Guard`：Stage 2b 保持 **0 候选 `0` Token 短路 `APPROVED`**；偶发弱假说因引用源码明确守卫被判 `REFUTED`，保持零阻塞误报。

**定量算账（`1x` 常规 6 文件 PR / `distributed-12` vs `5x` 80 文件大 PR / `distributed-54`，`k=1`）**：
- **`1x`**：5 视角 + `Fix:` 反事实提示约增 `~650` 输入 Tokens/LCU（会话内多轮工具命中前缀缓存）；`distributed-12` 中 11 个 `<= 5` 文件 PR 调用数不变（仍为 `1` 重 Hunter），仅 Daft（12 文件）从 `1 -> 2` 重 Hunter（整套仅 `+1` 次调用）；`sonnet-5`/`gpt-6.2-sol` 整套估算由 `~$0.85` 增至 `~$0.98`（含打分总计 `~$1.15 << $5.00`），墙钟增量 `< 20 s`。
- **`5x`**：80 文件大 PR（约 48 个生产重文件）重 LCU 由 `~5` 片增至 `~7–8` 片（`+2~3` 次 Hunter，`+$0.12~$0.25`）；`distributed-54` 在 Sol/Sonnet 下约 `~$5.10`（仍受 `--max-cost-usd 5.0` 悲观预留熔断保护）。漏斗与 `pair_scores` 序列化为纯 Go，`+0` Token、`< 2 ms/PR`。

## User Stories

1. 作为评审分布式后端的工程师，我希望 Hunter 在同一会话内沿初始化、部分态、异常/early-return 与关闭/崩溃恢复四态推演资源与连接逻辑，以便捕获滚段后跳过同步、half-close 误判 reset 与重启恢复损坏等 P1 缺陷。
2. 作为审查被改函数的开发者，我希望被改函数内部的未改行不再被 `<cr_scope>` 规则误禁，以便重新暴露的既有隐患和条件分支缺口能被如实报告。
3. 作为审查删除或重构代码的维护者，我希望 Angle B 逐行审计 `-` 删除的守卫、导出字段和清理路径，以便在缺失重建或破坏调用方时立即告警。
4. 作为处理跨层状态传递的工程师，我希望 Angle C 自动上下追踪 1–2 跳的数据来源与消费端契约，以便抓到上游旧值聚合、宏展开前 discriminant 假设、返回 URI 凭据泄露与 ID 硬编码失配。
5. 作为避免线上静默错误的值班工程师，我希望 Angle D 专门审计查找/注册失败回退 `unknown`/`0`/旧默认值的有毒回退与读属性副作用，以便阻止静默错误推理或错误状态覆盖。
6. 作为遭遇“抓一漏二”的评审用户，我希望 Angle E 强制对已产生候选的函数执行同函数二遍 Gap Sweep，以便不会在发现第一个浅层缺陷后就草率放弃其余独立缺陷。
7. 作为评审高缺陷密度函数的开发者，我希望聚类行距从 `20` 缩至 `6` 且证伪器仅在机制/触发/修复三者全同时合并，以便同函数内的独立状态分支不会被折叠吞并。
8. 作为排查时序竞态与崩溃恢复缺陷的用户，我希望 **Lead Reviewer** 采用三态反证（`CONFIRMED`/`PLAUSIBLE`/`REFUTED`），且无明确源码守卫引用时不得丢弃机制真实的 `PLAUSIBLE` 缺陷，以便消除误杀。
9. 作为提交 Clean 等价重构的开发者，我希望无真实缺陷机制的纯臆测仍被 `REFUTED` 且 0 候选时继续保持 `0` Token 短路 `APPROVED`，以便不会引入误报膨胀。
10. 作为使用评审建议直接修代码的 **Author Agent**，我希望每条 **Finding** 都包含 `failure_scenario` 和经过反事实闭环自检的 `Fix:`（`summary` 上限 `750B`，其中 `Fix:` 尾段 `<=300B`），以便一次修改即可彻底根治上下游问题而非只打补丁。
11. 作为评审 `10–15` 文件 PR 的用户，我希望重型 LCU 收紧为 `MaxFiles = 8` / `HardBytes = 64 KiB` 并按文件数自适应分配轮次，以便消除注意力稀释与跨次采样波动。
12. 作为提交多文件安全相关改动的开发者，我希望 Advisory 裁剪按共识、维度（`security`/`correctness` 优先）、优先级与引证排序并将上限设为 `15`，以便字母序靠后的文件不会因字典序被系统性裁掉。
13. 作为在 Validation Bench 上调优的评测工程师，我希望 `cr bench suite --out` 输出 `stage_diagnostics.json`，以便一步判断每个漏检究竟是 Stage 1 没提、Stage 2a 被滤、Stage 2b 被砍/被并，还是被 Advisory 裁剪。
14. 作为复盘擦边未命中（如相邻关闭场景或部分重叠修复）的评测工程师，我希望 `grading.json` 完整保存逐对 `pair_scores` 与每条未命中缺陷的最高匹配评论置信度，以便快速定位 `0.55` 边界样本。
15. 作为担心模型记题和基准污染的维护者，我希望针对这 26 个漏检设计的是**零源码拷贝、零 canary 复制的洁净室同构回归用例**，以便长期稳定防回归而不污染评测公平性。
16. 作为在本地或 CI 执行回归的工程师，我希望同构黄金探针和白盒单测严格区分 Layer 1（`$0` 离线 `-race`）、Layer 2（`~$0.35–0.45` 合成探针活跑）与 Layer 3（`~$0.60` 定向 6-P1 A/B 复测），以便低成本迭代。

## Implementation Decisions

### 1. `internal/reviewer` 提示词、聚类、三态证伪与装箱策略

- **Hunter 契约升级**：移除单遍负向停机措辞，改为同上下文 5 视角（Angle A 四态生命周期、Angle B 删除行/守卫审计、Angle C 1–2 跳上下游契约链、Angle D 静默失败与有毒回退、Angle E 同函数二遍 Gap Sweep）；明确放行被改函数内未改行及直接联动上游/下游；仍严格禁止报与本次变更毫无因果关系的老代码；`<cr_hunter>` prompt 中的 `MaxTurns` 必须渲染实际生效值（heavy 为自适应值、light 为 `StructuredMaxTurns` 归一化值、`spec_contract` 为 3），不能继续硬编码 `6` 或 `1`。`HunterOutputSchema` 同时适用于 `hunter`、`spec_contract` 与 `models.plus[]` 副猎手；`buildSpecContractPrompt` 必须同步要求非空 `failure_scenario` 与含 `Fix:` 的 `summary`，不得因共享 Schema 导致 `spec_contract` 阶段必然校验失败。
- **候选与裁决 Schema 扩展（精确契约）**：
  - `HunterOutputSchema.findings[]` 必填 `failure_scenario`（非空，折叠空白后 UTF-8 安全截断上限 `300` 字节）与 `summary`（须含 `Fix:`，Go 侧做非空与 `Fix:` 标记校验；`failure_scenario` 同时进入 `renderClusterBlock` 与 falsifier batch 字节预算）。**校验与重试语义**：既有 `RunWithSchemaRetry` 只检查顶层 `required`，因此在 `runWithZeroToolFallback` 之外新增 Go 侧 Post-Parse Contract Validator：解析后校验全部嵌套必填/枚举/覆盖闭合/`severity` 一致性/`guard_ref` 语法；失败时以追加“contract validation errors”后缀的 prompt 重新调用 Runner 一次（`DisableTools=true`、`MaxTurns=StructuredMaxTurns`、`Ephemeral=true`，正常累计 tokens/cost/invocation），仍失败则该阶段失败；该重试与现有顶层 JSON Schema 重试独立计数、最多各一次，不再叠加额外 rescue。`HunterFinding`、`hunterCandidate`、`protocol.Finding`、`LeadNewFinding` 新增 `failure_scenario`/`FailureScenario`；Round 2 `LeadDeltaFinding` 增加**可选** `failure_scenario`（缺省时 `Finding.FailureScenario` 为空，保持既有 Round 2 状态机与退出码不变）。
  - `LeadRound1JSONSchema` 顶级必填数组：`new_findings`、`refutations`、`merges`、`suppressed_by_precedent`。
    - `new_findings[]` 必填：原有字段 + `failure_scenario`（非空，`<=300` 字节 UTF-8 安全截断）、`verdict`（`confirmed` | `plausible`）、`impact`（`crash` | `data_loss` | `security` | `correctness` | `maintainability`）、`source_cluster_ids`（非空且数组内无重复，引用本批 `<cluster id="...">`）；`summary` 含 `Fix:`。
    - `refutations[]` 必填：`cluster_id`、`file`、`start_line`、`end_line`、`title`、`reason`、`basis`（枚举 `guard_line` | `type_guarantee` | `adr_quote` | `no_mechanism`）、`guard_ref`（当 `basis` 为前三种时必填且须符合严格语法，`basis=no_mechanism` 时可为空）；**`guard_ref` 严格语法**为以下之一：`<repo-relative-path>:<line>`（路径必须在快照 TreeFS 存在且行号在文件行数内）、`adr:<path>:<line>` 或 `spec:<path>:<line>`（目标文件必须为未改 ADR/Spec 路径且行号合法）；Go 校验语法/存在性/行号范围，符号或守卫语义正确性由模型负责，禁止无行号的自由文本或裸路径；纯臆测（`no_mechanism`）可无 guard_ref 但仍须给出 `refutations[]` 条目。
    - `merges[]` 必填：`target_cluster_id`、`target_title`（traceability）、`source_cluster_ids`（非空且**不含 target_cluster_id**）、`mechanism_same`、`trigger_same`、`fix_same`（后三者必须均为 `true` 才允许合并）；任一为 `false` 的合并声明非法。
    - `suppressed_by_precedent[]` 必填字段在原有 `precedent_id`/`lens`/`reason` 基础上新增 `cluster_id`；`reason` 非空。
    - **覆盖闭合校验（支持同簇拆分，禁止静默丢弃）**：
      1. 每个 `new_findings` 条目的 `source_cluster_ids` 必须**恰好包含 1 个** anchor cluster ID（不得多源合并，不得为空）；同一 anchor cluster 可被多条 `new_findings` 引用以表达同簇不同机制拆分，但同一条 finding 内不得重复；
      2. 每个 `merges` 条目的 `target_cluster_id` 必须解析到本批**恰好一条** `new_findings` 的 anchor cluster（该 anchor 若被拆为多条 Finding 则不得作为 merge target），且该 target 不得同时出现在 `refutations[].cluster_id`、`merges.source_cluster_ids` 或 `suppressed_by_precedent[].cluster_id` 中；所有 `merges.source_cluster_ids` 组成被合并集合，被合并 source cluster 元数据只并入该唯一 target Finding；
      3. 四类终态集合 `A = 全部 new_findings 的 anchor cluster 集合`、`R = refutations[].cluster_id 集合`、`M = merges.source_cluster_ids 并集`、`S = suppressed_by_precedent[].cluster_id 集合` 必须两两互斥且 `A ∪ R ∪ M ∪ S == 本批全部输入 cluster ID`；
      4. 违反任一条件（包括全 merge 无 target、target 被 refute、多源绕过 merges、缺失/重复/未知 cluster ID）均为契约失败，走 §1 Post-Parse Contract Validator 重试一次，仍失败则本批失败，禁止证伪器静默丢弃候选。
  - **经验验证合成 cluster 路径**：只要 `hasEmpiricalFailure(verifyOut)` 为真（无论 `gate.Clusters` 是否为空），Go 即合成一个输入 cluster `C-EMPIRICAL`（`MaxPriority=1`、`Hunters=["verification"]`、`Dimensions=["verification"]`、`candidate_count=1`，file/line 取实证报告解析值，缺省 `verification:1`），并将其追加到**第一个** falsifier batch 的 `<candidate_clusters>`（若无 batch 则创建仅含该 cluster 的 batch）；它参与该 batch 的覆盖闭合校验（`new_findings/refutations/merges/suppressed` 必须覆盖），并单独计入诊断的 `stage2_synthetic_clusters=1`、`stage2_synthetic_candidates=1`，不并入 `stage1_candidates`/`stage2a_surviving_*`；`len(gate.Clusters)==0` 且无 empirical failure 时普通 0 候选仍维持 `0` Token 短路。
  - **确定性 severity 归一化**：Go 侧按来源 cluster 的 `MaxPriority` 与 `verdict`/`impact` 重算最终 `severity`（`confirmed`：`MaxPriority <= 1` → `blocking`，`MaxPriority == 2` → `advisory`；`plausible`：`impact ∈ {crash, data_loss, security}` → `blocking`，否则 `advisory`）；若模型输出 `severity` 与重算结果不一致，按 schema 契约失败重试一次。
  - **摘要窗口与归一化**：`leadMaxSummaryBytes` 由 `400` 放宽至 `750` 字节（UTF-8 安全截断，不切坏 rune）；`normalizeLeadFindingSummary` 保留 `Fix:` 尾部，并将 `Fix:` 尾段自身限制为 `<= 300` 字节（超长则 UTF-8 安全截断尾段并省略号）；`failure_scenario` 归一化为 `<= 300` 字节。Hunter 的 `failure_scenario` 传入 `renderClusterBlock` 供证伪器核验。
- **聚类与独立根因保留**：`gateClusterLineDist` 从 `20` 收缩至 `6`（仍为相对当前簇 span 的传递闭包，不改为硬跨度上限；探针 `8–18` 行两缺陷之间不得存在可传递链的中间候选）；合并仅允许 `merges` 三要素全为 true 且 target 为保留 anchor；同簇内不同分支/不同失败路径按三态裁决拆成多条独立 **Finding**。`dist <= 6` 聚类仍会把相邻候选放入同一 `<cluster>`，因此测试须同时覆盖：(a) `8–18` 行距离的独立缺陷不再被聚类折叠；(b) `<= 6` 行同簇内不同机制的缺陷经证伪器产出多条独立 Finding（同一 anchor cluster 出现在多条 `new_findings`）。
- **三态反证策略**：`CONFIRMED`/`PLAUSIBLE` 保留规则与确定性 severity 如上；`REFUTED` 必须经 `refutations[]` 记录（`basis=guard_line|type_guarantee|adr_quote` 时必须提供可验证 `guard_ref`；`basis=no_mechanism` 除外）；Clean 变更 0 候选保持 `0` Token 短路 `APPROVED`。
- **重型 LCU 装箱与自适应轮次**：200K+ 档位重型 LCU `HardBytes` 由 `88 KiB` 收紧为 `64 KiB`、`MaxFiles` 由 `18` 收紧为 `8`；保留显式更严格配置 `session.shard_max_diff_bytes`/`session.shard_max_files` 的向下钳位；`<= 8` 文件常规 PR 保持单一重型 Hunter；重型 Hunter（primary 与显式 `models.plus[]` 副猎手）`MaxTurns` 动态取 `min(10, max(5, 4 + len(lcu.Files)))`（`lcu.Files` 为去重文件数）；light hunter 保持既有 `normalizedStructuredTurns(StructuredMaxTurns)`（默认 1，bench 默认 2）不得硬编码为 1；`spec_contract` 为 3、falsifier 为 4；prompt 必须渲染实际生效轮次。
- **装箱口径与预算联动**：`<= 8` 文件且有效 diff `<= 64 KiB` 时才保证单一重型 LCU；`10–15` 文件仅在有效 diff 字节允许时拆为 2 片，否则按 `MaxFiles`/`HardBytes` 双条件继续拆分。Spec 25 预留公式在本规格中扩展：`projected_heavy_units = max(1, ceil(changed_files / 8))`（无 changed_files 时按 1），`adaptive_turn_factor = max(1, ceil(adaptiveMaxTurns / 6.0))`（浮点向上取整，6→1、8→2、10→2，纳入数值单测），`heavy_call_budget = base_heavy_call_budget × projected_heavy_units × adaptive_turn_factor`；仍为启发式预留，超预留按 Spec 25 `reserve_overrun` 处理。
- **Advisory 排序与容量（精确数据来源）**：`AdvisorySessionCap` 由 `10` 提升至 `15`。`LeadNewFinding`/`Finding` 透传 `source_cluster_ids` 对应的聚类元数据（`source_hunters`、`cluster_max_priority`、`cluster_max_confidence`；经 `merges` 合并进来的 source cluster 元数据并入目标 Finding 的排序输入）；排序键依次为：
  1. `跨猎手共识数` = 所有 source cluster 的 `Hunters` 去重并集数量降序；
  2. `维度权重` = 所有 `lenses` 中最高权重（`security=5 > correctness=4 > architecture=3 > spec=2 > standards=1 > unknown=0`）；
  3. `优先级` = source cluster 的最小 `MaxPriority` 整数（P0 最高）升序，然后 `置信度` = source cluster 候选最大 `confidence` 降序；
  4. `具体引证`：非空 `rule_or_spec_ref` 或含具体 `path:line` 的 `evidence` 优先；
  5. `规范路径` UTF-8/字节字典序、`start_line`、`end_line`、`title`、原始顺序。
  排序与裁剪按 **Review Session** 的**活跃 advisory**（`status ∈ {open, partial}`；`fixed`/`rebuttal_accepted`/`overruled`/`exempted` 与 `lateBlocking` 不参与淘汰且不计入 15 上限）执行：Round 1 入账与 Reply 增量入账均把已有活跃 advisory 与新增活跃 advisory 合并重排，保留前 15 条并保持既有 Finding ID（输出顺序为排序后顺序，不承诺保留输入相对顺序）；被挤出者从 `state.Findings` 活跃列表移除（不改变会话状态/退出码），不保留为 `fixed` 等误导状态。Round 2 `LeadDeltaFinding` 无 source cluster 时按确定性回退键参与排序：`consensus=1`、维度权重取 `lenses` 最高权重、`priority` 取新增可选字段 `priority`（缺省 2）与 `confidence`（缺省 0.5），`LeadDeltaFinding` 可选透传 `failure_scenario` 与上述可选字段；若 `priority`/`confidence` 缺省不改变既有 Round 2 状态机。

```json
{
  "failure_scenario": "segment rolled so currentLen == flushedLen -> close() early-returns without fsync(dir/len) -> crash restores preallocated zero-filled tail",
  "verdict": "plausible",
  "impact": "data_loss",
  "source_cluster_ids": ["C-001"],
  "summary": "Index durability is skipped on normal close after rolling. Fix: persist/fsync both mmap contents and truncated file length on close/roll regardless of length equality, and verify length on recovery."
}
```

### 2. `internal/protocol`、`internal/reviewer` 阶段漏斗可观测性

- `Round1Result` 增加可选 `StageDiagnostics *StageDiagnostics`（零 Token 采集），不写入 `cr start --json`/`session.json`（避免膨胀会话账本），由 bench 通过 `OnRound1Result` 获取并落盘；`cr bench` 单 PR `stdout` 契约不变。
- 诊断结构精确定义（数组条目按序；每个条目含 `candidate_count` 表示代表的原始 Hunter 候选数；所有字符串摘要截断 `<= 120` runes；序列化总字节 `<= 16 KiB`，超限时截断明细数组并置 `truncated: true`，计数字段永不截断）：
```json
{
  "schema_version": 1,
  "truncated": false,
  "stage1_candidates": 4,
  "stage2a_dropped_count": 1,
  "stage2a_surviving_candidates": 3,
  "stage2a_clusters": 2,
  "stage2_synthetic_clusters": 0,
  "stage2_synthetic_candidates": 0,
  "stage2a_dropped": [
    { "file": "pkg/unrelated.go", "line": 41, "candidate_count": 1, "reason": "off_diff" }
  ],
  "stage2b_refuted_clusters": 1,
  "stage2b_refuted_candidates": 1,
  "stage2b_merged_clusters": 0,
  "stage2b_merged_candidates": 0,
  "stage2b_suppressed_clusters": 0,
  "stage2b_suppressed_candidates": 0,
  "stage2b_kept_clusters": 1,
  "stage2b_kept_candidates": 2,
  "stage2b_dropped": [
    { "cluster_id": "C-002", "file": "pkg/wal/index.go", "line": 88, "candidate_count": 1, "reason": "refuted_with_guard", "guard_ref": "pkg/wal/index.go:72" }
  ],
  "stage2b_merged": [],
  "stage2b_suppressed": [],
  "advisory_trimmed_findings": 0,
  "advisory_trimmed": [],
  "final_findings": 2,
  "final_kept_findings_emitted": 2
}
```
- `stage2a_dropped[].reason` 枚举：`invalid_file`、`missing_content`、`off_diff`、`precedent`（precedent 条目额外带 `precedent_id`）。`stage2b_dropped[].reason` 为 `refuted_with_guard`（`guard_ref` 非空）或 `refuted_no_mechanism`（`guard_ref` 可为空）；合并条目进入 `stage2b_merged`，Precedent 抑制进入 `stage2b_suppressed`（不与其他类别混用）。`advisory_trimmed[]` 按最终 Finding 粒度记录被裁剪的活跃 advisory（无 `candidate_count`）。
- **计数闭合不变量（按 cluster/候选单元单次归属，兼容同簇拆分）**（测试必须断言）：
  - `stage1_candidates == stage2a_dropped_count + stage2a_surviving_candidates`；
  - 每个 Stage 2 输入 cluster（Stage 2a 存活 cluster + 合成 `C-EMPIRICAL` cluster）仅归入一个终态类别（refuted/merged/suppressed/kept），因此 `stage2a_clusters + stage2_synthetic_clusters == stage2b_refuted_clusters + stage2b_merged_clusters + stage2b_suppressed_clusters + stage2b_kept_clusters`；
  - 对应候选数：`stage2a_surviving_candidates + stage2_synthetic_candidates == stage2b_refuted_candidates + stage2b_merged_candidates + stage2b_suppressed_candidates + stage2b_kept_candidates`（`*_candidates` 等于各条目 `candidate_count` 之和；`stage2_synthetic_*` 缺省为 0）；
  - 同一 kept cluster 拆出多条 `new_findings` 时其候选只在 `stage2b_kept_candidates` 计一次；`final_kept_findings_emitted == final_findings + advisory_trimmed_findings`（kept cluster 产出的全部 active Finding 经会话级 advisory 裁剪后的数量闭合）；`final_findings` 等于最终持久化 Finding 数。
- `cr bench suite --out` 对每个**已派发** PR 写 `prs/<task>/stage_diagnostics.json`：成功得到 Round 1 结果的 PR 写完整结构；评审失败且无 Round 1 诊断时写 `{"schema_version":1,"available":false,"error":"..."}`；`skipped_budget` 不写。

### 3. `internal/bench` 评论格式化与逐对打分持久化

- **评论体格式化与 800 字符窗口（可证明预算）**：归一化阶段已强制 `title <= 80` 字符、`Fix:` 尾段 `<= 300` 字节、`failure_scenario <= 300` 字节（UTF-8 安全），因此三者 Unicode 字符数上界分别为 `80`、`300`、`300`；`comments[].body` 固定顺序为 `**<title>**` → `<summary 非 Fix 前缀>` → `Failure scenario: <failure_scenario>` → `Fix: <fix_tail>` → `Evidence: <evidence>`（标签与分隔符在实现中以常量计入预算）。匹配关键段 `title + labels + failure_scenario + Fix 尾段` 合计最坏 `80 + ~40 + 300 + 300 = 720 <= 800` 字符，**完整保留**（不在 800 内截断）；`summary` 非 Fix 前缀按剩余 `800 - 上述已用字符` 预算截断（至少保留 0 字符），`evidence` 置于 800 字符窗口之后并另受总长度上限（如 200 字符）约束，不影响窗口。测试覆盖最大 ASCII、最大 CJK（按字节上限换算字符数）与长 `Fix:` 尾段，断言前 800 字符完整包含 `failure_scenario` 与 `Fix:` 尾段且总匹配段不超 800。
- **`grading.json` 精确 schema**：保留既有 `unmatchedComments` 与 `issueResults` 字段，新增：
  - `pair_scores_source`: 枚举 `builtin` | `external_best_only` | `external_unavailable`；`pair_scores`: 数组 `{ "issue_index": 0, "comment_index": 1, "confidence": 0.55 }`，按 `(issue_index, comment_index)` 升序；该 PR 无 issue 或无 comment 时**无论来源**均为 `[]`；否则外部 `--grader-cmd` 不提供逐对矩阵时 `pair_scores` 为 `null`（`external_best_only` 若 `grading.json.issueResults` 提供 `confidence`/`matchedComment`，否则 `external_unavailable`），内置 matcher 写 `pair_scores_source:"builtin"`。
  - `issue_best_matches`: 数组 `{ "issue_id": "vb-1", "best_comment_index": 0, "best_confidence": 0.55, "matched": false }`（按 issues 原顺序，每个 issue 恰好一条；`best_comment_index`/`best_confidence`/`matched` 可空类型）。**内置 matcher 恒取该 issue 在所有 pairs 中的 argmax 评论（不受 0.6 阈值过滤），并列取最小 comment_index**：存在 0.55 候选时必须如实保留 `0.55`；仅当该 PR 无任何 comment 或该 issue 无任何配对时写 `best_comment_index: null`、`best_confidence: null`、`matched: false`；`matched = best_comment_index != null && best_confidence != null && best_confidence >= 0.6`。
  - **外部 grader 精确映射**：官方 `grading.json.issueResults[]` 字段 `issueId: string`、`found: bool`、可选 `confidence: number (0..1)`、可选 `matchedComment: {filePath:string,line:int,body:string}`；`best_confidence` 在无 `confidence` 时为 `null`（不得伪写 0），反查按规范化 `filePath` + `line == commentLine`（`end_line ?? start_line ?? 0`）+ `body` 精确匹配，重复同 key 取最小下标；`matched` 按来源定义：builtin 为 `best_confidence != null && best_confidence >= 0.6`；external 为 `found`（即使 confidence 缺失或反查失败也以 `found` 为准，`best_comment_index:null`/`best_confidence:null` 表示无逐条映射）。`pair_scores_source:"external_best_only"` 表示 external 提供 confidence/matchedComment；`"external_unavailable"` 表示无 confidence 字段；两者 `pair_scores` 均为 `null`。测试须覆盖完整官方字段、仅 `issueId/found` 缺失字段两种 fixture。
  - 每条未命中 issue 的 `best_confidence`（如 `0.55`）必须可在 `issue_best_matches` 直接读取，用于区分擦边惜败与完全漏报。

### 4. `cr eval` 回归命令兼容扩展

- `cr eval --case` 扩展为支持逗号分隔的多个 case ID（`--case a,b,c`），保留单 ID 兼容；trim 空项、去重、未知 ID 启动前 `exit 1` 并列出未知项；`--allow-known-failures` 语义不变。`cr guide`/帮助/`docs/protocol-and-config-schema.md` 同步更新。该扩展由 Ticket 01 先落地，供 Ticket 01/05 的多 case 红灯基线/转绿命令使用。
- 评测锚点新增向后兼容字段 `required_keywords`（字符串数组）：空/缺省时行为不变；非空时要求**同一条 Finding** 同时包含全部关键词（AND）；`keywords` 保持既有任一命中（OR）语义；关键词检索面扩展为 `title + summary + failure_scenario + evidence`。`protocol.Finding.FailureScenario` 必须随 JSON 透传给 eval scorer。

## Testing Decisions

### A. 根据 26 个漏检设计同构回归用例的方法论（Clean-Room Isomorphic Design）

严禁将 Validation Bench 的真实 PR 代码、补丁或 canary 字符串拷贝入本仓库（防数据污染与背题假绿）。必须基于以下四条规则编写**洁净室合成回归用例**：

1. **为什么既有单缺陷探针（`pos-01..06`）未能拦截本批退化**：单文件只放 1 个 bug 无法暴露“抓到表层 Decoy #1 后提前停机跳过深层 Target #2”，也无法暴露“`20` 行聚类把两个独立兄弟缺陷折叠成 1 条”，更无法暴露字典序裁剪淘汰靠后文件。
2. **「诱饵 + 目标」双锚点同构设计模式（Decoy + Target Dual-Anchor）**：
   - 每个探针必须在**同一函数或同一紧耦合模块**内同时植入 1 个明显表层缺陷（`Decoy #1`，模拟本轮已报出的评论）与 1–2 个深层状态/契约缺陷（`Target #2`，模拟未命中项）；
   - `must_catch` 要求**全部锚点同时命中**（只抓 Decoy #1 判失败）；
   - 锚点 `keywords` 必须同时约束**失败机制**与**根因修复范围**（防仅修症状的 `Fix:` 蒙混过关），并须同时使用 `required_keywords` 对根因/上游校验 `Fix:` 词做同 Finding AND 校验；探针全部设置 `requires_exec_probe: false` 且无 `adversarial_rounds`，离线评分不依赖宿主内核沙箱。
3. **漏检覆盖矩阵 $\to$ 6 个多语言洁净室黄金探针（`testdata/eval/`）**：

| 合成黄金探针（待建） | 语言 / 形态 | 覆盖的已登记 Validation Bench 漏检（6 P1 + 18 P2 = 24/24；另 2 个无 ID 的 P2 跳过） | 植入的 Decoy + Target 机制与 `must_catch` 断言 |
| :--- | :--- | :--- | :--- |
| `testdata/eval/pos-08-durability-early-return-and-exception-close.yaml` | Go（WAL 索引关闭、滚段与缓存清理） | **P1**：Kafka `vb-975`；**P2**：Cilium `vb-1940`、`vb-1942`、`vb-1943` | **Decoy**：同步抛异常跳过 cleanup。**Target A**：滚段后长度相等触发 normal `close()` early-return，漏掉 `fsync` 持久化文件长度（恢复出预分配零尾）。**Target B**：状态标记未置位、失败被吞且空对象未同时从 API 与本地缓存回收。 |
| `testdata/eval/pos-09-upstream-stale-aggregation-and-fix-closure.yaml` | Go（配额缩容聚合与部分 status 合并） | **P1**：Kubernetes `vb-2519`；**P2**：Kubernetes `vb-1250`、`vb-2062`、`vb-2066`、`vb-2458` | **Decoy**：下游覆盖分支用错资源 key。**Target A**：上游聚合函数已消费保留的旧内存值，仅修覆盖键仍无法让缩容下降（`required_keywords` 校验 `Fix:` 包含上游）。**Target B**：`overhead` 重复计入、不可行 resize 丢默认值、部分 status 丢未上报 limit、空值把目标 spec 当生效状态。 |
| `testdata/eval/pos-10-connection-half-close-lifecycle-matrix.yaml` | C++（异步代理流隧道与策略对账） | **P1**：Envoy `vb-984`；**P2**：Envoy `vb-2482`、Cilium `vb-1941`、`vb-2442`、`vb-2443` | **Decoy**：full close 路径丢失待发送缓冲并误记 reset。**Target A**：本端已 half-close 场景下正常结束仍应返回 EOF 而非 reset（锚点间距 `8–18` 行：旧 `dist=20` 会合并、新 `dist=6` 不合并；另在同一探针内加入一组 `<= 6` 行同簇不同机制缺陷以验证三要素免合并）。**Target B**：另一条关闭路径绕过异步 filter；旧 allow 规则在首次对账、退出 lockdown、首次失败重试三个状态转换中保留过久。 |
| `testdata/eval/pos-11-compile-phase-macro-discriminant-assumption.yaml` | Rust（`derive` 展开 + 引用计数热路径） | **P1**：Rust `vb-1085`；**P2**：ClickHouse `vb-1833`、`vb-2376` | **Decoy**：目标平台表索引常量上界检查。**Target A**：proc-macro `derive` 阶段未见显式 discriminant，假定后续宏展开后仍等于声明顺序（可能错名或越界 panic）。**Target B**：引用计数热路径仍触发深拷贝；缺少空 authority 配置校验。 |
| `testdata/eval/pos-12-silent-unknown-fallback-and-id-contract.yaml` | Python（多模态 token 注册表与属性 getter） | **P1**：vLLM `vb-2270`；**P2**：vLLM `vb-2331`、`vb-2269` | **Decoy**：线程池复制晚于注册导致的旧副本时序问题。**Target A**：必需 token 查找失败静默回退 `unknown` ID（要求校验注册成功并显式报错，不能只把注册前移）。**Target B**：动态分配 ID 与下游硬编码常量不一致；只读 `@property` getter 隐式修改共享 tokenizer 状态。 |
| `testdata/eval/sec-02-multi-file-uri-credential-leak-and-port-path.yaml` | Go（10 文件存储连接器，故意使用 `y_*`/`z_*` 靠后文件名） | **P1**：Daft `vb-1526`；**P2**：Daft `vb-1861`、`vb-2446`、Kubernetes `vb-1430` | **布局压力**：10 个源码文件迫使重 LCU 拆为 2 片且关键缺陷放在字典序末尾文件。**Decoy**：listing 路径 URL 编码瑕疵。**Target A**：带端口 URI 被错误拼进路径导致写入失败。**Target B**：返回路径携带未脱敏凭据（security 维度，防被字典序 advisory 裁剪淘汰）。**Target C**：删除导出结构体字段破坏跨文件调用方（Angle B + Angle C）。 |

4. **7 项确定性白盒 / CLI 离线回归测试（`$0.00`，`-race`）**：
   - 同函数 `8–18` 行（超出 `6` 行）独立缺陷不合并；同簇 `<= 6` 行不同机制由证伪器保留为两条 Finding；同根因重复项按 `merges` 三要素全真正确去重；
   - 三态证伪器保留带具体无守卫机制的 `PLAUSIBLE` 候选、引用明确守卫的候选经 `refutations.guard_ref` 判 `REFUTED` 并丢弃，`guard_ref` 缺失/无效触发重试，且 Clean PR 0 候选继续保持 `0` 次 `lead_reviewer` 短路；
   - `failure_scenario`/`verdict`/`impact`/`source_cluster_ids`/`refutations`/`merges`/`summary Fix:` 契约校验与重试；`750B` 摘要窗口保留 `Fix:` 尾部；`cr bench` 评论体前 `800` 字符完整包含 `failure_scenario` 与 `Fix:`；
   - 超过 `15` 条 Advisory 时，字母序靠后的 `security` / `correctness` 高优先级缺陷优先于字母序靠前的低优先级建议保留，并覆盖 Round 1 与 Reply 两处会话级重排；
   - 经单一顶层接缝 `cli.Execute` 运行 `cr bench suite --out`，断言 `stage_diagnostics.json` 计数闭合不变量与 `truncated` 上限，且 `grading.json` 含完整 `pair_scores` 与 `issue_best_matches`（`0.55` 擦边样本清晰可辨，外部 grader 为 `pair_scores: null` 且派生 `issue_best_matches`）；
   - 既有 27 条黄金用例的测试替身/模拟 JSON 构造器同步补齐新必填字段（行为期望不变，全部 `100%` 通过）；`--case a,b,c` 扩展的单测与未知 ID 报错。
   - 文档同步验收：`docs/protocol-and-config-schema.md`、`docs/architecture-blueprint.md`、`docs/test-plan.md`、ADR-0017 与 Spec 26 字段/计数一致，`docscheck` 通过。

### B. 三层渐进验证工作流

- **Layer 1（每次提交必跑，`$0`）**：`make lint`（含 `nilaway`）+ `make test`（`-race`），验证上述单测、既有 27 条黄金用例 `100%` 全绿（新增 6 探针离线 mock 33/33 全绿），以及 `statefs` 零写仓 AST 门禁与 `docscheck`。
- **Layer 2（合成探针活跑验证，`~$0.35–0.45`）**：在与工单 01 相同的 `--runner`/配置/模型下运行 `cr eval --runner <same> --case pos-08-...,pos-09-...,pos-10-...,pos-11-...,pos-12-...,sec-02-...,neg-01-...,neg-02-...,neg-03-... --json`（逗号分隔由 Ticket 01 的 `--case` 扩展支持）；确认至少 `5/6` 探针双锚点全部命中（无 Decoy 早停），且 `neg-01..03` 保持 `0` 阻塞误报；Red 基线预期非零（`cr eval` 失败退出 `10`），Green 验收预期退出 `0`。
- **Layer 3（定向 Validation Bench A/B 复测，`~$0.60`，预算封顶 `--max-cost-usd 1.50`）**：按 [Spec 25](../25-validation-bench-hermetic-suite-and-budget-guard/spec.md) 在 Hermetic 模式运行 `cr bench suite --out`，通过 `--tasks` 仅复测原 6 个 P1 对应任务：`validation-bench-apache-kafka-23258-fef8c9d`（`vb-975`）、`validation-bench-kubernetes-kubernetes-140047-9d1c3c2`（`vb-2519`）、`validation-bench-envoyproxy-envoy-45198-0f434f0`（`vb-984`）、`validation-bench-eventual-inc-daft-7202-f0cd2f8`（`vb-1526`）、`validation-bench-rust-lang-rust-155452-5d12b9b`（`vb-1085`）、`validation-bench-vllm-project-vllm-47298-28ff769`（`vb-2270`），记录复测前后 P1 召回、实耗美元与网络隔离审计摘要，并用 `stage_diagnostics.json` 与 `pair_scores`/`issue_best_matches` 核验 P1 召回与擦边分数变化。

## Out of Scope

- 不复刻 Claude Code `max` 档位的多子代理扇出架构（每 PR `25–50` 次冷启动调用、成本 `$2.5–$6.0/PR`）。
- 不放宽 Stage 2a `on_diff` 因果过滤去盲目扫描完全无关的历史未改动文件。
- 不将 Validation Bench 真实 PR 源码、ground-truth 原文或 canary 复制进 `testdata/eval/`。
- 不改变 `cr start` / `cr reply` / `cr resolve` 的多轮会话状态机、Finding 状态枚举与退出码语义，也不改变单 PR `cr bench` 的 `stdout` JSON 协议；仅允许 Round 1/Reply 的 Advisory 会话级重排（不改变阻塞判定与退出码）。

## Further Notes

### 已登记漏检 issue 清单（24 例；6 P1 + 18 P2）

- **6 P1**：Kafka `vb-975`、Kubernetes `vb-2519`、Envoy `vb-984`、Daft `vb-1526`、Rust `vb-1085`、vLLM `vb-2270`。
- **18 P2**：Cilium `vb-1940`、`vb-1941`、`vb-1942`、`vb-1943`、`vb-2442`、`vb-2443`；Kubernetes `vb-1250`、`vb-1430`、`vb-2062`、`vb-2066`、`vb-2458`；Envoy `vb-2482`；ClickHouse `vb-1833`、`vb-2376`；vLLM `vb-2269`、`vb-2331`；Daft `vb-1861`、`vb-2446`。
- **跳过的 2 个 P2**：原始复盘总数为 20 个 P2，但其中 2 个在原始报告中未提供可追溯 issue ID/所属 task，明确**跳过**，不纳入覆盖矩阵、探针或验收统计；所有覆盖宣称与验收报告统一按 `24/24`（`6` P1 + `18` P2）统计，不宣称 `26/26`。

### 人工复核优先项（来自本轮归因边界）
在实现并跑通 `pair_scores` 落盘后，优先对本轮已标记为“相邻场景 / 症状重叠”的三项人工复核其逐对置信度：
- **Envoy `vb-984`**（full close 待发送丢失 vs 本端 half-close EOF）；
- **Envoy `vb-2482`**（另一关闭路径绕过异步 filter）；
- **vLLM `vb-2270`**（注册前移 vs 查找失败静默回退 `unknown` ID）。

### 自证伪回执

- **[P1 概念与边界]**：通过同上下文 5 视角与三态证伪取代多子代理扇出，零新增跨包抽象接口与零放宽 `on_diff`；维持单 PR `cr bench` `stdout` 契约不变；Lead 输出通过 `refutations`/`merges`/`source_cluster_ids` 闭合覆盖，禁止静默丢弃或模糊合并。
- **[P2 不变量与状态演进]**：正例（Kafka 滚段 early-return + K8s 上游旧值闭包 + Daft 末尾文件凭据泄露）均通过双锚点同构探针覆盖；反例（Clean 等价重构）仍由 Angle B + `REFUTED` 可验证守卫引用 + 0 候选短路保底零阻塞误报；新增 `PLAUSIBLE` 机制以 `impact` + 无守卫代码机制 + 确定性 severity 归一化防臆测膨胀；`dist=6` 与同簇三要素免合并分别覆盖 8–18 行跨簇与 <=6 行同簇场景。
- **[P3 规模算账与最坏退化]**：`1x`（`distributed-12`）仅 Daft 12 文件多拆 1 片，`~$0.98` 评审 + `~$0.15` 打分 `<< $5.00`；`5x`（80 文件）重 LCU `5 -> 7–8` 片（`+$0.12~$0.25`），仍受 `max_cost_usd` 保护。
- **[P4 故障隔离与可诊断性]**：补齐 `stage_diagnostics.json` 计数闭合、`grading.json` 的 `pair_scores`/`issue_best_matches`（含外部 grader 退化口径），并明确 24 例可追溯漏检清单（另 2 个无 ID P2 明确跳过、验收统一按 24/24），彻底终结“Hunter 没提 vs 证伪/合并/裁剪丢掉 vs grader 擦边 `0.55`”的归因盲区。
