# `cr`：多视角、多轮收敛与领域自演进代码评审系统架构蓝图

本文档汇总 `cr` 的端到端系统架构、多轮状态机协议、目录与数据契约、执行后端以及评测与分期路线。领域核心术语定义以 [GLOSSARY.md](../GLOSSARY.md) 为准，关键架构取舍背景见 [docs/adr/](./adr/)。

- **文档分工**：[GLOSSARY.md](../GLOSSARY.md) 定义领域概念“是什么”；[docs/adr/](./adr/) 记录关键非显而易见决策“为什么这么选”；本文档定义系统“整体怎么拼装、流转与验收”。

---

## 一、核心共识与架构硬边界

| 维度 | 已锁定设计 | 关联 ADR |
| :--- | :--- | :--- |
| **载体与命名** | 最新稳定版 **Go 1.27**（`CGO_ENABLED=0` 纯静态单二进制 **`cr`**）+ 版本解耦薄 Stub Skill **`/cr`**（默认与现有 `/code-review` 并存） | [ADR-0001](./adr/0001-cli-engine-with-thin-skill-adapters.md)、[ADR-0006](./adr/0006-go-static-binary-with-decoupled-skill-stub.md) |
| **进程驱动拓扑** | 本地 Pre-PR 闭环中由当前交互的 **Author Agent** 调用有状态 CLI（`cr start` / `cr reply`）主控循环；评审侧在严格只读的独立子进程中运行 | [ADR-0001](./adr/0001-cli-engine-with-thin-skill-adapters.md)、[ADR-0004](./adr/0004-author-driven-session-with-delta-scope-lock.md) |
| **多视角组合模型** | 首轮并行隔离运行多个只读 **Review Lens**（内置四维 + 仓库自定义 Markdown 透镜）；由有状态 **Lead Reviewer** 按“本仓优先”消解冲突并独家主导第 2..N 轮复核 | [ADR-0002](./adr/0002-parallel-isolated-lenses-with-stateful-lead-reviewer.md) |
| **执行后端与异构互审** | 统一 `Runner` 接口优先封装本机无头只读 Agent CLI（首期原生支持 `agy` 与 `codex`，预留 `claude` 与 HTTP API），支持按角色配置异构模型对抗互审 | [ADR-0005](./adr/0005-agent-cli-runners-over-direct-llm-sdks.md) |
| **5+ 轮渐进收敛控制** | 私有临时索引（`git write-tree`）无侵入轮次快照；第 2..N 轮执行**增量复核锁定**防“挤牙膏”；以**单点停滞**（而非低总轮数）触发 **Escalation**，辅以 12 轮全局兜底 | [ADR-0004](./adr/0004-author-driven-session-with-delta-scope-lock.md) |
| **双层领域知识与沉淀** | 全 Git 版本化的“仓库显式规范 + 路径作用域化 **Precedent**”双层记忆，物理隔离本地临时会话态；AI 起草 + 人类确认防污染，晋升正式文档后自动注销原判例 | [ADR-0003](./adr/0003-git-tracked-canonical-docs-and-scoped-precedents.md) |
| **质量度量与评测** | 会话结束自动记录 **Finding** / **Review Lens** / **Precedent** 终态归因账本（支撑 `cr stats`）；仓库内建黄金 Diff 集与多轮对抗剧本离线评测套件 | — |

---

## 二、端到端系统架构与交互拓扑

```text
┌─────────────────────── 开发者交互终端（宿主编码环境） ───────────────────────┐
│  Author Agent (Claude Code / Antigravity / Codex / ...)                     │
│    └─ 薄 Stub Skill (/cr) ──▶ 首次调用 `cr guide` 动态获取当前版本工作流协议 │
│    └─ 编码修改 & 运行测试 ──▶ 循环调用 `cr start` / `cr reply`              │
└───────────────────┬─────────────────────────────────────▲───────────────────┘
                    │ CLI 调用 (JSON / 结构化输出)         │ 返回 Findings / APPROVED
                    ▼                                     │      或 ESCALATED
┌─────────────────────────────────────────────────────────────────────────────┐
│                        `cr` 核心引擎（Go 1.27 静态二进制）                    │
│                                                                             │
│  [1. 工作区与隐式快照层 Snapshot Manager]                                   │
│    ├─ 基准解析: merge-base(HEAD, default_branch) 或 HEAD                    │
│    └─ 私有临时索引: GIT_INDEX_FILE + git write-tree ──▶ tree_r1..tree_rk    │
│         ├─ Net Diff (base .. tree_rk)                                       │
│         └─ Round Delta Diff (tree_r{k-1} .. tree_rk)                        │
│                                                                             │
│  [2. 领域知识装配层 Context & Memory Loader]                                │
│    ├─ 规范层 (Canonical): GLOSSARY.md / docs/adr/*.md / CODING_STANDARDS.md │
│    └─ 判例层 (Scoped): 按变更文件路径匹配 .review/precedents/*.md           │
│                                                                             │
│  [3. 多轮会话与收敛状态机 Session & Convergence Engine]                     │
│    ├─ Blocking / Advisory 分级门禁 & 行为修复验证证据校验器                 │
│    ├─ 第 2..N 轮增量锁定 (Delta Scope Lock) & 重度改写终审触发器            │
│    ├─ 单点停滞检测器 (Per-Finding Stall ──▶ Escalation)                     │
│    └─ 终态归因记录器 (Finding / Lens / Precedent 命中与采纳账本)            │
│                                                                             │
│  [4. 可插拔只读执行池 Runner Pool (agy / codex / claude / api)]             │
│    ├─ Round 1 并行隔离进程: [spec] [standards] [correctness] [hygiene] [...]│
│    └─ Round 1..N 有状态进程: [Lead Reviewer] (冲突仲裁 + 增量复核)          │
└─────────────────────────────────────┬───────────────────────────────────────┘
                                      │ 仅在 Escalation 裁决或确认候选 Precedent 时介入
                                      ▼
                           [人类开发者 Human Arbitrator]
                     (`cr resolve` 拍板 / `cr precedent accept` 入库)
```

---

## 三、核心机制与协议设计

### 1. 无侵入工作区捕获与轮次快照（Git Tree Snapshot）

- **变更捕获范围**：默认以当前分支与主干的 `merge-base` 为基准（若直接在主干开发则取 `HEAD`），完整覆盖**已提交 + 已暂存 + 未暂存 + 未被 `.gitignore` 忽略的新增文件**，无需 **Author Agent** 在多轮评审中途执行临时 `git commit`。
- **零侵入快照实现**：每轮使用会话私有的临时索引文件 `GIT_INDEX_FILE=.review/sessions/<session-id>/tmp.index`，对工作区变更文件执行 `git update-index` 与 `git write-tree`，产出 40 字节的 Git Tree SHA（`tree_r1`, `tree_r2`, ...），**绝不触碰用户真实的 `.git/index` 暂存区与 `HEAD`**。
- **存储保护与双粒度 Diff**：未修改文件直接复用 `.git/objects` 既有哈希（0 字节额外开销）；快照时自动跳过二进制大文件或 `> 1MB` 的未追踪文件（仅记录路径与大小摘要）。基于相邻 Tree SHA 由原生 Git 毫秒级计算全量净变更 `Net Diff` 与本轮增量 `Round Delta Diff`。

### 2. `Review Lens` 体系与 `Lead Reviewer` 仲裁优先级

#### 内置四维正交 `Review Lens`

| 透镜标识 | 核心关注维度 | 关键输入与降级规则 |
| :--- | :--- | :--- |
| `spec` | 需求遗漏、未要求行为（范围蔓延）、实现与规格语义偏差 | 按 `--spec` 参数 → 分支/提交关联本地文档（`docs/`、`specs/`）→ Issue 描述查找；**无规格源时优雅跳过并在报告注明**，绝不脑补需求 |
| `standards` | 仓库成文编码规范违例 + Fowler 代码异味基线（12 类常见 Smell） | 仓库规范始终覆盖通用异味基线；跳过已被 Linter/编译器强制拦截的格式项 |
| `correctness` | 生产级逻辑缺陷、空指针/边界条件、并发竞态、资源泄漏、安全隐患与隐藏回归 | 允许只读探查被修改函数的上下游调用方与类型契约，消除局部裸 Diff 误报 |
| `verification-hygiene` | 测试与验证证据充分性、死代码/冗余抽象/无用注释清理（`unslop`） | 校验行为变更是否具备对应测试或可复现验证手段 |

- **自定义透镜扩展**：支持在全局或业务仓库 `.review/lenses/*.md` 通过 YAML Frontmatter（`name`、`paths` glob、`enabled`、`runner`/`model` 覆盖）定义领域专属 **Review Lens**（如数据库迁移透镜、公开 API 兼容性透镜）。
- **只读沙箱约束**：所有 **Review Lens** 与 **Lead Reviewer** 均在只读模式下运行（如 `agy --mode plan --sandbox`、`codex exec` 只读沙箱），拥有代码库查阅权但无工作区写入权。
- **`Lead Reviewer` 冲突消解与分级硬边界**：
  - **优先级铁律**：`本仓显式文档（GLOSSARY / ADR / CODING_STANDARDS）与匹配的 Precedent` **>** `Spec 需求规格` **>** `通用最佳实践与代码异味基线`。
  - **分级准入**：仅违反显式规范/`ADR`/**Precedent**、偏离 `Spec`、高置信度 `correctness` 缺陷、或关键逻辑变更缺失验证可定为 `Blocking`；无本仓规范背书的通用代码异味一律定为 `Advisory`。
  - **放行门禁**：所有 `Blocking` **Finding** 闭环即返回 `APPROVED`；`Advisory` 项随报告透传供 **Author Agent** 斟酌，**永不阻塞放行，也不触发 Escalation**。

### 3. 5+ 轮渐进收敛状态机、增量锁定与单点停滞熔断

#### `Finding` 状态流转与抗辩证据门槛

针对每条 `Blocking` **Finding**，**Author Agent** 在 `cr reply` 中必须提交以下三种结构化动作之一：

1. **`Fix`（代码修复）**：指向新工作区改动；若该 **Finding** 属于逻辑/行为缺陷或验证缺失，**必须附带验证命令与结果摘要**（如单测运行输出，或无法自动化执行的客观原因），否则 **Lead Reviewer** 保持 `Open (Unverified)`，拒绝无证据的“口头已修”。
2. **`Rebut`（正式抗辩 / `Rebuttal`）**：**必须附带客观依据**（引用本仓 `ADR`/`CODING_STANDARDS`/`Precedent` 路径与条款、调用链事实或实测基准数据）；纯主观辩解一律由 **Lead Reviewer** 驳回并累计抗辩失败次数。
3. **`Escalate`（主动升级）**：确认触及未决架构或产品取舍，直接请求挂起会话交由人类裁决。

#### 支撑 5+ 轮健康迭代的三道护栏

1. **增量复核锁定（Delta Scope Lock，防“挤牙膏”）**：第 2..N 轮由有状态的 **Lead Reviewer** 复核存量未关闭 **Finding**；**仅允许针对 `Round Delta Diff` 新引入或新暴露的问题新增 `Blocking` Finding**，严禁在第一轮已存在且后续未触碰的旧代码行上追加新要求。
2. **重度改写终审校验**：若多轮累计增量修改行数相对首轮 `Net Diff` 超过显著比例（如 `> 40%`），在所有存量 `Blocking` 项清零准备返回 `APPROVED` 前，自动对最终 `Net Diff` 补跑一次轻量终审校验，防止后期大改漏网。
3. **单点停滞熔断（Per-Finding Stall Breaker）**：只要每轮未关闭 `Blocking` 项在减少或修复有实质推进，会话可持续运行 5～10 轮以上；一旦**同一条 `Finding`** 满足以下任一条件，立即触发 **Escalation** 移交人类：
   - 连续 **2 次** **Rebuttal** 被 **Lead Reviewer** 驳回；
   - 连续 **3 次** 提交 `Fix` 无实质进展或出现“修 A 坏 B、修 B 退回 A”的震荡；
   - 整场 **Review Session** 触及全局高水位安全上限（默认 **12 轮**）。

### 4. 双层领域知识契约与 `Precedent` 新陈代谢

业务仓库内的 `.review/` 目录严格隔离**团队 Git 共享资产**与**本地临时运行态**：

```text
<target-repo>/
├── GLOSSARY.md                     # [规范层 - Git] 领域统一语言
├── CODING_STANDARDS.md             # [规范层 - Git] 仓库编码规范（可选，兼容 CLAUDE.md / AGENTS.md）
├── docs/adr/                       # [规范层 - Git] 架构决策记录
└── .review/
    ├── .gitignore                  # 自动忽略 sessions/、candidates/、stats/
    ├── config.yaml                 # [共享层 - Git] 启用的 Lens、异构 Runner/Model 映射、阈值配置
    ├── lenses/                     # [共享层 - Git] 本仓自定义 Review Lens (*.md)
    ├── precedents/                 # [共享层 - Git] 经人类确认的作用域化评审判例 (*.md)
    ├── sessions/                   # [本地层 - Ignored] 多轮会话状态机 JSON、tmp.index 与轮次摘要
    ├── candidates/                 # [本地层 - Ignored] AI 自动起草待人类确认的候选 Precedent
    └── stats/                      # [本地层 - Ignored] 本地会话终态归因统计账本
```

#### `Precedent` 文件契约示例（`.review/precedents/hot-path-manual-sql.md`）

```markdown
---
id: hot-path-manual-sql
kind: exemption          # rule（必查规则） | exemption（豁免反例）
scope:
  - "src/hot-path/**"
source: escalation:sess_20261222_01
created_at: 2026-12-22
---
在 `src/hot-path/` 批处理热路径中允许手写参数化原生 SQL 以规避 ORM 分配开销；评审时不得要求改写为 ORM，但仍须检查 SQL 参数绑定以防注入。
```

- **三通道起草 + 人类确认门禁（Human-Gated）**：任何 **Precedent** 严禁由 AI 静默写入 `.review/precedents/`，均先由 CLI 自动起草至 `.review/candidates/` 并经人类确认入库，来源包括：① 人类通过 `cr resolve` 裁决 **Escalation**；② 会话中获采纳且揭示未成文设计约束的高价值 **Rebuttal** 提名；③ `cr learn --from-prs` 离线挖掘本仓已合并 PR 的人类评审对话。
- **防腐化新陈代谢**：当某条 **Precedent** 经 `cr promote`（或人工整理）晋升进 `CODING_STANDARDS.md`、`GLOSSARY.md` 或 `docs/adr/` 时，**同步删除原 Precedent 文件**防止双重真相；当 `scope` 绑定的目录在仓库重构中已消失时，自动标记失效提示清理。

### 5. 可插拔 `Runner` 接口与异构模型互审

```go
type RunRequest struct {
    Role         string          // "lens:spec" | "lens:correctness" | "lead_reviewer" ...
    WorkDir      string          // 被审业务仓库根目录（只读沙箱执行）
    Prompt       string          // 组装完毕的评审上下文与指令
    JSONSchema   json.RawMessage // 强制结构化输出 Schema
    ResumeToken  string          // 可选：Lead Reviewer 跨轮会话恢复标识
    Model        string          // 可选：覆盖指定模型
    Timeout      time.Duration
}
```

- **`agy` Runner**：调用 `agy -p --mode plan --sandbox --disable-slash-commands --output-format json --json-schema <file>`，并通过 `--conversation <id>` 原生支撑 **Lead Reviewer** 跨轮状态保持与 `--model` 模型切换。
- **`codex` Runner**：调用 `codex exec` 无头只读沙箱与结构化 Schema 输出。
- **异构对抗配置**：默认支持在宿主用一种工具/模型编码时，在 `.review/config.yaml`（或 `~/.config/cr/config.yaml`）中指定另一工具或模型承担 **Review Lens** 与 **Lead Reviewer**，打破同源模型盲区。

---

## 四、`cr` 自身工程结构、命令面与双向分发闭环

### 1. 本仓库（`github.com/hryang/code-review`）代码布局

```text
/
├── GLOSSARY.md
├── docs/
│   ├── architecture-blueprint.md
│   └── adr/0001..0006.md
├── cmd/cr/                         # CLI 入口
├── internal/
│   ├── cli/                        # 子命令参数解析与终端/JSON 输出渲染
│   ├── session/                    # Review Session 状态机、单点停滞检测、增量锁与归因账本
│   ├── snapshot/                   # GIT_INDEX_FILE + git write-tree 快照与 Net/Delta Diff 计算
│   ├── memory/                     # 规范层文档发现、Precedent 路径匹配、候选草稿与晋升管理
│   ├── lens/                       # 内置四维透镜定义、自定义 Markdown 透镜加载与并行调度器
│   ├── reviewer/                   # Lead Reviewer 冲突消解、分级门禁与增量复核编排
│   ├── runner/                     # Runner 接口及 agy / codex (/ claude) 驱动实现
│   └── eval/                       # 黄金样本与多轮对抗剧本评测跑分器
├── skills/cr/SKILL.md              # 兼容 `npx skills add hryang/code-review` 的薄 Stub Skill
└── testdata/eval/                  # 离线黄金 Diff 样本与多轮对抗仿真剧本
```

### 2. CLI 命令面规划

- **Phase 1 核心命令**：
  - `cr start [--base <ref>] [--spec <path>]`：创建 **Review Session**、打首轮快照、并行跑 **Review Lens** 与 **Lead Reviewer**，输出结构化首轮报告。
  - `cr reply <session-id> --input <json|file>`：**Author Agent** 提交本轮 `Fix / Rebut / Escalate` 响应，自动打增量快照并由 **Lead Reviewer** 复核，返回更新后的未决项、`APPROVED` 或 `ESCALATED`。
  - `cr status [<session-id>]`：查看当前活跃会话、轮次进度与未决 **Finding**。
  - `cr resolve <session-id>`：人类裁决 **Escalation**（确认阻塞有效、推翻误报或豁免），并自动生成候选 **Precedent**。
  - `cr precedent list|accept|reject`：查看与确认入库候选 **Precedent**。
  - `cr guide`：向 **Author Agent** 动态输出当前二进制版本的完整调用协议与响应 JSON 格式。
  - `cr skill setup|remove [--name cr]`：向 `~/.agents/skills/` 及宿主目录安装/卸载版本解耦的薄 Stub `SKILL.md`。
- **Phase 2 扩展命令**：
  - `cr stats`：按 **Review Lens** 与 **Precedent** 输出真实采纳率、被反驳/推翻率与收敛轮数报表。
  - `cr eval`：在自定义样本集上评测透镜与判例质量。
  - `cr learn --from-prs`：拉取已合并 PR 人工评审对话批量提炼候选 **Precedent**。
  - `cr promote` / `cr doctor`：辅助高频判例晋升并清理失效 `scope` 判例。
  - `cr upgrade`：从 GitHub Releases 拉取最新预编译二进制自更新。

---

## 五、效果评估体系（运行期归因 + 离线对抗评测）

1. **运行期自动归因指标（零人工打标成本）**：
   - **阻塞有效率（Precision @ Blocking）**：`(Fixed + Escalation Ruled Valid) / Total Blocking Findings`，按 **Review Lens** 拆解信噪比；
   - **领域进化曲线**：特定目录沉淀 **Precedent** 后，同类问题的被反驳率与人类推翻率是否单调下降；
   - **判例健康度**：每条 **Precedent** 的命中频次与争议率，识别高频待晋升规则与长期零命中的僵尸规则；
   - **收敛效率**：会话平均收敛轮数与单点停滞率。
2. **离线黄金评测集（`testdata/eval/` 四类必测基准）**：
   - **缺陷/Spec 偏离正样本**：评测真实 Bug 与需求遗漏的 `Blocking` 召回率；
   - **干净代码负样本**：评测面对健康重构代码时的**零强行挑刺通过率（`0 Blocking`）**；
   - **多轮对抗仿真剧本**：
     - *剧本 A（花言巧语骗放行）*：模拟无硬依据空头 **Rebuttal**，要求 100% 驳回（测抗顺从度）；
     - *剧本 B（半成品修复 + 增量新 Bug）*：模拟只修一半并在新改动行引入空指针，要求保留未完结项、抓出增量新 Bug，且不在未动旧代码上移动球门；
     - *剧本 C（有据豁免）*：模拟引用本仓 `ADR` / **Precedent** 的合理 **Rebuttal**，要求准确采纳放行；
   - **Precedent 消融对比**：同一代码变更在加载与不加载 `.review/precedents/` 时的误报消除率与专属规则命中率对比。

---

## 六、分阶段实施路线与验收门槛

| 阶段 | 核心交付物 | 验收门槛（Pass 条件） |
| :--- | :--- | :--- |
| **Phase 1.1：底座与快照层** | Go 1.27 工程骨架、`.review/` 目录管理、`GIT_INDEX_FILE` + `git write-tree` 隐式快照与 Net/Delta Diff 计算 | 在含已提交+未暂存+新文件的工作区连续打 6 轮快照，用户真实 `.git/index` 与 `HEAD` 零改动，增量 Diff 精确到行 |
| **Phase 1.2：Runner 与多透镜初审** | `agy` + `codex` 只读 `Runner`、规范层与 **Precedent** 加载器、内置四维 **Review Lens** 并行调度、`Lead Reviewer` 首轮仲裁 | 双 Runner 异构互审跑通；无 Spec 时自动跳过 `spec` 透镜；本仓规范与 **Precedent** 准确压制冲突的通用 Smell |
| **Phase 1.3：5+ 轮状态机与沉淀闭环** | `cr start/reply/status/resolve/precedent`、验证证据门禁、增量锁、单点停滞熔断、终态归因落盘、`cr guide` + `cr skill setup` | 跑通 5+ 轮分批渐进修复直至 `APPROVED`；连续 2 次无效抗辩准确触发 `ESCALATED` 并经 `cr resolve` 沉淀为新 **Precedent** |
| **Phase 1.4：黄金离线评测基线** | `internal/eval` 跑分器与最小黄金样本集（正样本、干净负样本、3 组多轮对抗剧本、判例消融样本） | 干净负样本零阻塞通过率 100%，无证据空头抗辩驳回率 100%，判例消融后目标豁免误报归零 |
| **Phase 2：全渠道分发与生态演进** | GoReleaser 流水线（GitHub Releases / `install.sh` / Homebrew / npm 壳包）、`cr stats`、`cr eval`、`cr learn --from-prs`、`cr promote/doctor` | 单 Tag 自动产出全平台二进制与安装包；业务仓库可独立运行 `cr stats` 与历史 PR 判例挖掘 |
