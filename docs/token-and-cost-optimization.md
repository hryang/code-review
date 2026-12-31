# Token 与成本优化设计：Shard Context Pack

> **定位**：`cr` Token 与成本优化的设计蓝本，用于指导后续 `Spec 20` 与 `ADR-0011` 起草；二者定稿前，本文不构成对外行为契约。
> **基线日期**：2026-12-27。
> **事实来源**：`github.com/hryang/code-review` 在 `fd7bfda..0fd065c` 及基于 `0fd065c` 的 `Spec 16–19` 变更（合入 `0fd065c..b018081`；完整大改动复测区间 `0fd065c..9ce96d3`）上的本地遥测记录（`604` 次 `runner_invocation`，`355` 次 `ok`）。重建命令见 [architecture-and-lead-reviewer-optimization.md](./architecture-and-lead-reviewer-optimization.md)。
> **自包含说明**：本设计参考并修正了一份外部 Token 优化方案（下称“外部方案”）。其主张概括于“背景”一节，后文凡涉及之处均就地展开，读者无需阅读原文。

## 摘要

| 指标 | 现状（实测） | 目标 | 手段 |
| :--- | ---: | ---: | :--- |
| light **Review Lens** 平均轮次 | 15.3 turns/次 | 平均 `≤ 4`（目标值，不是上限） | 预编译确定性上下文 + prompt 轮次预算 + 防失控硬上限 |
| light 透镜 Gross Input（1x） | 20.3M | `≤ 7.2M`（`−64%～−73%`） | 轮次下降的二次效应 + 跨透镜共享前缀 |
| `cr eval` 召回 | 基线 | **零退化** | R0 不折叠、不静默截断、未展开项显式告警 |
| 新增用户配置项 | — | `0` | 全部常量程序内部收口 |
| 构建约束 | `CGO_ENABLED=0` | 保持 | 解析器走纯 Go 路径（§十一） |

一句话：**把模型在运行期用工具“手动做图遍历”的确定性工作，前移到 Turn 1 之前由 `cr` 一次性完成，并放进跨透镜共享的缓存前缀。**

---

## 背景

**出发点**：cr 在某次评审时，仅在“正确性”一个审查维度上，就从 55 KB 初始 prompt 跑出 92 轮工具调用、累计输入 7.79M Token（平均每轮 84.7K，峰值 155K）。原因归结为两点：

1. 模型在运行期充当“手动图遍历器”：为看清 diff ±3 行之外的锁去读取整个文件，为确认签名变化反复全仓 Grep；
2. 所有中间结果永久留在单线程对话历史中，每轮都被重发一次。

围绕这个问题，之前讨论了一些思路。总结如下：

| 机制 | 内容 |
| :--- | :--- |
| 多分辨率上下文金字塔 | 调用模型前，用语法分析把上下文分三层：**R0** = 含变更的完整函数 / 类型原文；**R1** = 同模块未修改成员的“签名 + 读写字段”目录、所有函数体变更的 1-hop 调用点切片、跨界字面量匹配；**R2** = 其余代码只留行号与按需读取句柄 |
| 无状态预编译 | 用 Tree-sitter（多语言语法分析库）+ ripgrep（命令行文本检索工具）在约 300 ms 内完成上述提取，不建设 SCIP / LSP 等需要编译环境的语义索引 |
| 倒置前缀布局 | 按顺序排列四块：Block 0 = 约 550 tok 的通用工程不变量（并发、错误、信任、兼容）；Block 1 = 全 PR 变更清单与告警；Block 2 = 45K–60K tok 代码载荷（主缓存断点）；Block 3 = 审查维度专属指令，压缩到 `≤ 300 tok` 放在最后 |
| 星型分叉重置 | 4 个审查维度（正确性、安全与污点流、数据兼容、分布式不变量）各自从同一代码前缀分叉；需要深挖时最多追加 5 跳工具调用，得出结论后丢弃该分支的对话历史，回到共享前缀 |
| 命中率约束 | 对共享前缀 `≥ 45K tok` 的大 PR，要求缓存命中率 `≥ 99%`，由此推出尾部 `≤ 300 tok` |
| 60K 分片 + 全局清单 | R0 + R1 超过 60K tok 时按调用图连通分量拆分，每片前挂约 2K tok 的全 PR 变更概览 |
| 多态告警 | `Close`、`handle` 等高频同名方法按 import 过滤后仍超过 25 处时截断，并显式告知模型 |
| 跨界字面量锚点 | 扫描 Proto 字段、SQL 表列、Redis key、MQ topic、YAML 配置键在仓库内的其他使用处 |
| 次级风险信号 + 跨维汇总 | 各维度额外上报“单独不构成缺陷、但有跨模块耦合风险”的观察，最后一次汇总调用把它们交叉组合，寻找涌现型故障 |
| 沙箱验证后置 + 1 小时缓存 | 编译与测试放到所有文本分析之后批量执行，并开启 1 小时缓存有效期，避免长编译让默认 5 分钟缓存过期 |
| 收回整文件读取 | 运行期只允许 `read_symbol`（按符号读取）与 `search_literal`（字面量检索），不允许读取整个文件 |

**目标数字**：4 个维度全流程合计输入 `≤ 750K`（其估算为 0.66M），相对单维度 7.79M 基线下降 `> 90%`；预计投入约 12.5 人周。

> **注意**：上述思路并不是所有都适用 cr，例如有些机制与 `cr` 的既有约束冲突（Agent CLI Runner、`CGO_ENABLED=0`、1 个 **Review Lens** = 1 个原版 Skill），或经算账收益为负。逐项取舍见 §十五。

---

## 一、实测基线与诊断

### 1. 口径

- **Gross Input**：一次 Runner 调用内所有轮次送入模型的输入 Token 总和（含缓存读）。`claude` 由 CLI 回报 `modelUsage` 聚合；`agy` 只回报总量，无 `cached_tokens` / `num_turns`。
- **放大倍数** = `input_tokens ÷ (prompt_bytes ÷ 3.6)`：首轮 prompt 被多轮工具循环放大的倍数。`3.6 B/tok` 是对中英混合代码的保守换算，绝对值有 ±30% 误差，但用于横向比较足够。
- **成本**：`cost_accuracy=exact` 来自 CLI 回报；`estimated` 由 `internal/pricing` 按全未缓存计价，是**上界**。

### 2. 各透镜分布

| 后端 / 角色 | n | prompt 中位 | 单次 input 中位 | p90 input | 放大倍数 | 缓存命中 | turns 中位 | 时延中位 |
| :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `claude` `correctness` | 16 | 62 KiB | 181K | 608K | 10.7x | 92% | 14 | 193s |
| `claude` `standards` | 34 | 67 KiB | 116K | 197K | 6.5x | 75% | 11 | 99s |
| `claude` `simplification` | 28 | 70 KiB | 130K | 285K | 6.5x | 82% | 10 | 64s |
| `claude` `spec` | 1 | 40 KiB | 875K | — | 75x | 77% | 50 | 470s |
| `agy` `correctness` | 37 | 9 KiB | 113K | 138K | 41x | — | — | 91s |
| `agy` `standards` | 38 | 10 KiB | 100K | 133K | 34x | — | — | 70s |
| `agy` `architecture` | 38 | 33 KiB | 112K | 160K | 9.1x | — | — | 148s |
| `agy` `lead_reviewer` | 74 | 88 KiB | 83K | 167K | 4.0x | — | — | 109s |

观察：

1. `claude` 全量 81 次调用共 **1,236 turns（15.3 turns/次）**，**最少的一次也有 6 turns**。
2. prompt 越小，放大倍数越高（`agy` 9 KiB prompt → 41x）：模型拿到的上下文越少，越依赖工具自己去取。
3. `lead_reviewer` 放大仅 4.0x：它的输入是已汇总的 **Finding** 账本，几乎不需要再探查仓库。这说明**放大来自“探查”，而不是来自 CLI 本身**。

### 3. 会话级

| 会话（`github.com/hryang/code-review` 变更区间） | 调用 | Gross Input | prompt 合计 | 放大 |
| :--- | ---: | ---: | ---: | ---: |
| `7b1c990..60086b9`（`Spec 10`，`15` 轮） | 50 | 5.74M | 1,605 KiB | 12.6x |
| `c44c50a..0fd065c`（`Spec 14 & 15`，`16` 轮） | 51 | 5.31M | 2,589 KiB | 7.2x |
| 基于 `0fd065c` 的 `Spec 16–18`（`78` 文件 / `805 KiB`，中止） | 34 | 3.69M | 395 KiB | 32.8x |
| 基于 `0fd065c` 的 `Spec 16–19`（合入 `0fd065c..b018081`，Carbon 主审 / 5m 超时） | 43 | 5.48M | 3,235 KiB | 6.0x |
| 基于 `0fd065c` 的 `Spec 16–19`（合入 `0fd065c..b018081`，Neon 主审 / 10m 超时） | 56 | **21.07M** | 4,143 KiB | 17.9x |

`Spec 16–19`（合入 `0fd065c..b018081`，Neon 主审 / 10m 超时）拆解：

| 角色 | 后端 / 模型 | 调用 | turns | Gross Input | cached | 成本 |
| :--- | :--- | ---: | ---: | ---: | ---: | ---: |
| `correctness` | `claude` / DeepSeek flash | 13 | 333 | 12.47M | 11.57M | `$2.56` |
| `simplification` | 同上 | 14 | 235 | 3.50M | 2.96M | `$0.83` |
| `standards` | 同上 | 18 | 233 | 3.18M | 2.42M | `$1.20` |
| `spec` | 同上 | 1 | 50 | 0.87M | 0.68M | `$0.35` |
| `verification` | 同上 | 1 | 11 | 0.24M | 0.21M | `$0.04` |
| `architecture` | `agy` / neon-high | 5 | — | 0.51M | — | `$3.54`（上界） |
| `lead_reviewer` | `agy` / neon-high | 4 | — | 0.29M | — | `$2.11`（上界） |

light 透镜占 **96% 的 Token**；`correctness` 单透镜平均 **25.6 turns/次**。

### 4. 账单构成

同一份 `claude` 用量（缓存读 21.2M、非缓存 3.53M、输出 1.71M）按两套价格折算：

| 计价（每百万 Token：缓存读 / 输入 / 输出） | 缓存读 | 非缓存输入 | 输出 |
| :--- | ---: | ---: | ---: |
| DeepSeek（`0.028 / 0.28 / 0.42`） | 26% | 43% | 31% |
| Sonnet（`0.3 / 3 / 15`） | 15% | 25% | **60%** |

**推论**：只优化缓存命中率，最多作用于账单的 15–26%。

### 5. 根因

原 `writeInlinedShardTurnBudget`（已在 v2 由 [compile.go](../internal/reviewer/compile.go) 取代）同时下达两条互斥指令：

```text
- HARD TURN BUDGET: ... Use at most 2 read-only tool-call turns ...
- MANDATORY TOOL RULES: When locks, resources, or control flow extend beyond ±3 visible
  lines, you MUST Read the complete function; when exported signatures, structs, error
  contracts, or [D] deleted symbols change, you MUST Grep callers.
```

一个改了 10 个函数、3 个导出签名的 shard，按 `MUST` 规则至少需要 `10 次 Read + 3 次 Grep + N 次读调用方`。即使并行批处理，模型也很难在 2 轮内完成，于是它选择服从 `MUST`，轮次失控。

本质：**外围作用域与调用方都是确定性信息，却被交给模型在运行期逐轮手动采集**；每采集一轮，就把此前全部历史重发一次。

---

## 二、成本模型：为什么“减轮次”比“提命中率”更有效

### 1. 单次调用的输入公式

设 `S` 为 CLI 每轮固定脚手架（系统提示 + 工具 Schema），`P` 为首轮 prompt，第 `k` 轮的模型输出为 `o_k`、工具返回为 `r_k`，共 `T` 轮：

```text
G(T) = Σ_{t=1..T} [ S + P + Σ_{k<t} (o_k + r_k) ]
     ≈ T·(S + P) + T·(T−1)/2 · (ō + r̄)
```

- **线性项** `T·(S+P)`：每轮重发固定前缀，大部分命中缓存（按 0.1x 计价）。
- **二次项** `T(T−1)/2 · (ō + r̄)`：历史累积。每轮新增的工具返回在**下一轮**才能被缓存，首次出现时按全价计费。

### 2. 预编译改变了什么

| 杠杆 | 作用的项 | 效果 |
| :--- | :--- | :--- |
| 轮次 `T`：`15.3 → 4` | 线性项 ×0.26，二次项 ×`(4·3)/(15.3·14.3)` ≈ ×0.055 | 主收益来源 |
| 把 `r_k` 中的确定性部分前移进 `P` | 二次项中的 `r̄` 下降，`P` 上升 | `P` 只付一次，且可跨透镜共享 |
| 跨透镜共享前缀（ADR-0010 布局） | 同一 shard 的 5–6 路透镜 | 同一份 R0/R1 写缓存 1 次、读 4–5 次 |

### 3. 跨透镜去重：被忽视的第二收益

现状下，同一 shard 的 `correctness`、`standards`、`simplification`、`security`、`spec` 各自独立地 Read 同一批函数、Grep 同一批调用方：

```text
现状：每个透镜 × 每份工具返回 → 首次出现全价计费（5 路 × r）
预编译：R0/R1 位于 lens_id 之前的共享前缀 → 1 次缓存写 + 4 次缓存读
       成本比 ≈ (1 + 4 × 0.1) ÷ 5 = 0.28
```

即使模型最终读取的信息量不变，仅“去重”这一项就让这部分上下文的成本降到约 `28%`。

### 4. 为什么不把命中率当目标

外部方案的推导：设共享前缀长度为 `P`、每次调用在前缀之后追加的未缓存尾部为 `Δ`，单次命中率为 `P ÷ (P + Δ)`；要求 `≥ 99%` 即 `Δ ≤ 0.0101 P`，`P = 50K` 时 `Δ ≤ 505 tok`，于是把维度指令压到 `≤ 300 tok`。按其设定（`P = 50K`，每个 PR 13 次调用 = 4 个维度初扫 + 8 次下钻验证 + 1 次汇总），把 Δ 从 300 放宽到 2,000 tok：

```text
新增未缓存量 = 13 × 1,700 = 22.1K tok
DeepSeek：22.1K × $0.28/M ≈ $0.006 / PR
Sonnet：  22.1K × $3/M    ≈ $0.066 / PR
```

代价可忽略，而 300 tok 装不下透镜规则、**Precedent** 与输出契约。命中率只作为观测指标。

---

## 三、设计原则

1. **确定性**：相同 `(TreeSHA, Review Shard)` 产出字节相同的上下文，保护跨透镜前缀缓存（ADR-0010）。
2. **作用域内无损**：被修改的函数 / 类型内部不折叠、不摘要、不删词；有损只允许发生在“未修改的远端代码”，且必须以指针形式显式披露。
3. **无偏**：不按缺陷类型编写特化提取规则（如“专门提取锁序”）；只按语法结构（作用域、调用关系、字面量）选取，具体缺陷由 **Review Lens** 判断。
4. **有界且透明**：所有预编译内容共享一个预算；超出的部分折叠为指针，并以 `<cr_unexpanded>` 告知模型，**禁止静默截断**。
5. **快照一致**：只读本轮 `TreeSHA`，不读可能被 **Author Agent** 并发修改的工作区（ADR-0008）。
6. **零旋钮**：常量程序内部收口，由评测校准，不暴露配置。
7. **纯 Go**：保持 `CGO_ENABLED=0` 与 ADR-0006 的六平台静态分发。

---

## 四、Context Pack 总体设计

### 1. 模块与接口

新增深模块 `internal/ctxpack`，对 `internal/reviewer` 只暴露**一个函数**：

```go
// Compile builds the deterministic, budget-bounded context for one Review Shard.
func Compile(src fs.FS, netDiff string, budget int) Pack

type Pack struct {
	Body       string    // rendered <cr_shard_context> block
	Complete   bool      // every candidate fully expanded; no pointer emitted
	NeedsSplit bool      // floors alone exceed budget; caller should split the shard
	Unexpanded []Pointer // folded items, also rendered into Body as <cr_unexpanded>
	Usage      Usage     // per-layer bytes and folded counts for telemetry
}
```

**接口不变量**（调用方须知的全部事实）：

| 不变量 | 含义 |
| :--- | :--- |
| 确定性 | 相同 `(src 内容, netDiff, budget)` → 字节相同的 `Body` |
| 预算 | `NeedsSplit == false` 时 `len(Body) <= budget` |
| 单调 | `budget` 增大时，任何已展开项不会被折叠回指针 |
| 不静默截断 | 每个未展开项必出现在 `Unexpanded`，且在 `Body` 中以告警呈现 |
| 只读 | 只经 `src` 读取，不触碰工作区与 `.git/` |
| 无错误返回 | 单文件读取或解析失败时降级为指针并计入 `Usage`，不拖垮整个 shard |

### 2. 流水线

```mermaid
flowchart LR
    D["netDiff"] --> H["Hunk 解析（复用 diffpack）"]
    H --> G["生成码/机械变更识别"]
    G --> C["候选生成"]
    S["src：TreeSHA 快照"] --> C
    C --> R0["R0 带 diff 标记的外围作用域"]
    C --> R1["R1 1-hop 调用点切片"]
    C --> LA["跨界字面量锚点"]
    C --> DS["删除文件骨架"]
    R0 --> A["预算分配器：保底 + 共享池 + 轮转升级"]
    R1 --> A
    LA --> A
    DS --> A
    A --> P["确定性渲染 + 指针聚合 + 未展开告警"]
    P --> O["Pack"]
```

### 3. Prompt 布局与缓存断点

```text
┌──────────────────────────────────────────────┐
│ <cr_context> 公共约束 + base_ref + patch_path │  ┐
│ <cr_shard_scope> shard i/N + shard_files      │  │ 同一 shard 的 5–6 路透镜
│ <cr_diff_manifest>                            │  │ 字节完全相同 → 共享前缀缓存
│ <cr_shard_context>   ← ctxpack.Compile().Body │  │ （本设计扩大了这一段）
│   <cr_diff> … </cr_diff>                      │  │
│   <cr_scope> … </cr_scope>          (R0)      │  │
│   <cr_callers> … </cr_callers>      (R1)      │  │
│   <cr_anchors> … </cr_anchors>      (字面量)   │  │
│   <cr_unexpanded> … </cr_unexpanded>          │  ┘
├──────────────────────────────────────────────┤
│ lens_id / axis_focus / 透镜专属锁与轮次规则      │  ┐ 每路透镜不同
│ <cr_lens_instructions> SKILL 正文               │  │ （ADR-0007：1 Lens = 1 Skill）
│ <cr_execution_override>                       │  ┘
└──────────────────────────────────────────────┘
```

与外部方案“倒置前缀布局”的区别：二者都把共享内容放在前面、透镜专属内容放在后面；但外部方案还要求尾部 `≤ 300 tok`，而 `cr` 的透镜尾部是完整的上游 SKILL 正文（数 KB，ADR-0007 要求 1 个 **Review Lens** 对应 1 个原版 Skill，不得删改）。本设计**扩大共享前缀**（把原本由各透镜分别用工具取回的内容放进前缀），而不是**压缩尾部**，因此不与 ADR-0007 冲突。

### 4. 渲染样例

```xml
<cr_shard_context complete="false" budget_bytes="65536" used_bytes="58112">
<cr_diff>
diff --git a/internal/lease/lease.go b/internal/lease/lease.go
@@ -118,7 +118,9 @@ func (m *Manager) RenewLease(ctx context.Context, id string) error {
…（原始 unified diff，与现有 <cr_inline_shard_diff> 相同）
</cr_diff>
<cr_scope path="internal/lease/lease.go" symbol="(*Manager).RenewLease" lines="96-161" form="full">
  96   func (m *Manager) RenewLease(ctx context.Context, id string) error {
  97   	m.mu.Lock()
  98   	defer m.mu.Unlock()
 …
 120 - 	if err := m.store.Renew(ctx, id); err != nil {
 121 - 		return err
 120 + 	if err := m.store.Renew(ctx, id); err != nil {
 121 + 		return &TransientError{Err: err}
 …
 161   }
</cr_scope>
<cr_callers symbol="(*Manager).RenewLease" change="error_contract" total_sites="3" shown="3">
<site path="internal/scheduler/tick.go" lines="208-224" in="(*Ticker).renewAll">
 …（调用点上下 8 行）
</site>
…
</cr_callers>
<cr_unexpanded>
- callers of (io.Closer).Close: 195 sites not expanded; by package: pkg/store 37, pkg/net 61, …; use Grep if relevant
- scope internal/fsm/machine.go:(*FSM).Step (1,480 lines) shown as hunk ±40 lines; full range 40-1520
</cr_unexpanded>
</cr_shard_context>
```

格式要点：

- 行号前缀让模型引用 **Finding** 位置时不必再 Read 文件。
- `form` 取值 `full` / `hunk_window` 等，告知模型当前看到的是否完整。
- `<cr_unexpanded>` 是模型**唯一应该动用工具**的清单。

---

## 五、R0：带 diff 标记的外围作用域

### 1. 要解决的问题

unified diff 默认只给 hunk 上下 ±3 行。实测最常见的“看不全”有三类：

| 类型 | 例子 | ±3 行下模型看到的 |
| :--- | :--- | :--- |
| 资源生命周期 | `Lock()` / `defer Unlock()` 在函数开头，改动在第 50 行 | 看不到锁，无法判断临界区 |
| 错误契约 | 函数末尾统一 `return wrap(err)`，改动在中段 | 看不到错误最终如何包装 |
| 控制流 | 外层 `for` / `select` 的 `break` / `continue` 目标 | 看不到改动处于哪层循环 |

现状由模型 `Read` 整个文件来补。外部方案给出过一个例子：在 1,200 行的 Go 文件中修改 65 行的 `RenewLease` 方法，整文件读取约 14.4K tok，而只取外围函数约 780 tok，下降 94.6%，且锁与 `defer` 都在其中。

### 2. 算法

```text
for each hunk h in shard:
    file := src.Read(h.path @ TreeSHA)               // 新版本
    tree := parse(file)                              // §十一
    node := smallest enclosing node of h.newRange whose kind ∈ ScopeKinds
            (function, method, type decl, impl block, class, top-level var/const block)
    if node == nil:                                  // 文件顶层改动（import、包级语句）
        node := h.newRange ± 40 lines
    merge overlapping nodes within the same file
    render node with diff annotation (§3)
```

- **ScopeKinds** 按语言列表维护，选“最小的函数级节点”，而不是最外层类：一个 3,000 行的类里改了一个方法，只取该方法。
- 同一函数内多个 hunk 合并为一个 R0 项，避免重复。
- 新增文件（`A`）：diff 本身已是全文，R0 不重复，只记录作用域索引供 R1 使用。

### 3. 为什么必须保留 `-` / `+` 标记

若 R0 直接取新版本源码，被删除的行会**彻底消失**：

```text
反例：hunk 删除了
-   if !authz.Allowed(ctx, req.Tenant) {
-       return ErrForbidden
-   }
纯新版本 R0：模型看到一个完整、通顺的函数，没有任何异常信号 → 静默假绿
diff 标记 R0：删除行以 “-” 原位出现在函数上下文中 → 模型能判断“鉴权被删”
```

渲染规则：作用域内未改动的行原样输出（前缀两个空格），删除行以 `-` 插回其原位置，新增行以 `+` 标记；行号使用**新版本行号**，删除行使用旧版本行号并加 `-` 前缀，保证可引用。

### 4. 尺寸实测与上限

| 场景 | R0 大小 | 处理 |
| :--- | ---: | :--- |
| 典型方法（`RenewLease`，65 行） | ~2.8 KiB | `full` |
| 中型函数（300 行） | ~12 KiB | `full`（预算允许时） |
| 巨型函数（1,480 行状态机） | ~58 KiB | 保底为 `hunk_window`（hunk ±40 行）+ 完整范围指针；共享池有余量时再升级 |

R0 **内部不折叠**，但“是否完整给出”由预算分配器决定（§九）。外部方案规定 R0 必须 100% 给出完整作用域原文且不设上限，遇到巨型函数时只能让单个前缀超出上限；本设计保留“作用域内部不折叠”，但允许预算不足时先给 hunk 窗口，这是唯一的修正。

### 5. 生成码与机械变更

在 R0 之前识别并折叠（复用并扩展 `diffpack` 的 Tier 分类）：

| 类别 | 识别方式 | 处理 |
| :--- | :--- | :--- |
| 生成码 | `*.pb.go`、`*_gen.go`、`zz_generated*`、文件头 `Code generated ... DO NOT EDIT.` | 不生成 R0，只保留签名级差异摘要 |
| Lockfile | 现有 `TierT2ALockfile` | 不内联（沿用现状） |
| 纯重命名 | diff 仅含 `rename from/to` 或相似度 100% | 只记一行 |
| Mock / 快照 | `mock_*.go`、`__snapshots__/` | 签名级摘要 |

外部方案对一个 7,000 行 PR 的估算：生成码与机械变更约 36K tok，折叠为签名摘要后约 1.5K（−95.8%）。实际收益取决于仓库的生成码比例。

---

## 六、R1：1-hop 调用点切片

### 1. 要解决的问题

改了一个函数，最大的风险往往不在函数内部，而在**调用方是否仍然成立**：

- 返回值语义变了（签名未变）：调用方的 `errors.Is` 判断失效；
- 结构体字段删了：调用方编译通过但读到零值（反射 / JSON）；
- 删除符号（`[D]`）：调用方在其他 shard，静态看不到。

现状由模型 `Grep` 再逐个 `Read`。这是轮次最多的来源：一个契约变更通常要 1 轮 Grep + 1–3 轮读调用方。

### 2. 哪些符号需要找调用方

| 变更类型 | 判定 | 找调用方 |
| :--- | :--- | :--- |
| `[D]` 删除符号 | 旧版本有、新版本无 | **必须** |
| 签名变更 | 参数 / 返回值 / 接收者变化 | **必须** |
| 错误契约变更 | 函数体内 `return` 的错误值或包装方式变化 | **必须** |
| 导出类型字段变更 | struct 字段增删、tag 变化 | **必须** |
| 函数体变更 | 其余改动 | 预算允许时 |
| 未导出且仅文件内使用 | — | 由 R0 覆盖，不单独找 |

外部方案主张对所有函数体发生变更的函数都提取 1-hop 调用点。按它自己对 7,000 行 PR 的估算：生成码摘要 1.5K + R0 36K + R1 38K = 75.5K tok，已超过它为单个缓存前缀设定的 60K 注意力安全上限。本设计把“必须”与“预算允许”分开，由分配器决定后者。

### 3. 检索与过滤

```text
for each symbol s needing callers:
    hits := literal search for s.Name across src         // 进程内纯 Go 实现，不调用外部命令
    for each hit in hits:
        tree := parse(hit.file)
        keep hit only if:
            - hit 是调用 / 引用节点（排除注释、字符串、同名声明）
            - hit.file 的 import 集合包含 s.Package（同包时免检）
    rank kept hits by:
        1. 是否位于本 shard 之外（跨 shard 优先：本 shard 内的已在 diff/R0 中）
        2. 包距离（目录树最短路径）
        3. 路径字典序（保证确定性）
```

import 过滤是同名噪音的主要消除手段：`Close`、`Get`、`Handle` 这类名字在 Go 仓库里动辄上百处，过滤掉未 import 目标包的文件后通常降一个数量级。剩余的仍过多时，交给预算分配器折叠。

### 4. 切片窗口

- 默认取调用点**所在语句**上下各 8 行（约 17 行 × 40 B ≈ 700 B ≈ 200 tok）。
- 若调用点位于 `if err := f(); err != nil { … }` 等复合语句，扩展到整个语句块，保证模型能看到返回值被如何处理。
- 同一函数内多个调用点合并为一个切片。

### 5. 接口多态的边界

Go 接口、Rust trait、Java 接口的动态分派在纯语法层面无法穷尽实现方。精确解析需要编译器级语义索引（如 SCIP 索引，或 `gopls`、`rust-analyzer` 等语言服务器），要为每种语言维护编译环境，投入与运维成本高。本设计不引入，而是：

- 接口方法签名变更时，列出“同名方法实现”候选（同名 + 接收者类型实现了该接口的语法近似），不保证完整；
- 在 `<cr_unexpanded>` 中明确写出 `polymorphic: implementations not exhaustively resolved`，交由模型判断是否需要进一步查找。

---

## 七、跨界字面量锚点

### 1. 要解决的问题

分布式系统里最隐蔽的破坏发生在**语言之外**：

| 契约载体 | 例子 | 单语言调用图能否看到 |
| :--- | :--- | :--- |
| Protobuf 字段 | 删除 `tenant_id = 7` | 只能看到 Go 生成码，看不到其他语言消费者 |
| SQL 表 / 列 | 重命名 `lease_epoch` 列 | 看不到 `.sql` 迁移与其他服务的查询 |
| Redis key 模板 | `lease:%s:epoch` → `lease:v2:%s:epoch` | 看不到读同一 key 的其他进程 |
| MQ topic | `orders.created` | 看不到消费者 |
| YAML / Envoy 配置键 | 超时、限流键名 | 看不到部署配置 |

### 2. 提取与过滤

```text
from diff (+ and − lines):
    extract literals matching contract shapes:
        - proto: message/field names in *.proto hunks
        - SQL: identifiers after CREATE/ALTER/TABLE/COLUMN/FROM/JOIN/UPDATE/INSERT INTO
        - key templates: string literals containing ':' or '.' separators with ≥ 2 segments
        - YAML keys: changed key paths in *.yaml / *.yml
    drop literal if:
        - length < 6 or no separator (e.g. "status", "id")
        - appears in > 20 files across the repo (generic word)
    for each kept literal:
        search src; keep up to 3 inline sites (excluding the diff itself), rest → pointer
```

“出现在超过 20 个文件”这一阈值的依据：真正的契约字面量通常只有 1 个生产者 + 1–3 个消费者；超过 20 个文件的字符串几乎都是通用词或日志前缀，内联只会带来噪音。阈值由评测校准。

### 3. 为什么放在最后阶段

字面量锚点的召回收益依赖仓库形态（单体 Go 仓库几乎没有收益，多语言微服务仓库收益最大），且误报率最高。因此放在 Go R0/R1 验证有效之后实施（§十六 阶段 3）。

---

## 八、删除文件骨架

沿用 ADR-0010 已有机制（共享实现见 [`diffpack.BuildDeletedFileSkeleton`](../internal/diffpack/deleted_skeleton.go)，最初位于 `reviewer/shard_inline.go`）：整文件删除时不内联全部 `-` 行，只保留顶层声明（`≤ 2 KiB`），完整补丁仍在 `snapshot_patch_path` 中可查。`ctxpack` 与被删文件骨架共享该实现，并将被删除的导出符号自动加入 R1 的“必须找调用方”清单——这正是“删除符号但调用方在其他 shard”的反例所需要的。

---

## 九、预算分配器

### 1. 为什么不用固定分额

| 方案 | 反例 | 结果 |
| :--- | :--- | :--- |
| 固定分额（R0、R1 各 16 KiB） | R0 需要 28 KiB，R1 只需 4 KiB | R0 被折叠，R1 空着 12 KiB |
| 纯共享池（先 R0 后 R1 贪心） | 60 KiB 巨型函数 + `Close()` 200 处调用 | R0 吃光预算，调用方全丢 |
| **保底 + 共享池 + 轮转升级** | 以上两例 | 例一全部放下；例二两者都有保底，余量轮流分配 |

### 2. 算法

```text
input: diff D, candidates per symbol, budget B
avail := B − size(D)

# Phase 1: floors (cheap, every symbol)
for each changed symbol s (in risk order):
    take floor(s):
        R0: hunk ±40 lines + full-range pointer
        R1 (if s needs callers): 1 inline site + callers aggregated by package
if Σ floor > avail:
    return Pack{NeedsSplit: true}

# Phase 2: round-robin upgrades
pool := avail − Σ floor
queue := symbols sorted by (risk tier, path, line)
loop:
    progressed := false
    for each s in queue:
        next := s.nextUpgrade()        # R0 full → R1 +1 site → anchors → …
        if next != nil and size(next) ≤ pool:
            apply(next); pool −= size(next); progressed = true
    if not progressed: break

# Phase 3: everything not applied → <cr_unexpanded>
```

风险序：`[D]` 删除 > 签名 / 错误契约 / 字段变更 > 函数体变更 > 字面量锚点。

### 3. 性质

| 性质 | 保证方式 |
| :--- | :--- |
| 确定性 | 队列排序键全为确定值 `(risk, path, line)`；无 map 迭代顺序依赖 |
| 不超预算 | 每次升级前检查 `size ≤ pool` |
| 终止 | 每轮至少应用一次升级，否则退出；升级序列有限 |
| 公平 | 轮转使每个符号每轮最多升一级，单个大项无法一次吃光池子 |
| 单调 | 预算增大时，相同顺序下已应用的升级仍会被应用 |

### 4. 指针聚合

200 处调用点逐行列指针约 12 KiB，本身就会撑爆预算。因此指针按包聚合：

```text
callers of (io.Closer).Close: 195 sites not expanded; by package:
  pkg/store 37, pkg/net 61, pkg/rpc 44, internal/fsm 18, … (8 packages)
```

约 40 B/包，200 处 ≈ 8 包 ≈ 0.3 KiB。

### 5. 与 shard 拆分的配合

```mermaid
flowchart TD
    A["PlanShards 按 diff 有效字节切分"] --> B["ctxpack.Compile(shard, 64 KiB)"]
    B -->|NeedsSplit=false| C["渲染 prompt"]
    B -->|NeedsSplit=true 且文件数 > 1| D["按依赖序对半拆分"]
    D --> B
    B -->|NeedsSplit=true 且单文件| E["降级：R0 全部 hunk_window，Complete=false"]
    E --> C
```

单文件 shard 仍超保底时降级而不再拆分，保证循环终止。

---

## 十、Prompt 契约与 Runner 变化

### 1. 轮次规则改写

删除互斥的 `MANDATORY TOOL RULES`，改为与 Pack 状态一致的规则：

| Pack 状态 | 写入 prompt 的规则 |
| :--- | :--- |
| `Complete=true` | 上下文已完整预编译；不要调用工具，直接输出评审 |
| `Complete=false` | 上下文已预编译；仅针对 `<cr_unexpanded>` 列出的项使用工具，最多 2 轮并行调用，第 3 轮必须输出 |

### 2. 三层轮次控制

**什么是一轮（turn）**：模型的一次响应。若响应中含工具调用，CLI 执行工具，把结果追加到对话后发起下一轮；一次响应里并行发出的多个工具调用只算一轮。按 §二.1 的公式，单次调用的输入随轮数 `T` 近似二次增长。

| 层 | 机制 | 限制的对象 | 作用 | 触顶后果 |
| :--- | :--- | :--- | :--- | :--- |
| 软预算 | prompt 告知预期轮数（§十.1） | 模型行为 | **主机制**：让模型主动收敛 | 无；可被突破 |
| 轮次硬上限 | `claude --max-turns N` | 单次调用的 Token 上界 | **防失控**：截断长尾 | 模型未输出最终评审，见 §5 |
| 超时（已有） | `lenses.<id>.timeout`（默认 300 s，`architecture` 600 s） | 墙钟时间 | 防挂死 | 杀进程组，丢失全部输出 |

### 3. `--max-turns` 的作用与局限

- **作用**：Claude Code 在非交互模式（`-p`）下执行到第 N 轮后停止，返回 `subtype: error_max_turns`。本机 `claude 2.1.358` 的 `--help` 未列出该参数，但实测可以接受（未知参数会报 `unknown option`）。触顶时的输出形态需在 Spec 20 中用 `live_runner` 测试确认。
- **为什么超时不够**：超时限制时间，不限制 Token。快模型在 300 s 内可以跑完 20–30 轮：实测 `correctness` 单次 p90 输入 608K，是中位数 181K 的 3.4 倍；成本长尾来自轮次长尾。
- **局限**：只有 `claude` 支持；`agy`（`architecture`、**Lead Reviewer**）、`codex`、`qoder` 无等价参数，只能靠软预算与超时。

### 4. 上限不能是一个固定值

「平均 `≤ 4` turns」是**目标值**；若把 4 当作所有调用的硬上限，以下情况会被误杀：

| 情况 | 实测 / 推理 | 为什么需要更多轮 |
| :--- | :--- | :--- |
| `verification` 透镜 | 实测 11 与 23 turns | 要在沙箱中反复编译、跑测试、写探针，工作本身是多步的 |
| `spec` 透镜 | 实测 1 次 50 turns | 需要对照规格文档，而规格文档不在 Context Pack 内 |
| `Complete=false` 且未展开项多 | 如 `Close()` 195 处调用 | 模型可能需要分批核查 |
| 非语法树文件 | `.sql`、`Makefile`、YAML | 只能按行读取 |
| 不并行调用工具的模型 | 模型差异 | 同样的工作需要更多轮 |

因此硬上限按“透镜类别 × Pack 状态”取值，定位是**防失控**而非预算：

| 透镜类别 | Pack 状态 | 软预算（写入 prompt） | 硬上限初值 | 初值推导 |
| :--- | :--- | ---: | ---: | :--- |
| 静态透镜（`correctness`、`standards`、`simplification`、`security`） | `Complete=true` | 1 | 4 | 软预算 + 3 轮余量（允许模型习惯性地复核几行） |
| 同上 | `Complete=false` | 3 | 8 | 2 轮工具 + 1 轮输出；余量允许不并行的模型串行核查约 5 项 |
| `spec` | 任意 | 3 | 4（规格与 diff 均内联）/ 12（否则） | 根因是规格正文未内联；Spec 20 同时内联规格文档，完整时按静态透镜收紧 |
| `verification` | 任意 | — | 不设 | 多步工作，由超时与沙箱约束 |

**初值如何校准**：阶段 1/2 上线后，按“透镜类别 × Pack 状态”统计 `num_turns` 分布，把硬上限设为 `max(软预算 + 3, p99)`，目标触顶率 `≤ 2%`。触顶率单独变高通常说明 Pack 缺了什么（如某类调用方未被识别），应优先修 Pack 而不是抬高上限。

**平均值如何达到 4**：若 60% 的调用 `Complete=true`（实际约 2 turns）、其余约 6 turns，平均为 `0.6 × 2 + 0.4 × 6 = 3.6`。`Complete=true` 的比例是阶段 2 的关键观测量。

### 5. 触顶后怎么办

直接记为失败会让该 shard 的该透镜完全没有评审结果。采用一次**无状态收尾重试**：

```text
claude 返回 error_max_turns
  → 用同一 prompt（共享前缀已在缓存中）重新调用一次：
      禁用全部工具（--tools ""），--max-turns 1，
      尾部追加“仅基于已提供的上下文立即输出评审，未能核查的内容标注为未验证”
  → 成功：结果交给 Lead Reviewer 并注明“未完成核查”，响应 warnings 追加 lens_max_turns
  → 失败：按 lens_failed 处理，并在遥测保留 max_turns_exceeded 与 zero_tool_retry_failed 两条事件
```

- 重试是全新的无状态调用，不使用 `--resume`，与 ADR-0009 “无状态调用”一致；实现上复用 Spec 15 为 `architecture` 超时建立的零工具单轮重试机制（`<cr_zero_tool_retry_override>`）。
- 成本约为一轮：前缀命中缓存，只有尾部与输出全价。
- 代价是丢失触顶前的探查结果；在触顶率 `≤ 2%` 的前提下，比“整段缺失”或“引入有状态恢复”更简单。

### 6. Runner 接口变化

- `protocol.RunRequest` 新增 `MaxTurns int`（0 表示不限）。
- `claude` adapter 映射为 `--max-turns`；其余 Runner 忽略该字段。
- 状态词汇沿用既有约定（定稿见 Spec 20）：首个调用事件记 `status: "error"`、`skip_or_error_code: "max_turns_exceeded"`；重试事件记 `"zero_tool_retry_ok"` / `"zero_tool_retry_failed"`；重试成功时响应 `warnings` 追加 `"lens_max_turns"`，失败时为 `"lens_failed"`。二者都不得伪装为普通 `ok`。

为什么软预算与硬上限要同时存在：只有软预算，实测会被 `MUST` 类指令或模型习惯突破（现状最少 6 turns）；只有硬上限，模型不知道预算，会在探查中途被截断。两者配合：模型先知道“只需查告警项”，硬上限只拦截少数失控调用。

---

## 十一、解析器选型：Tree-sitter 与 CGO

### 1. 问题的正确拆法

“用 Tree-sitter 还是守住 `CGO_ENABLED=0`”并不是二选一：Tree-sitter 是一套**语法与解析表格式**，C 运行时只是其中一种实现。真正要回答的是两个问题：

1. **需不需要 Tree-sitter 级别的多语言语法树？**
2. **如果需要，用哪种运行时承载？**

### 2. 需不需要：启发式解析的反例

只用 `go/parser`（Go）+ 括号 / 缩进启发式（其他语言）的方案，在以下情况会**算错作用域**：

| 语言 | 触发 | 启发式结果 | 后果 |
| :--- | :--- | :--- | :--- |
| Python | 装饰器、多行字符串内含 `def`、续行 | 作用域起止错位 | R0 漏掉装饰器（如 `@requires_auth`） |
| JS / TS | 模板字符串、正则、JSX 内的 `{` `}` | 括号配对失衡 | R0 截在函数中段 |
| Rust | 宏调用 `macro_rules!`、生命周期 `'a` 被当作字符 | 配对失衡 | 同上 |
| 任意 | 注释或字符串中的括号 | 配对失衡 | 同上 |

R0 截错的后果正是本设计要消除的“看不全”：锁、鉴权、错误包装落在截断点之外，且模型以为看到的是完整函数（静默假绿）。因此：**Go 以外的主力语言需要真正的语法树**，启发式只能做最后的降级，并必须标注 `form="heuristic"`。

### 3. 用哪种运行时：五个候选

| 方案 | `CGO_ENABLED=0` | 语法质量 | 解析速度 | 二进制增量 | 主要风险 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **A. 官方 Tree-sitter + CGO**（`tree-sitter/go-tree-sitter`） | ❌ | 上游原版 | 最快（基准） | 每语法约 0.5–3 MB | 破坏 ADR-0006，见 §4 |
| **B. Tree-sitter WASM + wazero**（如 `malivvan/tree-sitter`、`lewtec/wazero-tree-sitter`） | ✅ | 上游原版（C 编译为 WASM） | 约慢 1.5–3x；首次需编译 WASM 模块 | wazero 运行时 + 各语法 `.wasm` | 绑定项目社区小；冷启动编译开销 |
| **C. 纯 Go 重写运行时**（`odvcencio/gotreesitter`） | ✅ | 复用上游解析表，运行时重写 | 原生 Go，据称不慢于 CGO | 语法以压缩表内嵌 | 重写的正确性与长期维护（单一维护者） |
| **D. `go/parser` + 启发式** | ✅ | Go 精确，其余不可靠 | 最快 | 0 | §2 的反例 |
| **E. 外部工具子进程**（`universal-ctags`、`tree-sitter` CLI） | ✅ | 取决于工具 | 子进程开销 | 0 | 本机未安装（实测仅有 BSD `ctags`）；不同机器结果不同，破坏确定性与评测可复现 |

### 4. 为什么排除 CGO（方案 A）

CGO 的唯一实质收益是解析速度，而这个收益在 `cr` 的时间尺度上不重要：

```text
预编译解析量（估算，待原型实测）：
  1x：shard 内改动文件 ~30 个 + 调用方文件 ~150 个 = ~180 个文件
  5x：~900 个文件
单文件解析：原生 ~1–5 ms；WASM 慢 3x 时 ~3–15 ms
  1x 最坏：180 × 15 ms ≈ 2.7 s（单核）→ 8 核并行 ≈ 0.4 s
  5x 最坏：900 × 15 ms ≈ 13.5 s（单核）→ 8 核并行 ≈ 1.7 s
对比：单次透镜调用实测 64–193 s，整场评审数分钟
```

即使用最慢的 WASM 方案，解析也只占总墙钟 `< 1%`。而 CGO 的代价是结构性的：

| 代价 | 现状 | 引入 CGO 后 |
| :--- | :--- | :--- |
| 发布 | `.goreleaser.yaml` 以 `CGO_ENABLED=0` 一次交叉编译 6 个目标（darwin / linux / windows × amd64 / arm64） | 每个目标需要对应 C 交叉工具链（如 `zig cc`）或分平台 CI runner |
| `go install` | 任何装有 Go 的机器可直接安装 | 用户机器必须有 C 编译器 |
| Lint / 测试 | `make lint`、`nilaway`、`go test` 全部以 `CGO_ENABLED=0` 运行 | 需要改造流水线；`CGO_ENABLED=0` 下含 cgo 的包会被构建约束排除导致编译失败 |
| 治理 | ADR-0006 与 `CODING_STANDARDS.md §3.1` 明令禁止 | 必须 supersede ADR-0006 |

**结论**：方案 A 为一个占墙钟 `< 1%` 的速度收益，破坏了发布、安装、Lint 三条链路，净收益为负，排除。

### 5. 推荐：分层解析

| 语言 | 解析器 | 理由 |
| :--- | :--- | :--- |
| Go | 标准库 `go/parser` + `go/ast` | 零依赖、语义精确（含 import 解析），`internal/depgraph` 已在用 |
| TS / JS、Python、Rust、Java | 纯 Go 的 Tree-sitter 运行时（B 或 C，由原型二选一） | 上游语法质量，保持 `CGO_ENABLED=0` |
| 其余语言、或语法缺失 / 解析失败 | 括号 / 缩进启发式 | 降级兜底，渲染为 `form="heuristic"` 让模型知情 |

三者都放在 `ctxpack` 的**内部 seam** `scopeParser` 之后，不进入 `Compile` 接口；更换运行时只影响一个 adapter。

### 6. B 与 C 的选择：用原型决定，不凭印象

两者都满足 `CGO_ENABLED=0`，差异在成熟度与实现路径，现有公开信息不足以下结论。原型验收标准：

| 维度 | 标准 |
| :--- | :--- |
| 正确性 | 每种语言取 ≥ 200 个真实文件，函数 / 方法 / 类型的起止行与上游 `tree-sitter` CLI 一致率 `≥ 99%` |
| 性能 | 1x 解析量（~180 文件）8 核并行 `≤ 2 s` |
| 二进制 | 首批 4 种语言增量 `≤ 15 MB`（当前 `cr` 为 14.6 MB）；超出则改为按需加载 |
| 构建 | 6 个 goreleaser 目标在 `CGO_ENABLED=0` 下均可编译，`make lint` 全绿 |
| 维护 | 许可证兼容；近 6 个月有发布；上游语法可升级 |
| 冷启动（仅 B） | WASM 编译结果可缓存到 `~/.cr`（经 `internal/statefs`），二次启动 `≤ 100 ms` |

原型结论记录为 `ADR-0011` 的一部分。

---

## 十二、可观测性与评测

### 1. 遥测新增

`runner_invocation` 事件新增：

| 字段 | 含义 |
| :--- | :--- |
| `ctxpack_r0_bytes` / `ctxpack_r1_bytes` / `ctxpack_anchor_bytes` | 各层实际用量 |
| `ctxpack_folded` | 被折叠为指针的项数 |
| `ctxpack_unexpanded` | `<cr_unexpanded>` 中的项数 |
| `ctxpack_complete` | Pack 是否完整 |
| `ctxpack_parse_fallbacks` | 降级为启发式或 hunk 窗口的文件数 |

新状态码 `max_turns_exceeded`。字段定稿以 [`protocol-and-config-schema.md`](./protocol-and-config-schema.md) 为准。

### 2. 评测新增

`cr eval` 报告当前只有召回类指标，需新增每用例的 `input_tokens`、`num_turns`、`cost_usd`、`duration_ms`，使召回与成本出现在同一份报告里。验收以**召回零退化**为硬约束、成本下降为目标。

### 3. 主度量面

`agy` 不回报 `cached_tokens` / `num_turns`，其成本只是上界估算。因此收益验证以 `claude` light 透镜为主度量面；`agy` 只看 Gross Input 与时延。

---

## 十三、定量估算

### 1. 1x：`Spec 16–19`（合入 `0fd065c..b018081`，Neon 主审基线）的 light 部分

**Token**

| | 调用 | 平均 turns/次 | 每轮上下文 | Gross Input |
| :--- | ---: | ---: | ---: | ---: |
| 现状 | 46 | 18.5 | 23.8K | **20.3M** |
| 优化后（shard 数不变） | 46 | 4 | 30K（+6K R0/R1） | **5.5M（−73%）** |
| 优化后（shard 数 ×1.3） | 60 | 4 | 30K | **7.2M（−64%）** |

**成本**（按 DeepSeek 账单构成 26% / 43% / 31% 分项估算）

| 分项 | 占比 | 变化系数 | 依据 |
| :--- | ---: | ---: | :--- |
| 缓存读 | 26% | ×0.27 | `(4 × 30K) ÷ (18.5 × 23.8K)` |
| 非缓存输入 | 43% | ×0.35 | 工具返回从“每透镜各取一次”变为“共享前缀写一次”，见 §二.3 |
| 输出 | 31% | ×0.5 | 中间轮的工具调用与推理输出消失，最终评审正文不变 |
| **合计** | | **×0.38（−62%）** | `$4.98 → ~$1.9` |

**墙钟**：单轮时延实测约 9–14 s（`99 s ÷ 11 turns`、`193 s ÷ 14 turns`）。平均 4 turns → 单次约 40–55 s（现状 64–193 s）。整场墙钟 ≈ `ceil(调用数 ÷ 并发) × 单次时延`，预计下降约 60%（待实测）。

### 2. 5x：805 KiB / 78 文件量级

调用数随 shard 数线性放大（按 5x 计）：

```text
现状：230 × 18.5 × 23.8K ≈ 101M
优化：300 × 4 × 30K     ≈ 36M（−64%）
```

保底 + 共享池保证单 shard 不超 64 KiB，规模增长表现为“shard 变多”，不会爆窗或静默截尾。

### 3. 预编译自身开销

| 项 | 1x | 5x |
| :--- | ---: | ---: |
| 解析（最坏 WASM，8 核） | ~0.4 s | ~1.7 s |
| 字面量检索（纯 Go 扫描，仓库 ~100 MB 文本） | ~1 s | ~1 s（与 diff 规模无关） |
| 内存峰值 | 单文件语法树逐个释放，`< 200 MB` | 同左 |

均远低于单次透镜调用时延。

---

## 十四、正反例状态链

1. **正例（外围锁）**：`RenewLease` 改 65 行，锁与 `defer` 在 hunk 上方 50 行 → 现状：±3 行不可见 → `MUST Read` 整文件 → Grep 调用方 → 逐个 Read，约 8 turns × 24K ≈ **190K** → 优化后：R0 已含完整函数，R1 已含 3 处调用点 → 2 turns × 30K ≈ **60K**。
2. **正例（跨透镜去重）**：同一 shard 的 5 路透镜都需要看 `RenewLease` 的调用方 → 现状：5 次独立 Grep + Read，工具返回各自首次全价计费 → 优化后：R1 在共享前缀中写缓存 1 次、读 4 次，成本约为现状的 28%。
3. **反例（删除鉴权）**：hunk 删除 `if !authz.Allowed(...) { return ErrForbidden }` → 若 R0 取新版本纯源码，删除行消失，模型看到的是通顺的函数 → 静默假绿 → **Guard**：R0 强制 diff-annotated（§五.3）。
4. **反例（多态爆炸）**：改 `Close()`，过滤后仍 200 处调用 → 无上限时 R1 约 140 KiB 撑爆 shard → **Guard**：保底 1 处 + 按包聚合指针（≈ 0.3 KiB）+ `<cr_unexpanded>` 告警。
5. **反例（大函数抢占）**：1,480 行状态机与 `Close()` 同 shard → 纯共享池下 R0 独占、调用方全丢 → **Guard**：保底先行 + 轮转升级，`Close()` 的保底不可被挤占。
6. **反例（启发式截错）**：TS 文件模板字符串内含 `}` → 括号配对提前闭合，R0 截在函数中段 → **Guard**：主力语言用 Tree-sitter 语法树；启发式只做降级且标注 `form="heuristic"`。
7. **反例（轮次截断）**：静态透镜 `Complete=false` 时触到 8 轮上限 → 若记为 `ok`，空结果会被当作“无问题”，丢失 **Finding** → **Guard**：无状态收尾重试（禁用工具、仅 1 轮），成功则发出 `lens_max_turns` 告警，否则按 `lens_failed` 处理（§十.5）。
8. **反例（上限误杀）**：若对 `verification` 也设 4 轮上限 → 编译 + 测试 + 探针至少需要 5–10 轮，几乎每次触顶 → **Guard**：硬上限按透镜类别 × Pack 状态取值，`verification` 不设上限，只靠超时。
9. **反例（快照漂移）**：评审期间 **Author Agent** 修改工作区 → 若 `src` 读工作区，R0 与 diff 行号错位 → **Guard**：`src` 只读 `TreeSHA`。
10. **反例（拆分不终止）**：单个巨型文件的保底就超过 64 KiB → 反复 `NeedsSplit` → **Guard**：单文件 shard 降级为全部 `hunk_window`，`Complete=false`，不再拆分。

---

## 十五、对之前思路的逐项取舍

各机制的内容见“背景：外部方案概要”。

| 之前思路 | 本设计处置 | 理由 |
| :--- | :--- | :--- |
| 调用模型前预编译上下文（R0 / R1 / R2 金字塔） | **采纳（核心）** | 直接针对实测根因：确定性上下文被交给模型在运行期逐轮采集 |
| R0 必须 100% 给出完整作用域、不设上限 | **修正**：作用域内无损且保留 `-` / `+` 标记；巨型函数由分配器决定是否完整 | 只取新版本源码会丢失被删除的鉴权 / 加锁语句（§五.3）；不设上限时巨型函数会让前缀超限 |
| 所有函数体变更都提取 1-hop 调用点 | **修正**：契约类变更必须提取，普通函数体变更视预算 | 按其自身估算，7,000 行 PR 已达 75.5K tok，超过它自己设定的 60K 单前缀上限 |
| R1 中的“未修改成员签名 + 读写字段”目录 | 暂不采纳 | 收益（暗示跨方法共享锁 / 状态）未经测量；可作为分配器的一种升级项在阶段 3 后评估 |
| 60K 连通分片 + 全局清单 | **采纳为 `NeedsSplit` 拆分回路** | 其自身常规 PR 已超 60K，分片是主路径而非边缘情况；`cr` 已有 `<cr_diff_manifest>` 充当全局清单 |
| Tree-sitter + ripgrep | **修正**：Go 用 `go/parser`；其余用纯 Go 的 Tree-sitter 运行时；检索用进程内纯 Go 实现 | 保持 `CGO_ENABLED=0`（§十一）；不依赖用户机器是否安装外部工具，保证确定性 |
| 跨界字面量锚点 | 采纳（阶段 3，带通用词阈值） | 防止 `status`、`user_id` 类通用词撑爆预算 |
| 多态告警 | 采纳（并入 `<cr_unexpanded>`） | 其“超过 25 处”的固定阈值改为由预算分配器决定 |
| 收回整文件读取 | **不采纳** | `.sql`、`Makefile`、YAML 等没有符号结构，`read_symbol` 读不了；改用轮次预算与上限约束，而不是收回工具 |
| 沙箱验证后置 | 已满足 | `cr` 的 `verification` 本就是独立并发的透镜，不共用其他透镜的对话，编译耗时不会让其他透镜的缓存过期 |
| 尾部 `≤ 300 tok` / 命中率 `≥ 99%` | **拒绝作硬约束**，仅观测 | 放宽到 2,000 tok 每 PR 只多 `$0.006–$0.066`（§二.4），而 300 tok 装不下透镜规则、**Precedent** 与输出契约；且与 ADR-0007 的原版 Skill 挂载冲突 |
| 无条件开启 1 小时缓存 | 拒绝 | Anthropic 1 小时缓存的写入价为基础输入价的 2 倍（5 分钟缓存为 1.25 倍）。每次写入多付 `0.75P`；一次缓存过期的损失是重写减去读取，约 `1.15P`。仅当过期概率 `> 0.75 ÷ 1.15 ≈ 65%` 时才合算 |
| Block 0 通用工程不变量（约 550 tok） | 暂缓 | 其理由是“代码在前、指令在后时，模型读代码时不知道要查什么”。但“长文在前、问题在后”本就是 Anthropic 等厂商推荐的长上下文布局，效果未经测量；`cr` 的 light 缓存已达 75–92% |
| 次级风险信号 + 跨维汇总 | 暂缓 | 其给出的 3–8% 是“PR 中存在涌现型缺陷”的概率，而不是汇总轮能检出的比例，收益无法测量；待评测集覆盖后再评 |
| 星型分叉重置（需自建直连 API 的 Runner） | 暂缓，**带重开条件** | 它需要在对话中途分叉并丢弃历史，Agent CLI 不支持，只能自建直连模型 API 的 Runner，推翻 ADR-0005。实测输入放大来自探查而非 CLI 本身（`lead_reviewer` 仅 4.0x）。重开条件：阶段 2 后 light 仍 `> 6 turns/次`，或 `agy` 不回报缓存与轮次阻碍 heavy 成本优化 |

---

## 十六、分阶段路线

| 阶段 | 内容 | 退出标准 |
| :--- | :--- | :--- |
| **0. 度量** | `cr eval` 增加 tokens / turns / cost / 时延；实验 E1：同一 diff 对比“现状”与“删除 MUST 规则 + 静态透镜 `--max-turns {4,8}`”；用 `live_runner` 测试确认 `claude` 触顶时的输出形态 | 得到召回–轮次曲线：纯截断损失多少召回，即预编译需要补回的部分 |
| **1. Go R0** | `ctxpack` 骨架、`go/parser` adapter、保底 + 共享池分配器、删除骨架迁移、`NeedsSplit` 回路 | Go 用例召回不低于基线；turns/次 `≤ 6` |
| **2. Go R1** | import 过滤调用点、包聚合指针、`<cr_unexpanded>`、分类硬上限与收尾重试 | 平均 turns/次 `≤ 4`；硬上限触顶率 `≤ 2%`；1x Gross Input 下降 `≥ 60%` |
| **2.5 解析器原型** | B / C 方案按 §十一.6 验收 | 选定运行时并记入 ADR-0011 |
| **3. 多语言** | TS / JS、Python、Rust、Java adapter；启发式降级；跨界字面量锚点 | 非 Go 用例召回不低于基线 |

每阶段编码完成后按 `AGENTS.md` 顺序执行 `make lint` → `make test`。

---

## 十七、考虑过的接口形态

- **在 `shard_inline.go` 上增量扩展**：作用域、调用点、预算逻辑散落在 `reviewer` 的 prompt 拼接中，locality 差，测试只能断言整段 prompt 字符串。
- **按层暴露 `R0Builder` / `R1Builder` 给 `reviewer` 编排**：接口与实现一样宽（浅模块），预算分配逻辑泄漏到调用方，固定分额问题无法局部修复。
- **采纳：单函数 `ctxpack.Compile`**：分配、排序、降级全部在接口之后，`reviewer` 只消费 `Pack`；测试以 `fstest.MapFS` 在接口层断言确定性、预算、单调性与告警。

**两个 seam**：

| Seam | 类型 | Adapter |
| :--- | :--- | :--- |
| `src fs.FS`（外部） | Local-substitutable | 生产：基于 `git cat-file --batch` 读 `TreeSHA`（复用 `internal/snapshot`）；测试：`fstest.MapFS` |
| `scopeParser`（内部） | In-process | `go/parser`、Tree-sitter 运行时、启发式 |

**删除测试**：若删除 `ctxpack`，作用域扩展、调用点检索、预算分配与指针聚合会散落回 `reviewer` 的 prompt 拼接与每个 **Review Lens** 的运行期工具调用中——它承担的是真实复杂度，不是 pass-through。

---

## 十八、后续文档

- [ADR-0011](./adr/0011-deterministic-shard-context-pack-over-runtime-exploration.md)：确定性预编译 shard 上下文取代运行期模型自主探查；解析器分层，排除 CGO。
- [Spec 20](./specs/20-shard-context-pack-and-turn-caps/spec.md)：本设计阶段 0–2（Go R0 / R1、分配器、分类轮次上限与收尾重试、遥测与评测字段），以及 `spec` 透镜规格文档内联（其缺的是规格正文而非函数作用域，不经过 `Compile`）。非 Go 文件在该规格中只提供 hunk 窗口，不实现启发式。
- 待立规格：阶段 2.5 / 3（纯 Go Tree-sitter 运行时原型与多语言 adapter、启发式降级、跨界字面量锚点）。
- 后续架构演进（[ADR-0012](./adr/0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md) / [architecture-and-lead-reviewer-optimization.md](./architecture-and-lead-reviewer-optimization.md)）：分片静态透镜移除 `spec_paths` / `spec_boundary_paths`（`simplification` 采用 `0` 字节指令划界 + Lead 过滤）并置顶 `<= 4–6 KiB` 轻量全局头打通跨片缓存；`architecture` 升级为重型共享骨架头 + 规格-代码同片内聚全文分片 + 最多 `1` 轮并行 `Read`；**Lead Reviewer** 收口为 Go 按包聚类分批、`0` 轮工具仲裁、`advisory` 移出多轮账本与按决策分级路由。
- `GLOSSARY.md`：不引入新领域概念（`ctxpack`、R0、R1 属实现细节），暂不修改。

## 自证伪回执

- **[P1]** “Tree-sitter 还是 `CGO_ENABLED=0`”是伪二选一 → 拆为“是否需要语法树”（需要，启发式有截错反例）与“用何种运行时”（纯 Go 路径，CGO 以 `< 1%` 墙钟收益破坏发布 / 安装 / Lint 三链路，排除）；接口收敛为单函数，按层暴露 builder 的浅接口方案已淘汰。
- **[P2]** R0 必须保留 `-` 行（防删除鉴权假绿）；`src` 只读 `TreeSHA`（防快照漂移）；轮次触顶走收尾重试且状态显式标注（防空结果被当作“无问题”）；启发式结果显式标注（防截错假绿）。
- **[P3]** 新增 `Cap` 已二阶重检：固定分额浪费 → 保底 + 共享池；共享池抢占 → 轮转升级；指针膨胀 → 按包聚合；拆分循环 → 单文件降级保证终止；统一轮次上限 4 会误杀 `verification` / `spec` → 按透镜类别 × Pack 状态分类取值并按 p99 校准；解析开销 1x / 5x 最坏均 `< 2 s`。
- **[P4]** `agy` 无缓存 / 轮次遥测 → 以 `claude` light 透镜为主度量面；`ctxpack_*` 与 `ctxpack_parse_fallbacks` 遥测可定位“某调用点为何未展开”“哪些文件降级解析”。
- **已免疫权衡**：shard 数可能增至 1.3x 以换取平均 `≤ 4` turns（1x / 5x 总量仍下降 `≥ 64%`）；二进制可能增至 ~30 MB 以换取多语言语法树精度（增量超 15 MB 时改为按需加载）；收尾重试丢弃触顶前的探查结果，以换取不引入有状态恢复。
