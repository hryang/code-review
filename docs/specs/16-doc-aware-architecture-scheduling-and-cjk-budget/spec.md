# 16: 文档语义分层、基于覆盖账本的自适应 Carbon 延迟调度与 CJK 等效预算

**Status:** ready-for-agent

> **演进说明（ADR-0009 / Spec 18）**：文中 `batch_coverage.json`、`defer_arch_to_holistic`、`holistic_final`、`spec_pinned` 与串行分批状态机已由 [ADR-0009](../../adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md) 与 [Spec 18](../18-wave-sharded-execution-and-token-latency-optimization/spec.md) 的 `Wave Sweep` + 无状态 Lead Reviewer 取代；本规格中文档语义四分法、CJK 等效字节与架构内联隔离契约继续有效。

## Problem Statement

在包含中文或多语种 Markdown 文档的真实大型变更评审中，[Spec 11](../11-architecture-falsification-lens/spec.md) 与 [Spec 15](../15-scalable-architecture-lens-for-large-diffs/spec.md) 虽已解决了单次 `architecture` **Review Lens**（默认 `gemini-4-carbon-high`）的多轮翻文件超时问题，但在**文档语义识别、分批延迟水位核算与多字节 UTF-8 容量度量**三个环节仍存在耦合与失真，导致引入大量不必要的 Carbon 模型调用并挤压真实生产代码的内联空间：

1. **已由独立文档批次审毕的 `T0` 文档字节被重复计入纯代码批次的 `128 KiB` 延迟阈值，过早锁死逐批 Carbon**：受控分批模式在启动第 1 批前直接按整分支全部 `T0 + T1` 裸字节是否 `<= 128 KiB` 一次性锁死 `defer_arch_to_holistic`。当工作区包含两篇中文设计文档（约 `75 KiB` 裸 UTF-8 字节）与 `80 KiB` 生产代码时，尽管第 1 批（`Tier 0` 文档批）本来就会因 `design_doc_change` 独立激活 Carbon 审清设计文档并盖上 `arch_reviewed_blob` 覆盖印章，且剩余全部纯生产代码远小于 `128 KiB`，提前锁死的 `defer_arch_to_holistic = false` 仍迫使后续每一个纯代码 `package_batch` 都重复调用一次耗时数百秒的 Carbon 模型。
2. **宽泛的“`>= 25` 行文档变更”与全量 `.md/.txt` 提权把普通说明文档及测试夹具误判为架构设计文档**：当前激活器对任何非 `CHANGELOG` / `LICENSE` 且增删满 `25` 行的文档（甚至包括 `README.md`、`README_zh.md`、用户手册与 FAQ）无条件触发 `design_doc_change`，自动规格发现的 Tier 2 也会将任意本轮修改的普通 `.md` 说明文档误拾取为需求规格并反向触发架构信号；同时差异装箱器将所有非样板 `.md/.rst/.adoc/.txt`（含普通教程及 `testdata/`、`fixtures/`、`__snapshots__/`、`*_test.txt` 测试夹具）一律提至最高优先级 `T0`，既虚增 `128 KiB` 水位，又在 `160 KiB` 首轮内联预算中反客为主挤掉 `T1` 生产源码。
3. **裸 UTF-8 字节预算对中日韩（CJK）文本存在 `1.5x` 容量惩罚**：每个中文字符在 UTF-8 下占 `3` 字节，但在大模型 Tokenizer 中的语义与 Token 密度约折合 `2` 个 ASCII 字节。按裸 `len(bytes)` 核算 `32 KiB` `<cr_authority_docs>`、`128 KiB` 分批延迟水位与 `160 KiB` `<cr_inline_production_diff>` 时，同等篇幅与 Token 量的中文 `GLOSSARY.md`、`CODING_STANDARDS.md`、`ADR` 与 `Spec` 会比英文文档提前 `1.5` 倍触顶截断或溢出分批阈值。

## Solution

在不新增任何 `config.yaml` 配置键、不降级 `gemini-4-carbon-high` 模型、且 **100% 严守零生产代码漏审与终检“主方案与代码同屏互证”不变量**的前提下，建立“**文档语义四分法 + 基于真实覆盖账本与主 Spec 锚定的动态延迟调度 + CJK 等效字节与物理字节双上界预算**”闭环：

- **统一确定性文档语义分类（消除 `>= 25` 行误触发、测试夹具越级与普通文档抢占）**：
  - 全链路（规格自动发现、架构激活信号、分批拓扑层级 `Tier 0` 与整文件无损装箱）统一区分四类文档语义，彻底移除“文档增删 `>= 25` 行即判为设计文档”的粗糙行数启发式：
    1. **测试夹具文档归回 `T2B` 测试层**：在显式 `--spec` / `spec_paths` / 架构蓝图之后、通用文档规则之前，凡位于 `testdata/`、`fixtures/`、`__fixtures__/`、`__snapshots__/` 目录内或命中 `*_test.<docExt>` / `*.snap` 命名的文档统一归入 `T2B` 测试文件（同时确保根级或业务文档目录下的 `docs/specs/**/spec.md` 与 `docs/test-plan.*` 仍优先命中权威设计文档，绝不误判为测试）。
    2. **路径权威设计与治理文档（`T0`）**：显式 `--spec` / `spec_paths` / 配置的架构蓝图、治理基名（`CODING_STANDARDS.md`、`GLOSSARY.md`、`CONTRIBUTING.md`、`AGENTS.md`、`CLAUDE.md`），以及位于 `docs/specs/`、`specs/`、`docs/adr/`、`adr/`、`rfcs/`、`proposals/`、`design/`、`docs/agents/` 或命名匹配 `*test-plan*` 的文档。
    3. **双语结构化标记权威设计文档（`T0`）**：除 `README*`（含 `README.md`、`README_zh.md`、`README.zh-CN.md` 等各语种变体）、`CHANGELOG*`、`LICENSE*`、`COPYING*` 之外，凡文件头部或本轮 Diff Hunk 命中英文既有架构标记或**中文结构化章节/架构复合术语标记**（如 `问题陈述`、`背景与目标`、`方案概述`、`总体方案`、`备选方案`、`实现决策`、`架构决策`、`架构设计`、`核心不变量`、`状态不变量`、`不变量`、`不在范围内`、`不做什么`、`自证伪回执`，严禁匹配“问题”“方案”“架构”等日常双字散词）的文档，在激活器、Tier 2 规格发现、分批 `Tier 0` 排序与 `T0` 装箱间保持 `100%` 一致识别。
    4. **普通说明与样板文档（非设计文档硬剔除级）**：其余全部文档（含各语种 `README*`、使用教程、快速上手、FAQ、`CHANGELOG*`、`LICENSE*`、`COPYING*`）**绝不触发** `design_doc_change`（纯普通中文文档 PR **0 次 Carbon 调用**），**绝不被** Tier 2 自动规格发现误拾取为需求 `Spec`，**绝不计入** `128 KiB` 延迟水位，在分批调度中独占末尾 `Tier 3` 批次（不与 `Tier 0` / 代码层混批），并在 `PackArchitectureDiff` 中直接硬剔除计入 `excluded_non_design_docs`（绝不内联进入 Carbon 提示词，也不触发 `complete="false"` 或阻断 `holistic_final` 零工具单轮重试）。
- **基于正向覆盖账本与当前主 `Spec` 锚定的动态 `128 KiB` 延迟调度与终检三级全序装箱**：
  - **不在 `design_doc_change` 文档批次前过早锁死 `false`**：含权威设计文档的 `Tier 0` 首批次（与代码及普通文档严格物理切批隔离）本就会由 `design_doc_change` 激活 Carbon 并在成功后为当批全部文件盖上 `arch_reviewed_blob`；此时保持 `defer_arch_to_holistic` 未锁死状态，待进入首个不含权威设计文档的纯代码批次前再基于最新覆盖账本评估。
  - **精确可容纳预算公式（封堵终检缺主 Spec 与中途改 Spec 爆仓两大隐患）**：每次评估（及后续代码批次推进前单向复核）时，计算**所有尚未取得 `arch_reviewed_blob == cur_blob` 的权威 `T0`（设计/治理文档、构建清单、接口契约）与 `T1` 生产源码文件**，并**强制并入当前治理主 `Spec` 集合**（当显式传入 `--spec` / `spec_paths` 且该文件在本分支有改动时取该文件，未改动时返回空集而不回退至未固定多文档 Fail-Safe；当未显式传参且分支仅改动唯一 `1` 篇权威设计文档时取该文档；当未显式传参且分支同时改动 `>= 2` 篇权威设计文档时，Fail-Safe 保留全部改动设计文档拒绝瞎猜）：
    - 仅当该并集同时满足 **等效字节 `<= 128 KiB` 且物理裸字节 `<= 192 KiB`**（均为终检内联上限 `160 KiB` 等效 / `240 KiB` 物理字节的 `80%`，预留 `20%` 多轮修复扩写余量）时，纯代码批次设置 `defer_arch_to_holistic = true` 跳过 Carbon；
    - 一旦在任何后续轮次（例如 Batch 1 第 2 轮修改了 `Spec`、或中间代码批次通过内联 spillover 修改了 `Spec`/代码导致其 `arch_reviewed_blob` 清空并使未覆盖并集突破 `128 KiB` 等效 / `192 KiB` 物理水位），立即在同一评审周期内**单向翻转为 `false`**（切回逐批运行 Carbon 补齐覆盖印章，本周期内绝不从 `false` 回摆为 `true`）。
  - **终检三级优先级无损装箱**：在 `holistic_final` 中按 **① 未被 Carbon 覆盖的权威 `T0/T1` 文件 → ② 已覆盖的当前治理主 `Spec` → ③ 其他已覆盖的辅助 `T0/T1` 文件** 三级全序无损装箱，普通说明与样板文档直接硬剔除计入 `excluded_non_design_docs`，既保证延迟模式下主 `Spec` 与全部延迟代码 `100%` 同屏互证，又保证即使尾轮微涨超 `160 KiB` 时未覆盖代码仍排在最前 `100%` 装入、绝不破坏 `allOmittedArchCovered` 零工具重试资格。
- **CJK 等效字节折算（`EffectivePromptBytes`）与 `1.5x` 物理裸字节安全硬顶**：
  - 对所有 UTF-8 字符按 `min(rune_utf8_bytes, 2)` 计算等效提示词字节（ASCII 单字节记 `1`，`2` 字节字符记 `2`，`3～4` 字节中日韩汉字及全角符号记 **`2` 等效字节**；非法单字节记 `1`，满足严格正定与任意拼接可加性 `Effective(A+B) == Effective(A)+Effective(B)`）。
  - 将该度量统一应用于 `<cr_inline_production_diff>`（**`160 KiB` 等效 / `240 KiB` 物理硬顶**）、`defer_arch_to_holistic` 水位（**`128 KiB` 等效 / `192 KiB` 物理硬顶**）与 `<cr_authority_docs>`（**`32 KiB` 等效 / `48 KiB` 物理硬顶**），使纯中文规范与规格文档享有与英文一致的 Token 预算，同时将最坏单次提示词总输入严格锁死在 `< 75k` Tokens（`< 290 KiB` 物理 `stdin`），远离 `150k` Tokens 首字延迟拐点。

## User Stories

1. 作为在中文技术栈仓库工作的开发者或 **Author Agent**，我希望当分支包含详尽的中文 `Spec`（以及顺带提交的其他已审设计文档）与常规规模（`<= 128 KiB`）的多包生产代码时，`cr start` 仅在首轮文档批次与最终 `holistic_final` 各运行 `1` 次 Carbon `architecture` **Review Lens**（共 `2` 次），中间纯代码批次自动标记 `deferred_to_holistic_final` 跳过，避免因中文 UTF-8 字节虚高与已审文档累加而白跑 `4～6` 次耗时数百秒的 Carbon 调用。
2. 作为人类开发者，我希望修改 `50` 行或 `500` 行 `README.md`、`README_zh.md`、`README.zh-CN.md`、使用指南、安装教程或 FAQ（不含架构设计章节标记）时，`architecture` **Review Lens** 精确识别其为普通说明文档并记录 `no_architectural_signals` 跳过（**`0` 次 Carbon 调用**），且自动规格发现不会把普通用户手册误当成需求 `Spec`。
3. 作为使用非标准目录存放方案的开发者，我希望在 `proposals/sync.md` 或模块子目录文档中撰写包含中文架构章节标记（如 `## 问题陈述`、`## 实现决策`、`## 核心不变量`）的设计方案时，哪怕仅修改 `3` 行核心不变量，`cr` 也能在激活器、分批规划 `Tier 0` 与 `T0` 装箱三个环节一致将其识别为权威设计文档并前置调用 Carbon 把关。
4. 作为中文项目维护者，我希望 `README_zh.md` 或用户手册中出现“安装方案”“常见问题”“目录架构概览”等日常散词时，绝不会撞词误触发 `design_doc_change` 架构评审。
5. 作为在特定场景下通过 `--spec README.md` 或 `config.yaml` `spec_paths` 显式指定非标文件作为需求规格的开发者，我希望显式 Tier 1 指定始终拥有最高覆盖优先级，使该文件按权威主 `Spec`（`T0`）全文内联并参与终检同屏互证。
6. 作为多语言仓库开发者，我希望位于 `testdata/**`、`fixtures/**`、`__fixtures__/**`、`__snapshots__/**` 或 `*_test.txt` / `*.snap` 的黄金测试夹具文本归入 `T2B` 测试层，不再被误提为最高优先级 `T0` 挤占生产源码的 `160 KiB` 内联预算；同时 `docs/specs/**/spec.md` 与 `docs/test-plan.md` 依然 `100%` 保持权威 `T0` 身份。
7. 作为对架构一致性有严格要求的维护者，我希望在纯代码批次跳过 Carbon 并延后至 `holistic_final` 的模式下，当前治理主 `Spec` 原文在 `holistic_final` 中始终与延后的全部 `T1` 生产代码**同时内联在内存中**，使 Carbon（含触发零工具单轮超时重试时）能直接交叉核对“代码实现状态机是否违背了主 `Spec` 承诺的不变量”。
8. 作为在一次分支中同时修改了两篇设计文档但未传 `--spec` 参数的开发者，我希望引擎在无法确定哪篇设计文档统辖本次代码时严守 Fail-Safe（将全部修改的设计文档一并纳入 `128 KiB` 延迟预算核算，超限即逐批运行 Carbon），绝不靠字母序盲猜踢掉真正的主 `Spec`。
9. 作为在多轮评审中迭代修改方案的 **Author Agent**，我希望当 Batch 1 第 2 轮修改了 `Spec`、或在中间代码批次通过 `<= 200` 行内联 spillover 微调了 `Spec` 时，系统立即由当轮 **Lead Reviewer** 拦截任何“改 `Spec` 自我洗白”行为，自动撤销该 `Spec` 的 `arch_reviewed_blob` 已覆盖印章并重算 `128 KiB` 预算（超限即单向切回逐批 Carbon，未超限则在 `holistic_final` 按第 1 优先级全文重审最新 `Spec`，并由 `spec` **Review Lens** 对包含前序已审批次在内的全分支代码按最新 `Spec` 做全量核查）。
10. 作为在评审中途大改 `Spec`（溢出 `> 200` 行）或中途新建 `Spec` 的开发者，我希望系统拒绝静默放行游标，自动将该 `Spec` 的增量 Diff 作为 `Tier 0` 最高优先级插队排为紧接着的下一批立即接受 Carbon 审查，审清后再继续剩余代码批次。
11. 作为面对中途代码扩写触发延迟策略翻转（如前两批已延后跳过、第 4 批突破 `128 KiB` 单向翻转为逐批 Carbon）的开发者，我希望到达 `holistic_final` 时，前序被跳过批次遗留的未覆盖代码（因翻转前恒 `<= 128 KiB` 加有界内联溢出 `< 160 KiB`）按第 1 最高优先级 `100%` 装入内联区，仅将第 4 批以后已盖章的文件溢入 `<cr_omitted_production_files>`，使零工具超时兜底资格 `allOmittedArchCovered` 始终成立、绝不误报退出码 `1`。
12. 作为使用中文编写 `GLOSSARY.md`、`CODING_STANDARDS.md` 与 `docs/adr/*.md` 的团队，我希望 `<cr_authority_docs>` 的 `32 KiB` 预算按 CJK 等效字节（约容忍至 `48 KiB` 裸 UTF-8 中文，与英文相同 Token 量级）无损内联核心治理规范与未改动 `ADR`，不再因中文占 `3` 字节而提前截断规范迫使模型额外消耗一轮工具读取。
13. 作为在 `cr start --spec <path>` 首批触发 `exit 10` 后跨进程执行 `cr reply` 继续推进批次的 **Author Agent**，我希望会话持久化账本无损记住首次启动时显式传入的 `--spec` 锚定标记（同时完全兼容读取无此字段的旧版 `session.json`），确保跨进程推进至纯代码批次时延迟预算核算行为完全一致。
14. 作为显式配置了 `lenses.architecture.always: true` 的开发者，我希望当某次提交仅修改了 `README_zh.md`（无生产代码与测试变更）时，普通非设计文档依然被硬剔除出 `<cr_inline_production_diff>`（计入 `excluded_non_design_docs`，避免 Carbon 消耗在无架构语义的文档上）；而当提交同时修改了“测试文件 + `README_zh.md`”（无生产代码）时，优先提升测试文件内联。
15. 作为安全与稳定性维护者，我希望任何基于 CJK 等效字节的切片与装箱操作同时受 `1.5x` 物理裸字节硬顶约束，且严格按行边界与 UTF-8 字符边界安全落刀，保证 `100%` 合法 UTF-8 字符串与精确无漂移的 `patch_lines=start-end` 行号索引。

## Implementation Decisions

- **零新增配置键与向后兼容的持久化元数据**：
  - 不向 `config.yaml` 增加任何新配置项，亦不改变 CLI 标志与退出码语义。
  - `batch_coverage.json` 保持 `schema_version: 1` 结构不变；`session.json` 仅新增可选向后兼容布尔字段 `spec_pinned`（`omitempty`，当本次会话由显式 `--spec` 标志或配置的 `spec_paths` Tier 1 锁定规格路径时记为 `true`；读取无该字段的历史 `session.json` 时默认 `false` 走保守回退）。

- **CJK 等效提示词字节度量（`EffectivePromptBytes`）与物理裸字节双上界常数**：
  - **单字符正定可加权重定义**：遍历字符串的 UTF-8 解码序列，每个解码单元（含非法单字节回退 `size = 1`）的等效字节权重定义为 `w = min(utf8_byte_size, 2)`：
    - `1` 字节 ASCII 字符（及任何非法单字节）：记 **`1`** 等效字节；
    - `2` 字节 UTF-8 字符：记 **`2`** 等效字节；
    - `3` 字节与 `4` 字节 UTF-8 字符（覆盖全部中日韩统一表意文字、假名、谚文与全角标点）：记 **`2`** 等效字节（将 3 字节汉字从 `3` 折算为 `2`，消除 `1.5x` UTF-8 字节膨胀）。
    - 该定义保证对任意在 UTF-8 字符边界切分的子串恒满足 `EffectivePromptBytes(A + B) == EffectivePromptBytes(A) + EffectivePromptBytes(B)` 且 `EffectivePromptBytes(s) >= 1`（非空串），零浮点运算、零舍入漂移。
  - **三组双上界预算常数（等效上限 + `1.5x` 物理裸字节硬顶）**：
    1. **`<cr_inline_production_diff>` 首轮无损内联上限**：等效上限 **`160 KiB`（`163,840` 等效字节）**，物理裸字节硬顶 **`240 KiB`（`245,760` 字节）**（纯 3 字节中文在 `160 KiB` 等效时恰好对应 `240 KiB` 物理字节、`~81,920` 汉字、`~48k～54k` Tokens；极端 4 字节字符由 `240 KiB` 物理硬顶兜底）。
    2. **`defer_arch_to_holistic` 分批延迟安全水位**：等效上限 **`128 KiB`（`131,072` 等效字节）**，物理裸字节硬顶 **`192 KiB`（`196,608` 字节）**——两者均严格取对应内联上限的 **`80%`**，在等效与物理两个维度同步预留 `20%`（`32 KiB` 等效 / `48 KiB` 物理字节）的多轮修复增长余量。
    3. **`<cr_authority_docs>` 上位权威规范内联上限**：等效上限 **`32 KiB`（`32,768` 等效字节）**，物理裸字节硬顶 **`48 KiB`（`49,152` 字节）**（约 `~10k～12k` Tokens，将单次 Carbon 总提示词最坏输入严格封顶在 `< 75k` Tokens 与 `< 290 KiB` 物理 `stdin` 内）。
  - **双上界安全切片**：当单个超大文件首块即超过预算（或 `<cr_authority_docs>` 截断）时，按行边界（无换行符超长单行退化为最后一个完整 UTF-8 字符边界）截取同时满足 `等效字节 <= 等效上限` **且** `物理字节 <= 物理硬顶` 的最长前缀，并精确统计已包含的完整行数以生成无偏移的剩余 `patch_lines`。

- **全链路统一的确定性文档语义分类协议**：
  - 对规范化后的仓库相对路径（支持解码 Git C 风格引号转义路径），按以下**严格先后优先级**分类：
    1. **`T2A` 锁文件**：命中既有跨语言包管理器锁文件基名表时直接归为 `T2A`。
    2. **显式 Tier 1 权威文档（`T0` 权威设计文档）**：命中 `--spec`、`config.yaml` `spec_paths` 或配置的架构蓝图路径时，无条件归为权威设计文档 `T0`。
    3. **测试夹具文档（`T2B` 测试层）**：路径包含测试夹具目录段（根级或子级 `testdata/`、`fixtures/`、`__fixtures__/`、`__snapshots__/`）或文件名匹配 `*_test.<docExt>` / `*.snap` 的文档归为 `T2B` 测试文件（不进 `T0`、不触发 `design_doc_change`）。
    4. **构建清单与路径权威设计与治理文档（`T0`）**：跨语言构建清单（含 `CMakeLists.txt`、`requirements*.txt`、`constraints*.txt` 等 `.txt` 清单，优先于后续文档/夹具判定归入 `T0`）；以及未落入第 3 步测试夹具目录，且基名命中治理文档（`coding_standards.md`、`glossary.md`、`contributing.md`、`agents.md`、`claude.md`），或具有文档扩展名（`.md`、`.rst`、`.adoc`、`.txt`）且位于权威方案目录（根级或嵌套 `docs/specs/`、`specs/`、`docs/adr/`、`adr/`、`rfcs/`、`proposals/`、`design/`、`docs/agents/`）或文件名含 `test-plan`（确保 `docs/specs/**/spec.md` 与 `docs/test-plan.md` 优先于后续通用代码测试路径规则归入 `T0`）。
    5. **非设计样板与各语种 `README*` 豁免（普通说明/样板文档）**：未命中第 2 步显式指定，且匹配既有 `CHANGELOG*` / `LICENSE*` / `COPYING*` 样板规则，或具有文档扩展名且基名匹配 `readme`（`readme.<ext>`、`readme_*`、`readme-*`、`readme.*`，覆盖 `README.md`、`README_zh.md`、`README.zh-CN.md` 及子包 `README`）的文件，直接归为普通说明/样板文档，跳过标记扫描。
    6. **双语结构化标记权威设计文档（`T0` 权威设计文档）**：其余具有文档扩展名的文件，扫描其有界文件头（`<= 8 KiB`，已删除文件跳过磁盘读取）与本轮 Unified Diff Hunk：仅当命中既有英文架构结构标记或**中文结构化架构标记**（`问题陈述`、`背景与目标`、`方案概述`、`总体方案`、`备选方案`、`实现决策`、`架构决策`、`架构设计`、`核心不变量`、`状态不变量`、`不变量`、`不在范围内`、`不做什么`、`自证伪回执`）时归为权威设计文档 `T0`；**彻底移除“增删行数 `>= 25` 行即判为设计文档”的旧规则**。
    7. **运行时/技能提示词资产（`T1` 非样板）与其余普通说明文档（硬剔除）**：未命中上述规则的运行时/技能文档资产（`SKILL.md`、位于 `skills/` / `vendored/` / `.agents/` / `.qoder/` / `.claude/` / `.cursor/` 目录树内的非豁免文档、以及非根目录/非 `doc(s)/notes/guide(s)/manual/wiki` 代码树下的 `.txt` 资产）保留为非样板 `T1`（留在分批 `Tier 1`、计入 `128 KiB` 延迟水位与 `<cr_inline_production_diff>`）；其余普通 `.md/.rst/.adoc/.txt` 文档（如使用教程、安装指南、FAQ）与第 5 步一样归为普通说明/样板文档。
    8. **代码侧 `T0` / `T2B` / `T1` 与普通文档硬剔除**：其余非文档文件保持既有非测试契约文件归 `T0`、测试源码归 `T2B`、其余一切源码默认兜底归 `T1` 的无损分类；普通说明与样板文档直接硬剔除计入 `excluded_non_design_docs`（不再内联保底进入 Carbon）；当且仅当不存在任何非样板 `T0/T1` 候选文件且存在 `T2B` 测试切片时，才将 `T2B` 测试切片提升内联。
  - **跨模块同源收敛**：
    - 自动规格发现的 **Tier 2（本轮变更中的候选 `Spec`）** 收紧为仅接纳满足“路径命中规格/方案目录或文件名关键字（排除 `ADR` 与治理基名），或命中上述双语结构化设计标记”的修改 `.md` 文档，杜绝将普通中文教程误拾取为 `ResolvedSpecPath` 进而反向循环触发 `design_doc_change`；
    - 分批规划器按语言无关四层严格物理切批：**`Tier 0`（权威设计与治理文档） → `Tier 1`（全部语言业务源码、测试源码及测试夹具，按 `depgraph` 自底向上排序） → `Tier 2`（多生态 Manifest/Lockfile 与 CI/根目录配置） → `Tier 3`（普通/豁免非设计文档）**，跨层强制切批绝不混装，且与差异装箱器的 `ExplicitT0` 权威集合共享同一套判定结果。

- **基于覆盖账本与主 `Spec` 锚定的动态 `defer_arch_to_holistic` 状态机与终检三级装箱**：
  - **状态生命周期与防震荡单向律**：
    - `cov.DeferArchToHolistic`（`nil` 未决 / `true` 延迟纯代码批 / `false` 逐批激活）在以下时机重置为 `nil`：① 新工作区或 `--batch-reset`；② `!HasMatchingPriorRecord`（跨分支或首检未入账切换）；③ `HolisticFinalDone == true` 后分支出现新变更重开周期。
    - 当即将执行的计划批次本身包含至少 `1` 个权威设计/治理文档（即当批本就会因 `design_doc_change` 激活 Carbon）且当前 `cov.DeferArchToHolistic == nil` 时，不提前锁死该布尔值；待当批完成（若 `architecture` 执行 `status == "ok"` 则为当批全部未改写文件写入 `arch_reviewed_blob = cur_blob`）并进入首个不含权威设计文档的批次前再做首次求值。
    - 一旦 `cov.DeferArchToHolistic` 被求值为 `false`，在当前未完结周期内保持**单向锁定 `false`**（绝不回翻为 `true`）；当其为 `nil` 或 `true` 时，在每个非设计文档批次启动前重算预算，若超限则单向翻转为 `false`。
  - **精确延迟预算并集（`UncoveredAuthSet ∪ PinnedSpecSet`）**：
    - `UncoveredAuthSet`：整分支相对于 `base_tree_sha` 变更的所有非样板权威 `T0` 与 `T1` 文件中，当前**未满足** `cov.Files[p].BaseBlob == baseBlobs[p] && cov.Files[p].ArchReviewedBlob == curBlobs[p]`（含尚未审理的后续批次文件、首批 `architecture` 超时/失败未盖章文件、Batch 1 第 2 轮修改后清空印章的 `Spec`、以及中间批次内联 spillover 修改后清空印章的 `Spec` 或代码）的全部文件；
    - `PinnedSpecSet`：若 `state.SpecPinned == true`（显式 Tier 1 `--spec` / `spec_paths`），当 `state.ResolvedSpecPath` 在本分支变更集中时取 `{state.ResolvedSpecPath}`，否则返回 `nil`（不回退至未固定多文档 Fail-Safe）；否则若本分支变更集仅含 `<= 1` 篇权威设计文档，取该唯一设计文档（若有）；否则（未传 `--spec` 且同时修改了 `>= 2` 篇权威设计文档）取本分支**全部**修改的权威设计文档（Fail-Safe 拒绝猜测统辖关系）；
    - 当且仅当 `UncoveredAuthSet ∪ PinnedSpecSet` 的**等效字节总和 `<= 128 KiB` 且物理裸字节总和 `<= 192 KiB`** 时判定为 `true`，否则判定为 `false`。
  - **`holistic_final` 三级优先级无损装箱（`sortPackCandidates`）**：
    - 通过装箱选项向 `PackArchitectureDiff` 传入 `ArchCoveredPaths` 与 `PinnedPaths`（即 `PinnedSpecSet`），硬剔除普通说明与样板文档（计入 `excluded_non_design_docs`）后，按以下三级全序稳定排序并贪心无损装箱（受 `160 KiB` 等效与 `240 KiB` 物理双上界约束）：
      1. **第 1 级（最高）**：非样板且**未覆盖**（`!ArchCoveredPaths[p]`）的文件（内部 `T0` 在前、`T1` 按优先级与字典序在后）；
      2. **第 2 级**：非样板、**已覆盖**且属于 **`PinnedPaths[p]`（当前治理主 `Spec`）** 的文件；
      3. **第 3 级**：其余非样板且**已覆盖**（`ArchCoveredPaths[p]`）的辅助 `T0` 与 `T1` 文件。

## Testing Decisions

- **好测试的核心判准**：
  - 全部测试 `100%` 离线、零真实大模型调用、零外网依赖、零静态大体积夹具文件入库，仅在最高层外部边界断言可观测结果（`cli.Execute` 退出码与 `--json` `SessionEnvelope`、`Runner` 边界捕获的 `RunRequest.Prompt` 正文与内联属性、`lens_runs[].skip_reason`、`batch_coverage.json` / `session.json` 持久化状态以及被审仓库字节哈希 `100%` 零写入）。
- **唯一主测试接缝（Primary Seam）**：
  - `100%` 复用仓库既有顶层 CLI 主测试接缝——`cli.Execute` + 真实临时 Git 仓库夹具 `testutil.NewRepoFixture` + 捕获 `RunRequest` 的确定性 `Runner` 替身，在 `t.TempDir()` 中程序化动态构造多包中文/多语言仓库（运行耗时 `< 100ms`），覆盖以下核心行为场景：
    1. **大体积中文设计文档 + 常规多包代码的 `2` 次 Carbon 收敛与同屏互证**：
       - 动态构造含主中文 `Spec`（约 `39 KiB` 裸 UTF-8 / `~26 KiB` 等效字节）、另一篇独立中文设计文档（约 `36 KiB` 裸字节 / `~24 KiB` 等效字节）与 `4` 个批次多包生产代码（约 `80 KiB` ASCII，整分支裸 `T0 + T1 > 128 KiB`）的临时仓，使用 `--spec` 指定主 `Spec` 驱动 `cr start --json` 与 `cr reply --json`：
       - 断言 `Tier 0` 首批次运行 `1` 次 `architecture` 并写入 `arch_reviewed_blob`；后续纯代码 `package_batch` 全部记录 `skip_reason: "deferred_to_holistic_final"` 跳过（且验证即使 Batch 1 首轮返回 `exit 10` 后跨进程调用 `cr reply` 推进，因 `spec_pinned` 已持久化，延迟判定依然生效）；最终 `holistic_final` 运行第 `2` 次 `architecture`，且其 `<cr_inline_production_diff>` 同时 `100%` 全文包含主 `Spec` 与全部生产代码。
       - 对照验证：当未传 `--spec` 且两篇大中文 `Spec` + 代码使并集突破 `128 KiB` 等效水位、或首批次 `architecture` 注入超时失败未盖章、或中途修改 `Spec` 清空印章使未覆盖并集突破 `128 KiB` 等效水位时，`defer_arch_to_holistic` 自动取/单向翻转为 `false` 逐批运行 Carbon，且中途翻转场景下 `holistic_final` 仍将前序跳过批次的未覆盖文件按第 1 级 `100%` 装入内联区、`allOmittedArchCovered` 保持成立。
    2. **普通中文说明文档零误触发、测试夹具归位与双语结构化标记识别**：
       - 修改 `120` 行 `README_zh.md`、`docs/user-guide-zh.md`（内含“安装方案”“常见问题”等日常散词，无结构化架构章节标记）及 `testdata/golden.txt`、`fixtures/sample.md`：驱动 `cr start --json` 断言 `architecture` 记录 `skip_reason: "no_architectural_signals"`（`0` 次调用），且自动规格发现未将 `docs/user-guide-zh.md` 误判为 `resolved_spec_path`；当与近 `160 KiB` 生产源码同改时，断言 `testdata/` 与 `fixtures/` 归入 `T2B`（`excluded_test_files` 计数准确），`docs/user-guide-zh.md` 硬剔除计入 `excluded_non_design_docs`（不出现在 `<cr_inline_production_diff>` 或 `<cr_omitted_production_files>`）且保持 `complete="true"`；
       - 在非标准路径 `proposals/sync-zh.md`（或模块子目录文档）中写入 `## 实现决策` / `## 核心不变量` 并仅改动 `2` 行：断言准确触发 `design_doc_change`、在分批模式下排入 `Tier 0` 首批次并以 `T0` 全文内联；同时验证 `docs/specs/**/spec.md` 与 `docs/test-plan.md` 绝不被误归为 `T2B`。
    3. **中途修改 `Spec`（`<= 200` 行内联溢出 vs `> 200` 行重排插队）闭环验证**：
       - 在中间代码批次 `cr reply` 中分别注入对已审 `Spec` 的小幅修改（`<= 200` 行）与大幅改写（`> 200` 行）：断言小幅修改立即清空该 `Spec` 的 `arch_reviewed_blob` 并在 `holistic_final` 以第 1 级全文重审且由 `spec` **Review Lens** 全量核查；断言大幅改写（或中途新增 `Spec`）不推进旧游标，在下一轮立即作为 `Tier 0` 批次插队运行 Carbon `architecture`。
    4. **CJK 等效预算公平性与物理硬顶 / UTF-8 边界安全验证**：
       - 构造约 `42 KiB` 裸 UTF-8 中文 `GLOSSARY.md` + `CODING_STANDARDS.md` + 未改动 `ADR`（折算等效字节 `~28 KiB <= 32 KiB` 且 `<= 48 KiB` 物理硬顶）：在 `Runner` 收到的 `architecture` 提示词中断言 `<cr_authority_docs>` `100%` 全文内联且 `omitted_authority_docs` 为空；
       - 构造超出 `160 KiB` 等效 / `240 KiB` 物理上限的单行无换行多字节中文/4 字节 Unicode 超大 Diff：断言截断结果 `utf8.ValidString` 恒为 `true`、物理字节严格 `<= 240 KiB`、且 `<cr_omitted_production_files>` 的 `patch_lines` 行号区间精确无误。
- **既有测试先例（Prior Art）**：
  - 复用 CLI 层大规模多语言 `72+` 文件动态仓库生成与 `holistic_final` 零工具重试回归测试、`architecture` 四信号激活矩阵与权威文档贪心装箱测试、以及受控分批评审的跨批溢出（spillover）与游标对账测试。

## Out of Scope

- 引入外部 Tokenizer 词表文件或发起前置大模型请求来估算 Token 数或分类文档意图（违背单二进制零依赖、`< 5ms` 确定性预编译与 `100%` 离线可测原则）。
- 新增 `config.yaml` 配置键让用户手工维护文档白名单或 CJK 折算系数。
- 将 `architecture` 默认模型从 `gemini-4-carbon-high` 降级，或裁剪、折叠任何一行生产源码与权威设计文档正文。

## Further Notes

- 实施本规格时，需同步更新跨模块协议与配置文件键树速查文档（补充 `session.json` 可选 `spec_pinned` 字段说明、文档语义四分法以及基于 CJK 等效字节与物理字节双上界的 `architecture` 内联/延迟预算约定）。
- 本规格在 [Spec 10](../10-tracked-batch-review-for-large-diffs/spec.md)、[Spec 11](../11-architecture-falsification-lens/spec.md) 与 [Spec 15](../15-scalable-architecture-lens-for-large-diffs/spec.md) 基础上做减噪与精度演进，严格遵循无后台守护进程纯 CLI 引擎架构（[ADR-0001](../../adr/0001-cli-engine-with-thin-skill-adapters.md)）、Git 追踪权威规范真相源（[ADR-0003](../../adr/0003-git-tracked-canonical-docs-and-scoped-precedents.md)）、增量作用域锁定（[ADR-0004](../../adr/0004-author-driven-session-with-delta-scope-lock.md)）及被审仓库 `100%` 物理零写入不变量（[ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)）。

## 自证伪回执

- **[P1 概念与边界]**：砍掉“任意文档改 `>= 25` 行即触发 `design_doc_change`”的粗糙行数规则并统一规格自动发现 Tier 2、激活器、分批 `Tier 0` 与 `diffpack` 的权威设计文档判定，封堵“普通中文教程被 Tier 2 误拾取为 `ResolvedSpecPath` 再反向触发 Carbon”的循环漏洞；同时将 `testdata/`、`fixtures/`、`__snapshots__/`、`*_test.txt` 归回 `T2B` 测试层（仍保持根级/文档目录 `docs/specs/**/spec.md` 与 `docs/test-plan.md` 为权威 `T0`），消除测试夹具与普通说明文档抢占 `T1` 代码预算。
- **[P2 不变量与状态演进]**：自我证伪并否决“将所有设计文档字节无条件从 `128 KiB` 延迟阈值剔除”的初版设想（该做法在主 `Spec + 代码 > 160 KiB` 时会把已审主 `Spec` 挤出终检造成“有代码无主 Spec 原文”失明，且在 Batch 1 第 2 轮或中途 spillover 改 `Spec` 清空 `arch_reviewed_blob` 时造成终检未覆盖文件爆出 `160 KiB`），收敛为**不在 `design_doc_change` 批前提前锁死 `false`、改按 `未覆盖权威 T0/T1 ∪ 当前治理主 Spec` 双上界 `<= 128 KiB 等效 / 192 KiB 物理` 动态单向判定 + `session.json` 持久化 `spec_pinned`（多篇设计文档未传 `--spec` 时 Fail-Safe 全保留不瞎猜） + 终检三级全序装箱（未覆盖 `T0/T1` 高于已覆盖主 `Spec`，确保中途单向翻转或尾轮微涨时 `allOmittedArchCovered` 恒成立）**。
- **[P3 规模算账与最坏退化]**：自我证伪“汉字按 `1` 等效字节（`0.33x`）折算”会令 `160 KiB` 纯中文膨胀至 `480 KiB`（`~130k` Tokens）逼近 `150k` TTFT 悬崖的风险，收敛为单字符正定可加 `min(utf8_bytes, 2)`（汉字 `3 -> 2`，`0.67x`）配 `1.5x` 物理裸字节硬顶（Diff `160 KiB` 等效 / `240 KiB` 物理、延迟水位 `128 KiB` 等效 / `192 KiB` 物理同步保留 `20%` 余量、权威规范 `32 KiB` 等效 / `48 KiB` 物理），将单次 Carbon 总输入严格锁死在 `1x` `~35k` Tokens、`5x` `< 75k` Tokens（`< 290 KiB` 物理 `stdin`），并在“大中文 Spec + `<= 128 KiB` 多包代码”分支上把 Carbon 调用从 `5～7` 次降至 `2` 次。
- **[P4 故障隔离与可诊断性]**：双上界截断严格在换行符或完整 UTF-8 字符边界落刀并精确维护 `patch_lines` 行号；`spec_pinned` 采用 `omitempty` 零迁移兼容历史 `session.json`（缺失时默认 `false` 保守不扣减多文档字节）；普通文档跳过与纯代码批次延迟继续分别通过 `no_architectural_signals` 与 `deferred_to_holistic_final` 清晰留痕。
- **已免疫显式权衡（Fixed Point）**：采用确定性双语结构化章节标记与 `min(utf8_bytes, 2)` 静态字节折算，而非内置几十 MB 的 BPE Tokenizer 词表或前置 LLM 意图分类（见 `Out of Scope`），以接受极小比例的近似 Token 误差与非标散文设计笔记回退，换取单二进制零体积膨胀、`< 5ms` 纯内存确定性耗时与 `100%` 离线可重现。
