# 10: 基于文件级 Blob 游标与依赖拓扑排序的大 Diff 受控分批评审

**Status:** ready-for-agent

## Problem Statement

在里程碑合入或大型重构场景（例如 `100+` 文件、`10,000+` 行变更）下，单次全量 `cr start` 会同时击穿评审引擎与外层调用方的上下文边界，且朴素的手写路径分批存在明显漏审风险：

1. **Review Lens 注意力稀释与部分超时**：即便通过只读补丁挂载与 `<cr_diff_manifest>` 规避了 `stdin` 爆仓，在单透镜 `<= 5` 轮工具读取与 `300s` 超时预算内一次性审视上百个文件仍会引发重推理透镜超时降级或草率略过边缘文件。
2. **外层 Author Agent 上下文腐化**：一次性向 **Author Agent** 倾倒横跨数十个模块的 20～30 条 **Finding**，迫使其在单一会话上下文内反复读取与改写大量不相关包，容易出现“顾头不顾尾”、改 A 坏 B 或单轮执行超时。
3. **朴素 `--paths <glob>` 的漏审与割裂漏洞**：由人工或外层智能体手写路径过滤存在三处隐患：① 漏掉根目录零散文件（如 `Makefile`、`go.mod`、CI 配置）；② 修第 2 批时顺手改动了第 1 批已通过的文件（跨批修复逃逸）；③ 局部视角下 `spec` 透镜误报“规格要求的其他目录尚未实现”或漏审跨包契约。
4. **跨批联动修改引发雪崩重审**：若覆盖账本只存简单的“已审/未审”布尔值，一旦某一批修改了底层公共签名并联动改动全仓 60 个已审文件（各改 2 行），朴素失效策略会把全部 60 个文件打回 `base_ref` 推倒重审已审过的数千行代码。

## Solution

在既有 `cr start` / `cr reply` 单会话协议内引入**受控分批评审（Tracked Batch Review）**，并以仓外 `~/.cr/`（`CR_HOME`）下的**文件级已审 Blob 游标账本 `batch_coverage.json`** 驱动 100% 零遗漏增量收敛（严格遵守 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md) 零写仓不变量）：

- **单会话透明状态机（兼容既有 `/cr` 薄 Stub 与 CI 门禁）**：当未审变更超过阈值（默认 `> 20` 个文件或 `> 2,500` 行，支持 `--batch` / `--no-batch` / `--batch-reset` 显式覆盖）时自动启用。零阻塞批次自动前进至下一批；任意批次出现 `>= 1` 条 `blocking` **Finding** 立即以退出码 `10`（`CHANGES_REQUESTED`）暂停，始终复用同一 `session_id`。**当且仅当**全量变更文件的当前 Blob 100% 追平已审游标且最终全局 `spec` + 跨包 `verification` 收尾通过时，才返回退出码 `0`（`APPROVED`），完全不破坏 [ADR-0006](../../adr/0006-go-static-binary-with-decoupled-skill-stub.md) 的薄 Stub 契约。
- **内聚成组与自底向上依赖拓扑排批**：保持生产文件与同目录配套测试文件（如 `foo.go` 与 `foo_test.go`）绑定在同一批次，根目录构建/配置文件集中归组确保零孤儿文件；通过轻量级仓内依赖扫描将批次按**规范与规格文档 → 底层高频被依赖叶包 → 中层业务包 → 顶层入口/构建配置**排序，从源头减少后续批次反向修改基础契约。
- **文件级单调前移游标 `A(path)` 与有界传递推进**：账本为每个变更路径维护初始等于 `base_blob` 的已审游标 `A(path)`（永不回退至 `base_ref`），未审改动恒定义为 `git diff A(f) -> current_blob(f)`。当 `cr reply` 在本批修复中联动修改了**此前已审完**的文件（满足 `batch_start_blob == A(f)`）且跨批溢出总行数 `<= 200`（可配置）时，由当轮 **Lead Reviewer** 在 `Round Delta Diff` 内一并核验通过后直接原地前移 `A(f)`，无需额外补审；超过 `200` 行的全仓重度联动则保留旧游标 `A(f)`，仅将新增增量 `A(f) -> current_blob(f)` 排队进下一增量批次，**绝不重审此前已审内容**。
- **每批独立 `Lead Reviewer` 会话、动态演进全局上下文与两阶段透镜分工**：每切换一个批次即刷新最新全仓快照 `TreeSHA` 与 `<cr_knowledge_pack>`、重置 `Lead Reviewer` 的 `ResumeToken`（丢弃数十 KB 的历史原始透镜报告以保持单批恒定 $O(1)$ 上下文），并随批次滚动携带两个各自独立封顶 `4 KiB` 的轻量全局上下文区块（`<cr_global_change_overview>` 与 `<cr_prior_batches_digest>`），确保后续批次既不丢失全局视野，也能继承已定案的 **Rebuttal** 共识并对跨包 `advisory` **Finding** 去重；同时按批次清零重置无进展轮次计数。中间分批（`phase: "package_batch"`）在完整只读仓库视图下运行 `standards`、`correctness`、`simplification`、`security` 与窄拓扑 `verification`（暂缓 `spec`）；全部文件游标清零后统一执行一次 `phase: "holistic_final"` 全局 `spec` 对齐与跨包 `verification`。

## User Stories

1. 作为 **Author Agent**，我希望面对 100+ 文件的大改动时只需照常执行 `cr start --json` 与 `cr reply --json`，`cr` 自动按子系统分批喂给我少量内聚、可一次修干净的 **Finding**，而不需要我手动猜测 `--paths` Glob 或在一个上下文里同时改 20 个包。
2. 作为人类开发者或 CI 维护者，我希望在存在任何未审文件或尚未完成最终全局 `spec` 收尾之前，`cr` **绝不**返回退出码 `0`（`APPROVED`），确保大改动经过数学意义上 100% 文件覆盖校验。
3. 作为 **Author Agent**，我希望在修复第 2 批时若为配合新接口签名联动修改了第 1 批已通过的文件（几行调用点适配），这些小改动能在当轮 `cr reply` 中直接复核并前移游标；若意外引入大范围重构，也仅对新产生的增量 Diff 补审，绝不把之前已审完的数千行代码推倒重审。
4. 作为人类开发者，我希望评审中断、崩溃或切换终端后重新执行 `cr start`，`cr` 能直接从 `~/.cr/` 下的 `batch_coverage.json` 断点续审（已盖章且 `base_blob` 未变的文件零重复开销），也允许通过 `--batch-reset` 强制清空账本重新全量分批。
5. 作为 `cr` 维护者，我希望整个分批规划、游标账本与增量 Diff 计算全部在仓外 `<worktree_state_dir>`（经由 Go 1.27 `*os.Root`）完成，对被审仓库及 `.git/` 保持 **100% 物理零写入**。
6. 作为 **Author Agent**，我希望在前序批次已被采纳的 **Rebuttal** 共识或已报出的跨包 `advisory` **Finding** 能通过轻量全局摘要传递至后续批次（且局部透镜能看到整分支包级变更进度），避免同一设计原则在多个批次里被反复要求抗辩、重复开单，或把给后续待审批次准备的导出接口误判为死代码。

## Implementation Decisions

- **`config.yaml` 新增阈值键（归属 `session:`）与校验规则**：
  - `session.batch_max_files`：默认 `20`（必须 `>= 1`）。未审变更文件数超过该阈值时自动进入分批模式。
  - `session.batch_max_lines`：默认 `2500`（必须 `>= 1`）。未审增量增删总行数超过该阈值时自动进入分批模式。
  - `session.batch_spillover_inline_max_lines`：默认 `200`（必须 `>= 0`；设为 `0` 表示任何跨批联动修改都必须单独排队补审）。`cr reply` 联动改动已审文件的累计溢出增删行数不超过此阈值时允许当轮内联前移游标。
  - 全部三项同步纳入 `(*config.Config).Validate()` 校验。

- **`cr start` 新增 CLI 标志**：
  - `--batch`：即使改动低于阈值也强制启用受控分批评审。
  - `--no-batch`：即使改动高于阈值也强制退回传统单次全量评审。
  - `--batch-reset`：启动前清空当前 worktree 的 `batch_coverage.json` 游标账本并重新从 `base_blob` 全量计算分批。
  - `--batch` 与 `--no-batch` 互斥，同时传入时报错返回退出码 `1`。

- **仓外游标账本 `<worktree_state_dir>/batch_coverage.json` 契约**：
  - 通过 `internal/statefs` 的 `RepoRoot.WriteFileAtomic` 原子写入与读取，位于 `<CR_HOME>/repos/<repo-slug>-<hash8>/worktrees/<wt-hash8>/batch_coverage.json`。
  - JSON 结构（严格 `snake_case`）：
    ```json
    {
      "schema_version": 1,
      "updated_at": "2026-12-23T05:00:00Z",
      "files": {
        "internal/statefs/statefs.go": {
          "base_blob": "<40-char-sha-or-empty>",
          "approved_blob": "<40-char-sha-or-empty>"
        }
      }
    }
    ```
  - 缺失或已删除文件统一使用空字符串 `""`（等价零 Blob 哨兵）表示。
  - **基准漂移自动失效（兼容 `git commit` / `git rebase`）**：每次计算未审集合前，逐文件比对当前解析出的 `base_blob(path)` 与账本记录：
    - 若 `entry.base_blob == current_base_blob` 且 `entry.approved_blob == current_blob`：视为**已审清（Clean）**，本轮跳过；
    - 若 `entry.base_blob == current_base_blob` 且 `entry.approved_blob != current_blob`：视为**有未审增量（Pending）**，其未审补丁恒为 `git diff entry.approved_blob -> current_blob`（新建文件以空树对比）；
    - 若 `entry.base_blob != current_base_blob`（上游 rebase 或切换 `--base`）：仅将该文件的 `base_blob` 与 `approved_blob` 重置为 `current_base_blob`，其余未受上游影响的文件继续复用历史进度。

- **内聚成组与自底向上依赖拓扑排批算法**：
  1. **构建不可拆分内聚单元（Cohesive Unit）**：按目录与文件名词干将源码文件与同目录配套测试文件绑定（例如 `foo.go` + `foo_test.go`、`foo.ts` + `foo.test.ts`/`foo.spec.ts`、`foo.py` + `test_foo.py`、`foo.rs` 单元），严禁把实现与配套单测拆进不同批次。
  2. **三层拓扑定序**：
     - **Tier 0（规范与规格基线）**：`GLOSSARY.md`、`CODING_STANDARDS.md`、`AGENTS.md`、`docs/adr/**`、`docs/specs/**` 等文档单元先行；
     - **Tier 1..K-1（源码包依赖 DAG）**：轻量级正则/词法扫描变更文件所在包的仓内导入边（覆盖 Go `import`、TS/JS 相对/别名 `import`、Python 相对导入、Rust `crate::`），对环依赖执行 Tarjan SCC 缩点后，按 `(in_degree DESC, out_degree ASC, dir ASC)` 确定性自底向上排列（高频被依赖的基础叶包如 `protocol`、`statefs`、`procgroup` 先于中层业务包）；无语言导入解析能力的包按目录深度与路径字典序稳定排序；
     - **Tier K（顶层入口与工程配置）**：`cmd/**`、`internal/cli/**` 以及仓库根目录构建/CI/配置文件（`Makefile`、`go.mod`、`go.sum`、`.golangci.yml`、`.github/workflows/**` 等），保证任意变更文件 100% 落入某一批次。
  3. **贪心装箱**：按拓扑序将内聚单元依次装入当前批次，直到加入下一单元会超出 `batch_max_files` 或 `batch_max_lines`（单个不可拆分单元自身超限时独占一批，不卡死循环）。

- **动态演进全局上下文、两阶段透镜分工与提示词信封**：
  - **三层动态全局上下文（每进入新批次实时刷新）**：
    1. **物理全仓视图与领域契约（`<cr_knowledge_pack>`）**：每次切换批次前重新捕获最新工作区 `TreeSHA` 并重新提取 `CanonicalDocs`、`LinterConfigs`、`TrustBoundary`、`SpecPaths`、`CommitLog` 与生效 **Precedent**，确保前序批次对文档、公共签名与判例的改动立即对后续批次生效。
    2. **`<cr_global_change_overview>`（注入各激活 Review Lens 与 Lead Reviewer，独立上限 `4 KiB`）**：
       - 基于最新快照与 `batch_coverage.json` 实时生成包/目录级变更鸟瞰图，每包一行记录进度状态、文件数与增删行数（如 `- [approved] internal/statefs (3 files, +120/-18)`，约 `75 B/包`，`4 KiB` 可完整列出约 `50` 个包）；状态枚举为 `approved`、`current_batch`、`pending`。
       - **超限结构化折叠（不暴力截尾）**：当全量包清单超过 `4 KiB`（超 `50` 个包的巨型仓库）时，完整保留 `current_batch` 及与其在仓内导入 DAG 中直接相邻的上下游包，其余无关的已审清/远端待审包按顶层目录折叠汇总为单行（如 `- [approved] internal/legacy/* (28 packages, 94 files)`），避免局部透镜将给 `pending` 批次准备的导出接口误判为死代码。
    3. **`<cr_prior_batches_digest>`（注入第 2..K 批及 `holistic_final` 的 Lead Reviewer，独立上限 `4 KiB`）**：
       - 切批重置 `ResumeToken` 丢弃前序原始长篇透镜报告与旧补丁的同时，仅按以下两级优先级滚动提炼前序批次定案摘要；**严格剔除已 `fixed` 的局部阻塞项**（修复结果已直接体现在最新 `TreeSHA` 中，`F-xxx` 编号由状态机维护，不浪费主审注意力）：
         - **第一优先级（设计共识继承，全量优先保留）**：`rebuttal_accepted`、`overruled` 与 `exempted` 条目（含 `ID`、文件路径、标题与 1 行采纳/裁决依据摘要，约 `200 B/条`）；后续批次遇到同类已定案设计模式时主审必须直接遵从，严禁重复判为 `blocking`；
         - **第二优先级（跨包建议去重索引）**：前序批次留存 `open` 状态的 `advisory` 单行签名（`ID + file + title`，约 `110 B/条`）；后续批次遇到跨包成对问题时直接去重跳过，不重复开单；若极端百批次场景超出 `4 KiB`，优先保留同顶层目录及最近批次条目并在 UTF-8 行边界安全裁剪。
  - **`phase: "package_batch"`（中间代码批次）**：
    - 激活 `standards`、`correctness`、`simplification`、`security`（命中敏感 Glob 时）与针对本批变更包的窄拓扑 `verification`；**暂缓 `spec`**（避免跨目录需求对齐误报）。
    - 在透镜 Prompt 的 `<cr_context>` 中追加 `<cr_batch_scope>` 与 `<cr_global_change_overview>`，列出本批目标文件集合、本批增量补丁 `round-<k>.batch.patch`（汇总每个目标文件的 `A(f) -> current_blob(f)`）以及当前批进度摘要；明确指示：① 仅对 `<cr_batch_scope>` 内的增量改动出具问题；② 依然可在完整只读 `TreeSHA` 工作区自由探查全仓上下游调用方（发现跨包破坏标记 `is_downstream_breakage: true`）；③ 不得因其他未审批次尚未轮到而报“功能缺失”。
  - **`phase: "holistic_final"`（全局收尾批次）**：
    - 仅在全量变更文件的当前 Blob 100% 追平 `approved_blob` 后自动触发一次（若无可用 `Spec` 源则照常记录 `spec_source_not_found` 告警并仅跑全局跨包 `verification`）。
    - 注入最新全量 `Net Diff`、`<cr_global_change_overview>` 与 `<cr_prior_batches_digest>`，聚焦审视**全局 `spec` 需求一致性**与**跨包集成测试/契约验证**（当 [Spec 11](../11-architecture-falsification-lens/spec.md) 落地后，同步纳入 `architecture` 透镜的跨包全局复核），确保没有因分批而遗漏整体需求缺口或跨包回归。

- **`SessionEnvelope.batch` 可选 JSON 契约（向后兼容）**：
  - 未启用分批模式时完全省略（`omitempty`），保持既有小 Diff 响应体零变化。
  - 启用分批模式时附带：
    ```json
    "batch": {
      "active": true,
      "phase": "package_batch",
      "batch_index": 2,
      "total_batches_estimated": 5,
      "batch_files": ["internal/doctor/doctor.go", "internal/doctor/doctor_test.go"],
      "approved_files": 18,
      "total_changed_files": 86,
      "remaining_files": 68
    }
    ```
  - `phase` 枚举值：`"package_batch"` | `"holistic_final"` | `"complete"`。

- **多轮推进、跨批游标更新与熔断不变量**：
  1. **本批启动快照**：记录进入当前批次时各文件的 `batch_start_blob[path]` 与本批目标文件集 `batch_file_set`。
  2. **跨批溢出分类（在 `cr reply` 验收本批 `blocking` 清零时执行）**：
     - 对本批内文件 `f ∈ batch_file_set`：一律将 `A(f)` 前移为 `current_blob(f)`；
     - 对本批开始前**已审清**（`batch_start_blob[f] == A(f)`）但本批修复顺手改动过（`current_blob(f) != A(f)`）的外部文件：
       - 若此类文件的新增/删除总行数 `<= batch_spillover_inline_max_lines`，由当轮 **Lead Reviewer** 在 `Round Delta Diff` 内确认无回归后直接将 `A(f)` 前移为 `current_blob(f)`（零额外补审批次）；
       - 若超过 `batch_spillover_inline_max_lines`，保持 `A(f)` 不变，使其仅凭增量 `A(f) -> current_blob(f)` 自动重入待审队列；
     - 对本批开始前**尚未审到**（`batch_start_blob[f] != A(f)`）的外部文件：保持 `A(f)` 不动，留待其所属批次完整审理（绝不因顺手碰过几行就提前盖章）。
  3. **自动续批与全局收敛**：
     - 每清零一个批次（`blocking_open == 0 && blocking_escalated == 0`），立即将更新后的 `batch_coverage.json` 原子落盘，重置 `Lead Reviewer` `ResumeToken` 与 `rounds_without_batch_advance = 0`，将历史 `advisory` 保留（ID 递增不复用），并**在同一命令调用内自动推进**至下一待审批次（若 `remaining_files == 0` 则自动进入 `holistic_final`）。
     - 若某批次产出 `>= 1` 条 `blocking` **Finding**，立即暂停返回 `exit 10`（`CHANGES_REQUESTED`）。
     - 若 `holistic_final` 阶段发现的 `blocking` 修复过程中改动了代码，修复提交时按同一 `batch_spillover_inline_max_lines` 规则判定：小改动内联验收收敛至 `APPROVED`（`exit 0`）；大范围跨包改动重新排入增补批次后再重跑 `holistic_final`。
     - **人工裁决防早退（`cr resolve` 与 `session.json` 向后兼容）**：`session.json` 同步持久化可选 `batch` 进度快照（缺少 `batch` 字段的旧版 `session.json` 向后兼容视为非分批会话，保障升级安全）。当分批会话在中间批次触发 `ESCALATED` 并经人类 `cr resolve`（`overrule` 或 `exempt`）清零当批未决阻塞项时，若仍有 `remaining_files > 0` 或尚未完成 `holistic_final`，`cr resolve` 仅前移并持久化当批 `batch_coverage.json` 游标、将会话置回 `ACTIVE`（退出码 `10`，标记 `pending_advance: true`）并提示继续执行 `cr reply`（该状态下允许空 `responses: []` 触发续批）或 `cr start`，**绝不提前将未审完的会话误判为 `APPROVED`（`exit 0`）**。
     - **推进超时作用域与心跳检查点**：`300s` 超时仅约束单次 `Runner` 子进程调用，不限制 `cr start` / `cr reply` 跨多个干净批次自动推进的总墙钟时长；每清零一批立即原子落盘 `batch_coverage.json` 并向 `stderr` 输出单行批次进度心跳（如 `[batch 2/5 approved; 68 files remaining]`），确保外层命令中断后重跑零丢进度。
  4. **单批防死循环计数**：分批模式下全局 `max_rounds`（默认 `12`）改为约束**单批次未推进轮数 `rounds_without_batch_advance`**（每成功清零推进一个批次即归零），避免一个包含 8 个批次的大重构因为正常分批收敛总轮数达 12 轮就被误触发 **Escalation**。单条 **Finding** 的抗辩驳回（`2` 次）与修复停滞（`3` 次）熔断器保持不变。
  5. **账本损坏 Fail-Safe 降级与批次可诊断性**：若 `batch_coverage.json` JSON 损坏或 `schema_version` 不匹配，不引入复杂 WAL 恢复状态机，而是发出 `corrupt_batch_coverage` 非阻塞告警并安全重置回 `base_blob` 全量计算（必要时可提示 `--batch-reset`）；任一批次激活透镜全败时，报错信息必须标明 `batch <k>/<N>` 及各失败透镜的具体根因摘要。

## Testing Decisions

- **好测试的核心判准**：
  - 全部默认测试 100% 离线、零真实大模型调用，通过顶层 `cli.Execute` + 真实临时 Git 仓库 + 隔离临时 `CR_HOME` + 确定性 `Runner` 替身验证外部可观测输出、退出码、账本游标终态与被审仓库物理零写入。
- **核心覆盖场景**：
  1. **自动触发与显式标志**：低于阈值保持单次模式（无 `batch` 字段）；超过 `batch_max_files` 或 `batch_max_lines` 自动进入分批模式；`--batch` / `--no-batch` 覆盖及互斥返回退出码 `1`。
  2. **100% 完备覆盖与拓扑定序**：构造含 `docs/`、底层包 `internal/protocol`、中层包、顶层 `internal/cli`、配套 `*_test.go` 与根目录 `Makefile`/`go.mod` 的仓库变更，断言所有分批并集精确等于全量变更集合、`foo.go` 与 `foo_test.go` 同批、`internal/protocol` 先于 `internal/cli`、无孤儿文件。
  3. **自动推进与 `holistic_final` 守门**：干净批次自动连续推进并最终执行一次 `holistic_final` 后返回 `exit 0`；中间批次含 `blocking` 时精确停在 `exit 10`，且在 `remaining_files > 0` 或 `holistic_final` 未通过前绝不返回 `exit 0`。
  4. **跨批联动与游标不回退验证**：
     - 小改动溢出（`<= 200` 行）：第 2 批 `cr reply` 联动修改第 1 批已审文件与第 3 批未审文件，断言第 1 批文件游标内联前移且不重跑第 1 批，而第 3 批文件仍保留在未审队列；
     - 大改动溢出（`> 200` 行）：第 2 批 `cr reply` 大幅改写第 1 批已审文件，断言该文件仅以 `A(f) -> current_blob(f)` 增量重新入队，补丁中不包含已审过的 `base -> A(f)` 历史行；
     - 会话外手动编辑与上游 `base_blob` 变更：验证仅变动文件按增量或重置重新入队。
  5. **断点续审与 `--batch-reset`**：中止后再次 `cr start` 跳过已盖章文件；`--batch-reset` 清空账本从头分批；全程验证 `ResumeToken` 在切批时重置、`rounds_without_batch_advance` 按批重置。
  6. **动态全局上下文与独立 `4 KiB` 折叠验证**：校验 `<cr_global_change_overview>` 随批次推进实时切换 `approved / current_batch / pending` 状态，且超过 `4 KiB` 时保留 `current_batch` 与直接依赖邻居包、将无关远端包按顶层目录折叠汇总；校验 `<cr_prior_batches_digest>` 剔除已 `fixed` 的阻塞项、优先完整保留 `rebuttal_accepted` / `overruled` / `exempted` 共识并附带前序 `open` `advisory` 单行去重索引（严格控制在独立 `4 KiB` 上限内）。
  7. **零写仓验证**：断言 `batch_coverage.json` 仅写入 `CR_HOME`，被审仓库字节哈希与 `.git/index` / `HEAD` 分毫不差。

## Out of Scope

- 单次 `cr start` 内并发运行多片 LLM 分片后再做多级 LLM Map-Reduce 汇总（本规格选择复杂度更低、且同时解决外层 **Author Agent** 上下文压力的串行推进单会话方案）。
- 自动在业务仓库提交或维护 `.review/` 覆盖记录（严格遵守 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)）。
- 对跨语言（如 Go 调用 gRPC / HTTP 契约另一端的 TypeScript 客户端）构建全语义类型解析器（依赖排序仅做轻量仓内导入图，跨语言契约由全仓只读视图与 `holistic_final` 兜底）。

## Further Notes

- 实施本规格时，需同步将 `session.batch_*`、`batch_coverage.json` 与 `SessionEnvelope.batch` 登记至 [docs/protocol-and-config-schema.md](../../protocol-and-config-schema.md)，并在 [internal/cli/cmd_guide.go](../../../internal/cli/cmd_guide.go) 补充可选 `batch` 元数据说明。
- 默认阈值（`batch_max_files: 20`、`batch_max_lines: 2500`、`batch_spillover_inline_max_lines: 200`）基于本次 Phase 2 实机狗粮数据校准：17 文件 / 706 行切片下全部 5 路激活透镜均可在 `57～91s` 内无超时完成深度审查，而 108 文件 / 13,229 行大 Diff 会触发 3 路透镜超时。

## Design Self-Grilling Receipt（四平面自证伪回执）

- **[P1 概念与边界]**：否决手动 `--paths` Glob（漏根文件与修复溢出），收敛为仓外单一 `batch_coverage.json` 文件级游标 + `SessionEnvelope.batch` 可选字段，不改动 `/cr` 薄 Stub 协议。
- **[P2 不变量与状态演进]**：封堵 3 处逃逸反例——① 跨批修改不再退回 `base_ref`，仅按 `A(f) -> current_blob(f)` 前移或增量重排；② 切批重置 `ResumeToken` 时通过 `<cr_prior_batches_digest>` 保留已定案共识与跨包去重索引；③ 中间批次 `cr resolve` 遇 `remaining_files > 0` 禁返回 `APPROVED`（置 `pending_advance: true` 回到 `ACTIVE`），`session.json` 缺 `batch` 字段向后兼容。
- **[P3 规模算账与最坏退化]**：`<cr_global_change_overview>`（约 `75 B/包`）与 `<cr_prior_batches_digest>`（剔除已 `fixed` 项，约 `110～200 B/条`）各设独立 `4 KiB` 预算并按依赖邻居目录结构化折叠；大改动溢出超 `200` 行转增补批，避免 $O(N^2)$ 雪崩重审；按批重置 `rounds_without_batch_advance` 并输出 `stderr` 心跳。
- **[P4 故障隔离与可诊断性]**：依净复杂度收益原则，账本损坏采用 `corrupt_batch_coverage` 告警 + 回退 `base_blob` Fail-Safe（不叠 WAL 复杂度）；批次全败错误信息携带 `batch <k>/<N>` 与根因摘要。
- **已免疫显式权衡（Fixed Point）**：选择**串行推进单会话**而非单次 `cr start` 并发多片 Map-Reduce（见 `Out of Scope`），以接受百文件场景更长的总交互时长换取外层 **Author Agent** 恒定小上下文与实现极简。
