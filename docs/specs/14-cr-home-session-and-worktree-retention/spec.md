# 14: `CR_HOME` 历史评审会话滑窗裁剪与孤儿 Worktree 自动回收

**Status:** ready-for-agent

## Problem Statement

随着 `cr` 将全部运行态与本地缓冲统一收口至仓外 `~/.cr/`（`CR_HOME`），虽然双流遥测日志已具备单文件 `20 MiB` 定长轮转上界、快照私有索引与外部无头 Runner 临时对话记录也已具备即时回收机制，但长期使用仍存在两处未封顶的本地磁盘膨胀路径与一类运行期零打扰约束：

1. **已完结历史 `Review Session` 目录单调无限累加**：每场成功落盘的 **Review Session** 目录（含 `session.json` 及每一轮写入的全量 `Net Diff`、轮次 `Round Delta Diff`、分批补丁与跨批溢出补丁）在抵达终态后仍永久驻留磁盘。在高频日常评审或大体积重构多轮迭代场景下，多轮纯文本补丁副本会随历史场次线性膨胀。
2. **一次性临时 `git worktree` 销毁后遗留永久孤儿状态目录**：在多分支并行开发或多智能体隔离工作区工作流中，开发者与 **Author Agent** 常创建临时 `git worktree` 执行评审，并在任务完成后直接销毁工作区目录。由于 worktree 状态子目录键由工作区规范化路径哈希派生，工作区销毁后不会再于该路径发起新会话，导致对应的历史会话目录、分批游标账本与锁文件成为单工作区局部裁剪永远无法触达的孤儿死数据。
3. **无守护进程纯 CLI 架构下的零打扰与零误伤要求**：`cr` 不设常驻后台进程，且所有诊断查询命令（`cr status`、`cr stats`、`cr doctor`、`cr lens list`、`cr guide`）必须严守 100% 物理零写删承诺；自动回收机制挂入写路径时，不得拖慢空 Diff 短路快路径、不得因跨 worktree 试探非阻塞排他锁误伤正在并行启动的存活兄弟 worktree、不得破坏近期多轮排障现场或历史遥测统计，亦不得因局部文件删除失败中断正常评审或污染 `--json` 单对象输出契约。

## Solution

在不引入后台守护进程与新子命令的前提下，于 `cr start` **非空变更首轮状态成功原子落盘后的收尾阶段**，建立“**当前 Worktree 终态会话双水位整目录滑窗裁剪 + 天级节流的同仓孤儿 Worktree 零碰锁干扰回收**”两层自动容量治理机制：

- **当前 Worktree 终态 `Review Session` 双水位整目录滑窗裁剪**：
  - 同时受**保留场数上限**（`session.max_kept_sessions`，默认 `20` 场）与**会话总字节水位**（`session.max_sessions_bytes`，默认 `64 MiB`）约束，按从新到老顺序连续保留窗口内的近期会话，超出任一阈值的更老终态（`APPROVED`、`ABORTED`）、已被新 `cr start` 替代且静置满 `24h` 活跃保护期的陈旧历史 `ACTIVE` 会话（`session_id != current_session_id`）及历史强杀遗留的无状态残缺目录直接整目录移除。
  - **近期排障现场 100% 完整无损**：不对保留窗口内的会话做删减中间轮次补丁的有损压缩，确保磁盘上的会话只存在“全轮次完整保留”与“整目录已回收”两种干净状态。
  - **安全保底、进行中/人工挂起豁免、损坏容错与统计正交**：固定将本次新创建的 `current_session_id` 置于候选列表之外作为第 `0` 槽位无条件保留（无论其为 `ACTIVE` 或 `APPROVED`、是否超过字节水位或遭遇时钟回拨，且 `cr reply` 不触发裁剪，保障进行中会话与 `cr status` 始终可读且同日序号单调递增不回退重用）；非当前且静置未满 `24h` 的新鲜 `ACTIVE` 会话豁免保护，防止同一工作区交替发起大体积 `cr start` 时误删刚刚挂起的 `exit-10` 会话；其余 `session_id != current_session_id` 历史候选自 `cutoff >= 0` 起按双水位淘汰；所有 `ESCALATED` 与状态文件损坏待取证的会话一律保护跳过；同时 **`session.LoadLatest` 必须跳过损坏的历史 `session.json`（仅向 `stderr` 输出单行非阻塞诊断，显式指定 ID 的 `Load(root, sessionID)` 仍保持 Fail-Fast）**；由于 `cr stats` 读取独立的双流遥测账本，淘汰旧会话目录对历史统计指标零影响。
- **天级节流的同仓孤儿 Worktree 低频自动回收**：
  - 每仓按 `24h` 间隔节流触发一次同仓 `worktrees/` 巡检：严格先基于只读 `git worktree list` 存活清单、宿主工作区路径存在性、无待人工裁决的 `ESCALATED` 会话或损坏状态文件（含 `session.json` 与 `wave_checkpoint/manifest.json`）、以及基于持久化 `updated_at` 的静置宽限期（`session.orphan_worktree_grace`，默认 `168h` 即 `7` 天；已销毁孤儿工作区遗留的不可达 `ACTIVE` 会话在宽限期满后允许整目录回收）完成前置过滤，**对所有存活或未过宽限期的兄弟 worktree 保持零碰锁**；仅对确认工作区已销毁且逾期静置的孤儿目录在最后一步打开既有 `workspace.lock`（绝不 `MkdirAll`）试探非阻塞排他锁，**在持锁期间**二次复核条件并原子重命名为 `worktrees/.trash-<wt-key>-<16hex>` 墓碑目录以彻底释放命名空间（Windows 若因打开句柄受限无法改名，则在持锁期间先清空非锁子项、解锁关闭锁句柄后再仅以非递归 `Remove` 删除空壳目录，绝不在解锁后调用递归 `RemoveAll`），同时完好保留仓库级共享的遥测账本与 **Precedent** 资产。上次中断遗留的 `worktrees/.trash-*` 墓碑目录在共享配额内直接清理且无需试锁。
- **有界单次配额、独立零值关闭与 Best-Effort 故障隔离**：
  - 单次 `cr start` 限制最多删除 `20` 个过期目录，将历史大存量升级首跑平滑分摊至毫秒级；三个配置项均支持显式设为 `0`（或 `0s`）独立关闭对应自动裁剪；空 Diff 短路与启动失败路径零清理动作；任何清理 I/O 异常仅向 `stderr` 输出单行非阻塞提示，绝不污染 `--json` `stdout` 或改变语义退出码。

## User Stories

1. 作为人类开发者，我希望 `cr` 在日常运行 `cr start` 时自动限制当前工作区保留的历史终态 **Review Session** 场数（默认最多 `20` 场），以便长期高频评审后 `~/.cr/` 不会无限堆积陈旧会话目录。
2. 作为人类开发者，我希望当前工作区的历史终态 **Review Session** 同时受总磁盘字节水位（默认 `64 MiB`）约束，以便在连续执行大体积重构与多轮迭代时，即使未满 `20` 场也能自动清退最老的大体积会话、锁死稳态磁盘占用。
3. 作为人类开发者或 `cr` 维护者，我希望保留窗口内的近期 **Review Session** 始终保留全轮次完整的补丁文件与会话账本（过期会话直接整目录删除，不做删中间轮次补丁的有损瘦身），以便在评审刚结束需要复盘多轮修改演进或排查护栏触发原因时拥有完整无损的现场证据。
4. 作为 **Author Agent** 或人类开发者，我希望即便最新一场已完结的终态 **Review Session** 单场体积自身就超过了总字节水位，系统也始终保底保留这最新 `1` 场终态会话，以便随后运行无参 `cr status` 时永远能正常读取最新评审结果。
5. 作为人类开发者，我希望本次 `cr start` 正在推进的当前 `ACTIVE` 会话、所有处于 `ESCALATED` 等待人类运行 `cr resolve` 裁决的挂起会话，以及**静置未满 `24h` 活跃保护期的非当前 `ACTIVE` 会话**在任何场数或字节水位下都绝不会被自动清理（防止同工作区交替发起大体积评审误删刚刚挂起的会话），同时**已被后续 `cr start` 替代且静置满 `24h` 并滑出 `20` 场 / `64 MiB` 窗口的陈旧废弃 `exit-10` `ACTIVE` 会话**能正常参与滑窗淘汰，以便正在推进或待人工拍板的评审状态绝不丢失且长期废弃的 `exit-10` 会话不会无限膨胀。
6. 作为人类开发者，我希望当某个历史会话目录的 `session.json` 意外损坏不可解析时，自动裁剪跳过该目录并仅在 `stderr` 输出单行诊断提示，且无参 `cr status` / `cr resolve` 能跳过损坏的历史目录继续定位最新有效会话（仅在显式指定该损坏会话 ID 时报错），以便既保留异常取证现场又不砖化日常命令。
7. 作为人类开发者，我希望历史 **Review Session** 目录被滑窗淘汰后，运行 `cr stats` 依然能完整聚合所有已被裁剪会话的收敛轮数、耗时、各 **Review Lens** 信噪比与 **Precedent** 命中数据，且同一天后续新发起会话的编号不会回退重用覆盖当日既有统计记录，以便磁盘回收与长期质量度量完全解耦。
8. 作为使用多工作区并行工作流的开发者或 **Author Agent**，我希望当一次性临时 `git worktree` 被销毁且静置超过宽限期（默认 `7` 天）后（即便该临时工作区最后一次运行停留在无处继续的 `exit-10` `ACTIVE` 会话，只要不含待人工裁决的 `ESCALATED` 或损坏取证会话），下次在同一仓库任一存活工作区运行非空 `cr start` 时能自动回收该废弃 worktree 遗留在 `~/.cr/` 下的孤儿状态目录（含其历史会话、分批游标账本与锁文件），以便频繁派生临时工作区不会永久残留死数据。
9. 作为人类开发者，我希望孤儿 worktree 回收仅删除该废弃 worktree 专属的子目录，绝不触碰上层仓库级共享的遥测统计账本、候选草稿与已生效 **Precedent** 缓冲池，以便在临时工作区评审中沉淀的统计与领域判例资产完整保留。
10. 作为在多个存活 `git worktree` 中并发作业或复用历史工作区路径的 **Author Agent**，我希望任一工作区触发同仓孤儿巡检时，对所有存活或未满宽限期的兄弟 worktree 保持零碰锁，且在回收逾期孤儿时通过持锁二次复核与原子墓碑重命名（`.trash-<key>-<nonce>`）彻底隔离命名空间，以便并发启动或恰好同路径重建的工作区绝不会因巡检碰锁或解锁后递归删除 TOCTOU 竞态遭到误报冲突或误删新会话。
11. 作为人类开发者，我希望同仓孤儿 worktree 巡检按每仓 `24h` 周期节流运行，且仅清理不含未决 `ESCALATED` / 损坏 **Review Session** 并已超过 `7` 天宽限期的孤儿目录，以便日常连续发起评审零额外 Git 子进程开销，同时防止工作区刚移动或外接盘短暂卸载时发生误删。
12. 作为人类开发者，我希望 `cr` 绝不因为其他仓库记录的本地路径一时不存在就自动静默删除跨仓库级目录（`<CR_HOME>/repos/<other-repo>/`），以便外接存储未挂载、仓库目录迁移或容器内外环境切换时不会误毁整仓的 **Precedent** 与历史统计。
13. 作为 **Author Agent** 或前置检查脚本维护者，我希望当工作区相对于基准引用无实质变更（空 Diff 短路返回）或 `cr start` 在首轮状态落盘前异常退出时，系统完全跳过会话裁剪与孤儿巡检，以便空检查维持毫秒级纯粹快路径且失败现场零扰动。
14. 作为从旧版本升级的开发者，我希望当本地已积压数百上千个历史会话或孤儿 worktree 目录时，单次 `cr start` 仅按有界配额（单次最多清理 `20` 个过期目录，从最老开始清退）渐进消化存量，以便升级首跑不会出现秒级磁盘 I/O 卡顿毛刺。
15. 作为只读命令调用方，我希望运行 `cr status`、`cr stats`、`cr doctor`、`cr lens list` 或 `cr guide` 时保持 100% 物理零写删，绝不在只读查询中暗自触发目录清理，以便只读命令在受限权限下或与写操作并发时绝对可预测。
16. 作为人类开发者，我希望能在 `config.yaml` 中配置 `session.max_kept_sessions`、`session.max_sessions_bytes` 与 `session.orphan_worktree_grace`，并支持将任一配置项显式设为 `0`（或 `0s`）独立关闭对应维度的自动回收（与控制外部无头 Runner 对话保留的 `session.keep_runner_sessions` 正交独立），以便满足特殊审计或深度排障保留需求。
17. 作为 **Author Agent**，我希望当某个过期目录因操作系统文件句柄占用或只读权限导致删除失败时，`cr start --json` 依然向 `stdout` 输出唯一合法的会话 JSON 响应并返回原有语义退出码（`0` / `10` / `20`），仅向 `stderr` 输出至多一行非阻塞诊断提示，以便局部清理失败绝不阻断评审主流程。
18. 作为业务仓库维护者与 `cr` 测试维护者，我希望所有裁剪与巡检操作均通过当前仓库的状态文件系统能力句柄（`*os.Root`）完成以严守被审仓库 100% 物理零写入，且所有节流窗口与宽限期计算均基于可注入时钟落盘的显式时间戳，以便自动化测试在零真实睡眠等待下毫秒级确定性验证跨天节流与跨周回收。

## Implementation Decisions

- **配置键扩展、默认值与校验契约（归属 `session` 配置段）**：
  - `session.max_kept_sessions`：整数，默认 `20`，校验要求 `>= 0`（负数在配置加载校验阶段报错）。大于 `0` 时限制当前 worktree 保留的终态 **Review Session** 最大场数；显式配置为 `0` 时关闭按场数上限裁剪。
  - `session.max_sessions_bytes`：64 位整数（字节），默认 `67108864`（`64 MiB`），校验要求 `>= 0`（负数报错）。大于 `0` 时限制当前 worktree 下保留的终态 **Review Session** 目录递归文件字节总和上限；显式配置为 `0` 时关闭按字节水位裁剪。
  - `session.orphan_worktree_grace`：时长类型，默认 `168h`（`7` 天），校验要求 `>= 0s`（负时长报错）。大于 `0s` 时启用同仓孤儿 worktree 低频巡检并作为最小静置宽限期；显式配置为 `0s` 时关闭自动孤儿 worktree 回收。
  - 三个配置键均采用指针补丁合并以精确区分“未配置（取内置默认）”与“显式配置为 `0` / `0s`（关闭该维度裁剪）”，且与控制外部无头 Runner 对话回收的 `session.keep_runner_sessions` 保持完全正交。

- **唯一触发锚点与快路径豁免**：
  - 自动回收逻辑唯一挂载于会话管理模块的 `cr start` 流程尾部：**当且仅当**工作区非空 Diff、且首轮会话状态（含单次全量模式首轮 `session.json` 原子落盘，或受控分批模式首轮首个检查点落盘并解除新建目录回滚标记）与首轮遥测记录均已完成之后、释放当前 worktree `workspace.lock` 之前同步执行。
  - 空 Diff 短路返回路径、参数或配置错误路径、并发锁冲突失败路径、首轮未落盘失败回滚路径，以及 `cr reply`、`cr resolve`、`cr status`、`cr stats`、`cr doctor` 等其余所有子命令均不挂载自动裁剪。

- **当前 Worktree 历史 `Review Session` 双水位 FIFO 整目录裁剪规则与 `LoadLatest` 损坏容错**：
  - 当 `max_kept_sessions == 0 && max_sessions_bytes == 0` 时直接跳过本步。
  - **目录分类与保护边界**：在当前 worktree 排他锁保护下读取 `sessions` 目录：
    1. 本次 `cr start` 刚落盘的当前 `session_id` 固定置于候选列表**之外**作为保底第 `0` 槽位无条件保留（`kept_count = 1`，`kept_bytes = dir_bytes(current_session_id)`，无论其为 `APPROVED` 或 `ACTIVE`、是否超字节水位或遭遇系统时钟回拨，均绝不参与淘汰；由此单一不变量直接保证 `cr status` 始终可读且同日 `NewSessionID` 单调递增不回退重用；且 `cr reply` 绝不触发裁剪，保障进行中会话全生命周期不受影响）；
    2. 仅遍历 `session_id != current_session_id` 的其余子目录读取 `session.json`：状态为 `ESCALATED` 的待人工裁决会话无条件跳过保护（不计入滑窗场数与字节水位）；
    3. 若 `session.json` 存在但 JSON 解析失败（损坏文件），跳过不删并向 `stderr` 记录单行非阻塞诊断提示；同时更新 `session.LoadLatest`（供无参 `cr status` 与无参 `cr resolve` 调用）使其在扫描 `sessions/` 时跳过 JSON 解析失败的历史损坏目录并向 `stderr` 输出单行非阻塞提示（仅当没有任何有效会话时返回错误；显式传参的 `session.Load(root, sessionID)` 仍保持 Fail-Fast 报错以便精准取证）；
    4. `session_id != current_session_id` 中状态为 `ACTIVE` 且静置未满 `24h` 活跃保护期（`active_at` 取 `updated_at` 并回退 `created_at`；若 `active_at` 为零、`now < active_at` 或 `now - active_at < 24h`）的新鲜会话无条件豁免保护（不计入 `kept_count` 与 `kept_bytes`）；状态为 `APPROVED`、`ABORTED` 的终态会话，已被后续 `cr start` 替代且静置 `>= 24h` 的陈旧历史 `ACTIVE` 会话（因 `cr start` 始终分配新 `sess_YYYYMMDD_NN` 而不会将旧 `ACTIVE` 改为 `ABORTED`，满 `24h` 后必须纳入滑窗以免废弃 `exit-10` 会话无限泄漏），以及不存在 `session.json` 的历史强杀残缺空目录（因当前持有本 worktree 排他锁，非当前 `session_id` 的无状态子目录必为历史异常终止残留），统一纳入可清理候选。
  - **稳定排序与连续保留窗口**：
    - 所有无 `session.json` 的历史残缺空目录不受场数或保留窗口保护，直接排入待删队列最前端（按目录修改时间由老到新优先清理）；
    - 所有 `session_id != current_session_id` 的有效候选会话复用与 `LoadLatest` 一致的全序比较规则——按 `(UpdatedAt 降序, SessionID 降序)` 从最新到最老排列，并统计各会话目录内全部常规文件的字节大小总和；
    - 自候选索引 **`i = 0`** 起依次向旧会话推进（初始 `kept_count = 1`、`kept_bytes = dir_bytes(current_session_id)`）：仅当 `(max_kept_sessions == 0 || kept_count + 1 <= max_kept_sessions)` **且** `(max_sessions_bytes == 0 || kept_bytes + dir_bytes <= max_sessions_bytes)` 时继续保留并累加 `kept_count` 与 `kept_bytes`；一旦在某索引 `cutoff`（`cutoff >= 0`）首次超限，立即停止推进并将 `cutoff` 及其后**所有更老的有效候选会话**全部归入待删集合，杜绝跳过近期大会话保留更老小会话造成的时间空洞。
  - **由老到新整目录回收**：对待删队列按**从最老到较新**顺序通过仓库状态能力句柄执行整目录递归移除，受单次 `cr start` 清理配额约束。

- **天级节流的同仓孤儿 Worktree 零碰锁干扰回收协议**：
  - 当 `orphan_worktree_grace == 0s` 或本次 `cr start` 清理配额已耗尽时直接跳过本步。
  - **独立仓库级节流戳记 `gc_state.json`**：在当前仓库状态根目录（`<CR_HOME>/repos/<repo-slug>-<hash8>/gc_state.json`）持久化轻量节流状态（结构含整数 `schema_version: 1` 与 RFC3339 UTC 字符串 `last_worktree_gc_at`），避免与每次打开仓库根句柄时覆写的 `meta.json` 发生并发写覆盖。读取现有 `gc_state.json`（缺失或 JSON 损坏时视为从未执行，静默重算）：若 `now >= last_worktree_gc_at` 且 `now - last_worktree_gc_at < 24h`（固定天级节流常数 `24h`；若遇系统时钟回拨使 `now < last_worktree_gc_at` 则视为已到期并校准），立即跳过巡检。到期执行巡检后，**仅当**本轮因单次 `20` 目录删除配额耗尽且仍有**未尝试的**到期合格孤儿目录剩余时跳过更新 `last_worktree_gc_at`（确保大存量积压可在下一次 `cr start` 继续渐进清退）；一旦所有合格孤儿目录均已尝试完毕——**即便其中部分目录因权限、文件句柄占用或锁争用发生 Best-Effort 失败/跳过**——仍必须以注入时钟 `now` 原子写回 `last_worktree_gc_at = now`，杜绝持续删不掉的孤儿目录击穿 `24h` 节流导致每次 `cr start` 重复执行 `git worktree list`。
  - **只读 Git 存活集合采集与 Fail-Safe 边界**：由状态文件系统能力模块统一提供基于同一套路径规范化与短哈希算法的工作区存活键查询接口——在独立进程组与有界短超时（`5s`）下执行只读 `git -C <repo_root> worktree list --porcelain`：
    - 若 Git 子进程报错、非零退出或超时，立即 Fail-Safe 放弃本次孤儿巡检，绝不在存活清单未知时删除任何 worktree 状态目录；
    - 对解析出的每个 `worktree <path>` 条目检查宿主路径 `Stat`：若路径存在、或 `Stat` 返回非 `ErrNotExist` 的权限/I/O 错误（Fail-Safe 保守视为存活），将其规范化路径与原始清理路径派生的 `worktree_key` 均加入存活集合（若目录在磁盘上已 `ErrNotExist` 但尚未执行 `git worktree prune`，则不加入存活集合，交由下方宽限期规则自然接管）；当前正在运行的本 worktree 键始终强制加入存活集合。
  - **严格倒置的四步零碰锁判定顺序与零 TOCTOU 墓碑回收**：枚举仓库状态根目录下 `worktrees` 的子目录；上次中断遗留的 `worktrees/.trash-*` 墓碑目录直接排入清理队列（无需试锁，占用同一 `20` 目录配额），其余常规 `<wt-key>` 目录**必须严格按以下顺序逐级过滤，严禁对未通过前 3 步的目录打开或试探 `workspace.lock`**：
    1. **存活跳过**：子目录名命中存活 `worktree_key` 集合时直接跳过；
    2. **人工挂起与损坏状态保护**：扫描该子目录下 `sessions/*/session.json` 与 `wave_checkpoint/manifest.json`，凡存在任一状态为 `ESCALATED` 或 JSON 损坏不可解析（或非 `ErrNotExist` 读取错误）的状态文件，直接跳过保护（已从 Git 注销且宿主路径已 `ErrNotExist` 的孤儿目录中遗留的不可达 `ACTIVE` 会话**不**在此步永久豁免，继续受下方 `7d` 宽限期与尾步非阻塞试锁双重保护，静置逾期后正常整目录回收）；
    3. **基于显式时间戳的宽限期校验**：提取该子目录下 `wave_checkpoint/manifest.json` 的 `updated_at` 与所有 `sessions/*/session.json` 的 `updated_at`（或回退 `created_at`）中的最大时间作为 `last_active_at`；**仅当**该子目录下不存在任何含有效时间戳的 JSON 状态文件（如纯空壳目录）时，才回退取该子目录与 `workspace.lock` 的文件系统修改时间作为 `last_active_at`。若 `now < last_active_at` 或 `now - last_active_at < orphan_worktree_grace`，直接跳过；
    4. **尾步非阻塞试锁、持锁二次复核与零 TOCTOU 墓碑隔离删除**：仅对通过上述全部条件的逾期孤儿目录，在不调用 `MkdirAll` 的前提下通过 `OpenExistingLockFile`（`O_CREATE|O_RDWR` 且不重建父目录）打开 `worktrees/<orphan-key>/workspace.lock` 并记录 `createdLock` 状态，随后尝试非阻塞排他锁（打开或加锁失败则跳过）。加锁成功后**必须保持持锁状态**二次复核步骤 2 与步骤 3（若 `createdLock == true` 且无 JSON 时间戳，则沿用锁前 fallback mtime 以免新建锁文件污染时间戳；防范锁前瞬间出现新活动），随后优先执行原子目录重命名 `worktrees/<orphan-key>` → `worktrees/.trash-<orphan-key>-<16位随机十六进制>`（`crypto/rand`）：
       - **墓碑重命名成功路径（POSIX/Unix）**：立即腾空 `<orphan-key>` 命名空间，彻底杜绝旧路径同秒重建时的 TOCTOU 互删；随后解锁并关闭锁文件描述符，再对私有隔离的 `.trash-...` 目录执行递归 `RemoveAll`。
       - **受限句柄回退路径（Windows）**：若目录重命名因打开句柄受限失败，**继续保持持锁**先递归删除 `<orphan-key>` 内除 `workspace.lock` 之外的全部子项，随后解锁并关闭 `workspace.lock`，最后仅对 `workspace.lock` 与 `worktrees/<orphan-key>` 空壳调用**非递归 `Remove`**（严禁在解锁后调用递归 `RemoveAll`，确保万一微秒级发生并发重建也由内核 `ENOTEMPTY` 原子拒删）。

- **单次清理配额、能力句柄边界与非阻塞容错契约**：
  - **共享有界配额**：每次触发收尾清理最多执行 `20` 个目录（当前 worktree 过期会话目录与同仓孤儿 worktree 目录合计）的 `RemoveAll`，锁死单次 I/O 耗时上界。
  - **严格 `*os.Root` 能力收口**：所有针对 `sessions/`、`worktrees/`、`gc_state.json` 与 `workspace.lock` 的读取、统计、原子写盘、文件加锁与递归删除均通过锚定在当前仓库状态根目录的能力句柄执行，绝不在受 AST 门禁约束的业务包中调用裸 `os` 写删函数，被审业务仓库及 `.git/` 保持 100% 物理零写入。
  - **静默执行与单行告警隔离**：正常清理 0 标准输出、0 标准错误输出，也不修改 `SessionEnvelope` 任何字段或 `warnings` 列表；若清理途中发生局部 I/O 或权限错误，仅向 `stderr` 输出至多 1 行单行摘要（剥离换行符），继续尝试其余无关联项或安全返回，**绝不改变 `cr start` 的主返回值与语义退出码**。

## Testing Decisions

- **好测试的核心判准**：
  - 只在系统最高层外部边界断言可观测结果（CLI `stdout` `--json` 载荷纯净度、进程退出码 `0/10/20/1`、`stderr` 告警行为、`<CR_HOME>/repos/<key>/` 下的真实目录与文件存留终态、以及被审 Git 仓库工作区与 `.git/index` 字节哈希 100% 零变化），不绑定内部辅助函数签名，不为内部模块构建 Mock，且全程通过虚拟时钟注入实现 **0 `time.Sleep` 毫秒级离线全绿**。
- **唯一主测试接缝（Primary Seam）**：
  - 100% 复用仓库既有顶层 CLI 主测试接缝——顶层 `cli.Execute` 命令入口 + 真实临时 Git 仓库夹具（含真实 `git worktree add` / `remove` 操作） + 隔离临时 `CR_HOME` + 确定性评审替身 + 既有可注入时钟钩子 `Dependencies.Now`，覆盖以下核心行为场景：
    1. **双水位 FIFO 整目录淘汰与保底不变量**：在配置较小 `max_kept_sessions` 与 `max_sessions_bytes` 的真实临时仓中连续驱动多场 `cr start --json`（覆盖 `APPROVED`、`ABORTED` 与静置满 `24h` 被后续 `cr start` 替代的陈旧 `ACTIVE` 会话），断言超出场数或字节水位的最老候选会话（自 `cutoff >= 0` 起，及历史无 `session.json` 的残缺空目录）按由老到新顺序被整目录移除；保留窗口内的会话各轮 `.patch` 与 `session.json` 100% 完整无损；无任何时间空洞；且即便本次新会话 `current_session_id` 自身单场超字节水位（或遭遇时钟回拨）也依然作为第 `0` 槽位无条件保留，随后运行无参 `cr status --json` 正常返回该最新会话。
    2. **挂起保护、新鲜 `ACTIVE` `24h` 豁免、损坏 `session.json` 容错、同日序号单调性与 `cr stats` 统计正交性**：混合构造当前 `ACTIVE`、静置 `< 24h` 新鲜历史 `ACTIVE`、静置 `>= 24h` 陈旧历史 `ACTIVE`、`ESCALATED`、损坏 `session.json` 与多场同日 `APPROVED` 会话触发裁剪，断言当前 `ACTIVE`、新鲜 `< 24h` `ACTIVE`（即便单场超字节水位）、`ESCALATED` 与损坏 `session.json` 目录绝不被删；断言无参 `cr status --json` 与 `cr resolve` 跳过损坏历史目录并正常返回最新有效会话（仅输出单行 `stderr` 提示），而显式 `cr status <corrupt-id>` 仍报错退出码 `1`；断言滑出窗口的陈旧 `>= 24h` 历史 `ACTIVE` 会话被正常淘汰；断言裁剪后同日再次 `cr start --json` 分配的 `sess_YYYYMMDD_NN` 序号严格递增不回退撞号；断言运行 `cr stats --json` 仍完整计入已被裁剪历史会话的场次与归因指标。
    3. **配置零值独立关闭、单次配额削峰与快路径豁免**：验证 `max_kept_sessions: 0`、`max_sessions_bytes: 0`、`orphan_worktree_grace: 0s` 各自独立关闭对应裁剪且校验拒绝负数值；预置 `> 25` 个过期候选会话目录验证单次 `cr start` 最多清理 `20` 个最老目录并在下次 `cr start` 继续清完；验证空 Diff 短路 `cr start`、首轮评审报错失败的 `cr start` 以及只读命令 `cr status` / `cr stats` / `cr doctor` 均产生 0 次目录删除。
    4. **虚拟时钟驱动的 `24h` 节流与 `7d` 宽限期孤儿 Worktree 回收**：通过真实 `git worktree add` 创建多个兄弟 worktree（分别覆盖：已 `git worktree remove` 的正常终态目录、已销毁且遗留不可达 `exit-10` `ACTIVE` 会话的孤儿目录、未执行 `git worktree prune` 直接删除宿主目录的终态目录、无 JSON 状态文件的残缺空目录［配合 `os.Chtimes` 对齐初始时间］、含未决 `ESCALATED` 会话的已删 worktree 目录、含损坏 `wave_checkpoint/manifest.json` 的已删 worktree 目录、预置的 `.trash-*` 残余墓碑目录、以及仍存活的兄弟 worktree 目录）；推进注入时钟 `+2h`（`< 24h` 节流期内）与 `+8d`（跨过 `24h` 节流与 `7d` 宽限期）在主工作区执行 `cr start --json`，断言仅已销毁且逾期的无 `ESCALATED` / 无损坏状态文件孤儿 `<wt-hash8>/`（含遗留 `ACTIVE` 的废弃孤儿）与 `.trash-*` 残余目录被整目录移除，存活兄弟 worktree、未满宽限期目录、含 `ESCALATED` 或损坏 `wave_checkpoint/manifest.json` 目录以及仓库级共享的 `stats/`、`precedents/` 均完好无损；且当积压孤儿超过单次 `20` 个配额时无需再等 `24h` 即可在下一次 `cr start` 渐进清完，而当合格孤儿全部已尝试但局部 `RemoveAll` 报错时 `last_worktree_gc_at` 仍按时更新以维持 `24h` 节流。
    5. **并发存活兄弟 Worktree 零碰锁、墓碑隔离与 Best-Effort 故障隔离**：在存活兄弟 worktree 持有其 `workspace.lock`（或并发运行 `cr start`）期间于主工作区触发到期孤儿巡检，断言双方零锁冲突报错；并验证持锁下墓碑重命名与 Windows 持锁先清非锁子项再非递归 `Remove` 空壳回退路径（拒绝非空目录误删）；在 Unix 下将某过期非空会话子目录 `sessions/<old_id>` 权限设为 `0o500` 注入删除失败（并在 `t.Cleanup` 恢复权限），断言 `cr start --json` 的 `stdout` 仍为唯一合法 JSON、`warnings` 未被污染、语义退出码不变，仅 `stderr` 输出单行非阻塞告警，且被审仓库快照零变化。
- **既有测试先例（Prior Art）**：
  - 复用 CLI 层的 `CR_HOME` 多 worktree 隔离与共享判例集成测试、双流遥测体积轮转与 `cr stats` 时间窗测试、以及状态文件系统层的 `go/ast` 零写仓架构门禁测试。

## Out of Scope

- 对保留窗口内的单场 **Review Session** 做删除中间轮次 `.patch` 文件的有损压缩（双水位整目录滑窗已将单 worktree 稳态占用锁死在数十 MiB 量级，保留近期全轮次完整补丁对事后排障严格占优）。
- 自动静默扫描或删除跨仓库级状态目录（`<CR_HOME>/repos/<other-repo>/`），或自动过期删除仓库级 `candidates/` 与 `precedents/`（跨仓路径不可达无法安全区分“仓库永久废弃”与“外接盘未挂载/目录搬迁/容器环境切换”；判例缓冲继续通过 `unpromoted_precedents` 告警与人工 `cr learn` 命令闭环管理）。
- 新增手动清理 CLI 子命令（如 `cr clean` / `cr gc`）或引入后台常驻守护进程。

## Further Notes

- 实施本规格时，需同步更新跨模块协议与配置文件键树速查文档（补充 `session.max_kept_sessions`、`session.max_sessions_bytes`、`session.orphan_worktree_grace` 及仓库级 `gc_state.json` 约定）。
- 本规格严格遵循无后台守护进程的纯 CLI 引擎架构（ADR-0001）以及被审仓库 100% 物理零写入与 `CR_HOME` `*os.Root` 能力边界硬锁决策（ADR-0008）。

## 自证伪回执

- **[P1 概念与边界]**：砍掉需侵入 `start`/`reply`/`resolve` 三条终态分支且制造“有 `session.json` 缺部分 `round-<k>.patch`”半残状态的会话内补丁瘦身，收敛为 `cr start` 单点整目录滑窗裁剪；以 `max_kept_sessions`、`max_sessions_bytes`、`orphan_worktree_grace` 三个支持 `0` 值独立关闭的正交阈值统一表达配额与开关，消除冗余布尔字段且与 `keep_runner_sessions` 解耦。
- **[P2 不变量与状态演进]**：封堵 7 处时序、泄漏与并发逃逸——① 裁剪置于非空 `cr start` 首轮 `session.json` 落盘之后并将本次新会话 `current_session_id` 固定为候选列表外的第 `0` 槽位无条件保留（历史候选 `session_id != current_session_id` 自 `cutoff >= 0` 按双水位淘汰），同时 `session.LoadLatest` 跳过损坏的历史 `session.json`（显式 `Load(id)` 仍 Fail-Fast），零额外序号文件即保证同日 `sess_YYYYMMDD_NN` 单调递增不重用且无参 `cr status` / `cr resolve` 永不被单份坏文件砖化；② 按从新到老定截断点、从最老到新整目录删除，杜绝近期会话出现时间空洞，且**仅当 `20` 目录配额耗尽仍有未尝试合格孤儿时**才暂缓更新 `last_worktree_gc_at`（全部尝试后即使局部失败仍推进节流戳）；③ 孤儿 worktree 巡检严格倒置为“先查 `git worktree list` 与磁盘存在性 → 查 `ESCALATED`/损坏 `session.json` 与 `wave_checkpoint/manifest.json` → 查 JSON `updated_at` 宽限期 → 最后一步才不建目录打开既有 `workspace.lock` 非阻塞试锁”，对存活兄弟 worktree 100% 零碰锁；④ 非当前 `ACTIVE` 会话增加 **`24h` 活跃保护期**，杜绝同一 worktree 交替发起超大 `cr start` 时字节水位误删新鲜挂起的 `exit-10` 会话，同时静置 `>= 24h` 的陈旧 `ACTIVE` 与逾期孤儿 worktree 内不可达 `ACTIVE` 正常回收；⑤ 节流与宽限期统一对比注入时钟 `nowFn()` 落盘时间戳并兼容时钟回拨，杜绝虚拟时钟单测与操作系统内核 `mtime` 错位；⑥ 持锁二次复核 + 原子墓碑重命名（`worktrees/.trash-<key>-<16hex>`）彻底消除旧路径重建引发的解锁后递归 `RemoveAll` TOCTOU 竞态；⑦ 中断遗留的 `.trash-*` 墓碑目录在后续巡检中无锁直接收尾清理。
- **[P3 规模算账与最坏退化]**：1x 常规会话（`100～400 KB/场 × 20 场 ≈ 2～8 MiB`）与 10x 重度多轮重构（`10～15 MiB/场`）由 `20 场 + 64 MiB` 双水位硬锁稳态上界；`orphan_worktree_grace = 168h`（`7d`）覆盖跨周末外接盘卸载/分支搬迁窗口并把临时 worktree 瞬态残留封顶在 `1x` 周均 `2～5` 个、`5x` 活跃周 `10～25` 个以内；`24h` 节流将 `git worktree list --porcelain` 扫描摊薄至每仓每日 `<= 1` 次（实测 `1x` `<= 5` worktree 耗时 `3～10ms`、`5x` `25` worktree `< 30ms`，`5s` 子进程超时提供 `> 150x` 卡死兜底而不阻塞主流程）；单次 `cr start` 共享 `20` 目录 `RemoveAll` 配额（本地 SSD `~0.2～0.8ms/目录`，`20` 目录约 `4～16ms`）将千级历史积压削平至低毫秒级常数开销，空 Diff 短路快路径零附加 I/O。
- **[P4 故障隔离与可诊断性]**：孤儿目录在持锁下优先原子重命名为私有墓碑 `.trash-<key>-<16hex>` 再解锁 `RemoveAll`，Windows 句柄受限无法改名时持锁先删非锁子项、解锁关闭锁句柄后再仅调用非递归 `Remove` 清除空壳（永不解锁后递归 `RemoveAll`）；`git worktree list` 失败时 Fail-Safe 放弃巡检，损坏 `session.json` / `wave_checkpoint/manifest.json` 保留现场并告警，一切清理异常仅写 `stderr` 单行提示，绝不污染 `--json` `stdout` 或篡改语义退出码。
- **已免疫显式权衡（Fixed Point）**：跨仓库 `<CR_HOME>/repos/<other-repo>/` 刻意排除在自动静默删除之外（见 `Out of Scope`），以接受废弃克隆仓留下有限静态目录换取外接盘未挂载、目录迁移或容器切换场景下零误毁整仓 **Precedent** 与遥测资产的安全边界。
