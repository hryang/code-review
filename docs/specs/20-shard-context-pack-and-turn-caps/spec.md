# 20: Shard Context Pack 确定性上下文预编译、`spec` 透镜规格文档内联与分类轮次上限

**Status:** implemented（1x 真实评审验收按决定延后，见文末收口记录）

## Problem Statement

在 [Spec 18](../18-wave-sharded-execution-and-token-latency-optimization/spec.md) 的 `Wave Sweep` 与 [Spec 19](../19-claude-runner-heavy-light-tiers-and-cost-telemetry/spec.md) 的前缀对齐分片内联落地后，本地遥测（`events.jsonl`，`604` 次 Runner 调用）显示评审成本与墙钟仍被 light **Review Lens** 的多轮工具循环主导：

1. **轮次失控**：`claude` light 透镜 `81` 次调用共 `1,236` 轮（平均 `15.3` 轮/次，最少 `6` 轮）；`correctness` 在最大会话中平均 `25.6` 轮/次，单次输入 p90 达 `608K`。
2. **输入放大**：单次输入为首轮 prompt 的 `6.5x～41x`；prompt 越小放大越高（`agy` `9 KiB` prompt → `41x`），而只汇总账本、几乎不探查仓库的 **Lead Reviewer** 仅 `4.0x`——放大来自探查，而非 CLI 本身。
3. **成本集中**：最大实测会话（本仓基于 `0fd065c` 的 `Spec 16–19` 变更，合入 `0fd065c..b018081` / 复测区间 `0fd065c..9ce96d3`）共 `21.1M` 输入 Token，其中 light 透镜占 `96%`（`46` 次调用、`851` 轮、约 `$4.98`）。
4. **根因是互斥指令**：分片 prompt 同时下达“最多 `2` 轮工具调用”与“锁 / 资源 / 控制流超出 ±3 行必须 Read 完整函数；导出签名、结构体、错误契约或删除符号变更必须 Grep 调用方”。模型服从 `MUST`，把外围作用域与调用方这类确定性信息留到运行期逐轮采集，每轮重发全部历史；同一 shard 的多路透镜还各自重复采集同样的信息。
5. **缺少防失控兜底**：现有只有按时间的超时（默认 `300 s`），快模型在超时内可跑 `20～30` 轮；成本长尾不受约束。
6. **评测看不到成本**：`cr eval` 只报告召回类指标，无法在同一份报告中判断“省了多少”与“漏了多少”。
7. **`spec` 透镜是最贵的单次调用**：它每波全局运行一次、审视整个 diff，但 prompt 只给出规格文档**路径**（`resolved_spec_paths`），规格正文与补丁都要模型自己读取。实测 `claude` 单次 `50` 轮、`875K` 输入（全部记录中最贵的单次调用）；`agy` `11` 次单次中位 `145K`、放大 `43x`。

## Solution

按 [ADR-0011](../../adr/0011-deterministic-shard-context-pack-over-runtime-exploration.md) 与设计蓝本 [token-and-cost-optimization.md](../../token-and-cost-optimization.md)：

- **Shard Context Pack**：每个 **Review Shard** 在调用模型前，由 `cr` 以纯 Go 确定性预编译：
  - **R0**：含变更的完整外围函数 / 方法 / 类型，**保留 `-`/`+` 标记**与行号；
  - **R1**：契约类变更符号（删除、签名、错误契约、导出字段）的 1-hop 调用点切片，按 import 过滤同名噪音；
  - **删除文件骨架**：沿用 Spec 19 的 `<= 2 KiB` 顶层声明骨架，并把被删导出符号加入 R1；
  - 在单一共享预算内按“保底 + 共享池 + 轮转升级”分配，超出部分按包聚合为指针，并以 `<cr_unexpanded>` 明确告知模型；整体置于 `lens_id` 之前，同分片全部透镜字节一致、共享前缀缓存。
  - 本规格只交付 Go 的语法树解析（标准库 `go/parser`）；非 Go 文件只提供 hunk 窗口（`form="hunk_window"`）。
- **Prompt 轮次规则改写**：删除互斥的 `MANDATORY TOOL RULES`；Pack 完整时要求直接输出，不完整时只允许针对 `<cr_unexpanded>` 使用工具（软预算 `2` 轮工具 + `1` 轮输出）。
- **`spec` 透镜规格文档内联**：把已解析的规格文档正文按双上限预算内联进 `<cr_spec_docs>`（复用 `architecture` 权威文档块的贪心装箱逻辑），全波 diff 放得下时一并内联；放不下的文档列入 `omitted_spec_docs` 由模型按需读取。
- **分类轮次硬上限（防失控，非预算）**：`RunRequest.MaxTurns` 按“透镜类别 × Pack 是否完整”取值，`claude` 映射为 `--max-turns`；触顶后复用 Spec 15 的**零工具单轮收尾重试**，结果以告警形式交给 **Lead Reviewer**。
- **成本进入评测**：`cr eval --json` 每用例与汇总报告 `input_tokens`、`num_turns`、`cost_usd`；`runner_invocation` 遥测新增 `ctxpack_*` 字段。
- **零新增配置项**：全部常量程序内部收口，由评测校准。

**定量目标**（1x = 本仓基于 `0fd065c` 的 `Spec 16–19` 变更 light 部分，合入 `0fd065c..b018081`）：平均轮次 `15.3 → ≤ 4`；Gross Input `20.3M → 5.5M～7.2M`（`−64%～−73%`）；成本约 `−62%`（`$4.98 → ~$1.9`）；5x 规模 `101M → 36M`；`spec` 单次在规格与 diff 均内联时 `875K → ~110K`（`~27K` prompt × `≤ 4` 轮）；**`cr eval` 召回零退化**。

## User Stories

1. 作为评审大改动的开发者，我希望每个 **Review Shard** 的透镜在第一轮就能看到被修改函数的完整源码，以便模型不必再逐个 Read 文件、评审更快结束。
2. 作为关注安全的维护者，我希望被删除的鉴权、加锁、校验语句以 `-` 标记出现在完整函数上下文中，以便模型能发现“检查被删”而不是看到一个通顺的新函数。
3. 作为修改函数返回值语义的开发者，我希望透镜直接看到该函数的调用方如何处理返回值，以便及早发现调用方的 `errors.Is` 判断或零值处理失效。
4. 作为删除导出符号的开发者，我希望透镜看到仍引用该符号的其他文件（即使它们不在本 shard），以便发现悬空引用。
5. 作为修改导出结构体字段的开发者，我希望透镜看到读写该字段的调用点，以便发现序列化或反射路径上的破坏。
6. 作为修改高频接口方法（如 `Close`）的开发者，我希望预编译不要把几百处调用点全塞进 prompt，而是给出最相关的少数调用点与按包汇总的未展开清单，以便上下文不被噪音淹没。
7. 作为透镜（模型）的使用者，我希望 prompt 明确列出哪些内容未展开，以便模型只针对这些项使用工具，而不是盲目探查。
8. 作为担心漏报的维护者，我希望任何因预算被折叠的内容都必须出现在 `<cr_unexpanded>` 中，以便不存在“截掉了但没说”的静默盲区。
9. 作为修改巨型函数（上千行状态机）的开发者，我希望预编译至少给出变更附近的窗口与完整函数的行号范围，以便巨型函数不会挤掉同 shard 其他符号的调用方。
10. 作为同一 shard 运行多路透镜的用户，我希望所有透镜共享完全相同的预编译上下文前缀，以便同一份上下文只付一次全价、其余透镜按缓存价读取。
11. 作为配置了不同 light 模型的用户，我希望同一 shard 的预算取各透镜可用上限的最小值，以便不同模型的透镜仍能共享同一前缀。
12. 作为在评审期间继续修改代码的 **Author Agent**，我希望预编译只读取本轮快照，以便评审上下文与 diff 行号始终一致，不受我并发修改影响。
13. 作为注重仓库零写入的维护者，我希望预编译通过只读 Git 对象读取快照内容，以便被审仓库的工作区与 `.git/` 保持零变化。
14. 作为评审大型 PR 的开发者，我希望当一个 shard 的必需上下文放不下时自动拆分成更小的 shard，以便不爆窗、也不截尾。
15. 作为评审单个超大文件改动的开发者，我希望拆分到单文件仍放不下时自动降级为只给变更窗口，以便评审流程总能结束而不是反复拆分。
16. 作为评审多语言仓库的开发者，我希望非 Go 文件至少获得变更窗口并被明确标注为非完整作用域，以便模型知道需要时自行查看。
17. 作为遇到文件读取或解析失败的用户，我希望该文件降级为指针并计数，而不是让整个 shard 评审失败。
18. 作为关心成本的负责人，我希望 light 透镜的平均轮次从 `15.3` 降到 `4` 以内，以便输入 Token 与账单显著下降。
19. 作为关心等待时间的开发者，我希望单次透镜调用的轮次减少后墙钟随之下降，以便更快拿到评审结论。
20. 作为担心模型失控的负责人，我希望单次调用的轮次有一个硬上限，以便个别调用不会跑出几十轮、几十万 Token 的长尾。
21. 作为运行 `verification` 透镜的用户，我希望它不受轮次硬上限约束，以便编译、测试与探针等多步工作能正常完成。
22. 作为运行 `spec` 透镜的用户，我希望规格文档放不下、需要自行查阅时，它的轮次上限比静态透镜宽松，以便仍能对照完整规格。
23. 作为透镜触顶的受影响者，我希望系统自动用已有上下文做一次零工具收尾，以便该 shard 的该透镜仍有评审结论而不是整段缺失。
24. 作为 **Lead Reviewer**，我希望收尾得到的透镜报告被明确标注为“未完成核查”，以便我在仲裁时降低其权重或要求进一步验证。
25. 作为查看评审结果的开发者，我希望在 `warnings` 中看到哪些透镜触顶并走了收尾，以便判断评审完整性。
26. 作为排查问题的维护者，我希望遥测记录每次调用的预编译各层用量、折叠项数、未展开项数、降级文件数与施加的轮次上限，以便定位“某个调用点为何没展开”。
27. 作为调整预编译常量的开发者，我希望 `cr eval` 同时报告召回与每用例的输入 Token、轮次与成本，以便确认省钱没有以漏报为代价。
28. 作为发布负责人，我希望 `cr` 继续以 `CGO_ENABLED=0` 构建六平台静态二进制，以便安装与分发方式不变。
29. 作为不想调参的用户，我希望本次改动不新增任何配置项，以便升级后无需修改 `config.yaml`。
30. 作为使用 `agy`、`codex`、`qoder` Runner 的用户，我希望预编译上下文同样生效，而轮次硬上限在不支持的 Runner 上被安全忽略，以便不同后端行为一致且不报错。
31. 作为依赖前缀缓存的用户，我希望同一快照、同一 shard 重复生成的上下文字节完全相同，以便重跑与多透镜都能命中缓存。
32. 作为用 `--spec` 或 `spec_paths` 指定规格的开发者，我希望 `spec` 透镜在第一轮就拿到规格正文，以便它不必逐个读取规格文件、更快给出需求覆盖结论。
33. 作为评审小到中等改动的开发者，我希望全波 diff 放得下时也内联给 `spec` 透镜，以便它不必再分块读取补丁文件。
34. 作为维护大型规格的团队，我希望放不下的规格文档被明确列出，以便 `spec` 透镜知道还有哪些规格需要自行查阅，而不是误以为已经看全。
35. 作为在本次改动中同时修改了规格的开发者，我希望内联的是本轮快照中的规格版本，以便规格正文与 diff 一致。
36. 作为关心成本的负责人，我希望规格与 diff 都已完整内联时 `spec` 透镜的轮次上限随之收紧，以便它不再成为最贵的单次调用。

## Implementation Decisions

- **新增深模块 `internal/ctxpack`**：对外只暴露一个函数，接口如下（来自设计蓝本，仅保留决策相关部分）：

  ```go
  func Compile(src fs.FS, netDiff string, budget int) Pack

  type Pack struct {
      Body       string    // rendered <cr_shard_context> block
      Complete   bool      // every candidate fully expanded; no pointer emitted
      NeedsSplit bool      // floors alone exceed budget
      Unexpanded []Pointer // folded items, also rendered as <cr_unexpanded>
      Usage      Usage     // per-layer bytes, folded / unexpanded / fallback counts
  }
  ```

  - **接口不变量**：确定性（相同输入 → 字节相同）；`NeedsSplit == false` 时 `len(Body) <= budget`；预算增大时已展开项不回退；每个未展开项必须出现在 `Unexpanded` 且渲染进 `<cr_unexpanded>`；只经 `src` 读取；不返回错误（单文件失败降级为指针并计入 `Usage`）。
  - **内部 seam `scopeParser`**：本规格交付 Go adapter（`go/parser` + `go/ast`）与“hunk 窗口”降级 adapter；后续纯 Go Tree-sitter adapter 接入此 seam，不改变 `Compile` 接口。
  - **生成码识别**：`Code generated ... DO NOT EDIT.` 文件头、`*.pb.go`、`*_gen.go`、`zz_generated*`、`mock_*.go` 不生成 R0，只保留签名级摘要；Lockfile 沿用现状不内联。
- **R0 规则**：选取包含 hunk 的最小函数级节点（函数、方法、类型声明、顶层 `var`/`const` 块）；同一作用域内多个 hunk 合并；作用域内未改动行原样输出，删除行以 `-` 插回原位、新增行以 `+` 标记；使用新版本行号，删除行使用旧版本行号；文件顶层改动与新增文件不重复生成 R0。形态标记 `form` 取 `full` 或 `hunk_window`（hunk 上下 `40` 行 + 完整范围指针）。
- **R1 规则（Go）**：
  - 必须找调用方：删除的导出符号、签名变更、错误契约变更、导出结构体字段增删或 tag 变化；普通函数体变更仅在预算允许时作为升级项。
  - 检索：在快照中按符号名做文本预筛，再用 `go/parser` 确认命中为引用节点（排除注释、字符串、同名声明），并要求命中文件 import 了定义包（同包免检）。方法调用无法做类型解析时按“import 定义包或同包 + 选择子名匹配”近似，并在 `<cr_unexpanded>` 标注 `polymorphic: implementations not exhaustively resolved`。
  - 排序：本 shard 之外优先 → 非测试文件优先 → 包距离 → 路径字典序。
  - 切片：调用点所在语句上下 `8` 行；复合语句（如 `if err := f(); err != nil {}`）扩展到整个语句块；同一函数内多个调用点合并。
- **预算分配器**：
  - 必放 diff；保底为每个变更符号的 R0 `hunk_window` 与每个契约变更符号的 `1` 处调用点 + 按包聚合的指针（`pkg/x: N sites`）；
  - 保底超出预算返回 `NeedsSplit`；
  - 剩余预算按风险序（删除 > 签名 / 错误契约 / 字段 > 函数体）对符号逐个轮转，每次只升一级（R0 完整 → R1 +1 处 → …），直至无法再升级；
  - 排序键全部为确定值 `(risk, path, line)`。
- **Shard 规划联动**：对每个 shard 调用 `Compile`；`NeedsSplit` 且文件数 `> 1` 时按依赖序对半拆分后重试；单文件 shard 仍 `NeedsSplit` 时降级为全部 `hunk_window` 并 `Complete=false`；若单文件 diff 本身超过预算，则不内联 diff，沿用现有按行号区间读取 `snapshot_patch_path` 的回退。
- **预算取值**：沿用 light `64 KiB` 有效字节与 Spec 19 的窗口下钳；同一 shard 取所有将运行的 shard 透镜下钳上限的最小值，Pack 每 shard 只编译一次并被全部透镜复用。
- **适用范围与理由**：Shard Context Pack 的 R0 / R1 以 diff hunk 为中心、按 shard 编译，只用于 shard 级静态透镜（`correctness`、`standards`、`simplification`、`security` 及按 shard 运行的自定义透镜）。其余角色缺的上下文不同：

  | 角色 | 它缺什么 | 本规格处置 | 重开条件 |
  | :--- | :--- | :--- | :--- |
  | `spec` | 规格文档正文与全波 diff，而非函数作用域 | **内联规格文档**（见下条） | — |
  | `architecture` | 已有自身预编译（`<= 160 KiB` 整文件 diff、`32 KiB` 权威文档、包依赖摘要）；仅“未修改的跨包调用方”与 R1 重叠 | 不变 | 每个 arch shard 只有一个透镜，无跨透镜去重收益；运行在 `agy`，无轮次遥测。`heavy` 改用回报轮次的 Runner 且实测 `> 6` 轮/次时，以 arch 预算复用 R1 |
  | `verification` | 轮次花在编译、测试与探针执行；Go 基线单测已由 `cr` 零 Token 预跑 | 不变，仅靠超时 | — |
  | **Lead Reviewer** | 各条 **Finding** 所在位置的代码，而非 diff hunk 附近的代码；实测放大 `4.0x`（全角色最低） | 不变 | 需要“以 **Finding** 位置为锚点”的变体且会扩大 `Compile` 接口；待有轮次数据且放大明显升高时再议 |

- **`spec` 透镜规格文档内联**：
  - 来源：已解析的规格文档（`--spec` 优先，其次 `spec_paths` 解析顺序），从本轮 `TreeSHA` 的只读 `fs.FS` 读取（与 Context Pack 同源，本次同时被修改的规格取快照版本）。
  - 预算：复用 `architecture` 权威文档块的贪心双上限装箱（基准 `32 KiB eff / 48 KiB raw`，按 `spec` 透镜模型窗口向下钳位）；放不下的文档列入 `omitted_spec_docs`，不截断单个文档正文。
  - diff：全波 diff 有效字节 `<=` light 内联上限（Spec 19 的 `inlineCapForModel`）时一并内联；否则沿用 `<cr_diff_manifest>` + 按行号区间读取补丁。
  - Prompt：新增 `<cr_spec_docs complete="true|false">` 块替代仅列路径的 `resolved_spec_paths`；规格与 diff 均完整时写入“上下文已完整，不要调用工具，直接输出”，否则只允许读取 `omitted_spec_docs` 与未内联的补丁区间。
- **Prompt 契约**：`<cr_shard_context>`（含 `<cr_diff>`、`<cr_scope>`、`<cr_callers>`、`<cr_unexpanded>`）替换现有 `<cr_inline_shard_diff>`，位置仍在 `lens_id` 之前；删除 `MANDATORY TOOL RULES`；`Complete=true` 时写入“上下文已完整，不要调用工具，直接输出”；`Complete=false` 时写入“仅针对 `<cr_unexpanded>` 使用工具，最多 `2` 轮并行调用，第 `3` 轮必须输出”。
- **快照只读数据源**：在快照模块提供基于 `git cat-file --batch` 读取指定 `TreeSHA` 的只读 `fs.FS`（只读 Git 对象，不触碰工作区与索引，符合 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)）；同一会话内复用进程与文件列表。
- **Runner 接口**：`RunRequest` 新增 `MaxTurns int`（`0` = 不限）。`claude` adapter 在 `MaxTurns > 0` 时追加 `--max-turns <n>`，并把结果 `subtype: error_max_turns` 识别为独立错误类别；`agy`、`codex`、`qoder` 忽略该字段。
- **分类轮次上限初值**（内部常量，按 p99 校准，目标触顶率 `<= 2%`）：

  | 透镜类别 | 上下文完整 | 上下文不完整 |
  | :--- | ---: | ---: |
  | shard 级静态透镜 | `4` | `8` |
  | `spec` | 规格与 diff 均内联：`4` | 否则：`12` |
  | `verification` | 不设 | 不设 |
  | `architecture`、**Lead Reviewer** | 不设（`agy` 无等价参数） | 不设 |

- **触顶收尾**：复用 Spec 15 `architecture` 零工具单轮重试机制并推广到 `error_max_turns`：同一模型、同一 prompt 加 `<cr_zero_tool_retry_override>`（禁用工具、仅基于已有上下文立即输出、未核查内容标注未验证）。首个调用事件记 `status: "error"`、`skip_or_error_code: "max_turns_exceeded"`；重试事件记 `"zero_tool_retry_ok"` 或 `"zero_tool_retry_failed"`。重试成功时透镜报告交给 **Lead Reviewer** 并附“未完成核查”标注，响应 `warnings` 追加 `"lens_max_turns"`；重试失败按现有 `"lens_failed"` 处理。
- **遥测**：`runner_invocation` 新增可选字段 `max_turns`、`ctxpack_complete`、`ctxpack_r0_bytes`、`ctxpack_r1_bytes`、`ctxpack_folded`、`ctxpack_unexpanded`、`ctxpack_parse_fallbacks`、`spec_docs_bytes`、`spec_docs_omitted`；预编译耗时计入既有 `context_compile_p50_ms`。
- **评测报告**：`cr eval --json` 的 `results[]` 每项新增 `input_tokens`、`num_turns`、`cost_usd`；顶层新增 `total_input_tokens`、`total_cost_usd`、`avg_turns`（Runner 不回报时省略对应字段）。
- **协议文档**：以上字段、`warnings[].code` 新值与 `skip_or_error_code` 新值同步写入 [protocol-and-config-schema.md](../../protocol-and-config-schema.md)；`RunRequest.MaxTurns` 同步写入 [architecture-blueprint.md](../../architecture-blueprint.md)。

## Testing Decisions

- **好测试的判准**：只断言外部可观测行为（发往 Runner 的 prompt 字节与 `RunRequest` 字段、`argv`、响应 JSON、`warnings`、`events.jsonl`、被审仓库零写入），不断言私有函数或中间结构；默认测试 `100%` 离线、零真实模型调用。
- **测试 seam（三个）**：
  1. **主 seam：`cr` 顶层命令入口 + 替换 `Runner`**（真实临时 Git 仓库 + 隔离 `CR_HOME`，`ScriptedRunner` 记录请求并按脚本返回）：覆盖端到端 prompt 布局、多透镜前缀一致、`MaxTurns` 分类取值、触顶收尾、`warnings`、遥测与仓库零写入。
  2. **`ctxpack.Compile` 接口 seam**（`testing/fstest.MapFS` 作为 `src`）：覆盖组合多、端到端构造成本高的性质——确定性、预算上限、单调性、保底防抢占、指针聚合、`NeedsSplit`、降级与“不静默截断”。
  3. **`claude` 子进程适配 seam**（伪可执行脚本）：覆盖 `--max-turns` 的 `argv` 映射与 `error_max_turns` 结果识别。
- **核心验证矩阵**：
  1. **R0 带 diff 标记**：删除 `if !authorized { return }` 的 hunk 在 `<cr_scope>` 中以 `-` 行出现在完整函数内；锁与 `defer` 位于 hunk 上方 `50` 行时被包含。
  2. **R1 契约变更**：修改返回错误包装的函数，跨 shard 调用方切片出现在 `<cr_callers>`；未 import 定义包的同名调用被过滤；删除导出符号后其引用文件被列出。
  3. **预算与告警**：`Close()` `200` 处调用时只内联保底切片并输出按包聚合指针，`<cr_unexpanded>` 列出未展开数；巨型函数与契约变更同 shard 时契约变更的保底仍在；预算增大时已展开项不回退；任何折叠项都出现在 `<cr_unexpanded>`。
  4. **拆分与降级**：保底超预算的多文件 shard 被拆分；单文件超大 shard 降级为 `hunk_window` 且 `complete="false"`；非 Go 文件为 `form="hunk_window"`；不可解析的 Go 文件降级并计入 `ctxpack_parse_fallbacks`。
  5. **前缀与确定性**：同一 shard 的 `correctness`、`standards`、`simplification` prompt 在 `lens_id` 之前字节完全相等；同一快照重复运行字节相同；评审期间修改工作区不影响 Pack 内容。
  6. **轮次上限与收尾**：shard 静态透镜按 Pack 状态收到 `MaxTurns` `4` / `8`，`spec` 按规格与 diff 是否完整内联收到 `4` / `12`，`verification` 为 `0`；脚本返回 `error_max_turns` 时触发零工具重试，成功后 `warnings` 含 `"lens_max_turns"` 且遥测含两条事件（`max_turns_exceeded` + `zero_tool_retry_ok`），失败后为 `"lens_failed"`。
  7. **遥测与评测**：`events.jsonl` 含 `ctxpack_*` 与 `max_turns` 字段；`cr eval --json` 含每用例与汇总的 Token / 轮次 / 成本。
  8. **`spec` 规格内联**：指定两份规格时正文出现在 `<cr_spec_docs complete="true">` 中，`MaxTurns` 为 `4`；规格总量超预算时超出的文档列入 `omitted_spec_docs`、单个文档不被截断、`complete="false"` 且 `MaxTurns` 为 `12`；本次同时修改的规格内联快照版本；全波 diff 放得下时被内联、放不下时回退到清单 + 区间读取；遥测含 `spec_docs_bytes` 与 `spec_docs_omitted`。
- **黄金评测红线**：本规格修改透镜 prompt，合入前必须通过 `cr eval` 离线红线（`CODING_STANDARDS.md §4.3`）。
- **真实 Runner 契约**：`claude` 触顶时的真实输出形态以 `//go:build live_runner` 冒烟测试确认（本机 `claude 2.1.358` 的 `--help` 未列出 `--max-turns`，但参数可被接受）。
- **既有测试先例**：`TestSpec15ArchitectureZeroToolRetry`（零工具重试与双事件遥测）、Spec 19 的前缀对齐与 `[D]` 骨架测试（`lens_id` 之前字节相等）、`cmd_wave_sweep_test`、`claude` Runner 的伪可执行脚本测试、`testutil.NewRepoFixture` 临时仓库夹具。

## Out of Scope

- **以 Finding 位置为锚点的 Lead Reviewer 上下文、`architecture` 复用 R1**：按“适用范围与理由”表中的重开条件另议。
- **非 Go 语言的语法树解析**：纯 Go Tree-sitter 运行时（WASM + wazero 或纯 Go 重写）需先按设计蓝本 §十一.6 原型验收，另立规格；本规格内非 Go 文件只提供 hunk 窗口，且不实现括号 / 缩进启发式。
- **跨界字面量锚点**（Proto / SQL / Redis key / MQ topic / YAML 键）：另立规格。
- **“未修改成员签名 + 读写字段目录”、通用工程不变量前缀块、次级风险信号与跨维汇总**：收益未经测量，暂不做。
- **自建直连模型 API 的 Runner 与分叉丢弃历史的编排**：受 [ADR-0005](../../adr/0005-agent-cli-runners-over-direct-llm-sdks.md) 约束，按 ADR-0011 的重开条件另议。
- **以缓存命中率为硬目标、无条件开启 1 小时缓存、费用熔断**：不做。
- **新增任何 `config.yaml` 配置项**。
- **修改 `docs/agents/architecture-falsification.md` 或 `.golangci.yml`**。

## Further Notes

- **实施前度量（设计蓝本阶段 0）**：先为 `cr eval` 补齐 Token / 轮次 / 成本字段，再做实验 E1：同一 diff 对比“现状”与“删除 `MANDATORY TOOL RULES` + 静态透镜 `--max-turns {4,8}`、不加 Pack”，得到纯截断的召回损失，作为 Pack 需要补回的基线。
- **建议垂直切片顺序**（`/to-tickets` 拆解）：① `cr eval` 成本字段 + `RunRequest.MaxTurns` + `claude --max-turns` + 触顶收尾；② 快照只读 `fs.FS` + `ctxpack` 骨架 + Go R0 + 分配器 + `[D]` 骨架迁移 + prompt 规则改写；③ Go R1 + 包聚合指针 + `<cr_unexpanded>`；④ `NeedsSplit` 拆分回路 + 遥测字段 + 分类上限校准；⑤ `spec` 透镜规格文档与全波 diff 内联 + `spec` 分类上限（只依赖切片 ① 与 ② 的快照 `fs.FS`，可与 ③ ④ 并行）。
- **校准与退出标准**：切片 ② 后 Go 用例召回不低于基线、平均轮次 `<= 6`；切片 ④ 后平均轮次 `<= 4`、硬上限触顶率 `<= 2%`、1x Gross Input 下降 `>= 60%`；切片 ⑤ 后 `spec` 单次输入中位数下降 `>= 60%` 且 `spec` 用例召回不低于基线。
- 每个切片编码完成后按 `AGENTS.md` 顺序执行 `make lint` → `make test`。
- 关联文档：[ADR-0011](../../adr/0011-deterministic-shard-context-pack-over-runtime-exploration.md)、[ADR-0010](../../adr/0010-heavy-light-model-tiers-and-prefix-aligned-shard-inlining.md)、[ADR-0009](../../adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md)、[ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)、[token-and-cost-optimization.md](../../token-and-cost-optimization.md)。

## 自证伪回执

- **[P1 概念与边界]**：预编译收口为单函数深模块，`reviewer` 只消费 `Pack`；`spec` 规格内联复用既有权威文档装箱逻辑而非塑进 `Compile`（其输入不是 diff hunk）；各角色是否适用 Pack 按“缺什么上下文”逐一论证并给出重开条件；轮次触顶复用 Spec 15 零工具重试与既有 `skip_or_error_code` 词汇，只新增 `max_turns_exceeded` 与 `lens_max_turns` 两个值；不新增配置项与领域术语。
- **[P2 不变量与状态演进]**：R0 保留 `-` 行防删除鉴权假绿；`src` 只读 `TreeSHA` 防快照漂移；同 shard 预算取最小值保证多透镜前缀字节一致；收尾结果标注“未完成核查”并发出告警，不伪装为完整评审。
- **[P3 规模算账与最坏退化]**：1x Gross Input `20.3M → 5.5M～7.2M`、5x `101M → 36M`；保底 + 共享池 + 轮转防止巨型函数抢占，指针按包聚合（`200` 处 ≈ `8` 包 ≈ `0.3 KiB`），单文件降级保证拆分终止；统一上限 `4` 会误杀 `verification`（实测 `11`/`23` 轮）与未内联规格的 `spec`（实测 `50` 轮），故分类取值；`spec` 的根因是规格正文未内联，仅放宽上限不解决问题，故同时内联规格并在完整时收紧到 `4`。
- **[P4 故障隔离与可诊断性]**：单文件读取 / 解析失败降级为指针并计数；`ctxpack_*` 与 `max_turns` 遥测可定位折叠与降级原因；不支持 `MaxTurns` 的 Runner 安全忽略。
- **已免疫显式权衡（Fixed Point）**：接受 shard 数可能增至 `1.3x` 换取平均 `<= 4` 轮；接受收尾重试丢弃触顶前探查结果换取无状态；接受非 Go 文件暂只有 hunk 窗口换取不引入启发式截错风险。

## 收口记录（2026-12-27）

- **交付提交**：`b018081`（Spec 20 实现）、`6e250ca` 与 `8f1eab0`（审查修复）、`fd1719e`（真实 `claude` 触顶冒烟测试）、`9ce96d3`（DeepSeek 官方价格更新）。
- **静态验收**：`make lint` 0 issues；`make test`（含 `-race`）全绿；`CGO_ENABLED=0` 六平台构建通过（`darwin` / `linux` / `windows` × `amd64` / `arm64`）；未新增 Spec 20 `config.yaml` 键。
- **实验 E1（无 Pack，DeepSeek Flash 4.1）**：`baseline`、`cap8`、`cap4` 召回均为 `90.91%`，纯截断未造成召回损失，成本/输入无显著节省，触顶率 `0%`；结论与原始日志保存在 `.scratch/20-shard-context-pack-and-turn-caps/e1-results/`。
- **当前 Pack 版 live eval 预检**：召回仍为 `90.91%`，较 E1 baseline 每调用平均 `num_turns` `-42.6%`（静态透镜 `1.0–1.38`，Pack 完整率 `78/84 = 92.9%`），`spec` 平均单次输入 `-71.1%`，总输入 `-26.2%`，成本 `-10.8%`，触顶率 `0/158`；未出现相对 baseline 的召回或红线回退。
- **延后项（按决定跳过 1x 真实评审）**：1x Gross Input `-60%`、1x 真实平均轮次 `<=4`、墙钟耗时与按 p99 的最终上限校准未验证；上限保留初值（静态完整 `4` / 不完整 `8`，`spec` 完整 `4` / 否则 `12`）。
- **后续复测输入**：大 diff 已固定为 tag `spec20-base`（`0fd065c`）与 `spec20-fixture` / branch `fixture/spec20-large-diff`（`9ce96d3`），记录与 patch 在 `.scratch/20-shard-context-pack-and-turn-caps/fixtures/` 与 `~/cr-fixtures/`。
- **遗留 live 模型问题（baseline 已存在，非 Pack 回退）**：exemption precedent 未抑制（`abl-01/02`、`learn-02`）、`adv-03` Round 1 漏报导致 rebuttal 级联失败、`adv-02` Round 2 `partial`/delta、`arch-03`/`neg-02` 误报、`pos-05` 动态探针漏报；另 `learn-01` 在 Pack 下已可预先检出导致闭环 lift 判定不成立。建议另开后续工单处理 Architecture/Lead Reviewer 质量与评测假设。
