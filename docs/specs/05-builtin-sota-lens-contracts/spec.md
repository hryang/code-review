# 05: 内置 SOTA 透镜去壳适配、专属上下文包与测试拓扑协同契约

**Status:** ready-for-agent

> **Refined by [Spec 22](../22-reasoning-tiering-compiled-packing-and-evidence-normalization/spec.md)：** 内置 `simplification` 与伴生 `ponytail` 快照进一步删除读 `Spec`/`Out of Scope`、工具读伴生文件及跨文件调用方排查条款，并新增导出符号/外部调用指针防死代码误报护栏；`standards` 收口为成文规范与 `rule` **Precedent** 合规审计（零规范仓在 `simplification` 启用时以 `no_documented_standards` 跳过）；`simplification` 四类 `resolved_source` 分流 `DisableTools`/`EffortNone`，`standards`/`simplification`/`spec`/`architecture` 等内部 `ReasoningEffort` 按 Spec 22 三级认识论调度表执行。

## Problem Statement

在将开源社区顶尖的交互式 `SKILL.md` 纳入 `cr` 多轮评审引擎时，若直接“剥离外壳后裸扔代码仓库目录”，会引发三类系统性失效：
1. **交互式外壳水土不服**：原版上游 `SKILL.md` 默认面向人类聊天框裸调编写——依赖本机私有辅助脚本（如 `gstack-diff-scope` 或特定运行时）、找不到基准或规格就通过交互提问挂起等待用户、在内部套娃派生多层子进程或跨模型广播、甚至自带原地改写代码文件（`AUTO-FIX` 或 `Edit`）的出口动作，直接裸跑会在无头自动化闭环中报错、挂死或污染工作区。
2. **仅挂载原始代码仓库的输入盲区**：没有任何一路 **Review Lens** 只靠逛代码目录就能高质量完成审查。缺少 `cr` 预编译的快照补丁会漏掉未追踪新文件；缺少行级焦点区间会对同文件未改动历史老代码乱提重构；缺少本仓规范、Linter 清单与命中的 **Precedent** 会导致人肉格式化噪音或漏查模块级红线；缺少项目形态与信任边界摘要会把本地 CLI 工具的合法参数误报为公网远程注入；缺少受影响测试拓扑会让实证透镜在无外网隔离副本中盲跑全仓慢测试而超时。
3. **规格文档寻址僵化与“逆向编造假规格”陷阱**：真实业务仓库的设计文档常散落在非固定目录（如 `rfcs/`、模块子目录或随当前分支一并修改），死绑 `docs/specs/` 会频繁漏检；但若在无文档时让无头评审子进程看着待审 Diff 自动反推一份“需求规格”，又会把代码里的缺陷或漏实现合理化成需求，彻底丧失独立核验意义。

## Solution

构建“**构建期静态去壳留核（Shell-Stripped Vendoring） + `cr` 顶层确定性上下文包（`<cr_context>`）与窄作用域测试拓扑（`<cr_test_topology>`）预编译 + `--add-dir` 附属知识树懒加载挂载 + 逐镜定级仲裁矩阵 + 外部原版 Skill 双轨兼容体检**”协同体系：
- 由 `cr` 顶层引擎统一用确定性机制接管原版 Skill 的四类外壳职责（私有 Diff/范围脚本、环境前置检查与附属文档寻址、嵌套子进程/多模型编排、原地写文件与交互反问），让内置锁定快照 100% 保留上游核心审查准则与参考手册、零废操作运行。
- 在启动每路 **Review Lens** 前，按其维度职责分别装配专属 `<cr_context>` 知识包（及供 `verification` 使用的 `<cr_test_topology>` 窄测试目标映射），并通过 `Runner` 的 `--add-dir`（`ReadOnlyDirs`）只读挂载 `checklist.md`、`references/**` 与伴生原则目录。
- 将 `spec` 寻址升级为**四级全仓广谱嗅探**，确无规格源时跳过 `spec` 透镜并显式发出 `spec_source_not_found` 告警（附 `--spec` 与 `/to-spec` 补齐引导），严禁逆向编造假规格。
- 对本机 `.agents/skills/` 直挂的未去壳原版外部 `SKILL.md`，提供运行期覆盖信封、`axis_focus` 子轴约束与 `cr lens list` 静态兼容性体检告警。

## User Stories

1. 作为人类开发者，我希望 `cr` 内置的 6 路 SOTA **Review Lens** 在构建期完成静态去壳留核，完整保留各上游项目的核心审查准则、清单与参考手册而不触发缺失私有脚本（如 `gstack-diff-scope`）导致的报错重试。
2. 作为人类开发者，我希望 `cr` 在拉起任何 **Review Lens** 前统一生成含未追踪新文件的当轮快照补丁与 `<cr_diff_manifest>`（变更文件树、`A/M/D/R` 状态、增删行数、变更行区间及变更域标签），彻底替代各原版 Skill 自带的 Diff 与范围分类脚本。
3. 作为人类开发者，我希望原本在 Skill 内部执行的多子进程拆分或多模型广播编排全部提升至 `cr` 顶层 `Runner` 并发池统一调度（单路独立超时与进程组回收），杜绝嵌套子进程裂变。
4. 作为人类开发者，我希望所有原本包含原地改写代码（如 `AUTO-FIX` 或重构编辑工具）或交互反问菜单的指令都被替换为“只读诊断报告 + 交由 **Author Agent** 修复或触发 **Escalation**”的状态机出口，确保真实业务工作区零污染且无头运行永不挂起。
5. 作为 **Author Agent**，我希望 `spec` **Review Lens** 采用四级全仓广谱嗅探自动定位需求规格（无论它存放在 `docs/specs/`、`rfcs/`、模块子目录还是随当前分支一并修改），并在摘要中回显命中的 `resolved_spec_path`，以便非标准目录结构的仓库也能开箱对齐需求。
6. 作为人类开发者，我希望当全仓四级嗅探均未找到任何规格文档时，`cr` **绝不**看着待审 Diff 自动逆向编造一份假规格，而是跳过 `spec` **Review Lens** 并在终端与 `--json` 的 `warnings` 中醒目输出 `spec_source_not_found` 告警，指导我通过 `--spec <path>` 指定既有文档或先在宿主会话运行 `/to-spec` 落盘规格。
7. 作为人类开发者，我希望 `spec` **Review Lens** 的每一条发现都必须引用规格原文段落，且 **Lead Reviewer** 仅将有原文支撑的漏实现、语义偏离或违背 `Out of Scope`/公开契约的范围蔓延核定为 `blocking`，不把必要的内部私有辅助函数误判为范围蔓延。
8. 作为人类开发者，我希望 `standards` **Review Lens** 在拿到代码仓与快照补丁的同时，自动收到 `cr` 预扫描定位的本仓规范清单、命中变更路径的 `rule` 与 `exemption` **Precedent** 以及仓内已检出的 Linter/Formatter 配置清单，以便优先执行本仓红线且跳过自动化工具已管辖的格式琐事。
9. 作为 **Author Agent**，我希望 `standards` **Review Lens** 完整继承 12 类 Fowler 代码异味基线与“本仓规范压倒基线”铁律，且 **Lead Reviewer** 将纯通用异味（无本仓成文规范/`GLOSSARY`/`ADR`/`rule` **Precedent** 背书）一律定为 `advisory`，避免主观风格偏好阻塞放行。
10. 作为人类开发者，我希望 `correctness` **Review Lens** 通过 `--add-dir` 只读挂载 `gstack/review/checklist.md` 并接收分支提交摘要、已定位 `Spec` 路径（若有）及命中路径的 `rule` **Precedent**，以便结合改动意图与本仓历史教训排查生产级逻辑、并发与测试缺口。
11. 作为 **Author Agent**，我希望 `simplification` **Review Lens**（挂载 `DietrichGebert/ponytail` 的 `ponytail-review` 与伴生 `ponytail` YAGNI 阶梯）接收精确到行号的本轮变更区间（`focus_ranges`）、本仓编码规范、已定位 `Spec` 路径（若有）与依赖清单变更高亮（`go.mod` / `package.json` / `Cargo.toml` 等），锁定务实 `full` 档位全栈审视前后端过度工程（优先复用仓内既有实现、后端语言标准库与前端原生 HTML/CSS/Web API，严守“Lazy, Not Sloppy”保护区不削减输入校验、错误处理、安全与无障碍），不得质疑 `Spec` 已明确要求的功能，产出 Delete-and-Simplify 清单默认定为 `advisory`（触犯本仓标准库/依赖红线或 `Spec` 的 `Out of Scope` 时升为 `blocking`）。
12. 作为人类开发者，我希望 `security` **Review Lens** 在变更触及敏感路径或依赖清单时自动激活（亦支持配置常驻），并通过 `--add-dir` 只读挂载完整 `references/**` 目录树供模型按变更语言懒加载查阅，既零损耗保留安全手册又不撑爆 `stdin`。
13. 作为人类开发者，我希望 `security` **Review Lens** 额外接收 `cr` 从仓库文档提炼的**项目形态与信任边界摘要**（例如区分公网多租户 Web 服务、内部库或本地 CLI 工具），以便从源头消除把本地 CLI 命令行参数误判为远程命令注入/任意文件读取的假阳性。
14. 作为人类开发者，我希望 `security` **Review Lens** 严守攻击者可控数据流验证法（走通 `Untrusted Source → 未有效净化 → Sensitive Sink` 真实可达路径）才上报 `blocking`，严禁正则关键字盲报。
15. 作为人类开发者，我希望 `verification` **Review Lens**（1:1 挂载 `backnotprop/pstack` 的 `interrogate` 与伴生原则 `principle-prove-it-works`）在 `/tmp` 快照隔离副本中运行时，自动收到 `cr` 预编译的 `<cr_test_topology>`（项目显式测试命令、按语言生态映射的受影响窄目标测试包以及本轮新增/修改测试函数清单），以便在 `300s` 预算内精准靶向执行而不盲跑全仓慢测试。
16. 作为人类开发者，我希望 `verification` **Review Lens** 同时收到本轮被证伪的行为契约（已定位的 `Spec` 文档、编码规范与命中路径的 `rule` **Precedent**），从而不仅能测崩溃/竞态，还能编写一次性对抗探针验证代码行为是否真正满足规格与规范承诺。
17. 作为 **Author Agent**，我希望 `verification` **Review Lens** 严格遵守“**Only findings proven by a real run survive**”铁律——只有携带真实失败命令、报错堆栈与预期对比的问题才能存活并作为高置信度 `blocking`（自动附带 `requires_verification: true`）；跑通的怀疑立即丢弃，因缺失外部服务无法执行的测试按 `env_unavailable` 写入 `warnings` 优雅降级。
18. 作为人类开发者，我希望当我在本机 `~/.agents/skills/` 中通过 `npx skills` 安装了原版未去壳的 `SKILL.md`（例如多子轴 `code-review/SKILL.md` 或包含 `principle-prove-it-works` 的 `pstack` 技能）时，`cr` 能在运行期通过覆盖信封注入 `axis_focus` 子轴聚焦指令并自动 `--add-dir` 挂载同仓伴生原则目录，实现原版直挂可用。
19. 作为人类开发者，我希望 `cr lens list`（含 `--json`）对显式挂载的外部未去壳 `SKILL.md` 自动执行静态兼容性体检，识别硬编码私有脚本路径、交互提问工具、原地写文件指令与嵌套子进程派生并输出非阻塞告警，说明运行期已通过 `<cr_execution_override>` 压制，且移除 `skill:` 即可回到内置静态去壳快照。

## Implementation Decisions

- **四类上游外壳剥离与 `cr` 底座接管契约**：
  1. **Diff 与变更域分类外壳**（如 `gstack-diff-scope`、`gstack-config`、`gstack-review-read`、`gstack-telemetry-log` 与裸 `git diff`）：统一由仓外私有临时索引快照引擎、`round-1.patch`、`<cr_diff_manifest>`（文件清单、`A/M/D/R`、增删行数、行区间与路径变更域标签）、`config.yaml`（`~/.cr/config.yaml` 或 `cr --config <path>`）、会话状态与 `outcomes.jsonl` 接管。
  2. **环境门禁与附属文档寻址外壳**（如 `/setup-matt-pocock-skills` 报错门禁及相对路径读参考文档）：统一由 `cr` 规范/规格自动探测器与 `Runner` 的 `--add-dir`（`ReadOnlyDirs`）只读目录挂载接管。
  3. **内部子智能体/多模型编排外壳**（如拆双子进程或跨多模型广播）：统一提升至 `cr` 顶层并发 `Runner` 进程池调度（支持为不同透镜绑定异构 `Runner`/模型，单路独立超时与 `-pgid` 进程组回收）。
  4. **原地改写与交互反问外壳**（如 `AUTO-FIX`、`Edit` 重构、`AskUserQuestion`）：统一替换为只读诊断报告契约，修改代码交回 **Author Agent**（受验证证据门禁约束），产品/架构分歧通过退出码 `20`（**Escalation**）交人类 `cr resolve` 拍板。

- **四级全仓广谱规格嗅探与 `spec_source_not_found` 显式告警契约**：
  - 按严格优先级探测规格源：
    1. **显式指定**：命令行 `--spec <path>` 或 `config.yaml` 中的 `spec_paths`；
    2. **当轮随改设计文档**：`Net Diff` 本身新增或修改的需求/设计类 `*.md`（排除 `CHANGELOG.md`、`README.md`、`LICENSE*` 等通用文档）；
    3. **全仓任意路径语义匹配**：扫描受 Git 追踪的全部 `*.md`（不限固定目录，覆盖 `docs/`、`specs/`、`rfcs/`、`proposals/`、模块子目录及 `.scratch/`），按文件名、YAML Frontmatter 或一级标题（H1）匹配当前分支名关键词或 `git log <base>..HEAD` 中引用的工单编号；
    4. **回显与消歧**：命中后向 `spec` 透镜注入路径清单并在终端摘要与 `--json` 元数据中回显 `resolved_spec_path`；多候选并行命中时按优先级排序传入（最多限定合理上限并标注来源），方便开发者用 `--spec` 覆盖。
  - **禁止逆向编造红线**：四级均未命中时，严禁让 `cr` 或任一子进程基于待审 Diff 自动总结生成“合成规格”；引擎直接跳过 `spec` **Review Lens**（标记 `skipped: spec_source_not_found`），并向 `warnings` 追加结构化条目（含 `code: "spec_source_not_found"` 与可读引导消息），明确提示两种补齐路径：① 重跑 `cr start --spec <path>` 指定仓内既有文档；② 在宿主会话结合用户意图与仓内文档运行 `/to-spec` 落盘后再发起 `cr start`。

- **公共 `<cr_context>` 与 6 路内置 SOTA `Review Lens` 逐镜协同矩阵**：
  - **公共输入基座**（所有激活透镜均接收）：`WorkDir`（只读业务仓或 `verification` 专属 `/tmp` 副本）、只读 `round-1.patch` 路径、`<cr_diff_manifest>`、禁用反问与禁止篡改真实工作区的无头只读协议头，以及输出原生自由 Markdown 报告（不强加 JSON Schema）。

  | 透镜 | 1:1 上游来源与许可证 | 准入 / 跳过条件 | 保留核 vs. 剥离外壳 | 专属 `<cr_context>` 载荷与 `--add-dir` | 沙箱模式 | **Lead Reviewer** 定级与证据门槛 |
  | :--- | :--- | :--- | :--- | :--- | :--- | :--- |
  | `spec` | `mattpocock/skills` → `code-review` *(Spec 子轴, MIT)* | `require_spec: true`；四级嗅探无果时跳过并触发 `spec_source_not_found` 告警 | **保留**：漏实现/半成品、范围蔓延、语义偏离三类核查（强制引用 Spec 原文）；**剥离**：setup 门禁、交互提问、双子进程派生 | 已定位 `spec_files` 列表、提交摘要（`axis_focus: spec`） | `repo-read-only` | 附 Spec 原文引用的漏实现/语义错误/违背 `Out of Scope` 或公开契约 → `blocking`（运行时逻辑置 `requires_verification: true`）；必要内部私有辅助函数 → 过滤或 `advisory` |
  | `standards` | `mattpocock/skills` → `code-review` *(Standards 子轴, MIT)* | 默认常驻（零规范仓仍以 12 类异味基线运行） | **保留**：“本仓覆盖基线”与“跳过工具已强制项”双铁律 + 12 类 Fowler 异味清单；**剥离**：setup 门禁、重复盲搜、双子进程派生 | 本仓成文规范路径（`GLOSSARY`/`CODING_STANDARDS`/`CONTRIBUTING`/`AGENTS`/`CLAUDE`/`ADR`）、命中路径的 `rule` 与 `exemption` **Precedent**、已检出的 Linter/Formatter 配置清单（`axis_focus: standards`） | `repo-read-only` | 违反本仓成文规范/`GLOSSARY`/`ADR`/`rule` **Precedent**（附条款引用）→ `blocking`；纯 12 类 Fowler 通用异味 → **一律 `advisory`** |
  | `correctness` | `garrytan/gstack` → `review` *(MIT；可配置并挂或切换 `codex review`)* | 默认常驻（纯 Markdown/注释变更可按文件类型快速跳过） | **保留**：`checklist.md` 两阶段生产故障排查清单与噪音抑制规则；**剥离**：`gstack-*` 私有脚本、`AUTO-FIX`、`AskUserQuestion` | 分支提交摘要、已定位 `Spec` 路径（若有）、命中路径的 `rule` **Precedent**；`--add-dir` 只读挂载 `checklist.md` 目录 | `repo-read-only` | 具备完整调用链/触发条件源码 `evidence` 的逻辑/并发/资源/契约缺陷或关键分支单测缺口 → `blocking`（`requires_verification: true`）；无可达路径证据的担忧 → `advisory` 或剔除 |
  | `simplification` | `DietrichGebert/ponytail` → `ponytail-review` + `ponytail` *(MIT)* | 默认常驻 | **保留**：全栈 YAGNI 决策阶梯（复用仓内既有代码 → 后端标准库 / 前端原生 HTML/CSS/Web API → 既有依赖，拦截无必要新依赖与投机性抽象）与“Lazy, Not Sloppy”保护红线（绝不削减信任边界校验、错误处理、安全与无障碍），原生产出只读 Delete-and-Simplify 清单；**剥离**：交互触发壳与质疑已定业务需求本身存在意义的 `ultra` 档位（固定务实 `full` 评审档位） | 精确到行号的本轮新增/修改区间（`focus_ranges`）、本仓编码规范路径、已定位 `Spec` 路径（若有，约束不挑战需求本身）、依赖清单变更高亮；`--add-dir` 只读挂载伴生 `ponytail` 原则目录 | `repo-read-only` | **默认一律 `advisory`**；当无必要新增依赖或投机性抽象直接违反本仓成文规范（如标准库优先/禁引重依赖条款）、`ADR`、`Precedent` 或 `Spec` 的 `Out of Scope` 禁令时，升级为 `blocking` |
  | `verification` | `backnotprop/pstack` → `interrogate` + `principle-prove-it-works` *(MIT)* | 默认激活；`--no-exec-verify` 或变更不含代码/构建文件时跳过 | **保留**：`interrogate` 真实运行证伪铁律与 `principle-prove-it-works` 反代理假象原则；**剥离**：内部跨多模型并发广播外壳 | `<cr_test_topology>`（详见下节）、被证伪行为契约（`Spec`/规范/命中 `rule` **Precedent**）；`--add-dir` 只读挂载含 `principle-prove-it-works` 的伴生原则目录 | `ephemeral-worktree-exec`（`/tmp` `TreeSHA` 副本无外网可写，默认 `300s`，`defer` 销毁） | 仅携带真实失败命令与输出堆栈的缺陷/假单测存活 → **高置信度 `blocking`**（`requires_verification: true`，堆栈填入 `evidence`）；缺外部环境输出 `VERIFICATION_STATUS: env_unavailable` 记入 `warnings` |
  | `security` | `getsentry/skills` → `security-review` *(Apache-2.0)* | 默认路径激活（命中鉴权/接口/中间件/SQL/文件读写/反序列化/子进程/密钥配置/依赖锁文件等），支持 `always: true`；未命中记 `skipped: path_filter` | **保留**：`Untrusted Source → 未净化 → Sensitive Sink` 攻击者可控数据流验证法与完整 `references/**`；**剥离**：询问审计范围与基准的交互壳 | **项目形态与信任边界摘要**（从仓库概览/架构文档/`ADR` 提炼，如本地 CLI vs 公网服务）、敏感变更文件与依赖高亮、命中的 `exemption` **Precedent**；`--add-dir` 只读挂载完整 `references/**` 树 | `repo-read-only` | 具备完整 `Source → Sink` 可利用路径证据或硬编码密钥 → `blocking`（`requires_verification: true`）；纯纵深防御建议 → `advisory`；命中 `exemption` **Precedent** 则剔除并登记命中 |

- **`verification` 窄作用域测试拓扑预编译器（`<cr_test_topology>`）与三步动手证伪协议**：
  - **测试拓扑预编译来源**：
    1. **显式测试命令与约定**：优先读取 `config.yaml` 的可选 `verification` 覆盖配置（自定义命令/超时/构建标签）；未配置时从 `AGENTS.md`、`CODING_STANDARDS.md`、`Makefile`、`package.json` 及 CI 工作流 YAML 提取单测运行约定（如是否启用 `-race` 或构建标签）。
    2. **Diff 驱动的受影响窄目标映射**：按语言生态由 `<cr_diff_manifest>` 变更文件路径推导最小关联测试集（如 Go 映射变更文件所在包及直接引用方包 `./<pkg>/...`；JS/TS、Python、Rust 分别匹配同目录或镜像测试目录的 `*.test.*`、`test_*.py` 或受影响 crate 单元测），严禁默认注入全仓重型 E2E 命令。
    3. **当轮测试变更高亮**：从补丁提取 **Author Agent** 本轮新增或修改的测试文件与测试函数名作为重点核验靶点。
  - **`/tmp` 隔离副本内的三步渐进执行纪律（`300s` 预算）**：
    1. **受影响窄单测基线**：仅针对 `<cr_test_topology>` 指定的窄目标编译并运行既有单测；
    2. **真伪单测审计（`principle-prove-it-works`）**：核查当轮新增单测是否真正触达业务逻辑分支，揪出永真假断言或把被测核心逻辑本身 Mock 掉的自欺测试；
    3. **一次性最小对抗探针（`interrogate`）**：针对可疑边界（空值/极限输入、并发竞争、资源清理路径、规格边界条款）在 `/tmp` 副本中临时编写最小复现探针现场执行；仅真实运行失败证实的问题保留上报，通过即丢弃怀疑。
    - 遇缺失外部基础设施（DB/Docker/外网）无法运行时，输出 `VERIFICATION_STATUS: env_unavailable (<reason>)` 交 `cr` 记入 `warnings`，严禁误报为业务代码缺陷。

- **外部原版 `SKILL.md` 双轨兼容与 `cr lens list` 静态体检契约**：
  - **内置快照轨道（默认）**：构建发版期执行静态去壳，零废指令、零私有脚本调用，不配置 `skill:` 时默认使用。
  - **外部 `.agents/skills/` 显式挂载轨道**：显式配置 `skill:` 后启用，运行期包裹覆盖信封（含 `<cr_execution_override>` 封底约束），自动向多子轴 Skill 注入 `axis_focus`，并自动探测同仓伴生原则目录（如 `principle-prove-it-works`）一并加入 `--add-dir` `ReadOnlyDirs`。
  - **`cr lens list` 静态兼容性体检**：对所有显式挂载外部目录的 `SKILL.md` 执行轻量静态正则/规则扫描，检出以下四类风险特征时在表格与 `--json`（`compatibility_warnings`）中输出非阻塞告警：① 硬编码私有脚本或外部运行时路径（如 `bin/gstack-`）；② 交互提问工具指令（如 `AskUserQuestion`）；③ 原地文件编辑/重构指令；④ 嵌套子进程派生指令。告警同时说明运行期 `<cr_execution_override>` 会压制这些冲突，移除 `skill:` 配置即可退回内置静态去壳版。

## Testing Decisions

- **好测试的核心判准**：
  - 只验证最高层 CLI 对外可观测行为——每个 `Review Lens` 实际接收到的 `RunRequest` 载荷（`Prompt` 中预编译的 `<cr_context>`/`<cr_test_topology>`、精确 `ReadOnlyDirs` 挂载树、跳过/激活状态）、`cr lens list --json` 体检告警、`cr start --json` 最终 `warnings` 与经 **Lead Reviewer** 仲裁后的 **Finding** 分级结果，以及真实工作区零污染。
- **被测模块与测试接缝**：
  1. **主测试接缝（Primary Seam —— CLI 入口 + 捕获 `RunRequest` 的确定性 `Runner` 替身）**：
     - **四级广谱规格嗅探测试**：在真实临时 Git 仓库中验证 ① 非标路径 `rfcs/auth-design.md` 随分支新增/修改或标题匹配分支名时自动命中并回显 `resolved_spec_path`；② 全仓确无规格文档时 `spec` 透镜未启动、`warnings` 精确输出 `spec_source_not_found` 及 `--spec` / `/to-spec` 补齐引导，且没有任何合成假规格被注入其他透镜。
     - **静态四镜专属上下文包与 `--add-dir` 挂载测试**：验证 ① `standards` 收到匹配的 `rule`/`exemption` **Precedent** 与 `.golangci.yml` 等 Linter 清单，且纯 Fowler 异味仅落为 `advisory`；② `correctness` 的 `ReadOnlyDirs` 包含可读 `checklist.md` 且收到提交摘要与 `rule` **Precedent**；③ `simplification` 收到精确 `focus_ranges` 行区间、已定位 `Spec` 边界约束、依赖清单变更高亮，且 `ReadOnlyDirs` 包含可读的伴生 `ponytail` 原则目录，默认产出 `advisory`；④ `security` 在普通 UI/文档变更下按 `path_filter` 跳过，在触及鉴权/SQL/依赖变更时自动激活、`ReadOnlyDirs` 包含可读 `references/` 树，且收到包含项目形态（如本地 CLI）的信任边界摘要。
     - **`verification` 窄测试拓扑与沙箱证伪测试**：验证修改单一 Go 子包时 `<cr_test_topology>` 精确锁定受影响包与新增测试函数（不注入全仓 `./...`）；模拟探针失败输出时产出携带复现命令与堆栈证据的 `blocking` **Finding** 且原仓库零残留临时探针文件；模拟 `VERIFICATION_STATUS: env_unavailable` 时记入 `warnings` 且零误报阻塞。
     - **外部未去壳 `SKILL.md` 兼容与体检测试**：在隔离临时 `HOME` 的 `~/.agents/skills/` 中放置含私有脚本与交互提问指令的原版 `SKILL.md`、多子轴 `code-review/SKILL.md` 及伴生 `principle-prove-it-works/SKILL.md`，验证未配 `skill:` 时保持 `vendored` 且零警告；显式配置 `skill:` 后验证 `axis_focus` 注入、伴生目录自动挂载、`cr lens list --json` 精确输出 `compatibility_warnings`。
  2. **子进程适配接缝（Adapter Seam）**：
     - 复用 **Spec 02** 的离线伪 CLI 契约测试与 `//go:build live_runner` 冒烟测试，验证 `ReadOnlyDirs` 正确翻译为底层 `agy` / `codex` 的 `--add-dir` 只读挂载参数，且 `ephemeral-worktree-exec` 仅允许写入 `/tmp` 副本目录。
- **既有测试先例（Prior Art）**：
  - 复用 **Spec 01** 与 **Spec 02** 的真实临时 Git 仓库 + 临时 `HOME` + 顶层 CLI 驱动表驱动测试夹具。

## Out of Scope

- **Review Session** 私有索引快照算法与多轮状态机前后置硬护栏（已由 **Spec 01** 定义）。
- 通用三级挂载引擎、并发进程池、`Runner` 底层进程驱动与 **Lead Reviewer** 仲裁框架（已由 **Spec 02** 定义）。
- `cr resolve` 人工裁决与 `cr learn`（别名 `cr precedent`）判例审批（已由 **Spec 03** 与 **Spec 08** 定义），以及本地双流遥测 `events.jsonl` / `outcomes.jsonl` 与 `cr stats`（已由 **Spec 06** 定义）。
- 版本解耦薄 Stub `SKILL.md` 与离线黄金/外部基线对标评测跑分器（已由 **Spec 04** 定义）。
- 内置上游快照同步校验脚本的具体 CI 流水线配置（随 Phase 1/2 仓库工程化阶段按本规格契约落地）。

## Further Notes

- 本规格与 [Spec 02](../02-multi-lens-arbitration-and-runners/spec.md) 配套落实 [ADR-0009](../../adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md)、[ADR-0005](../../adr/0005-agent-cli-runners-over-direct-llm-sdks.md) 与 [ADR-0007](../../adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md)。
- 任何内置上游开源快照在同步更新时，必须同时保留其上游许可证文件、版权声明与精确来源提交哈希，并通过 [Spec 04](../04-skill-stub-and-offline-eval-suite/spec.md) 定义的离线黄金评测门禁。
