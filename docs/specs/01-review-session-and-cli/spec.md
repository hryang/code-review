# 01: 多轮 Review Session 生命周期、无侵入工作区快照与 CLI 核心契约

**Status:** ready-for-agent

## Problem Statement

在本地 Pre-PR 编码闭环中，**Author Agent** 完成一段代码修改后，若仅依赖单轮静态代码评审，往往面临三类典型困境：
1. **无法渐进收敛大型改动**：一次较大变更可能产生 5～8 条阻塞问题，**Author Agent** 需要分多轮逐步修改、补跑测试并验证增量效果；若评审工具没有跨轮次状态记忆，或把总轮数死板卡在 2～3 轮，就会强行打断原本健康的 5+ 轮渐进修复流程。
2. **多轮拉锯极易退化失控**：缺乏硬性状态机护栏时，两个智能体自由对话要么陷入“无验证证据口头声称已修 / 花言巧语空头辩解即被放行”的顺从退化，要么陷入“评审方在第 4 轮突然对第 1 轮未改动旧代码追加新挑刺（移动球门）”或“同一问题原地反复震荡”的无限 Token 消耗。
3. **本地未提交工作区难以安全算增量**：本地迭代期间工作区往往同时混杂已提交分支改动、已暂存改动、未暂存改动与新增未追踪文件；若要求每轮复核前都执行 `git commit` 会制造大量临时噪音提交，而若直接操作用户 Git 索引又可能破坏开发者的暂存区状态。

## Solution

构建由交互式 **Author Agent** 通过有状态 CLI 主控的 **Review Session** 核心引擎与工作区无侵入快照机制：
- 提供 `cr start`、`cr reply`、`cr status` 与 `cr guide` 四个核心生命周期命令，配合结构化 JSON 输入/输出与确定性语义退出码（`0` 通过、`10` 需继续处理阻塞项、`20` 升级人类裁决、`1` 运行错误），让任何宿主环境中的 **Author Agent** 都能可靠驱动多轮闭环。
- 通过会话私有的临时 Git 索引为每一轮工作区（含未提交及未追踪新文件）生成零侵入快照，在不触碰开发者真实暂存区与提交历史的前提下，精确产出全量净变更（`Net Diff`）与相邻轮次增量变更（`Round Delta Diff`）。
- 在状态机层内置程序化硬护栏：仅 `Blocking` **Finding** 阻塞放行（`Advisory` 仅供参考永不阻塞），对行为修复强制校验验证证据，对 **Rebuttal** 强制校验客观依据，在第 2..N 轮实施增量复核锁定防止“挤牙膏”，在重度改写后自动补跑终审校验，并以“单条 **Finding** 抗辩死锁或修复停滞”替代低总轮数上限触发 **Escalation**。

## User Stories

1. 作为 **Author Agent**，我希望在首次触发评审技能时调用 `cr guide` 动态获取当前版本二进制的完整命令协议、JSON 载荷格式与退出码循环规范，以便无需依赖静态长篇文档即可准确驱动评审流程。
2. 作为 **Author Agent**，我希望在尚未提交代码的工作区直接运行 `cr start --json` 发起一场新的 **Review Session**，以便在本地编码闭环内立即获得针对所有已提交、已暂存、未暂存及未忽略新文件的首轮评审结果。
3. 作为人类开发者，我希望 `cr` 在多轮打快照与算 Diff 的全过程中绝不修改我真实的 Git 暂存区、`HEAD` 指针或任何工作区源码文件，以便我随时可以安全检查或手动介入代码库。
4. 作为人类开发者，我希望在特性分支开发时 `cr start` 默认自动以当前分支与主干的分叉点（`merge-base`）为评审基准，而在主干直接做未提交修改时自动回退以 `HEAD` 为基准，同时支持通过 `--base` 显式指定基准引用，以便不同分支工作流都能准确框定变更范围。
5. 作为 **Author Agent**，我希望当工作区相对于评审基准没有任何实质变更（空 Diff）时，`cr start` 能在拉起任何外部评审进程前立即快速返回提示，以便避免无意义的等待与模型调用开销。
6. 作为人类开发者，我希望当工作区中存在未追踪的大体积文件（超过阈值）或二进制文件时，快照机制自动跳过将其写入版本对象库并在会话元数据中记录跳过提示，以便防止意外大文件撑爆本地仓库存储。
7. 作为人类开发者，我希望 `cr` 首次在仓库运行时自动生成的本地运行时元数据与忽略规则文件绝不会混入待审 Diff 中，以便评审视野只聚焦真实的业务代码与配置变更。
8. 作为 **Author Agent**，我希望 `cr start --json` 返回的每条 **Finding** 都带有会话内稳定的唯一标识符、所属 **Review Lens** 来源标签、目标文件与行号区间、明确区分的 `blocking` 或 `advisory` 级别以及是否要求验证证据的标记，以便我逐条制定修复或抗辩动作。
9. 作为 **Author Agent**，我希望当首轮评审结果包含 0 条 `blocking` **Finding**（即便存在若干 `advisory` 建议）时，`cr start` 直接将 **Review Session** 置为通过状态并以退出码 `0` 返回，以便干净的代码变更一次放行、不被主观建议阻塞。
10. 作为 **Author Agent**，我希望在修改代码并运行测试后，通过 `cr reply <session-id> --input <payload> --json` 一次性提交针对当前所有未决 `blocking` **Finding** 的结构化响应，以便推进 **Review Session** 进入下一轮增量复核。
11. 作为 **Author Agent**，我希望只要每轮未解决的 `blocking` **Finding** 在实质减少或部分修复在持续推进，**Review Session** 就允许以退出码 `10` 顺畅持续运行 5 轮、8 轮乃至更多轮，以便复杂改动可以分批稳步改完而不被过早强行掐断。
12. 作为 **Lead Reviewer**，我希望在 `cr reply` 阶段同时获得全量 `Net Diff` 与本轮相对上一轮的 `Round Delta Diff`（精确到新增与修改行区间），以便无需强制 **Author Agent** 执行中间 `git commit` 也能核实本轮到底改了哪些代码。
13. 作为人类开发者，我希望当 **Author Agent** 对涉及逻辑或行为缺陷的 `blocking` **Finding** 提交 `fix` 动作却未附上验证命令与运行输出摘要（也未声明无法自动化验证的客观原因）时，引擎直接将其拦截维持在未验证的未完结状态，以便杜绝“只改代码不跑验证就宣称修复”。
14. 作为 **Author Agent**，我希望当某处代码设计确有本仓架构决策、成文规范或实测数据支撑时，能够针对该 `blocking` **Finding** 提交附带明确客观依据引用的 **Rebuttal**，以便在 **Lead Reviewer** 核实采纳后无需强行改坏合理的刻意设计即可关闭该问题。
15. 作为人类开发者，我希望当 **Author Agent** 提交不含任何客观依据引用的空头 **Rebuttal** 时，系统直接判定该次抗辩无效并累加驳回计数，以便防止 **Lead Reviewer** 被空洞的自然语言借口说服放行。
16. 作为 **Author Agent**，我希望在第 2..N 轮复核中，任何并非由本轮 `Round Delta Diff` 新引入或直接暴露的、指向首轮未触碰旧代码的全新 `blocking` 挑刺都会被增量复核锁自动拦截过滤，以便评审目标保持稳定、不会在多轮修复中途被不断“移动球门”。
17. 作为人类开发者，我希望当第 2..N 轮的新增修改本身引入了新的逻辑缺陷或回归问题时，该问题因落在 `Round Delta Diff` 影响范围内而能被合法立为新的 `blocking` **Finding**，以便修旧引新的缺陷不会漏网。
18. 作为人类开发者，我希望当 **Author Agent** 在多轮交互中累计增量改写幅度超过首轮净变更行数的显著比例（40%）时，系统在所有存量 `blocking` 项首次清零准备放行前自动触发一次针对最新 `Net Diff` 的轻量终审校验，以便兜底拦截大范围重写带入的潜在遗漏。
19. 作为 **Author Agent**，我希望当遇到超出代码层面、涉及未决产品或架构取舍的 `blocking` **Finding** 时，可以主动提交 `escalate` 动作将当前 **Review Session** 切换至 **Escalation** 状态（退出码 `20`），以便及时请人类开发者拍板。
20. 作为人类开发者，我希望当同一条 `blocking` **Finding** 连续 2 次提交 **Rebuttal** 被驳回，或连续 3 轮提交 `fix` 仍无实质进展（含“修 A 坏 B”反复震荡），或整场 **Review Session** 触及全局高水位轮数上限（默认 12 轮）时，引擎立即触发 **Escalation** 并以退出码 `20` 停止自动循环，以便阻止无效拉锯燃烧 Token。
21. 作为人类开发者或 **Author Agent**，我希望随时运行 `cr status [<session-id>]`（支持可读文本与 `--json`）查看当前活跃或指定 **Review Session** 的所处轮次、整体状态以及每条 **Finding** 的最新进展与停滞计数，以便在中断恢复或人工排查时快速掌握全局。
22. 作为人类开发者，我希望当同一工作区有两个进程意外并发执行会话写操作（如同时运行两次 `cr reply`）时，后进入的进程被互斥文件锁立即安全拒绝并返回退出码 `1`，以便保护会话状态不被并发写坏。
23. 作为人类开发者，我希望即使在某轮评审中途遭遇外部子进程超时、用户按下中断键或进程异常终止，已持久化的 **Review Session** 状态文件依然保持崩溃前最后一轮的完整原子状态，以便排障后可直接继续执行 `cr reply` 而无需推倒重来。
24. 作为人类开发者，我希望所有核心命令在未加 `--json` 时输出清晰紧凑的终端摘要（展示会话 ID、轮次、阻塞/建议计数、每条未决问题位置与下一步提示），而在加 `--json` 时向标准输出仅打印严格合法的单一 JSON 文档（诊断日志走标准错误流），以便同时兼顾人工直读与 **Author Agent** 程序解析。

## Implementation Decisions

- **命令面与输出流契约**：
  - 本规格交付四个子命令：`cr start`（参数支持可选 `--base`、`--spec`、`--no-exec-verify`、`--json`）、`cr reply <session-id>`（参数支持 `--input <file|->`、`--json`）、`cr status [<session-id>]`（参数支持 `--json`）以及 `cr guide`。
  - 当开启 `--json` 时，`stdout` 必须仅输出单一结构化 JSON 响应对象，所有进度提示或警告日志统一输出至 `stderr`。
  - 统一采用四档语义退出码：`0` 表示 `APPROVED`（或查询类命令成功执行）；`10` 表示 `CHANGES_REQUESTED`（**Review Session** 处于 `ACTIVE` 且仍有未闭环的 `blocking` **Finding**）；`20` 表示 `ESCALATED`（需要人类介入裁决，**Author Agent** 必须停止循环）；`1` 表示参数、环境、锁冲突或执行期错误。
- **无侵入工作区快照与双粒度 Diff 机制**：
  - 基准引用解析优先级：显式 `--base <ref>` → 当前特性分支与默认主干分支（探测远端默认主干、`main`、`master`）的 `merge-base` → 直接在主干或单提交初始仓库开发时回退取 `HEAD`。
  - 每轮快照通过会话私有目录内的临时 Git 索引文件驱动底层树写入命令生成 40 字符 Git Tree SHA：先以当前真实索引（或 `HEAD` 树）为基底，同步所有已追踪文件的修改、重命名与未 `git rm` 的工作区删除，再枚举未追踪且未被 `.gitignore` 忽略的新文件。
  - 未追踪文件过滤规则：显式排除工具自身在本地工作区懒初始化的运行时目录及忽略文件；跳过包含空字节的二进制文件或体积超过 `1 MiB`（可配置）的大文件，将其路径、字节大小与跳过原因记入轮次快照元数据。
  - 基于基准 Tree 与各轮次 Tree 计算两类结构化补丁：`Net Diff`（基准 → 当前轮）与 `Round Delta Diff`（上一轮 → 当前轮），并提取每个变更文件的新增/修改行号区间表供增量锁定判定使用。
- **`Review Session` 与 `Finding` 状态机契约**：
  - 会话级状态枚举：`ACTIVE`、`APPROVED`、`ESCALATED`、`ABORTED`。
  - 单条 **Finding** 状态枚举：`open`（未解决）、`partial`（已部分修复或缺少必需验证证据）、`fixed`（经核实已修复）、`rebuttal_accepted`（**Rebuttal** 获采纳关闭）、`escalated`（触发 **Escalation** 待人工拍板）。
  - 严重度分级门禁：每条 **Finding** 归属 `blocking` 或 `advisory`。状态机仅要求对未关闭的 `blocking` 项提交响应；当所有 `blocking` 项均处于 `fixed` 或 `rebuttal_accepted`（或后续人工裁决豁免）时，无论剩余多少 `advisory` 项，会话均立即进入 `APPROVED`。
- **程序化前置与后置护栏（不依赖大模型自觉的引擎硬校验）**：
  - **前置响应完整性校验**：`cr reply` 接收的输入必须覆盖当前会话中每一条处于 `open` 或 `partial` 状态的 `blocking` **Finding**，缺失或引用不存在编号时直接返回退出码 `1` 并指明缺失项，不消耗评审推理调用。
  - **前置验证证据门禁**：对带有 `requires_verification: true` 的 `blocking` 项，若响应动作为 `fix`，载荷必须提供非空的验证执行命令与结果摘要（或非空的无法自动化验证原因说明）；若缺失，引擎直接将该项维持在 `partial` 并附上“缺少验证证据”原因，该次提交亦计入该项连续无实质进展次数。
  - **前置抗辩依据门禁**：若响应动作为 `rebut`，载荷中的客观依据引用列表（`evidence_refs`）不得为空；若为空，引擎无需委托 **Lead Reviewer** 即可直接判定抗辩驳回并递增该项的 `rebuttal_reject_count`。
  - **后置增量复核锁定（Delta Scope Lock）**：在第 2..N 轮中，对评审角色返回的任何新增 **Finding**（含 `blocking` 与 `advisory`），状态机核对其目标文件路径与行号是否与本轮 `Round Delta Diff` 的变更行区间重叠（或显式标注为受本轮签名变更直接破坏的下游调用点 `is_downstream_breakage: true`）；凡指向首轮已存在且本轮未触碰区域的新增项一律由引擎自动拦截（记入 `delta_scope_lock_filtered`），不进入账本；而本轮改动行上新引入的真实回归与符合高价值标准的 `advisory` 建议（以及 `> 40%` 重度改写终审扫视全量 `Net Diff` 时的发现）均正常保留。
  - **后置重度改写终审门禁**：引擎累计第 2..N 轮各轮 `Round Delta Diff` 的增删总行数；当累计改写量超过第 1 轮 `Net Diff` 总行数的 `40%` 且尚未执行过终审补验时，在存量 `blocking` 项首次全部清零的当轮，自动以最新 `Net Diff` 请求一次终审复核，确认无新增硬违例后方转为 `APPROVED`。
  - **后置单点停滞熔断器（Per-Finding Stall Breaker）**：每轮复核后逐项检查未关闭的 `blocking` **Finding**：若任一项 `rebuttal_reject_count >= 2`、或连续提交 `fix` 但未取得状态推进（或从已解决倒退重开）累计 `stalled_fix_count >= 3`、或收到显式 `escalate` 动作、或当前总轮数达到 `max_rounds`（默认 `12`），会话立即转入 `ESCALATED`（退出码 `20`）。
- **与评审执行层的解耦接口边界**：
  - 会话状态机本身不直接拼接具体模型命令行，而是依赖抽象的首轮评审编排接口与增量复核接口（具体多透镜调度、仲裁提示词与外部进程 `Runner` 驱动由 Spec 02 定义）。
- **仓外会话持久化与并发安全（见 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)）**：
  - 会话数据统一存放在仓外 `~/.cr/repos/<repo-slug>-<hash8>/worktrees/<wt-hash8>/sessions/`（支持 `CR_HOME` 重定向，由 Go 1.27 `*os.Root` 硬锁保护），**不在被审仓库创建 `.review/` 或改动 `.gitignore`**。
  - 所有会话修改命令在进入临界区前获取 `worktrees/<wt-hash8>/workspace.lock` 排他文件锁（非阻塞获取失败立即报锁冲突退出），状态落盘统一采用同目录写入临时文件后原子重命名替换，并在 `defer` 中清理私有临时 Git 索引与锁文件。

## Testing Decisions

- **好测试的核心判准**：
  - 只测系统在最高层边界暴露的**外部可观测行为**（CLI 标准输出 JSON/文本结构、进程退出码 `0/10/20/1`、目标 Git 仓库零写入以及 `<CR_HOME>/repos/<key>/` 仓外持久化终态），绝不绑定内部结构体私有字段或为内部子模块编写脆弱的层间 Mock。
- **被测模块与测试接缝（Primary Seam）**：
  - 统一采用 **CLI 命令入口 + 抽象评审/Runner 注入边界**作为唯一主测试接缝，在每个测试用例各自独立的真实临时 Git 仓库上端到端驱动命令序列：
    1. **工作区快照零侵入与双粒度 Diff 测试**：在混合了已提交分支分叉、已暂存修改、未暂存修改、未 `git rm` 的直接文件删除、重命名、被 `.gitignore` 忽略文件与大于 `1 MiB` 未追踪二进制文件的真实临时 Git 仓库（搭配隔离临时 `CR_HOME`）上连续运行 6 轮会话，硬性断言被审仓库全目录树（含 `.git/index` 与 `HEAD`）字节哈希分毫不差且无 `.review/` 目录产生，`Round Delta Diff` 行区间精确无自污染。
    2. **5+ 轮渐进收敛与护栏状态机测试**：注入确定性多轮评审桩，完整覆盖 ① 6 轮分批修复（含中途 `partial` 半成品）顺利抵达 `APPROVED`（退出码 `10` → `0`）；② 第 3 轮评审桩试图对未动旧代码塞入新 `blocking` 项被增量锁自动拦截，而对 `Round Delta Diff` 新增行报出的回归缺陷正常立案；③ 缺少验证证据的行为类 `fix` 与无依据引用的空头 **Rebuttal** 被前置硬门禁准确拦截；④ 单条 **Finding** 连续 2 次抗辩被拒、连续 3 次修复原地打转、主动 `escalate` 及触及 12 轮上限准确返回退出码 `20`（`ESCALATED`）；⑤ 保留未改动的 `advisory` 项不影响 `blocking` 清零后以退出码 `0` 放行；⑥ 累计改写超 40% 时自动触发终审补验；⑦ 并发文件锁互斥拦截与中断后会话状态无损恢复。
- **既有测试先例（Prior Art）**：
  - 本仓库当前尚无既有业务代码，本规格落地的“真实临时 Git 仓库 + 顶层 CLI 驱动 + 确定性外部评审替身”表驱动测试夹具将作为全库后续所有规格的标准测试基座。

## Out of Scope

- 多透镜三级挂载引擎、**Lead Reviewer** 跨透镜优先级冲突消解与 `agy` / `codex` 无头只读 `Runner` 驱动实现（归属 **Spec 02**），以及内置 6 路 SOTA **Review Lens** 的去壳留核边界、专属上下文包与测试拓扑协同契约（归属 **Spec 05**）。
- 人类对 **Escalation** 的裁决命令（`cr resolve`）、候选 **Precedent** 的自动草拟与审批命令（`cr learn`，兼容别名 `cr precedent`）、`<CR_HOME>/repos/<key>/precedents/` 路径匹配器以及运行期终态归因统计账本写入（归属 **Spec 03** 与 **Spec 08**）。
- `cr skill setup|remove` 宿主技能自动安装器、版本解耦薄 Stub `SKILL.md` 文件以及离线黄金 Diff 样本与多轮对抗评测跑分器（归属 **Spec 04**）。
- 本地运行期遥测事件流（`events.jsonl`）、终态归因（`outcomes.jsonl`）与只读报表命令 `cr stats`（归属 **Spec 06**）。
- 纯只读 `cr doctor`、`cr eval`、统一 `cr learn`（含 PR 挖掘与 `~/.cr/` 迁移）及多渠道预编译自动发版/`cr upgrade`（归属 **Spec 07 ～ Spec 09**）。

## Further Notes

- 本规格严格遵循 [ADR-0001](../../adr/0001-cli-engine-with-thin-skill-adapters.md)（独立 CLI 引擎）、[ADR-0004](../../adr/0004-author-driven-session-with-delta-scope-lock.md)（**Author Agent** 主控有状态会话、单点停滞熔断与增量复核锁定）以及 [ADR-0006](../../adr/0006-go-static-binary-with-decoupled-skill-stub.md)（`cr guide` 动态输出工作流协议以实现与薄 Stub Skill 的版本解耦）。
- `cr start` 与 `cr reply` 的 JSON 输出对象应预留候选 **Precedent** 提名提示字段与会话归因摘要钩子，以便 **Spec 03** 在不破坏 CLI JSON 向后兼容性的前提下平滑接入。
