# 10: 基于文件级 Blob 游标与依赖拓扑排序的大 Diff 受控分批评审

**Status:** superseded by [Spec 18](../18-wave-sharded-execution-and-token-latency-optimization/spec.md)

> **演进说明（已废止）**：`--batch` / `--no-batch` / `--batch-reset`、`batch_max_*` 配置键、`batch_coverage.json` 与 `Stop-Per-Batch` 串行分批状态机已由 Spec 18 的 `Wave Sweep` + 无状态 Lead Reviewer（[ADR-0009](../../adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md)）取代；当前代码与协议不再支持这些标志与键。

## Problem Statement

在里程碑合入或大型重构场景（例如 `100+` 文件、`10,000+` 行变更）下，单次全量 `cr start` 会同时击穿评审引擎与外层调用方的上下文边界，且朴素的手写路径分批存在明显漏审风险：

1. **Review Lens 注意力稀释与部分超时**：即便通过只读补丁挂载与 `<cr_diff_manifest>` 规避了 `stdin` 爆仓，在单透镜 `<= 5` 轮工具读取与 `300s` 超时预算内一次性审视上百个文件仍会引发重推理透镜超时降级或草率略过边缘文件。
2. **外层 Author Agent 上下文腐化**：一次性向 **Author Agent** 倾倒横跨数十个模块的 20～30 条 **Finding**，迫使其在单一会话上下文内反复读取与改写大量不相关包，容易出现“顾头不顾尾”、改 A 坏 B 或单轮执行超时。
3. **朴素 `--paths <glob>` 的漏审与割裂漏洞**：由人工或外层智能体手写路径过滤存在三处隐患：① 漏掉根目录零散文件（如 `Makefile`、`go.mod`、CI 配置）；② 修第 2 批时顺手改动了第 1 批已通过的文件（跨批修复逃逸）；③ 局部视角下 `spec` 透镜误报“规格要求的其他目录尚未实现”或漏审跨包契约。
4. **跨批联动修改引发雪崩重审**：若覆盖账本只存简单的“已审/未审”布尔值，一旦某一批修改了底层公共签名并联动改动全仓 60 个已审文件（各改 2 行），朴素失效策略会把全部 60 个文件打回 `base_ref` 推倒重审已审过的数千行代码。

## Solution

在既有 `cr start` / `cr reply` 单会话协议内引入**受控分批评审（Tracked Batch Review）**，并以仓外 `~/.cr/`（`CR_HOME`）下的**文件级已审 Blob 游标账本 `batch_coverage.json`** 驱动 100% 零遗漏增量收敛（严格遵守 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md) 零写仓不变量）：

- **单会话透明状态机（兼容既有 `/cr` 薄 Stub 与 CI 门禁）**：启用谓词为 `--batch` 为真，或未传 `--no-batch` 且 `total_changed_files > 0`（空 Diff 仍走 `emptyDiffEnvelope`）并满足以下任一条件：① 未审增量超过阈值（默认 `> 20` 个文件或 `> 1,200` 行）；② 当前 worktree 已存在可解析的 `batch_coverage.json` 且至少包含 1 条匹配当前 `base_blob` 的已审清记录（含 `remaining_files == 0 && !holistic_final_done`），防止断点续审或全绿后小改退回单次模式。支持 `--batch` / `--no-batch` / `--batch-reset` 显式覆盖。零阻塞批次自动前进至下一批；任意批次出现 `>= 1` 条 `blocking` **Finding** 立即以退出码 `10`（`CHANGES_REQUESTED`）暂停，始终复用同一 `session_id`。**当且仅当**全量变更文件的当前 Blob 100% 追平已审游标且最终全局 `spec` + 跨包 `verification` 收尾通过时，才返回退出码 `0`（`APPROVED`），完全不破坏 [ADR-0006](../../adr/0006-go-static-binary-with-decoupled-skill-stub.md) 的薄 Stub 契约。
- **内聚成组与自底向上依赖拓扑排批**：保持生产文件与同目录配套测试文件（如 `foo.go` 与 `foo_test.go`）绑定在同一批次，根目录构建/配置文件集中归组确保零孤儿文件；通过无数量截断的轻量级仓内依赖扫描与 **Kahn 拓扑剥离**（对 Tarjan 缩点后的 SCC DAG 先出队未决依赖 `remaining_out_degree == 0` 的叶节点）将批次按**规范与规格文档 → 底层叶包 → 中层业务包 → 顶层入口/构建配置**严格自底向上排序，从源头减少后续批次反向修改基础契约。
- **文件级单调前移游标 `A(path)` 与有界传递推进**：账本为每个变更路径维护初始等于 `base_blob` 的已审游标 `A(path)`（永不回退至 `base_ref`），未审改动恒定义为 `git diff A(f) -> current_blob(f)`。当 `cr reply` 验收清零当前批次时，若本批多轮修复过程中累计联动修改了**此前已审完**的文件（满足 `batch_start_blob[f] == A(f)` 且 `current_blob(f) != A(f)`），按**整批累计溢出区间 `batch_start_blob[f] -> current_blob(f)`** 计算所有跨批已审文件的**总**增删行数：若 `<= 200`（可配置），由当轮 **Lead Reviewer** 在该跨批整段 Diff（`batch_start_blob[f] -> current_blob(f)`）内一并核验通过后直接原地前移 `A(f)`，无需额外补审；超过 `200` 行的全仓重度联动则保留旧游标 `A(f)`，仅将新增增量 `A(f) -> current_blob(f)` 排队进下一增量批次，**绝不重审此前已审内容**。
- **每批独立 `Lead Reviewer` 会话、动态演进全局上下文与两阶段透镜分工**：每切换一个批次即同时原子落盘 `batch_coverage.json` 与 `session.json` 检查点、刷新最新全仓快照 `TreeSHA` 与 `<cr_knowledge_pack>`、重置 `Lead Reviewer` 的 `ResumeToken`（丢弃数十 KB 的历史原始透镜报告以保持单批恒定 $O(1)$ 上下文），并随批次滚动携带两个各自独立封顶 `4 KiB` 的轻量全局上下文区块（`<cr_global_change_overview>` 与 `<cr_prior_batches_digest>`），确保后续批次既不丢失全局视野，也能在断点续审后继承已定案的 **Rebuttal** 共识并对跨包 `advisory` **Finding** 去重；同时按批次清零重置无进展轮次计数。中间分批（`phase: "package_batch"`）在完整只读仓库视图下运行 `standards`、`correctness`、`simplification`、`security`、按结构信号激活的 `architecture` 与窄拓扑 `verification`（暂缓 `spec`）；全部文件游标清零后统一执行一次 `phase: "holistic_final"` 全局 `spec` 对齐、`architecture` 全局复核与跨包 `verification`（必选终检透镜 Fail-Closed，防止部分超时静默假绿）。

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
  - `session.batch_max_lines`：默认 `1200`（必须 `>= 1`）。未审增量增删总行数超过该阈值时自动进入分批模式（按统一补丁 `45～70 B/行` 算，`1200` 行约 `54～84 KiB`，落在实测无超时区间与 `Lead Reviewer` 的 `maxInlineDiffBytes = 64 KiB` 上限附近；单批若仍超 `64 KiB` 则通过 `snapshot_patch_path` 按需读取，避免静默截断过半）。
  - `session.batch_spillover_inline_max_lines`：默认 `200`（必须 `>= 0`；设为 `0` 表示任何跨批联动修改都必须单独排队补审）。约束当前批次清零验收时，**所有**跨批已审外部文件（`batch_start_blob[f] == A(f)`）在整批区间 `batch_start_blob[f] -> current_blob(f)` 内的**累计**溢出增删行数；不超过此阈值时允许当轮内联前移游标（按 `~200` 行覆盖典型跨包签名适配，例如 5～10 个调用点文件各改 10～20 行，超出则转为增量补审批次）。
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
      "last_session_id": "sess_20261223_01",
      "holistic_final_done": false,
      "files": {
        "internal/statefs/<source-file>": {
          "base_blob": "<40-char-sha-or-empty>",
          "approved_blob": "<40-char-sha-or-empty>"
        }
      },
      "prior_digest_items": [
        {
          "session_id": "sess_20261223_01",
          "finding_id": "F-003",
          "tier": 0,
          "is_leaf": false,
          "status": "rebuttal_accepted",
          "file": "docs/adr/0001-base.md",
          "title": "保留单写者串行落盘",
          "rationale": "符合 ADR-0001 吞吐包络"
        }
      ]
    }
    ```
  - 缺失或已删除文件统一使用空字符串 `""`（等价零 Blob 哨兵）表示。
  - **跨会话共识续接（消除断点续审失忆与 ID 撞号）**：`prior_digest_items` 随每批检查点原子落盘（仅保存精简后的 `rebuttal_accepted` / `overruled` / `exempted` 共识与 `open` `advisory` 单行签名，严格剔除已 `fixed` 阻塞项），并以 **`(session_id, finding_id)`** 作为唯一去重键（因新开会话的 `assignRound1Findings` 从 `F-001` 重新编号；渲染 `<cr_prior_batches_digest>` 且跨多会话时携带 `session_id` 前缀限定），使任意中断、崩溃或 `cr resolve` 后新启动的 `cr start` 仍能无冲突重建 `<cr_prior_batches_digest>`；执行 `--batch-reset` 时一并清空 `prior_digest_items` 与 `holistic_final_done`。
  - **基准漂移与 `git gc` 缺失 Blob 降级**：每次计算未审集合前，逐文件比对当前解析出的 `base_blob(path)` 与账本记录，并校验 `approved_blob` 对象仍存在于本地 Git 对象库：
    - 若 `entry.base_blob == current_base_blob` 且 `entry.approved_blob == current_blob`：视为**已审清（Clean）**，本轮跳过；
    - 若 `entry.base_blob == current_base_blob` 且 `entry.approved_blob != current_blob`（且对象存在）：视为**有未审增量（Pending）**，其未审补丁按**兼容 Git 对象类型与标准仓内相对路径头**生成——优先按本批文件构建临时虚拟树并复用 `snapshot.DiffTrees`，或对新建/删除文件以 **Git 空 Blob（`e69de29bb2d1d6434b8b29ae775ad8c2e48c5391`）**做 Blob 对比并将 unified diff 头（`diff --git`、`---`、`+++`）重写为规范化仓内相对路径（新增 `--- /dev/null`、删除 `+++ /dev/null`），**严禁**混用空树与 Blob 对象或输出 `a/<sha> b/<sha>` 头导致 `BuildDiffManifest` / `RangesForFile` 失配；
    - 若 `entry.base_blob != current_base_blob`（上游 rebase 或切换 `--base`）或 `entry.approved_blob` 已被 `git gc --prune` 清理（对象缺失）：不抛出 `exit 1` 硬失败，发出 `missing_approved_blob`（对象缺失时）非阻塞告警并仅将该文件的 `base_blob` 与 `approved_blob` 重置为 `current_base_blob`，其余未受影响文件继续复用历史进度。
  - **统一重置 `holistic_final_done`**：无论因新改动、`Pending` 增量、跨批大溢出重排、`base_blob` 漂移还是 `missing_approved_blob` 重置，**只要存在任意文件被判为 `Pending` 或调度了任何 `package_batch` / 增补批次**，立即将 `holistic_final_done` 置回 `false`，确保任何通过后的新改动都不会绕过最终全局复核。

- **内聚成组与自底向上依赖拓扑排批算法**：
  1. **构建不可拆分内聚单元（Cohesive Unit）**：按目录与文件名词干将源码文件与同目录配套测试文件绑定（例如 `foo.go` + `foo_test.go`、`foo.ts` + `foo.test.ts`/`foo.spec.ts`、`foo.py` + `test_foo.py`、`foo.rs` 单元），严禁把实现与配套单测拆进不同批次。
  2. **三层拓扑定序**：
     - **Tier 0（规范与规格基线）**：`GLOSSARY.md`、`CODING_STANDARDS.md`、`AGENTS.md`、`docs/adr/**`、`docs/specs/**` 等文档单元先行；
     - **Tier 1..K-1（源码包依赖 DAG）**：新增**无数量截断**的轻量级仓内导入扫描器（**不得**直接复用 `internal/reviewer` 包中带 `archMaxImportPackageDirs = 20` 截断的 `ExtractPackageImportSummary`，覆盖 Go `import`、TS/JS 相对/别名 `import`、Python 相对导入、Rust `crate::`），对环依赖执行 Tarjan SCC 缩点后，在缩点 DAG 上执行 **Kahn 自底向上拓扑剥离**（每轮仅从**未决出度 `remaining_out_degree == 0`** 的就绪依赖叶节点出队；仅在同一就绪队列内部以 `(in_degree DESC, dir ASC)` 作为决胜排序，严禁跨未就绪节点直接按 `in_degree DESC` 排序），确保对任意非环依赖边 `A -> B` 恒满足 `batch_index(B) <= batch_index(A)`；无语言导入解析能力的包按目录深度与路径字典序稳定排序；
     - **Tier K（顶层入口与工程配置）**：`cmd/**`、`internal/cli/**` 以及仓库根目录构建/CI/配置文件（`Makefile`、`go.mod`、`go.sum`、`.golangci.yml`、`.github/workflows/**` 等），保证任意变更文件 100% 落入某一批次。
  3. **贪心装箱**：按拓扑序将内聚单元依次装入当前批次，直到加入下一单元会超出 `batch_max_files` 或 `batch_max_lines`（单个不可拆分单元自身超限时独占一批，不卡死循环）。

- **动态演进全局上下文、两阶段透镜分工与提示词信封**：
  - **三层动态全局上下文（每进入新批次实时刷新）**：
    1. **物理全仓视图与领域契约（`<cr_knowledge_pack>`）**：每次切换批次前重新捕获最新工作区 `TreeSHA` 并重新提取 `CanonicalDocs`、`LinterConfigs`、`TrustBoundary`、`SpecPaths`、`CommitLog` 与生效 **Precedent**，确保前序批次对文档、公共签名与判例的改动立即对后续批次生效。
    2. **`<cr_global_change_overview>`（注入各激活 Review Lens 与 Lead Reviewer，独立上限 `4 KiB`）**：
       - 基于最新快照与 `batch_coverage.json` 实时生成包/目录级变更鸟瞰图，每包一行记录进度状态、文件数与增删行数（如 `- [approved] internal/statefs (3 files, +120/-18)`，约 `75 B/包`，`4 KiB` 可完整列出约 `50` 个包）；状态枚举为 `approved`、`current_batch`、`pending`。
       - **超限结构化折叠（不暴力截尾）**：当全量包清单超过 `4 KiB`（超 `50` 个包的巨型仓库）时，完整保留 `current_batch` 及与其在仓内导入 DAG 中直接相邻的上下游包，其余无关的已审清/远端待审包按顶层目录折叠汇总为单行（如 `- [approved] internal/legacy/* (28 packages, 94 files)`），避免局部透镜将给 `pending` 批次准备的导出接口误判为死代码。
    3. **`<cr_prior_batches_digest>`（注入第 2..K 批及 `holistic_final` 的 Lead Reviewer，独立上限 `4 KiB` 且预留子预算）**：
       - 切批重置 `ResumeToken` 丢弃前序原始长篇透镜报告与旧补丁的同时，直接从 `batch_coverage.json.prior_digest_items` 滚动提炼前序批次定案摘要；**严格剔除已 `fixed` 的局部阻塞项**（修复结果已直接体现在最新 `TreeSHA` 中，`F-xxx` 编号由状态机维护，不浪费主审注意力），并按明确子预算切分总上限 `4,096 B`（防止第一优先级饿死去重索引）：
         - **第一优先级（设计共识继承，子预算上限 `2,800 B`）**：`rebuttal_accepted`、`overruled` 与 `exempted` 条目（单条 `rationale` 字符数封顶约 `60` 汉字 / `180 B`，整条含 `session_id/ID + file + title + rationale` 控制在 `<= 320 B` UTF-8 预算内）；淘汰优先级从先到后严格为：普通业务包（`tier > 0 && !is_leaf`）最老项 → `is_leaf == true` 最老项 → `tier == 0` 最老项（超限时保留末行省略计数摘要 `... (N older rulings omitted)`）；后续批次遇到同类已定案设计模式时主审必须直接遵从，严禁重复判为 `blocking`；
         - **第二优先级（跨包建议去重索引，保底预留 `1,024 B` + 第一优先级未用余量）**：前序批次留存 `open` 状态的 `advisory` 单行签名（`session_id/ID + file + title`，单条控制 `<= 160 B` UTF-8）；后续批次遇到跨包成对问题时直接去重跳过，不重复开单；若超出子预算，优先保留同顶层目录及最近批次条目并在 **UTF-8 字符及行边界**安全裁剪（严禁劈断多字节字符），末尾附 `... (M older advisories omitted)`。
         - XML 容器标签与段头约占 `~120 B`，总计恒 `<= 4,096 B`。
  - **补丁与请求接口扩展契约（消除 `round-1.patch` 硬编码）**：
    - `session.WritePatch` 扩展支持按阶段写出 `round-<k>.batch.patch`（`package_batch` 增量补丁）与 `round-<k>.spillover.patch`（跨批溢出整段补丁）；
    - `protocol.Round1Request` 新增可选 `PatchPath string`（`reviewer.prepareRound1` 在 `req.PatchPath` 非空时优先使用该路径，否则回退默认 `round-1.patch`）与可选 `Round int`（`<= 0` 时默认 `1`；`StartRound1` 内所有遥测写入均使用该有效轮次，防止多批事件全部坍缩为 `round=1`）；
    - `protocol.ReplyRoundRequest` 新增可选 `PatchPath string`、`SpilloverDiff string` 与 `SpilloverPatchPath string`（`BuildLeadRound2Prompt` 复用 Round 1 的 `snapshot_patch_path` 渲染逻辑，避免大改动第 2..N 轮被 `64 KiB` `<net_diff>` 截断丢失全局上下文）；
    - `assignRound1Findings` 扩展为接受起始序号 `startSeq`（切批时传入 `state.NextFindingSeq` 并追加而非覆盖 `state.Findings`，防止 `F-001` 撞号与 `indexFindings` 静默覆盖）；`state.Round` 在整个会话内单调递增（不得切批归 `1`，防止 `WritePatch` 覆盖前批 `round-<k>.batch.patch`），与按批归零的 `rounds_without_batch_advance` 严格正交。
  - **`phase: "package_batch"`（中间代码批次）**：
    - 激活 `standards`、`correctness`、`simplification`、`security`（命中敏感 Glob 时）、`architecture`（当本批文件命中 Spec 11 四信号时激活，与已落地的 [Spec 11](../11-architecture-falsification-lens/spec.md) 契约一致）与针对本批变更包的窄拓扑 `verification`；**暂缓 `spec`**（避免跨目录需求对齐误报）。
    - 在透镜 Prompt 的 `<cr_context>` 中追加 `<cr_batch_scope>` 与 `<cr_global_change_overview>`，列出本批目标文件集合、本批增量补丁 `round-<k>.batch.patch`（汇总每个目标文件的 `A(f) -> current_blob(f)`）以及当前批进度摘要；明确指示：① 仅对 `<cr_batch_scope>` 内的增量改动出具问题；② 依然可在完整只读 `TreeSHA` 工作区自由探查全仓上下游调用方（发现跨包破坏时直接锚定于 `<cr_batch_scope>` 内破坏契约的变更行并在 `evidence` 中列明受影响调用方，**无需**改动 `LeadRound1JSONSchema` 新增字段）；③ 不得因其他未审批次尚未轮到而报“功能缺失”。
  - **`phase: "holistic_final"`（全局收尾批次）**：
    - 仅在全量变更文件的当前 Blob 100% 追平 `approved_blob` **且** `holistic_final_done == false` 时自动触发一次（若无可用 `Spec` 源则照常记录 `spec_source_not_found` 告警，仅执行 `architecture` + 跨包 `verification`）；当 `remaining_files == 0 && holistic_final_done == false` 时，`cr start` **严禁**被 `emptyDiffEnvelope` 短路返回 `APPROVED`。
    - **按需引用取代全量内联灌入（规避 `64 KiB` 截断与超时）**：向 `spec`、`architecture`、`verification` 及 `Lead Reviewer`（同步在 `LeadRound1PromptInput` / `BuildLeadRound1Prompt` 中新增并渲染 `snapshot_patch_path` 字段，供超 `64 KiB` 批次与 `holistic_final` 按需读取 `round-<k>.batch.patch` 或全量补丁）注入 `<cr_global_change_overview>`、`<cr_diff_manifest>`、`<cr_prior_batches_digest>` 与 `snapshot_patch_path`（以及必要的规格/契约摘要 hunk），**不得**在 Lead Reviewer 中将 `100+` 文件全量 `Net Diff` 硬塞入 `64 KiB` 的 `<net_diff>` 内联窗口。
    - **必选终检透镜 Fail-Closed 守门**：`holistic_final` 阶段中，已激活的 `spec`（存在有效 `Spec` 源时）与 `architecture` 属于**必选终检透镜**——若任一必选透镜超时或失败（即便其他透镜成功），`cr` 必须 **Fail-Closed 返回 `exit 1`**（保留已原子落盘的 `batch_coverage.json` 与 `session.json` 检查点），**严禁**降级为 warning 后静默返回 `APPROVED (exit 0)`。

- **`SessionEnvelope.batch` 与持久化 `session.json` 批次状态契约（向后兼容）**：
  - 未启用分批模式时完全省略（`omitempty`），保持既有小 Diff 响应体零变化；缺少 `batch` 字段的旧版 `session.json` 向后兼容视为非分批会话。
  - 启用分批模式时 `SessionEnvelope.batch` 附带：
    ```json
    "batch": {
      "active": true,
      "phase": "package_batch",
      "batch_index": 2,
      "total_batches_estimated": 5,
      "batch_files": ["internal/doctor/<source-file>", "internal/doctor/<test-file>"],
      "approved_files": 18,
      "total_changed_files": 86,
      "remaining_files": 68,
      "pending_advance": false,
      "rounds_without_batch_advance": 0,
      "holistic_final_done": false
    }
    ```
  - `session.json` 除上述字段外同步持久化内部映射 `batch_start_blob: map[string]string`，用于在 `cr reply` 时准确判定跨批溢出归属。
  - `phase` 枚举值：`"package_batch"` | `"holistic_final"` | `"complete"`。

- **多轮推进、跨批游标更新与熔断不变量**：
  1. **本批启动快照**：记录进入当前批次时各文件的 `batch_start_blob[path]` 与本批目标文件集 `batch_file_set`，并原子写入 `session.json`。
  2. **跨批溢出分类（在 `cr reply` 验收本批 `blocking` 清零时执行）**：
     - 对本批内文件 `f ∈ batch_file_set`：一律将 `A(f)` 前移为 `current_blob(f)`；
     - 对本批开始前**已审清**（`batch_start_blob[f] == A(f)`）但本批多轮修复累计改动过（`current_blob(f) != A(f)`）的外部文件：
       - **按整批累计区间 `batch_start_blob[f] -> current_blob(f)` 判定与核验**（严禁仅看最后一次 `cr reply` 的单轮 `Round Delta Diff`）：若所有此类文件在 `batch_start_blob[f] -> current_blob(f)` 上的累计增删总行数 `<= batch_spillover_inline_max_lines`，将这段完整跨批 Diff 通过专属 `<spillover_diff>`（`ReplyRoundRequest.SpilloverDiff` / `SpilloverPatchPath`）交给当轮 **Lead Reviewer**；同步更新 `BuildLeadRound2Prompt` Rule 5 允许对 `<spillover_diff>` 变更行出具问题，并让 `applyDeltaNewFindings` 在 **`deltaDiff ∪ spilloverDiff`** 的行号并集上执行 `Delta Scope Lock` 校验（严禁被 `GuardrailDeltaScopeLockFiltered` 静默丢弃），确认无回归后才将 `A(f)` 前移为 `current_blob(f)`（零额外补审批次）；
       - 若累计总行数超过 `batch_spillover_inline_max_lines`，保持这些文件的 `A(f)` 不变，使其仅凭增量 `A(f) -> current_blob(f)` 自动重入待审队列；
     - 对本批开始前**尚未审到**（`batch_start_blob[f] != A(f)`）的外部文件：保持 `A(f)` 不动，留待其所属批次完整审理（绝不因顺手碰过几行就提前盖章）。
     - **旁路 `heavy_rewrite_ratio` 全量扫尾**：分批模式下**显式禁用** [internal/session](../../../internal/session) 的 `reply` 逻辑中的 `maybeRunHeavyRewriteSweep`（避免跨批累计修复行触发 `IsFinalCheck: true` 关闭 `Delta Scope Lock` 而泄漏未审批次发现或误置 `FinalCheckDone = true`）；重度改写统一由 `batch_spillover_inline_max_lines` + `holistic_final` 闭环保障。
  3. **自动续批、双账本原子检查点与全局收敛**：
     - 每清零一个批次（`blocking_open == 0 && blocking_escalated == 0`），立即按顺序原子落盘 `batch_coverage.json`（含更新后的游标与 `prior_digest_items`）**以及** `session.json`（中间检查点显式固定为 `session_status: "ACTIVE"`、`exit_code: 10`、`pending_advance: true`，并写入重置后的 `ResumeToken`、`rounds_without_batch_advance = 0` 与最新 `batch_start_blob`），保留历史 `advisory`（ID 递增不复用），随后再自动推进至下一待审批次（若 `remaining_files == 0` 且 `holistic_final_done == false` 则自动进入 `holistic_final`；**仅在 `holistic_final` 通过并置 `holistic_final_done = true` 后**，才将状态切换为 `APPROVED / exit 0` 并双写检查点）。
     - **`Start` 失败保留检查点**：一旦当前会话已成功落盘 `>= 1` 个批次检查点，`session.Start` 出错退出时**严禁** `RemoveAll(sessRel)` 删除会话目录，确保 `session.json` 与 `batch_coverage.json` 始终一致可续。
     - 若某批次产出 `>= 1` 条 `blocking` **Finding**，立即原子保存双账本并暂停返回 `exit 10`（`CHANGES_REQUESTED`）。
     - 若 `holistic_final` 阶段发现的 `blocking` 修复过程中改动了代码，修复提交时按同一累计 `batch_spillover_inline_max_lines` 规则判定：小改动内联验收后将 `holistic_final_done = true` 收敛至 `APPROVED`（`exit 0`）；大范围跨包改动重新排入增补批次（保持 `holistic_final_done = false`）后再重跑 `holistic_final`。
     - **人工裁决防早退（`cr resolve` 严格基于 `state.TreeSHA`）**：当分批会话在中间批次触发 `ESCALATED` 并经人类 `cr resolve`（`overrule` 或 `exempt`）清零当批未决阻塞项时：
       - 若为 **`package_batch`** 且仍有 `remaining_files > 0` 或 `holistic_final_done == false`：`cr resolve` 不捕获新工作区快照、不做跨批溢出检查，仅将当批 `batch_files` 在 `state.TreeSHA` 下的对应 Blob 前移写入 `batch_coverage.json`（同步将人类裁决写入 `prior_digest_items`），将 `session.json` 置回 `ACTIVE`（退出码 `10`，置 `pending_advance: true`），并提示继续执行 `echo '{"responses":[]}' | cr reply <session-id> --input - --json`（保持 `parseReplyArgs` 既有 `--input <file|->` 必填契约，无需特判放宽）或重跑 `cr start`（因 `prior_digest_items` 已落盘，零失忆）；
       - 若为 **`holistic_final`** 且人类裁决清零了最后一条阻塞项：`cr resolve` 同样将本次 `overruled` / `exempted` 人类裁决写入 `batch_coverage.json.prior_digest_items`（按 `(session_id, finding_id)` 去重），保持 `ACTIVE`（`exit 10`, `pending_advance: true`）并提示执行 `echo '{"responses":[]}' | cr reply <session-id> --input - --json`；后续 `cr reply`（`pending_advance == true && len(responses) == 0`，不依赖 `len(preflight.eligible) > 0` 守门）仅当 **`batch_coverage.json` 全量文件均满足 `approved_blob == current_blob`** 时，才直接置 `holistic_final_done = true` 并返回 `APPROVED (exit 0)`（不重跑 `holistic_final`）；若存在任意 `approved_blob != current_blob`（无论行数是否 `<= 200`），一律直接将该未验收集合排入增补 `package_batch` 并在清零后重跑 `holistic_final`，杜绝空响应绕过核验假绿。
       - **绝不**在 `remaining_files > 0` 或 `holistic_final_done == false` 时由 `cr resolve` 直接返回 `APPROVED (exit 0)`。
     - **推进超时作用域与心跳检查点**：单次调用超时（常规透镜默认 `300s`、`architecture` 透镜与 **Lead Reviewer** 默认 `600s`）仅约束单次 `Runner` 子进程调用，不限制 `cr start` / `cr reply` 跨多个干净批次自动推进的总墙钟时长；每清零一批立即原子双写检查点并向 `stderr` 输出单行批次进度心跳（如 `[batch 2/5 approved; 68 files remaining]`），确保外层命令中断后重跑零丢进度。
  4. **单批防死循环计数**：分批模式下全局 `max_rounds`（默认 `12`）改为约束**单批次未推进轮数 `rounds_without_batch_advance`**（每成功清零推进一个批次即归零），避免一个包含 8 个批次的大重构因为正常分批收敛总轮数达 12 轮就被误触发 **Escalation**。单条 **Finding** 的抗辩驳回（`2` 次）与修复停滞（`3` 次）熔断器保持不变。
  5. **账本损坏与对象缺失 Fail-Safe 降级及批次可诊断性**：若 `batch_coverage.json` JSON 损坏或 `schema_version` 不匹配，不引入复杂 WAL 恢复状态机，而是发出 `corrupt_batch_coverage` 非阻塞告警并安全重置回 `base_blob` 全量计算（清空 `prior_digest_items` 与 `holistic_final_done`；必要时可提示 `--batch-reset`）；若某个文件记录的 `approved_blob` 已被 `git gc` 清理，发出 `missing_approved_blob` 非阻塞告警并仅重置该文件游标回 `current_base_blob`；任一批次激活透镜全败或 `holistic_final` 必选终检透镜失败时，报错信息必须标明 `batch <k>/<N>`（或 `holistic_final`）及各失败透镜的具体根因摘要。

## Testing Decisions

- **好测试的核心判准**：
  - 全部默认测试 100% 离线、零真实大模型调用，通过顶层 `cli.Execute` + 真实临时 Git 仓库 + 隔离临时 `CR_HOME` + 确定性 `Runner` 替身验证外部可观测输出、退出码、账本游标终态与被审仓库物理零写入。
- **核心覆盖场景**：
  1. **自动触发、续审不退化与显式标志**：低于阈值且无历史账本时保持单次模式（无 `batch` 字段）；超过 `batch_max_files` 或 `batch_max_lines` 自动进入分批模式；35 文件分支清零 20 文件后重跑不带 `--batch` 的 `cr start`（剩余 15 文件 `<= 20`）以及全绿 `holistic_final_done: true` 后同 `--base` 改 1 文件 / 5 行时，**仍必须保持分批模式**（不退回单次模式绕过 `prior_digest_items` 或 `holistic_final_done` 重置）；`--batch` / `--no-batch` 覆盖及互斥返回退出码 `1`。
  2. **100% 完备覆盖与 Kahn DAG 拓扑定序**：构造含 `docs/`、高扇入中层包 `internal/session`（被 `cmd/{a,b,c}` 引用，`in_degree=3, out_degree=1`）、低扇入底层叶包 `internal/statefs`（被 `internal/session`、`internal/memory` 引用，`in_degree=2, out_degree=0`）、环依赖 SCC、`>= 25` 个变更源码包、配套 `*_test.go` 与根目录 `Makefile`/`go.mod` 的仓库变更，断言所有分批并集精确等于全量变更集合、`foo.go` 与 `foo_test.go` 同批、每条非环边 `A -> B` 恒有 `batch_index(B) <= batch_index(A)`（`internal/statefs` 先于 `internal/session`）、无 `cap=20` 截断、无孤儿文件。
  3. **自动推进、`holistic_final` Fail-Closed 守门与无全量内联截断**：
     - 干净批次自动连续推进并最终执行一次 `holistic_final` 后返回 `exit 0`；中间批次含 `blocking` 时精确停在 `exit 10`；`remaining_files == 0 && holistic_final_done == false` 时重跑 `cr start` 不得被 `emptyDiffEnvelope` 短路为 `APPROVED`；
     - 在 `holistic_final` 中注入必选终检透镜（`spec` 或 `architecture`）超时而 `verification` 成功，断言 Fail-Closed 返回 **`exit 1`** 且保留已落盘 `batch_coverage.json`；
     - 构造 `> 100 KiB` 全量变更进入 `holistic_final`，断言提示词通过 `<cr_global_change_overview>` + `<cr_diff_manifest>` + `snapshot_patch_path` 按需传递而非硬塞入截断的 `<net_diff>`；
     - 验证 `package_batch` 仅在命中结构信号时激活 `architecture`，`holistic_final` 固定激活 `architecture`。
  4. **跨批联动、累计溢出阈值与 `heavy_rewrite_ratio` 旁路**：
     - 小改动溢出（累计 `<= 200` 行）：第 2 批 `cr reply` 联动修改第 1 批已审文件与第 3 批未审文件，断言第 1 批文件游标内联前移且不重跑第 1 批，而第 3 批文件仍保留在未审队列；
     - **多文件、多轮累计超限与 `<spillover_diff>` 作用域放行**：① 单轮中 3 个已审文件各改 80 行（单文件 `<= 200` 但累计 `240 > 200`）；② **同一批次内**第 2 轮改已审文件 `150` 行（未收口）、第 3 轮再改 `150` 行（整批区间累计 `300 > 200`）；③ **第 2 轮引入回归、第 3 轮未再触碰该文件（`<= 200` 行）**：断言 `Lead Reviewer` 通过 `<spillover_diff>` 收到整批 `batch_start_blob -> current_blob` 且 `applyDeltaNewFindings` 按 `deltaDiff ∪ spilloverDiff` 并集放行该阻塞发现（**绝不**被 `GuardrailDeltaScopeLockFiltered` 静默过滤），超限情形则将增量 `A(f) -> current_blob(f)` 排队入增补批且不含已审 `base -> A(f)` 历史行；
     - **`heavy_rewrite_ratio` 旁路断言**：分批模式下模拟跨批累计修复超 `Round1NetLines * 0.40`，断言 `maybeRunHeavyRewriteSweep` 未被触发（`IsFinalCheck` 调用次数为 `0`，`FinalCheckDone` 在 `holistic_final` 前保持 `false`）。
  5. **双账本防脑裂、断点续审共识继承、`cr resolve`、`holistic_final_done` 重置与 `git gc` 容错**：
     - **自动推进中途故障注入**：第 1 批通过后令第 2 批返回 error/timeout，断言 `sessionDir` 未被 `RemoveAll` 删除、`session.json` 与 `batch_coverage.json` 进度一致可续；
     - **跨会话共识继承、ID 撞号防护与 `holistic_final_done` 重置**：第 1 批（`sess_1`）产生 `F-003 (rebuttal_accepted)` 后中断并新开 `cr start`（`sess_2` 也产出无关 `F-003`），断言按 `(session_id, finding_id)` 去重后两项互不覆盖且 `<cr_prior_batches_digest>` 携带 `session_id` 限定；全绿落盘 `holistic_final_done: true` 后在相同 `--base` 下编辑已审文件或新增文件，断言 `holistic_final_done` 置回 `false` 并在清零后重跑 `holistic_final`；`--batch-reset` 清空账本、`prior_digest_items` 与 `holistic_final_done`；
     - **`cr resolve` 防早退与 `batch_coverage.json` 对齐门禁**：中间批次 `ESCALATED` 经 `cr resolve`（`overrule`/`exempt`）清零后，断言仅前移 `state.TreeSHA` 对应的 `batch_files` 游标、写回 `prior_digest_items`、保持 `ACTIVE (exit 10, pending_advance: true)`，后续 `cr reply <id> --input -`（`{"responses":[]}`）正常推进；在 `holistic_final` 经 `cr resolve` 清零后：① 全量满足 `approved_blob == current_blob` 时直接置 `holistic_final_done = true` 返回 `APPROVED (exit 0)`；② 若升级前曾有 `250` 行未结案改写（`approved_blob != current_blob`），即便工作区匹配 `state.TreeSHA` 也不得直接放行 `APPROVED`，而是重新排入增补批；
     - **真实 `git gc --prune=now` 对象缺失容错**：在临时 Git 仓中写入无 ref 引用的 `approved_blob` 并执行 `git gc --prune=now`，断言 `cr start` 不报 `exit 1`，而是发出 `missing_approved_blob` 告警并仅重置该文件游标至 `current_base_blob`。
  6. **动态全局上下文与独立 `4 KiB` UTF-8 分级子预算验证**：校验 `<cr_global_change_overview>` 随批次推进实时切换 `approved / current_batch / pending` 状态，且超过 `4 KiB` 时保留 `current_batch` 与直接依赖邻居包、将无关远端包按顶层目录折叠汇总；校验 `<cr_prior_batches_digest>` 构造 12 条受保护裁决 + 20 条中文 UTF-8 `open` `advisory` 时剔除已 `fixed` 阻塞项、严格 `<= 4096 B`、零截断多字节 UTF-8 字符、**第一优先级不饿死第二优先级（`1,024 B` 保底去重索引仍保留多条建议）**、按 `普通包 → is_leaf → tier:0` 顺序淘汰并在超限时输出省略计数行。
  7. **零写仓验证**：断言 `batch_coverage.json` 仅写入 `CR_HOME`，被审仓库字节哈希与 `.git/index` / `HEAD` 分毫不差。

## Out of Scope

- 单次 `cr start` 内并发运行多片 LLM 分片后再做多级 LLM Map-Reduce 汇总（本规格选择复杂度更低、且同时解决外层 **Author Agent** 上下文压力的串行推进单会话方案）。
- 自动在业务仓库提交或维护 `.review/` 覆盖记录（严格遵守 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)）。
- 对跨语言（如 Go 调用 gRPC / HTTP 契约另一端的 TypeScript 客户端）构建全语义类型解析器（依赖排序仅做轻量仓内导入图，跨语言契约由全仓只读视图与 `holistic_final` 兜底）。

## Further Notes

- 实施本规格时，需同步将 `session.batch_*`、`batch_coverage.json` 与 `SessionEnvelope.batch` 登记至 [docs/protocol-and-config-schema.md](../../protocol-and-config-schema.md)，并在 [internal/cli/cmd_guide.go](../../../internal/cli/cmd_guide.go) 补充可选 `batch` 元数据说明。
- 默认阈值（`batch_max_files: 20`、`batch_max_lines: 1200`、`batch_spillover_inline_max_lines: 200`）初步基于 Phase 2 实机狗粮数据与 `Lead Reviewer` 的 `64 KiB` 内联上限算账得出（`17 文件 / 706 行` 切片下 5 路激活透镜可在 `57～91s` 内无超时完成，而 `108 文件 / 13,229 行` 触发 3 路超时）；待 Spec 10 落地后，需通过大 Diff 实机基准进一步校准 `batch_max_lines`（例如 `1000` vs `1200` 行）的真实超时率。

## Design Self-Grilling Receipt（四平面自证伪回执）

- **[P1 概念与边界]**：否决手动 `--paths` Glob，收敛为仓外单一 `batch_coverage.json`（含 `prior_digest_items` 与 `holistic_final_done`）+ `SessionEnvelope.batch` 可选字段；对齐已落地 [Spec 11](../11-architecture-falsification-lens/spec.md) 的两阶段 `architecture` 激活契约。
- **[P2 不变量与状态演进]**：封堵 5 处状态机与算法逃逸——① 每批原子双写 `batch_coverage.json` 与 `session.json` 且有检查点时禁 `RemoveAll(sessRel)`；② `prior_digest_items` 持久化跨会话共识消除断点续审失忆；③ `cr resolve` 严格基于 `state.TreeSHA` 前移 `batch_files` 并设 `pending_advance: true` 防早退，`emptyDiffEnvelope` 不得绕过 `holistic_final_done`；④ `holistic_final` 必选终检透镜 Fail-Closed 且旁路 `maybeRunHeavyRewriteSweep`；⑤ SCC DAG 改用 Kahn 出度为 0 拓扑剥离（修正 `(in_degree DESC, out_degree ASC)` 反转）且导入扫描不复用 `cap=20` 截断函数。
- **[P3 规模算账与最坏退化]**：`batch_max_lines` 由 `2500` 收敛至 `1200` 以贴合 `64 KiB` 窗口与实测超时曲线；`<cr_prior_batches_digest>` 按中文 3 字节 UTF-8 实算封顶单条字节并保护 `tier == 0`/叶包裁决不被最老淘汰，按 UTF-8 字符边界安全裁剪；跨批溢出明确按单轮**累计**增删行数判定。
- **[P4 故障隔离与可诊断性]**：补齐 `git gc --prune` 导致的 `missing_approved_blob` 降级重置（仅回退缺失文件游标至 `current_base_blob`）与 `corrupt_batch_coverage` Fail-Safe；全败报错携带 `batch <k>/<N>` / `holistic_final` 与根因摘要。
- **已免疫显式权衡（Fixed Point）**：选择**串行推进单会话**而非单次 `cr start` 并发多片 Map-Reduce（见 `Out of Scope`），以接受百文件场景更长的总交互时长换取外层 **Author Agent** 恒定小上下文与实现极简。
