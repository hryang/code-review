# 02: 原版 SOTA Skill 透镜挂载、Lead Reviewer 仲裁与只读 Runner

**Status:** ready-for-agent

## Problem Statement

在结合多流派评审能力并与 **Author Agent** 多轮交互时，评审执行层面临四项核心矛盾：
1. **重复造轮子劣化 vs. 原版交互式 Skill 水土不服**：开源社区已有大量经过实战打磨的顶尖评审 Skill（如双轴规范与异味审查、生产级故障排查、验证与去冗余），若从零自行缩写一套内置提示词极易丢失细节且无法白拿社区持续迭代；但原版 `SKILL.md` 往往面向人类交互式对话编写（找不到基准或规格就停下反问用户、自行执行 `git diff` 漏掉未追踪新文件、内部套娃派生多层子进程、输出自由格式 Markdown），直接裸跑会在自动化闭环中挂起或失控。
2. **单一上下文稀释 vs. 多智能体对话打架**：将多维审查塞进同一上下文会导致视角互相掩盖；但若让多个外部 Skill 各自与 **Author Agent** 多轮争辩，又会出现跨流派指令冲突与上下文碎片化。
3. **裸 Diff 幻觉误报 vs. 工作区篡改风险**：只看局部 Diff 片段容易产生跨文件误报，而放开智能体 CLI 写权限又可能意外改坏本地业务代码。
4. **裸机冷启动依赖 vs. 同源模型盲区**：新环境未必预装了第三方 Skill，同时若评审方与编码方绑定同一模型往往共享盲区，而自建直连 API 工具循环又迫使开发者重复配置多套密钥。

## Solution

构建“**默认内置静态去壳 `vendored` 快照 + 正交 `skill` / `command` 显式挂载（含非交互只读信封） + 有状态 `Lead Reviewer` 结构化归一化与本仓优先仲裁 + 可插拔本机无头只读 Agent CLI `Runner`**”体系：
- **Review Lens** 默认运行二进制内置的构建期静态去壳锁定版开源快照（运行期全程零联网，避免误撞宿主 `~/.agents/skills/` 中的交互式同名技能）；通过 `<CR_HOME>/lenses/<id>.md` 或正交的 `skill`（指令源）/ `command`（执行器进程）按需显式挂载外部 `SKILL.md`（含路径）或原生/自定义 CLI 评审命令，并提供 `cr lens list` 透明检视 `resolved_source` 与外部兼容性体检提示。
- 由 `cr` 顶层引擎统一预编译结构化 `<cr_context>` 与窄作用域 `<cr_test_topology>` 上下文包，并通过 `Runner` 的 `--add-dir`（`ReadOnlyDirs`）将透镜附属 `references/` 知识树、伴生原则目录与快照补丁以只读方式挂载，避免撑爆 `stdin`；针对外部未去壳 `SKILL.md` 额外包裹**非交互只读覆盖信封**（支持 `axis_focus` 子轴约束、禁止反问用户、禁止写文件、压平嵌套子进程派生），**不向透镜强加 JSON Schema**，让各透镜以原生自由 Markdown 发挥完整多步代码探查与推理实力。
- 由有状态的 **Lead Reviewer** 统一消费各透镜原生 Markdown 报告，结合本仓显式规范与匹配的 **Precedent**，按“**本仓显式规范与 Precedent > Spec 需求规格 > 通用最佳实践与异味基线**”消解冲突、去重分级，归一化为携带确凿源码证据（`evidence`）的严格 `Finding` JSON，并通过 `agy` / `codex` 只读 `Runner`（支持异构模型路由）主导第 2..N 轮收敛。

## User Stories

1. 作为人类开发者，我希望无需改写一行内容，就能让 `cr` 直接将我通过 `npx skills add/update` 安装在本机 `.agents/skills/`（或项目 `.agents/skills/`）中的原版外部 SOTA `SKILL.md`（及其同目录附属引用文件）挂载为 **Review Lens**，以便零损耗继承社区顶尖评审能力与后续更新。
2. 作为人类开发者，我希望每个 **Review Lens** 都严格遵循 `1 Lens = 1 单一原版上游 SOTA Skill`（零跨仓缝合），且在全新裸机上开箱内置经过评测锁定的互补开源 SOTA 快照阵容（常驻 `spec` 与 `standards` 双轴、`correctness`、`simplification`、`verification`，外加按敏感路径或配置激活的 `security`），以便既有清晰的 `.agents/skills/<name>/` 1:1 目录覆盖语义又零前置配置可用。
3. 作为人类开发者，我希望内置于 `cr` 二进制的上游开源 Skill 快照仅在 `cr` 自身构建发版期同步（锁定精确上游提交哈希、保留开源许可证署名并通过离线黄金评测集门禁验证），运行期 `cr` 绝不隐式联网下载外部提示词，以便杜绝运行时网络依赖与上游突发变更导致的线上质量漂移。
4. 作为人类开发者，我希望默认不配置 `skill` 时始终使用二进制内置的静态去壳快照（避免与本机交互式同名技能误撞），需要切回内置版时只需移除配置中的 `skill:` 字段即可恢复稳定评审表现。
5. 作为人类开发者，我希望运行 `cr lens list`（支持可读文本与 `--json`）能清楚看到当前仓库将激活哪些 **Review Lens**、适用路径范围、绑定的 `Runner`/模型、每个透镜实际命中的来源层级（业务仓定制、本机外部 `.agents/skills/` 或内置静态去壳快照）以及外部未去壳 Skill 的静态兼容性体检告警，以便排查配置一目了然。
6. 作为人类开发者，我希望能在配置中将 `codex review` 等原生只读 CLI 评审子命令也直接挂载为一路 **Review Lens**，将其原生评审文本交由 **Lead Reviewer** 一并汇总仲裁，以便充分利用各编码工具自带的专用审查能力。
7. 作为 **Author Agent**，我希望当被挂载的原版外部 `SKILL.md` 内部含有“未指定基准则询问用户”、“找不到规格则询问用户”或“自行调用 `git diff` / 私有辅助脚本”等交互式外壳指令时，`cr` 的外层非交互覆盖信封能自动预喂入当前会话的 `<cr_context>` 快照补丁、变更清单与规格定位结论并禁止任何反问，以便无头运行永不挂起且完整覆盖未追踪新文件。
8. 作为人类开发者，我希望当被挂载的原版外部 `SKILL.md` 属于内部会要求派生多个子智能体或多模型并发广播的编排型 Skill 时，执行信封明确约束其在当前隔离进程内直接依据审查准则产出报告（并支持 `axis_focus` 聚焦单一子轴）、禁止套娃派生嵌套子进程，以便防止多透镜并发时产生失控的进程裂变。
9. 作为 **Author Agent**，我希望 `cr` 先执行四级全仓广谱规格嗅探（显式 `--spec`/配置 → 当轮随改设计文档 → 全仓任意目录 `*.md` 按文件名/Frontmatter/H1 匹配分支或提交引用）；仅当确无任何规格源时跳过 `spec` **Review Lens**，并在终端摘要与 `--json` 的 `warnings` 中显式输出 `spec_source_not_found` 告警及 `--spec` / `/to-spec` 补齐引导，绝不静默跳过或看代码反推假规格。
10. 作为人类开发者，我希望每个挂载外部 `SKILL.md` 的 **Review Lens** 无需被强加严格的 JSON Schema 输出约束，而是自由完成多步只读代码库探查（查阅上下游调用方、类型定义与测试文件）并按该 Skill 原生报告结构输出深度分析，以便彻底避免格式冲突压制大模型推理深度。
11. 作为人类开发者，我希望所有静态 **Review Lens** 与 **Lead Reviewer** 子进程在原业务仓库严格执行只读沙箱策略（严禁写入、删除或暂存开发者真实工作区任何文件），且主动屏蔽宿主无关斜杠命令的自动展开干扰，以便确保真实工作区 100% 零篡改且透镜边界纯净。
12. 作为人类开发者，我希望在 `~/.cr/lenses/`（或通过 `cr --config <path>` 显式指定的配置文件中）仍能用带 YAML Frontmatter（名称、支持 `**` 的适用文件路径 Glob、启用开关、指定挂载外部 `skill` 名称或内联清单、专属 `Runner`/模型）的 Markdown 文件新增或覆盖领域专属 **Review Lens**，且仅当变更触及匹配路径时按需激活，以便低成本扩展业务模块规则。
13. 作为 **Lead Reviewer**，我希望吃进各激活 **Review Lens** 的原生自由格式报告以及仓库规范文档和匹配 **Precedent** 后，统一将其归一化为符合 `cr` 严格 JSON Schema 的结构化 **Finding** 列表，并强制每条 **Finding** 携带非空的源码位置或调用链证据引用（`evidence`），以便剔除无代码事实支撑的臆测意见并可靠驱动多轮状态机。
14. 作为 **Lead Reviewer**，我希望严格执行“本仓显式规范与匹配的 **Precedent** > `Spec` 需求规格 > 通用最佳实践与异味基线”的冲突消解铁律，当外部 SOTA Skill 报出的通用意见与本仓 `ADR` 或 `exemption` **Precedent** 抵触时果断压制剔除并记录判例命中，以便外部通用流派在进入本仓后自动服从本仓领域认知。
15. 作为 **Author Agent**，我希望多个 **Review Lens** 针对同一代码根因提出的重叠意见被 **Lead Reviewer** 合并为单条 **Finding**（同时保留所有命中透镜标签），且无本仓成文规范/`ADR`/**Precedent**/`Spec` 背书的通用异味建议一律归为 `advisory`，以便只聚焦真正必须闭环的硬阻塞问题。
16. 作为 **Lead Reviewer**，我希望在第 2..N 轮增量复核与重度改写终审中，基于会话恢复上下文（及结构化未决账本、`Round Delta Diff` 与最新 `Net Diff`）核实 **Author Agent** 的 `fix` 修改、验证输出或 **Rebuttal** 依据，无需在每一轮重复重跑全部外部重型 **Review Lens**，以便兼顾 5+ 轮收敛速度与准确性。
17. 作为人类开发者，我希望零额外 API Key 配置即可直接复用本机已登录的 `agy` 与 `codex` CLI 作为 `Runner`，并支持在配置中为不同 **Review Lens** 与 **Lead Reviewer** 分别指定异构 `Runner` 或模型，以便打破同源模型盲区。
18. 作为人类开发者，我希望所有发往外部 `Runner` 的提示词、原版 `SKILL.md` 内容与大体积 Diff 一律通过 `stdin` 管道或会话只读文件传递（绝不拼入 `argv`），且子进程按独立进程组管理并在超时或中断时整树级联清理，以便杜绝参数超限崩溃与后台孤儿进程残留。
19. 作为人类开发者，我希望并发运行的多个 **Review Lens** 中若有单个非全部透镜超时或异常退出，系统记录 `warnings` 降级提示并用其余成功透镜继续交给 **Lead Reviewer** 完成仲裁；仅当所有激活透镜均失败或 **Lead Reviewer** 结构化校验（含一次自动格式修正重试）失败时才以退出码 `1` 终止，以便兼顾韧性与质量底线。
20. 作为人类开发者，我希望实证类 `verification` **Review Lens**（挂载 `backnotprop/pstack` 的 `interrogate` 与伴生原则 `principle-prove-it-works`）在由当轮快照 `TreeSHA` 派生的一次性 `/tmp` 隔离无网沙箱副本中运行——结合 `cr` 预编译注入的窄作用域受影响测试拓扑，亲自编译受影响模块、运行窄单测、审计假断言并临时编写对抗性最小复现探针来“动手证伪”可疑边界问题（仅真实运行失败堆栈得以存活），单轮结束后自动销毁临时副本，以便在不触碰我真实工作区一分一毫的前提下消除纯静态看代码的盲区。
21. 作为人类开发者，我希望当被审项目依赖无法在本地无网沙箱拉起的外部重型基础设施时，`verification` **Review Lens** 能优雅降级标记 `env_unavailable` 而非误报业务代码缺陷，同时支持通过 `cr start --no-exec-verify` 在超大型编译项目中显式跳过动手实证透镜，以便兼顾实证深度与各类工程环境的适配性。

## Implementation Decisions

- **`Review Lens` 严格 1:1 上游基线与三级零联网挂载契约**：
  - 严守 `1 Review Lens = 1 单一原版上游 Skill` 映射（禁止跨仓库缝合多个 Skill 为混合透镜；支持单 Skill 按 `axis_focus` 子轴挂载，以及同仓伴生原则只读协同挂载），随二进制内置的构建期静态去壳锁定基线包括 5 路默认常驻透镜与 1 路敏感路径按需透镜：`spec`（`mattpocock/skills:code-review` Spec 子轴，MIT）、`standards`（`mattpocock/skills:code-review` Standards 子轴，MIT）、`correctness`（`garrytan/gstack:review`，MIT）、`simplification`（`DietrichGebert/ponytail:ponytail-review` + 伴生 `ponytail` YAGNI 阶梯，MIT）、`verification`（`backnotprop/pstack:interrogate` + 伴生原则 `principle-prove-it-works`，MIT，支持 `--no-exec-verify` 跳过）以及 `security`（`getsentry/skills:security-review`，Apache-2.0，默认匹配鉴权/接口/存储/密钥/依赖等敏感路径激活，可配置常驻）。各透镜逐镜的去壳边界、专属 `<cr_context>` 载荷、`<cr_test_topology>` 预编译与定级映射矩阵由 **Spec 05** 完整定义。
  - 支持三类透镜载体：① 标准 `SKILL.md` 目录挂载（通过 `Runner` 的 `--add-dir` 只读挂载主目录、附属 `references/` 或 `checklist.md` 及伴生原则目录，供按需懒加载查阅而不撑爆 `stdin`）；② 仓内/全局声明式 Markdown 透镜（Frontmatter + 正文审查清单，或通过 `skill: <name>` 1:1 引用外部 Skill 并附加路径 `paths` Glob、沙箱执行模式、`axis_focus` 与 `runner`/`model` 路由）；③ 原生只读评审命令挂载（如 `codex review`）。
  - **默认 `vendored` 与正交 `skill` / `command` 解析（无冗余 `source` 字段）**：
    - `command` 未配 & `skill` 未配（默认）：若 `<CR_HOME>/lenses/<id>.md` 存在则加载它，否则直接使用内置静态去壳 `vendored` 快照（绝不隐式探测 `.agents/skills/`）；
    - `command` 未配 & `skill` 显式配置（技能名或文件/目录路径）：按 `<repo>/.agents/skills/<name>/SKILL.md` → `~/.agents/skills/<name>/SKILL.md` 或直接路径查找并由 `runner` 执行，缺失时报错返回退出码 `1`；
    - `command` 显式配置 & `skill` 未配：作为独立原生只读审查命令直接执行（如 `["codex", "review"]`），`stdin` 仅传 `<cr_context>`；
    - `command` 显式配置 & `skill` 显式配置：加载指定外部 `SKILL.md` 拼入 `<cr_lens_instructions>`（并在 `<cr_context>` 附带 `skill_dir` 与 `companion_dirs`），经 `stdin` 传给自定义 `command` 执行。
  - 构建期 Vendored 快照管理：仓库维护上游来源清单（记录开源仓库地址、锁定提交哈希与许可证信息），仅在 `cr` 开发发版期同步更新、完成静态去壳留核并通过离线黄金评测门禁验证；运行期不设任何联网同步子命令。
  - `cr lens list` 子命令：支持默认表格与 `--json` 输出，展示当前仓库解析出的全部 **Review Lens**、启用状态、路径 Glob、目标 `Runner`/模型、实际解析命中的具体来源与上游快照标识，以及针对未去壳外部 `SKILL.md` 的静态兼容性体检告警。
- **非交互只读执行信封与 `--add-dir` 只读挂载契约**：
  - 在将透镜内容送入 `Runner` 标准输入时，统一前置装配结构化 `<cr_context>` 执行信封，明确覆写四项运行时约束：① 直接给定已解析的基准引用、会话内只读快照补丁路径、`<cr_diff_manifest>` 变更域与文件清单、专属知识包及四级全仓广谱嗅探定位的 `Spec` 路径（无规格源时跳过 `spec` 透镜，并在会话 `warnings` 中记录 `spec_source_not_found` 及 `--spec` / `/to-spec` 补齐引导，严禁从待审 Diff 逆向编造假规格）；② 声明当前为自动化无头评审透镜，禁止向用户发起任何反问或等待确认；③ 严禁修改、创建或暂存真实业务工作区文件，鼓励使用只读文件读取与搜索工具探查上下游调用链与 `--add-dir` 挂载的参考文档树；④ 要求在当前隔离进程内直接完成分析并输出完整 Markdown 报告（必要时按 `axis_focus` 聚焦单一子轴），禁止套娃调用宿主子智能体派生工具。
  - 透镜执行层**不启用** `--json-schema` / `--output-schema` 强制约束，直接采集其最终 Markdown 报告原文交付 **Lead Reviewer**。
- **并发调度与部分失败降级策略**：
  - 首轮按可配置并发度（默认 `7`，与 7 路内置透镜数目一致）并行调度所有激活且匹配当前变更文件路径 Glob 的 **Review Lens**，每路拥有独立超时预算（默认 `300s`）与独立进程组。
  - **内置异构模型与 `Runner` 感知默认值（统一由 `config.ReconcileRunnerModel` 收敛）**：默认 `agy` `Runner` 下，**Lead Reviewer** 内置默认 `gemini-4-carbon-high` + `600s` 超时（覆盖首轮 7 镜汇总仲裁、第 2..N 轮无透镜单兵修复/测试/反驳深审与 Schema 重试），`architecture` **Review Lens** 内置默认 `gemini-4-carbon-high` + `600s` 超时（按结构信号按需激活，适配四平面深层反例证伪），其余 6 路内置与自定义 `agy` 技能 **Review Lens** 内置默认 `gemini-helium-high` + `300s` 超时；在 `config.yaml`、`<CR_HOME>/lenses/<id>.md` Frontmatter 或 `cr learn --runner` 中切换至非 `agy` `Runner`（或为透镜配置 `command` 原生命令）且未显式指定 `model` 时，自动清空继承的模型为 `""`；若在 `config.yaml` 或 `<CR_HOME>/lenses/<id>.md` Frontmatter 中显式设置 `model: ""`，一律保留为 `""` 以沿用宿主 `Runner` CLI 默认模型。
  - 只要至少 1 路激活透镜成功返回非空评审报告，个别超时或非零退出的透镜记入会话 `warnings`；若所有激活透镜均失败则立即返回退出码 `1`。
- **`Lead Reviewer` 结构化归一化、优先级仲裁与多轮复核契约**：
  - **Lead Reviewer** 始终开启严格 JSON Schema 输出校验（格式损坏时允许最多 1 次带校验错误信息的自动重试；仍失败则返回退出码 `1`）。
  - 首轮输入聚合：所有成功 **Review Lens** 的原生报告（标注各自来源透镜名）、本仓规范层文档摘要、匹配当前变更路径的 `rule` 与 `exemption` **Precedent** 以及快照 `Net Diff`。
  - 仲裁与证据硬规则：
    1. **优先级铁律**：本仓显式规范/`ADR` 与生效 **Precedent** **>** `Spec` 需求规格 **>** 外部通用透镜建议与异味基线；被 `exemption` **Precedent** 豁免的外部透镜意见必须剔除并在输出元数据中登记命中的判例标识；
    2. **强制代码证据（`evidence`）**：输出的每条 **Finding** 必须包含非空的源码位置、符号契约或调用链证据引用；外部透镜报告中缺乏代码事实支撑的泛泛猜测不得转入 `blocking`；
    3. **去重与分级**：指向同一根因的多透镜意见合并为单条 **Finding** 并聚合 `lenses` 标签；无本仓规范/`ADR`/**Precedent**/`Spec` 支撑的通用代码异味或风格建议一律核定为 `advisory`，逻辑/行为缺陷与测试缺失类 `blocking` 项自动标记 `requires_verification: true`；
    4. **高价值 `advisory` 准入与反噪音丢弃规则（无数量上限、全轮次统一适用）**：无论是首轮 `cr start` 还是第 2..N 轮 `cr reply`，不设硬性 `advisory` 数量上限，所有候选 `advisory` 必须至少命中三项正向准入条件之一——① **真实边界/跨平台语义风险**（特殊输入如 `NaN`/超大值/空值或跨架构差异引发非预期行为）；② **实质性重复逻辑或不可达死代码**（可直调标准库或既有函数消除的非琐碎重复或 100% 不可达分支）；③ **明显的模块职责错位或测试接缝不一致**（与同包既有架构模式明显割裂且能以小改动直接归位）；同时命中以下任一负面特征的碎念必须由 **Lead Reviewer** 静默丢弃、严禁输出：① 纯远期假设或预防性点评（承认当前写法成立、仅以“未来继续扩散再考虑”为由）；② 微小兼容转发包装、既有内部函数参数组织或纯主观命名/语法糖品味；③ 与本轮合理工程折中左右互搏的摇摆建议；④ 无法指出具体风险触发条件或实质精简收益的泛泛而谈。
  - 第 2..N 轮增量复核与重度改写终审：由有状态的 **Lead Reviewer**（优先利用底层 `Runner` 会话恢复标识，同时携带完整结构化未决账本、`Round Delta Diff` 与最新 `Net Diff`）直接完成，不在第 2..N 轮重复拉起全部外部重型 **Review Lens**。
- **双模安全沙箱与隔离快照实证（Empirical Verification Sandbox）契约**：
  - `Runner` 支持两种工作区沙箱级别：**原仓库严格只读级（`repo-read-only`）**（用于所有静态 **Review Lens** 与 **Lead Reviewer**）与**临时快照副本隔离可写级（`ephemeral-worktree-exec`）**（专用于 `verification` 实证透镜）。
  - `ephemeral-worktree-exec` 执行流程：从当轮已捕获的快照 `TreeSHA` 将代码树导出至系统临时目录下的会话专属一次性目录（按需对原仓库被忽略的本地只读依赖目录建立只读引用并复用本机语言构建缓存）；将子进程的工作目录绑定至该临时目录，开启操作系统无外网且仅该临时目录可写的沙箱策略（如 `codex exec -C <tmp_dir> -s workspace-write` 或绑定临时工作区的 `agy --sandbox`），赋予独立超时预算（默认 `300s`），允许编译受影响包、执行测试及编写临时证伪探针；若因缺失外部服务无法执行则输出 `env_unavailable` 优雅降级说明；调用结束后在 `defer` 中彻底销毁该临时副本目录。
  - 支持两种输出模式请求：**原生文本报告模式**（供 **Review Lens** 使用）与**严格 JSON Schema 模式**（供 **Lead Reviewer** 使用）。
  - 支持 `ReadOnlyDirs` 参数：在 `agy` 与 `codex` 驱动层映射为只读 `--add-dir` 挂载列表，确保透镜可按需懒加载读取 `checklist.md`、`references/**` 与伴生原则文件。
  - `agy` 与 `codex` 驱动均禁用无关斜杠命令干扰、通过标准输入传提示词、提取会话标识支持 **Lead Reviewer** 跨轮恢复，并为全部外部子进程启用独立进程组在超时或取消时整树级联回收。

## Testing Decisions

- **好测试的核心判准**：
  - 验证真实的外部目录三级解析行为、`cr lens list` 可观测输出、原生 Markdown 报告经 **Lead Reviewer** 归一化仲裁后的 `cr start/reply` 最终表现，以及子进程管道与只读沙箱安全性，不耦合具体提示词文案细节。
- **被测模块与双测试接缝**：
  1. **主测试接缝（Primary Seam —— CLI 入口 + 确定性 `Runner` 替身）**：
     - 在真实临时 Git 仓库与隔离的临时 `HOME` / `CR_HOME`（模拟 `~/.agents/skills/` 与 `~/.cr/lenses/`）上端到端验证：① 默认配置下即使 `~/.agents/skills/` 与 `<repo>/.agents/skills/` 存在同名技能，全部内置透镜仍锁定 `vendored` 且零警告；显式配置 `skill:` 后按仓库 > 用户主目录优先级挂载并打包附属/伴生目录；显式配置 `command:` + `skill:` 时同时保留 `Command` 与 `SkillContent`；缺失显式 `skill:` 时报错退出 `1`；`cr lens list --json` 精确反映每一层 `resolved_source`；② 传给透镜 `Runner` 请求的输入中已注入快照补丁、无 Spec 跳过/有 Spec 路径及非交互只读信封，且未附加 JSON Schema 紧身衣；③ 透镜替身返回自由格式 Markdown 报告（含与本仓 `exemption` **Precedent** 冲突的挑刺及跨透镜重复项），**Lead Reviewer** 替身归一化输出结构化结果后，`cr start --json` 准确产出带多来源标签与 `evidence` 的 **Finding** 并记录判例压制命中；④ 单透镜超时降级 `warnings` 与全败退出码 `1`。
  2. **子进程适配接缝（Adapter Seam —— `Runner` 外部进程驱动边界）**：
     - **离线伪 CLI 进程契约测试（默认必跑）**：同时覆盖“原生 Markdown 文本输出模式（透镜）”与“严格 JSON Schema + 一次重试模式（主审）”、`512 KB` 大载荷经 `stdin` 无损传输且不在 `argv` 出现、以及超时按进程组级联清理孙进程。
     - **真机异构只读冒烟测试（`live_runner` 构建标签按需运行）**：使用本机真实 `agy` 与 `codex` 直接挂载一份真实外部 `SKILL.md` 对微型测试仓库执行初审与次轮复核，验证不发生交互挂起、工作区零文件被改写且最终产出的结构化 **Finding** 合法闭环。
- **既有测试先例（Prior Art）**：
  - 复用 **Spec 01** 的临时 Git 仓库 + 顶层 CLI 驱动夹具，并结合临时 `HOME` 目录模拟 `.agents/skills/` 生态挂载。

## Out of Scope

- **Review Session** 快照算法与多轮前后置硬护栏状态机本身（已由 **Spec 01** 定义）。
- 6 路内置 SOTA **Review Lens** 各自的去壳留核边界、专属 `<cr_context>` 知识包、`<cr_test_topology>` 窄测试拓扑预编译与逐镜定级仲裁矩阵（归属 **Spec 05**）。
- `cr resolve` 人工裁决与 `cr learn`（兼容别名 `cr precedent`）判例审批（已由 **Spec 03** 与 **Spec 08** 定义），以及本地双流遥测 `events.jsonl` / `outcomes.jsonl` 与 `cr stats`（已由 **Spec 06** 定义）。
- 运行期联网下载或更新第三方 Skill 的包管理命令（明确不设运行时 `cr lens sync`，外部安装升级复用标准 `npx skills` 生态）。
- `cr skill setup|remove` 宿主 Stub 安装与离线黄金评测跑分套件（归属 **Spec 04**）。

## Further Notes

- 本规格直接落实 [ADR-0009](../../adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md)、[ADR-0005](../../adr/0005-agent-cli-runners-over-direct-llm-sdks.md) 与 [ADR-0007](../../adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md)，并与 [Spec 05](../05-builtin-sota-lens-contracts/spec.md) 配套组成完整的多透镜执行层设计。
- 随二进制内置的所有上游开源 `SKILL.md` 快照必须在仓库内置目录中完整保留各自上游项目的原始版权声明、许可证文件与来源 Commit 记录。
