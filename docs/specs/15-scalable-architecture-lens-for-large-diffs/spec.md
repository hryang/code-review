# 15: 大规模变更下 `architecture` 透镜的语言无关无损预编译、自适应分批调度与零工具超时兜底

**Status:** ready-for-agent

## Problem Statement

在真实大型变更（例如 `70+` 文件、`4,000+` 行跨模块改动）的实机评审中，即便已启用受控分批评审（Tracked Batch Review），内置 `architecture` **Review Lens** 仍会在 `600s` 超时上限处被强杀，甚至在 `holistic_final` 阶段触发 Fail-Closed（退出码 `1`）中断整场多批评审；与此同时，跨模块状态机不变量逃逸、切批失忆、依赖方向倒置与二阶副作用证伪恰恰高度依赖 `gemini-4-carbon-high` 等深度推理模型，绝不能通过降级为轻量模型或有损删减函数体代码来换取速度：

1. **首轮输入“零代码、零规范正文”迫使强推理模型沦为多轮文件搬运工**：当前 `Lead Reviewer` 之所以在 `gemini-4-carbon-high`（`600s`）下稳定不超时，是因为其首轮输入直接内联了变更补丁与各透镜报告，通常 `1～2` 轮即可收敛；而 `architecture` **Review Lens** 的首轮输入未内联任何 Diff 行或上位规范正文（仅提供文件路径清单），并沿用了面向快速模型设计的“最多 `5` 轮工具调用、第 `6` 轮输出”通用提示词。深度推理模型每执行一轮“长思维链推理 + 工具读取 + 增长上下文重传”往往耗时 `80～110s`，连续跑满 `5～6` 轮翻阅文件直接耗尽 `600s` 预算。
2. **分批模式重复串行触发与 `holistic_final` 全量盲扫叠加**：`70+` 文件、`4,000+` 行的改动拆分为 `4～5` 个 `package_batch` 后，每个代码批次几乎都会因单批生产代码改动 `>= 80` 行触发 `architecture` 激活；待全部批次通过后，`holistic_final` 又将全量 `70+` 文件原始补丁（`200+ KiB`，混杂大量测试文件与锁文件校验和噪音）从零交给 `architecture` 重新探索，且未向透镜传递前序批次已确认的 `<cr_prior_batches_digest>` 共识，全仓变更概览折叠时也未传入完整包依赖图，包导入摘要还存在仅支持 Go 语言且硬截断 `20` 个包的局限。
3. **语法正则抽骨架有损质量，且 `holistic_final` 单次超时容错过于脆弱**：若试图用语言相关的正则或语法规则仅提取“公开接口签名与关键字行”并丢弃普通函数体实现，不仅在 C++、Ruby、Kotlin、Elixir、SQL 等多语言仓库中失效，还会直接漏掉藏在普通函数体内部的吞根因错误、非原子双写、漏重置状态标志或循环内调用子进程等核心 `[P2]`/`[P3]`/`[P4]` 架构破洞；此外，当 `holistic_final` 因模型偶发陷入多轮工具循环而触及 `600s` 时，立即硬报退出码 `1` 会令前序多个批次已审清的成果功亏一篑。

## Solution

在 **100% 保持 `architecture` 默认使用 `gemini-4-carbon-high` 深度推理模型、不牺牲任何一行生产代码可见性且完全语言无关** 的前提下，将原本耗费数百秒的模型多轮翻文件 I/O 前置为本地毫秒级确定性预编译，配合按全分支生产代码净体积自适应的两阶段分批调度与零工具单轮超时兜底：

- **100% 语言无关的整文件无损分层与 `160 KiB` 首轮生产 Diff 全文内联**：
  - 绝不在任何源码文件内部用语言相关正则剪碎或丢弃函数体实现，而是仅按跨语言通用的路径约定将变更文件无损划分为三层：**`T0`（设计/规格/治理文档、接口协议定义与构建依赖清单）**、**`T1`（所有非锁文件、非测试文件的任意语言生产源码完整 Unified Diff，默认兜底包含一切未知扩展名文件）** 与 **`T2`（包管理器锁文件与测试文件——仅保留在 `<cr_diff_manifest>` 索引与磁盘补丁中按需可读，不挤占首轮内联正文预算）**。
  - 为 `architecture` 设立独立的 **`160 KiB`（约 `40k～45k` Tokens，不足 `1M` 窗口的 `5%`）整文件无损首轮内联预算 `<cr_inline_production_diff>`**，并同步内联有界上位权威规范原文 `<cr_authority_docs>`（`GLOSSARY.md`、`CODING_STANDARDS.md` 与未改动 `ADR`，预算 `<= 32 KiB`）。对于常规 `70+` 文件、`4,000～6,000` 行级变更，剥离锁文件与测试正文后的全部 `T0 + T1` 生产与设计 Diff（通常 `70～140 KiB`）可在第 `0` 轮 **100% 一字不漏全文直达**，覆盖完整度甚至高于原先让模型在 `20+` 文件时自行挑读高风险文件的策略。
  - 当超大型变更的纯 `T0 + T1` 体积超过 `160 KiB` 时，严格按整文件边界（单文件自身超 `160 KiB` 时按行与 UTF-8 字符边界安全切片）装满预算，并在 `<cr_omitted_production_files>` 中输出未内联生产文件的路径、增删行数及在 `snapshot_patch_path` 中的**精确起止行号区间（`patch_lines=start-end`）**。
  - 配套将 `architecture` 的工具调用硬预算从通用 `5` 轮收紧为 **`<= 2` 轮并行定点读取（第 `3` 轮必须停止工具调用直接输出证伪报告）**：当 `complete="true"` 时严禁重读 `snapshot_patch_path` 或已全文内联的变更文件，仅在需核实未改动的跨包上下游调用方时执行 `0～2` 轮并行点读，将单次调用耗时从 `550s+` 压缩至 `90～220s`。
- **按全分支生产 Diff 体积（`128 KiB` 水位）自适应的两阶段分批调度**：
  - **中小及常规大分支（初始全分支 `T0 + T1` 无损 Diff `<= 128 KiB`，预留 `32 KiB` 多轮修复增长余量，覆盖典型 `72` 文件 / `4,000+` 行变更）**：中间 `package_batch` 阶段仅在当批命中 `design_doc_change`（即 `Tier 0` 设计/规格文档批）时前置激活 `architecture` 左移拦截带病方案，其余纯代码批次统一标记 `skip_reason: "deferred_to_holistic_final"` 交由快速的常规透镜审清局部逻辑；待全部文件游标追平后，在 `holistic_final` 阶段一次性将**整分支 `100%` 无损 `T0 + T1` 全文 Diff + 全仓无截断多语言包依赖图 + `<cr_prior_batches_digest>`** 交给 `gemini-4-carbon-high` 完成唯一一次全局四平面证伪（整场评审仅运行 `1` 次、至多 `2` 次 Carbon `architecture`）。
  - **超巨型纯生产代码分支（初始全分支 `T0 + T1` 无损 Diff `> 128 KiB`，如万行级纯生产代码重构）**：各 `package_batch`（单批 `<= 1,200` 行，本批 `T0 + T1` 恒远小于 `160 KiB`，必为 `complete="true"`）保持既有四信号激活，在首轮全文无损内联下与其他透镜并发 `1～2` 轮快跑审透每一行生产代码，并将各批 `architecture` 产出的有效架构结论摘要（`<cr_prior_arch_digest>`，独立 `<= 4 KiB` 预算）滚动汇入 `holistic_final`，与 `160 KiB` 核心跨包文件全文及 `<cr_omitted_production_files>` 精确行号索引合龙，确保任意规模下 **零生产代码行漏审**。
- **消除 `holistic_final` 上下文盲区 + 同模型“零工具单轮推理”超时兜底重试**：
  - 修复 `holistic_final` 透镜提示词缺失 `<cr_prior_batches_digest>` 与全仓概览折叠未传完整依赖图的问题；将 `architecture` 的包导入关系摘要升级为复用多语言无 `cap=20` 数量截断的导入图与环检测（覆盖 Go、TypeScript/JavaScript、Python、Rust，对其他任意语言作为可选辅助提示自然退化、完全依靠无损内联生产 Diff 兜底）。
  - 当 `architecture` 在 `holistic_final` 首次执行因工具循环超时（`ErrTimeout`）且外层上下文未取消、同时满足**内存生产覆盖完备条件**（本次 `complete="true"`，或前序 `package_batch` 已逐批执行过 `architecture` 覆盖）时，不降级模型、不立即抛出退出码 `1`，而是继续使用同一 `gemini-4-carbon-high` 模型自动发起 **1 次严禁调用任何工具的单轮直出重试**（超时取 `min(透镜配置超时, 240s)`）；仅当零工具单轮推理仍失败或内存覆盖不完备时，才严格 Fail-Closed 返回退出码 `1`。

## User Stories

1. 作为人类开发者或 **Author Agent**，我希望面对 `72` 个文件、`4,000+` 行改动的合并请求运行 `cr start` 时，`architecture` **Review Lens** 继续使用 `gemini-4-carbon-high` 深度推理模型并在单次预算内稳定完成四平面反例证伪，不再频繁触及 `600s` 超时或导致 `holistic_final` 报退出码 `1` 中断评审。
2. 作为多语言技术栈开发者，我希望 `architecture` 的首轮预编译机制对 Go、TypeScript、Python、Rust、C++、Java、Kotlin、Ruby、Elixir、SQL、Terraform 等**任何编程语言**均无差别生效，绝不因为某种语言没有专用语法解析器就丢失函数体代码或跳过架构审查。
3. 作为对评审深度有严格要求的仓库维护者，我希望预编译内联完整保留生产源码文件与设计文档中的**每一行函数体实现与状态迁移细节**（绝不用正则只抽公开签名而裁掉内部逻辑），以便藏在私有辅助函数内部的吞根因错误、非原子写盘、漏重置标志位或循环内雪崩调用依然能被 `100%` 揪出。
4. 作为人类开发者，我希望大体积锁文件（如 `go.sum`、`pnpm-lock.yaml`、`Cargo.lock`）与测试文件正文不会挤占 `architecture` 宝贵的首轮内联上下文预算，同时测试文件的路径、增删行数与领域标签依然完整展示在 `<cr_diff_manifest>` 中供必要时按需点读，以便把首轮注意力 `100%` 集中于设计文档、构建配置与生产源码。
5. 作为 `Spec` 驱动开发的实践者，我希望位于 `docs/specs/**/spec.md`、`docs/test-plan.md` 等路径的设计与规格文档永远被优先识别为最高优先级 `T0` 文档全文内联，绝不会因路径或文件名含有 `spec` 或 `test` 字样被误判为普通测试代码文件而剥离正文。
6. 作为人类开发者，我希望 `architecture` 在第 `0` 轮输入中直接获得有界内联的上位权威文档原文（`GLOSSARY.md`、`CODING_STANDARDS.md` 与未改动的 `ADR`），以便省去每次启动后固定耗费近百秒去逐个读取规范文档的首轮工具往返。
7. 作为 **Author Agent**，我希望当本轮作用域内的全部生产代码与设计文档 Diff 均已 `100%` 无损内联（`complete="true"`）时，提示词明确告知 `architecture` 严禁重复读取磁盘上的 `.patch` 快照或已全文展示的文件，并将工具探索严格收敛在 `<= 2` 轮并行跨包调用方点读以内、第 `3` 轮直接输出结论，以便把深度模型的算力全部花在反例推演而非重复 I/O 上。
8. 作为面对超万行纯生产代码巨型重构的开发者，我希望当纯生产与设计 Diff 超过 `160 KiB` 内联上限时，引擎严格按**整文件边界**（绝不把多个普通文件切得支离破碎或截断多字节 UTF-8 字符）装满高优先级文件，并为未装入的剩余生产文件提供在 `snapshot_patch_path` 中的**精确起止行号（`patch_lines=start-end`）**，以便模型在 `1～2` 轮并行区间读取内即可精准补齐剩余上下文。
9. 作为大型变更的评审发起者，我希望当整分支的生产与设计 Diff 总量在 `128 KiB` 安全水位以内时，分批模式的纯代码 `package_batch` 自动将 `architecture` 延迟至 `holistic_final` 一次性基于 `100%` 无损全局生产 Diff 执行（而含 `design_doc_change` 的方案批次仍前置激活左移纠偏），以便把 `70+` 文件分支上的 Carbon 调用从 `5～6` 次串行压缩为 `1～2` 次且不损失任何全局视野。
10. 作为超巨型万行纯生产代码分支的维护者，我希望当整分支初始生产与设计 Diff 超过 `128 KiB` 时，各 `package_batch`（每批生产 Diff 均完整装入 `160 KiB`）继续按四类结构信号并发运行 `architecture` 审透每批内部函数体，并将前序批次产出的架构结论摘要自动带入 `holistic_final`，以便即使单次终检窗口装不下全仓十多万字代码，整分支每一行生产代码也已被 Carbon `100%` 无损覆盖。
11. 作为 `Lead Reviewer` 与 `holistic_final` 阶段的透镜，我希望在 `holistic_final` 提示词中同时收到 `<cr_prior_batches_digest>` 前序批次已定案的 **Rebuttal** 共识/跨包建议摘要，以及基于全仓完整依赖图折叠的 `<cr_global_change_overview>`（且跨包导入摘要不再受仅限 Go 语言与 `20` 个包上限截断），以便终检不会对前序批次已豁免的设计权衡重复开单，也能看清跨 `20+` 个包与多语言模块的环形依赖（SCC）或层级倒置。
12. 作为人类开发者，我希望当 `architecture` 在 `holistic_final` 因偶发工具循环跑飞触及 `600s` 超时、但全分支生产代码覆盖已在内存中完备时，系统自动用同一个 `gemini-4-carbon-high` 模型执行 **1 次零工具单轮推理重试**（有界短超时），成功后平滑恢复评审而非立刻报退出码 `1` 废弃前序多批进度；而若我主动按下 `Ctrl-C` 取消命令，则立即退出绝不触发重试。
13. 作为 CI 门禁维护者，我希望当 `holistic_final` 中的 `architecture` 在零工具单轮重试后依然失败/超时（或存在未内联且未在分批阶段审过的生产文件盲区时发生超时），引擎依然严格保持 Fail-Closed 返回退出码 `1` 并完整保留已落盘的 `batch_coverage.json` 进度，以便绝不静默放行未经完整架构把关的假绿结果。
14. 作为配置显式设了 `lenses.architecture.always: true` 的开发者，我希望即使某次提交仅修改了测试文件（`T0 + T1` 为空），`architecture` 也能自动回退内联测试文件 Diff（至多 `160 KiB`），避免收到空白变更上下文。
15. 作为可观测性使用者，我希望当 `holistic_final` 触发零工具重试时，本地遥测事件流 `events.jsonl` 清晰记录首次超时与重试恢复/失败的诊断码与耗时，以便通过 `cr stats` 和日志一步定位慢查询分布。
16. 作为 `cr` 维护者，我希望在零新增 `config.yaml` 配置键、零静态巨型测试夹具文件入库的前提下，通过程序化动态生成 `72+` 文件多语言大 Diff 仓库与 `cr eval --subset architecture` 离线及真机黄金评测集，客观证明改进后的检出召回率与干净负样本零误报率保持 `100%`。

## Implementation Decisions

- **零新增配置键与定量推导的内存预算常数**：
  - 本规格不向 `config.yaml` 增加任何新配置键，维持 `lenses.architecture` 既有 `model: gemini-4-carbon-high` 与 `timeout: 600s` 默认值。
  - 核心定量预算常数推导：
    1. **首轮无损生产与设计 Diff 内联上限 `160 KiB`（`163,840` 字节）**：约折合 `40k～45k` Tokens；加上提示词骨架、伴生四平面原则与上位规范后总输入约 `52k～58k` Tokens，不足 `gemini-4-carbon-high` `1M` 上下文窗口的 `6%`，远低于 `150k` Tokens 首字延迟拐点，同时足以 `100%` 无损容纳常规 `70～100` 文件 / `4,000～6,000` 行合并请求剥离锁文件与测试正文后的全部生产与设计 Diff。
    2. **分批模式延迟调度安全水位 `128 KiB`（`131,072` 字节）**：取内联上限 `160 KiB` 的 `80%`，为多轮 `cr reply` 修复期间可能新增的生产代码预留 `32 KiB`（约 `700～900` 行）无损增长缓冲，确保延迟至 `holistic_final` 的分支在终检时极大概率仍满足 `complete="true"` 全文一次装入。
    3. **上位权威规范原文内联上限 `32 KiB`（`32,768` 字节）**：按 `GLOSSARY.md` → `CODING_STANDARDS.md` → 架构蓝图 → 未在本轮改动的既有 `ADR` 顺序整篇（UTF-8 安全边界）装入 `<cr_authority_docs>`；超出 `32 KiB` 的剩余 `ADR` 仅保留路径列表供按需读取。
    4. **多语言包导入拓扑摘要上限 `8 KiB`（`8,192` 字节）** 与 **跨批架构结论摘要上限 `4 KiB`（`4,096` 字节）**：按单条导入摘要 `~70～110 B/pkg` 计算，`1x` 常规变更（`10～25` 个包）占 `0.8～2.5 KiB`，`5x` 大型变更（`70～90` 个包）占 `5.5～8.0 KiB`，`8 KiB` 可在不截断 `20+` 包的前提下锁死上界；跨批架构摘要直接复用既有 `priorDigestMaxBytes = 4096`（`~120～180 B/条`，容纳 `22～34` 条跨批结论，覆盖 `1x` `2～5` 条与 `5x` `15～25` 条场景）。两者均采用 UTF-8 字符边界安全裁剪并输出显式省略计数。
    5. **零工具单轮 Carbon 重试超时上限 `min(透镜配置超时, 240s)`**：单轮 `< 58k` Tokens 无工具 Carbon 推理在 `1x` 常规规模实测约 `75～140s`、`5x` 极限规模约 `140～190s`；取 `240s` 提供 `1.3～1.7x` 抖动余量，同时将默认 `600s` 透镜的最坏双阶段总耗时封顶在 `840s`（且尊重更短的显式/测试超时配置）。

- **100% 语言无关的整文件 Diff 三层分类与无损装箱协议**：
  - 将待审 Unified Diff 按 `diff --git` 文件块切分为独立文件切片，同时记录每个文件切片在磁盘完整快照补丁中的 `1`-based 精确起止行号（`start_line` 与 `end_line`）。
  - **严格优先级的三层语言无关分类（严禁解析或删减文件内部函数体代码）**：
    1. **`T0`（设计/规格/治理/契约与构建清单，最高优先级）**：优先判定——凡命中本轮修改的设计/规格/治理文档（含 `*.md`、`*.rst`、`*.adoc`、`*.txt` 形式的 `Spec`、`ADR`、测试计划与规范文档，**必须在测试文件判定前先行匹配，严禁将 `docs/specs/**/spec.md` 或 `test-plan.md` 误归入测试代码**）、显式接口契约定义（`*.proto`、`*.graphql`、OpenAPI/Swagger、`*.sql`）以及构建/依赖配置清单（非锁文件，如 `go.mod`、`package.json`、`Cargo.toml`、`pyproject.toml`、`CMakeLists.txt`、`Makefile`、`Dockerfile` 等），一律归入 `T0`。
    2. **`T2A`（包管理器锁文件与校验和清单，首轮正文排除）**：通用锁文件名（`go.sum`、`go.work.sum`、`package-lock.json`、`npm-shrinkwrap.json`、`pnpm-lock.yaml`、`yarn.lock`、`bun.lock`、`Cargo.lock`、`poetry.lock`、`uv.lock`、`Pipfile.lock`、`Gemfile.lock`、`composer.lock`、`Podfile.lock`、`gradle.lockfile`、`flake.lock`、`mix.lock`、`pubspec.lock` 等）归入 `T2A`，其关键依赖变更由既有 `dependency_diff_highlights` 呈现。
    3. **`T2B`（非文档类测试源码文件，首轮正文排除、保留清单索引）**：不属 `T0`/`T2A`、且路径符合跨语言通用测试代码命名约定（`*_test.*`、`*.test.*`、`*.spec.*`、`test_*.*`、`*_tests.*`，或位于 `/test/`、`/tests/`、`/__tests__/`、非文档 `/spec/` 目录下）的源码文件归入 `T2B`；其在 `<cr_diff_manifest>` 中的条目与行号区间完整保留。
    4. **`T1`（默认兜底的全语言生产源码文件，核心优先级）**：除 `T0`、`T2A`、`T2B` 之外的**一切文件**（无论 Go、TS/JS、Python、Rust、C/C++、Java、Kotlin、Scala、Ruby、Elixir、Swift、C#、Zig、Lua、Shell、Terraform 或无扩展名脚本）默认全数归入 `T1`，保留 `100%` 原始 Unified Diff Hunk。
    5. **纯测试变更兜底**：当显式强制激活（如 `always: true`）且 `T0 + T1` 为空而 `T2B` 非空时，自动将 `T2B` 提升为待装箱集合，避免输出空 Diff。
  - **整文件无损贪心装箱与精确偏移索引**：
    - 按 `T0` 在前、`T1` 在后（`holistic_final` 阶段各层内部均**优先排列尚未具备 `arch_reviewed_blob == current_blob` 正向覆盖的文件**，确保前序因 `< 80` 行无信号跳过、延迟策略切换或跨批溢出而未审的文件优先进入首轮内联区，仅将已覆盖文件挤入 `<cr_omitted_production_files>`；其次 `T1` 内部再按命中契约/边界信号或跨包边关联目录的文件优先，最终按路径字典序稳定决胜）依次整文件装入 `<cr_inline_production_diff complete="true|false">`，直至下一整文件超出 `160 KiB`：
      - 若全部 `T0 + T1` 文件均完整装入，标记属性 `complete="true"`；
      - 若首个超大文件自身即超过 `160 KiB`，按行边界与 UTF-8 安全边界截取前 `160 KiB` 内联，标记 `complete="false"`，并将该文件剩余未展示行区间（`patch_lines=<next_line>-<end_line>`）连同其余未装入的 `T0/T1` 文件一并写入 `<cr_omitted_production_files>`（每条格式包含文件路径、状态、`+added/-deleted` 及在 `snapshot_patch_path` 中的精确 `patch_lines=<start_line>-<end_line>`）；
      - 同时在块头摘要注明已折叠排除的 `T2A` 锁文件数与 `T2B` 测试文件数。

- **`architecture` 专属紧凑工具轮次契约（`<= 2` 轮工具调用）**：
  - 在 `BuildLensPrompt` 中针对 `architecture` **Review Lens** 替换通用 `5` 轮工具探索说明，输出与内联完备度绑定的专属执行约束：
    - 当 `complete="true"` 时：明确声明作用域内全部非测试、非锁文件变更与核心上位规范已 `100%` 原文内联，**严禁调用工具读取 `snapshot_patch_path` 或重复全文读取已内联文件**；仅在确需核查未出现在 Diff 中的跨包上下游调用方或被引用定义时，允许执行**至多 `2` 轮并行只读工具调用**，最迟在**第 `3` 轮**必须停止一切工具调用并直接输出完整 Markdown 证伪报告（若内联上下文已足够证伪或确认无破洞，第 `1` 轮直接零工具输出）。
    - 当 `complete="false"` 时：引导模型优先利用 `<cr_omitted_production_files>` 给出的精确 `patch_lines` 行号区间在 `1～2` 轮并行区间读取内补齐未内联生产文件及关键调用方，严禁从头线性分块扫描整个 `.patch` 文件，最迟在第 `3` 轮直接输出完整报告。

- **多语言无截断包依赖拓扑摘要与 `holistic_final` 上下文补齐**：
  - **统一多语言导入图（消除仅限 Go 与 `cap=20` 硬截断）**：将 `architecture` 知识包中的 `package_imports` 升级为统一复用与分批规划器同源的多语言轻量导入扫描与 Tarjan 强连通分量（SCC）环检测能力（原生支持 Go、TypeScript/JavaScript、Python、Rust，移除 `20` 个包截断上限，改按 `8 KiB` 字节预算优先输出：① 检测到的跨包循环依赖 SCC；② 变更包之间的跨目录依赖边与核心边界标准库导入；超出 `8 KiB` 时按目录折叠并附精确省略边数）。对于无内置导入语法解析器的其他任意语言，`package_imports` 为空时不产生任何警告或降级，模型直接依据无损内联的 `<cr_inline_production_diff>` 审查模块依赖。
  - **补齐 `holistic_final` 透镜上下文**：
    1. 在 `runHolisticFinalPass` 构建 `<cr_global_change_overview>` 时，当总文件数或目录数较大需要折叠时传入 `BuildFullPackageGraph` 构建的完整包图（不再传空计划 `nil`），确保折叠保留关键拓扑结构；
    2. 将 `<cr_prior_batches_digest>` 透传至 `RepoContextSummary` 并在 `holistic_final` 阶段的 `BuildLensPrompt`（覆盖 `architecture` 与 `spec`）中渲染，使终检透镜知晓前序各批已采纳的 **Rebuttal** 裁决与已报出的跨包建议，避免跨阶段重复挑刺。

- **受控分批模式下的两阶段自适应 `architecture` 调度、正向逐文件覆盖账本与跨批架构摘要合龙**：
  - **调度策略与覆盖证明严格解耦（消除黏性误判与跨切片盲区）**：
    1. **调度标记 `defer_arch_to_holistic`**：在分批启动规划阶段计算全分支相对于 `base_tree_sha` 的 `T0 + T1` 无损 Diff 总字节数，确定 `defer_arch_to_holistic = (total_t0_t1_bytes <= 128 KiB)`。**重算触发条件**：每当 `holistic_final_done == true` 后同一分支新增变更重新开启评审周期（即使旧文件仍命中 `HasMatchingPriorRecord == true`），立即重置 `defer_arch_to_holistic = nil` 重新评估；且在同一周期内，若当前 `defer_arch_to_holistic == true` 但分支扩张使 `total_t0_t1_bytes > 128 KiB`，立即单向翻转为 `false`（已为 `false` 后本周期内不再回摆为 `true`）。
    2. **正向覆盖账本 `files[*].arch_reviewed_blob` 与 `Round1Request.ArchCoveredFiles`**：绝不将 `defer_arch_to_holistic == false` 等同于全量已覆盖。仅当某批次 `architecture` **Review Lens** 真实执行且 `status == "ok"` 时，才在推进该批游标时写入对应文件的 `arch_reviewed_blob = current_blob`（`no_architectural_signals` 跳过、批内非致命超时/报错、跨批 spillover 未审文件、基线漂移或 GC 缺失重置均清空/留空）；在 `holistic_final` 中将 `arch_reviewed_blob == current_blob` 的已审文件列表经 `Round1Request.ArchCoveredFiles`（零值 `nil` 严格 Fail-Closed）传入审查编排层。
    3. 当 `defer_arch_to_holistic == true` 时：在 `package_batch` 阶段，若 `lenses.architecture.always` 为 `false` 且未命中 `design_doc_change` 信号（纯代码批次），`architecture` 跳过并记录 `skip_reason: "deferred_to_holistic_final"`；若当批命中 `design_doc_change`（含 `Spec`/`ADR` 变更的 `Tier 0` 批次）或显式配置了 `always: true`，则仍在当批前置激活拦截方案破洞。最后在 `holistic_final` 阶段基于整分支完整 `T0 + T1` Diff 运行全局 `architecture` 终检。
    4. 当 `defer_arch_to_holistic == false`（超巨型纯生产代码分支，`> 128 KiB`）或任意批次实际运行了 `architecture` 时：各 `package_batch` 维持既有四类结构信号激活 `architecture`（每批生产 Diff 均在首轮全文无损内联下并发快跑）；同时每当某个批次清零推进时，从当批已确认归属 `architecture` 来源的 **Finding**（含未阻塞的 `advisory`、已修复的 `blocking` 标题及已采纳的 **Rebuttal** 共识）提取单行结构化条目汇总为 `<cr_prior_arch_digest>`（UTF-8 安全封顶 `4 KiB`），注入 `holistic_final` 的 `architecture` 提示词中辅助跨批不变量合龙。

- **`holistic_final` 超时后的同模型“零工具单轮推理”兜底重试契约**：
  - **精确触发条件**：仅当同时满足以下 4 项条件时触发 **至多 `1` 次** 零工具重试：
    1. 当前处于 `BatchPhase == "holistic_final"` 且执行角色为内置/技能型 `architecture` **Review Lens**；
    2. 首次运行失败原因为子进程超时（`ErrTimeout`），且**外层父 `ctx.Err() == nil`**（用户主动 `Ctrl-C` 或父级取消时严禁重试，必须立即退出）；
    3. **正向内存/历史生产覆盖完备不变量成立**：即本次提示词满足 `complete="true"`（整分支 `100%` 生产与设计 Diff 已在内存提示词中），**或者** `<cr_omitted_production_files>` 中的**每一个溢出文件均在 `Round1Request.ArchCoveredFiles` 中具备正向 `arch_reviewed_blob == current_blob` 证明**（对 `< 80` 行无信号跳过未内联、批内 `architecture` 超时/失败、跨批 spillover 未审或零值请求一律 Fail-Closed 严禁盲审重试）；
    4. 重试预算大于 `0`：重试超时设为 `min(透镜配置超时, 240s)`（既将默认 `600s` 透镜的单轮直出兜底控制在 `240s` 内，又尊重单测或用户显式配置的更短超时如 `5s`）。
  - **重试执行与可观测性**：
    - 重试**保持同一 Runner 与同一配置模型**（默认 `gemini-4-carbon-high`，绝不暗中降级模型），仅在提示词尾部覆盖注入最高优先级 `<cr_zero_tool_retry_override>` 指令：**严禁调用任何文件读取、搜索或终端工具，完全基于当前提示词内已内联的 `<cr_inline_production_diff>`、`<cr_authority_docs>`、`package_imports`、`<cr_global_change_overview>` 与 `<cr_prior_batches_digest>` 在单轮回复中直接输出 `[P1..P4]` 证伪报告**（并开启 `Ephemeral` 自动回收临时无头对话）。
    - 遥测账本 `events.jsonl` 先如实记录首次 `status: "timeout"` 调用事件，再独立记录重试调用事件（携带 `skip_or_error_code: "zero_tool_retry_ok"` 或 `"zero_tool_retry_failed"`）：若重试成功产出非空报告，则清除首次 `architecture` 超时警告、将该报告正常交由 `Lead Reviewer` 仲裁，会话不触发 `checkMandatoryHolisticLenses` 错误；若重试仍超时、报错或返回空报告，则维持 Fail-Closed 返回退出码 `1`（报错摘要清晰注明首次超时与零工具重试失败原因），已落盘的 `batch_coverage.json` 保持完好可续。

## Testing Decisions

- **好测试的核心判准**：
  - 全部默认测试 `100%` 离线、零真实大模型调用、零外网依赖、零静态巨型夹具文件污染 Git 仓库，统一在最高层外部边界断言可观测行为（传给外部 `Runner` 边界的 `RunRequest` 提示词无损完整性与字节上界、CLI `stdout` `--json` 契约、进程退出码 `0/10/20/1`、`events.jsonl` 遥测记录、`batch_coverage.json` 进度保持以及被审仓库字节哈希 `100%` 零变化）。
- **唯一主测试接缝（Primary Seam）与大体积多文件用例构造策略**：
  - 复用既有顶层 `cli.Execute` 命令入口 + 真实临时 Git 仓库夹具 `testutil.NewRepoFixture` + 捕获 `RunRequest` / 可脚本化注入首次 `ErrTimeout` 的确定性 `Runner` 替身（辅以 `cr eval --subset architecture` 黄金评测集接缝），在 `t.TempDir()` 中通过紧凑 Go 循环程序化动态生成 `72+` 文件、`4,200+` 行多语言真实 Git 变更（运行耗时 `< 100ms`），覆盖以下核心场景：
    1. **多语言 `72+` 文件 / `4,200+` 行无损内联与路径分类防误判测试**：程序化生成包含 `36` 个跨语言生产源码文件（覆盖 `.go`、`.ts`、`.py` 以及无内置导入解析器的 `.cpp`、`.rb`、`.sql`，在普通私有函数体内部埋入特征哨兵代码行）、`34` 个配套测试文件（`*_test.go`、`*.spec.ts`、`test_*.py`）、大体积锁文件（`pnpm-lock.yaml`、`go.sum`）以及名字含 `spec`/`test` 的设计规格文档（`docs/specs/15-demo/spec.md`、`docs/test-plan.md`）与 `ADR`：
       - 驱动 `cli.Execute("start", "--json")` 并在 `Runner` 边界断言：`docs/specs/15-demo/spec.md`、`docs/test-plan.md` 与全部 `36` 个多语言生产文件（含 `.cpp`/`.rb` 函数体内的哨兵代码行）`100%` 一字不漏出现在 `architecture` 的 `<cr_inline_production_diff complete="true">` 中；锁文件与测试文件正文 `0` 字节混入该内联块（测试文件仍完整保留在 `<cr_diff_manifest>` 中）；`<cr_authority_docs>` 已内联未改动 `ADR` 与规范原文；提示词包含 `<= 2` 轮紧凑工具预算指令；
       - 断言多语言 `package_imports` 包含超过 `20` 个包时无 `cap=20` 截断，且正确标出构造的跨包循环依赖（SCC）。
    2. **分批模式 `<= 128 KiB` 延迟终检 vs `> 128 KiB` 逐批并发 + 精确行号溢出索引测试**：
       - 在 `T0 + T1 <= 128 KiB` 的 `72` 文件大变更上：断言含 `Spec` 改动的 `Tier 0` 批次前置运行 `architecture`，后续纯代码 `package_batch` 均记录 `skip_reason: "deferred_to_holistic_final"` 跳过，最终在 `holistic_final` 仅运行 `1` 次全局 `architecture`（且提示词完整包含 `<cr_prior_batches_digest>` 与带依赖图的 `<cr_global_change_overview>`）后收敛至 `APPROVED (exit 0)`；
       - 将程序化生成的纯生产源码扩大至 `> 180 KiB`：断言 `defer_arch_to_holistic == false`，各 `package_batch` 均正常激活 `architecture` 且各自 `complete="true"` 全文无损内联；`holistic_final` 中 `<cr_inline_production_diff complete="false">` 严格按整文件（及 UTF-8 安全）边界控制在 `<= 160 KiB`，且 `<cr_omitted_production_files>` 列出的每个溢出文件 `patch_lines=start-end` 与磁盘上真实 `round-N.patch` 中该文件 `diff --git` 块的起止行号逐行精确一致，同时携带 `<cr_prior_arch_digest>`。
    3. **`holistic_final` 超时零工具单轮 Carbon 重试、取消不重试与双败 Fail-Closed 测试**：
       - 在 `holistic_final` 为 `architecture` 首次调用注入 `runner.ErrTimeout`、第二次调用断言收到同一 `gemini-4-carbon-high` 模型与 `<cr_zero_tool_retry_override>` 零工具约束并返回有效架构发现：断言会话不报 `exit 1`，发现正常被 `Lead Reviewer` 立案为 `blocking`（`exit 10`）或无问题放行（`exit 0`），且 `events.jsonl` 准确记录首次 `timeout` 与重试 `zero_tool_retry_ok` 两条调用事件；
       - 验证当外层 `ctx` 已取消时超时绝不触发重试；验证当首次与零工具重试双双超时、或在不满足内存完备覆盖条件（故意构造延迟后中途扩写超 `160 KiB` 使 `complete="false"`）下超时，严格 Fail-Closed 返回 `exit 1` 且完整保留 `batch_coverage.json`。
    4. **黄金评测集防质量退化门禁（`cr eval --subset architecture`）**：
       - 断言既有 `arch-01`、`arch-02`（普通函数体内部吞根因错误）、`arch-03` 全绿；
       - 在评测集目录新增多语言抗噪黄金正样本 `arch-04`（在非 Go 语言生产函数体内部埋入真实 `[P2]` 状态重置破洞，并附带多文件测试与锁文件 Diff 噪音），断言离线 `cr eval --subset architecture` 与按需真机评测（`-tags=eval_suite`）下正样本检出率与负样本零阻塞率均保持 `100%`。
- **既有测试先例（Prior Art）**：
  - 复用分批评审套件中的程序化多包仓库生成夹具、CLI 端到端批次推进与 `holistic_final` 门禁测试、`architecture` 信号矩阵与上下文包测试、以及 `testdata/eval/arch-*.yaml` 离线/真机评测框架。

## Out of Scope

- 将 `architecture` 默认模型从 `gemini-4-carbon-high` 降级为轻量模型，或在超时重试时静默降级至弱推理模型（会直接牺牲隐蔽状态机破洞与二阶反例检出能力）。
- 使用语言相关的正则表达式或 AST 抽取“仅含公开函数签名/结构体标签的残缺代码骨架”并裁掉生产函数体内部实现（会破坏语言无关性并漏检函数体内的 `[P2]`/`[P3]`/`[P4]` 架构缺陷）。
- 在 `cr` 内置涵盖数十种语言的重量级跨文件全语义编译器前端或 LSP 守护进程。
- 修改外部 `agy` CLI 二进制本身以增加原生 `--max-turns` 命令行参数。

## Further Notes

- 实施本规格时，需同步在跨模块协议与配置文件键树文档中更新受控分批评审阶段 `architecture` 的自适应 `deferred_to_holistic_final` 跳过语义及遥测 `zero_tool_retry_ok` / `zero_tool_retry_failed` 诊断码说明。
- 本规格在既有 [Spec 10](../10-tracked-batch-review-for-large-diffs/spec.md) 与 [Spec 11](../11-architecture-falsification-lens/spec.md) 基础上演进，严格遵守无后台守护进程纯 CLI 架构（[ADR-0001](../../adr/0001-cli-engine-with-thin-skill-adapters.md)）及被审仓库 `100%` 物理零写入不变量（[ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)）。

## 自证伪回执

- **[P1 概念与边界]**：自我证伪并否决“按语法正则抽接口签名骨架、折叠普通函数体”的初版设想（该方案对 C++/Ruby/SQL 等非内置语言有损且会漏检 `arch-02` 式函数体内吞错误与状态机漏写），收敛为 **100% 语言无关的整文件三层无损分类（`T0` 设计与清单 / `T1` 默认兜底全语言生产源码 / `T2` 锁文件与测试代码）**，且零新增 `config.yaml` 配置键。
- **[P2 不变量与状态演进]**：封堵 5 处逃逸——① `T0` 文档分类严格先于 `T2B` 测试路径匹配，杜绝 `docs/specs/**/spec.md` 或 `test-plan.md` 被误判为测试文件剥离正文；② 调度标记 `defer_arch_to_holistic` 与正向覆盖账本 `arch_reviewed_blob` 彻底解耦：`holistic_final_done` 重开或周期内扩张超 `128 KiB` 时重算/单向翻转调度策略为 `false`，且 `holistic_final` 优先内联尚未被 `architecture` 覆盖的文件；③ 零工具重试严格以 `complete="true"` 或“全部 `<cr_omitted_production_files>` 均具备正向 `arch_reviewed_blob == current_blob`”且外层 `ctx.Err() == nil` 为前提，杜绝 `< 80` 行跳过、批内超时/报错、spillover 或零值请求导致的盲审假绿与 `Ctrl-C` 阻塞；④ 补齐 `holistic_final` 缺失的 `<cr_prior_batches_digest>` 与 `BuildFullPackageGraph`，消除终检重复挑刺已豁免权衡；⑤ 跨切片新启评审不复用过期 `defer_arch_to_holistic`。
- **[P3 规模算账与最坏退化]**：`72` 文件 / `4,000+` 行变更剥离锁文件与测试正文后 `T0 + T1` 实算约 `70～140 KiB`，`160 KiB`（`~42k` Tokens）+ `32 KiB` 权威规范（`~8k` Tokens）+ `8 KiB` 导入摘要（`1x` `10～25` 包 `0.8～2.5 KiB`、`5x` `70～90` 包 `5.5～8.0 KiB`）+ `4 KiB` 跨批摘要（复用 `priorDigestMaxBytes = 4096`，`22～34` 条）总输入 `< 61k` Tokens（占 `1M` 窗口 `< 6%`），配合 `<= 2` 轮定点工具预算与自适应单次 `holistic_final` 调度，将整场 `72` 文件评审的 Carbon 调用从 `5～6 次 × 600s 超时` 压缩至 `1～2 次 × 90～220s`；超 `160 KiB` 巨型纯生产代码按整文件装满并输出精确 `patch_lines` 行区间消除线性盲扫。
- **[P4 故障隔离与可诊断性]**：`holistic_final` 零工具重试采用 `min(配置超时, 240s)`（单轮 `< 58k` Token 推理 `1x` `75～140s`、`5x` `140～190s`，留 `1.3～1.7x` 余量并尊重短超时配置与测试），在 `events.jsonl` 双事件记录首次超时与 `zero_tool_retry_ok` / `zero_tool_retry_failed`，双败时 Fail-Closed（退出码 `1`）并保留 `batch_coverage.json` 检查点与双阶段根因摘要。
- **已免疫显式权衡（Fixed Point）**：选择在首轮 `stdin` 多传输 `100～190 KiB` 纯文本无损生产 Diff 与权威规范（单次多约 `30k～48k` 输入 Tokens），换取砍掉 `gemini-4-carbon-high` `4～5` 轮每轮 `80～110s` 的高延迟多轮翻文件循环、保持 `100%` 语言无关与零函数体信息损失。
