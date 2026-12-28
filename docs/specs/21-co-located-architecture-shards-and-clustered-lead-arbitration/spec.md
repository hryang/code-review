# 21: 四角色规格与骨架分层、规格-代码同片架构分片、聚类零工具主审仲裁与按需规格重审

**Status:** implemented（live acceptance 2026-12-28 未全面达标，见文末收口记录与后续项）

## Problem Statement

在 [Spec 20](../20-shard-context-pack-and-turn-caps/spec.md) 的 `Shard Context Pack`、`spec` **Review Lens** 文档内联与分类轮次上限落地后，基于公开仓库 `github.com/hryang/code-review` 的全量本地遥测（`604` 次 `runner_invocation`、`9` 个已结束 **Review Session** / `233` 条 **Finding**）与大改动实测基准（基于 `0fd065c` 的 `Spec 16–19` `111` 文件 / `1,080 KiB` 变更，合入 `0fd065c..b018081`；完整复测区间 `0fd065c..9ce96d3`，`142` 文件 / `1.32 MiB`）仍暴露出六项结构性失配：

1. **分片静态透镜的隐藏 `Spec` 路径炸弹与零工具规则互搏**：`correctness` 与 `simplification` 收到未内联正文的 `spec_paths` / `spec_boundary_paths`（最多 `5` 份、合计约 `160 KiB`），既与 `Shard Context Pack` `Complete=true` 的零工具规则正面冲突，又诱导 `27` 次分片调用重复读取规格（白烧估约 `~800K+` Token）；同时 `<cr_context>` 顶部紧跟 `snapshot_patch_path` 与分片编号，导致跨 **Review Shard** 前缀缓存命中率为 `0%` 且无法感知跨分片删改文件。
2. **`architecture` 规格与代码物理隔离及全局清单被局部覆盖**：`0fd065c..b018081`（`111` 文件 / `1,080 KiB`）剔除测试与豁免普通说明文档后仍有 `649 KiB` raw `T0+T1`（`16` 份被改设计文档独占 `218 KiB`、`50` 个生产源码文件占 `431 KiB`）。现行拓扑排序把全部 `T0` 文档塞进前 `2` 个分片、全部 `T1` 代码塞进后 `3` 个分片，并用分片局部清单覆盖了全仓 `<cr_diff_manifest>`，迫使单分片运行期出现 `2.5x～4.4x` 工具放大（输入 `89K～199K`、输出 `30K～47K`、耗时 `213～472 s`）。同时 `25` 条 `architecture` 发现中约 `14` 条仅由 `architecture` 独有检出（跨文件正确性兜底在 `correctness` 召回经评测证实前不可提前收窄），而若将函数体折叠为签名硬塞进单次调用，则会直接漏掉 `12/15`（`80%`）藏在签名正常的函数体分支内的真实阻塞项。
3. **多轮会话中途修改 `Spec` 漏改存量代码的 `[P2]` 静默假绿漏洞**：当 Round 1 规格与代码同提且代码忠实实现了有缺陷的初版 `Spec` 时，`architecture` 指出 `Spec` 破洞；Round 2 **Author Agent** 在 `cr reply` 中仅修改了 `Spec`（如 `35 / 2,000 = 1.75% <= 40%`，未触发重度改写终检）却漏改未触碰的实现代码行。因 `cr reply` 从不重跑 `spec` **Review Lens** 且增量范围锁（Delta Scope Lock）拦截落在未改动代码行上的新发现，会话会在终态代码违反最新 `Spec` 的情况下直接返回 `APPROVED`（`exit 0`）。
4. **`Lead Reviewer` 跨透镜去重失效与冗长复合输出**：Round 1 按报告顺序切 `<= 80 KiB` 批，把同一文件的多路报告拆散到不同批次，且跨批归并要求“归一化标题完全相同”。这导致 `0fd065c..b018081` 基线 `133` 条 **Finding** 中跨透镜合并仅 `3` 条、账本残留 `70` 对近重复（`±20` 行），并常见 `(A)(B)` 复合问题单；Round 1 四批合计消耗 `286K～299K` 输入、`73K～111K` 输出与 `757～842 s`。
5. **`advisory` 占 `70%`、`0%` 被处理却在 Round 2..N 死账本中每轮重发**：`9` 个会话 `233` 条 **Finding** 中 `163` 条（`70%`）为 `advisory` 且 `100%` 结局为未处理信息项，但因留在活跃账本中，在 `7b1c990..60086b9`（`Spec 10`，`15` 轮）单轮占 `88 KiB`（约 `25K` Token），后续 `14` 轮累计白发约 `350K` Token。同时 Round 2..N 重发整段 `<delta_diff>`，且非 `agy` Runner 下例行 `fix` 核验仍锁定 `models.heavy`。
6. **精确率盲区与离线迭代缺口**：`137` 条阻塞项 `100%` 结局为 `fixed`（`0` 采纳 **Rebuttal**、`0` 推翻），不记录 prompt 各区块字节构成与“原始候选 → 账本 **Finding**”漏斗，也缺少零成本离线重放历史报告的捕获机制，改动聚类或提示词只能靠真实重跑整场评审验证。

## Solution

按 [ADR-0012](../../adr/0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md) 与设计蓝本 [architecture-and-lead-reviewer-optimization.md](../../architecture-and-lead-reviewer-optimization.md) 的阶段 A + B + C（零新增 `config.yaml` 配置键、不新增 `Finding.status` 枚举值）：

- **四角色 `Spec` 分层、`0` 字节指令划界与轻量置顶全局头**：从全部四路分片静态透镜移除 `spec_paths` 与 `spec_boundary_paths`；`simplification` 通过 `<cr_execution_override>` 施加 `0` 字节职责划界并由握有 `spec` 报告的 **Lead Reviewer** 按 `未改权威文档与生效 Precedent > Spec > 通用简化基线` 过滤残余冲突；将 `<= 6 KiB eff` 的轻量全局头（通用无头约束 + 全波文件增删清单 + 被改导出符号单行索引）置顶到 `snapshot_patch_path` 与分片范围之前，打通跨 **Review Shard** 前缀缓存。
- **`architecture` 重型置顶骨架头、规格-代码同片全文、跨片 `R1` 与单根因契约**：修复全波 `<cr_diff_manifest>` 被局部覆盖缺陷；`1x`（`<= 150 KiB` diff）在 `>= 200k` / `128k` 模型上 `1` 次无损全文直审（`0` 轮工具）；`5x` 大改动采用“全分片字节一致的重型全局架构索引 + 未改 `<cr_authority_docs>` + 规格与引用包同片内聚全文（`100%` 保留函数体 diff，被 `>= 3` 片引用的枢纽 `T0` 文档按章节切片或留摘要）+ 跨片 1-hop `R1`”并配最多 `1` 轮并行 `Read`（`MaxTurns = 2` 完整 / `3` 不完整）与单根因精简契约；在 `correctness` 召回经人工评测证实前暂不收窄 `architecture` 的跨文件正确性覆盖。
- **`cr reply` 检测 `Spec` Blob 变更按需并发重审与条款级增量锁豁免**：Round 1 保持 `architecture` 与 `spec` 并发；Round 2..N 只要任一已解析 `Spec` 文件的 Git Blob SHA 相较上一轮发生变化，即在运行临时沙箱单测的同时并发补跑 `1` 次 `spec`（`models.light`），并仅对引用本轮实际改动 `Spec` 行区间/小节的下游代码失配豁免增量范围锁，封堵 `[P2]` 终态假绿且不重翻旧账。
- **`Lead Reviewer` Go 侧零 Token 聚类预处理、零工具仲裁、`advisory` 封顶退账本与按决策分级路由**：Go 侧完成双轨候选规范化（保留 [ADR-0007](../../adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md) 外部 `SKILL.md` 直挂兼容）、文件/行与 diff 邻近性校验、路径作用域 **Precedent** 预匹配、按文件/符号/`±20` 行/跨包调用边聚簇并按包分批（同一簇永不跨批，彻底废除“归一化标题全等才合并”），附每簇局部 `R0` 片段并关闭工作区工具（Round 1 `DisableTools: true`）；`advisory` 每会话最多保留 `10` 条（线上 `status` 维持 `"open"` 兼容既有枚举，但彻底移出 Round 2..N `<findings_ledger>`）；Round 2..N 按待审阻塞项组装独立验证包并仅输出状态变化项；将 `Arbiter >= Max(Source)` 细化至决策粒度，所有削弱 `heavy` 结论的决策强制路由 `models.heavy`，其余全 Runner 打通 Round 2..N 例行 `fix` 降档 `models.light`（Round 1 纯 `light` 批降档在离线重放一致率达标后开启）。
- **Profiling 遥测、可选离线重放捕获与抗辩引导**：补齐 prompt 区块字节构成、候选→账本漏斗、跨透镜近重复对率、`architecture` 跨边界纯度与迟发现率遥测；通过 `CR_CAPTURE_REPLAY=1`（默认关闭、单会话 `<= 8 MiB`）落盘脱敏重放包；在 `cr guide` 明确引导 **Author Agent** 对误报或已免疫权衡提交附硬证据的 **Rebuttal**。

**定量目标**（`1x` = `<= 150 KiB` diff；`5x` = 基于 `0fd065c` 的 `Spec 16–19` `1,080 KiB` 变更，合入 `0fd065c..b018081`）：分片静态透镜读 `Spec` 次数 `→ 0`（轻量置顶头跨 `45` 次调用等效增量 `< 10K` Token / `< $0.003`）；`architecture` `1x` 输入 `~112K → 38K～48K`、输出 `~28K → 8K～12K`、耗时 `148 s → 60～90 s`；`5x` 输入 `508K～727K → 240K～290K`（含 `60K～80K` 缓存命中）、输出 `182K～211K → 40K～60K`、耗时 `213～472 s → 120～180 s`；**Lead Reviewer** `5x` Round 1 输入 `286K～299K → 25K～40K`、输出 `73K～111K → 8K～15K`（约 `−85%`），账本跨透镜近重复对率 `< 5%`；Round 2..N 零 `advisory` 重发（单轮最高省 `~25K` Token），验证包输入再降 `30%～50%`；**离线黄金评测红线零退化**。

## User Stories

1. 作为评审大改动的开发者，我希望 `correctness` 与 `simplification` 等分片静态 **Review Lens** 不再收到未内联的 `Spec` 文件路径，以便它们不会在零工具指令下反复调用工具读取规格文档。
2. 作为关注成本的负责人，我希望分片静态透镜继续保持 `Tier 0` 纯文档与 `Tier 1` 代码分片隔离，以便 `PureDoc` 分片仍能零 Token 跳过纯代码透镜。
3. 作为评审新增单实现接口的开发者，我希望 `simplification` 透镜在 `<cr_execution_override>` 中明确“需求符合度与 `Out of Scope` 由 `spec` 透镜排他负责、单实现抽象仅在同包无测试替身且无跨包契约角色时作为 `advisory` 提出”，以便不会把 `Spec` 显式要求的新接口误报为阻塞项。
4. 作为 **Lead Reviewer**，我希望在面对 `simplification` 与 `Spec` 要求的偶发冲突时，依据 `未改权威文档与生效 Precedent > Spec > 通用简化基线` 过滤掉冲突项，以便避免引入规格摘录解析逻辑也能守住准确性。
5. 作为依赖前缀缓存的开发者，我希望所有分片静态透镜把通用约束、全波文件增删清单与被改导出符号单行索引置顶到 `snapshot_patch_path` 与分片编号之前，以便跨 **Review Shard** 与跨透镜共享最外层缓存前缀。
6. 作为审视局部代码分片的 **Review Lens**，我希望在全局置顶头中看到其他分片删除或重命名的文件与导出符号变更，以便及时发现跨分片删改导致的悬空风险。
7. 作为评审 `1x` 常规改动（`<= 150 KiB` diff）的开发者，我希望 `architecture` 在 `>= 200k` / `128k` 模型上用 `1` 次无损全文直审完成分析且 `0` 轮调用工具，以便减少等待时间和输出膨胀。
8. 作为评审 `5x` 大改动的开发者，我希望 `architecture` 分片不再把全部 `T0` 设计文档和 `T1` 业务代码强行拆开，而是把被改 `Spec`/`ADR` 与其直接约束的业务包放进同一分片，以便模型无需反复跨片读取就能发现规格与实现漂移。
9. 作为关注架构召回率的维护者，我希望 `architecture` 分片 `100%` 保留函数体 diff（绝不折叠为仅剩函数签名），以便不会漏掉藏在正常签名函数体分支内的真实阻塞项。
10. 作为评审超多模块变更的开发者，我希望被 `>= 3` 个 `architecture` 分片同时引用的枢纽 `T0` 文档（如全局协议速查表）按命中章节切片或仅在全局骨架头保留结构化摘要，以便不会因为多片重复拷贝同一大文档而撑爆预算。
11. 作为运行 `architecture` 分片的 **Review Lens**，我希望每个分片都能看到完整的全波 `<cr_diff_manifest>`（不再被本片文件覆盖）以及依赖增量、被改 `T0` 章节大纲和导出符号单行索引，以便拥有准确的全局视野。
12. 作为关注前缀缓存收益的负责人，我希望 `architecture` 全分片的全局骨架头与未改 `<cr_authority_docs>` 字节完全一致并置于分片编号之前，以便首片写缓存、其余分片按缓存价读取。
13. 作为在 `128k` 或 `64k` 窗口模型上运行 `architecture` 的用户，我希望全局骨架头、权威文档、同片正文与跨片 `R1` 按模型窗口向下钳位且前置分片熔断器共用同一套双上限常量，以便合法的同片聚簇不会爆窗或误触发 `exit 1` 熔断。
14. 作为关心 `architecture` 输出信噪比的开发者，我希望每条 `architecture` 发现只聚焦单一根因（禁止 `(A)(B)` 复合条目）、标题简洁、证伪链 `<= 3` 步并注明跨越的边界，以便阅读、修复与主审去重都更直接。
15. 作为关注跨文件缺陷安全的维护者，我希望在 `correctness` 召回经人工评测证实达标之前，`architecture` 继续保留跨 `2+` 跳或跨包状态正确性缺陷的兜底覆盖，同时对偶发单文件非文档缺陷仅给出一行移交提示，以便避免提前收窄造成召回断层。
16. 作为评审涉及 `Spec` 与代码同时提交的开发者，我希望 Round 1 内 `architecture` 与 `spec` 保持并发同跑，以便常规 PR 不会白加串行等待或平白多拦一轮。
17. 作为在 Round 2 依据 `architecture` 意见修改了 `Spec` 的 **Author Agent**，我希望 `cr reply` 检测到已解析 `Spec` 文件的 Git Blob SHA 变更后自动与临时沙箱单测并发重跑 `1` 次 `spec` 透镜，以便不会因漏改未触碰的存量代码而静默假绿 `APPROVED`。
18. 作为在大多数 `cr reply` 轮次中未修改 `Spec` 的 **Author Agent**，我希望 `cr reply` 零成本跳过 `spec` 重跑，以便日常修 Bug 轮次不增加任何 Token 与延迟。
19. 作为担心增量轮次重翻旧账的 **Author Agent**，我希望只有引用了本轮实际改动 `Spec` 行区间或所属小节的下游代码失配才被豁免增量范围锁，旧 `Spec` 条款上的新发现仍被硬拦截，以便不会陷入无限返工死循环。
20. 作为多份 `Spec` 并存的评审发起者，我希望会话持久化完整 `resolved_spec_paths` 列表（同时兼容旧会话单值 `resolved_spec_path`），以便改了第二份 `Spec` 也能可靠触发按需重审。
21. 作为关注去重效果的开发者，我希望 **Lead Reviewer** 前置由 Go 零 Token 按文件/`±20` 行/同符号/跨包 `1-hop` 调用边聚簇并按包分批，且同一簇永不跨批拆分，彻底废除“归一化标题完全相同才合并”，以便账本残留近重复对率降到 `< 5%`。
22. 作为挂载外部 `SKILL.md` 或原生命令自定义 **Review Lens** 的作者，我希望无需修改原有 Skill 输出格式，Go 侧也能提取候选并保底把无法定位行号的实质报告归入模块级簇，以便严守 `ADR-0007` 且不静默丢失任何外部透镜发现。
23. 作为注重引证可靠性的 **Lead Reviewer**，我希望 Go 侧在调用我之前完成文件存在性、行号边界、diff 邻近性与证据非空预校验，并按候选文件路径预匹配生效 **Precedent** 绑定到对应簇，以便我专注语义合并与裁决而不是翻查无关文件。
24. 作为关注主审效率的负责人，我希望 Round 1 **Lead Reviewer** 关闭工作区工具并仅接收每个簇的候选摘要与局部 `R0` 代码片段（不再灌入全量 `<net_diff>`），以便输入与耗时大幅下降且不会因调用工具产生额外放大。
25. 作为使用 `claude` Runner 运行 **Lead Reviewer** 的用户，我希望禁工具通过 `DisableTools: true` 实现而不对 `--json-schema` 强设 `MaxTurns: 1`，以便不会误杀 CLI 内部的结构化输出校验轮次。
26. 作为审阅 `cr start` 输出的开发者，我希望每会话最多保留 `10` 条高价值 `advisory` 建议（按共识与证据优先级截留），且既有 `Finding.status` 枚举与计数语义保持向后兼容，以便不被数十条低价值建议淹没。
27. 作为运行多轮 `cr reply` 的 **Author Agent**，我希望 `advisory` 彻底从 Round 2..N 的 `<findings_ledger>` 与锚点区移除，以便不再每轮为从未处理的建议白付最高 `~25K` Token。
28. 作为复核修复结果的 **Lead Reviewer**，我希望 Round 2..N 非终检轮次只收到每条待审阻塞 **Finding** 的独立验证包（历史摘要 + 编码方回应 + 局部 delta hunk + 实跑测试输出）并只输出状态变化项，以便上下文精简且核验精准。
29. 作为追求高信噪比的维护者，我希望阻塞 **Finding** 统一满足可触发条件、非空证据行与实质破坏后果三要件，且标题与摘要有简洁长度上限，以便不再出现冗余复合问题单。
30. 作为关注仲裁安全底线的架构师，我希望任何涉及降级或丢弃 `heavy` 透镜候选、跨透镜极性冲突、未改 `ADR`/生效 **Precedent** 权衡免疫、**Rebuttal** 审理、`Spec` 变更重审或终检的决策，一律强制路由至 `models.heavy`，以便绝不发生弱模型削弱强发现的倒挂。
31. 作为使用 `claude`、`codex` 或 `qoder` 等任意 Runner 的开发者，我希望未显式锁定 `lead_reviewer` 时，Round 2..N 纯例行 `fix` 核验都能跨 Runner 自动降档至 `models.light`，以便节省常规收敛轮次成本。
32. 作为控制模型路由风险的负责人，我希望 Round 1 纯 `light` 簇降档至 `models.light` 先以内部开关保持默认关闭（走 `models.heavy`），待人类通过离线重放验证一致率达标后再切换，以便不冒未经验证的质量风险。
33. 作为升级 `cr` 版本的开发者，我希望单快照波次检查点绑定内部 `prompt_schema_version`，以便提示词契约升级后自动失效旧缓存而不复用旧格式报告。
34. 作为排查 Token 浪费点的调优开发者，我希望 `stats/events.jsonl` 记录各区块字节数（全局头、权威文档、载荷、账本）、候选→簇→合并漏斗、`advisory` 丢弃数与主审分级路由原因，以便量化每一项优化的真实收益。
35. 作为追踪评审质量的维护者，我希望 `stats/outcomes.jsonl` 记录近重复对数与占比、`architecture` 跨边界纯度占比与终检迟发现阻塞数，以便持续监控去重效果、收窄前提与首轮覆盖稳定性。
36. 作为希望零成本迭代聚类与主审提示词的开发者，我希望显式设置 `CR_CAPTURE_REPLAY=1` 时能在会话目录下安全落盘有体积上限的脱敏重放包（默认关闭、受既有会话 GC 管辖），以便离线回放历史报告而不必重跑整场评审。
37. 作为面临误报或明牌权衡冲突的 **Author Agent**，我希望 `cr guide` 明确引导我对有仓库证据的误报或已免疫权衡优先提交 `action: "rebut"`（路线分叉提交 `escalate`），以便打破“100% 盲目顺从 `fixed`”造成的精确率盲区。
38. 作为注重零写入安全的维护者，我希望全部 `Spec` Blob 变更检测、`R0` 片段读取、重放包落盘都严守被审仓库物理零写入与 `*os.Root` 隔离边界（[ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)），以便真实工作区与 `.git/index` 字节不变。
39. 作为不想修改配置文件的用户，我希望本次升级不新增任何 `config.yaml` 配置键，以便无缝兼容现有配置。
40. 作为跨平台发布负责人，我希望 `cr` 继续以 `CGO_ENABLED=0` 静态构建六平台二进制且不引入 CGO 依赖，以便分发与安装链路不变。
41. 作为关注付费与配额边界的人类管理员，我希望所有消耗真实 API 费用或配额的 `cr eval`、离线大模型重放对比与大改动复测均标记为人工执行，以便不会在自动化流程中被误触发。
42. 作为遇到 `architecture` 触及 `MaxTurns` `2`/`3` 或超时的用户，我希望系统复用既有零工具单轮收尾重试机制并标注“未完成核查”，以便仍能获得降级报告与告警而非静默丢失视角。

## Implementation Decisions

- **四角色 `Spec` 物理分层与 `simplification` `0` 字节指令划界**：
  - 从 `correctness`、`simplification`、`security` 及未显式要求规格的自定义分片静态透镜的 `<cr_knowledge_pack>` 中移除 `spec_paths` 与 `spec_boundary_paths`；`security` 保留 `project_trust_boundary`，`standards` 保持无规格路径并保留权威文档与 Linter 配置清单。继续严守 `Tier 0`（`PureDoc` 触发 `no_code_changes` 跳过纯代码透镜）与 `Tier 1` 代码分片隔离。
  - 在 `simplification` 的 `<cr_execution_override>` 注入固定边界指令：需求符合度与 `Out of Scope` 由专职 `spec` **Review Lens** 排他负责，禁止调用工具读取 `Spec` 文件；单实现接口或抽象仅在同包内无测试替身且无跨包契约角色时才可作为 `advisory` 提出。残余与 `Spec` 显式要求冲突的候选由握有 `spec` 报告的 **Lead Reviewer** 依据 `未改权威文档与生效 Precedent > Spec > 通用简化基线` 直接丢弃。
  - 既有 `spec` 透镜（`<cr_spec_docs>` + 全波 diff）与 `architecture` 透镜保持独立不合并。

- **分片静态透镜轻量置顶全局头与波次检查点版本化**：
  - 在分片静态透镜 `<cr_context>` 最前端、且严格位于 `snapshot_patch_path`、`<cr_shard_scope>`、`<cr_shard_context>` 与 `lens_id` **之前**，输出全波次所有分片与所有静态透镜字节完全一致的 `<cr_global_header>`（有效字节上限 `<= 6 KiB eff`）：包含通用无头只读约束、全波文件 `[A]/[M]/[D]/[R]` 精简清单及全波被改导出符号单行索引。超预算时按变更风险（删除 > 导出契约变更 > 其他修改）确定性截留并附省略计数。
  - 单快照波次检查点清单新增内部整数字段 `prompt_schema_version` 并纳入任务指纹摘要计算；提示词结构变更时递增该内部常量，确保旧格式缓存自动失效重建。

- **`architecture` 三层前缀对齐上下文、规格-代码同片聚簇与熔断器同源**：
  - 修复分片构建时用局部文件列表覆盖全仓 `<cr_diff_manifest>` 的缺陷，全分片统一保留全波 `<cr_diff_manifest>`。
  - `1x` 常规规模（剔除测试、锁文件与豁免普通说明文档后，`T0+T1` 净载荷单次可装入模型窗口内联上限且未改权威文档完整）走 `1` 次无损全文直审。
  - 多分片场景按固定字节顺序输出三层结构，前两层位于分片序号与分片专属载荷之前且全分片字节完全一致：

    | 层级 | 内容 | `>= 200k` | `128k` | `64k` |
    | :--- | :--- | ---: | ---: | ---: |
    | ① `<cr_arch_global_skeleton>` | 全波 `<cr_diff_manifest>` + `package_imports` 依赖增量 + 被改 `T0` 章节大纲与协议/配置键增量 + 全仓被改导出符号/字段单行索引 | `<= 24 KiB eff` / `36 KiB raw` | `<= 14 KiB eff` / `21 KiB raw` | `<= 8 KiB eff` / `12 KiB raw` |
    | ② `<cr_authority_docs>` | 未改 `ADR` 与权威治理文档全文（放不下列入 `omitted_authority_docs`） | `<= 32 KiB eff` / `48 KiB raw` | `<= 20 KiB eff` / `30 KiB raw` | `<= 12 KiB eff` / `18 KiB raw` |
    | ③ `<cr_arch_shard_payload>` | 规格-代码同片内聚全文 diff（**`100%` 保留函数体 diff，严禁折叠为签名**）+ 本片契约变更的跨片 1-hop `R1` 调用点切片 | `120 KiB eff` / `180 KiB raw` + `12 KiB R1` | `72 KiB eff` / `108 KiB raw` + `8 KiB R1` | `36 KiB eff` / `54 KiB raw` + `4 KiB R1` |

  - **规格-代码连通聚簇**：扫描被改 `T0` 文档中引用的仓库路径、包目录与导出符号，结合既有包依赖图构建“被改 `T0` ↔ 受约束 `T1` 业务包”关联边，将连通组优先装箱进同一分片；无业务代码引用的纯设计 `T0` 独立成片或按字典序尾随装箱。
  - **枢纽 `T0` 文档防膨胀**：某份被改 `T0` 文档（如全局协议速查表或架构蓝图）若同时被 `>= 3` 个代码分片引用，禁止向每片重复复制全文；优先按命中章节标题切出相关 hunk 切片随片附带，无法按章节切分时仅在 `<cr_arch_global_skeleton>` 保留结构化键/标题增量并注明精确行号供按需并行 `Read`。跨分片被复制的 `T0` 有效字节总量硬上限为去重 `T0+T1` 总有效字节的 `25%`，超限时自动将引用度最高的枢纽文档降级为骨架摘要。
  - **熔断器同源**：波次启动前的前置分片数硬熔断器与架构分片装箱器共用同一模型窗口钳位表（`ShardEff`/`ShardRaw` 为 `120/180`、`72/108`、`36/54 KiB`，不含 `<= 12/8/4 KiB` 跨片 `R1`）及实际同片载荷总额计算口径，避免合法同片聚簇误触 `exit 1` 熔断。

- **按指针精度分档的轮次控制与 `architecture` 单根因输出契约**：
  - 内部常量控制矩阵（零新增配置项，由人类评测按 p99 校准）：

    | 角色与上下文状态 | 提示词软预算 | `DisableTools` | `MaxTurns` 初值（支持的 Runner） |
    | :--- | :--- | :---: | ---: |
    | 分片静态透镜 `Complete=true` | `0` 轮工具，直接输出 | `false` | `4` |
    | 分片静态透镜 `Complete=false`（含按包聚合多态未展开指针） | 最多 `2` 轮（`Grep` → `Read`） | `false` | `8` |
    | `spec` 规格与全波 diff 均完整内联 | `0` 轮工具，直接输出 | `false` | `4` |
    | `spec` diff 完整内联、仅含精确路径 `omitted_spec_docs` | 最多 `1` 轮并行 `Read` | `false` | `6` |
    | `spec` 全波 diff 未完整内联 | 按区间读取未内联规格与补丁 | `false` | `12` |
    | `architecture` 分片与权威文档均完整 | `0` 轮工具，直接输出 | `false` | `2` |
    | `architecture` 含精确路径遗漏项或需查远端分片文件 | 最多 `1` 轮并行 `Read` | `false` | `3` |
    | `verification` | 多步构建、测试与探针 | `false` | `0`（不限，仅靠超时） |
    | **Lead Reviewer** Round 1 | `0` 轮工具，基于簇与 `R0` 片段裁决 | `true` | `0`（避免截断 `--json-schema` 内部校验轮次） |
    | **Lead Reviewer** Round 2..N（常规验证包完整） | `0` 轮工具，直接输出增量裁决 | `true` | `0` |
    | **Lead Reviewer** Round 2..N（`IsFinalCheck` 或超大增量截断） | 最多 `1` 轮并行 `Read` | `false` | `0` |

  - `architecture` 触及 `MaxTurns` 或超时均复用既有零工具单轮收尾重试并标注“未完成核查”（`warnings[].code: "lens_max_turns"` / `"lens_timeout"`）。
  - `architecture` 输出契约强制单根因精简结构化：严禁 `(A)(B)` 复合条目、标题 `<= 80` 字符、证伪链 `<= 3` 步（`Trigger -> State Trace -> Broken Invariant`）、修复方向 `<= 2` 句、必填跨越的模块或文档边界；非占优权衡走独立权衡上报通道不得标 `blocking`。在阶段 D 前保留跨 `2+` 跳或跨包状态的正确性兜底，偶发单文件非文档缺陷仅输出单行 `suggested_owner: correctness` 移交提示。重度改写终检时，对首轮已审过且后续轮次未再改动文件上新发现的非安全/非数据丢失问题降为 `advisory` 并计入迟发现遥测。

- **`cr reply` `Spec` Blob 变更按需并发重跑 `spec` 与条款级增量锁豁免**：
  - 会话持久化保留 `resolved_spec_path` 字符串兼容，同时新增可选 `resolved_spec_paths` 字符串数组（加载旧会话时若数组为空且单值非空，自动回退为 `[resolved_spec_path]`）。
  - Round 2..N 快照完成后，通过只读 Git 对象比对 `resolved_spec_paths`（以及本轮增量新触及的显式或自动发现 `Spec` 路径）在上一轮 `TreeSHA` 与本轮 `TreeSHA` 之间的 Blob SHA：
    - 全部未变化：`0` 次额外调用（`$0`、`0s`）。
    - 任一变化：在执行 `/tmp/cr-verify-*` 临时沙箱单测的同时**并发**补跑 `1` 次 `spec` **Review Lens**（`models.light`），输入本轮 `TreeSHA` 最新 `<cr_spec_docs>`、最新 `NetDiff` 及 `<spec_delta_diff>`（指令要求逐条核对本轮新增/修改的 `Spec` 条款与全量实现的符合度，每条失配引用精确 `spec_path:start-end`）。运行摘要记入当轮 `lens_runs`，报告注入当轮 **Lead Reviewer**。
  - **确定性条款级增量锁门禁**：当 `delta_new_findings` 指向本轮未改动的代码行且来源含 `spec`（或本轮存在 `Spec` 变更重审）时，Go 引擎解析其 `rule_or_spec_ref` 与 `evidence` 中的 `spec_path:start-end` 引用，并与 `<spec_delta_diff>` 在对应 `Spec` 文件上的变更行区间（扩展至所属最小 Markdown 标题小节范围）求交集：仅当确有交集时放行立单；引用未改动旧条款的条目即使模型标记了 `is_downstream_breakage: true`，仍强制由 `delta_scope_lock_filtered` 拦截。

- **`Lead Reviewer` Go 侧零 Token 预处理、连通聚类与分批契约**（核心概念类型来自设计原型）：

  ```go
  type RawCandidate struct {
      CandidateID     string
      LensID          string
      LensTier        string // "heavy" | "light"
      Source          LensResolvedSource
      UnverifiedRetry bool   // true when produced by zero-tool finalize retry
      SeverityHint    FindingSeverity
      File            string
      StartLine       int
      EndLine         int
      Symbol          string
      Claim           string
      Evidence        string
      RuleOrSpecRef   string
      BoundaryCrossed string
  }

  type CandidateCluster struct {
      ClusterID         string
      PrimaryPackage    string
      Candidates        []RawCandidate
      MatchedPrecedents []Precedent
      CodeSnippetR0     string // bounded local R0 snippet from TreeSHA (<= 6 KiB eff)
      RequiresHeavy     bool   // true on heavy source, polarity conflict, or T0 immunity
  }
  ```

  - **双轨规范化（严守 `ADR-0007`）**：内置 vendored 透镜提示词引导输出紧凑结构化 Markdown 条目（标题、文件行号、单句主张、证据引用、边界标签）；外部挂载 `SKILL.md` 与原生命令透镜不改动原文件，由 Go 侧 Markdown 标题/列表与 `path:line` 提取器执行轻量规范化，无法定位具体文件但在报告中有实质段落的保底归入模块级单候选簇，绝不静默丢弃。
  - **确定性预校验与判例绑定**：在只读 `TreeSHA`（及被删文件旧树）上核验 `File` 存在性、`StartLine..EndLine` 边界、证据非空与是否命中 `NetDiff` hunk 或 `1-hop` 关联范围（空证据噪声直接拦截并记入漏斗；越界行号钳制或标 `citation_unverified`）；按 `File` 精确匹配生效 `rule` / `exemption` **Precedent** 绑定至对应簇，不再向无关簇广播全仓判例。
  - **连通分量聚类与按包分批（彻底废除 `findMatchingFinding` 标题全等合并）**：两条候选满足 ① 同文件且行区间在 `±20` 行内重叠，或 ② 落在同一函数/类型符号作用域内，或 ③ 共享同一被改导出符号的跨包 `1-hop` 定义-调用边，即归入同一 `CandidateCluster`。按 `PrimaryPackage` 字典序装箱（单批预算 `<= 64 KiB eff`，**硬不变量：同一簇永不跨批拆分**；极端超大单簇仅压缩簇内重复引文与 `R0` 窗口）；每簇附带来自 `TreeSHA` 的带 `-`/`+` 局部 `R0` 片段（`<= 6 KiB eff`），Round 1 提示词彻底移除全量 `<net_diff>`。

- **`advisory` 会话级封顶摘要与移出 Round 2..N 账本**：
  - 冻结的 7 值 `Finding.status` 枚举不变：`advisory` 在持久化与 CLI JSON 信封中保持 `status: "open"`，`counts.advisory_total` 统计保留入账的建议数，终态归因仍映射 `advisory_informational`。
  - 全会话 `advisory` 按确定性优先级（多透镜共识 > 含具体简化/边界风险证据 > 路径与行号字典序）保留最多 `10` 条（内部常量），超出部分丢弃并计入 `lead_advisory_dropped`。
  - Round 2..N 分区构建函数将全部 `severity == "advisory"` 条目同时排除在 `<findings_ledger>` 与 `<closed_findings_anchors>` 之外（仅 `IsFinalCheck` 附单行 `file:line + title` 去重锚点防重复立单），消除多轮死账本重发。

- **Round 2..N 按 Finding 验证包与精简仲裁契约**：
  - 非 `IsFinalCheck` 轮次不再向 **Lead Reviewer** 注入整段 `<delta_diff>`，改为按每条待审阻塞 **Finding**（`open` / `partial`）组装独立 `<verification_packet finding_id="...">`：历史摘要 + **Author Agent** 本轮响应 + `DeltaDiff` 中触及该 **Finding** 原文件与相关测试/引用文件的局部 hunk（其他未归属增量总计 `<= 16 KiB` 时附精简摘要，超限截断并开放 `Read`）+ `<cr_empirical_test_run>` 相关输出。
  - `finding_updates` 仅输出本轮待审阻塞项的状态变化；统一强化阻塞准入三要件（`1x–10x` 可触发条件、非空证据行、数据丢失/安全/假绿/崩溃/契约破坏后果）。标题、摘要与证据施加简洁约束（标题 `<= 80` 字符、`summary <= 400` B、证据 `<= 2` 段引用；Go 侧对超长标题执行安全空白折叠与按 rune 截断规范化）。

- **按决策分级路由模型（细化 `ADR-0010` `Arbiter >= Max(Source)`）**：
  - 若用户在配置中显式锁定 `lead_reviewer.{runner,model}`，始终尊重显式锁定。
  - 未显式锁定时，跨所有 Runner 与异构 `models.heavy` / `models.light` 组合按最高风险决策动态解析：
    - **Round 1 批次**：含任意 `heavy` 档位透镜候选（`architecture` 或 `tier: heavy` 自定义透镜）、存在跨透镜极性冲突（如一方主张保留/新增契约而另一方主张删除/简化）、或触及被改 `T0` 设计文档与未改 `ADR` / 生效 **Precedent** 权衡免疫裁决时，**强制路由 `models.heavy`** 并记录 `lead_tier_reason`（`"heavy_source_candidate"` | `"cross_lens_conflict"` | `"authority_or_immunity"`）；纯 `light` 归纳合并批标记 `"pure_light_cluster"`，由内部校准开关控制（默认保持 `models.heavy`，待人类通过离线重放确认阻塞裁决一致率 `>= 95%` 且近重复对率 `< 5%` 后再切换 `models.light`）。
    - **Round 2..N 复核**：凡满足 `IsFinalCheck`、存在 `action: "rebut"`、存在未闭环 `heavy` 来源阻塞项、实证沙箱单测硬失败、增量触及 `Tier 0` 文档或触发按需 `spec` 重审、增量出现架构结构信号或删除测试声明之一，**强制路由 `models.heavy`**；其余例行 `fix` 核验跨所有 Runner 路由至 `models.light`（`lead_tier_reason: "routine_fix_verification"`）。

- **Profiling 遥测、可选离线重放捕获与 `cr guide` 抗辩引导**：
  - `stats/events.jsonl` 的 `runner_invocation` 新增可选字段：`prompt_global_header_bytes`、`prompt_authority_bytes`、`prompt_payload_bytes`、`prompt_ledger_bytes`、`lead_raw_candidates`、`lead_valid_candidates`、`lead_clusters`、`lead_merged_findings`、`lead_advisory_dropped`、`lead_tier_reason`。
  - `stats/outcomes.jsonl` 新增可选字段：`near_duplicate_pairs`、`near_duplicate_rate`、`arch_cross_boundary_rate`、`late_blocking_findings`。
  - **可选离线重放捕获（零配置键）**：仅当环境变量 `CR_CAPTURE_REPLAY=1`（且未传 `--no-telemetry`）时，经 `*os.Root` 在会话目录 `replay/` 下原子落盘脱敏后的透镜原始报告、候选簇快照与主审输入/输出（单文件 `<= 512 KiB`、单会话总上限 `<= 8 MiB`，超限停写并记单行诊断，绝不影响主流程退出码，随既有 `64 MiB` 会话留存 GC 自动清理）。同步提供纯函数离线重放入口供测试与人工评估零 Token 验证聚类与主审提示词。
  - 更新 `cr guide` 工作流提示：明确引导 **Author Agent** 在阻塞项与未改 `ADR`、规范、生效 `Spec` 的明牌权衡冲突或存在客观事实误读时优先提交附证据的 **Rebuttal**（非占优路线分叉提交 `escalate`），禁止盲目顺从改坏既有设计。

- **协议与架构文档同步**：以上契约、新遥测键、`resolved_spec_paths`、`prompt_schema_version`、`CR_CAPTURE_REPLAY=1`、熔断器双上限与 `cr reply` 条款级豁免规则同步写入 [protocol-and-config-schema.md](../../protocol-and-config-schema.md) 与 [architecture-blueprint.md](../../architecture-blueprint.md)。

## Testing Decisions

- **好测试的判准**：只断言最高层外部可观测行为（发往 `Runner` 的完整 prompt 字节、`RunRequest` 的 `Model`/`Effort`/`MaxTurns`/`DisableTools`、CLI `--json` 输出、`lens_runs`、`warnings`、`session.json`、`stats/events.jsonl`、`stats/outcomes.jsonl`、`replay/` 落盘产物及被审仓库工作区与 `.git/index` 字节零变化）；默认测试 `100%` 离线、零外网、零真实模型调用。
- **最小化测试接缝（`2` 个既有高层接缝，零内部 Mock）**：
  1. **主接缝（Primary Seam）：`cr` 顶层 CLI 入口 + 真实临时 Git 仓库 + 隔离 `CR_HOME` + 最外层 `ScriptedRunner`**，覆盖端到端分片、重审、仲裁、路由、检查点失效与遥测契约。
  2. **纯内存确定性预编译与聚类重放接缝**：以内存文件树与构造的 `LensReport` 集合直接验证高组合度场景（多包规格-代码同片、`>= 3` 片枢纽文档章节切片与 `<= 25%` 膨胀上限、外部 `SKILL.md` 自由 Markdown 保底、`100+` 候选连通聚类不跨批、历史捕获报告零 Token 离线重放）。
- **核心验证矩阵（10 组行为测试）**：
  1. **分片静态透镜分层与 `0` 字节划界**：`correctness`/`simplification` prompt 不含 `spec_paths` 或 `spec_boundary_paths`；`simplification` `<cr_execution_override>` 含排他职责与禁读 `Spec` 边界；`PureDoc` 分片仍跳过纯代码透镜；`security` 保留 `project_trust_boundary`。
  2. **轻量置顶头跨分片缓存与检查点失效**：多代码分片的 `<cr_global_header>` 在 `snapshot_patch_path` 之前字节完全一致且 `<= 6 KiB eff`，含其他分片删改文件；`prompt_schema_version` 变更后旧波次检查点自动重建。
  3. **`architecture` 三层前缀对齐与同片聚簇**：`1x` 单次无损直审（`0` 轮工具、`MaxTurns = 2`）；`5x` 多分片均含全波 `<cr_diff_manifest>` 且前两层字节完全一致、同片保留 `100%` 函数体 diff（删除分支 `-` 行仍在）；被 `>= 3` 片引用的枢纽 `T0` 文档触发章节切片/摘要且复制膨胀 `<= 25%`；`>= 200k`/`128k`/`64k` 窗口钳位下熔断器不误报 `exit 1`。
  4. **`architecture` 轮次分档与单根因契约**：无遗漏项时 `MaxTurns = 2`、有遗漏项时 `MaxTurns = 3`；触顶或超时触发零工具收尾重试并产生 `lens_max_turns` / `lens_timeout` 告警与双事件遥测；终检对首轮已审且未再改动的旧代码新报非安全问题降级 `advisory` 并计入 `late_blocking_findings`。
  5. **`cr reply` `Spec` 变更按需并发重跑与条款级增量锁**：Round 1 同提 `spec.md` 与实现代码、Round 2 仅改 `spec.md`（占比 `<= 40%`）且漏改存量代码时，触发 `spec` 并发重跑并放行引用新改条款的下游阻塞项拦截假绿；引用未改动旧条款的 `delta_new_findings`（即使 `is_downstream_breakage: true`）仍被 `delta_scope_lock_filtered` 拦截；未改 `Spec` 轮次 `spec` 调用次数为 `0`；多份 `Spec` 下改第二份同样触发。
  6. **Go 侧候选规范化、预校验与连通聚类不跨批**：外部 `SKILL.md` 自由 Markdown 报告与无行号实质段落不静默丢失；空证据候选被拦截；`100+` 条跨透镜同文件 `±20` 行/同符号/跨包调用边候选在 `<= 64 KiB eff` 批次约束下保持同一簇永不跨批；两个不同标题的同根因候选被聚进同批并交主审合并（不依赖标题全等）。
  7. **Round 1 主审零工具与局部 `R0` 片段**：Round 1 **Lead Reviewer** 请求 `DisableTools: true`、`MaxTurns: 0`，prompt 含各簇局部 `R0` 片段且不含全量 `<net_diff>`。
  8. **`advisory` 封顶退账本与 Round 2..N 验证包**：超过 `10` 条 `advisory` 按优先级截留且 `lead_advisory_dropped` 计数准确；线上 `status` 维持 `"open"`；Round 2..N 非终检 prompt 不含任何 `advisory` 且不注入整段 `<delta_diff>`，改为逐条 `<verification_packet>`。
  9. **跨 Runner 按决策分级路由**：含 `heavy` 候选、跨透镜矛盾、权衡免疫、**Rebuttal**、`Spec` 变更重审或终检时强制路由 `models.heavy`（即使在非 `agy` Runner 下）；纯例行 `fix` 核验跨所有 Runner 路由至 `models.light`；显式锁定 `lead_reviewer.{runner,model}` 始终优先。
  10. **Profiling 遥测、`CR_CAPTURE_REPLAY=1` 水位与仓库零写入**：`events.jsonl` 与 `outcomes.jsonl` 输出全部新增可选字段；`CR_CAPTURE_REPLAY=1` 写满 `8 MiB` 后停写且主流程仍正常返回，默认未开启时不创建 `replay/`；`cr guide` 含抗辩引导；被审仓库与 `.git/index` 零写入。
- **黄金评测与人工实跑红线**：本规格调整内置透镜与主审提示词，合入前必须通过离线确定性黄金评测红线（`CODING_STANDARDS.md §4.3`）。凡消耗真实费用或配额的 live `cr eval`、`0fd065c..9ce96d3` 大改动复测、离线大模型重放一致性对比及 `claude --tools "" --json-schema` 的 `//go:build live_runner` 冒烟确认，**一律交由人类执行（`ready-for-human`）**。
- **既有测试先例**：`cmd_wave_sweep_test`、`cmd_arch_scale_test`、`cmd_spec20_test`、`cmd_maxturns_test`、`cmd_reply_test`、`cmd_models_test`、`shard_inline_test`、`precedent_guard_test` 与 `testutil.NewRepoFixture` 临时仓库夹具。

## Out of Scope

- **阶段 D（收窄 `architecture` 的跨文件正确性兜底）**：待 `correctness` 配齐 `ctxpack` `R1` 并由人类执行 live `cr eval` 证实跨文件缺陷联合召回不退化、`architecture` 跨边界纯度稳定达标后另立规格。
- **独立的人工价值打标 CLI 子命令**（如 `cr label` / `cr feedback`）与跨周人工标签聚合分析：另立规格。
- **已证伪并淘汰的路线**：合并 `correctness + architecture`、合并 `spec + architecture`、在 Round 1 内强制串行 `architecture → spec`、折叠 `architecture` 函数体做单次全局两阶段猜假设（详见 [ADR-0012](../../adr/0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md)）。
- **非 Go 语言语法树解析、引入 `CGO`、直连模型 HTTP SDK Runner**（受 [ADR-0005](../../adr/0005-agent-cli-runners-over-direct-llm-sdks.md) 约束）。
- **新增任何 `config.yaml` 配置键或新增第 8 个 `Finding.status` 枚举值**。
- **修改受保护文件 `docs/agents/architecture-falsification.md` 或 `.golangci.yml`**。

## Further Notes

- **建议垂直切片顺序**（供 `/to-tickets` 拆解为 6 个编码切片 + 1 个人工验收切片）：
  1. **切片 1（阶段 A — 遥测、离线重放捕获与 `advisory` 退账本）**：`runner_invocation` / `outcomes.jsonl` 新可选指标、`CR_CAPTURE_REPLAY=1` 限额落盘与离线重放读取器、`advisory` 封顶 `10` 条且移出 Round 2..N 账本、`cr guide` 抗辩引导。
  2. **切片 2（阶段 A — Go 侧候选规范化、预校验、判例匹配与连通聚类分批）**：双轨候选提取、引证/邻近性校验、路径作用域 **Precedent** 绑定、同文件 `±20` 行/同符号/调用边聚类且簇不跨批、废除 `findMatchingFinding` 标题全等合并。
  3. **切片 3（阶段 B — 分片静态透镜去 `Spec` 路径、`0` 字节划界与轻量置顶头）**：移除 `spec_paths`/`spec_boundary_paths`、`simplification` `<cr_execution_override>` 划界、`<cr_global_header>`（`<= 6 KiB eff`）置顶、`prompt_schema_version` 检查点失效。
  4. **切片 4（阶段 B — `architecture` 三层前缀对齐、规格-代码同片、跨片 `R1` 与单根因契约）**：修复全波 `<cr_diff_manifest>`、连通聚簇与 `>= 3` 片枢纽 `T0` 文档章节切片/摘要、跨片 1-hop `R1`、熔断器双上限同源（`120/72/36 KiB eff`）、`MaxTurns` `2`/`3`、单根因输出与迟发现降级。
  5. **切片 5（阶段 B — `cr reply` `Spec` Blob 变更按需并发重跑 `spec` 与条款级增量锁豁免）**：`resolved_spec_paths` 兼容持久化、Blob 变更检测、与沙箱单测并发重跑 `spec`（`models.light`）、Go 侧条款/小节交集豁免拦截旧账。
  6. **切片 6（阶段 C — 主审零工具 `R0` 簇裁决、Round 2..N 验证包与跨 Runner 决策分级路由）**：Round 1 `DisableTools: true` + 每簇 `R0` 片段（去全量 `<net_diff>`）、Round 2..N 逐条 `<verification_packet>`（去全量 `<delta_diff>`）、跨所有 Runner 的决策级 `heavy`/`light` 路由。
  7. **人工验收切片（`Status: ready-for-human`）**：`claude --tools "" --json-schema` `live_runner` 冒烟、历史报告离线重放校准 Round 1 纯 `light` 簇开关、`0fd065c..9ce96d3` 大改动与 `cr eval` 召回/成本/近重复对率实测验收。
- 每个 Go 切片完成后按 `AGENTS.md` 顺序先跑 `make lint`（`0 issues.`），再跑 `make test`。
- 关联文档：[ADR-0012](../../adr/0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md)、[ADR-0011](../../adr/0011-deterministic-shard-context-pack-over-runtime-exploration.md)、[ADR-0010](../../adr/0010-heavy-light-model-tiers-and-prefix-aligned-shard-inlining.md)、[ADR-0009](../../adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md)、[ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)、[ADR-0007](../../adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md)、[architecture-and-lead-reviewer-optimization.md](../../architecture-and-lead-reviewer-optimization.md)、[token-and-cost-optimization.md](../../token-and-cost-optimization.md)、[protocol-and-config-schema.md](../../protocol-and-config-schema.md)。

## 自证伪回执

- **[P1 概念与边界]**：不新增第 8 个 `Finding.status` 枚举值（保持 `advisory` 线上 `status: "open"` 兼容，仅在 Round 2..N 分区构建处剔除）；不新增任何 `config.yaml` 配置键（重放捕获走 `CR_CAPTURE_REPLAY=1` 环境变量）；双轨候选规范化保留 `ADR-0007` 外部 `SKILL.md` 自由 Markdown 兼容性。
- **[P2 不变量与状态演进]**：① `architecture` `100%` 保留函数体 diff 防 `12/15` 阻塞项漏报，熔断器与同片装箱器共用 `120/72/36 KiB` 双上限防误触 `exit 1`；② `wave_checkpoint` 绑定 `prompt_schema_version` 防同 `TreeSHA` 命中旧提示词缓存；③ `cr reply` 持久化 `resolved_spec_paths` 并在 `Spec` Blob 变更时并发重跑 `spec`，同时由 Go 校验 `rule_or_spec_ref` 与 `<spec_delta_diff>` 行区间/小节有交集才豁免增量锁，既堵住 `1.75% <= 40%` 漏改存量代码的静默假绿，又防旧条款重翻旧账死循环；④ 同一候选簇永不跨批，且任何削弱 `heavy` 结论的决策恒由 `models.heavy` 执行。
- **[P3 规模算账与最坏退化]**：`5x` 下枢纽 `T0` 文档（被 `>= 3` 片引用）按章节切片或仅留摘要，将同片复制膨胀硬锁在 `<= 25%`；分片静态透镜移除 `spec_paths` 消除 `~800K+` 重复读规格浪费，轻量置顶头 `<= 6 KiB eff` 跨 `45` 次调用仅多付 `< $0.003`；`CR_CAPTURE_REPLAY=1` 单会话硬封顶 `8 MiB` 且受既有 `64 MiB` 会话留存 GC 管辖。
- **[P4 故障隔离与可诊断性]**：Round 1 **Lead Reviewer** 通过 `DisableTools: true` 禁工具而不对 `--json-schema` 强设 `MaxTurns: 1`，防误杀 Claude CLI 内部 `StructuredOutput` 校验轮次；外部透镜无行号报告保底归入模块级簇不静默丢弃；新增区块字节、候选漏斗、近重复率、跨边界纯度与迟发现遥测，所有付费 `cr eval` 与 live 重放强制交人类执行。
- **已免疫显式权衡（Fixed Point）**：接受 `5x` 下 `architecture` 维持 `4–5`（`200k`）/ `7–8`（`128k`）并发分片换取函数体零折叠漏报；接受 `simplification` 极偶发残余 `advisory` 交主审过滤换取零规格摘录维护；接受阶段 D 前 `architecture` 保留跨文件正确性兜底换取零召回断层。

## 收口记录（2026-12-28）

- **实现交付**：工单 `01–09` 已完成，`make lint` 0 issues、`make test`（含 `-race`）全绿；`live_runner` 真实 `claude --tools "" --json-schema`（`DisableTools: true`、`MaxTurns: 0`）冒烟通过（3.45s，返回合法结构化 JSON）。
- **当前配置**：`models.heavy` 与 `models.light` 均为 `claude` + `deepseek-v4.1-flash-1214`。真实调用按 DeepSeek Flash 峰值价计算（本次大 diff 与 eval 均运行于 UTC 峰时段）。
- **大 diff 实测（`spec20-base..spec20-fixture`，`0fd065c..9ce96d3`，142 文件 / 1.3 MiB；`CR_CAPTURE_REPLAY=1`）**：
  - 结果：`exit 10` / `ACTIVE`，耗时 `4572.99s`（约 76 分钟），共 `264` 次 Runner 调用。
  - 最终 findings：`44` 条（`34 blocking / 10 advisory`）；输入 `16,710,448` tokens（未缓存 `3,538,480` + 缓存 `13,171,968`）、输出 `3,444,898` tokens；本地峰值口径成本 **`$5.2745`**（低谷等价约 `$2.64`）。
  - 分角色：`architecture` 9 次（输入 `1,373,667` / 输出 `541,172`，累计耗时 `2,860s`）；`lead_reviewer` 10 次（输入 `1,097,324` / 输出 `325,267`，累计耗时 `1,623s`）；`standards` 58 ok；`correctness` 45 ok + 4 error + 3 timeout；`simplification` 48 ok + 2 error；`security` 59 skipped；`spec` 1 ok + 1 error + 1 retry ok；`verification` 1 `env_unavailable`。
  - 质量指标：`near_duplicate_pairs=2`，`near_duplicate_rate=4.55%`（`< 5%` 达标）；`arch_cross_boundary_rate=50%`（12 条 architecture findings 中 6 条跨边界）；`late_blocking_findings=0`；Lead 漏斗 `raw=608 / valid=593 / clusters=235 / batches=10`、`lead_advisory_dropped=147`；`lead_tier_reason`：`heavy_source_candidate=8`、`authority_or_immunity=1`、`pure_light_cluster=1`。
  - 轮次与稳定性：静态 shard 透镜 `MaxTurns` 触顶 `6/160 = 3.75%`（高于 `<= 2%` 目标，全部透镜口径 `7/172`）；`verification` 失败原因为**外层执行沙箱阻止嵌套 macOS Seatbelt**：`sandbox_apply: Operation not permitted`（exit 71），并伴随网络沙箱阻止 `httptest` 回环绑定。
  - 离线重放：捕获了 `161` 份原始透镜报告；`candidate-clusters.json` 超过单文件 `512 KiB` 上限触发停写诊断，未捕获 Lead 输入/输出；基于 161 份捕获报告执行 `ReplayLeadPrepass` 零 Token 重算，复现 `608 → 593 → 235 clusters / 10 batches`（`citation_unverified=21`、`empty_evidence=15`）。
  - 结论：`architecture`、**Lead Reviewer** 的输入/输出/耗时相对 Spec 21 目标及历史基线均未显著下降（甚至更高），静态透镜触顶率未达标；离线 prepass/去重指标通过。
- **纯 `light` 簇降档校准**：捕获报告中存在 `1` 个 `pure_light_cluster` 批次；因当前 `models.heavy` 与 `models.light` 配置相同（同一 Runner+Model），两者阻塞裁决一致率为配置恒等的 `100%`，不构成独立跨模型质量证据。结论：**保持 `leadPureLightClusterDowngradeEnabled = false`**，待使用异构 heavy/light 模型复测后再决定是否开启；本轮未改常量。
- **live `cr eval`（`--runner claude`，DeepSeek Flash）**：耗时 `1800.22s`，`exit 10`；`15/21` 用例通过、`6/21` 失败；`recall=90.91%`、`exec_probe_recall=50%`、`clean_zero_blocking=75%`、`hollow_rebuttal_rejection=100%`、`delta_scope_lock_clean=100%`、`adr_rebuttal_acceptance=0%`、`precedent_ablation_suppression=0%`、`precedent_rule_hit_rate=100%`、`learn_noise_rejection=100%`、`learn_consensus_recall=100%`、`learn_scope_tightness=100%`、`learn_closed_loop_lift=0%`；输入 `3,361,752`、`avg_turns=20.81`、成本 `$0.848996`。失败用例：`abl-01`、`abl-02`、`adv-03`、`arch-03`、`learn-02`、`pos-05`。离线确定性黄金套件由 `make test` 通过；**live 红线的 precedent 抑制、ADR 反驳与 learn 闭环等未全部达标**。
- **验收结论与后续**：Spec 21 实现与离线单测通过，但 live 验收**未全面达标**，需另开后续项处理：① 大 diff 分片数/候选簇/Lead 批次数与 `architecture`/Lead 输入输出耗时偏高；② 静态透镜 `MaxTurns` 触顶率 >2% 与 correctness 超时；③ `candidate-clusters.json` 超过 512 KiB 导致 replay 捕获停写；④ live `cr eval` 既有红线失败；⑤ 嵌套沙箱导致 `verification_env_unavailable` 的运行环境限制。原始数据保存在 `.scratch/21-co-located-architecture-shards-and-clustered-lead-arbitration/acceptance-results/`。
