# 全量重构 `cr v2`：四阶段强类型 `Compile -> Hunt -> Falsify -> Prove` 评审流水线

经过 `Spec 18–23`（[ADR-0009](./0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md) 至 [ADR-0014](./0014-heavy-primary-cached-review-light-edge-sweep-and-conditional-verify.md)）的渐进式演进，`cr` 的评审内核积累了 `20,527` 行生产 Go 代码的 `internal/reviewer` 历史包袱：7 路内置 Markdown 透镜、6 分支吸收态路由表、`1,573` 行正则候选抽取器、以及确认偏误型 `Lead Reviewer`。与此同时，横向对照 `openai/codex`（`codex-rs` 源码）与 Validation Bench 实测发现：

- **黑盒调用原生 `codex exec review` / `claude /code-review` 不可行**：`agy` 与 `qodercli` 无内置缺陷 Review 命令；`codex exec review` 禁用 `stdin` 注入预编译上下文与 `--output-schema`，且 `--json` 丢弃 `ExitedReviewMode` 并读取可变工作区（破坏 `TreeSHA` 零写仓快照锁）；`claude /code-review` 精确率仅 `52.7%–53.7%` 且需额外 `--resume` 转 JSON。
- **真正决定 SOTA 效果与成本的是四项可白盒复刻的原理**：① 多语言预编译热启动（`R0/R1` + 显式 diff vs untouched 上下文边界）吃满单会话 KV 前缀缓存；② Codex `rubric.md` 增量因果铁律（仅报本轮引入或新暴露可达缺陷）与目录级 `AGENTS.override.md > AGENTS.md` 就近归因；③ 跨家族异构并行猎手（`--tier plus`）突破单模型 `~70%` 召回上限；④ 举证倒置的敌对证伪器（Hostile Falsifier）替代确认式格式汇总裁判。

在严守 [ADR-0004](./0004-author-driven-session-with-delta-scope-lock.md)（增量范围锁）、[ADR-0005](./0005-agent-cli-runners-over-direct-llm-sdks.md)（薄 Agent CLI Runtime）、[ADR-0008](./0008-strict-repo-read-only-and-user-home-state-dir.md)（物理零写仓与 `*os.Root` 仓外状态）及 `CGO_ENABLED=0` 的前提下，我们决定在 `v2` 分支实施全量内核重构（详见 [Spec 24](../specs/24-cr-v2-typed-compile-hunt-falsify-prove-engine/spec.md)）：

1. **薄 Runtime 底座，白盒大脑全自控**：继续将 `claude` / `codex` / `agy` / `qodercli` 作为统一只读沙箱执行底座，修复 `CodexRunner` 的 `--add-dir` 写越权漏洞与 `cached_input_tokens` 漏采失真，并对齐 `--ephemeral`、`web_search="disabled"`、`--disable collab`、`--disable multi_agent_v2` 等原生隔离约束。
2. **四阶段强类型单向 DAG（`Compile -> Hunt -> Falsify -> Prove`）**：彻底淘汰 7 路内置 Markdown 透镜、吸收矩阵、Markdown 正则预解析与 `internal/replay` 重放包，全链路改为强类型 JSON Schema：
   - **Stage 0（`Compile`）**：纯 Go 零 Token 剥离 Lockfile/生成码噪音，构建多语言词法作用域 `R0` + `1-hop R1` 逻辑变更单元（LCU），显式区分 `[DIFF HUNK]` 与 `[UNTOUCHED CONTEXT]`，注入祖先链 `AGENTS.override.md > AGENTS.md > CLAUDE.md`、匹配 `Precedents`、`<global_change_map>`（含 `depgraph` 环/逆向边增量）及有界只读静态诊断（`go vet <= 15 s`）。
   - **Stage 1（`Hunt`）**：单一正交强类型猎手融合正确性、并发、安全汇点、四平面 `[P1..P4]` 架构与规范红线，植入 Codex 8 条增量因果律与单遍负向停机契约，直出 `HunterOutputSchema` JSON；支持 `--tier base`（主力单猎手 + 纯测试/配置轻模型零工具扫盲）与 `--tier plus`（并发跨家族异构双猎手），多 LCU 且存在规格文档时另跑 `1` 次全局 `spec_contract` 对齐。
   - **Stage 2（`Falsify`）**：`0` 候选 `0` Token 瞬时短路 `APPROVED`；`>= 1` 候选先过 Go `0` Token 确定性门禁（`TreeSHA`/`BaseTreeSHA` 行号校验、`on_diff` 因果过滤、原子问题级 `exemption` Precedent 抑制、跨 LCU/跨家族聚类），再按 `<= 15` 簇/批送入带 `MaxTurns = 4` 只读工具的敌对证伪器（举证倒置：默认试图证伪 `real`/`on_diff`/`P0–P2`，仅放行无法证伪的真实缺陷）。
   - **Stage 3（`Prove`）**：保留 Go 原生 `/tmp/cr-verify-*` 包级隔离实跑验证与精简 `<= 32 KiB eff` Round 2..N 增量裁决，不以静态只读回退伪造 `PassedScopes`。
3. **原生 `cr bench` 评测适配**：新增 `internal/bench` 与 `cr bench` 命令，直接读取 Validation Bench `instruction.md` 坐标并向 `stdout` 输出标准 `{"comments": [...]}` JSON，用真实分布式后端 PR 闭环度量 Recall / Precision / `$/PR`。

## Considered Options

- **黑盒包装 `codex exec review` / `claude /code-review` 作为主引擎**：被四端不对称性（`agy`/`qodercli` 缺失内置缺陷 review）、`codex exec review` 禁用 `stdin` / `--output-schema` 且 JSONL 丢弃 `ExitedReviewMode`、违背 `TreeSHA` 零写仓快照锁以及无法分片应对 `80+` 文件巨型 PR 严格证伪淘汰。
- **继续在 v1 的 7 透镜 Markdown + 6 分支吸收矩阵上叠补丁**：`20,527` 行 `internal/reviewer` 已造成极高的维护与心智成本，且 Markdown -> 正则抽取 -> 确认式 `Lead Reviewer` 本质上无法根治跨透镜重复思考税与 `offDiff` 误报。
- **彻底去掉 Stage 2 证伪器，仅依赖单个 Hunter 直出**：省去 `1` 次批量验证调用，但无法消除单模型自信幻觉与跨家族双猎手（`--tier plus`）结果的冲突去重；采用“0 候选短路 + >=1 候选举证倒置证伪”兼顾成本与 `>85%` Precision。

## 自证伪回执

- **[P1 概念与边界]**：淘汰黑盒内置 review 包装路线；将 7 透镜/吸收路由/正则抽取/replay 收敛为 `Compile -> Hunt -> Falsify -> Prove` 四阶段强类型单向流水线；`internal/bench` 严格仅写 `stdout`，零违反 `TestZeroRepoWriteASTGate`。
- **[P2 不变量与状态演进]**：修复 `CodexRunner` 将 `ReadOnlyDirs` 映射为可写 `--add-dir` 的越权漏洞；显式区分 `[DIFF HUNK]` 与 `[UNTOUCHED CONTEXT]` 并保留跨文件因果引用豁免，杜绝 `offDiff` 误报且不误杀 `R1` 下游破坏真缺陷；Round 2 严格保持包级实证防假绿。
- **[P3 规模算账与最坏退化]**：`1x` 常规 PR（`6` 文件）收敛至 `1` 个 LCU、`2–4` 轮热启动工具调用，`5x`（`80` 文件）收敛至 `~7` 个重 LCU + 轻扫盲 + `1` 全局契约 + `<= 2` 批证伪器；祖先链 `AGENTS.md` 仅沿改动文件去重 `Stat` 并共享硬上限。
- **[P4 故障隔离与可诊断性]**：`--tier plus` 下副猎手超时/失败平滑降级为告警不拖垮主审；`Hunter` 与 `Falsifier` 均配齐围栏剥离与 `ErrMaxTurns`/`ErrTimeout` 单轮零工具 JSON 收尾兜底；`CodexRunner` 正确累加 `cached_input_tokens` 与 `NumTurns` 消除账单虚高。
