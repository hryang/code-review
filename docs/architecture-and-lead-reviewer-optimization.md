# `architecture` 透镜与 `Lead Reviewer` 系统优化设计

> **定位**：基于真实大改动与本地遥测数据沉淀的设计蓝本；对应的正式功能规格已发布为 [Spec 21](./specs/21-co-located-architecture-shards-and-clustered-lead-arbitration/spec.md)（`Status: ready-for-agent`），架构决策见 [ADR-0012](./adr/0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md)，跨模块冻结协议见 [protocol-and-config-schema.md](./protocol-and-config-schema.md)。
> **基线日期**：2026-12-28。
> **事实来源**：全部遥测与发现均采集自公开仓库 `github.com/hryang/code-review`（`604` 次 `runner_invocation`、`9` 个已结束会话 / `233` 条 **Finding**、`5` 份 `architecture` 原始报告）。任一读者可在克隆后按以下提交区间重建对应 Diff 交叉验证（下文不再引用本机会话 ID）：
> - 多轮收敛基线：`7b1c990..60086b9`（`Spec 10`，`15` 轮）、`60086b9..ac6837f`（`Spec 12` 与 `v0.1.0` 后修复，`12` 轮）、`c44c50a..0fd065c`（`Spec 14 & 15`，`16` 轮）。
> - 大改动 `Spec 16–19` 基线（`111` 文件 / `1,080 KiB` 全量补丁，未提交工作区 `805 KiB`，合入 `0fd065c..b018081`；含 `Spec 20` 的完整大改动复测区间为 `0fd065c..9ce96d3`，`142` 文件 / `1.32 MiB`）：
>
> ```bash
> # 完整大改动复测区间（Spec 16–20，142 文件 / 1.32 MiB）：
> git diff 0fd065c..9ce96d3
>
> # 精确重建当时 Spec 16–19 的 111 文件补丁（剔除同次提交中 Spec 20 新增路径）：
> git diff 0fd065c..b018081 -- . \
>   ':!internal/ctxpack' ':!internal/eval/cost_test.go' ':!internal/eval/scorer.go' \
>   ':!internal/eval/types.go' ':!internal/eval/usage.go' ':!internal/snapshot/blobs.go' \
>   ':!internal/snapshot/treefs.go' ':!internal/snapshot/treefs_test.go' \
>   ':!docs/specs/20-*' ':!docs/adr/0011*' ':!docs/token-and-cost-optimization.md' \
>   ':!internal/reviewer/*pack*' ':!internal/reviewer/max_turns.go' \
>   ':!internal/reviewer/spec20_phrases.go' ':!internal/reviewer/zero_tool_retry.go' \
>   ':!internal/cli/cmd_maxturns_test.go' ':!internal/cli/cmd_spec20_test.go' \
>   ':!internal/runner/maxturns_test.go'
> ```
>
> 下文“现状”数字除明确标注“估”/“估算”者外均为实测；所有“优化后”数字均为**待实测验证的估算**。

## 摘要

| 角色 / 维度 | 现状（实测） | 设计方向 | 预期收益（估算） |
| :--- | :--- | :--- | :--- |
| 分片静态透镜 `Spec` 供给 | `correctness` / `simplification` 传 `spec_paths` / `spec_boundary_paths` 但不内联正文 | 移除全部 `Spec` 路径；`simplification` 采用 **`0` 字节指令划界 + Lead 过滤**；置顶 `<= 4–6 KiB` 轻量全局头 | 消除 `~800K+` 重复读规格与零工具冲突；打通跨分片缓存 |
| `architecture` 上下文与分片 | `T0` 文档与 `T1` 代码隔离切分，全局清单被局部覆盖；`5` 片 `508K–727K` in / `182K–211K` out，`213–472 s` | **重型置顶共享骨架头 + 规格-代码同片全文 + 跨片 `R1` + 最多 `1` 轮并行 `Read`**（暂不收窄跨文件正确性） | `5x`：`240K–290K` in（`60K–80K` 缓存命中）/ `40K–60K` out，`2–3 min` |
| **Lead Reviewer** Round 1 | 顺序分批 + 标题全等合并，跨透镜合并仅 **`3/133`**（残留 `70` 对近重复）；`286K–299K` in / `73K–111K` out | Go 侧零 Token 规范化 / 引用校验 / 按包聚类分批 + **`0` 轮工具** + 精简结构化仲裁 | `5x`：`25K–40K` in / `8K–15K` out（约 `−85%`） |
| **Lead Reviewer** Round 2..N | `163/233`（`70%`）从未被处理的 `advisory` 留在账本中每轮重发（单会话 `~25K` tok/轮） | `advisory` 生成即关闭为有上限摘要（移出账本）+ 按 Finding 组装验证包 + 按决策分级路由模型 | 单轮省最多 `~25K` tok（账本）+ 验证包再降 `30%–50%` |
| 价值度量与迭代 | `137` 条阻塞项 **`100% fixed`**、`0` 抗辩、无 prompt 构成与离线重放 | 构成/漏斗/去重/纯度/迟发现率遥测 + 人工抽样价值标签 + 可选 `~/.cr` 离线重放 | 首次建立精确率与“每 1K Token 有价值发现数”基线 |

---

## 一、实测基线与九项诊断

### D1. `architecture` 单次调用贵且慢，成本与耗时大头在输出

| 指标（`38` 次成功调用） | 中位 | 最大 | 合计 |
| :--- | ---: | ---: | ---: |
| prompt | `33 KiB` | `217 KiB` | — |
| 输入 Token | `112K` | `199K` | `4.45M` |
| 输出 Token | `28K` | `53K` | `1.11M` |
| 耗时 | `148 s` | `502 s` | — |

在基于 `0fd065c` 的 `Spec 16–19` 变更（合入 `0fd065c..b018081`，`805 KiB` 未提交工作区、`1,080 KiB` 含新建/删除全量补丁，分别用 **Carbon 主审 / `light` 5m 超时** 与 **Neon 主审 / `light` 10m 超时** 两次跑测）上，`architecture` 各切成 **`5` 个 `153–189 KiB` 分片**，单分片耗时 `213–472 s`、输入 `89K–199K`、输出 `30K–47K`，整场 `$3.54–$4.46`（`agy` 按全未缓存估算上界）。

### D2. `architecture` 的“越界”很大程度是在弥补 `correctness` 上下文不足

对 `Spec 16–19` 变更（合入 `0fd065c..b018081`，Neon 主审基线）的 `25` 条 `architecture` 发现逐条核对账本与 `correctness` 原始报告（单次会话样本，真实性未经人工逐条复核）：

| 类别 | 条数 | 典型例子 |
| :--- | ---: | :--- |
| 真正的架构问题（文档/契约漂移、跨模块不变量、拓扑） | 约 `12` | 计费在 `ClaudeRunner` 与 `reviewer` 两处各算一遍互相覆盖；`models.heavy` 与 `ADR-0009` 动态路由冲突；`Spec 16/17` 状态与协议文档漂移 |
| 跨文件的正确性 Bug | 约 `7` | `ClaudeRunner` 把超时误映射为 `ErrSandboxUnavailable`；成本熔断器在 `runner: claude` 下被绕过；`token_budget_exceeded` 后会话状态机误判通过 |
| 单函数局部 Bug | 约 `6` | `gpt-4-0314` 被误判为 `128k` 窗口；lockfile 字节撑大分片 |

- 账本中看似有 `17/25` 条与其他透镜在“同文件 `±20` 行”重叠，但逐条核对发现绝大多数只是 `standards` 的“代码重复”类发现，**并非同一根因**。
- **真正被其他透镜抓到同一问题的只有约 `3` 条**（孤儿 worktree GC、空默认模型绕过窗口下钳、`qodercli` 别名），另有约 `3` 条相关但不同；**约 `14` 条只有 `architecture` 抓到**。
- `correctness` 漏报的可能原因：每次只看 `<= 64 KiB` 单分片，跨文件触发链看不全；跑在 `light` 模型上；轮次失控导致超时（同变更 Carbon 主审基线中 `correctness` 超时 `13` 次）。
- **结论**：不能现在直接收窄 `architecture` 否则会丢掉这批真实缺陷。

### D3. `Lead Reviewer` 跨透镜去重基本失效

- `Spec 16–19` Neon 主审基线最终 `133` 条 **Finding**（`46 blocking / 87 advisory`）中，**跨透镜合并仅 `3` 条**；账本中仍残留 **`70` 对**跨透镜近重复（`±20` 行，Carbon 主审基线为 `19` 对）。
- **根因一（顺序分批）**：`chunkLensReports` 按报告顺序切 `<= 80 KiB` 批，把同一文件的 `standards`、`architecture`、`correctness`、`simplification` 拆进了 `4` 个不同批次，**Lead Reviewer** 从未同时看见它们。
- **根因二（确定性 Bug）**：Go 侧归并 `findMatchingFinding` 要求**归一化标题完全相同**才合并，跨批次、跨透镜对同一问题的标题几乎不可能全等。

### D4. `Lead Reviewer` 产出冗长且含复合问题

账本标题中位 `85–121` 字符，`summary + evidence` 中位 `575–1,231` 字节，常见一条 **Finding** 内塞 `(A)(B)` 两个问题；Round 1 四批合计输出 **`73K–111K` Token**、累计耗时 `757–842 s`。

### D5. `advisory` 占 `70%`，`0%` 被处理，却每轮全量重发

`outcomes.jsonl` 覆盖的 `9` 个会话共 `233` 条 **Finding**，其中 **`163` 条（`70%`）为 `advisory`，`100%` 结局为 `advisory_informational`**（从未被修改或关闭）。因 `advisory` 保持 `open` 状态，Round 2..N 把全部未关闭 **Finding** 以缩进 JSON 放入 `<findings_ledger>`：`7b1c990..60086b9`（`Spec 10`，`15` 轮）中 `62` 条 `advisory` 占 `88 KiB`（约 `25K` Token），在后续 `14` 轮每轮重发一次，累计约 **`350K` Token**。

### D6. `Lead Reviewer` 是 `heavy` 角色最大的 Token 消耗

全量 `74` 次调用：累计输入 **`7.63M`**、输出 **`1.80M`**；Round 2..N 单轮输入 `40K–245K`、输出 `11K–45K`。`16` 轮会话 `c44c50a..0fd065c`（`Spec 14 & 15`）仅 Lead 即消耗约 `1.95M` 输入。

### D7. 迟发现：终检轮次又在已审过的文件里抓出阻塞项

旧串行批次模式下，`c44c50a..0fd065c`（`Spec 14 & 15`）第 `11`、`14` 轮（全量复查）的 `6` 个阻塞文件中仍有 `4` 个是之前已审过的（`60086b9..ac6837f` 有 `3` 处），说明首轮 `architecture` 覆盖并不稳定。

### D8. 缺乏真实“价值”信号

`137` 条阻塞 **Finding** **`100%` 结局为 `fixed`**；`0` 条 **Rebuttal** 被采纳、`0` 条被推翻、`0` 次 **Escalation**、`0` 条 **Precedent**。AI 编码方过于顺从，导致“fixed”不代表高价值，当前**无法计算任何透镜的真实精确率**。

### D9. 观测与离线迭代缺口

不记录 prompt 各区块字节构成、不记录“原始发现 → 账本 **Finding**”映射、不保存 prompt 与原始输出，导致改动提示词或聚类逻辑只能靠真实重跑整场评审验证。

---

## 二、四角色上下文与 `Spec` 分层全景

### 1. 上下文与轮次矩阵

| 角色 | 置顶全局骨架头（跨分片共享缓存） | `Spec` 文档供给策略 | 轮次控制（按指针精度分档） |
| :--- | :--- | :--- | :--- |
| **`architecture`** | **重型版（`24–56 KiB`）**：全量清单 + 包依赖增量 + 被改 `T0` 摘要 + 导出契约单行索引 + 未改权威文档 | **被改 `Spec/ADR` 与引用包同片全文内聚**（枢纽文档切片或留摘要） | `Complete=true` **`0` 轮**；有精确路径/行号遗漏项时**最多 `1` 轮**并行 `Read`（`claude --max-turns 3`） |
| **`spec`**（全局单例） | 不分片，无需跨片头 | **天然全量同片**（[Spec 20](./specs/20-shard-context-pack-and-turn-caps/spec.md) `<cr_spec_docs>` + 全波 diff）；Round 1 与 `architecture` 并发，Round 2..N 若 `Spec` Blob 变更则随沙箱并发重审（见 §三.3） | `Complete=true` **`0` 轮**；存在 `omitted_spec_docs` 时**最多 `1` 轮**并行 `Read` |
| **分片静态透镜**（`correctness` / `standards` / `simplification` / `security`） | **轻量版（`<= 4–6 KiB`）**：通用约束 + 全仓文件增删清单 + 导出符号单行索引，置顶到 `snapshot_patch_path` 之前 | **严禁同片全文，且删除 `spec_paths` / `spec_boundary_paths`**；`simplification` 用 **`0` 字节指令划界 + Lead 过滤** | `Complete=true` **`0` 轮**；`Complete=false` 且含按包聚合多态未展开指针时**最多 `2` 轮**（`Grep` → `Read`） |
| **`verification`** | 不适用 | 不需要 | **不限轮次**（仅超时与沙箱约束） |
| **`Lead Reviewer`（Round 1）** | 按簇分批共享规范与判例头 | 通过 `spec` 报告间接获知，不读 `Spec` 全文 | **`0` 轮工具**（Go 已完成校验与片段提取） |

### 2. 为什么分片静态透镜必须移除 `Spec` 路径与正文

现状 `internal/reviewer/context.go` 给 `correctness` 传 `spec_paths`、给 `simplification` 传 `spec_boundary_paths`（最多 `5` 份、合计约 `160 KiB`，但不传正文），同时两者的 SKILL 又要求尊重或参考 `Spec` 边界，引发两个问题：

1. **多轮重复读规格（`[P3]`）**：`13` 个 `correctness` + `14` 个 `simplification` = `27` 次调用；只要各分片去 `Read` 1–2 份 `35 KiB` 规格，整场白烧 **`27 × ~30K ≈ 800K+` Token**。
2. **与 `ctxpack` 零工具规则互搏（`[P2]`）**：`Complete=true` 要求零工具直出，底下却挂着未内联的 `spec_paths`。
3. **混入 `T0` 全文的反例**：若把 `31–35 KiB` 单份规格直接塞进 `64 KiB` 代码分片，`431 KiB` Go 代码将从约 `9` 片裂变到 `15–17` 片（多出 `18–32` 次调用），同时击穿 `PureDoc` 的 `no_code_changes` 跳过机制，逼迫代码/安全透镜吞下 `218 KiB` 规格。

### 3. `simplification` 的 **`0` 字节指令划界 + Lead 过滤** 护栏

- **反例**：`Spec` 明确要求本次先定义一个仅 `1` 个实现的新接口，`simplification` 不看 `Spec` 可能将其误标为 YAGNI。
- **已选定护栏（零规格摘录、零工具读取）**：
  1. 从 `correctness` 移除 `spec_paths`、从 `simplification` 移除 `spec_boundary_paths`（`security` 保留 `<= 1–2 KiB` `project_trust_boundary`，`standards` 本就无 `Spec` 路径）；
  2. 在 `simplification` 的 `<cr_execution_override>` 写入硬边界：*需求符合度与 `Out of Scope` 由专职 `spec` 透镜排他负责，禁止调用工具读取 `Spec` 文件；单实现抽象仅在同包内无测试替身且无跨包契约角色时作为 `advisory` 提出*；
  3. 极偶发冲突由手握 `spec` 报告的 **Lead Reviewer** 依据 `权威文档与 Precedent > Spec > 通用基线` 直接过滤。

### 4. 分片静态透镜的 `<= 4–6 KiB` 轻量置顶头

现状 `<cr_context>` 第 `2` 行即写入 `snapshot_patch_path` 与 `shard: k/N`，导致同分片 `4` 路透镜共享缓存，但 **`18` 个分片之间的跨分片缓存命中率为 `0%`**，且局部视角看不到别的分片是否删了配对文件。将通用约束 + 全仓精简文件增删列表 + 导出符号单行索引（`<= 4–6 KiB` / `~1.5K` Token）移到 `snapshot_patch_path` **之前**：`5x`（`45` 次 light 调用）下 `1` 次写缓存 + `44` 次 `0.1x` 读缓存 = `~8.1K` 等效 Token，整场多付 **`< $0.003`**（DeepSeek），却零分片膨胀并打通跨片缓存。

*(注：若对 `ctxpack` `Complete=false` 强卡 `1` 轮工具，遇到按包聚合但无行号的 `Close()` `195` 处指针时，模型第 `1` 轮 `Grep` 拿到行号后就被迫作答，无法第 `2` 轮 `Read` 调用点上下文，因此未展开多态必须保留 `2` 轮。)*

---

## 三、`architecture` 透镜系统设计

### 1. 与 `correctness` 的关系：按触发链上下文半径分工（不合并、暂不收窄）

- **不合并**：按分片全跑 `heavy` 成本升至 `~$9–10`（高于现状 `~$6.1`）；合并为全局单次并折叠实现体会漏掉单行正则等局部 Bug。保持独立也符合 [ADR-0007](./adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md) 归因边界与跨模型交叉验证价值。
- **新范围划界**：
  - `correctness`（`models.light`、`64 KiB` `ctxpack`）：同分片内与最多 `1-hop` 调用的逻辑、空值、边界、并发与资源错误；
  - `architecture`（`models.heavy`、同片内聚大上下文）：`[P1..P4]` 跨边界设计与契约/依赖/规模/跨进程故障，以及**触发链跨 `2+` 跳或跨包推进状态的正确性缺陷**。
- **暂不收窄门禁**：在 `correctness` 接入 `ctxpack` `R1` 并经 `cr eval` 证实召回恢复前，`architecture` 继续保留跨文件正确性兜底（偶发单文件非文档 Bug 输出一行移交提示，标注 `suggested_owner: correctness`，不写长证伪链）。

### 2. 为什么 `spec` 与 `architecture` 也不合并

- **合并的真实优点**：在大型多 `Spec` 变更上可省去两边各自读一遍规格与代码；在 `5x` 超 `64 KiB` 改动上，`architecture` 的“规格-代码同片内聚”能避免当前全局单次 `spec` 退化为多轮区间读取；也能自然消除少数跨透镜重复立单（如空模型绕过 `128k` 下钳）。
- **不合并的实测硬伤**：
  1. **认识论极性相反与注意力挤占（`[P1/P2]`）**：`spec` 把 `Spec` 当**逐条核对的权威清单**（`实现 ?= 规格`）；`architecture` 把新增/修改的 `Spec` 当**被审嫌疑对象**（`规格 ?= 四平面不变量与既有 ADR`）。实测在 `0fd065c..b018081`（`Spec 16–19`）基线上，`spec`（`models.light`）抓出的 **`7` 条阻塞项中有 `6` 条（`85.7%`）被 `architecture`（`models.heavy`）完全漏掉**（如单分片未复用 `round-1.patch`、纯注释改动未跳过 `verification`、删文件骨架正则漏了 `function`、`deltaDeletesTests` 漏检未删函数内删断言、Round 2 提示词残留 `spillover_diff`）。
  2. **`2×2` 触发条件不对称（`[P1/P3]`）**：日常带 `--spec` 的单包中小功能或修 Bug（如 `19d50ab..8445aa1`：`spec` 抓出 `2` 条阻塞项，而 `architecture` 因 `no_architectural_signals` 直接跳过、耗时 `0s`、成本 `$0`）若合并则必唤醒高价 `models.heavy`。
  3. **Spec 20 后边际成本极低（`[P3]`）**：内联 `<cr_spec_docs>` 后 `spec` 单次输入已降 **`-71.1%`**，跑在 `models.light` 上并行执行（关键路径 **`0s`**），`1x` 仅约 **`$0.015`**、`5x` 仅约 **`$0.05–$0.08`**；同时保持 [ADR-0007](./adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md) 的 `1 Review Lens = 1 Skill` 与独立信噪比归因。
- **不合并却兼得优点**：重叠项交给 **Lead Reviewer** 按包聚类合并；若 `5x` 超大改动下 `spec` 出现漏检，可复用 `architecture` 的“规格 → 引用业务包”映射按规格切片跑 `light`，无需并入 `heavy`。

### 3. 时序与多轮一致性：为什么不串行先跑 `architecture`，以及“中途改 `Spec` 致终态假绿”的 `[P2]` 漏洞与护栏

#### 为什么不在单次 `cr start`（Round 1）内强行串行 `architecture → spec`

1. **同一轮内 `Spec` 不会变化**：`cr` 对业务仓库 `100%` 只读（[ADR-0008](./adr/0008-strict-repo-read-only-and-user-home-state-dir.md)），`architecture` 审完不会自己改 `Spec`，只有等 `cr start` 返回 `exit 10` 后由 **Author Agent** 在轮次间修改。Round 1 内部串行等待拿到的仍是同一份旧 `Spec`，只会白加 `2–5 min` 墙钟。
2. **推迟到 Round 2 会平白多拦常规 PR**：多数改动只传 `--spec` 审实现代码（`Spec` 已定稿未改），或 `architecture` 并未推翻 `Spec` 主体条款。Spec 20 内联 `<cr_spec_docs>` 后，Round 1 并行跑 `spec`（`models.light`）关键路径耗时 **`0s`**、成本仅 **`$0.015`（`1x`）～`$0.08`（`5x`）**，却能让编码方在首轮一次修完架构破洞与 `6/7` 条细粒度条款遗漏。
   *(注：从零写新特性的宏工作流若在仅有 `Spec/ADR` 草稿时先跑一次 `cr start`，`PureDoc` 机制已自动跳过纯代码透镜，天然实现“先审定 `Spec`、写完代码再全量审”。)*

#### 漏洞场景：规格与代码同提、中途改 `Spec` 漏改存量代码（`[P2]` 静默假绿）

- **触发（Trigger）**：Round 1 同时提交 `spec.md`（`500` 行）与 `foo.go`（`1,500` 行，共 `2,000` 净变更行）。`foo.go` 忠实实现了初版有缺陷的 `spec.md`，因此 Round 1 `spec` 透镜无报错；`architecture` 在 `spec.md:80-95` 抓出阻塞项 `F-001`（“状态流转规则 X 有破洞，应改为规则 Y”）。Round 2（`cr reply`）中 **Author Agent** 修改了 `spec.md`（`35` 行增量，改为规则 Y），但**漏改了 `foo.go:420`**（该行在 Round 2 未被触碰）。
- **现有状态推演（State Trace）**：
  1. `cr reply`（`internal/session/reply.go`）在 Round 2..N **从不重跑任何 Review Lens**，只调用 **Lead Reviewer**；
  2. **Lead Reviewer** 只看 `<delta_diff>`（仅含 `spec.md` 的 `35` 行改动，看不见未动的 `foo.go:420`）；
  3. 即便偶然看到，增量范围锁（Delta Scope Lock，`internal/reviewer/schema.go`）也会拦截落在 Round 2 未改动代码行 `foo.go:420` 上的新发现；
  4. 重度改写终检（`HeavyRewriteFinalSweep`）要求累计增量 `> 40%` 首轮行数，而 `35 / 2000 = 1.75% <= 40%`，**不会触发终检**；
  5. `F-001` 被判 `fixed`，未闭环阻塞项归零，会话直接返回 **`APPROVED`（`exit 0`）**。
- **被击穿的不变量（Broken Invariant）**：终态代码 `foo.go:420` 直接违反终态 `spec.md`（`Code_final != Spec_final` 静默假绿）。

#### 护栏：Round 1 乐观并行 + `cr reply` 检测 `Spec` Blob 变更按需并发重跑 `spec`

1. **Round 1**：保持 `architecture` 与 `spec` 并发同跑；
2. **Round 2..N 按需触发**：`cr reply` 由 Go 零 Token 比对已解析 `Spec` 文件（`resolved_spec_path` / `spec_paths`）的 Git Blob SHA 在本轮是否变化：
   - **未变化（`85%+` 轮次）**：`0` 次额外调用（`$0`、`0s`）；
   - **有变化**：在执行 `/tmp/cr-verify-*` 临时沙箱单测的同时，**并发补跑 `1` 次 `spec` 透镜（`models.light`）**，喂入最新版 `<cr_spec_docs>` + 最新 `NetDiff` + `<spec_delta_diff>`，并将报告汇入当轮 **Lead Reviewer**（开销约 `$0.015–$0.08`，与沙箱测试重叠后净墙钟仅 `+0–15 s`）。
3. **精准豁免增量锁（防二阶死循环）**：凡因“本轮新改 `Spec` 条款”导致的未改动存量代码失配，等同 `is_downstream_breakage: true` 放行立单；本轮未改动的旧 `Spec` 条款仍严格受增量锁约束，禁止重翻旧账。

### 4. 装不装得下？——对“单次全局折叠简报 + 两阶段猜假设”的实测证伪

直接统计基于 `0fd065c` 的 `Spec 16–19` `111` 文件补丁（`1,080 KiB`；重建命令见文首）：
- 剔除 `diffpack` 已排除的 `44` 个 `*_test.go`（`420 KiB`）与 `1` 份普通文档 `README.md`（`8 KiB`）后，`architecture` 必须审视的 **`T0 + T1` 净载荷仍有 `649 KiB` raw（约 `540 KiB` eff / `160K–180K` Token）**：
  - `16` 份被改的 `T0` 设计/治理文档（`Spec 14..19`、`ADR-0009/0010`、`protocol-and-config-schema.md` 等）：**仅此项独占 `218 KiB` raw**；
  - `50` 个生产 `.go` 文件：**`431 KiB` raw**（只留 `@@` 头与顶层声明差异行也有 `51 KiB`，只留导出声明/字段差异行也有 `17.6 KiB`）。

两条硬结论：
1. **在 `5x` 规模与 `ADR-0010` 下钳预算（`160 / 96 / 48 KiB eff`）下，单次调用装不下**。
2. **折叠函数体硬塞进 `1` 次调用并做“两阶段猜假设”会严重漏报（`[P2]`）**：回查 `Spec 16–19`（合入 `0fd065c..b018081`，Neon 主审基线）的 **`15` 条真实 `architecture` 阻塞项，有 `12` 条（`80%`）藏在签名完全正常的函数体内部分支里**（如 `finalizeInvocationTokens` 覆写多模型 `CostUSD`、`reply.go:163` 在 `budgetExceeded` 时跳过终检、`claude.go:173` 把超时误映射为沙箱不可用）。阶段 A 只看签名禁工具不会对它们提出假设，阶段 B 也就永远不会拉取源码。

### 5. 现状 `5` 分片慢且盲的两个代码根因

1. **规格与代码物理隔离**（`internal/reviewer/arch_shards.go`）：`sortArchCandidatesTopologically` 把全部 `T0` 文档（`218 KiB`）排前塞进 Shard 1–2，全部 `T1` 代码（`431 KiB`）塞进 Shard 3–5——看规格的没代码，看代码的没新改 `Spec 19` / `ADR-0010`，迫使每片运行期多轮 `Read` 跨片补上下文（`~45K` 首轮放大至 `103K–199K`，耗时 `369–472 s`）。
2. **全局地图被局部覆盖**：`copied.DiffManifest = BuildDiffManifest(patchStr, rs.files)` 用当前分片覆盖了全仓清单，各分片连其他分片改了哪些文件都看不见。

### 6. 定稿方案：置顶重型全局骨架头 + 规格-代码同片内聚全文 + 最多 `1` 轮补证

- **`1x` 常规规模（`<= 150 KiB` diff，剔除测试后 `T0+T1 ≈ 90 KiB`）**：`>= 200k` 与 `128k` 模型 **`1` 次调用 `100%` 全文无损直审**（`64k` 模型拆 `2` 片），`0` 轮工具。
- **`5x` 峰值规模（如 `1,080 KiB` diff，`649 KiB` `T0+T1`）**：并发分片（`>= 200k` `4–5` 片、`128k` `7–8` 片），按“固定共享前缀 + 同片全文载荷”组织：

| 层级 | 内容 | `>= 200k` | `128k` | `64k` |
| :--- | :--- | ---: | ---: | ---: |
| **① 置顶共享前缀：全局架构索引**（全分片字节一致，首片写缓存、其余 `0.1x` 读缓存） | 全量 `<cr_diff_manifest>`（修复局部覆盖，`11 KiB`）；`package_imports` DAG 增量（`~3 KiB`）；被改 `T0` 文档章节大纲 + 协议/配置键增量（`~4 KiB`）；全仓被改导出符号/字段单行签名索引（`<= 6 KiB`） | `<= 24 KiB eff` | `<= 14 KiB eff` | `<= 8 KiB eff` |
| **② 置顶共享前缀：未改权威文档** | `<cr_authority_docs>`（全分片字节一致，共享缓存） | `<= 32 KiB eff` | `<= 20 KiB eff` | `<= 12 KiB eff` |
| **③ 分片内聚全文载荷**（**`100%` 保留函数体 diff，不折叠**） | 按文档内路径/包名引用 + `depgraph` 连通聚簇，把被改 `Spec/ADR` 与引用包同片打包；被 `>= 3` 片同时引用的枢纽文档（如 `protocol-and-config-schema.md`）按章节切片或仅留全局摘要防重复膨胀；附本片契约变更的跨片 1-hop `R1` 切片 | `120 KiB eff` + `12 KiB R1` | `72 KiB eff` + `8 KiB R1` | `36 KiB eff` + `4 KiB R1` |
| **单分片首轮总输入**（含 `~22 KiB` 指令/原则） | 严守窗口下钳并留足推理输出余量 | `~210 KiB`（`~58K tok`） | `~136 KiB`（`~38K tok`） | `~82 KiB`（`~23K tok`） |

```mermaid
flowchart LR
    P["Go 零 Token 预编译：全局骨架头 + 规格-代码同片聚簇 + 跨片 R1"] --> S["并发架构分片（共享置顶前缀缓存）"]
    S --> T["直出；需查远端分片时最多 1 轮并行 Read"]
    T --> F["触顶或超时：零工具单轮收尾"]
    F --> O["精简结构化发现 + 移交提示 + 权衡上报"]
```

### 7. 输出契约与多轮策略

- **单根因精简结构化**：禁止 `(A)(B)` 复合条目；标题 `<= 80` 字符；证伪链 `<= 3` 步；修复方向 `<= 2` 句；必填跨越的模块或文档边界；权衡类走独立上报通道，不得标阻塞。
- **多轮与迟发现监控**：仅在 Round 1 与终检运行；终检仅对本轮后变动过的契约面报新阻塞项，对首轮已审过且未再改动的旧代码新发现问题（数据丢失/安全除外）降为 `advisory` 并统计“迟发现率”（D7）。

---

## 四、`Lead Reviewer` 系统设计

### 1. 定位与 Go 侧零 Token 预处理

**Lead Reviewer** 是仲裁者与编辑，Round 1 **不自己找新问题、不开任何工具（`0` 轮）**：

```mermaid
flowchart LR
    R["各透镜原始报告"] --> N["规范化为候选发现（内置直出 / 外部 Skill 轻量转换）"]
    N --> V["Go 预校验：文件/行存在、diff 邻近性、证据非空"]
    V --> P["路径作用域 Precedent 预匹配"]
    P --> K["聚类：同文件/符号、正负 20 行、跨包调用边"]
    K --> B["按包分批（同一簇永不跨批）+ 附局部 R0 片段"]
    B --> L["Lead 按簇裁决（0 轮工具）"]
```

- **修复 D3 两大根因**：① 同一文件与调用链的候选簇强制进入同一批次；② **废除 `findMatchingFinding` 的“归一化标题完全相同才合并”**，改由 **Lead Reviewer** 对簇内全部候选语义合并与冲突消解，并保留来源 `lenses[]`。
- **兼容 `ADR-0007`**：外部挂载 `SKILL.md` 透镜继续原生产出自由 Markdown，经轻量规范化步骤接入；仅 `cr` 内置透镜可选直出结构化候选。

### 2. 输入、精简输出与 `advisory` 移出多轮账本

- **Round 1 输入**：每簇候选的一句话主张 + 证据位置 + 该簇涉及代码的 `R0` 片段（取代全量 `<net_diff>`）。
- **Round 1 输出**：每簇裁决（合并 / 拆分 / 丢弃并附理由）、严重性、优先级、验证级别，标题 `<= 80` 字符、`summary <= 400` 字节、证据 `<= 2` 段引用。
- **`advisory` 移出多轮账本（修复 D5）**：生成时即标为关闭状态的信息摘要，每会话保留上限（初值 `10`，按优先级截留，其余仅计数）展示给编码方，**不再进入 Round 2..N `<findings_ledger>`**。

### 3. Round 2..N 按 Finding 组装验证包

- 账本仅保留 `open` / `partial` 的阻塞项（已闭环项维持单行回归锚点）。
- 每条待验证阻塞项由 Go 组装独立“验证包”：编码方响应 + 触及该 **Finding** 位置的 delta hunk + 相关 `<cr_empirical_test_run>` 摘录，取代整段 `<delta_diff>`；输出仅含状态发生变化的条目。

### 4. 按决策分级路由模型（细化 `ADR-0010`）

| Lead 的工作 | 所需能力 | 模型 |
| :--- | :--- | :--- |
| 规范化、引用校验、聚类、判例路径匹配 | 确定性规则 | Go（零 Token） |
| 纯 `light` 簇的重复合并、排序、精简文字、上调严重性 | 局部归纳 | `models.light`（离线重放达标后启用） |
| **下调或丢弃 `heavy` 透镜（`architecture`）的阻塞项** | 校验强模型证伪链 | **`models.heavy`** |
| **跨透镜矛盾裁决、`ADR`/`Spec` 权衡免疫、审理 `Rebuttal`、`final_check`** | 规范与深度推理 | **`models.heavy`** |
| Round 2..N 例行 `fix` 验证（补丁 + 实跑测试全绿） | 对照证据 | `models.light`（延续 `ADR-0009` 降档） |

将 `Arbiter >= Max(Source)` 从“角色整体锁死 `heavy`”细化为“**任何削弱 `heavy` 结论的决定必由 `heavy` 作出**”。重设计缩小输入后，`5x` Round 1 `heavy` 约 `$0.25`、`light` 约 `$0.02`，主要省钱来自架构减量本身。

### 5. 统一严重性准入门槛

阻塞项必须同时满足：① `1x–10x` 现实包络内可触发的具体条件；② 源码或文档证据行；③ 影响属于数据丢失、安全、静默假绿、崩溃或契约破坏之一。

---

## 五、`1x` 与 `5x` 定量估算（待实测验证）

| 场景 | 现状（实测；标注“估算”者非实测） | 优化后（估算） | 主要来源 |
| :--- | :--- | :--- | :--- |
| 分片静态透镜（`5x` 删 `spec_paths`） | 实测 `27` 次调用（`13` `correctness` + `14` `simplification`）多次重复读 `35 KiB` 规格；重复读取 Token 估算 `~800K+`（非实测） | `0` 次读规格；轻量置顶头 `4–6 KiB` 仅付 `~8.1K` 等效 tok（`< $0.003`） | 消除 `Spec` 路径诱导的多轮 `Read` + 跨片缓存 |
| `architecture`，`1x`（`<= 150 KiB` diff） | `1` 次，`~112K` in / `~28K` out，`148 s` | `1` 次无损直审，`38K–48K` in / `8K–12K` out，`60–90 s`（约 `−60%`） | 单次装下、`0` 轮工具、精简输出 |
| `architecture`，`5x`（`1,080 KiB` 全量） | `5` 片，`508K–727K` in / `182K–211K` out，`$3.5–4.5`，`213–472 s` | `4–5` 片，`240K–290K` in（`60K–80K` 缓存命中）/ `40K–60K` out，`2–3 min` | 同片内聚消除 `2.5x–4.4x` 工具放大 + 精简契约 |
| **Lead Reviewer** Round 1，`5x` | `4` 批，`286K–299K` in / `73K–111K` out，`757–842 s` | `1–2` 批，`25K–40K` in / `8K–15K` out（约 `−85%`） | Go 预处理聚类 + `0` 工具 + 精简输出 |
| **Lead Reviewer** Round 2..N（每轮） | `40K–245K` in | 摘除 `advisory` 最高省 `~25K` in/轮；按 Finding 验证包预计再降 `30%–50%` | 消除 `70%` 死账本重发 |

---

## 六、Profiling、价值归因与持续迭代体系

### 1. 新增遥测指标

| 类别 | 指标 | 用途 |
| :--- | :--- | :--- |
| prompt 构成 | 各区块字节数（全局头 / 权威文档 / 同片载荷 / `R1` / 候选簇 / 账本 / 验证包） | 定位输入最大浪费点 |
| 发现漏斗 | 原始候选数 → 过校验数 → Lead 合并后数 → 阻塞数 → 结局分布 | 各透镜存活率与合并率 |
| 去重质量 | 账本内残留跨透镜近重复对率（`±20` 行） | 目标 `< 5%` |
| 范围纯度 | `architecture` 引用 `>= 2` 模块或“文档+实现”的占比 | 目标 `>= 80%`（收窄前后跟踪） |
| 收敛与稳定性 | 每轮新增阻塞曲线、迟发现率 | 衡量首轮覆盖稳定性 |
| 价值与代理信号 | 人工抽样标签（`critical / valuable / nitpick / wrong`）+ 修复 diff 规模、需新测比例、**Rebuttal** 采纳率 | 精确率与“每 `1K` Token 有价值发现数” |

### 2. 打破 `100% fixed` 精确率盲区

- 每周人工抽样 `10–20` 条阻塞 **Finding** 打价值标签（建议后续由独立 `cr` 子命令记录至 `~/.cr` 以便与遥测联合聚合）。
- 在 **Author Agent** 指南中明确鼓励对低价值或误判发现提交附证据的 **Rebuttal**，恢复抗辩信号的区分度。

### 3. 离线重放与评测集

- **可选落盘与离线重放**：在 `~/.cr` 下提供默认关闭、有体积上限的 prompt 与原始输出捕获开关，允许用真实历史报告**零 Token 验证聚类/校验/分批**，或低成本重放对比 Lead 提示词与 `light`/`heavy` 一致率。
- **真实历史评测集**：正样本（历史真实跨包架构缺陷与状态机 Bug）、负样本（局部 Bug 移交校验 + 已被 ADR 免疫的权衡）、变异注入（向干净快照注入双处状态推进/契约撕裂缺陷）。所有消耗真实费用或配额的 `cr eval` 运行**必须由人执行**。

---

## 七、正反例状态链与四阶段路线

### 关键正反例

1. **正例（规格-代码同片）**：`Spec 19` + `ADR-0010` 与 `internal/runner/claude.go`、`internal/pricing`、`internal/reviewer/pricing.go` 同片 → 模型同时看到计费规范与两处实现，**`0` 轮工具**抓出双算覆写。
2. **反例（`architecture` 折叠函数体）**：若折叠 `reply.go:163` 函数体只留签名，阶段 A 无从察觉 `budgetExceeded` 跳过终检 → 静默漏报 `12/15` 类阻塞项 → **Guard**：分片载荷 `100%` 保留函数体 diff。
3. **反例（分片静态透镜读 `Spec`）**：`correctness` / `simplification` 带 `spec_paths` 且 `Complete=true` → 模型要么违令调 `Read` 重复吞 `35 KiB` 规格撞上限，要么盲猜 → **Guard**：彻底移除路径，配 `0` 字节指令划界 + Lead 过滤。
4. **反例（`simplification` 误报 `Spec` 要求的新接口）**：`Spec` 要求预留单实现接口 → 若无划界会被误标 YAGNI → **Guard**：强制仅在无测试替身且无跨包契约角色时作 `advisory`，Lead 对照 `spec` 报告过滤。
5. **反例（Lead 跨批漏合并）**：同文件 `standards` 与 `correctness` 发现分落不同批，标题不同 → `findMatchingFinding` 不合并 → **Guard**：Go 按文件/符号/`±20` 行/调用边聚簇且簇不跨批，交 Lead 语义合并。
6. **反例（弱模型削弱强发现）**：`models.light` Lead 误将 `architecture` 阻塞项降级/丢弃 → **Guard**：凡涉及 `heavy` 阻塞项降级/丢弃、跨透镜矛盾、权衡免疫、**Rebuttal** 或终检，强制路由 `models.heavy`。
7. **反例（中途改 `Spec` 漏改代码致假绿）**：Round 1 同提 `spec.md`（`500` 行）与 `foo.go`（`1,500` 行），Round 2 按 `architecture` 意见改了 `spec.md`（`35` 行，`1.75% <= 40%`）却漏改 `foo.go:420` → 现有 `cr reply` 不重跑 `spec`、Delta Scope Lock 拦掉未改动行、重度改写终检不触发，直接假绿 `APPROVED` → **Guard**：`cr reply` 检测到已解析 `Spec` Blob SHA 变更时，随沙箱并发重跑 `1` 次 `spec`（`models.light`）并仅对新改条款下游失配豁免增量锁。

### 四阶段演进路线

| 阶段 | 内容 | 退出标准 |
| :--- | :--- | :--- |
| **阶段 A：零模型风险修复与观测** | Lead 按包聚类分批（废除标题全等合并）；`advisory` 移出 Round 2..N 账本并设摘要上限；补齐 prompt 字节构成与发现漏斗遥测；可选离线重放落盘 | 离线单测/重放全绿；跨透镜近重复对率显著下降；零新增模型成本 |
| **阶段 B：上下文重组与 `Spec` 分层** | 分片静态透镜删 `spec_paths`/`spec_boundary_paths`、`simplification` `0` 字节划界、置顶 `4–6 KiB` 轻量全局头；修复 `arch_shards.go` 局部覆盖 `DiffManifest`；`architecture` 上线重型共享头 + 规格-代码同片 + `1` 轮 `Read` + 精简输出；`cr reply` 新增 `Spec` Blob 变更按需并发重审与条款级增量锁豁免 | `architecture` `5x` 输出与时长显著下降；分片透镜零读 `Spec`；中途改 `Spec` 漏改代码回归测试拦截假绿 |
| **阶段 C：Lead 零工具与按决策分级** | Lead Round 1 关工具 + 每簇 `R0` 片段 + Round 2..N 验证包；离线重放验证 `light`/`heavy` 一致率后启用按决策分级路由 | Lead Round 1 降约 `85%`；涉及 `heavy` 阻塞项决策零倒挂 |
| **阶段 D：召回达标后收窄 `architecture`** | 待 `correctness` `ctxpack` `R1` 在人工执行的 `cr eval` 上证明能稳定抓回跨文件正确性缺陷后，将相应类别正式迁出 `architecture` | 跨文件缺陷联合召回不低于基线；`architecture` 范围纯度 `>= 80%` |

## 自证伪回执

- **[P1 概念与边界]**：保持 `correctness` 与 `architecture` 正交不合并，按上下文半径划界并在召回达标前暂不收窄；`Spec` 全文仅存在于 `spec` 与 `architecture` 两处；`0` 字节 `simplification` 划界避免引入规格摘录模块；严守 `ADR-0007` 与 `ADR-0008`，零新增 `config.yaml` 键。
- **[P2 不变量与状态演进]**：证伪并淘汰“单次折叠签名 + 两阶段猜假设”（漏报 `12/15` 函数体内阻塞项）；修复 `arch_shards.go` 规格代码分家与局部覆盖 `DiffManifest`；封堵“规格与代码同提、Round 2 仅改 `Spec`（`1.75% <= 40%`）漏改 `foo.go:420` 却因增量锁与不重跑 `spec` 假绿 `APPROVED`”漏洞（`Spec` Blob 变更并发重审 + 新改条款下游豁免增量锁）；按簇分批消除 `3/133` 去重崩塌；`advisory` 摘除前核实 `163/163` 未被处理；按决策路由锁死削弱 `heavy` 结论必用 `heavy`。
- **[P3 规模算账与最坏退化]**：`1,080 KiB` 实测 `T0+T1 = 649 KiB` raw（超 `160/96/48 KiB` 下钳），故 `5x` 下保持 `4–5`（`200k`）/ `7–8`（`128k`）分片并配合共享前缀；分片静态透镜轻量置顶头 `4–6 KiB` 在 `45` 次调用下仅多付 `< $0.003`；枢纽 `T0` 文档（被 `>= 3` 片引用）按章节切片或摘要防止重复膨胀。
- **[P4 故障隔离与可诊断性]**：新增区块字节构成、漏斗、近重复率、纯度与迟发现率遥测，配合可选离线重放与人工抽样价值标签打破 `100% fixed` 盲区；所有付费/耗配额的 `cr eval` 统一由人类执行。
- **已免疫显式权衡（Fixed Point）**：接受 `5x` 下 `architecture` 维持并发分片而非单次调用以保函数体零漏报；接受 `simplification` 极偶发 `advisory` 交由 Lead 过滤以保零额外解析开销；接受 `architecture` 阶段 D 前保留跨文件正确性兜底。
