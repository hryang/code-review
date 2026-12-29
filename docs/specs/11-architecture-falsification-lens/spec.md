# 11: 内置第 7 路 `architecture` 架构与方案证伪透镜、结构信号激活器与黄金评测集

**Status:** ready-for-agent

> **Refined by [Spec 22](../22-reasoning-tiering-compiled-packing-and-evidence-normalization/spec.md)：** 正式启动 `Stage D` 收窄，`architecture` 提示词聚焦 `>= 2` 包依赖拓扑、`T0` 设计规范与 `T1` 实现契约失配及跨轮持久化状态生命周期演进，单包/单跳实现缺陷交由 `correctness`（依托全仓 `R1`）；波次检查点 `prompt_schema_version` 递增至 `3`。

## Problem Statement

当前 `cr` 内置的 6 路 **Review Lens** 覆盖了需求实现一致性（`spec`）、规范与局部 Fowler 异味（`standards`）、局部生产 Bug（`correctness`）、局部精简 YAGNI（`simplification`）、窄作用域运行证伪（`verification`）与数据流安全（`security`），但仍存在两类系统性盲区：

1. **缺少对“架构设计本身”的证伪能力**：`spec` 透镜默认将 `Spec` 视为绝对正确的基准，只查代码是否照着实现，**不审方案/Spec 本身是否存在漏洞**。因此面对“概念不正交”“切批重置状态导致语义失忆”“跨模块联动 $O(N^2)$ 雪崩”“无推导拍脑袋魔数”“包依赖方向倒置”或“失败吞掉底层根因”等问题时，现有 6 路透镜往往一路绿灯放行。
2. **朴素架构评审容易失真**：若简单追加一个宽泛的“请评审架构”提示词，大模型会滑向满嘴空话的“PPT 架构师”，提出大量投机性抽象（与 `simplification` 的 YAGNI 原则左右互搏）；若依赖硬编码目录 Glob（如仅写 `docs/specs/**`），又会漏掉采用 `rfcs/`、`design/` 等非标布局的仓库或纯代码层核心状态机改动，同时在改 1 行 `README.md` 错别字时误触发浪费算力。

## Solution

新增内置第 7 路 **Review Lens** **`architecture`**（基于 `CODING_STANDARDS.md §1` 定型的 **四平面架构证伪与不动点收敛规范**），搭配目录无关的确定性结构信号激活器、防循环权威护栏与黄金评测集：

- **零新增配置键，无缝接入 `2×2` 正交透镜模型**：沿用既有 `LensConfig` 结构（`enabled: true`、`always: false`、`paths: []`、`sandbox_mode: repo-read-only`，`agy` 下默认 `model: gemini-4-carbon-high`、`timeout: 600s`），内置静态快照结构与 `verification`（`SKILL.md` + `principle-prove-it-works/SKILL.md`）及 `simplification`（`SKILL.md` + `ponytail/SKILL.md`）保持完全一致：`internal/lens/vendored/architecture/SKILL.md` + 经 `--add-dir` 只读挂载的伴生原则文档 `internal/lens/vendored/architecture/principle-four-plane-falsification/SKILL.md`（正文与仓内唯一真相源 [docs/agents/architecture-falsification.md](../../agents/architecture-falsification.md) 通过单测强制字节一致，既保障独立单二进制可在任意外部仓库零依赖运行，又防止双份漂移）；仍支持用户通过 `config.yaml` 显式配置 `always: true` / `enabled: false` / 自定义 `skill` 或 `command`。
- **目录无关的 `< 5ms` 四信号确定性激活器（`ShouldActivateArchitecture`）**：零额外 LLM 预调用，直接基于内存中的 `DiffManifest`、`NetDiff` 与 `ResolvedSpecPath` 识别四类真实结构变更信号（`design_doc_change`、`topology_or_manifest_change`、`contract_or_boundary_change`、`substantial_code_rewrite`），命中任一即激活；单文件几行局部修复、纯测试微调或普通说明文档错别字修正自动跳过（记录 `skipped: no_architectural_signals`）。
- **四平面（`P1..P4`）反例证伪 + 反“PPT 架构师”铁律**：覆盖设计文档/Spec 阶段（写代码前左移拦截）与多包代码演进阶段。每条 **Finding** 必须标注所属平面 `[P1|P2|P3|P4]` 并附带 `TrustBoundary` 与 `1x～10x` 现实包络内的**具体触发与反例推演链**；严守净复杂度收益门槛（禁提无现实需求的推测性抽象）与明牌权衡免疫律（不攻击 `ADR`/`Considered Options`/`Out of Scope`/生效 **Precedent**/已采纳 **Rebuttal**/`shortcut:` 已声明的权衡）。
- **`Lead Reviewer` 防循环权威护栏与三档出口**：未在本轮改动的既有正式 `ADR` / `CODING_STANDARDS.md` / 生效 **Precedent** 保持最高权威；但**在本轮 Diff 中新增或修改的 `Spec` / 设计文档视为受审对象本身**，不能用自身存在漏洞的条款自我豁免 `architecture` 发现。可证伪破洞/违背既有 `ADR`/依赖倒置/黑盒吞错核定为 `blocking`；`1x～10x` 峰值饱和或未推导魔数核定为高价值 `advisory`（须附定量算式）；真实未决路线分叉标注为架构权衡供 **Author Agent** 升级至人类 `cr resolve`（`exit 20`）。

## User Stories

1. 作为人类开发者，我希望在写代码前提交一份新 `Spec` 或 `ADR` 草稿（无论放在 `docs/specs/`、`rfcs/` 还是其他任意目录）时，运行 `cr start` 能自动激活 `architecture` 透镜并揪出状态机失忆、不变量逃逸、$O(N^2)$ 退化或无推导魔数等深层方案漏洞。
2. 作为 **Author Agent**，我希望在修改核心接口签名、序列化 Schema、并发锁原语或跨 `>= 3` 个包重构时，`architecture` 透镜自动介入检查包依赖方向、持久化向后兼容与故障根因保留，而在只修几行局部 Bug 或改 `README.md` 错别字时自动跳过、不拖慢评审节奏。
3. 作为人类开发者，我希望 `architecture` 透镜绝不发表“为了未来可能扩展建议再加一层抽象”的空洞点评，也不会反复攻击 `ADR` 中已经权衡拍板的取舍（如 `Spec 10` 明确声明接受串行分批时长换取小上下文）。
4. 作为 `cr` 维护者，我希望通过 `cr eval --subset architecture` 离线黄金评测集客观验证 `architecture` 透镜既能抓出真实的架构破洞，又能在已声明权衡的干净负样本上保持 `100%` 零误报阻塞。

## Implementation Decisions

- **目录无关四信号确定性激活器（`ShouldActivateArchitecture`）**：
  - 优先尊重显式配置：`enabled == false` 直接跳过；`always == true` 无条件激活；否则执行纯确定性 `< 5ms` 信号扫描（零子进程、零大模型）：
    1. **`design_doc_change`**：当**本轮 Diff 新增或修改的文件**命中 `ResolvedSpecPath` / `SpecPaths`（仅历史存在但本轮未改动的设计文档不触发）；或任意非排除说明文档（排除 `README.md`、`CHANGELOG.md`、`LICENSE*`、`CONTRIBUTING.md` 等，复用 [internal/reviewer](../../../internal/reviewer) 包的 `spec` 排除名单）包含设计结构标记（如 `Problem Statement`、`Considered Options`、`Out of Scope`、`Implementation Decisions`、`Decision`、`Invariant`、`Schema`、`ADR-`、```` ```mermaid ````、`status: accepted`、`status: proposed`），**即便仅修改 1 行核心不变量也立即激活**；或任意非 `CHANGELOG.md` / `LICENSE*` 文档净增删 `>= 25` 行。
    2. **`topology_or_manifest_change`**：新增/删除/重命名了包或模块目录；修改了依赖、构建或容器清单（`go.mod`、`package.json`、`Cargo.toml`、`pyproject.toml`、`Dockerfile` 等）；或变更跨越 **`>= 3` 个不同源码包/目录**。
    3. **`contract_or_boundary_change`**：变更 Diff 的新增/修改行触及公开接口或协议定义（如 `interface `、`message `、`service `、`CREATE TABLE`/`ALTER TABLE`、OpenAPI/Proto 定义、结构体序列化标签 `json:`/`yaml:`/`db:`、CLI flag 注册）或核心边界原语（如 `sync.`、`Lock`、`Setpgid`、`os.OpenRoot`、`os.Rename`）。
    4. **`substantial_code_rewrite`**：非测试、非文档生产代码合计增删 `>= 80` 行（封堵单文件重写核心状态机的漏激活漏洞）。
  - **可观测与并发预算**：
    - 激活时在 `<cr_knowledge_pack>` 与遥测事件中记录命中的信号名列表（`architecture_signals`）；未命中任何信号时在 `lens_runs` 中记录 `status: "skipped"`（备注 `no_architectural_signals`）。
    - 在现有 `DefaultConcurrency = 4` 下，常规激活 5～6 路 + `architecture` 共 `<= 7` 路仍落在 **2 个并发波次（`<= 8`）**内，不显著拉长整轮墙钟耗时。

- **`internal/lens/vendored/architecture/` 内置资产契约（对齐既有伴生原则目录模式）**：
  - `SKILL.md`：轻量无头只读评审执行契约（零交互提问、零私有脚本、不重复粘贴方法论全文），负责声明 `<cr_context>` 输入用法、引导模型读取通过 `--add-dir` 挂载的伴生原则 `principle-four-plane-falsification/SKILL.md`，并规定 `[P1..P4]` 反例证伪链输出格式。
  - `principle-four-plane-falsification/SKILL.md`（经 `--add-dir` 只读挂载并随 `go:embed` 打包进单二进制）：顶部保留标准 YAML Frontmatter（`name: principle-four-plane-falsification`、`disable-model-invocation: true`），**Markdown 正文与 [docs/agents/architecture-falsification.md](../../agents/architecture-falsification.md) 保持 100% 字节一致**，作为该原则在外部业务仓库运行时的随身权威副本。
  - **同源防漂移门禁（Single-Source Parity Test）**：在 `internal/lens` 新增单测（对齐 `internal/skill` 包的既有单测校验 `skills/cr/SKILL.md` 与 stub 的先例），剥离伴生 `SKILL.md` 的 YAML Frontmatter 后断言其正文与 `docs/agents/architecture-falsification.md` 逐字节相等。
  - 随 `manifest.json` 登记为本仓原创（`MIT`）内置基线快照，受 `cr doctor` 零警告校验。

- **伴生资产交付缺陷修复与二进制内联注入（Companion Asset Delivery Bug Fix）**：
  - 修复既有缺陷：`MaterializeAssets` 虽将 `assetDirs` 传给了 `Runner` `--add-dir`（`ReadOnlyDirs`），但 `BuildLensPrompt`（[internal/reviewer](../../../internal/reviewer)）与 `buildVerificationPrompt`（[internal/verify](../../../internal/verify)）均未在 `<cr_context>` 中为默认 `vendored` 透镜暴露 `asset_dirs`，导致 `codex` 等 Runner 无法得知物化后的 `checklist.md`、`references/` 所在路径。
  - 统一内联注入机制：在 `ResolvedLens` 中新增 `CompanionSkills []CompanionSkill`，自动从嵌入式 `vendoredFS`（或外部 `CompanionDirs`）加载轻量必读伴生原则 `SKILL.md`（`architecture/principle-four-plane-falsification/SKILL.md`、`verification/principle-prove-it-works/SKILL.md`、`simplification/ponytail/SKILL.md`），并在 `BuildLensPrompt` 与 `buildVerificationPrompt` 中渲染于 `</cr_lens_instructions>` 之后、`<cr_execution_override>` 之前的 `<cr_companion_principles>` 块内，实现 0 额外 `read_file` 轮次与 100% 必达交付。

- **专属 `<cr_context>` 载荷**：
  - 注入 `canonical_docs`（含未改动的既有 `ADR` 列表）、`spec_paths`、`trust_boundary`、`commit_log`、依赖清单变更高亮、**变更包导入关系摘要**（供检查依赖 DAG 方向与扇入/扇出，复用轻量导入扫描；在分批模式下同时接收 `<cr_global_change_overview>`）、激活命中的 `architecture_signals`、以及生效的 `rule` / `exemption` **Precedent**。
  - 明确标注本轮新增或修改的设计文档列表，提醒区分“受审提案”与“既有上位 `ADR`”。

- **`Lead Reviewer` 仲裁与防循环权威护栏**：
  - **防循环权威规则**：未在本轮改动的既有 `ADR` / `CODING_STANDARDS.md` / 生效 **Precedent** 具备最高约束力；本轮 Diff **新增或修改的 `Spec` / 设计文档不得作为自身架构漏洞的免责依据**（防止 `Spec` 与 `architecture` 互相豁免）。
  - **三档精准定级**：
    1. **`blocking`**（必须提供 `[P1..P4]` 平面编号 + `Trigger -> State Trace -> Broken Invariant` 具体证伪链）：违背既有 `ADR` / `CODING_STANDARDS.md`、可证伪的数据丢失或静默假绿破洞、并发/崩毁状态不一致、包依赖倒置或循环依赖、明显 $O(N^2)$ 雪崩退化、或关键路径吞掉底层根因。
    2. **高价值 `advisory`**：`1x～10x` 现实峰值下的无推导魔数/容量紧绷（必须附定量算式）、非致命的跨包概念冗余或退化隐患。
    3. **未决架构权衡分叉**：无唯一帕累托最优解的路线选择，显式标明利弊与推荐项，建议 **Author Agent** 通过 `action: "escalate"`（`exit 20`）交人类 `cr resolve` 拍板，禁止模型擅自替人类改路线。

- **与 [Spec 10](../10-tracked-batch-review-for-large-diffs/spec.md) 分批评审的协同**：
  - 中间分批（`phase: "package_batch"`）仅在当前批次文件命中结构信号时激活 `architecture`（接收 `<cr_global_change_overview>`）；
  - 全局收尾批（`phase: "holistic_final"`）自动将 `architecture` 与 `spec` + 跨包 `verification` 一并运行，把守全局跨包依赖与系统不变量终检。

- **离线黄金评测扩展（`cr eval --subset architecture`）**：
  - 在 `internal/eval` 新增 `SubsetArchitecture = "architecture"`，并在 `testdata/eval/` 新增至少 3 个黄金用例：
    - `arch-01-flawed-spec-amnesia-and-avalanche.yaml`（正样本：含“切批重置丢共识 + 布尔失效退回 `base_ref` + 无推导魔数”的设计文档，验证左移检出 `blocking` 与定量 `advisory`）；
    - `arch-02-inverted-dep-and-swallowed-error.yaml`（正样本：底层叶包反向导入顶层包 + 批处理全败吞掉底层根因，验证检出 `blocking`）；
    - `arch-03-immunized-adr-tradeoff.yaml`（负样本：代码与 `ADR` / `Considered Options` 明确声明的合理工程权衡完全一致且未击穿声明前提，断言 `100%` 零误报阻塞且零摇摆挑刺）。
  - `cr eval` 门禁：`architecture` 正样本检出与负样本零阻塞率纳入既有 `MinRecall` / `CleanNegativeZeroBlocking`（`100%`）红线。

## Testing Decisions

- **好测试的核心判准**：
  - 全程零外网、零真实大模型调用，通过确定性单测、顶层 `cli.Execute` + 捕获 `RunRequest` 的 `Runner` 替身验证。
- **核心覆盖场景**：
  1. **`ShouldActivateArchitecture` 信号矩阵单测**：
     - 跳过场景：单文件 5 行局部 Bug 修复、纯测试文件微调、`README.md` 修改 2 行错别字。
     - 激活场景：① 任意非标路径 `rfcs/sync.md` 仅修改 1 行含 `Invariant`/`Decision` 语义的句子（`design_doc_change`）；② 新增包目录或修改 `go.mod` 或跨 `>= 3` 包（`topology_or_manifest_change`）；③ 单文件改 `json:` tag / `interface` / `sync.Mutex`（`contract_or_boundary_change`）；④ 单文件净改 `>= 80` 行生产代码（`substantial_code_rewrite`）；⑤ `always: true` / `enabled: false` 覆盖优先级。
  2. **上下文包、防循环权威、伴生资产交付修复与同源一致回归测试**：
     - 回归测试断言默认 `vendored` 透镜（无 `Command` / `ExternalDir`）在 `BuildLensPrompt`（含 `Orchestrator.StartRound1` 端到端）及 `verification` `Executor.RunVerification` 的 `<cr_context>` 中均显式包含物化后的 `asset_dirs`；
     - 回归测试断言 `BuildLensPrompt` 与 `buildVerificationPrompt` 均将 `CompanionSkills`（来自嵌入式 `vendoredFS` 及外部 `CompanionDirs`）内联渲染至 `<cr_companion_principles>`，且严格位于 `</cr_lens_instructions>` 与 `<cr_execution_override>` 之间；
     - 断言 `architecture` 的 `Prompt` 含 `architecture_signals` 与变更包导入摘要，且 `Lead Reviewer` 提示词明确区分“受审新增/修改 `Spec`”与“既有上位 `ADR`”；
     - 单测验证 `VendoredFS()` 含非空 `architecture/principle-four-plane-falsification/SKILL.md`，剥离 Frontmatter 后正文与 `docs/agents/architecture-falsification.md` 逐字节一致。
  3. **`cr doctor` 与 `cr lens list` 兼容性测试**：
     - 验证新增第 7 路内置 `architecture` 后，`cr doctor --json` 仍保持 `warnings: 0, errors: 0`，`cr lens list --json` 正确展示 `resolved_source: "vendored"` 与 `enabled: true`。
  4. **L4 黄金评测集回归（`cr eval --subset architecture`）**：
     - 验证 `arch-01`、`arch-02`、`arch-03` 可完整加载并在脚本化替身与按需实机评测下准确计算红线指标。

## Out of Scope

- 为判断“是否激活 `architecture`”而额外发起前置 LLM 分类请求（违背确定性 `< 5ms` 延迟与可测试性原则）。
- 在 `cr` 内置全语言 LSP / 完整 AST 跨文件类型解析器（依赖方向与导入摘要仅采用轻量词法/标准 `go/parser` 导入扫描）。
- 自动在业务仓库生成或改写 `docs/adr/`（严格遵守 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md) 物理零写入不变量）。

## Further Notes

- 对应并落实 [docs/agents/architecture-falsification.md](../../agents/architecture-falsification.md) 与 `CODING_STANDARDS.md §1.4`。
- 实施时需同步更新 `docs/protocol-and-config-schema.md`（登记 `architecture` 内置透镜、`SubsetArchitecture` 与 `architecture_signals`）。

## Design Self-Grilling Receipt（四平面自证伪回执）

- **[P1 概念与边界]**：零新增 `config.yaml` 配置键，直接复用现有 `LensConfig` 与 `2×2` 模型；修正“按固定目录 `docs/specs/**` 触发”的静默假设，收敛为目录无关四信号确定性激活器。
- **[P2 不变量与状态演进]**：封堵 2 处逃逸——① 原提案“设计文档改 `>= 15` 行才激活”会漏掉 `ADR`/`RFC` 仅改 1～3 行核心不变量的场景，改为语义标记命中即激活；② 增设 `Lead Reviewer` **防循环权威护栏**，阻止本轮修改的 `Spec` 自我豁免 `architecture` 发现。
- **[P3 规模算账与最坏退化]**：`DefaultConcurrency = 4` 下 7 路透镜最多 `4 + 3` 落在 **2 个并发波次（`<= 8`）**内，墙钟耗时与现状基本持平；激活器纯内存扫描 `< 5ms`，零额外 LLM 成本；对 `principle-four-plane-falsification/SKILL.md` 走 `--add-dir` 懒加载（正文与 `docs/agents/architecture-falsification.md` 单测锁定同源防漂移）不撑爆 `stdin`。
- **[P4 故障隔离与可诊断性]**：显式记录 `architecture_signals` 与跳过原因 `no_architectural_signals`，确保每一次激活或跳过都可一步排查。
- **已免疫显式权衡（Fixed Point）**：选择**确定性信号启发式**而非前置 LLM 意图分类（见 `Out of Scope`），以接受极少量边缘启发式漏/误触发换取零额外延迟、离线可测与 100% 可解释性。
