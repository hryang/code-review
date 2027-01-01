# `cr`：多视角、多轮收敛与领域自演进代码评审系统架构蓝图

本文档汇总 `cr` 的端到端系统架构、多轮状态机协议、目录与数据契约、执行后端以及评测与分期路线。领域核心术语定义以 [GLOSSARY.md](../GLOSSARY.md) 为准，关键架构取舍背景见 [docs/adr/](./adr/)。

- **文档分工**：[GLOSSARY.md](../GLOSSARY.md) 定义领域概念“是什么”；[docs/adr/](./adr/) 记录关键非显而易见决策“为什么这么选”；本文档定义系统“整体怎么拼装、流转与验收”；跨模块共享的 CLI JSON 载荷、状态枚举与配置文件键树以 [protocol-and-config-schema.md](./protocol-and-config-schema.md) 为准，全局测试方案见 [test-plan.md](./test-plan.md)。

---

## 一、核心共识与架构硬边界

| 维度 | 已锁定设计 | 关联 ADR |
| :--- | :--- | :--- |
| **载体与命名** | 最新稳定版 **Go 1.27**（`CGO_ENABLED=0` 纯静态单二进制 **`cr`**）+ 版本解耦薄 Stub Skill **`/cr`**（默认与现有 `/code-review` 并存） | [ADR-0001](./adr/0001-cli-engine-with-thin-skill-adapters.md)、[ADR-0006](./adr/0006-go-static-binary-with-decoupled-skill-stub.md) |
| **进程驱动拓扑** | 本地 Pre-PR 闭环中由当前交互的 **Author Agent** 调用有状态 CLI（`cr start` / `cr reply`）主控循环；评审侧在严格只读的独立子进程中运行 | [ADR-0001](./adr/0001-cli-engine-with-thin-skill-adapters.md)、[ADR-0004](./adr/0004-author-driven-session-with-delta-scope-lock.md) |
| **多视角组合模型** | 首轮按内部 `64 KiB` **Review Shard** 并发隔离运行只读 **Review Lens**（严格保持 `1 Review Lens = 1 Skill`，默认使用内置 `vendored` 快照；纯文档分片跳过纯代码透镜；全局单实例运行 `spec`、单沙箱 `verification` 与按三层前缀对齐同片分片（`160/96/48 KiB` 单次内联、`120/72/36 KiB` 窗口下钳分片）并发执行的 Carbon `architecture`）；透镜原生产出 Markdown 报告，由**账本驱动的无状态 Lead Reviewer**（显式锁定 `lead_reviewer.{runner,model}` 优先；未锁定时跨 Runner 按决策路由 `models.heavy` / `models.light`，Round 1 纯 `light` 簇降档由内部校准常量控制且初值仍用 `models.heavy`）归一化仲裁并主导第 2..N 轮复核 | [ADR-0009](./adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md)、[ADR-0007](./adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md) |
| **执行后端与异构互审** | 统一 `Runner` 接口优先封装本机无头只读 Agent CLI（首期原生支持 `agy` 与 `codex`，预留 `claude` 与 HTTP API），支持按角色配置异构模型对抗互审 | [ADR-0005](./adr/0005-agent-cli-runners-over-direct-llm-sdks.md) |
| **5+ 轮渐进收敛控制** | 私有临时索引（`git write-tree`）无侵入轮次快照；第 2..N 轮执行**增量复核锁定**防“挤牙膏”；以**单点停滞**（而非低总轮数）触发 **Escalation**，辅以 12 轮全局兜底 | [ADR-0004](./adr/0004-author-driven-session-with-delta-scope-lock.md) |
| **双层领域知识与沉淀** | 正式 Git 追踪文档与确定性检查为唯一真相源；对被审仓库 **100% 物理零写入**，全部运行态与本地判例缓冲池收口至 `~/.cr/`（`CR_HOME`，经 Go 1.27 `*os.Root` + `go/ast` 硬锁）；`unpromoted_precedents` 告警推动固化进正式文档/Linter 后经 `cr learn rm` 清理 | [ADR-0003](./adr/0003-git-tracked-canonical-docs-and-scoped-precedents.md)、[ADR-0008](./adr/0008-strict-repo-read-only-and-user-home-state-dir.md) |
| **质量度量与评测** | 纯本地零外发双流遥测（`events.jsonl` 运行期事件流 + `outcomes.jsonl` 终态归因账本，支撑 Phase 1 `cr stats`）；全局测试蓝图见 [test-plan.md](./test-plan.md) 并内建黄金 Diff 与多轮对抗离线评测套件 | — |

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
│    └─ 判例缓冲 (Scoped): 匹配 ~/.cr/repos/<key>/precedents/*.md (非空发告警)│
│                                                                             │
│  [3. 多轮会话与收敛状态机 Session & Convergence Engine]                     │
│    ├─ Blocking / Advisory 分级门禁 & 行为修复验证证据校验器                 │
│    ├─ 第 2..N 轮增量锁定 (Delta Scope Lock) & 重度改写终审触发器            │
│    ├─ 单点停滞检测器 (Per-Finding Stall ──▶ Escalation)                     │
│    └─ 终态归因记录器 (Finding / Lens / Precedent 命中与采纳账本)            │
│                                                                             │
│  [4. 可插拔只读执行池 Runner Pool (agy / codex / qoder / api)]             │
│    ├─ Round 1 并发分片透镜 + 全局 spec/arch/verify (Wave Sweep, 并发度 10)  │
│    └─ Round 1..N 账本驱动无状态 [Lead Reviewer] (零 --resume 历史重放)      │
└─────────────────────────────────────┬───────────────────────────────────────┘
                                      │ 仅在 Escalation 裁决或确认候选 Precedent 时介入
                                      ▼
                           [人类开发者 Human Arbitrator]
                     (`cr resolve` 拍板 / `cr learn accept` 入库)
```

---

## 三、核心机制与协议设计

### 1. 无侵入工作区捕获与轮次快照（Git Tree Snapshot）

- **变更捕获范围**：默认以当前分支与主干的 `merge-base` 为基准（若直接在主干开发则取 `HEAD`），完整覆盖**已提交 + 已暂存 + 未暂存 + 未被 `.gitignore` 忽略的新增文件**，无需 **Author Agent** 在多轮评审中途执行临时 `git commit`。
- **零侵入快照实现**：每轮使用位于仓外 `~/.cr/repos/<key>/worktrees/<wt-hash8>/sessions/<session-id>/tmp.index` 的私有临时索引文件（`GIT_INDEX_FILE`），对工作区变更文件执行 `git update-index` 与 `git write-tree`，产出 40 字节的 Git Tree SHA（`tree_r1`, `tree_r2`, ...），**绝不向被审仓库或 `.git/` 写入任何一字节**。
- **存储保护与双粒度 Diff**：未修改文件直接复用 `.git/objects` 既有哈希（0 字节额外开销）；快照时自动跳过二进制大文件或 `> 1MB` 的未追踪文件（仅记录路径与大小摘要）。基于相邻 Tree SHA 由原生 Git 毫秒级计算全量净变更 `Net Diff` 与本轮增量 `Round Delta Diff`。

### 2. `Review Lens` 体系（原版 SOTA Skill 直挂）与 `Lead Reviewer` 仲裁优先级

#### 默认内置 `vendored` 与正交 `skill` / `command` 挂载模型

- **零联网解析与 `2 × 2` 正交矩阵（无冗余 `source` 字段）**：
  - `skill`（指令/知识源）与 `command`（执行器进程）完全正交，四种组合均有唯一确定语义：
    1. **未配 `command`、未配 `skill`（默认）**：若 `<CR_HOME>/lenses/<id>.md` 存在则加载该 `cr` 专属定制透镜；否则**默认使用内置静态去壳 `vendored` 快照**（不自动抢占宿主 `~/.agents/skills/` 交互式同名技能，开箱零误撞、零警告）；
    2. **未配 `command`、显式配 `skill`**（技能名或路径）：由 `runner`（`agy`/`codex`）挂载外部 `<repo>/.agents/skills/<name>/SKILL.md` → `~/.agents/skills/<name>/SKILL.md` 或直接文件路径，找不到立即报错退出 `1`；
    3. **显式配 `command`、未配 `skill`**：独立原生只读审查命令（如 `["codex", "review"]`），`stdin` 仅传 `<cr_context>`，捕获 `stdout` 汇入主审；
    4. **显式配 `command`、显式配 `skill`**：用自定义 Agent CLI 命令运行指定外部 `SKILL.md`（`<cr_context>` 附加 `skill_dir` 与 `companion_dirs`，`<cr_lens_instructions>` 经 `stdin` 传入）。
- **确定性上下文包、测试拓扑预编译与双轨执行信封**：
  - `cr` 顶层引擎在拉起透镜前统一预编译 `<cr_context>`（私有快照补丁路径、含未追踪新文件的 `<cr_diff_manifest>`、四级全仓广谱嗅探的规格路径、本仓规范与命中路径 **Precedent**、Linter 清单、行级焦点区间及项目形态与信任边界摘要）以及供实证透镜使用的窄作用域 `<cr_test_topology>`；
  - 将透镜附属的 `checklist.md`、`references/**/*.md` 与伴生原则文件解包/定位至只读目录并通过 `Runner` 的 `--add-dir` 挂载，保留模型按需 `read_file` 懒加载查阅能力而不撑爆 `stdin`；
  - 内置快照已完成静态去壳，而用户本机 `~/.agents/skills/` 直挂的未去壳原版 `SKILL.md` 由 `cr` 在运行期包裹**外层非交互覆盖信封**（支持 `axis_focus` 子轴聚焦，禁止反问用户、禁止修改工作区、禁止套娃派生子进程），并由 `cr lens list` 提供静态兼容性体检告警。透镜侧**不强加 JSON Schema**，保留原版 Skill 最佳自由 Markdown 推理表现。

#### 严格 1:1 原版上游 SOTA 透镜基线与隔离快照实证沙箱

| 透镜标识 | 1:1 上游 SOTA Skill（及许可证） | 核心关注点与调度/降级规则 |
| :--- | :--- | :--- |
| `spec` | `mattpocock/skills` → `code-review` *(Spec 子轴, MIT)* | 四级**全仓广谱规格嗅探**（`--spec` → 同分支随改设计文档 → 全仓任意目录 `*.md` 文件名/Frontmatter/H1 匹配分支或提交引用）；无规格源时跳过并输出 `spec_source_not_found` 显式告警与 `--spec` / `/to-spec` 引导，绝不看代码反推假规格 |
| `standards` | `mattpocock/skills` → `code-review` *(Standards 子轴, MIT)* | 预注入本仓成文规范、命中路径的 `rule`/`exemption` **Precedent** 与 Linter 清单；违反成文规范/`Precedent` 为 `Blocking`，纯 12 类 Fowler 基线异味定为 `Advisory` |
| `correctness` | `garrytan/gstack` → `review` *(MIT，含 `--add-dir` 挂载 `checklist.md`，或并挂 `codex review`)* | `<cr_diff_manifest>` 接管范围分析，结合提交意图与命中 `rule` **Precedent** 只读探查同分片及 `1-hop` 调用链与测试缺口（按 [ADR-0012](./adr/0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md) 演进方向不再传 `spec_paths`） |
| `simplification` | `DietrichGebert/ponytail` → `ponytail-review` + `ponytail` *(MIT)* | 全栈（前后端）反过度工程只读审计（复用仓内既有代码/后端标准库/前端原生平台能力、拦截无必要新依赖、严守“Lazy, Not Sloppy”安全错误处理底线，默认定为 `Advisory`；按 [ADR-0012](./adr/0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md) 演进方向移除 `spec_boundary_paths`，采用 `0` 字节指令划界 + **Lead Reviewer** 过滤冲突 `advisory`） |
| `verification` | `backnotprop/pstack` → `interrogate` + `principle-prove-it-works` *(MIT)* | **隔离快照沙箱动手证伪**：注入 `<cr_test_topology>` 受影响窄测试目标与行为契约，在 `/tmp` `TreeSHA` 副本中跑窄单测、审假断言并写对抗探针证伪（仅真实运行报错存活；支持 `--no-exec-verify` 跳过与 `env_unavailable` 降级） |
| `security` | `getsentry/skills` → `security-review` *(Apache-2.0，含 `--add-dir` 挂载 `references/**`)* | 注入**项目形态与信任边界摘要**及敏感路径/依赖变更高亮，按语言懒加载参考手册执行 `Source → Sink` 可达性审计 |

- **双模安全沙箱约束**：静态透镜与 **Lead Reviewer** 在原仓库严格 `read-only` 沙箱下运行；唯独 `verification` 实证透镜将工作目录指向从当轮 `TreeSHA` 导出的一次性 `/tmp/cr-verify-<session>-r<k>/` 副本（按需只读复用本地依赖与构建缓存），开启**禁外网、仅该 `/tmp` 副本可写**的内核沙箱（如 `codex exec -C <tmp> -s workspace-write`），单轮结束即销毁副本，确保开发者真实工作区 100% 零改动。
- **`Lead Reviewer` 归一化、冲突消解与分级硬边界**：
  - **结构化归一化与证据硬约束**：由 **Lead Reviewer** 统一消费各透镜产出的原生 Markdown 报告（或命令输出），强制转化为满足 `cr` JSON Schema 的结构化 **Finding**（每条必须附带具体源码位置或调用链 `evidence` 引用，无确凿代码证据不得定为 `Blocking`）。
  - **优先级铁律**：`本仓显式文档（GLOSSARY / ADR / CODING_STANDARDS）与匹配的 Precedent` **>** `Spec 需求规格` **>** `通用最佳实践与代码异味基线`。
  - **分级准入**：仅违反显式规范/`ADR`/**Precedent**、偏离 `Spec`、高置信度 `correctness` 缺陷、或关键逻辑变更缺失验证可定为 `Blocking`；无本仓规范背书的通用代码异味一律定为 `Advisory`。
  - **放行门禁**：所有 `Blocking` **Finding** 闭环即返回 `APPROVED`；`Advisory` 项随报告透传供 **Author Agent** 斟酌，**永不阻塞放行，也不触发 Escalation**。
  - **下一阶段优化方向（[ADR-0012](./adr/0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md) / [architecture-and-lead-reviewer-optimization.md](./architecture-and-lead-reviewer-optimization.md)）**：Go 侧预处理规范化、引用校验与按包聚类分批（同一簇永不跨批，废除标题全等合并）；Round 1 **Lead Reviewer** 收口为 `0` 轮工具仲裁；`advisory` 生成即关闭为有上限摘要并移出 Round 2..N 活跃账本；Round 2..N 改为按 **Finding** 组装验证包。

### 3. 5+ 轮渐进收敛状态机、增量锁定与单点停滞熔断

#### `Finding` 状态流转与抗辩证据门槛

针对每条 `Blocking` **Finding**，**Author Agent** 在 `cr reply` 中必须提交以下三种结构化动作之一：

1. **`Fix`（代码修复）**：指向新工作区改动；若该 **Finding** 属于逻辑/行为缺陷或验证缺失，**必须附带验证命令与结果摘要**（如单测运行输出，或无法自动化执行的客观原因），否则 **Lead Reviewer** 保持 `Open (Unverified)`，拒绝无证据的“口头已修”。
2. **`Rebut`（正式抗辩 / `Rebuttal`）**：**必须附带客观依据**（引用本仓 `ADR`/`CODING_STANDARDS`/`Precedent` 路径与条款、调用链事实或实测基准数据）；纯主观辩解一律由 **Lead Reviewer** 驳回并累计抗辩失败次数。
3. **`Escalate`（主动升级）**：确认触及未决架构或产品取舍，直接请求挂起会话交由人类裁决。

#### 支撑 5+ 轮健康迭代的三道护栏

1. **增量复核锁定（Delta Scope Lock，防“挤牙膏”）**：第 2..N 轮由基于持久化 `Finding` 账本的**无状态 Lead Reviewer**（折叠已 `fixed` 项为单行回归锚点，非终检轮次以逐条待审阻塞 **Finding** 的 `<verification_packet>` 取代整段 `<delta_diff>`，未归属增量 `<= 16 KiB` 附精简摘要、超限截断并开放最多 `1` 轮并行 `Read`）复核存量未关闭 **Finding**；**仅允许针对 `Round Delta Diff` 新引入或新暴露的改动行（或 `is_downstream_breakage: true` 的直接下游调用点）新增 `blocking` 或符合高价值准入标准的 `advisory` Finding**，严禁在第一轮已存在且后续未触碰的旧代码行上马后炮追加任何新 **Finding**（按 [ADR-0012](./adr/0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md) 演进：当 `cr reply` 通过只读 Git 对象检测到已解析 `Spec` 文件（`resolved_spec_paths` 及本轮新触及 `Spec`）的 Blob SHA 在本轮变更时，随 `/tmp/cr-verify-*` 沙箱单测并发重跑 `1` 次 `spec` 透镜［`models.light`］，其 `<spec_rerun_report>` 注入主审；仅当 Go 引擎校验 `delta_new_findings` 引用的 `spec_path:start-end` 与 `<spec_delta_diff>` 变更行区间扩展后的最小 Markdown 标题小节确有交集才豁免增量锁，引用未改旧条款的条目即使 `is_downstream_breakage: true` 仍硬拦截，封堵低改动率 `<= 40%` 下 `Code_final != Spec_final` 的假绿漏洞）。
2. **重度改写终审校验**：若多轮累计增量修改行数相对首轮 `Net Diff` 超过显著比例（如 `> 40%`），在所有存量 `Blocking` 项清零准备返回 `APPROVED` 前，自动对最终 `Net Diff` 补跑一次轻量终审校验，防止后期大改漏网。
3. **单点停滞熔断（Per-Finding Stall Breaker）**：只要每轮未关闭 `Blocking` 项在减少或修复有实质推进，会话可持续运行 5～10 轮以上；一旦**同一条 `Finding`** 满足以下任一条件，立即触发 **Escalation** 移交人类：
   - 连续 **2 次** **Rebuttal** 被 **Lead Reviewer** 驳回；
   - 连续 **3 次** 提交 `Fix` 无实质进展或出现“修 A 坏 B、修 B 退回 A”的震荡；
   - 整场 **Review Session** 触及全局高水位安全上限（默认 **12 轮**）。

### 4. 双层领域知识契约、物理零写仓 `~/.cr/` 布局与 `Precedent` 缓冲转正

`cr` 对被审业务仓库 **100% 物理零写入**（见 [ADR-0008](./adr/0008-strict-repo-read-only-and-user-home-state-dir.md)），全部状态收口至用户主目录单一根路径 **`~/.cr/`**（支持 `CR_HOME` 整体重定向），并通过 Go 1.27 `*os.Root`（`internal/statefs`）与 `go/ast` 架构测试硬锁：

```text
<target-repo>/                      # [100% 只读] 不建 .review/、不改 .gitignore / .git/
├── GLOSSARY.md                     # [规范层 - Git] 领域统一语言
├── CODING_STANDARDS.md             # [规范层 - Git] 仓库编码规范（可选，兼容 CLAUDE.md / AGENTS.md）
└── docs/adr/                       # [规范层 - Git] 架构决策记录

~/.cr/                              # [默认 CR_HOME，所有状态唯一根目录]
├── config.yaml                     # 默认全局配置（支持 cr --config <path> / CR_CONFIG 显式指定）
├── lenses/                         # 可选用户自定义全局 Review Lens (*.md)
├── cache/lenses/                   # 内置 vendored 透镜附属知识树只读解压缓存
└── repos/<repo-slug>-<hash8>/      # 按 git-common-dir 规范路径哈希唯一定位（*os.Root 硬锁）
    ├── meta.json                   # 记录归属仓库路径与 git_common_dir
    ├── candidates/                 # 待人类审批的候选 Precedent 草稿
    ├── precedents/                 # 已 accept 的临时判例缓冲池（非空时发出 unpromoted_precedents 告警）
    ├── stats/                      # 本地零外发 events.jsonl 与 outcomes.jsonl (+ .1 备份)
    └── worktrees/<wt-hash8>/       # 按 worktree 隔离并发会话与互斥锁
        ├── workspace.lock
        ├── wave_checkpoint/        # 单一 TreeSHA 绑定检查点（仅救同快照超时/中断重跑）
        └── sessions/<session-id>/  # session.json、round-<k>.patch、delta.patch、shard patch 与 tmp.index
```

#### `Precedent` 文件契约示例（`~/.cr/repos/<repo-slug>-<hash8>/precedents/hot-path-manual-sql.md`）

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

- **三通道起草 + 人类确认门禁（Human-Gated）**：任何 **Precedent** 严禁由 AI 静默写入 `precedents/`，均先由 CLI 自动起草至 `candidates/` 并经人类 `cr learn accept` 确认生效，来源包括：① 人类通过 `cr resolve` 裁决 **Escalation**；② 会话中获采纳且揭示未成文设计约束的高价值 **Rebuttal** 提名；③ `cr learn` 离线挖掘本仓已合并 PR 的人类评审对话（自动过滤机器人/短评与已被现有 Linter 覆盖的机械规则，标注 `enforcement_hint`）。
- **唯一真相源与缓冲转正提醒**：**Author Agent** 写代码仅依据 Git 追踪的正式文档与确定性检查（Linter/单测）；只要本地 `precedents/` 非空，`cr start` / `cr reply` / `cr status` 即发出非阻塞 `unpromoted_precedents` 告警，提醒将机械规则固化进 Linter/单测、将语义规则与豁免合入正式文档后执行 `cr learn rm <id>`（或 `--orphans` / `--all`）清空缓冲。

### 5. 可插拔 `Runner` 接口与异构模型互审

```go
type RunRequest struct {
    Role         string          // "lens:spec" | "lens:correctness" | "lead_reviewer" ...
    WorkDir      string          // 被审业务仓库根目录（静态只读）或 /tmp 一次性快照副本目录（实证可写）
    SandboxMode  string          // "repo-read-only" | "ephemeral-worktree-exec"
    ReadOnlyDirs []string        // 通过 --add-dir 只读挂载的透镜 references/ 资产目录、伴生原则目录与会话补丁目录
    Prompt       string          // 组装完毕的 <cr_context> / 评审上下文与指令（经 stdin 传递）
    JSONSchema   json.RawMessage // 可选：Lead Reviewer 强制结构化 Schema；Review Lens 允许原生 Markdown 输出
    ResumeToken  string          // 可选：Runner 通用会话恢复标识（按 ADR-0009 Lead Reviewer 恒为空）
    Model        string          // 可选：覆盖指定模型
    MaxTurns     int             // 可选：防失控轮次硬上限（0 = 不限；当前仅 claude 映射为 --max-turns，其余 Runner 忽略）
    DisableTools bool            // 可选：零工具收尾重试或内置 vendored simplification 时由 claude 映射为 --tools "" 并省略允许工具列表
    Timeout      time.Duration
}
```

- **`agy` Runner**：调用 `agy -p= --input-format stream-json --output-format stream-json --mode plan --sandbox --model <model>`（`ephemeral-worktree-exec` 实证沙箱使用 `--mode auto --sandbox`）；在 [ADR-0009](./adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md) 下 **Lead Reviewer** 采用无状态单轮 `Ephemeral: true` 调用（`ResumeToken: ""`，零 `--conversation` / `--resume` 历史重放），`RunRequest.ResumeToken` 字段仅保留为通用 `Runner` 接口可选能力。
- **`codex` Runner**：调用 `codex exec` 无头只读沙箱与结构化 Schema 输出。
- **`qoder` Runner**：调用 `qodercli`（回退 `qoder`）无头只读工具硬锁与 `--strict-mcp-config` 隔离执行；`ephemeral-worktree-exec` 因缺乏原生 OS 沙箱 Fail-Closed 返回 `ErrSandboxUnavailable`。
- **`claude` Runner**：调用 `claude -p --output-format json`（使用 `cmd.Dir`、`--model`、`--permission-mode dontAsk`、`--permission-prompts none`、`--strict-mcp-config`、`--disable-slash-commands`、`--no-chrome`）；`repo-read-only` 锁定 `Read,Grep,Glob`，`ephemeral-worktree-exec` 禁用进程内 `Write`/`Edit` 并通过 `--settings` 强制开启子命令 `Bash` OS 内核沙箱（Seatbelt/`bwrap`，`failIfUnavailable: true`、`allowUnsandboxedCommands: false`、禁外网放回环）。
- **`models: { heavy, light }` 异构路由与内部推理调度**：遵循 [ADR-0010](./adr/0010-heavy-light-model-tiers-and-prefix-aligned-shard-inlining.md)，`models.heavy` 默认承载 `architecture` 与 **Lead Reviewer** 的 heavy 决策（`< 64k` 上下文窗口直接 Fail-Fast 报错拒跑），`models.light` 默认承载其余 `6` 路 **Review Lens** 与例行 `fix` 核验（显式 `lead_reviewer.{runner,model}` 锁定始终优先）；支持在 `~/.cr/config.yaml`（或通过 `cr --config <path>` / `CR_CONFIG` 显式指定的配置文件）与 `runners.claude` 端点隔离中自由组合异构后端打破同源盲区，推理等级与单向窗口下钳均由程序内部决策。
- **Shard Context Pack 与分类轮次上限**：遵循 [ADR-0011](./adr/0011-deterministic-shard-context-pack-over-runtime-exploration.md)，每个 **Review Shard** 在调用模型前由 `internal/ctxpack` 从本轮 `TreeSHA` 确定性预编译带 `-`/`+` 标记的外围作用域（R0）、契约类变更的 1-hop 调用点（R1）与删除文件骨架，在单一共享预算内按“保底 + 共享池 + 轮转升级”分配，未展开项以 `<cr_unexpanded>` 显式告知；同分片全部透镜共享同一前缀。`claude` 按“透镜类别 × Pack 是否完整”施加 `--max-turns` 防失控上限，触顶后走零工具单轮收尾重试（Spec 20，设计论证见 [token-and-cost-optimization.md](./token-and-cost-optimization.md)）。
- **四角色规格分层、同片内聚架构分片与按决策分级仲裁（[Spec 21](./specs/21-co-located-architecture-shards-and-clustered-lead-arbitration/spec.md)）**：遵循 [ADR-0012](./adr/0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md)（论证见 [architecture-and-lead-reviewer-optimization.md](./architecture-and-lead-reviewer-optimization.md)），`Spec` 全文仅供给 `spec` 与 `architecture`；四路分片静态透镜移除 `spec_paths`/`spec_boundary_paths`（`simplification` 用 `0` 字节指令划界 + Lead 过滤）并置顶 `<= 6 KiB eff` 轻量全局头打通跨片缓存；`architecture` 采用置顶共享骨架头 + 未改权威文档 + 规格-代码同片全文分片（`100%` 保留函数体 diff）+ 跨片 1-hop `R1`，并按完整度设置 `MaxTurns` `2`（完整零工具提示或含遗漏项保留只读工具限 `1` 轮并行 `Read` + `1` 轮综合输出），Spec 22 已正式启动 Stage D 将其收窄至 `>= 2` 包依赖拓扑、`T0 ↔ T1` 契约失配与跨轮持久化状态生命周期演进；**Lead Reviewer** 前置 Go 聚类分批（Round 1 工具策略已由 Spec 23 条件化，见后）并按决策细化 `Arbiter >= Max(Source)`（削弱 `heavy` 结论、跨透镜矛盾、权衡免疫、**Rebuttal**、`Spec` 变更重审与 `final_check` 必用 `models.heavy`，例行 `fix` 核验跨 Runner 降档 `models.light`）。可观测性与离线重放底座记录 prompt 区块、候选漏斗、近重复/跨边界/迟发现遥测，仅在 `CR_CAPTURE_REPLAY=1` 且未禁遥测时以 `*os.Root` 原子捕获脱敏重放包（`<= 512 KiB` 单文件、`8 MiB` 单会话上限，默认不建目录），`cr guide` 引导 **Author Agent** 对硬依据误报或已免疫权衡优先 `action: "rebut"`（非占优分叉 `escalate`）。
- **模型能力分档编译态装箱、透镜正交去重、共享证据范式化与按包实证门禁（[Spec 22](./specs/22-reasoning-tiering-compiled-packing-and-evidence-normalization/spec.md)，设计定稿）**：遵循 [ADR-0013](./adr/0013-capability-tiered-packing-orthogonal-lenses-and-normalized-evidence.md)（分析见 [reasoning-and-context-normalization.md](./reasoning-and-context-normalization.md)），静态分片波按四档模型能力（封顶 `72/88 KiB eff` / `12` 文件，`deepseek-*` 属 `48/64 KiB eff` / `8` 文件）取最小值共享唯一分片树单趟编译态装箱，按三类产物依赖解耦 Go AST 完备度，`spec` 改用优先级渐进内联；内置 `simplification` 直接去冗余收敛单一职责并锁零工具 `ReasoningEffortNone`（`repo`/`external` 挂载版本保留只读工具与常规 `MaxTurns`，`native_cmd` 走原生命令执行器），`standards` 聚焦成文规范与 `rule` **Precedent**（仓库级 `CanonicalDocs` 为空且分片无命中 `rule` **Precedent** 时记 `no_documented_standards` 零调用跳过；与 `simplification` 开关解耦），正式启动 `architecture` Stage D 收窄（`>= 2` 包依赖拓扑、`T0 ↔ T1` 契约失配、跨轮持久化状态生命周期）并将波次检查点 `prompt_schema_version` 递增至 `5`（Spec 23 延续）；同级内部推理表将 `T0`/代码 `standards`、全局 `spec` 与常规 Round 1 **Lead Reviewer** 调度为 `ReasoningEffortMedium`，将全部零工具收尾重试调度为 `ReasoningEffortNone`（非原生 `claude-*` Anthropic 兼容端点由 `ClaudeRunner` 进程内回环代理为 `ReasoningEffortNone` 显式补齐 `"thinking":{"type":"disabled"}`、为 `ReasoningEffortMedium` 显式补齐 `"thinking":{"type":"enabled"}` 与 `"output_config":{"effort":"medium"}`），内置 `correctness`（`SKILL.md` 自包含且将横向排查限制在 `shard_files` / `R0` / `R1` / `<cr_unexpanded>` 内）及预内联治理文档 `<cr_authority_docs>`（`48 KiB eff`，排除 `architecture-blueprint.md`，Spec 23 起 `README.md` 不再作为显式标准回退）无遗漏的 `standards` 在 `Complete=true` 时物理锁 `DisableTools: true` 与 `MaxTurns: 1`，静态分片波按 **Shard-Major** 顺序派发以保跨透镜 KV 前缀缓存，主缺陷透镜保持 `High`（严格禁止 `None`，仅 `< 4 KiB eff` 零契约变更 `Complete=true` 单文件 `correctness` 微小片降 `Medium`），并在 `Complete=true` 零工具 `<cr_execution_override>` 注入单遍前向负向停机契约；Round 1 / Round 2..N 提示词与重放快照采用顶层 `<shared_evidence>` 外键范式化（`<= 64 KiB eff` 且 `<= 15` 项，超限不相交拆批）；前置风险守恒漏斗保护缺陷类与多透镜共指簇，豁免守卫改为问题级原子移除，实证门禁按包放行已绿 `fixed` 并保留会话级 `HardFailure` 硬阻断假绿。

---

## 四、`cr` 自身工程结构、命令面与双向分发闭环

### 1. 本仓库（`github.com/hryang/code-review`）代码布局

```text
/
├── GLOSSARY.md
├── docs/
│   ├── architecture-blueprint.md
│   └── adr/0001..0013.md           # 0002 已由 0009 替代
├── cmd/cr/                         # CLI 入口
├── internal/
│   ├── cli/                        # 子命令参数解析与终端/JSON 输出渲染
│   ├── statefs/                    # Go 1.27 *os.Root 封装，硬锁仓外 ~/.cr/ 写边界
│   ├── session/                    # Review Session 状态机、单点停滞检测、增量锁与归因账本
│   ├── snapshot/                   # GIT_INDEX_FILE + git write-tree 快照与 Net/Delta Diff 计算
│   ├── memory/                     # 规范层文档发现、Precedent 路径匹配与候选/缓冲管理
│   ├── lens/                       # 原版 SKILL.md 三级挂载器、非交互信封、构建期 Vendored 快照与并行调度器
│   ├── reviewer/                   # Lead Reviewer 冲突消解、分级门禁与增量复核编排
│   ├── runner/                     # Runner 接口及 agy / codex / qoder / claude 驱动实现
│   ├── telemetry/                  # 本地零外发遥测事件流、终态归因与 cr stats 聚合
│   ├── upgrade/                    # 纯 stdlib SHA-256 校验原子自升级
│   └── eval/                       # 黄金样本与多轮对抗剧本评测跑分器
├── skills/cr/SKILL.md              # 兼容 `npx skills add hryang/code-review` 的薄 Stub Skill
└── testdata/eval/                  # 离线黄金 Diff 样本与多轮对抗仿真剧本
```

### 2. CLI 命令面规划

- **Phase 1 核心命令**：
  - `cr start [--base <ref>] [--spec <path>] [--no-exec-verify]`：创建 **Review Session**、打首轮快照、并行跑静态与隔离沙箱实证 **Review Lens** 及 **Lead Reviewer**，输出结构化首轮报告。
  - `cr reply <session-id> --input <json|file>`：**Author Agent** 提交本轮 `Fix / Rebut / Escalate` 响应，自动打增量快照并由 **Lead Reviewer** 复核，返回更新后的未决项、`APPROVED` 或 `ESCALATED`。
  - `cr status [<session-id>]`：查看当前活跃会话、轮次进度与未决 **Finding**。
  - `cr resolve <session-id>`：人类裁决 **Escalation**（确认阻塞有效、推翻误报或豁免），并自动生成候选 **Precedent**。
  - `cr learn [flags] | list | accept | reject | rm`：历史已合并 PR 挖掘草稿，及本地判例缓冲审批与转正后清理（兼容保留 `precedent` 隐藏别名）。
  - `cr lens list`：查看当前激活的 **Review Lens** 清单及每个透镜实际命中的来源层级（业务仓定制 / 本机 `.agents/skills/` 外部版 / 内置 Vendored 快照）。
  - `cr stats [--since <duration|date>] [--lens <id>] [--last <N>] [--session <id>] [--top <N>] [--json]`：只读离线聚合 `~/.cr/repos/<key>/stats/`，输出会话收敛总览、P50/P95 耗时与 Token 画像、各 **Review Lens** 信噪比与 **Precedent** 命中健康度；`--session <id>` 提供单会话剖析（四桶计费、可见输出字节与 output_tokens 思考比、`ctxpack_complete` 分组与 Top-N 最贵调用），并记录 `worktree_id` 区分跨 Worktree 同名会话。
  - `cr guide`：向 **Author Agent** 动态输出当前二进制版本的完整调用协议与响应 JSON 格式。
  - `cr skill setup|remove [--name cr]`：向 `~/.agents/skills/` 及宿主目录安装/卸载版本解耦的薄 Stub `SKILL.md`。
- **Phase 2 扩展命令**：
  - `cr doctor [--probe-runners] [--json]`：纯只读环境自检与状态目录/判例告警。
  - `cr eval`：在自定义样本集上评测透镜与判例质量（纯 `stdout` 输出）。
  - `cr upgrade`：从 GitHub Releases 拉取最新预编译二进制校验并原子自更新。

---

## 五、效果评估与可观测体系（本地遥测归因 + 离线对抗评测）

1. **纯本地零外发遥测与自动归因（见 [Spec 06](./specs/06-local-telemetry-and-stats/spec.md)，零人工打标成本）**：
   - **运行期事件流（`events.jsonl`）**：逐轮逐次记录快照/预编译耗时、各 **Review Lens** 与 **Lead Reviewer** 延迟（P50/P95）、Token 消耗、超时/`env_unavailable`/Schema 重试、护栏拦截与中止现场；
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
   - **Precedent 消融对比**：同一代码变更在加载与不加载本地 `precedents/` 时的误报消除率与专属规则命中率对比；
   - **`learn` 黄金 PR 语料闭环评测（`cr eval --subset learn`）**：混合跨 PR 架构/API 原则、争议豁免、单行 Bug、已覆盖 Linter/规范旧规则及噪音评论，量化验证噪音零泄漏、零极性翻转、作用域收敛与 `Learn -> Accept -> Start` 闭环增益。

---

## 六、分阶段实施路线与验收门槛

| 阶段 | 核心交付物 | 验收门槛（Pass 条件） |
| :--- | :--- | :--- |
| **Phase 1.1：底座与快照层** | Go 1.27 工程骨架、配置加载、`GIT_INDEX_FILE` + `git write-tree` 隐式快照与 Net/Delta Diff 计算 | 在含已提交+未暂存+新文件的工作区连续打 6 轮快照，用户真实 `.git/index` 与 `HEAD` 零改动，增量 Diff 精确到行 |
| **Phase 1.2：Runner 与多透镜初审** | `agy` + `codex` 只读 `Runner`、规范层与 **Precedent** 加载器、内置 6 路 SOTA **Review Lens**（含 `--add-dir` 挂载与 `/tmp` 快照隔离实证沙箱）并行调度、`Lead Reviewer` 首轮仲裁 | 双 Runner 异构互审跑通；无规格源时跳过 `spec` 并输出 `spec_source_not_found` 告警；本仓规范与 **Precedent** 准确压制冲突的通用 Smell |
| **Phase 1.3：5+ 轮状态机与沉淀闭环** | `cr start/reply/status/resolve/learn(precedent)/stats`、验证证据门禁、增量锁、单点停滞熔断、本地零外发双流遥测落盘、`cr guide` + `cr skill setup` | 跑通 5+ 轮分批渐进修复直至 `APPROVED`；连续 2 次无效抗辩准确触发 `ESCALATED` 并经 `cr resolve` 沉淀为新 **Precedent**；`cr stats --json` 精确输出耗时、信噪比与判例命中 |
| **Phase 1.4：黄金离线评测基线** | `internal/eval` 跑分器与最小黄金样本集（正样本、干净负样本、3 组多轮对抗剧本、判例消融样本） | 干净负样本零阻塞通过率 100%，无证据空头抗辩驳回率 100%，判例消融后目标豁免误报归零 |
| **Phase 2：零写仓 `~/.cr/`、生态与分发** | `ADR-0008` `~/.cr/`（`*os.Root` + `go/ast` 零写仓门禁）、`cr --config`、统一 `cr learn`（PR 挖掘/`list`/`accept`/`reject`/`rm` + `unpromoted_precedents` 告警）、纯只读 `cr doctor`、`cr eval`、GoReleaser / `install.sh` / Homebrew / npm / `cr upgrade` / `README.md` | 被审仓库 100% 物理零写入；单 Tag 自动产出全平台静态二进制与校验安装包；业务仓库可独立运行 `cr doctor`、`cr eval` 与 `cr learn` |

## 七、Spec 23 架构增量：重模型合并主审、轻模型补盲与防假绿验证（ADR-0014）

- **异构分工翻转**：在既有 `Tier 0/1/2/3` 分类与跨层强制切分不变量不变的前提下，新增能力下钳 `HeavyPackingProfile`/`LightPackingProfile`/`LensPackingProfile`、双池 `PlanWaveShards` 与先匹配先胜五分支路由：无重模型宿主（纯 `Tier 3` / 纯测试夹具与 `Tier 2`）不启动重模型代码主审；文档重模型宿主以 `architecture` 分片按 `K` 运行；生产重模型宿主将全部非 `Tier 3` 文件合入一个 `Role: "correctness"` 的 `models.heavy` 会话（`LensTier: "heavy"`），并在超阈值时走双池多片主审 + `models.light` 边角补盲。
- **吸收与维度归因**：`canMergeCore(l) = Enabled && vendored && !HasExplicitOverride` 界定可吸收核心透镜；合并主审按 `AbsorbedLenses` 确定性合并 `security`/`architecture`/`spec` 知识字段并去重 `package_imports`、`SpecInlineDiff` 与 Tier 1 重内联；合并提示词支持可选单一主维度标签 `[correctness|security|spec|architecture]`，`RawCandidate.LensID` 与 `Finding.LensTier` 沿候选/报告链路透传，Round 2 据此将生产重模型主审的阻塞项路由回 `models.heavy`。
- **安全信号与门禁降噪**：`AnalyzeSecuritySignals` 以纯 Go 封闭 6 域分类激活 `security` 并按命中域动态注入有界清单；`simplification` 默认关闭、`--style` 按需开启；`standards` 仅在 `HasExplicitStandards()` 或匹配 `rule` Precedent 时运行，`README.md` 不再作为显式标准回退。
- **两段式 `verification` 与防假绿**：阶段 1 Go 侧在 `/tmp/cr-verify-*` 执行确定性基线测试；阶段 2 无原生沙箱 Runner（`qodercli` 保持只读工具锁）走 `SandboxRepoReadOnly` 静态路径反证（`VerificationMode=static_readonly_fallback`），报告强制非实证前缀并剥离 `VERIFICATION_STATUS: pass`；Round 2 保持纯 Go 确定性测试执行，宿主内核沙箱不可用时 `PassedScopes=nil`，静态回退绝不合成假绿。`<cr_static_diagnostics>` 为合并主审第 1 轮提供有界（`<= 15 s`、`<= 4 KiB eff`、零写仓）本地 `go vet` 摘要，并以 `StaticDiagnosticsDigest` 参与波次检查点指纹。
- **防误伤断路器**：`isHeavyHost` 豁免受意图重模型宿主任务的 routine model breaker；`taskCarriesArchitecture` 统一驱动 `checkArchInlineNoiseBreaker` 与宿主模式对齐的双模式 `checkArchShardCapBreaker`（吸收模式仅校验活跃吸收的 Doc/Production heavy host，其余走独立 `archMaxShards`）。

## 八、`cr v2` 架构重写：四阶段强类型 `Compile -> Hunt -> Falsify -> Prove`（ADR-0015）

在保留零写仓 `TreeSHA` 快照、`*os.Root` 仓外状态隔离、薄 CLI Runtime 与沙箱实证底座的前提下，`cr v2`（详见 [ADR-0015](./adr/0015-clean-slate-v2-compile-hunt-falsify-prove-pipeline.md) 与 [Spec 24](./specs/24-cr-v2-typed-compile-hunt-falsify-prove-engine/spec.md)）以四阶段强类型 JSON 流水线彻底替代 v1 的 7 路 Markdown 透镜与正则预提取架构：

- **Stage 0（`Compile`）**：剥离 Lockfile/生成码噪音，使用纯 Go 多语言词法作用域提取构建逻辑变更单元（LCU），显式标注改动 hunk 与未改 `R0/R1` 参考边界，注入目录级 `AGENTS.override.md > AGENTS.md > CLAUDE.md`、匹配 `Precedents`、`<global_change_map>` 与有界静态诊断。
- **Stage 1（`Hunt`，Spec 26 起由 §十 精化）**：单一正交强类型猎手融合 Codex 增量因果律、四平面 `[P1..P4]` 架构证伪；Spec 24 历史的单遍负向停机契约已改为同上下文五视角（Angles A–E）与自适应轮次（`min(10, max(5, 4 + len(Files)))`），直出 `HunterOutputSchema` JSON；支持 `--tier base` 与跨家族并发 `--tier plus`，多 LCU 且存在规格文档时单跑 `1` 次全局 `spec_contract` 对齐。
- **Stage 2（`Falsify`，Spec 26 起由 §十 精化）**：`0` 候选 `0` Token 短路 `APPROVED`；`>= 1` 候选经 Go 零 Token 行号、`on_diff` 因果与原子 `exemption` 抑制后，交由三态举证倒置证伪器（`CONFIRMED`/`PLAUSIBLE`/`REFUTED`、6 行聚类、闭合覆盖、合并 target 唯一，`MaxTurns = 4` 只读工具）过滤误报并净化跨家族候选。
- **Stage 3（`Prove`）与 `cr bench`**：保留 `/tmp/cr-verify-*` 包级实跑验证与紧凑 Round 2..N 裁决，并新增 `cr bench` 直接对接 Validation Bench 导出标准 `review.json`。

## 九、Validation Bench 防泄漏套件与预算熔断（ADR-0016 / Spec 25）

- **盲审快照**：`cr bench` 与 `cr bench suite` 默认将 PR 导出为不透明目录下的两枚固定身份合成提交；base/head 两棵树同时剥离官方第三方评审/Agent 配置清单与 `.codex`，不保留真实提交、reflog、远端 URL、replace refs 或 alternates。
- **Hermetic 沙箱**：`--hermetic` 默认开启，硬拒 `agy`/`qoder`/未知 Runner；`claude` 强制 `--bare` + `Read,Grep,Glob` + API Key/`apiKeyHelper`，`codex` 使用仅含 `auth.json` 的隔离 `CODEX_HOME` 并禁用内置功能；进程内 CONNECT/absolute-form 白名单代理 + macOS Seatbelt 限制网络与文件访问，Linux v0.1 Fail-Closed。
- **打分与预算**：内置零工具低推理批量配对打分器默认使用官方 `claude-sonnet-5-5`（`>= 0.6` 阈值、最高置信/最小下标并列规则），可选 `--grader-cmd` 与 `--judge-precision`；并发调度采用启发式每 PR 预留账本，缺 usage 保守计费，超预留记录 `budget_overrun_usd` 并停机。详见 [ADR-0016](./adr/0016-bench-hermetic-sandbox-blind-snapshot-and-budget-ledger.md)。

## 十、状态生命周期五视角、三态反证与阶段漏斗归因（ADR-0017 / Spec 26）

针对 Validation Bench 实测 `25/26` 漏检（含全部 `6/6` 个 P1）均已定位至 ground-truth 文件的现象（可追溯登记清单为 24 例：6 P1 + 18 P2；其余 2 个 P2 因原始报告无 issue ID 明确跳过，覆盖与验收统一按 24/24 统计，不宣称 26/26），[ADR-0017](./adr/0017-in-context-lifecycle-angles-and-three-state-refutation.md) 与 [Spec 26](./specs/26-state-lifecycle-contract-tracing-and-three-state-falsification/spec.md) 在不引入多子代理扇出、不放宽无关老代码 `on_diff` 过滤的前提下精化 `cr v2` 评审深度与基准可观测性：

- **Stage 1 同上下文五视角与聚焦装箱**：取代单遍负向停机契约，内置 Angle A（四态资源/连接/持久性生命周期）、Angle B（删除行/守卫/导出字段审计）、Angle C（1–2 跳上下游契约链）、Angle D（静默失败、有毒回退与读属性副作用）及 Angle E（同函数二遍 Gap Sweep），显式放行被改函数内因改动重暴露的未改行与直接联动上下游；200K+ 重型 LCU 收紧为 `8 files / 64 KiB`（`<=8` 文件且有效 diff `<=64 KiB` 才单重型 LCU；10–15 文件在字节允许时拆 2 片，否则继续按双条件拆分），重型（primary 与显式 `models.plus[]`）按 `min(10, max(5, 4 + len(lcu.Files)))` 自适应分配工具轮次，light 保持 `normalizedStructuredTurns(StructuredMaxTurns)`（默认 1，bench 默认 2），`spec_contract` 3、falsifier 4，prompt 渲染实际生效轮次；bench heavy 预留按 `projected_heavy_units=max(1, ceil(changed_files/8))` × `adaptive_turn_factor=max(1, ceil(adaptiveMaxTurns/6.0))` 放大。
- **Stage 2 细粒度聚类、三态反证与 `Fix:` 闭环**：聚类半径 `20 -> 6` 行（仍为相对当前簇 span 的传递闭包）；仅在 `(缺陷机制, 触发条件, 代码修复)` 全同时允许合并，`merges[]` 必须含 `target_cluster_id`（解析到本批恰好一条保留 anchor Finding；拆分多条 Finding 的 anchor 不可作 target）且 `source_cluster_ids` 不含 target、三要素布尔全真；证伪器采用三态举证倒置：`new_findings[]` 每条函数 `source_cluster_ids` 恰好 1 个 anchor cluster（同簇可拆多条 Finding）、`verdict`（`confirmed|plausible`）、`impact`、`failure_scenario <=300B`，Go 确定性归一化 severity；`refutations[]` 含 `basis`（`guard_line|type_guarantee|adr_quote|no_mechanism`）与条件 `guard_ref` 严格语法；`suppressed_by_precedent[].cluster_id`；四类终态集合互斥且并集覆盖全部输入 cluster（`hasEmpiricalFailure` 时合成 `C-EMPIRICAL` 输入 cluster 并计入独立的 synthetic 计数）；Post-Parse Contract Validator 失败重试一次与顶层 schema 重试独立。摘要上限 `400B -> 750B` 且 `Fix:` 尾段 `<=300B`，`comments[].body` 顺序 `**title** -> summary 非 Fix 前缀 -> Failure scenario -> Fix: 尾段 -> Evidence`，匹配关键段最坏 `80+~40+300+300=720 <= 800` 字符完整保留，summary 前缀按剩余预算截断，evidence 在 800 窗口后另设上限。`AdvisorySessionCap` 由 `10 -> 15`，仅对活跃 advisory（`open|partial`；closed/`lateBlocking` 不参与）在 Round 1/Reply 按来源 cluster 的跨猎手共识、维度权重、优先级/置信度与引证做会话级重排，保留既有 Finding ID，被挤出者移出活跃列表；Round 2 delta 使用 fallback 键（consensus=1、维度权重、可选 `priority` 默认 2、`confidence` 默认 0.5）。
- **零 Token 阶段漏斗与逐对打分**：`Round1Result.StageDiagnostics`（不写入 `session.json`/`cr start --json`）与 `cr bench suite --out` 的 `prs/<task>/stage_diagnostics.json` 按 cluster/候选单元单次归属记录 Stage 1/2a/2b/Advisory 轨迹，满足 `stage1 = dropped + surviving`、`stage2a_clusters + synthetic_clusters = refuted + merged + suppressed + kept clusters`、`stage2a_surviving + synthetic_candidates = refuted + merged + suppressed + kept candidates` 与 `final_kept_findings_emitted = final_findings + advisory_trimmed_findings`；摘要 `<=120` runes、JSON `<=16 KiB`（超限截断明细并置 `truncated:true`，计数不截断）。`grading.json` 持久化 `pair_scores_source`（`builtin|external_best_only|external_unavailable`）、`pair_scores`（外部为 `null`）与 `issue_best_matches`（可空 `best_comment_index`/`best_confidence`，builtin 按 0.6 阈值、external 按 `found` 与官方 `issueResults[].confidence/matchedComment` 反查），保留 `unmatchedComments`/`issueResults` 与单 PR `cr bench` `stdout` 契约。
