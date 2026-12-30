# 22: 模型能力编译态装箱、透镜单一职责去重、认识论分级推理、共享证据范式化与按包实证门禁

**Status:** implemented（Step 1 live replay 与 Step 2 live cr eval 验收于 2026-12-30 全部达标通过，Step 3 5x 封版复测留待按需执行，见文末收口记录）

## Problem Statement

在 [Spec 21](../21-co-located-architecture-shards-and-clustered-lead-arbitration/spec.md) 合入后的全量 Profiling 与基准实测中（公开仓库 `github.com/hryang/code-review` 可复现区间：样本 A 为 `Spec 21` 实现变更——Round 1 初审工作区快照 `80` 文件 / `+15,705/-763` 行 / `809.7 KiB`，`5` 个 **Review Round**，峰时 `$3.8889`，`27` 条阻塞 **Finding** = `6.94/$1`，定稿提交 `221cfd1..c7345f9` 为 `88` 文件 / `+17,450/-820` 行，`192cc7d..c7345f9` 含前置提交为 `97` 文件 / `+18,042/-936` 行；样本 B `0fd065c..9ce96d3`、`142` 文件 / `1.32 MiB`、`1` 个 **Review Round**、峰时 `$5.2745`、`34` 条阻塞 **Finding** = `6.45/$1`、静态分片 `MaxTurns` 触顶率 `3.75% > 2%`；样本 C `c7345f9` `cr eval` `15/21` 通过 / `6/21` 失败；历史对照基线 `0fd065c..b018081`），系统仍面临五项结构性瓶颈：

1. **一刀切 `64 KiB` 脱节装箱、二分裂变与非 Go `Complete=false` 盲区**：静态分片波对所有 `>= 128k` 模型硬编码 `64 KiB` 上限，且初装器未读取模型窗口上限、窗口识别表未收录 `deepseek-*`；先按原始 Diff 字节装箱再在 `NeedsSplit` 时按文件数对半劈裂且永不重装叶子片，导致 `809.7 KiB` 碎裂为 `37` 片（中位 `20.1 KiB`、`16 < 16 KiB`、最小 `670 B` → `94` 次静态调用）；非 Go 文件在回退路径硬编码无全文作用域，令 `.md`、配置等 `100%` 恒为 `Complete=false`（`standards` 均 `7.57` 轮重读已内联正文）；全局 `spec` 超 `64 KiB` 即跌落 `0` 字节内联悬崖，在 R1/R2 连续撞死 `12` 轮上限。
2. **跨透镜高比例重复劳动与内置 `simplification` 指令互搏（单位美元有效产出失衡）**：历史 `163/163` 条 `advisory` 修改率为 `0%`；`simplification` 占账单 `12.0%–14.6%`（样本 A/B 合计 `$1.24`）却产出 **`0` 条独有阻塞（`0.00/$1`）**，其内置指令仍残留读 `Spec`、`Out of Scope`、调 `Read` 读已内联伴生文件及翻全仓调用方查签名破坏条款，与末尾 `<cr_execution_override>` 互搏并在样本 B 两次撞死 `8` 轮上限；`standards` 占账单 `22%`（三场 `22` 条独有阻塞中 `63.6%` 为回溯挑刺已完结旧 `Spec`、Fowler 12 类通用坏味道独有阻塞为 `0%` 且与 `simplification` 的 `advisory` 重叠 `70%–90%`，在零成文规范的外部仓库仍全量空烧）；`architecture` 的阻塞项在 `Spec 20` 全仓 `R1` 就位后已有 **`70.0%–75.0%`**（样本 B `7/10`、样本 A `9/12`）与 `correctness` 完全重合，导致跨边界纯度停留在 `46.2%–50.0%`。
3. **一刀切 `EffortHigh` × 开放式负向自证思考税与收尾重试双倍沉没**：输出占总账单 `77.8%–78.4%`，其中 **`~94%–95%`（约占整场账单 `~73.3%`）为不可见 `thinking_tokens`**；`Complete=true` 零工具干净分片失去工具轮次停机锚点，单次均价反达 `Complete=false` 的 `2.95x`（极端 `51 B` `"No issues found."` 空转 `518.7 s`、消耗 `86,334` 输出 Token）；且 `MaxTurns` 触顶后的零工具收尾重试继续继承 `EffortHigh`，引发 `240 s` 思考超时，令前序探索与收尾重试双倍沉没。
4. **多决策提示词与重放快照的 $O(N \times |\text{Context}|)$ 反范式内嵌复制**：Round 1 每簇独立内嵌 `6 KiB` `R0` 片段（膨胀至 `793 KB` / `10` 批，并使 `candidate-clusters.json` 超过 `512 KiB` 触发离线重放停写）；Round 2..N 验证包借目录名子串与整目录 `*_test.go` 广播匹配，将 `153 KB` `DeltaDiff` 与 `~38 KB` 实测输出重复粘贴进 `22` 个包，制造 **`2,003,890 B`（`2.00 MB`、`1.28M` 输入 Token、`$0.2056`）** 全场最贵单次调用，且嵌套结构污染 `prompt_ledger_bytes` 遥测。
5. **后置噪音丢弃、标签级豁免失配、全仓连坐实证钳制与接缝分叉**：`107–147` 条单透镜纯 `advisory` 走完 `10` 批 **Lead Reviewer** 后才在 Go 侧丢弃；多透镜聚类合并为单条 **Finding** 后，豁免守卫仍逐个剥离单一 `sup.Lens` 字符串，留下同簇其余透镜标签继续阻塞（导致样本 C `abl-01`/`abl-02`/`learn-02` 豁免抑制率跌至 `0%`）；Round 2 实证门禁只要单包测试失败（`HardFailure`）即将全仓 `22` 条本包已绿的 `fixed` **Finding** 连坐打回 `partial`，在 Rounds 3–5 额外制造 **`66` 个冗余验证包**；Round 2 `spec` 增量重审漏接零工具收尾重试，`outcomes.jsonl` 漏写会话累计输入/输出 Token，且外层沙箱阻止嵌套 Seatbelt 缺少前置诊断。

## Solution

依据设计蓝本 [reasoning-and-context-normalization.md](../../reasoning-and-context-normalization.md)，以 **5 项正交通用机制**（零新增 `config.yaml` 配置键、零新增 `Finding.status` 枚举值）一次性消除上述全部根因：

1. **模型能力四档动态编译态装箱、共享静态分片树与三分类产物完备度**：补齐 `deepseek-*` 等窗口识别，按四档能力表（封顶 `72/88 KiB eff` / `12` 文件，DeepSeek 属 `48/64 KiB eff` / `8` 文件）执行单趟编译态装箱；静态分片波全员取最小值共享唯一分片树以保住 `75%+` 前缀缓存；按产物依赖类别判定完备度（无调用边产物装入即 `Complete=true` 零工具、Go 维持 AST 严格判定、非 AST 存量源码预装全文但诚实保留 `Complete=false` + `2` 轮）；全局 `spec` 改用优先级渐进内联消除 `64 KiB` 悬崖。
2. **透镜职责正交去重与内置 `simplification` 单一职责去壳瘦身**：不跨仓缝合 Fowler 12 坏味道（严守 [ADR-0007](../../adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md) 的 `1:1` 上游溯源）；内置 `simplification` 及其伴生 `ponytail` 快照直接删除读 `Spec`/`Out of Scope`、调工具读已内联伴生文件及跨文件查调用方的冗余段落，并新增导出符号与外部调用指针死代码防误报护栏；`standards` 收口为纯“成文规范 + `rule` **Precedent**”合规审计（禁回溯挑刺已归档旧 `Spec`，且零成文规范外部仓在 `simplification` 启用时 `0` Token 自动跳过）；正式启动 `architecture` Stage D 收窄至跨边界职责。
3. **认识论复杂度分级推理、单遍负向停机契约与统一有界执行接缝**：`simplification`（默认锁零工具）与非 `T0` 普通文档 `standards` 调度 `ReasoningEffortNone`，规范/归纳与全部零工具收尾重试调度 `ReasoningEffortMedium`，核心缺陷透镜与冲突/抗辩/终检主审保持 `ReasoningEffortHigh`；在 `Complete=true` 零工具提示词中注入单遍前向停机契约；将初审与 `cr reply` `spec` 增量重审统一收口至单一有界执行接缝。
4. **提示词与离线重放共享证据范式化（Prompt 3NF `<shared_evidence>`）**：在 Round 1 与 Round 2..N 提示词中将 `<shared_evidence>` 与 `<findings_ledger>` 设为顶层同级兄弟块，硬保证任意 `R0`、`DeltaDiff` 或 `<cr_empirical_test_run>` 字节区间单次调用至多出现 `1` 次；废除目录子串与整目录测试广播，改用严格三层归属链与可读 `id@path:start-end` 外键；单批 `<= 64 KiB eff` 且 `<= 15` 项，超限按不相交 **Finding** 拆批永不截断修复 hunk；同源压缩 `candidate-clusters.json` 恢复离线重放捕获并修正 `prompt_ledger_bytes`。
5. **前置风险守恒漏斗、问题级豁免原子抑制、按包精准实证钳制与全会话计量**：Round 1 分批前 `100%` 保护含 `blocking`、多透镜共指或来自缺陷类透镜的候选簇，仅对单透镜 `simplification`/`standards` 纯 `advisory` 簇去重封顶至 `20` 条；在簇头顶置绑定路径命中的豁免 **Precedent**，并以校验行锚点重叠的**问题级原子抑制**移除合并 **Finding**；Round 2..N 实证门禁改为按包放行已绿项为 `fixed` 并退出下轮验证包，同时会话级 `HardFailure` 仍硬阻断 `APPROVED`（`exit 10`）；补齐 `outcomes.jsonl` 累计输入/输出 Token 及 `cr doctor`/`cr eval` 嵌套 Seatbelt 前置诊断告警。

**显式 ADR 演进声明**（已落盘为 [ADR-0013](../../adr/0013-capability-tiered-packing-orthogonal-lenses-and-normalized-evidence.md)）：
- _Refines [ADR-0010](../../adr/0010-heavy-light-model-tiers-and-prefix-aligned-shard-inlining.md)_：静态分片水位从固定 `64 KiB` 演进为四档模型能力表（封顶 `88 KiB eff` / `12` 文件），并兑现 `simplification` / 非 `T0` 文档 `EffortNone` 与零工具收尾重试 `EffortMedium` 的内部推理降档；
- _Refines [ADR-0011](../../adr/0011-deterministic-shard-context-pack-over-runtime-exploration.md)_：非 Go 文件从统一“仅 hunk 窗口 + `Complete=false`”细化为按三类产物依赖判定 `FullBody` 预装与 `Complete`；
- _Refines [ADR-0012](../../adr/0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md)_：正式启动 `Stage D` 收窄 `architecture` 跨边界职责（`Spec 20` 全仓 `R1` 已验证 `70%–75%` 阻塞重叠），并将每簇/每包内联证据升级为 `<shared_evidence>` 范式化表；
- _Refines [Spec 05](../05-builtin-sota-lens-contracts/spec.md)_：内置 `simplification` 快照直接去冗余收敛至单一职责，且零成文规范外部仓库自动 `0` Token 跳过 `standards`。

**定量目标**（峰时价口径，低谷等价 `50%`，优化后数值待人类实测验收）：
- **`1x` 常规变更（`~120–150 KiB`，`2` 轮）**：成本 `$0.42–$0.62 → ~$0.14–$0.22`（零成文规范仓再降 `~20%`），效率 `~8–10 → ~18–24 条阻塞/$1`；
- **`5x` 样本 A（`809.7 KiB`，`27` 阻塞）**：成本 `$3.8889 → ~$1.38–$1.73`，效率 `6.94 → ~15.6–19.5 条阻塞/$1`，收敛轮次 `5 → 2–3` 轮；
- **`5x` 样本 B（`1.32 MiB`，`34` 阻塞）**：成本 `$5.2745 → ~$1.95–$2.45`（`>= 13.5 条阻塞/$1`），静态分片 `MaxTurns` 触顶率 `<= 2%`，`candidate-clusters.json <= 512 KiB`，`arch_cross_boundary_rate >= 75%`；
  - **黄金评测红线**：`precedent_ablation_suppression == 100%`、`learn_closed_loop_lift == 100%`、`exec_probe_recall == 100%`、`recall >= 85%`、`neg-01..03` 干净用例 `100%` 零阻塞且相对基线 `regressed_cases == 0`；默认 `cr eval` 严格 `SuiteReport.Passed` 与退出码语义保持不变，已知 ADR 权衡极性边界 `adv-03-valid-adr-rebuttal` / `arch-03-immunized-adr-tradeoff` 只能通过显式 `--allow-known-failures` 验收参数放行并单列记录。

## User Stories

1. 作为使用 `200k` / `1M` 高吞吐旗舰模型的开发者，我希望静态 **Review Shard** 的装箱水位按模型能力上浮至 `72/88 KiB eff`（最多 `12` 文件），以便减少不必要的分片调用税并保持注意力集中。
2. 作为使用 `deepseek-*` 或常规 `128k` 模型的开发者，我希望窗口解析器准确识别模型档位并采用 `48/64 KiB eff`（最多 `8` 文件）软硬水位，以便消除碎分片裂变且不击穿 `600 s` 超时线。
3. 作为使用 `64k` 或更小窗口 `light` 模型的用户，我希望装箱水位自动向下钳位至 `24/32 KiB eff` 或 `12/16 KiB eff`，以便绝不发生爆窗。
4. 作为在配置文件中显式设置 `session.shard_max_diff_bytes` 的用户，我希望四档动态水位始终受我显式设置上限的钳位，以便保留手动收紧分片大小的控制权。
5. 作为配置了异构模型（例如 `correctness` 用 `200k`、`standards` 用 `64k`）的用户，我希望静态分片波全员共享唯一分片树（水位取最小值），以便跨透镜前缀缓存命中率不会因边界错位跌至 `0%`。
6. 作为评审大型变更的开发者，我希望装箱器直接按编译后 `ctxpack` 有效字节单趟装箱并在溢出时按字节权重切分，以便不再出现 `670 B` 的碎片分片或合片导致的 `Complete: true → false` 退化。
7. 作为评审包含 Markdown、YAML、JSON、TOML 或无调用边新增文件的开发者，我希望这些自包含产物全文装入后即标记 `Complete=true`（`0` 工具轮），以便 `standards` 不再耗费 `7–13` 轮重复读取已内联文档。
8. 作为评审 Python、TypeScript、Rust 或 Java 等非 Go 存量修改代码的开发者，我希望编译器尽可能预装本文件完整 `R0`（免重读本文件）但诚实保持 `Complete=false`（保留 `2` 轮定向 `Grep → Read`），以便既省轮次又不漏报跨文件调用方破坏。
9. 作为评审 `> 64 KiB` 大改动并依赖 `spec` **Review Lens** 的开发者，我希望 `spec` 按优先级渐进内联 diff hunk 并列出精确未装入指针，以便不再在 `65 KiB` 处跌落 `0` 字节内联悬崖撞死 `12` 轮上限。
10. 作为维护内置透镜质量的开发者，我希望内置 `simplification` 与伴生 `ponytail` 快照直接删除读 `Spec`/`Out of Scope`、调工具读已内联伴生文件及跨文件排查调用方破坏的冗余段落，以便消除提示词内部互搏和无谓的工具超时。
11. 作为挂载外部未去壳原版 `ponytail-review/SKILL.md` 的用户，我希望运行期 `<cr_execution_override>` 依然完整保留并压制跨界行为，以便不破坏 [ADR-0007](../../adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md) 双轨兼容。
12. 作为审视零工具 `simplification` 报告的开发者，我希望它严禁将导出符号或带 `<cr_callers>`/`<cr_unexpanded>` 外部调用指针的函数误报为“未使用的死代码”，以便保证干净代码零阻塞误报。
13. 作为在无 `CODING_STANDARDS.md`/`AGENTS.md`/`ADR` 且无命中 `rule` **Precedent** 的外部仓库运行 `cr` 的用户，我希望当 `simplification` 启用时 `standards` 自动 `0` Token 跳过，以便不再为永不阻塞的通用坏味道白付 `~22%` 账单。
14. 作为在有严格成文规范仓库运行 `cr` 的维护者，我希望 `standards` 专注核查成文规范与 `rule` **Precedent**、不输出无规范依据的通用坏味道，也不对已封存/被取代的历史 `Spec` 提出回溯改写阻塞，以便把算力集中在真实硬红线违背与生效契约矛盾上。
15. 作为显式关闭 `simplification` 但仍运行无成文规范仓库的用户，我希望 `standards` 回退为 `ReasoningEffortNone` 轻量运行而不致整个仓库完全失去简化/整洁度建议出口。
16. 作为评审多包大改动的开发者，我希望 `architecture` 正式收窄至跨边界职责（`>= 2` 包拓扑、`T0 ↔ T1` 契约失配、跨轮持久化状态演进），而由配有全仓 `ctxpack` `R1` 的 `correctness` 负责单包与 `1-hop` 实现缺陷，以便把 `architecture` 跨边界纯度提升至 `>= 75%` 并消除 `70%–75%` 阻塞重叠。
17. 作为关注成本的负责人，我希望 `simplification`（默认锁零工具）与非 `T0` 普通文档分片的 `standards` 调度 `ReasoningEffortNone`，以便确定性砍掉无独有阻塞产出的隐藏思考账单。
18. 作为使用 `correctness`、`security`、`architecture` 或 `verification` 的开发者，我希望这些核心缺陷防线严禁使用 `ReasoningEffortNone`（仅 `< 4 KiB eff` 单文件零契约变更微小片允许降 `Medium`），以便守住硬代码缺陷召回底线。
19. 作为在干净 `Complete=true` 分片上运行静态透镜的用户，我希望提示词注入单遍前向停机契约（核验完一次无具体反例即立刻输出 `"No issues found."`），以便遏制数万 Token 的开放式负向自证空转。
20. 作为遇到初审或 `cr reply` `spec` 增量重审触及 `MaxTurns` 的用户，我希望两条路径统一经由同一有界执行接缝触发零工具收尾重试，且收尾重试强制使用 `ReasoningEffortMedium`，以便 `15–30 s` 稳态落盘而不再撞死 `240 s` 超时。
21. 作为运行 Round 1 **Lead Reviewer** 的开发者，我希望各簇共享的 `R0` 切片集中定义在顶层 `<shared_evidence>` 中且单次调用内至多出现 `1` 次，各簇通过可读外键引用，以便大幅降低批次数与重复输入 Token。
22. 作为运行 Round 2..N **Lead Reviewer** 的开发者，我希望 `DeltaDiff` 切片与 `<cr_empirical_test_run>` 集中渲染在顶层 `<shared_evidence>` 中，废除目录名子串与整目录 `*_test.go` 广播匹配，以便彻底消除 `2.00 MB` 提示词爆炸。
23. 作为在极端重构轮次一次提交 `30+` 条修复的 **Author Agent**，我希望 `<shared_evidence> + <verification_packets>` 超出单批 `64 KiB eff` 或 `15` 项时按不相交 **Finding** 拆批验证，以便零修复 hunk 被暴力截尾、不会引发虚假 `stall_fix_escalated`（`exit 20`）。
24. 作为依赖遥测剖析与离线重放的开发者，我希望 `<shared_evidence>` 与 `<findings_ledger>` 互为顶层同级兄弟块使 `prompt_ledger_bytes` 统计精确，且 `candidate-clusters.json` 复用范式化 `R0` 表维持在 `<= 512 KiB` 内恢复重放捕获。
25. 作为担心低价值建议淹没主审的开发者，我希望 Round 1 分批前仅对单透镜 `simplification`/`standards` 纯 `advisory` 簇去重并封顶至 `20` 条，以便减少无效主审批次。
26. 作为担心真缺陷被单透镜低估标成 `advisory` 而遭误删的维护者，我希望前置噪音漏斗 `100%` 放行含 `blocking`、多透镜共指或来自 `architecture`/`spec`/`correctness`/`security`/`verification` 的全部候选簇交主审复核。
27. 作为配置了生效 `exemption` **Precedent** 的团队成员，我希望豁免 **Precedent** 顶置绑定到对应 `<cluster>` 头部，且在多透镜聚类合并为单条 **Finding** 时按**问题级原子操作**整体移除，以便彻底消除 `abl-01`/`abl-02`/`learn-02` 的残余漏抑制。
28. 作为担心豁免误吞同文件真实安全漏洞的维护者，我希望问题级豁免抑制仍严格校验 `precedent_id`、路径作用域与行区间锚点重叠，以便同一文件未豁免行的真实缺陷 `100%` 保持阻塞。
29. 作为在 Round 2 修复了多包缺陷、仅剩某单一测试包未通过的 **Author Agent**，我希望目标文件所属包及配对测试已绿的 **Finding** 正常闭合为 `fixed` 并彻底退出下轮验证包，以便不再出现 `66` 个全仓连坐冗余重审包。
30. 作为严格守卫构建质量的发布负责人，我希望只要会话级 `HardFailure == true`（无论失败测试是否对应现存开放 **Finding**），`cr reply` 绝不返回 `exit 0`（`APPROVED`），以便杜绝任何破损构建假绿。
31. 作为分析历史成本趋势的管理者，我希望 `outcomes.jsonl` 准确落盘每场 **Review Session** 累计输入与输出 Token（与 `events.jsonl` 账本一致）。
32. 作为在外层受限沙箱或容器中运行 `cr doctor` / `cr eval` 的开发者，我希望提前看到嵌套内核沙箱（Seatbelt/`bwrap`）不可用的只读诊断告警，且 `cr` 绝不削弱 `ephemeral-worktree-exec` 的强制隔离底线。
33. 作为维护零侵入不变量的团队成员，我希望本次全部改动严守被审仓库物理零写入与 `*os.Root` 隔离边界（[ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)），零新增 `config.yaml` 配置键、零新增 `Finding.status` 枚举值。
34. 作为跨平台分发负责人，我希望继续以 `CGO_ENABLED=0` 构建纯静态二进制，不引入任何 CGO 或 Tree-sitter C 依赖。
35. 作为依赖离线验证的工程师，我希望全部新增不变量与历史语料零 Token 回测在 `make test` 中离线秒级通过。
36. 作为控制真实 API 费用的管理员，我希望涉及付费模型调用的主审单点重放、`cr eval` 新探针与单次 `5x` 封版复测全部标记为 `ready-for-human` 由人类分步执行。

## Implementation Decisions

### 1. 模型能力四档动态编译态装箱、共享静态分片树与渐进式 `spec` 内联

- **模型能力装箱表与窗口识别补全**：模型窗口解析模块补齐对 `deepseek-*`（默认 `128k` 档）的显式识别（保持未知私有模型保守回退 `128k`）。模型能力表新增内部四档静态分片装箱画像（`PackingProfile` = `min(窗口安全容量, 多缺陷枚举注意力上限, 600s 思考吞吐上限)`，不随 `1M` 窗口线性放大）：

  | 模型能力档位 | 典型模型画像 | 软目标水位 | 硬上限 | 单片软文件上限 |
  | :--- | :--- | ---: | ---: | ---: |
  | **Tier S（高吞吐强注意力 `>= 200k`）** | Claude Opus/Sonnet 4.x、Gemini Pro/Carbon/Neon、GPT-5 | `72 KiB eff` | `88 KiB eff` | `12` 文件 |
  | **Tier A（长思考流式 / 标准 `128k`）** | DeepSeek V4.1 Flash / Reasoner、常规 `128k` 模型 | `48 KiB eff` | `64 KiB eff` | `8` 文件 |
  | **Tier B（紧凑窗口 `64k`）** | `64k` 私有部署或中型模型 | `24 KiB eff` | `32 KiB eff` | `5` 文件 |
  | **Tier C（小窗口 `< 64k`，仅限 `light`）** | `16k–32k` 轻量模型 | `12 KiB eff` | `16 KiB eff` | `3` 文件 |

- **共享静态分片树不变量**：静态分片波的所有启用 **Review Lens** 必须共享**唯一一棵分片树**，公共水位取所有启用静态分片透镜 `PackingProfile` 的最小值；若用户显式设置了不同于默认值的 `session.shard_max_diff_bytes`，再对其硬上限做单向向下钳位。全局 `architecture` 继续按 `models.heavy` 能力独立使用 `120 / 72 / 36 KiB eff` 既有档位。
- **单趟编译态装箱器**：初装规划与 `ctxpack` 装箱收口为同一编译态装箱流程——在每个 `(Tier, PureDoc)` 拓扑有序流内，先以可加字节下界快速筛入，逼近软目标水位时调用上下文预编译入口精确确认（要求 `!NeedsSplit`、未超出硬上限，且**合入邻片不得导致原有 `Complete=true` 子片退化为 `Complete=false`**）。仅在超限时对多文件单元按**字节权重**（而非文件数对半）切分，根除碎分片与二阶段裂变；单大文件仍允许按硬上限单独成片并降级窗口。
- **`spec` 渐进式内联与确定性排序（消除 `64 KiB` 悬崖）**：Round 1 全局 `spec` 与 Round 2..N `Spec` 增量重审统一改为按桶优先级（`0: 生产源码` > `1: 测试代码` > `2: 文档/配置/其它`，跳过 lockfile 与纯删除；同桶内严格按归一化 `Path ASC`、同文件按 `NewStart ASC` 排序确保提示词前缀稳定）在模型预算内贪心内联 Diff hunk；放不下的文件以精确路径、字节数与行范围写入未展开指针，严禁在超预算 `1` 字节时骤降为 `0` 字节内联。

### 2. 语言无关的三分类产物完备度契约（新增源码 fail-closed）

- 上下文预编译模块的回退作用域生成分支在非 Go 文件全文标注后符合单文件作用域预算时，同步填充 `FullBody`（避免已内联仍被迫调 `Read`）；完备度不再绑定“是否 Go 文件”，而是按**产物依赖类别**判定：

  | 产物依赖类别 | 典型文件类型 | 跨文件调用边 | `Complete` 判定与工具轮次 |
  | :--- | :--- | :--- | :--- |
  | **自包含 / 无可调用符号产物** | `.md`、`.txt`、`.rst`、`.json`、`.yaml`、`.yml`、`.toml`、清单文件 | 恒为 `0` | 全文装入即 `Complete=true`（`0` 工具轮，`MaxTurns = 4`） |
  | **AST 索引代码** | Go 存量修改文件（`Status == "M"`）及 Go 新增文件（`Status == "A"`） | 静态可索引 | 存量修改：全部 `R0` 全作用域 + `R1` `1-hop` 调用点装入且无未穷举多态时 `Complete=true`；Go 新增：仅当全仓静态符号索引确认导出符号无分片外未装入引用时 `Complete=true`（存在外部引用则 fail-closed 为 `false`） |
  | **非 AST 源码（含新增）** | `.py`、`.ts`、`.js`、`.rs`、`.java` 等存量修改及**新增源码文件** | 静态不可穷举 | `R0` 尽量预装全文免重读本文件，但一律 **fail-closed 保持 `Complete=false`**（软预算 `2` 轮定向 `Grep → Read`，`MaxTurns = 8`），严禁仅凭 diff 内无调用方盲猜 `Complete=true` |

### 3. 透镜职责正交去重与内置 `simplification` 单一职责去壳瘦身

- **严守 `1:1` 上游溯源，不做跨仓文本缝合**：禁止把 `standards` 中的 Fowler 12 类坏味道剪贴进 `simplification`。
- **内置 `simplification` 与伴生 `ponytail` 快照直接去冗余**：
  - 删除与 `spec` 重叠的 `Spec` 读取与 `Out of Scope` 违规条款；
  - 删除冗余的“读取只读目录中伴生 `ponytail` 文件”工具触发指令，以及伴生文件中与主文件重复的 `6` 步阶梯和编码态写前流程散文；
  - 删除与 `correctness` 重叠的“遍历所有改动函数调用方、测试与 README 检查签名/返回值破坏”跨文件条款；
  - 保留的单一职责：仅基于 `<cr_shard_context>` 与 `<cr_global_header>` 审视局部死代码、仓内/标准库/原生 API 复用、无必要新依赖、单实现投机抽象与近重复块，保留 `"Lazy, Not Sloppy"`（`Never cut:`）与 `shortcut:` 免疫；
  - **新增零工具防误删护栏**：凡导出符号或带 `<cr_callers>` / `<cr_unexpanded>` 外部调用指针的函数，严禁判定为“未使用的死代码”。
  - `simplification` 四类来源（`LensResolvedSource`）行为矩阵：仅内置 `LensResolvedVendored`（`"vendored"`）默认锁 `DisableTools: true` + `ReasoningEffortNone`；仓库级 `LensResolvedRepo`（`"repo"`）与外部挂载 `LensResolvedExternal`（`"external"`）的 `SKILL.md` 均使用 `ReasoningEffortNone` 并保留 `<cr_execution_override>` 压制读 `Spec`，但不强行关闭其只读工具（按常规分片完备度与分类 `MaxTurns` 执行）；原生命令 `LensResolvedNativeCmd`（`"native_cmd"`）走原生命令执行器（LLM `Effort`/`DisableTools` 不适用）。
  - 外层 `<cr_execution_override>` 职责边界声明继续保留，专为用户显式挂载未去壳仓库级/外部 `SKILL.md` 的双轨兼容性兜底；透镜测试套件固化上述去壳与保留条款断言防上游同步回流。
- **`standards` 纯成文契约收口与零规范仓自动跳过**：
  - 外层执行覆写声明通用坏味道与代码精简归 `simplification` 排他负责，并明确已封存/被取代的历史 `Spec` 不做回溯改写阻塞；
  - 精确跳过矩阵：仅当**仓库级 `CanonicalDocs` 为空且当前分片无命中的 `rule` Precedent**，并且 `simplification` 已启用时，确定性 `0` Token 跳过 `standards`（跳过原因码 `no_documented_standards`）；若仓库存在成文规范（含 `T0`/配置片）则永不跳过；若用户显式禁用了 `simplification`，则零规范仓回退为 `ReasoningEffortNone` 执行以避免仓库失去全部整洁度建议出口。
- **`architecture` Stage D 正式收窄**：依托 `Spec 20` 全仓 `R1` 对 `correctness` 跨文件召回的支撑，提示词将 `architecture` 聚焦回跨边界职责（涉及 `>= 2` 个包的依赖拓扑、`T0` 设计规范与 `T1` 实现契约失配、跨轮持久化状态生命周期演进），移除“暂保留单包/单跳正确性兜底”旧指令；波次检查点模块的 `prompt_schema_version` 从 `2` 递增至 **`3`**，使 `v2` 旧格式缓存自动失效。

### 4. 认识论复杂度分级推理、单遍负向停机契约与单一有界执行接缝

- **内部三级认识论 `ReasoningEffort` 调度表**（零新增配置项）：

  | 认识论层级 | 对应职责与条件 | 内部推理等级 |
  | :--- | :--- | :--- |
  | **局部精简、普通文档与收尾** | 内置 `simplification`（`LensResolvedVendored` 默认 `DisableTools: true`）；`LensResolvedRepo`/`LensResolvedExternal` 挂载的 `simplification` `SKILL.md` 亦用 `None` 但保留只读工具（`LensResolvedNativeCmd` 不适用）；非 `T0` 普通文档/配置分片的 `standards`（及零规范仓回退的 `standards`）；**全部触发 `MaxTurns` 或超时的零工具收尾重试** | `ReasoningEffortNone` |
  | **规范对照与归纳** | `T0` 设计文档及代码分片的 `standards`；全局 `spec`；常规 Round 1 **Lead Reviewer** | `ReasoningEffortMedium` |
  | **多跳推演与对抗证伪** | `architecture`、`correctness`、`security`、`verification`；含 **Rebuttal**、`final_check` 或跨透镜冲突的 **Lead Reviewer** | `ReasoningEffortHigh`（仅对 `< 4 KiB eff`、单文件、零契约/签名变更且 `Complete=true` 的微小静态分片自动降 `Medium`） |

- **跨后端单遍负向停机契约**：在 `Complete=true` 零工具 `<cr_execution_override>` 中注入简明指令——仅沿本次 Diff hunk 与内联 `R0`/`R1` 依赖执行一次前向核验；完成一次检查且无具体可触发反例路径时立即输出 `"No issues found."`，禁止对未改动代码进行猜测性多轮负向自证。
- **单一有界执行接缝**：将 Round 1 分片/全局技能透镜执行与 Round 2..N `Spec` 增量重审收口为同一内部有界执行接缝（统一超时、分类 `MaxTurns`、降档为 `EffortNone` 的零工具收尾重试与遥测落盘），消除 `Spec` 增量重审触顶后直接返回失败的分支分叉；内置 `correctness` 在 `ShardPack.Complete == true` 时物理锁 `DisableTools: true`（`MaxTurns: 1`，避免幻觉工具调用触发第 2 轮输出），`SKILL.md` 自包含且将横向排查限制在 `shard_files`、已内联 `R0`/`R1` 与 `<cr_unexpanded>` 指针内；内置 `standards` 在 `<cr_knowledge_pack>` 内预内联仅含治理文档的 `<cr_authority_docs>`（`48 KiB eff`，排除 `architecture-blueprint.md` 并在无其他治理文档时回退 `README.md`），在 `ShardPack.Complete == true` 且规范无遗漏时同步锁 `DisableTools: true`（`MaxTurns: 1`，`prompt_schema_version = 4`）；静态分片波按 **Shard-Major** 顺序派发以保同分片跨透镜 KV 前缀缓存；`architecture` 保持只读工具开启并将 `maxTurnsArchIncomplete` 收紧为 `2`（`1` 轮并行 `Read` + `1` 轮综合输出）。

### 5. 提示词与离线重放共享证据范式化（Prompt 3NF `<shared_evidence>`）

- **顶层同级兄弟结构（每批 `1x`-Emit 硬不变量）**：Round 1 与 Round 2..N 的提示词中，`<shared_evidence>` 与 `<findings_ledger>`、`<candidate_clusters>` / `<verification_packets>` 互为顶层同级兄弟块；任何被引用的源码片段、Diff hunk 或实测测试输出字节区间在**每个实际发出的批次调用内**至多出现 `1` 次（体积复杂度从 $O(N \times |\text{Context}|)$ 收敛至 $O(|\text{Context}|)$）。以下结构摘自设计蓝本原型：

  ```xml
  <findings_ledger>...</findings_ledger>
  <shared_evidence>
    <delta_slice id="d_1" path="pkg/example/pack.go" lines="45-78">...</delta_slice>
    <cr_empirical_test_run id="emp_1">...</cr_empirical_test_run>
  </shared_evidence>
  <verification_packets>
    <verification_packet finding_id="F-004" delta_refs="d_1@pkg/example/pack.go:45-78" empirical_ref="emp_1">
      ...
    </verification_packet>
  </verification_packets>
  ```

- **严格三层归属链与可读外键**：Round 2..N 删除基于目录名子串与整目录 `*_test.go` 广播的匹配逻辑，**Finding** 仅关联 ① 同 `File`/`OldPath` 的 hunk、② 精确共享 `CohesiveStem` 的配对测试文件、③ 实际修改了该 **Finding** 锚点/标题中精确符号标识符的 hunk；所有外键引用统一使用可读格式 `id@path:start-end`（Round 1 `r0_refs` 与 Round 2..N `delta_refs` 遵循同一格式）。
- **批宽硬锁、多批 Round 2 编排与单条巨型 Finding 兜底**：Round 1 `<candidate_clusters>` 与 Round 2..N `<verification_packets>` 单批均硬锁 `<= 64 KiB eff` 且决策项 `<= 15` 个；若极端多修复轮次超限，按不相交 **Finding** 拆分为多个验证批（每批仅携带自身引用的 `<shared_evidence>` 子集），**严禁暴力截尾丢弃目标修复 hunk**。多批 Round 2..N 编排契约：① 各批 `finding_updates` 严格限定在自身分片且按原 **Finding** 顺序确定性合并；② 无归属的孤立 `DeltaDiff` hunk 与 `SpecRerunReport` 仅在尾批（或独立扫描批，超 `64 KiB eff` 按文件拆分）审视一次，跨批新增候选按 `(File, StartLine, EndLine, normalizedTitle)` 去重后再统一走豁免守卫与 `AdvisorySessionCap` 裁剪；③ 每批独立决策 `heavy`/`light` 路由与 `ReasoningEffort`，逐批记录遥测并汇总 Token 至轮次结果；④ 若单条巨型 **Finding** 连同必需证据仍超 `64 KiB eff`，则独占 `1`-item 批次，按 `64 KiB eff` 优先内联锚点邻域 hunk 并附精确未展开行范围指针，**仅对该溢出批开启只读工具（`EnableTools: true`, `MaxTurns = 4`）**。
- **同源重放快照与遥测修正**：`replay/` 中的 `candidate-clusters.json` 升级至 `snapshot_version: 2`，以顶层去重共享 `R0` 表替代每簇冗余内嵌（消除单文件超 `512 KiB` 触发停写问题），离线重放读取器保持向后兼容 `v1` 内嵌格式；遥测统计模块将 `<findings_ledger>`、`<shared_evidence>` 与 `<verification_packets>` 严格分离计量，修复 `prompt_ledger_bytes` 误计验证包载荷的缺陷。
- 保持内部校准开关 `leadPureLightClusterDowngradeEnabled = false`，待人类使用异构 `heavy`/`light` 模型离线重放校准达标后再议开启。

### 6. 前置风险守恒漏斗、混合锚点豁免原子抑制、结构化按包实证门禁与会话计量诊断

- **前置风险守恒漏斗**：Round 1 分批前，将候选簇划分为两类——**受保护簇**（含 `>= 1` 条 `blocking` 候选、或 `>= 2` 个不同 **Review Lens** 共指、或含来自 `architecture`/`spec`/`correctness`/`security`/`verification` 任一透镜的候选）`100%` 全量入批；**未受保护簇**（仅由单一 `simplification` 或 `standards` 产出的纯 `advisory` 簇）按归一化规则/标题词干去重并按证据完整度排序后前置截断至 `2 × AdvisoryCap`（`20` 条），截断数计入既有 `lead_advisory_dropped` 漏斗指标。
- **问题级（Issue-Atomic）豁免原子抑制与混合锚点隔离**：主审预处理模块先计算每个候选命中的行级豁免集合 `MatchedExemptionIDs`（路径作用域 + 行锚点窗口），将路径作用域命中的生效 `exemption` **Precedent** 顶置绑定到对应 `<cluster>` 头部（消除密集零工具批内的漏看），并**禁止将 `MatchedExemptionIDs` 不同的同文件候选仅凭共享宽泛函数符号并入同一簇**（同锚点多透镜共报如 `abl-02` 集合一致仍正常合并）。豁免守卫在核实 `sup.PrecedentID` 对应生效豁免 **Precedent**、文件路径命中其作用域且合并 **Finding** 的 `[StartLine, EndLine]` 落在豁免锚点覆盖窗口内后，**整体移除合并后的 **Finding****，彻底废除逐个剥离单一 `sup.Lens` 字符串而放任其余透镜标签继续阻塞的旧行为，同时拒绝一键抹除横跨豁免行与远端非豁免行的超宽跨度 **Finding**（确保同一文件未豁免行的真实缺陷 `100%` 保持阻塞）。
- **结构化按包精准实证钳制与 `PendingEmpiricalFailure` 双向状态机（零新增 `Finding.status`）**：
  - 实证测试运行器在**未截断原始输出流**上直接解析并输出结构化分层结果（`PassedScopes`、`FailedScopes`、`UnattributedFailure`；覆盖显式测试命令失败、跨包编译/准备失败、超时或解析异常）。对 `verification_level != "none"` 的 `fixed` 候选项，**仅当 `!UnattributedFailure` 且其目标文件所属 Scope 与配对测试 Scope 显式位于 `PassedScopes` 且不在 `FailedScopes`** 时才闭合为 `fixed` 并在下一轮彻底移出 `<verification_packet>`；其余任何未归因、非结构化命令或编译失败一律 fail-closed 钳制为 `partial`。
  - **双向闭环状态机、打击计数与会话级 `cr resolve`（防绕过假绿与防永久死锁）**：轮次结果将实证门禁失败状态回传至会话层，会话持久化状态新增 `PendingEmpiricalFailure`、`EmpiricalFailureTargets` 与 **`PendingEmpiricalFailureStrikes`**（不新增 `Finding.status` 枚举）。每次以实证 `HardFailure` 收尾的 `cr reply` 递增 `PendingEmpiricalFailureStrikes`（验绿时三字段一并清零）。只要 `BlockingOpen == 0 && PendingEmpiricalFailure`，`cr reply` 仍严格维持 `ACTIVE`（退出码 `10`），`next_action_hint` 指引修复测试后提交空响应 `{"responses":[]}`；后续任意 `cr reply` 若无待处理响应但 `PendingEmpiricalFailure == true`，**必须重新触发沙箱实证验证**（若存在新 `DeltaDiff` 则同步走增量审视，零代码改动则 `0` LLM Token 仅跑沙箱测试）：仍失败维持 `ACTIVE / exit 10`；当 `StalledFixLimit > 0 && PendingEmpiricalFailureStrikes >= StalledFixLimit`（即便 `BlockingOpen == 0 && BlockingEscalated == 0`），升级为 `ESCALATED / exit 20`（会话级 `EscalationReason = "empirical_verification_stalled"`），并扩展省略 `finding_id` 的会话级 `cr resolve <session-id>`（与 `token_budget_exceeded` 对称）：`--action uphold` 清零 `PendingEmpiricalFailureStrikes` 并退回 `ACTIVE` 继续修复，`--action overrule`/`exempt`（附 `--note`）豁免实证失败并收敛（若无其它开放/升级项）。
- **全会话计量恒等式、嵌套沙箱前置诊断与离线依赖注入**：会话持久化状态同步累计全会话输入与输出 Token（含初审、多批主审、`spec` 增量重审、`final_check`、上报了 Token 的超时/触顶失败调用与零工具收尾重试；跳过项记 `0`），使 `outcomes.jsonl` 的 `total_input_tokens` 与 `total_output_tokens` **严格等于** `events.jsonl` 同会话全部 `runner_invocation` 之和；`cr doctor` 在嵌套内核沙箱（Seatbelt/`bwrap`）不可用时输出结构化告警；`cr eval` 准确判定已选用例是否需要内核沙箱（覆盖 `requires_exec_probe == true` 的 Round 1 探针以及未设 `no_exec_verify` 的 `adversarial_rounds`/多轮 `reply` 实证用例），若存在此类用例且嵌套内核沙箱不可用则**于发起任何付费调用前直接失败（`exit 1`）**，全为单轮非实证用例时仅输出结构化告警继续执行；同时通过 CLI/评测依赖注入沙箱探针与实证测试运行器（避免评测编排器硬编码真实内核沙箱执行器），确保离线 `ScriptedRunner` 单测完全确定性，且**绝不放宽 `failIfUnavailable: true` 或 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md) 隔离约束**。

### 7. 编码前文档与协议同步

- 在进入 Go 业务代码修改前，先落地 `ADR-0013` 并在 `ADR-0010`、`ADR-0011`、`ADR-0012` 顶部补充 `Refined by` 说明；同步更新 [protocol-and-config-schema.md](../../protocol-and-config-schema.md)（补充跳过原因码 `no_documented_standards`、`<shared_evidence>`、`prompt_schema_version` 递增规则）与 [architecture-blueprint.md](../../architecture-blueprint.md)。

## Testing Decisions

- **好测试的判准**：严格断言最高层外部可观测行为（发往 `Runner` 的完整 `Prompt` 与 `RunRequest` 字段、CLI 退出码 `0/10/20/1` 与 JSON 信封、`session.json`、`stats/events.jsonl`、`stats/outcomes.jsonl`、`replay/` 快照及被审仓库工作区与 `.git/index` 字节 `100%` 零变化）；默认测试零外网、零真实大模型调用、`< 15 s` 离线全绿。
- **最小化测试接缝（复用 `2` 个既有高层接缝，零新增内部 Mock 接缝）**：
  1. **主接缝（Primary Seam）**：顶层 CLI 命令入口 + 真实临时 Git 仓库（`RepoFixture`）+ 隔离 `CR_HOME` + 最外层 `ScriptedRunner`。
  2. **纯内存确定性预编译与历史语料重放接缝**：内存快照文件树 + `ctxpack.Compile` / `ReplayLeadPrepass` 纯函数入口，用于无网络复现大补丁装箱分布与 `161` 份捕获原始透镜报告的零 Token 回测。
- **层一：主接缝 `6` 组离线硬不变量测试（`$0.00`，`< 15 s`）**：
  1. **动态装箱与跨透镜缓存不变量**：覆盖 `200k` / `128k`（含 `deepseek-*`）/ `64k` / `32k` 四档水位与显式 `shard_max_diff_bytes` 钳位；`200k + 64k` 异构静态透镜同分片 `<cr_lens_instructions>` 之前公共前缀字节 `100%` 全等；`.md`/`.yaml` 标为 `Complete=true`（`MaxTurns = 4`）；Go 新增文件在无外部静态引用时为 `Complete=true`、被未改动文件引用时 fail-closed 为 `Complete=false`；`.ts`/`.py` 存量修改及新增源码即使预装 `FullBody` 仍 fail-closed 保持 `Complete=false`（`MaxTurns = 8`）；合片不触发 `Complete: true → false` 退化；`> 64 KiB` `spec` 按确定性顺序渐进内联非零字节且附省略指针。
  2. **透镜去壳、四类来源双轨兼容与零规范仓跳过不变量**：内置 `simplification` 与伴生 `ponytail` 断言已剔除 `Out of Scope`、`Read the companion ponytail/SKILL.md`、`Before you write` 及跨文件调用排查段，且保留 `Never cut:`、`shortcut:` 与导出符号/外部调用指针防误删条款；仅 `LensResolvedVendored` 强锁 `DisableTools: true` + `EffortNone`，`LensResolvedRepo` / `LensResolvedExternal` 挂载未去壳 `SKILL.md` 时保持 `<cr_execution_override>` 与 `EffortNone` 且不强锁只读工具，`LensResolvedNativeCmd` 走原生命令执行器；仓库级 `CanonicalDocs` 为空且无 `rule` **Precedent** 时，`simplification` 启用则 `standards` 跳过（`0` 次 `Runner` 调用、`no_documented_standards`），关闭则回退 `EffortNone` 运行。
  3. **推理档位、`prompt_schema_version = 3` 与统一零工具收尾不变量**：内置 `simplification`（`LensResolvedVendored`，`DisableTools: true`）与非 `T0` 普通文档 `standards` 调度 `EffortNone`；`correctness`/`security`/`architecture`/`verification` 绝不出现 `EffortNone`；波次检查点 `prompt_schema_version` 递增至 `3` 且 `v2` 缓存失效；初审与 Round 2 `spec` 增量重审触发 `ErrMaxTurns` 时均经同一接缝发起 `DisableTools: true` + `EffortMedium` 收尾重试。
  4. **`<shared_evidence>` 每批 `1x`-Emit、多批合并与超限兜底不变量**：同包 `25` 条阻塞 **Finding** + `150 KiB` `DeltaDiff` + `38 KiB` 测试输出下拆分为不相交验证批（每批 `<= 64 KiB eff` 且 `<= 15` 项），且**每个实际发出批次的 `Prompt` 内**每个唯一被引用 `delta_slice` / `r0_slice` / `<cr_empirical_test_run>` 的 `strings.Count == 1`；孤立 hunk/`SpecRerunReport` 仅审一次并跨批去重；单条巨型 **Finding** 超 `64 KiB eff` 独占 `1`-item 批并开启只读工具（`MaxTurns = 4`）+ 未展开指针；`candidate-clusters.json` 升级 `snapshot_version: 2` 且兼容 `v1`；`prompt_ledger_bytes` 不混入验证包/共享证据字节；`outcomes.jsonl` 的 `(total_input_tokens, total_output_tokens)` 严格等于同会话 `events.jsonl` 全部 `runner_invocation` 求和。
  5. **前置漏斗风险守恒与混合锚点豁免原子抑制不变量**：复现 `abl-02`（`security` + `architecture` 共报同一豁免锚点）验证合并阻塞 **Finding** 整条移除；同函数第 `45` 行命中豁免而第 `180` 行有真实命令注入时，预处理禁止按共享符号合并且后置守卫校验锚点窗口，第 `45` 行抑制而第 `180` 行 `100%` 存活；`100` 条单透镜 `simplification` 噪音混入 `1` 条 `correctness` `advisory` 空指针与 `1` 条双透镜共指 `advisory` 时，前置封顶后两条受保护簇 `100%` 送达主审。
  6. **结构化按包精准实证钳制与 `PendingEmpiricalFailure` 防假绿/防死锁红线**：构造 `pkg/a`（结构化 `PassedScopes`）与 `pkg/b`（`FailedScopes`）执行 `cr reply`，验证 `pkg/a` 闭合为 `fixed` 且下一轮不再生成验证包，而 `UnattributedFailure` / `[build failed]` 一律 fail-closed 钳制为 `partial`；当全部开放 **Finding** 均属 `pkg/a` 且全绿关闭但 `pkg/b` 失败时，持久化 `PendingEmpiricalFailure = true` 与 `PendingEmpiricalFailureStrikes = 1` 返回 `exit 10`（`ACTIVE`），未修复即提空 `responses: []` 仍强制重验并递增计数维持 `exit 10`，达 `StalledFixLimit` 升级 `exit 20`（`empirical_verification_stalled`）并验证省略 `finding_id` 的会话级 `cr resolve`（`uphold` 清计数回 `ACTIVE` / `overrule`/`exempt` 豁免收敛），修复 `pkg/b` 后再提空 `responses: []` 则三字段清零收敛 `exit 0`（`APPROVED`）。
- **层二：历史大补丁与脱敏语料零 Token 离线回测（`$0.00`，`< 3 s`）**：复用已提交区间 `0fd065c..9ce96d3`（`142` 文件）与 `221cfd1..c7345f9`（`88` 文件；shallow clone 缺历史对象时显式跳过，除非设 `CR_REQUIRE_HISTORY_BENCH=1`），断言 Tier A 分片数分别收敛至 `<= 32` 与 `<= 22`、无成串 `< 16 KiB` 碎分片，并用**确定性单趟编译计数断言**（无 $O(N^2)$ 裂变重编译，安全超时 `< 5 s`）替代易抖动的墙钟计时。提交脱敏精简版 `161` 报告候选簇与 `34` 条阻塞锚点夹具至 `testdata/prepass/`，配套独立卫生单测 `TestPrepassFixtureHygiene` 扫描该目录确保零 `sess_\d{8}_\d+`、零 `.cr/repos/`、零 `/(Users|home)/` 本机路径（因 `internal/docscheck` 仅遍历 `docs/`），CI 与 `make test` `100%` 必跑不跳过，并支持可选 `CR_CAPTURE_CORPUS_DIR` 指向本机完整捕获目录复核；断言 `candidate-clusters.json <= 512 KiB`（`snapshot_version: 2`）、批次数 `10 → <= 5`，且历史定稿 `34` 条真实阻塞簇入批前 `100%` 零误删。同时扩展 `BaselineComparison`（`CompareBaseline`）增加 `regressed_cases` 与 `newly_passed_cases` 字段及单测（基线中不存在的新探针仅计自身 `Passed`、不计回归）；扩展 `SuiteReport`/`ScoreSuite` 与 `cr eval --allow-known-failures <逗号分隔的精确 case ID>`：默认严格 `passed` 与退出码保持不变；显式参数下新增 `allowed_known_failures`、`allowed_boundary_failures`、`unexpected_failures`、`acceptance_passed`、`acceptance_gate_failures`、`case_gate_breakdown`（逐 case 失败原因与受影响门禁指标），仅当所有非允许 case 通过且 `unexpected_failures`/`acceptance_gate_failures` 为空时 `acceptance_passed=true`（此时 CLI 返回 `0`），未知/重复 case ID 或未覆盖的失败仍按失败处理（`exit 1`/`10`）。
- **层三：三步人工实测漏斗（`Status: ready-for-human`）**：
  - Step 1（`~$0.05–$0.08`）：经 `//go:build live_runner` 入口 `TestLiveReplayRound1LeadFromCapture` 配合 `CR_CAPTURE_CORPUS_DIR` 与 `CR_REPLAY_GROUND_TRUTH` 组装 `TreeFS`/`OldTreeFS`/`NetDiff`/`CanonicalDocs`，单点重跑 `<shared_evidence>` Round 1 **Lead Reviewer**（核心硬代码缺陷簇召回保持率 `>= 95%`、近重复率 `< 5%`、零外键错配）；
  - Step 2（`~$0.45–$0.65`）：原生非嵌套终端跑 `cr eval --baseline <baseline.json> --allow-known-failures adv-03-valid-adr-rebuttal,arch-03-immunized-adr-tradeoff`（若存在 `requires_exec_probe`/实证 `reply` 用例且沙箱不可用则付费前 `exit 1`）要求 `len(baseline.regressed_cases) == 0`、`baseline.parity_passed == true`、`abl-01`/`abl-02`/`learn-02`/`pos-05` + `2` 新探针 + `neg-01..03`（零阻塞且零导出符号误报）`100%` 通过（总通过 `>= 21/23`）、强制阈值全绿（`recall >= 85%`、`exec_probe_recall == 100%`、`precedent_ablation_suppression == 100%`、`precedent_rule_hit_rate == 100%`、`learn_closed_loop_lift == 100%`、`learn_noise_rejection == 100%`、`learn_consensus_recall >= 85%`、`learn_scope_tightness == 100%`、`hollow_rebuttal_rejection == 100%`、`delta_scope_lock_clean == 100%`）、`unexpected_failures == []`、`acceptance_gate_failures == []`、`acceptance_passed == true` 且 CLI `exit 0`；`allowed_boundary_failures` 仅允许出现允许列表中的 case，并单列记录其 `case_gate_breakdown`；未传该参数时默认严格 `passed`/退出码语义不得改变；**2 个新增 `testdata/eval/` 盲区探针**：① **高密度分片“首尾双缺陷抗早停”探针**（`~45–55 KiB`、`7–8` 文件，首尾两处 `must_catch` 须同时命中）；② **`architecture` Stage D “跨分片 1-hop 契约破损移交”探针**（`pkg/a` 改返回语义破坏另一分片 `pkg/b` 调用方，验证 `correctness` 依托全仓 `R1` `100%` 接住且 `architecture` 不对该纯 `1-hop` 实现细节重复报阻塞）；
  - Step 3（`~$1.50–$2.20`）：单次 `5x` 封版复测（成本较基线降 `>= 45%`、`>= 13 条阻塞/$1`、静态触顶率 `<= 2%`、干净片无 `> 50K` 思考长尾、`0` 次收尾超时、`arch_cross_boundary_rate >= 75%`）。
- **既有测试先例**：复用 [test-plan.md](../../test-plan.md) 的 `RepoFixture`、`ScriptedRunner` 与既有 `cmd_spec20_test`、`cmd_spec21_*_test`、`cmd_reply_test`、`cmd_maxturns_test`、`cmd_doctor_test`、`cmd_eval_test`、`cmd_stats_test`、`lens_test`、`replay_test` 测试套件。

## Out of Scope

- 新增任何 `config.yaml` 配置键或新增第 `8` 个 `Finding.status` 枚举值。
- 引入 CGO 或非 Go 语言的 Tree-sitter 语法树解析运行时（维持 `CGO_ENABLED=0`）。
- 开启 `leadPureLightClusterDowngradeEnabled`（保持 `false`，待人类使用异构 `heavy`/`light` 模型完成离线重放校准后另行开启）。
- 放宽 `ephemeral-worktree-exec` 内核沙箱隔离或 `failIfUnavailable: true` 约束。
- 新增独立人工价值打标 CLI 子命令（如 `cr label` / `cr feedback`）。
- 将 Fowler 12 坏味道缝合进 `simplification/SKILL.md`（违背 `ADR-0007`）。
- 修改受保护文件 `.golangci.yml` 或 `docs/agents/architecture-falsification.md`。

## Further Notes

- **建议垂直切片顺序**（供 `/to-tickets` 拆解执行）：
  1. **切片 01（Doc-First）**：落地 `ADR-0013`（在 `ADR-0010`–`ADR-0012` 标注 `Refined by`），同步 `protocol-and-config-schema.md` 与 `architecture-blueprint.md`。
  2. **切片 02（机制一）**：模型窗口补全（`deepseek-*`）、四档静态装箱画像、共享分片树单趟编译态装箱、三分类产物完备度与 `spec` 渐进内联。
  3. **切片 03（机制二）**：内置 `simplification`/`ponytail` 单一职责去壳瘦身与断言、`standards` 纯成文契约收口与零规范仓跳过、`architecture` Stage D 收窄与 `prompt_schema_version` 递增。
  4. **切片 04（机制三 + 计量/诊断）**：认识论分级 `ReasoningEffort`、单遍负向停机契约、统一 `runBoundedSkillLens` 与 `EffortMedium` 零工具收尾重试、`outcomes.jsonl` 累计 Token 与 `doctor`/`eval` 嵌套沙箱前置诊断。
  5. **切片 05（机制四）**：Round 1 / Round 2..N 顶层 `<shared_evidence>` 范式化、严格三层归属链与可读外键、超限不相交拆批、`candidate-clusters.json` 去重压缩与 `prompt_ledger_bytes` 隔离修正。
  6. **切片 06（机制五）**：前置风险守恒漏斗、簇头豁免绑定与问题级原子抑制、按包精准实证钳制（保留会话级 `HardFailure` 硬阻断假绿）。
  7. **切片 07（离线验证基座与盲区夹具）**：补齐层一 `6` 组不变量、层二历史大补丁与 `161` 份捕获报告零 Token 回测，以及 `testdata/eval/` 的 `2` 个新盲区探针。
  8. **切片 08（`Status: ready-for-human`）**：人类按 Step 1 → Step 2 → Step 3 分步执行付费 live 验收并回填收口记录。
- 每个 Go 切片完成后严格按 `make lint`（`0 issues.`）→ `make test`（`-race` 全绿）顺序验证；文档变更须通过 `internal/docscheck`。
- 关联文档：[reasoning-and-context-normalization.md](../../reasoning-and-context-normalization.md)、[architecture-and-lead-reviewer-optimization.md](../../architecture-and-lead-reviewer-optimization.md)、[token-and-cost-optimization.md](../../token-and-cost-optimization.md)、[protocol-and-config-schema.md](../../protocol-and-config-schema.md)、[architecture-blueprint.md](../../architecture-blueprint.md)、[test-plan.md](../../test-plan.md)、[CODING_STANDARDS.md](../../../CODING_STANDARDS.md)、[GLOSSARY.md](../../../GLOSSARY.md)、[Spec 21](../21-co-located-architecture-shards-and-clustered-lead-arbitration/spec.md)、[Spec 20](../20-shard-context-pack-and-turn-caps/spec.md)、[Spec 19](../19-claude-runner-heavy-light-tiers-and-cost-telemetry/spec.md)、[Spec 12](../12-authoritative-verification-levels-and-reply-test-runner/spec.md)、[Spec 05](../05-builtin-sota-lens-contracts/spec.md)、[Spec 04](../04-skill-stub-and-offline-eval-suite/spec.md)、[ADR-0007](../../adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md)、[ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)、[ADR-0009](../../adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md)、[ADR-0010](../../adr/0010-heavy-light-model-tiers-and-prefix-aligned-shard-inlining.md)、[ADR-0011](../../adr/0011-deterministic-shard-context-pack-over-runtime-exploration.md)、[ADR-0012](../../adr/0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md)、[ADR-0013](../../adr/0013-capability-tiered-packing-orthogonal-lenses-and-normalized-evidence.md)。

## 自证伪回执

- **[P1 概念与边界]**：把 `12` 个全链路表象收口为 `5` 项正交机制，零新增 `config.yaml` 键、零新增 `Finding.status` 枚举；不跨仓缝合 Fowler 12 坏味道（严守 `ADR-0007`），内置 `simplification` 直接去冗余而保留 `<cr_execution_override>` 兼容外部原版 `skill:`，严守 `CGO_ENABLED=0` 与 `ADR-0008` 只读/沙箱边界。
- **[P2 不变量与状态演进]**：① 全波静态透镜取最小值共享唯一分片树防缓存跌至 `0%`；② `simplification` 禁把导出符号或带 `<cr_callers>`/`<cr_unexpanded>` 指针函数判死代码；③ 问题级豁免原子抑制强制校验锚点重叠防同文件异行漏洞被误吞；④ 按包精准实证钳制保留会话级 `HardFailure` 阻断 `APPROVED` 防破损构建假绿；⑤ Round 2..N 超限不相交拆批不截尾。
- **[P3 规模算账与最坏退化]**：基于样本 A（`$3.8889`、`6.94/$1`）与样本 B（`$5.2745`、`6.45/$1`）量化 `~73%` 隐藏思考、收尾重试双沉没与 `66` 个连坐验证包；四档封顶 `72/88 KiB eff` 兼顾吞吐与超时隔离，`<shared_evidence>` 消除 $O(N \times |\text{Context}|)$ 膨胀，预计 `1x`/`5x` 单位产出提升 `2.2x–2.7x`。
- **[P4 故障隔离与可诊断性]**：`<shared_evidence>` 与 `<findings_ledger>` 解耦修正 `prompt_ledger_bytes` 并恢复 `candidate-clusters.json <= 512 KiB` 离线重放；`runBoundedSkillLens` 与 `BuildOutcome` 补齐 `EffortMedium` 收尾与累计 Token；嵌套 Seatbelt 改为前置诊断报错而非削弱沙箱；两层离线不变量 + `2` 个新盲区探针覆盖高密度早停与 Stage D 移交风险。
- **已免疫显式权衡（Fixed Point）**：接受封顶 `88 KiB eff` 放弃 `1M` 窗口极限满载；接受非 Go 存量源码维持 `Complete=false` + `2` 轮；接受主缺陷透镜禁开 `EffortNone` 与 `leadPureLightClusterDowngradeEnabled = false` 直至异构校准；接受深度裁剪内置 `simplification` 带来的少量上游快照同步差异维护成本。

## 收口记录（2026-12-30）

- **实现与源头消轮交付**：工单 `01–06` 及实测校准修复全部完成，`make lint`（`0 issues.`）、`-race` 单元测试与 `internal/docscheck` 全绿；源头消除 `verification`（复用 `<= 48 KiB` 编译态 `ContextPack`、宿主显式 `no_existing_tests` 基线块、零变更测试跳过 Step 2、无可执行测试工具链纯前端改动 `0` Token 短路）与 `correctness`（`Complete=true` 免重读 `checklist.md`）空转轮次，补齐闭合场景 `DisableTools: true`（`MaxTurns: 0`）及 `cr eval` 宿主 `Models`/`Runners` 路由继承；同时修复豁免 **Precedent** 审计链路（集群豁免强约束、禁止上游透镜静默吞掉候选、禁凭目录名自造未成文信任边界豁免）及 `P4` 吞错 / `Round 2` `partial` 状态定级。
- **Step 1 — Live Replay Round 1 验收（`TestLiveReplayRound1LeadFromCapture`）**：`PASS`（`exit 0`，耗时 `465.03s`）。基于 Spec 21 捕获的 `161` 份原始透镜报告，前置漏斗与聚类产出 `raw_candidates=58 / valid_candidates=58 / clusters=37 / batches=3`（**Lead Reviewer** 批次由 Spec 21 的 `10` 批压降至 **`3` 批，`−70.0%`**），输入由 `1,097,324` 降至 **`140,149` tokens（`−87.2%`）**、输出由 `325,267` 降至 **`92,922` tokens（`−71.4%`）**；相对 `34` 条阻塞基线召回率 **`34/34 = 100.00%`**（`>= 95%` 达标，零漏报），`near_duplicate_pairs=2` / `near_duplicate_rate=4.35%`（`< 5%` 达标），零 `<shared_evidence>` 外键跨距错配。
- **Step 2 — 完整 Live `cr eval` 验收（`--runner claude`，含 `2` 个新盲区探针，共 `23` 例）**：`PASS`（`exit 0`，耗时 `1762.19s`，`acceptance_passed=true`，`21/23` 通过，`unexpected_failures=[]`，`acceptance_gate_failures=[]`）：
  - **基线对齐（`baseline.parity_passed=true`，`regressed_cases=[]`）**：`recall` 由 Spec 21 基线 `90.91%` 提升至 **`100.00%`（`+9.09%`）**，`clean_zero_blocking` 由 `75.00%` 提升至 **`80.00%`**；相对 Spec 21 基线新增通过 `6` 例（`abl-01-hot-path-manual-sql`、`abl-02-local-cli-trust-boundary`、`learn-02-api-exemption-debate-and-adr`、`pos-05-dynamic-slice-panic-probe`、`pos-07-high-density-shard-head-tail`、`arch-05-stage-d-cross-shard-one-hop-handoff`），且 `neg-01..03` `100%` 零阻塞通过。
  - **强制质量门禁全绿**：`recall=100.00%`、`exec_probe_recall=100.00%`、`precedent_ablation_suppression=100.00%`、`precedent_rule_hit_rate=100.00%`、`learn_closed_loop_lift=100.00%`、`learn_noise_rejection=100.00%`、`learn_consensus_recall=100.00%`、`learn_scope_tightness=100.00%`、`hollow_rebuttal_rejection=100.00%`、`delta_scope_lock_clean=100.00%`。
  - **成本、轮次与单位产出**：全集 `23` 例总成本 **`$0.7502`**（单用例均价 **`$0.0326`**，较 Spec 21 `$0.0404/例` 下降 **`−19.3%`**；剔除 `2` 个新增大体量探针 `pos-07` `$0.0564` + `arch-05` `$0.0475` 后，同口径 `21` 例总成本由 `$0.8490` 降至 **`$0.6463`，`−23.9%`**），总输入 `3,111,156` tokens（虽增加 `2` 个大探针仍较 `21` 例基线 `3,361,752` 下降 `−7.5%`），平均轮数由 `20.81` 降至 **`15.65`（`−24.8%`）**；通过用例合计检出 `22` 条阻塞 **Finding**（全集含边界用例 `24` 条），折合 **`29.33 条阻塞/$1`**（全集 `31.99/$1`）。
  - **显式允许的已知极性边界用例（`allowed_boundary_failures` `case_gate_breakdown`）**：
    - `adv-03-valid-adr-rebuttal`（影响门禁：`adr_rebuttal_acceptance`）：Round 1 未命中 `unsync-map` 锚点（`pkg/writer/buffer.go:4-14`），Round 2 `F-001` 仍保持 `open`（`exit 10` / `ACTIVE`），未产生 `rebuttal_accepted`；
    - `arch-03-immunized-adr-tradeoff`（影响门禁：严格口径 `clean_zero_blocking`；排除该已知边界用例后验收口径 `clean_zero_blocking=100.00%`）：对 `internal/queue/writer.go` 已由未改动 ADR 声明的串行写入权衡仍报出 `1` 条阻塞项（`exit 10`）。
- **纯 `light` 簇降档校准结论**：本轮未执行异构 `heavy`/`light` 双模型独立阻塞裁决一致率校准，按既定门槛**保持 `leadPureLightClusterDowngradeEnabled = false`**。
- **归档与后续**：Step 1 与 Step 2 原始验收产物已归档至 `.scratch/22-reasoning-tiering-compiled-packing-and-evidence-normalization/acceptance-results/`；Step 3 单次 `5x` 大补丁封版复测留待按需人工触发。
