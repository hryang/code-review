# 24: `cr v2` 强类型四阶段评审引擎（`Compile -> Hunt -> Falsify -> Prove`）

**Status:** accepted

## Problem Statement

在 `Spec 23`（`84d9e2c`）之后，`internal/reviewer` 仍残留 `20,527` 行生产 Go 代码，承载着 7 路内置 Markdown 透镜、6 分支吸收路由、Markdown 正则预提取及确认式 `Lead Reviewer`。对照 `openai/codex` 源码（`codex-rs`）与本地评测事实存在四项结构性瓶颈：

1. **多透镜冗余与 Markdown 转换税**：上游自由文本经正则提取再交给零工具确认式裁判，既丢失强类型置信度/维度字段，又在无争议与多透镜之间反复消耗冷启动 Token。
2. **`CodexRunner` 安全与计费缺陷**：`--add-dir` 在 `codex-rs` 中语义为 `additional_writable_roots`，违背只读隔离；`cached_input_tokens` 与 `cache_write_input_tokens` 漏采导致成本虚高且命中率为 `0%`；`gpt-6*` 模型缺失 200k 窗口与精确单价表；未启用 `--ephemeral`、`web_search="disabled"`、`--disable collab`。
3. **缺少多语言作用域与增量因果硬边界**：非 Go 语言在上下文编译期缺乏函数级 enclosing scope；根目录之外的 `subdir/AGENTS.override.md` / `AGENTS.md` 未被发现；未改动的 `R0/R1` 参考上下文与改动 hunk 边界不够显式，易诱发 `offDiff` 误报。
4. **缺少原生基准闭环**：缺乏直接消费 Validation Bench 任务并导出标准 `review.json` 的只读 CLI 入口。

## Solution

依据 [ADR-0015](../../adr/0015-clean-slate-v2-compile-hunt-falsify-prove-pipeline.md)，在 `v2` 分支以四阶段强类型 JSON 流水线重写评审核心，保留零写仓快照、`*os.Root` 状态隔离、四大薄 CLI Runtime（`agy`/`claude`/`codex`/`qodercli`）、多轮 `session` 账本与 `verify` 沙箱执行器：

1. **Stage 0 — `Compile`（纯 Go，0 Token）**：剥离 Lockfile 纯哈希与生成码噪音；基于多语言词法作用域（覆盖 Go/Rust/Python/TS/JS/Java/Kotlin/C/C++/C#/PHP/Ruby/SQL/Proto）构建 `R0` + `1-hop R1` 逻辑变更单元（LCU），显式区分 `[DIFF HUNK]` 与 `[UNTOUCHED CONTEXT]`；沿改动文件祖先链探测 `AGENTS.override.md > AGENTS.md > CLAUDE.md` 并与根规范共享字节上限；生成 `<global_change_map>`（含 `depgraph` 环/逆向边增量与 6 域安全信号）及可选 `<= 15 s` 只读静态诊断摘要。
2. **Stage 1 — `Hunt`（强类型猎手 + `--tier base|plus`）**：单一正交强类型猎手融合 Codex 8 条增量因果律、四平面 `[P1..P4]` 架构证伪、规范/判例优先级与单遍负向停机契约，直出 `HunterOutputSchema` JSON；`--tier base` 运行主力 `models.heavy`（纯测试/配置 LCU 走 `models.light` 零工具 `MaxTurns = 1`）；`--tier plus` 在每个重 LCU 上并发调度跨家族猎手（`models.heavy` + `models.plus[]`）。`len(HeavyLCUs) > 1` 且存在规格文档时另跑 `1` 次 `Role: "spec_contract"` 全局契约对齐。
3. **Stage 2 — `Falsify`（确定性门禁 + 敌对证伪器）**：`0` 候选直接 `0` Token 短路 `APPROVED`；`>= 1` 候选经 Go `0` Token 校验（`TreeSHA`/`BaseTreeSHA` 行号验证、`on_diff` 因果过滤、原子问题级 `exemption` Precedent 抑制、跨家族/跨 LCU 聚类）后，按 `<= 15` 簇/批交由举证倒置的敌对证伪器（`Role: "lead_reviewer"`，`MaxTurns = 4` 只读工具）核验并合并同根因候选。
4. **Stage 3 — `Prove`（沙箱实证与精简多轮账本）**：保留 Go 原生 `/tmp/cr-verify-*` 包级隔离实跑验证与 `<= 32 KiB eff` Round 2..N `LeadRound2JSONSchema` 裁决，绝不将只读静态回退伪造为 `PassedScopes`。
5. **原生 `cr bench`**：读取可选 Validation Bench `instruction.md` base64 坐标，以只读方式运行 Round 1 并严格向 `stdout` 输出 `{"comments": [...]}` JSON。

**定量目标（`1x` 6 文件 / 18 KiB 常规 PR vs `5x` 80 文件 / 800 KiB 巨型 PR，不含外部 SaaS 溢价）**：
- `1x` DeepSeek V4.1 峰时：Clean `~$0.014`，有缺陷 `~$0.022–$0.035`；Codex `gpt-6.2-sol high`：Clean `~$0.11`，有缺陷 `~$0.17–$0.28`；`--tier plus`（Opus 5.5 + Sol 6.2）：`~$0.32–$0.72`。
- `5x` Round 1：DeepSeek V4.1 峰时 `~$0.19–$0.32`（`~13` 次调用，对照 v1 样本 A 实测 `$3.52` / `113` 次）；Codex `gpt-6.2-sol` `~$1.44–$2.20`；`--tier plus` `~$3.60–$5.20`。

## User Stories

1. 作为日常开发工程师，我希望 `cr start --tier base` 将中小 PR 打包为单个带热启动上下文的强类型猎手会话，以便在低延迟和低成本下捕获实质缺陷并避免历史老代码误报。
2. 作为分布式后端工程师，我希望在核心 PR 上使用 `cr start --tier plus` 并发运行跨家族双猎手并通过敌对证伪器收敛，以便突破单一模型家族的召回盲区同时保持高精确率。
3. 作为 Monorepo 维护者，我希望 `cr` 自动沿改动路径祖先链加载 `AGENTS.override.md > AGENTS.md > CLAUDE.md`（排除测试夹具目录），以便子模块专属红线精准生效。
4. 作为多语言仓库开发者，我希望 Rust / Python / TS / Java / C++ / SQL 文件也能获得函数级 `R0` 作用域内联与 `Complete` 判定，以便减少盲目工具探索。
5. 作为使用 Codex Runner 的用户，我希望 `--add-dir` 不再暴露只读目录为可写根、缓存 Token 与成本精确统计、并启用 `--ephemeral` 与禁用联网/子代理协作。
6. 作为评测工程师，我希望运行 `cr bench` 将 Validation Bench 任务直接转为标准 `review.json` 输出到 `stdout`，以便用真实 PR 持续度量 Recall / Precision / `$/PR`。
7. 作为维护 `cr` 仓库的开发者，我希望彻底移除冗余的 v1 7 透镜/正则预解析/replay 代码，保持 `CGO_ENABLED=0`、零写仓 AST 门禁与全部离线单测秒级全绿。

## Implementation Decisions

1. **协议与配置（`internal/protocol`、`internal/config`）**：新增 `ReasoningEffortXHigh`（`"xhigh"`）、`ReviewTier`（`"base"` | `"plus"`）、`Round1Request.Tier`、`SessionConfig.DefaultTier`（默认 `"base"`）与 `ModelsConfig.Plus` 切片（校验合法 runner、非空 model 与 `>= 64k` 上下文窗口）。
2. **Runner 修复与模型定价表（`internal/runner`、`internal/pricing`）**：`CodexRunner` 移除 `--add-dir` 映射，追加 `-c approval_policy="never"`、`-c web_search="disabled"`、`--disable collab`、`--disable multi_agent_v2` 及新建临时会话时的 `--ephemeral`；精确解析 `cached_input_tokens`、`cache_write_input_tokens`、`turn.completed` 轮次与 `max(0, input - cached - cache_write)` 未缓存输入，并支持 Markdown 围栏剥离与 JSON 对象兜底提取。`RunWithSchemaRetry` 重试时累加全部四桶 Token、轮次与费用。`window` 与 `pricing` 补齐 `gpt-6*` 与 `claude-opus-5` / `claude-sonnet-5` 精确规格，且置于通用前缀之前保持既有单测兼容。
3. **分层规范发现（`internal/memory`）**：`CanonicalDocs` 新增 `ScopedInstructions` 并纳入 `HasExplicitStandards()`；新增 `DiscoverScopedInstructions` 仅沿改动文件祖先链探测 `AGENTS.override.md`、`AGENTS.md`、`CLAUDE.md`，跳过 `testdata`、`fixtures`、`__fixtures__`、`mocks`、`__mocks__`、`vendor`、`node_modules`，按最深目录优先排序。
4. **多语言上下文编译器（`internal/ctxpack`）**：新增纯 Go 多语言词法作用域识别器覆盖 `.rs`/`.py`/`.ts`/`.tsx`/`.js`/`.jsx`/`.java`/`.kt`/`.c`/`.cc`/`.cpp`/`.h`/`.hpp`/`.cs`/`.php`/`.rb`/`.sql`/`.proto`，为非 Go 文件提取有界 `FullBody`（`<= 160` 行，否则回退 hunk 窗口）并支持 `readonly_reference="true"` 只读参考标注。
5. **四阶段评审内核（`internal/reviewer`）与退役 `internal/replay`**：删除 `internal/replay` 及 v1 7 透镜/正则 prepass/wave 旧文件，保留既有公开接缝契约（验证执行器接口、`advisory` 封顶、规格路径发现、6 域安全信号、`go vet` 静态诊断），重实现 `compile`、`rubric`、`hunter`、`gate`、`falsifier`、`reply` 与 `orchestrator`。零候选且无验证探针发现时直接短路 `APPROVED`（`0` 次 `lead_reviewer` 调用）；`--tier plus` 下副猎手失败仅记录告警不阻断主审；猎手与证伪器在 `ErrMaxTurns`/`ErrTimeout` 下均具备单轮零工具 JSON 收尾兜底。
6. **CLI 与 Validation Bench 适配（`internal/bench`、`internal/cli`、`internal/session`）**：`cr start` 新增 `--tier base|plus` 透传至 `session` 与 `protocol.Round1Request`；新增 `internal/bench` 与 `cr bench` 命令，解析 `instruction.md` base64 PR 坐标，通过临时或配置 `CR_HOME` 运行 Round 1 并严格将 `{"comments": [...]}` 写向 `stdout`（成功恒退出 `0`，仅运行期故障退出 `1`）。`internal/statefs` 架构测试更新门禁包列表以覆盖 `internal/bench` 并移除已退役的 `internal/replay`。

## Testing Decisions

- **Runner 与计费回归**：验证 `CodexRunner` 不传 `--add-dir`、传入隔离参数与 `--ephemeral`、正确计算 `CachedInputTokens`/`UncachedInputTokens`/`NumTurns`、剥离围栏 JSON，以及 `RunWithSchemaRetry` 全字段累加；验证 `gpt-6*` 与 `claude-*-5` 定价/窗口。
- **分层规范与多语言编译**：验证 `DiscoverScopedInstructions` 的优先级排序与测试夹具目录排除；验证 Rust、Python、TypeScript、C++ 词法作用域提取与 `Complete == true`。
- **v2 流水线核心不变量**：覆盖 `0` 候选短路（`0` 次 `lead_reviewer`）、`--tier plus` 跨家族合并与副猎手失败平滑降级、`on_diff` 过滤纯历史老代码同时保留跨文件下游破坏、`exemption` Precedent 原子抑制、猎手 `ErrMaxTurns` 零工具收尾兜底，以及 Round 2 包级实证钳制与空头抗辩驳回。
- **黄金评测集与端到端门禁**：更新 `internal/eval` 测试替身适配 `hunter` + `lead_reviewer` 强类型协议，全部 `27` 条 `testdata/eval/*.yaml` 黄金样本 `100%` 通过；覆盖 `cr bench` stdout JSON 契约与 `TestZeroRepoWriteASTGate`、`internal/docscheck`、`make lint`（含 `nilaway`）与 `make test`（`-race`）。

## Out of Scope

- 不在核心流水线内黑盒调用 `codex exec review` 或 `claude /code-review`。
- 不引入 CGO 或外部 AST 依赖（严守 `CGO_ENABLED=0`）。
- 不在本轮内直接提交外部 Validation Bench 真实 API 收费跑分结果（由用户按需用 `cr bench` 执行）。

## 自证伪回执

- **[P1 概念与边界]**：淘汰 7 透镜 Markdown/吸收矩阵/正则预提取与 `internal/replay`，收敛为 `Compile -> Hunt -> Falsify -> Prove` 四阶段强类型流水线；保持 `internal/bench` 零写仓仅写 `stdout`。
- **[P2 不变量与状态演进]**：正例（`--tier plus` 双猎手抓到分布式锁丢失与连接池泄漏并经敌对证伪器砍掉日志误报）与反例（Clean PR 零候选 `0` Token 短路；`R1` 未改调用点携带改动符号因果引用仍放行；副猎手超时平滑降级）均成立。
- **[P3 规模算账与最坏退化]**：`1x`（6 文件）收敛为 `1` 重 LCU、`2–4` 轮热启动（DeepSeek `~$0.022–$0.035` / Sol 6.2 `~$0.17–$0.28`）；`5x`（80 文件）收敛为 `~7` 重 LCU + 轻扫盲 + `1` 全局规格契约 + `<= 2` 批证伪器（DeepSeek `~$0.19–$0.32`，较 v1 `$3.52` 降 `~10x`）。
- **[P4 故障隔离与可诊断性]**：`CodexRunner` 修复 `--add-dir` 写越权与缓存漏采并禁用 `collab`/`web_search`；所有 JSON Schema 阶段均配围栏剥离与单轮零工具收尾兜底；`docscheck` 与 `statefs` AST 门禁全绿。
