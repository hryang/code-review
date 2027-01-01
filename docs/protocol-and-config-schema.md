# `cr` 跨模块协议、状态枚举与配置文件键树速查表

本文档冻结 [Spec 01](./specs/01-review-session-and-cli/spec.md) ～ [Spec 26](./specs/26-state-lifecycle-contract-tracing-and-three-state-falsification/spec.md)共享的**退出码、状态枚举、`~/.cr/`（`CR_HOME`）持久化文件名、配置文件键树、CLI `--json` 载荷及 `Lead Reviewer` 输出 Schema**，避免多工单并行实施时出现字段名或枚举值漂移。

全局标志与环境变量：`--config <path>`（显式指定配置文件，优先级高于 `CR_CONFIG` 与 `<CR_HOME>/config.yaml`）、`--no-telemetry`、`CR_HOME`（默认 `~/.cr`）、`CR_CONFIG`、`CR_CAPTURE_REPLAY=1`（可选：默认关闭，在会话目录 `replay/` 下捕获 `<= 8 MiB` 脱敏提示词与原始输出供离线重放）。

---

## 一、退出码与全局标准枚举字典

### CLI 语义退出码

| 退出码 | 语义名 | 触发条件与 **Author Agent** 后续动作 |
| :--- | :--- | :--- |
| `0` | `APPROVED` | 会话通过（0 条未关闭 `blocking` **Finding**），或 `cr start` 检出空 Diff 短路返回，或只读/管理命令（`status` / `guide` / `lens list` / `stats` / `doctor` 无 error / `eval` 达标 / `learn` / `skill` / `upgrade` / `version`）成功完成 |
| `10` | `CHANGES_REQUESTED` | 会话处于 `ACTIVE`，仍有 `open` 或 `partial` 状态的 `blocking` **Finding**（**Author Agent** 应修改验证或提交 **Rebuttal** 后继续调用 `cr reply`）；或 `cr eval` 黄金评测红线门禁未达标（`passed: false`） |
| `20` | `ESCALATED` | 触发 **Escalation**；**Author Agent** 必须立即停止自动循环，交由人类运行 `cr resolve` |
| `1` | `RUNTIME_ERROR` | 参数/载荷校验失败、并发文件锁冲突、显式配置的 `skill` 路径/名称缺失、所有激活 **Review Lens** 均失败或 **Lead Reviewer** Schema 重试后仍失败 |

### 核心枚举字典

| 字段 | 合法值 |
| :--- | :--- |
| `session_status` | `"ACTIVE"` \| `"APPROVED"` \| `"ESCALATED"` \| `"ABORTED"` |
| `Finding.severity` | `"blocking"` \| `"advisory"` |
| `Finding.status` | `"open"` \| `"partial"` \| `"fixed"` \| `"rebuttal_accepted"` \| `"escalated"` \| `"overruled"` \| `"exempted"` |
| `Finding.verification_level` | `"none"` \| `"existing_checks"` \| `"new_regression_test"` |
| `cr reply` `action` | `"fix"` \| `"rebut"` \| `"escalate"` |
| `cr resolve` `action` | `"uphold"` \| `"overrule"` \| `"exempt"` |
| `Precedent.kind` | `"rule"` \| `"exemption"` |
| 透镜 `resolved_source` | `"repo"` \| `"external"` \| `"vendored"` \| `"native_cmd"` |
| `sandbox_mode` | `"repo-read-only"` \| `"ephemeral-worktree-exec"` |
| `escalation_reason` | `"rebuttal_deadlock"` \| `"stalled_fix"` \| `"max_rounds"` \| `"author_escalate"` \| `"token_budget_exceeded"` \| `"empirical_verification_stalled"` |

---

## 二、`~/.cr/`（`CR_HOME`）本地持久化路径与文件名约定

被审业务仓库 **100% 物理零写入**（见 [ADR-0008](./adr/0008-strict-repo-read-only-and-user-home-state-dir.md)）。配置覆盖优先级：`CLI 标志` **>** `cr --config <path>` **>** `CR_CONFIG` **>** `<CR_HOME>/config.yaml`（默认 `~/.cr/config.yaml`） **>** 内置默认值。

- **全局目录（`<CR_HOME>`，默认 `~/.cr/`）**：
  - `config.yaml`：默认全局评审配置
  - `lenses/<lens-id>.md`：用户全局自定义 **Review Lens**
  - `cache/lenses/`：内置 vendored 透镜附属知识树只读解压缓存
- **仓库隔离目录（`<CR_HOME>/repos/<repo-slug>-<hash8>/`，由 Go 1.27 `*os.Root` 硬锁；按 `git rev-parse --path-format=absolute --git-common-dir` 计算键，多 worktree 共享）**：
  - `meta.json`：`{ repo_root, git_common_dir, updated_at }`
  - `gc_state.json`：仓库级孤儿 Worktree 天级回收节流戳记（Spec 14：`{ schema_version, last_worktree_gc_at }`）
  - `candidates/<candidate-id>.md`：待人类 `cr learn accept|reject` 审批的候选 **Precedent** 草稿
  - `precedents/<precedent-id>.md`：经人类 `accept` 的本地临时 **Precedent** 缓冲池（非空时发 `unpromoted_precedents` 告警）
  - `stats/events.jsonl`（及轮转备份 `.1`）、`stats/outcomes.jsonl`（及轮转备份 `.1`）
- **Worktree 会话目录（`<CR_HOME>/repos/<repo-slug>-<hash8>/worktrees/<wt-hash8>/`）**：
  - `workspace.lock`：会话写操作非阻塞排他文件锁
  - `wave_checkpoint/`：单快照（单一 `TreeSHA`）检查点目录（Spec 18），含 `manifest.json`（绑定 `whole_repo_tree_sha`, `base_tree_sha`, `precedents_sha`, `config_sha`, `prompt_schema_version`）与 `<fingerprint_hex>.json`；任一指纹变动、提示词契约版本升级或传入 `--no-cache` 立即清空重建。`prompt_schema_version` 由 Spec 21 引入，Spec 22 递增至 `3`，Spec 23 因条件工具主审、五分支路由、吸收透镜与静态诊断摘要再次递增至 **`5`**（旧缓存自动失效并重建）；任何后续提示词结构、透镜职责边界或 `<cr_execution_override>` 契约变更都必须递增该内部常量。
  - `sessions/<session-id>/session.json`：会话与 **Finding** 账本（同目录临时文件 + `os.Rename` 原子替换；每条 `Finding` 维护可选 `history[]` 保存历轮状态与精简问答原文，支撑 ADR-0009 无状态 Round 2..N 仲裁；持久化 `resolved_spec_path`、可选 `resolved_spec_paths`（Spec 21，缺失时回退单元素 `[resolved_spec_path]`）、全会话 Token 账本 `cumulative_input_tokens` 与 `cumulative_output_tokens`（严格累计包括失败轮次、多批主审、`spec` 增量重审、`final_check` 与重试在内的同会话全部 `runner_invocation` 消耗，终态 `outcomes.jsonl` 的 `(total_input_tokens, total_output_tokens)` 与 `events.jsonl` 求和恒等）以及会话级输入预算重置基线 `token_budget_reset_input_tokens`（仅由会话级 `cr resolve <session-id> --action uphold` 针对 `token_budget_exceeded` 写入为当时 `cumulative_input_tokens`；后续预算判断使用 `cumulative_input_tokens - token_budget_reset_input_tokens`，而 `outcomes.jsonl` 与持久化累计字段保留全会话原始总量不回退），并持久化 Spec 22 实证闭环三字段 `pending_empirical_failure`、`empirical_failure_targets`、`pending_empirical_failure_strikes` 等字段）
  - `sessions/<session-id>/replay/`：可选离线重放捕获目录（Spec 21；仅当 `CR_CAPTURE_REPLAY=1` 且未传 `--no-telemetry`/遥测启用时生成，经 `*os.Root` 原子写入脱敏工件；单文件 `<= 512 KiB`、单会话 `<= 8 MiB`，超限停写并向 `stderr` 输出单行诊断且不影响退出码；默认关闭时不创建该目录，随既有 `max_sessions_bytes` 64 MiB 会话 GC 自动回收）。目录布局：`round-<k>/lens-report-<NNN>.json`（原始 **Review Lens** 报告）、`round-<k>/candidate-clusters.json`（可用时的候选簇快照）、`round-<k>/lead-input[-<label>].txt` 与 `round-<k>/lead-output[-<label>].json`（**Lead Reviewer** 输入/输出）；离线读取入口为 `internal/replay`（`LoadBundle` / `LoadRound` / `LoadLensReports` / `LoadFromFS`，零模型零 Token 纯离线回放）；离线聚类重算入口为 `internal/reviewer` 的 `RunLeadPrepass` / `ReplayLeadPrepass` / `ReplayLeadPrepassRound`（从历史原始报告零 Token 重算规范化、引证预校验、判例绑定与不跨批连通聚类）
  - `sessions/<session-id>/round-<k>.patch`：`Net Diff`；`round-<k>.delta.patch`：`Round Delta Diff`（`k >= 2`）；`round-1.shard-<m>.patch`：Round 1 内部多 **Review Shard** 并发补丁
  - `sessions/<session-id>/tmp.index`：当轮临时 `GIT_INDEX_FILE`（`defer` 清理）

---

## 三、`config.yaml` 完整键树

```yaml
version: 1
session:
  max_rounds: 12
  heavy_rewrite_ratio: 0.40
  max_untracked_file_bytes: 1048576   # 1 MiB
  rebuttal_reject_limit: 2
  stalled_fix_limit: 3
  shard_max_diff_bytes: 65536         # 单 Review Shard 有效 Diff 字节上限 64 KiB（Spec 18）
  shard_max_files: 45                 # 单 Review Shard 文件数上限（Spec 18）
  max_input_tokens: 0                 # 可选会话累计 Input Tokens 硬上限（0 默认关闭仅告警，超限转 ESCALATED，Spec 18）
  keep_runner_sessions: false         # false 时自动回收无头 agy 临时/已结案会话；true 保留供排障
  max_kept_sessions: 20               # 当前 worktree 保留历史会话上限（0 关闭按场数裁剪，Spec 14）
  max_sessions_bytes: 67108864        # 当前 worktree 保留历史会话总字节水位 64 MiB（0 关闭，Spec 14）
  orphan_worktree_grace: 168h         # 已销毁孤儿 worktree 回收宽限期 7d（0s 关闭，Spec 14）
spec_paths: []                        # 可选显式规格文档路径列表
concurrency: 10
models:
  heavy:
    # runner: agy                       # agy | codex | qoder | claude；默认管辖 architecture，并在未显式锁定 lead_reviewer 时承载所有 heavy 决策（上下文窗口 < 64k 直接报错拒跑）   # 与 models.{heavy,light} 二选一：显式配置会覆盖 tier
    # model: gemini-4-carbon-high       # 未显式锁定 lead_reviewer 时，Round 1 heavy 触发批与 Round 2..N 高风险复核一律解析并使用 models.heavy（含异构 Runner 切换）；纯 light 簇默认仍用本档位（内部校准常量初值 false，零配置键）   # 与 models.{heavy,light} 二选一：显式配置会覆盖 tier
    # pricing:                        # 可选：自定义单价（美元 / 1M tokens）；缺省使用内置公开价（exact）或档位参考价（estimated）
    #   input_per_1m: 2.50
    #   cache_read_per_1m: 0.25
    #   cache_write_per_1m: 3.125
    #   output_per_1m: 12.50
  light:
    # runner: agy                       # 默认管辖 spec / standards / correctness / simplification / security / verification   # 与 models.{heavy,light} 二选一：显式配置会覆盖 tier
    # model: gemini-helium-high   # 与 models.{heavy,light} 二选一：显式配置会覆盖 tier
    # pricing:
    #   input_per_1m: 0.50
    #   cache_read_per_1m: 0.05
    #   cache_write_per_1m: 0.625
    #   output_per_1m: 2.50
runners:
  claude:                             # 可选：Claude Code 无头端点与并发隔离（Spec 19）
    settings: ""                      # 可选：独立 --settings 文件路径（支持 ~/）
    api_key_env: ""                   # 可选：宿主机环境变量名（运行期注入子进程 ANTHROPIC_AUTH_TOKEN，config 不存明文密钥）
    env: {}                           # 可选：非敏感环境变量覆盖（如 ANTHROPIC_BASE_URL）
    bare: false                       # true 时附加 --bare 剥离日常 CLAUDE.md/Hooks/LSP
    max_concurrency: 5                # 按 Runner 独立限制并发子进程数
lead_reviewer:
  # runner: agy                         # agy | codex | qoder | claude（qodercli 别名归一化为 qoder；二进制按 qodercli -> qoder 解析）   # 与 models.{heavy,light} 二选一：显式配置会覆盖 tier
  # model: gemini-4-carbon-medium       # 显式配置 lead_reviewer.{runner,model} 时 Round 1 与 Round 2..N 始终严格锁定显式值、不做自动档位/ Runner 切换；未显式锁定时按决策路由 models.heavy / models.light；切换非 agy runner 且未显式配 model 时自动清空   # 与 models.{heavy,light} 二选一：显式配置会覆盖 tier
  timeout: 600s                       # Lead Reviewer 深度仲裁/多轮增量独审及 cr learn 蒸馏默认超时上限
lenses:
  spec:
    enabled: true
    # tier: light                     # 可选："heavy" | "light"（显式覆盖所属模型档位；reasoning_effort 由内部决定，不暴露配置项）
    axis_focus: spec                  # spec | standards（多子轴 Skill 专用）
    sandbox_mode: repo-read-only
    # runner: agy   # 与 models.{heavy,light} 二选一：显式配置会覆盖 tier
    # model: gemini-helium-high         # 其余 6 路内置与自定义 agy 技能 Lens 默认 gemini-helium-high；切换非 agy runner 或配置 command 且未显式配 model 时自动清空；显式设 ""（含 ~/.cr/lenses/<id>.md frontmatter）则沿用 Runner CLI 默认模型   # 与 models.{heavy,light} 二选一：显式配置会覆盖 tier
    timeout: 300s
    # 默认使用内置静态去壳 vendored 基线（若存在 ~/.cr/lenses/<id>.md 则优先加载）。
    # skill 与 command 两个维度完全正交，可独立或组合配置：
    # skill: code-review              # 显式挂载外部 Skill 名称（按 .agents/skills -> .claude/skills -> .qoder/skills -> ~/.agents/skills -> ~/.claude/skills -> ~/.qoder/skills 解析）或直接文件路径
    # command: ["custom-cli", "-p"]   # 自定义执行器进程（不配 skill 时为独立原生审查命令，配 skill 时经 stdin 传 <cr_lens_instructions>）
  architecture:
    enabled: true
    always: false                     # false 时基于 4 类确定性结构信号自动激活
    paths: []
    sandbox_mode: repo-read-only
    # runner: agy   # 与 models.{heavy,light} 二选一：显式配置会覆盖 tier
    # model: gemini-4-carbon-high       # architecture 透镜在 agy 下内置默认（四平面深层证伪）   # 与 models.{heavy,light} 二选一：显式配置会覆盖 tier
    timeout: 600s
  security:
    enabled: true
    always: false                     # false 时仅在命中 paths 敏感 Glob 时激活
    paths: ["**/auth/**", "**/sql/**", "**/api/**", "go.mod", "package.json", "Cargo.toml"]
    sandbox_mode: repo-read-only
  verification:
    enabled: true
    sandbox_mode: ephemeral-worktree-exec
    timeout: 300s
  native_codex:                       # 示例：挂载原生只读评审子命令（command 单独使用）
    enabled: false
    command: ["codex", "review"]
verification:
  test_cmd: ""                        # 可选显式覆盖测试命令
  env: {}                             # 可选只读测试环境变量
  timeout: 300s
telemetry:
  enabled: true
  max_file_bytes: 20971520            # 20 MiB
```

> **内置 `qoder` Runner 无头执行契约（Spec 17）**：支持 `runner: qoder` 与别名 `qodercli`（统一归一化为 `qoder`，二进制按 `qodercli` → `qoder` 解析）；强制传入 `--strict-mcp-config`、`--permission-mode dont_ask` 与只读锁定工具集（`repo-read-only` 仅允许 `Read,Grep,Glob`）；因 `qodercli` 缺少原生 OS 沙箱标志，`ephemeral-worktree-exec` 在启动子进程前 Fail-Closed 返回 `runner.ErrSandboxUnavailable` 并由验证执行器映射为 `warnings[].code = "verification_env_unavailable"`；支持 `--add-dir`（`ReadOnlyDirs`）、显式配置时才传 `-m`、`--output-format json -p`（经 `stdin` 传递 prompt 并防护前导 `/`）；临时调用附加 `--no-session-persistence`（从不调用 `--delete-session`）；`--resume <token>` 经严格白名单正则 `^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$` 校验；即使退出码为 `0`，JSON `is_error: true` / `status: "error"` 仍熔断报错；非零退出且 `stderr` 为空时从 `stdout` 提取脱敏根因（如 `Not logged in · Please run /login`）。`cr skill setup|remove` 同步管理 `~/.qoder/skills/cr` 软链。

> **内置 `claude` Runner、`heavy`/`light` 路由与前缀对齐内联契约（Spec 19 / [ADR-0010](./adr/0010-heavy-light-model-tiers-and-prefix-aligned-shard-inlining.md)）**：支持 `runner: claude`（通过 `cmd.Dir` 设工作目录、绝不使用 `-w` 与 `-m`；固定传入 `--strict-mcp-config --disable-slash-commands --no-chrome --permission-mode dontAsk --permission-prompts none --output-format json -p` 与 `--model <model>`，Prompt 经 `stdin` 传输）；`repo-read-only` 硬锁 `Read,Grep,Glob`，`ephemeral-worktree-exec` 禁用进程内 `Write`/`Edit` 并通过 `0600` 临时 `--settings` 强制开启子命令 `Bash` OS 内核沙箱（`failIfUnavailable: true`、`allowUnsandboxedCommands: false`、写范围锁死 `/tmp/cr-verify-*`、禁外网放回环，沙箱不可用降级 `verification_env_unavailable`）；`models.heavy` 任意角色解析到 `< 64k` 上下文窗口直接报错拒跑（`exit 1`）；推理等级（六路内置 `light` 透镜 `high`、常规 `heavy` `medium`、`architecture`/反驳/终检 `high`）与单向向下窗口钳位（`>= 200k` / `128k` 含未知模型兜底 / `64k`）均收口于程序内部；常规分片 Prompt 将共享 `<cr_diff_manifest>` 与 `<cr_inline_shard_diff>`（`<= 64 KiB` / 窗口下钳，`[D]` 文件保留 `<= 2 KiB` 顶层声明骨架）置于 `lens_id` 之前打通跨透镜 Prefix Cache；Token 采集按 `modelUsage` 跨轮汇总四桶（`uncached_input_tokens`、`cache_write_tokens`、`cached_tokens`、`output_tokens`）并核算 `cost_usd`（`exact` / `estimated`），仅用于遥测展示，不设费用熔断。

> **Shard Context Pack 与分类轮次上限契约（Spec 20 / [ADR-0011](./adr/0011-deterministic-shard-context-pack-over-runtime-exploration.md)）**：shard 级静态透镜的 `<cr_inline_shard_diff>` 由 `<cr_shard_context complete="true|false">`（内含 `<cr_diff>`、`<cr_scope form="full|hunk_window">`、`<cr_callers>`、`<cr_unexpanded>`）取代，仍位于 `lens_id` 之前；同一 shard 预算取全部 shard 透镜下钳上限的最小值（light 基准 `64 KiB eff`），每 shard 只编译一次；删除 `MANDATORY TOOL RULES`。`RunRequest.MaxTurns` 初值：技能透镜物理锁 `DisableTools: true` 时强制 `MaxTurns = 1`（防止无工具模型在幻觉工具调用后空转第 2 轮），开放工具时 shard 静态透镜 Pack 完整 `4` / 不完整 `8`，`spec` 规格与 diff 均内联 `4`（或零工具锁定时 `1`） / 全波 diff 完整内联且仅含精确路径 `omitted_spec_docs` `6`（最多 `1` 轮并行 `Read`） / 否则 `12`，`architecture` 分片与权威文档均完整 `2` / 含精确路径遗漏项或需查远端分片文件 `2`（保留只读工具，`1` 轮并行 `Read` + `1` 轮综合输出），`verification` 不设（`0`，不限，仅靠超时）；**Lead Reviewer** Round 1（Spec 21 原状；Spec 23 起改为条件工具核验：可执行候选/外部回退开放工具 `MaxTurns=6`，仅自证干净重模型或风格 advisory 批保持 `DisableTools: true`/`MaxTurns=0`，见 §六），Round 2..N 验证包完整且无截断时 `DisableTools: true`、`MaxTurns: 0`，`IsFinalCheck` 或存在截断时 `DisableTools: false`、`MaxTurns: 0`（最多 `1` 轮并行 `Read`，由工具策略约束；`0` 表示不设轮次上限，避免截断 `--json-schema` 内部校验轮次）。以上均为内部常量，按 p99 校准，目标触顶率 `<= 2%`。`stats/events.jsonl` 的 `runner_invocation` 新增可选字段 `max_turns`、`ctxpack_complete`、`ctxpack_r0_bytes`、`ctxpack_r1_bytes`、`ctxpack_folded`、`ctxpack_unexpanded`、`ctxpack_parse_fallbacks`、`spec_docs_bytes`、`spec_docs_omitted`。`spec` 透镜以 `<cr_spec_docs complete="true|false">` 内联已解析规格正文（复用权威文档双上限装箱，基准 `32 KiB eff / 48 KiB raw`，放不下的列入 `omitted_spec_docs`），全波 diff 不超过 light 内联上限时一并内联。

> **四角色规格分层、同片内聚架构分片、聚类零工具主审与按需规格重审契约（Spec 21 / [ADR-0012](./adr/0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md)）**（Spec 26 起由 §八 精化：聚类行距改 `6` 行，摘要上限改 `750B` 且需 `failure_scenario`/`Fix:` 闭环，`advisory` 上限改 `15` 并对活跃 `open|partial` 项做会话级重排，Lead Round 1 改三态举证倒置与闭合覆盖校验；下列 `±20`/`400`/`10`/`lead_advisory_dropped` 为 Spec 21 历史口径）：零新增 `config.yaml` 键、不新增 `Finding.status` 枚举值。四路分片静态透镜移除 `spec_paths` / `spec_boundary_paths`（`simplification` 在 `<cr_execution_override>` 写入 `0` 字节排他边界指令，`security` 保留 `project_trust_boundary`），并将全波字节一致的 `<cr_global_header>`（`<= 6 KiB eff`）置顶至 `snapshot_patch_path` 之前；静态分片波按 **Shard-Major** 顺序派发以保同分片跨透镜 KV 前缀缓存命中；`spec` 仅含 `omitted_spec_docs` 且全波 diff 完整内联时 `MaxTurns = 6`。`architecture` 修复全波 `<cr_diff_manifest>` 覆盖缺陷，多分片采用三层前缀对齐结构（`<cr_arch_global_skeleton>` `<= 24/14/8 KiB eff` + `<cr_authority_docs>` `<= 32/20/12 KiB eff` + 规格-代码同片全文 `<cr_arch_shard_payload>` `120/72/36 KiB eff` / `180/108/54 KiB raw` + `12/8/4 KiB` 跨片 1-hop `R1`，被 `>= 3` 片引用的枢纽 `T0` 文档按章节切片或仅留摘要且复制膨胀 `<= 25%`，`100%` 保留函数体 diff），`MaxTurns` 为 `2`（完整或含遗漏项，后者保留只读工具限 `1` 轮并行 `Read` + `1` 轮综合输出），输出强制单根因精简结构化。**Lead Reviewer** 前置由 Go 零 Token 执行双轨候选规范化（兼容 [ADR-0007](./adr/0007-mountable-sota-skill-lenses-with-vendored-baseline.md) 外部 `SKILL.md` 自由 Markdown）、引证/邻近性校验、路径作用域 **Precedent** 绑定、同文件 `±20` 行/同符号/跨包 `1-hop` 调用边连通聚类并按包分批（`<= 64 KiB eff`，同簇永不跨批，废除标题全等 `findMatchingFinding`）；Round 1 使用 `DisableTools: true`（`MaxTurns: 0`）+ 每簇由只读 `TreeSHA` 提取的局部 `R0` 片段（`<r0_snippet>`，带 `-`/`+` 标记，`<= 6 KiB eff`，彻底取代全量 `<net_diff>`）；提示词固化阻塞准入三要件与单根因精简契约（标题 `<= 80` 字符、摘要 `<= 400` 字节、证据 `<= 2` 段引用），Go 侧对 Lead 归一化产出的超长标题/摘要执行安全空白折叠与 UTF-8 安全截断（Round 1 与 Round 2..N 均适用）；`advisory` 每会话封顶 `10` 条（按多透镜共识数降序 > 具具体规则/规格或证据引用 > 路径与起始行号字典序截留，被丢弃数量计入 `lead_advisory_dropped`；线上 `status` 保持 `"open"`，彻底移出 Round 2..N `<findings_ledger>` 与 `<closed_findings_anchors>`，仅 `IsFinalCheck` 终检附 `<advisory_dedupe_hints>` 单行 `file:line | title` 去重提示且不重发摘要与证据）；Round 2..N 每次 **Lead Reviewer** 调用均记录 `<findings_ledger>` 区块实际字节数到 `prompt_ledger_bytes`；Round 2..N 非终检不再注入整段 `<delta_diff>`，改为按每条待审阻塞 **Finding**（`open`/`partial`）组装独立 `<verification_packet finding_id="...">`（历史摘要 + **Author Agent** 响应 + 触及原文件与相关测试/引用文件的 delta hunk + 相关 `<cr_empirical_test_run>` 摘录），其他未归属增量总计 `<= 16 KiB` 时附 `<unowned_delta_summary>` 精简摘要、超限截断并开放工具；验证包完整且无截断时 `DisableTools: true`/`MaxTurns: 0`，`IsFinalCheck` 或存在截断时 `DisableTools: false`（最多 `1` 轮并行 `Read` 提示）；`finding_updates` 仅输出本轮待审阻塞项的状态变化；并跨所有 Runner 按决策粒度解析（Runner + Model 成对切换）`models.heavy` / `models.light`：显式锁定 `lead_reviewer.{runner,model}` 时 Round 1 与 Round 2..N 始终严格尊重显式配置；未锁定时 Round 1 批含任一 heavy 档位候选、跨透镜极性冲突或权威/判例免疫裁决强制 `models.heavy`（`lead_tier_reason` 分别为 `heavy_source_candidate` / `cross_lens_conflict` / `authority_or_immunity`），纯 light 批记 `pure_light_cluster` 并由内部校准布尔常量控制是否降档 `models.light`（初值 `false`，即仍用 `models.heavy`，零新增配置键）；Round 2..N 凡 `IsFinalCheck`、`action: "rebut"`、未闭环 heavy 来源阻塞 Finding、实证沙箱硬失败、增量触及 Tier 0 文档或触发按需 `spec` 重审、增量架构结构信号或删除测试声明均强制 `models.heavy`，其余例行 `fix` 核验跨全部 Runner 统一路由 `models.light` 并记 `routine_fix_verification`。`stats/events.jsonl` 的 `runner_invocation` 新增可选字段 `prompt_global_header_bytes`（`architecture` 取 `<cr_arch_global_skeleton>` 跨度）、`prompt_authority_bytes`、`prompt_payload_bytes`、`prompt_ledger_bytes`、`lead_raw_candidates`、`lead_valid_candidates`、`lead_clusters`、`lead_merged_findings`、`lead_advisory_dropped`、`lead_tier_reason`（保持既有脱敏白名单校验，未设置时省略；prompt 区块字节数按对应 XML 标签完整跨度统计，`prompt_payload_bytes` 统计主载荷区块如 `<cr_inline_production_diff>` / `<cr_arch_shard_payload>` / `<cr_shard_context>` / `<cr_spec_docs>`+`<cr_diff>` / `<candidate_clusters>`+`<lens_reports>`+`<net_diff>` / `<verification_packet>`，`prompt_ledger_bytes` 统计 `<findings_ledger>`；`lead_tier_reason` 取值含 `heavy_source_candidate` / `cross_lens_conflict` / `authority_or_immunity` / `pure_light_cluster` / `routine_fix_verification` 及高风险复核触发原因）；`stats/outcomes.jsonl` 新增可选字段 `near_duplicate_pairs`（终态账本内同文件行区间 `±20` 行重叠且透镜集合不同的未合并 Finding 对总数）、`near_duplicate_rate`（`near_duplicate_pairs / len(findings)`，无 Finding 时为 `0`）、`arch_cross_boundary_rate`（来源含 `architecture` 的 Finding 中引用 `>= 2` 个代码模块或“文档+实现”的占比，无 `architecture` Finding 时为 `0`）与 `late_blocking_findings`（`opened_round > 1` 的 `blocking` Finding 与终检对首轮已审且后续未改动文件新报非安全/非数据丢失阻塞项降级为 `advisory` 并标记 `late_blocking: true` 的条数）。

---

## 四、CLI `--json` 输入与输出载荷契约

开启 `--json` 时，`stdout` 仅输出单一合法 JSON 对象，诊断与进度日志一律输出至 `stderr`。`cr guide` 动态打印的协议必须与本节保持一致，并在文本与 `--json` 的 `workflow_loop` 中明确引导 **Author Agent**：当阻塞 **Finding** 与未改 `ADR`、成文规范或生效 `Spec` 的明牌权衡冲突，或存在客观事实误读时，优先提交附精确证据的 `action: "rebut"`（非占优路线分叉提交 `action: "escalate"`），避免盲目顺从改坏既有设计。

### 4.1 会话主响应信封（`cr start` / `cr reply` / `cr status` / `cr resolve --json`）

```json
{
  "schema_version": 1,
  "session_id": "sess_20261222_01",
  "session_status": "ACTIVE",
  "exit_code": 10,
  "round": 1,
  "base_ref": "origin/main",
  "tree_sha": "<40-char-sha>",
  "empty_diff": false,
  "resolved_spec_path": "docs/specs/01-review-session-and-cli/spec.md",
  "resolved_spec_paths": ["docs/specs/01-review-session-and-cli/spec.md"],
  "counts": {
    "blocking_open": 1,
    "blocking_fixed": 0,
    "blocking_escalated": 0,
    "advisory_total": 1
  },
  "escalation_reason": null,
  "pending_empirical_failure": false,
  "empirical_failure_targets": [],
  "pending_empirical_failure_strikes": 0,
  "findings": [
    {
      "id": "F-001",
      "severity": "blocking",
      "status": "open",
      "lenses": ["correctness", "verification"],
      "file": "pkg/store/cache.go",
      "start_line": 42,
      "end_line": 58,
      "title": "并发写入 map 未加锁导致竞态崩溃",
      "summary": "Write 路径直接操作共享 map。 Fix: 加锁并覆盖所有写出口。",
      "failure_scenario": "并发调用 Write -> 同时写 map -> runtime fatal error",
      "evidence": "go test -race ./pkg/store 触发 WARNING: DATA RACE at cache.go:47",
      "verdict": "confirmed",
      "impact": "crash",
      "source_cluster_ids": ["C-001"],
      "source_hunters": ["primary-heavy:heavy-01"],
      "cluster_max_priority": 1,
      "cluster_max_confidence": 0.88,
      "rule_or_spec_ref": "CODING_STANDARDS.md#3",
      "requires_verification": true,
      "verification_level": "new_regression_test",
      "opened_round": 1,
      "rebuttal_reject_count": 0,
      "stalled_fix_count": 0,
      "human_guidance": null,
      "last_reviewer_note": null
    }
  ],
  "suppressed_by_precedent": [
    { "precedent_id": "hot-path-manual-sql", "lens": "standards", "reason": "命中作用域豁免判例", "file": "src/hot-path/query.go", "start_line": 4, "end_line": 6 }
  ],
  "candidate_precedents": [
    { "id": "cand_001", "kind": "exemption", "scope": ["src/hot-path/**"], "source": "rebuttal" }
  ],
  "lens_runs": [
    { "lens": "spec", "status": "ok", "resolved_source": "vendored", "duration_ms": 18200 },
    { "lens": "architecture", "status": "skipped", "resolved_source": "vendored", "duration_ms": 0, "skip_reason": "no_architectural_signals" }
  ],
  "warnings": [
    { "code": "spec_source_not_found", "message": "...", "lens": "spec" }
  ],
  "next_action_hint": "请修复 F-001 并运行测试，通过 cr reply 提交验证输出或附依据的 Rebuttal。"
}
```

> Spec 26 起，`Finding` 新增可选字段 `failure_scenario`、`verdict`、`impact`、`source_cluster_ids`、`source_hunters`、`cluster_max_priority`、`cluster_max_confidence`（后者由 Go 从来源 cluster 填充，不要求 LLM 直接输出），并持久化于 `session.json`；Round 2 delta Finding 的 `failure_scenario`/`priority`/`confidence` 为可选。`LeadRound1JSONSchema` 的 `new_findings` 不要求模型回传 `source_hunters`/`cluster_max_*`，由 Go 按 `source_cluster_ids` 填充。

标准 `warnings[].code` 枚举：`"spec_source_not_found"`、`"lens_timeout"`、`"lens_failed"`、`"verification_env_unavailable"`、`"orphan_precedent_scope"`、`"unpromoted_precedents"`、`"skipped_untracked_files"`、`"corrupt_telemetry_lines"`、`"high_token_amplification"`、`"lens_max_turns"`（Spec 20：透镜触及轮次硬上限后经零工具收尾重试产出报告，内容未完成核查）、`"spec_blob_compare_failed"`（Spec 21：`cr reply` 只读 Git 对象比对 `Spec` Blob 或生成 `<spec_delta_diff>` 失败时降级告警，不阻塞回复）。
`architecture` 透镜激活时，触发的确定性结构信号列表（`design_doc_change` | `topology_or_manifest_change` | `contract_or_boundary_change` | `substantial_code_rewrite` | `explicit_config`）同时记录于 `<cr_knowledge_pack>` 与本地遥测事件 `stats/events.jsonl`（`runner_invocation.architecture_signals`）；跳过时记录 `lens_runs[].skip_reason: "no_architectural_signals"`。`architecture` 触发零工具单轮超时兜底重试时，遥测 `stats/events.jsonl` 的 `runner_invocation.skip_or_error_code` 记录 `"zero_tool_retry_ok"` 或 `"zero_tool_retry_failed"`。Spec 20 将同一零工具重试推广到 `claude` 轮次触顶：首个调用事件记 `status: "error"`、`skip_or_error_code: "max_turns_exceeded"`，重试事件沿用上述两个值。

标准 `lens_runs[].skip_reason` 枚举：`"disabled"`、`"path_filter"`、`"no_code_changes"`、`"no_architectural_signals"`、`"no_documented_standards"`、`"no_exec_verify"`、`"no_verification_executor"`；同一原因码同步记录于 `stats/events.jsonl` 的 `runner_invocation.skip_or_error_code`。**Spec 23 精确 `standards` 跳过矩阵**：仅当 `CanonicalDocs.HasExplicitStandards()` 为假（`CODING_STANDARDS.md`/`AGENTS.md`/`CLAUDE.md`/`GLOSSARY.md`/ADR 均不存在）且当前分片未命中任何 `rule` **Precedent** 时，`standards` 确定性跳过（`0` 次 `Runner` 调用、原因码 `"no_documented_standards"`）；与 `simplification` 开关解耦，`README.md`/`CONTRIBUTING.md`/`docs/architecture-blueprint.md` 不单独激活 `standards`。

**Spec 22 共享证据范式化与多批 Round 2..N 编排**：Round 1 与 Round 2..N **Lead Reviewer** 提示词将 `<shared_evidence>` 与 `<findings_ledger>`、`<candidate_clusters>` / `<verification_packets>` 设为顶层同级兄弟块，任何被引用的 `R0`、`DeltaDiff` 或 `<cr_empirical_test_run>` 字节区间在每个实际发出的批次 `Prompt` 内至多出现 `1` 次；决策项通过可读外键 `id@path:start-end` 引用，Round 2..N 归属链严格限定为同 `File`/`OldPath` hunk、精确 `CohesiveStem` 同目录配对测试与修改精确变更符号标识符的 hunk。Round 1 候选批与 Round 2 验证批均硬锁 `<= 64 KiB eff` 且 `<= 15` 个决策项，超限按不相交 **Finding** 拆批并在原 `Findings` 顺序上确定性合并 `finding_updates`，孤立 `DeltaDiff` hunk 与 `SpecRerunReport` 仅在尾批或独立 `delta_sweep` 批审视一次，跨批 `delta_new_findings` 按 `(File, StartLine, EndLine, normalizedTitle)` 去重后再走豁免守卫与 `AdvisorySessionCap`，每批独立路由与调度 `ReasoningEffort` 并汇总 Token；单条巨型 **Finding** 连同必需证据超过 `64 KiB eff` 时独占 `1`-item 批，内联锚点邻域 hunk 并附精确未展开行范围指针，仅该溢出批开启只读工具（`EnableTools: true`, `MaxTurns = 4`）。`round-<k>/candidate-clusters.json` 升级为 `snapshot_version: 2`（顶层去重 `shared_r0` 表 + 簇级 `r0_refs`），离线读取器兼容 `v1` 内嵌 `code_snippet_r0` 格式。`stats/events.jsonl` 的 `runner_invocation` 新增可选字段 `prompt_shared_evidence_bytes` 与 `prompt_verification_packets_bytes`，`prompt_ledger_bytes` 仅统计 `<findings_ledger>` 区块字节。

**Spec 22 前置风险守恒漏斗、混合锚点问题级豁免与结构化实证门禁契约**：
- **Round 1 入批前风险守恒漏斗**：候选簇在分批前分为受保护簇（含 `>= 1` 条 `blocking`、或 `>= 2` 个不同 **Review Lens** 共指、或含 `architecture`/`spec`/`correctness`/`security`/`verification` 任一透镜候选）与未受保护簇（仅单透镜 `simplification`/`standards` 纯 `advisory`）。受保护簇 `100%` 全量入批；未受保护簇按归一化规则/标题词干去重并按证据完整度排序后前置截断至 `2 × AdvisoryCap`（`20` 条），去重与截断数量一并计入既有 `lead_advisory_dropped` 遥测。`LeadPrepassFunnel.advisory_dropped` 记录该前置漏斗丢弃数。
- **问题级（Issue-Atomic）豁免原子抑制与混合锚点隔离**：预处理先为每个候选计算行级 `matched_exemption_ids`（路径作用域 + 行锚点窗口），簇头顶置 `<matched_precedents>` 并在 `<candidate_cluster>` 头部写入 `exemptions="id1,id2"` 绑定路径命中且行锚点匹配的生效 `exemption` **Precedent**；**禁止仅凭共享宽泛函数 `Symbol` 将 `matched_exemption_ids` 不同的同文件候选并入同一簇**（同锚点多透镜共报如 `abl-02` 集合一致仍正常合并）。**Precedent** 可选 `line_start`/`line_end` frontmatter 字段或 `path:start-end`/`path:line` Scope 后缀声明行锚点窗口，未声明时按全文件路径作用域覆盖。豁免守卫核实 `precedent_id` 对应生效 `exemption` **Precedent**、路径作用域命中且合并 **Finding** 的 `[start_line, end_line]` 落在豁免锚点覆盖窗口内后**整体移除合并 Finding**（不再逐透镜标签剥离），并拒绝一键抹除横跨豁免行与远端非豁免行的超宽跨度 Finding。
- **结构化按包实证门禁**：`ReplyVerificationOutcome` 与 `ReplyTestLayerResult` 在未截断原始输出流上解析并暴露 `passed_scopes`、`failed_scopes` 与 `unattributed_failure`；Go 作用域统一映射为仓库相对包目录（如 `pkg/a`，根包为 `.`），支持 `ok`、`FAIL`、`? [no test files]` 包摘要及 `changed_tests`/`impacted_packages` 多层级汇总。非 Go 作用域同步解析常见结构化摘要：pytest `-v` 的 `path::test PASSED|FAILED` / 汇总行与 cargo `Running <file>.rs` + `test ... ok|FAILED` 行，并按 `tests/`、`__tests__/`、`test_*`、`*_test.*`、`*.test.*` 等约定将生产目标目录与配对测试目录映射为显式作用域；无法解析的非 Go 输出保持无作用域 fail-closed `partial`。`verification_level != "none"` 的 `fixed` 候选项仅当 `!unattributed_failure` 且目标文件所属作用域与配对测试作用域均显式位于 `passed_scopes` 且不在 `failed_scopes` 时闭合为 `fixed` 并退出下轮 `<verification_packet>`；`explicit_test_cmd` 失败、跨包 `[build failed]`/`[setup failed]`、超时及非 Go 解析异常一律 fail-closed 钳制为 `partial`。
- **`PendingEmpiricalFailure` 双向状态机与会话级 `cr resolve`**：零新增 `Finding.status`。`ReplyRoundResult` 回传 `empirical_verification_performed`/`empirical_verification_passed`/`empirical_failure`/`empirical_failure_targets`；`session.json` 持久化 `pending_empirical_failure`、`empirical_failure_targets` 与 `pending_empirical_failure_strikes`。仅实际 `hard_failure`/失败实证结果递增 `pending_empirical_failure_strikes`，环境不可用（`env_unavailable`）不视为实证失败、不递增计数；验绿时三字段一并清零。`BlockingOpen == 0 && PendingEmpiricalFailure` 时维持 `ACTIVE`（退出码 `10`）且 `next_action_hint` 指引修复测试后执行 `cr reply <id> --input '{"responses":[]}'`。后续任意 `cr reply` 若无待处理响应但 `PendingEmpiricalFailure == true`，必须重新触发沙箱实证验证（存在新 `DeltaDiff` 时同步走增量审视；零代码改动时 `0` LLM Token 仅跑沙箱测试）；仍失败维持 `ACTIVE / exit 10`。若待重验期间实证被跳过（例如 `empirical_failure_targets = ["unattributed"]` 且无新增改动），按 fail-closed 递增打击计数而非永久停留 `skipped`。当 `stalled_fix_limit > 0 && pending_empirical_failure_strikes >= stalled_fix_limit`（即便 `BlockingOpen == 0 && BlockingEscalated == 0`）升级为 `ESCALATED / exit 20` 且 `escalation_reason = "empirical_verification_stalled"`。会话级 `cr resolve <session-id>`（省略 `finding_id`）与 `token_budget_exceeded` 对称：`--action uphold` 清零打击计数并退回 `ACTIVE` 继续修复，`--action overrule|exempt`（须附 `--note`）豁免实证失败并在无其它开放/升级项时收敛 `APPROVED`。

**Spec 22 Stage D 与内部 `ReasoningEffort` 调度表**：`architecture` 正式启动 Stage D 收窄，提示词仅聚焦 `>= 2` 包依赖拓扑、`T0` 设计规范与 `T1` 实现契约失配、跨轮持久化状态生命周期演进（跨边界引用须提供两侧含扩展名的完整仓库相对路径，纯文档断链归 `standards`），不再保留单包/单跳实现缺陷兜底与交接指令；波次检查点 `prompt_schema_version` 在 Spec 23 递增至 `5` 使旧缓存自动失效。内部三级 `ReasoningEffort`（零新增配置键）：`simplification`（仅 `resolved_source == "vendored"` 强制 `DisableTools: true`；`repo`/`external` 保留只读工具与常规 `MaxTurns`）、非 `T0` 普通文档/配置分片（含零规范仓回退）`standards` 与全部触顶/超时零工具收尾重试 → `"none"`；`T0`/代码 `standards`、全局 `spec` 与常规 Round 1 **Lead Reviewer** → `"medium"`；`architecture`、`correctness`（仅 `< 4 KiB eff`、单文件、零契约/签名变更且 `Complete=true` 微小片降 `"medium"`；内置 `correctness` 与规范完整内联的 `standards` 在 `Complete=true` 时物理锁 `DisableTools: true`）、`security`、`verification` 与含 **Rebuttal**、跨透镜冲突或 `final_check` 的 **Lead Reviewer** → `"high"` 且绝不为 `"none"`。`Complete=true` 零工具 `<cr_execution_override>` 注入单遍前向负向停机契约：沿变更 hunk 与内联 `R0`/`R1` 核验一次，无具体可触发反例即立即输出 `"No issues found."`，禁止对未改动代码做猜测性多轮负向自证。

**Spec 16 & Spec 18 文档语义分类、CJK 双上限与 `Wave Sweep` 单状态机契约**：
- **文档语义分类优先级**（移除 `>= 25` 行启发式）：`T2A`（锁文件）→ 显式 `T0`（`--spec`/`spec_paths`/架构蓝图）→ `T2B`（测试夹具文档：`testdata/`、`fixtures/`、`__fixtures__/`、`__snapshots__/`、`*_test.<docExt>`、`*.snap`）→ `T0`（构建清单含 `CMakeLists.txt`/`requirements*.txt`/`constraints*.txt`，以及路径权威文档如 `docs/specs/**/spec.md`、`docs/test-plan*` 与治理基名）→ 豁免样板叙述文档（`README*`、`CHANGELOG*`、`LICENSE*`、`COPYING*`）→ 结构化标记晋升 `T0`（命中英文或 14 个中文结构标记的非豁免文档）→ 运行时/技能文档资产 `T1`（`SKILL.md`、`skills/`/`vendored/`/`.agents/`/`.qoder/`/`.claude/`/`.cursor/` 或非文档根目录代码树 `.txt` 资产）→ 普通说明文档（在 `<cr_inline_production_diff>` 中硬剔除并计入 `excluded_non_design_docs`，绝不内联进入 Carbon 提示词）。
- **语言无关四层分片隔离（`Review Shard`）**：`Tier 0`（设计/规格/治理/测试方案文档）→ `Tier 1`（全部语言业务源码、配对测试、测试夹具与运行时/技能文档资产，按 `depgraph` 自底向上聚合）→ `Tier 2`（多生态 Manifest/Lockfile 与 CI/根目录配置）→ `Tier 3`（普通/豁免非设计文档，不触发 `architecture`）。跨层强制切分，同层按 `64 KiB eff / 45 文件` 装箱并发执行（`concurrency: 10`）；纯文档分片自动对 `correctness`/`simplification`/`security`/`verification` 记录 `skip_reason: "no_code_changes"`。
- **CJK 双上限字节预算**：`EffectivePromptBytes(s)` 按每个 UTF-8 rune/非法字节计 `min(utf8_byte_size, 2)`；`architecture` 1x 单次内联上限为 `160/96/48 KiB eff`（对应 `240/144/72 KiB raw`），多分片同片装箱器与前置熔断器共用同一窗口下钳双上限（不含跨片 `R1`）：`>=200k`: `120/180 KiB`、`128k`: `72/108 KiB`、`64k`: `36/54 KiB`；三层 `architecture` 前缀对齐结构为骨架 `<cr_arch_global_skeleton>` `24/14/8 KiB eff`（`36/21/12 KiB raw`）、权威文档 `<cr_authority_docs>` `32/20/12 KiB eff`（`48/30/18 KiB raw`）、同片载荷 `<cr_arch_shard_payload>` 加上跨片 `R1` `12/8/4 KiB`；`prompt_global_header_bytes` 对 `architecture` 统计 `<cr_arch_global_skeleton>` 实际跨度。
- **波次全局单例与无状态主审归并（ADR-0009）**：`spec` 与隔离沙箱 `verification`（Go 零 Token 预跑基线 + `5～6` 轮自愈探针）每波次全局各运行 `1` 次；`Lead Reviewer` 统一无状态（`Ephemeral: true`、`ResumeToken: ""`），Round 1 报告总长 `> 96 KiB` 时按 `<= 80 KiB` 分组并行归并再由 Go 确定性去重合并；Round 2..N 折叠已闭环项为单行锚点，非终检不再注入整段 `<delta_diff>` 与 `<net_diff>`，改为逐条待审阻塞 **Finding** 的 `<verification_packet>` + `<= 16 KiB` 未归属增量摘要（超限截断并开放最多 `1` 轮并行 `Read`），终检保留全量 `<net_diff>` 并开放最多 `1` 轮并行 `Read`。
- **前置结构硬熔断（启动子进程前 `< 5ms` 拦截，退出码 `1`）**：① 默认配置下常规透镜禁调含 `"carbon"` / `"opus"` 模型（显式 config/frontmatter 或显式 tier 模型除外）；② `architecture` 内联区 `0` 普通文档 / `0` 锁文件；③ 单波次 `architecture` 分片数受模型窗口钳位后的 dual-cap 约束：`<= max(1, max(ceil(uncovered_eff_bytes / ShardEff), ceil(uncovered_raw_bytes / ShardRaw)))`（Spec 21 起与规格-代码同片 `architecture` 分片装箱器共用同一双上限常量，不含 `<= 12/8/4 KiB` 跨片 `R1`：`>=200k`: `120 KiB / 180 KiB`；`128k`: `72 KiB / 108 KiB`；`64k`: `36 KiB / 54 KiB`）。

### 4.2 `cr reply <session-id> --input <file|->` 请求载荷

```json
{
  "responses": [
    {
      "finding_id": "F-001",
      "action": "fix",
      "summary": "改用 sync.RWMutex 保护共享 map 读写。",
      "verification": {
        "command": "go test -race ./pkg/store",
        "output_summary": "PASS ok pkg/store 0.41s",
        "unverified_reason": ""
      },
      "evidence_refs": []
    }
  ]
}
```

前置硬门禁：① 必须覆盖全部 `open` / `partial` 状态的 `blocking` **Finding**；② `action: "fix"` 且 `requires_verification: true`（等价于 `verification_level != "none"`）时，`verification.command` + `output_summary` 或 `unverified_reason` 至少一侧非空；③ `action: "rebut"` 时 `evidence_refs` 必须非空。
Round 2..N 实证预跑与后置确定性钳制（Spec 12 / Spec 21 / Spec 22）：未开启 `--no-exec-verify` 且存在需验证的 `action: "fix"` 响应时，`cr reply` 在调用 `Lead Reviewer` 前于临时目录 `/tmp/cr-verify-*` 物化最新 `TreeSHA` 执行窄范围两层测试（复用 `verification.timeout`），将真实输出注入 `<cr_empirical_test_run>`；若本轮任一已解析 `Spec` 文件（`resolved_spec_paths` 及本轮新触及显式/自动发现 `Spec`）的只读 Git Blob SHA 较上一轮 `TreeSHA` 变更，`cr reply` 与临时沙箱 `/tmp/cr-verify-*` 单测并发补跑 `1` 次 `spec` 透镜（`models.light`，输入最新 `<cr_spec_docs>`、最新 `<cr_diff>` 与 `<spec_delta_diff>`，指令要求聚焦本轮新增/修改条款并引用精确 `spec_path:start-end`；运行摘要记入当轮 `lens_runs`，报告以 `<spec_rerun_report>` 注入当轮主审）；全部未变化时 `spec` 调用次数为 `0`；`Lead Reviewer` 返回后，若某条 `fix` 项 `verification_level == "new_regression_test"` 且自 `opened_round` 起的累计 Diff 未触及测试且无 `unverified_reason`，强制钳制 `fixed` → `partial`（记录遥测护栏 `"missing_regression_test"`）；若实证结果 `unattributed_failure` 为真或目标/配对测试作用域未显式通过且不在失败集合中，强制钳制 `fixed` → `partial`（记录 `"empirical_test_failed"`，不再按全仓连坐）。

### 4.3 `cr lens list --json` 与 `cr stats --json` 顶层键

- **`cr lens list --json`**：`{ schema_version, lenses: [{ id, enabled, always, paths, resolved_source, origin_path, runner, model, sandbox_mode, axis_focus, compatibility_warnings: [{ code, message }] }] }`
- **`cr stats --json`**：`{ schema_version, window: { since, lens, last, session?, top? }, warnings, sessions: { total, approved, escalated, aborted, avg_rounds, p95_rounds }, latency: { snapshot_p50_ms, context_compile_p50_ms, total_cost_usd, exact_cost_usd, estimated_cost_usd, by_role: [{ role, runs, skipped, timeout_rate, env_unavailable_rate, schema_retry_rate, p50_ms, p95_ms, input_tokens, uncached_input_tokens, cache_write_tokens, cached_tokens, output_tokens, cost_usd, cost_accuracy }] }, lenses: [{ lens, blocking_total, fixed, upheld_then_fixed, rebuttal_accepted, overruled, exempted, precision_at_blocking }], precedents: [{ id, kind, hits, zero_hit }], session?: { session_id, worktree_id?, outcome?: { final_status, total_rounds, total_duration_ms, ended_at }, executed_calls, skipped_calls, billing: { uncached_input: { tokens, cost_usd }, cache_write: { tokens, cost_usd }, cached_input: { tokens, cost_usd }, output: { tokens, cost_usd }, cost_usd, cost_accuracy, visible_output_bytes, output_tokens_per_visible_byte, estimated_visible_tokens, estimated_thinking_tokens, estimated_thinking_ratio }, ctxpack_groups: [{ ctxpack_complete: "true"|"false"|"unset", calls, cost_usd, input_tokens, uncached_input_tokens, cache_write_tokens, cached_tokens, output_tokens, visible_output_bytes }], top_calls: [{ ts, round, role, runner, model, status, cost_usd, cost_accuracy, duration_ms, prompt_bytes, output_bytes, input_tokens, uncached_input_tokens, cache_write_tokens, cached_tokens, output_tokens, ctxpack_complete?, num_turns?, max_turns? }] } }`（`session` 仅由 `cr stats --session <id> [--top <N>]` 输出；`events.jsonl` 与 `outcomes.jsonl` 记录均写入可选 `worktree_id`，聚合按 `(worktree_id, session_id)` 去重）

### 4.4 `cr doctor --json`（Spec 07，纯只读）

`{ schema_version, cr_home, repo_state_dir, checks: [{ category, name, status, message, hint }], summary: { ok, warnings, errors } }`
- `category`：`"git"` | `"config"` | `"runners"` | `"lenses"` | `"precedents"` | `"state_and_sandbox"`
- `status`：`"ok"` | `"warn"` | `"error"`（仅 `summary.errors > 0` 返回退出码 `1`）
- `qoder` 与 `qodercli` 按规范名去重为单一 `runner:qoder` / `runner_probe:qoder` 检查项（优先解析 `qodercli`，回退 `qoder`）；`claude` 输出 `runner:claude` / `runner_probe:claude`，并在 `runners.claude.env` 命中疑似明文密钥键名时发 `StatusWarn`、在任意 `heavy` 角色解析到 `< 64k` 上下文窗口时发 `StatusError`。

### 4.5 `cr eval --json`（Spec 07 / Spec 22，纯 `stdout`）

直接序列化 `internal/eval.SuiteReport`：
`{ schema_version, total_cases, passed_cases, failed_cases, recall, exec_probe_recall, clean_zero_blocking, hollow_rebuttal_rejection, delta_scope_lock_clean, adr_rebuttal_acceptance, precedent_ablation_suppression, precedent_rule_hit_rate, learn_noise_rejection, learn_consensus_recall, learn_scope_tightness, learn_closed_loop_lift, avg_rounds, total_duration_ms, total_input_tokens, total_cost_usd, avg_turns, thresholds, baseline, results, gate_failures, allowed_known_failures, allowed_boundary_failures, unexpected_failures, acceptance_passed, acceptance_gate_failures, case_gate_breakdown, passed }`
- Spec 20：`results[]` 每项新增 `input_tokens`、`num_turns`、`cost_usd`；Runner 不回报时省略对应字段及汇总值
- Spec 22 基线比较：`baseline` 对象新增 `regressed_cases`（基线 `Passed: true` → 本次 `Passed: false` 的用例 ID；基线不存在的新探针仅计自身 `Passed`、不计回归；失败的新探针亦不计回归）与 `newly_passed_cases`（基线 `Passed: false` → 本次 `Passed: true`，以及基线不存在但本次 `Passed: true` 的新探针）
- Spec 22 已知边界故障允许：`cr eval --allow-known-failures <逗号分隔精确 case ID>`（未知、空项或重复 ID 立即 `exit 1`，不发起 Runner 调用）。`ScoreSuite` 默认严格 `passed = (len(gate_failures) == 0 && failed_cases == 0)` 与默认 `cr eval` 退出码语义保持不变；仅当 allowlist 非空时 CLI 以 `acceptance_passed` 决定 `0/10` 退出码。`allowed_known_failures` 记录规范化 allowlist；`allowed_boundary_failures` 仅列 allowlist 中实际 `Passed: false` 的用例（允许用例实际通过时不列入）；`unexpected_failures` 列所有未被 allowlist 覆盖的失败用例；`case_gate_breakdown[]` 每项为 `{ case_id, subset, failure_reasons, affected_gate_metrics }`（受影响门禁指标按排除该用例后聚合指标发生变化的规范化指标名记录）；`acceptance_gate_failures` 为将 allowlist 中实际失败用例从门禁归因中排除后仍存在的阈值/门禁失败；仅当 `unexpected_failures == []` 且 `acceptance_gate_failures == []` 时 `acceptance_passed = true`
- Eval case YAML 字段：`requires_exec_probe: bool`（Round 1 实证探针）与 Spec 22 新增 `no_exec_verify: bool`（默认 `false`；为 `true` 时对 `cr start`/`cr reply` 禁用执行式实证验证，并使仅含 `adversarial_rounds` 的用例不触发嵌套内核沙箱预检，但显式 `requires_exec_probe: true` 仍要求内核沙箱）。`CaseRequiresKernelSandbox` 统一判定 `requires_exec_probe || (len(adversarial_rounds) > 0 && !no_exec_verify)`；`cr eval` 在发起付费调用前通过 `eval.PreflightSandbox` 预检：需要内核沙箱且探针不可用时失败用例 `exit 1`，全为非实证用例时仅输出结构化 `stderr` 告警。CLI `Dependencies.SandboxProbe` 与包级 `eval.RunOptions.SandboxProbe` 均注入同一预检探针（`nil` 时使用真实宿主 `Seatbelt`/`bwrap` 探针并保持严格 fail-closed）。
- `--subset` 合法值：`"positive"` | `"negative"` | `"adversarial"` | `"ablation"` | `"learn"` | `"architecture"`
- `--runner` 合法值：`"agy"` | `"codex"` | `"qoder"` | `"claude"`（兼容别名 `"qodercli"`，归一化为 `"qoder"`）
- 退出码：默认（未传或空 `--allow-known-failures`）`passed: true` → `0`、`passed: false` → `10`；非空 allowlist 时 `acceptance_passed: true` → `0`、`acceptance_passed: false` → `10`；参数/运行错误（含未知或重复 allowlist ID）→ `1`

### 4.6 `cr learn` 系列 `--json`（Spec 08；`precedent` 为隐藏兼容别名）

- **`cr learn --json`（历史 PR 挖掘）**：`{ schema_version, source_mode, prs_scanned, threads_total, threads_filtered, dry_run, candidates: [{ id, kind, scope, title, enforcement_hint, good_example, source, path, source_prs }], skipped_duplicates: [] }`
  - `--runner` 合法值：`"agy"` | `"codex"` | `"qoder"` | `"claude"`（兼容别名 `"qodercli"`，归一化为 `"qoder"`）
  - `source_mode`：`"gh"` | `"input_file"`
  - `enforcement_hint`：`"mechanical_check"` | `"judgment_rule"` | `"adr_decision"`
  - `--input <prs.json>` 单个 PR 结构：`{ number, title, body, merged_at, changed_files: [], reviews: [{ author, is_bot, state, body }], comments: [{ author, is_bot, body }], threads: [{ author, is_bot, path, diff_hunk, body, url }] }`
- **`cr learn list --json`**：`{ schema_version, repo_state_dir, precedents, candidates, warnings }`
- **`cr learn accept <id> --json`**：`{ schema_version, precedent, promotion_hint }`
- **`cr learn reject <id> --json`**：`{ schema_version, id, rejected }`
- **`cr learn rm --json`**：`{ schema_version, dry_run, removed_ids: [], missing_ids: [] }`

### 4.7 `cr upgrade --json` 与 `cr version --json`（Spec 09）

- **`cr version --json`**：`{ schema_version, version, commit, build_date }`
- **`cr upgrade --json`**：`{ schema_version, current_version, latest_version, update_available, upgraded, target_path, asset_name, sha256 }`

---

## 五、`Lead Reviewer` 强制结构化输出 Schema

`id` 与停滞计数一律由 Go 状态机分配维护，禁止交由模型自编。

- **首轮归一化仲裁（Round 1）**：
  ```json
  {
    "new_findings": [
      {
        "lenses": ["correctness"],
        "severity": "blocking",
        "file": "path/to/file.go",
        "start_line": 10,
        "end_line": 20,
        "title": "...",
        "failure_scenario": "具体输入/状态链与错误结果",
        "verdict": "plausible",
        "impact": "data_loss",
        "source_cluster_ids": ["C-001"],
        "summary": "... Fix: 经过反事实闭环自检的根因修复范围",
        "evidence": "非空源码位置/调用链/报错堆栈引用",
        "rule_or_spec_ref": "...",
        "requires_verification": true,
        "verification_level": "new_regression_test"
      }
    ],
    "refutations": [
      { "cluster_id": "C-002", "file": "path/to/file.go", "start_line": 88, "end_line": 92, "title": "...", "reason": "...", "basis": "guard_line", "guard_ref": "path/to/file.go:72" }
    ],
    "merges": [
      { "target_cluster_id": "C-001", "target_title": "...", "source_cluster_ids": ["C-003"], "mechanism_same": true, "trigger_same": true, "fix_same": true }
    ],
    "suppressed_by_precedent": [
      { "cluster_id": "C-004", "precedent_id": "...", "lens": "...", "reason": "...", "file": "path/to/file.go", "start_line": 10, "end_line": 20 }
    ]
  }
  ```
  Hunter 候选与 Lead Round 1 Finding 均必填 `failure_scenario`（`<=300` 字节）；`refutations[].basis` 枚举 `guard_line|type_guarantee|adr_quote|no_mechanism`，前三种 `guard_ref` 必须符合严格语法（快照 `file:line`/`adr:path:line`/`spec:path:line`）；每个 `new_findings.source_cluster_ids` 恰好 1 个 anchor cluster（同 anchor 可拆多条 finding），`merges.target_cluster_id` 必须解析到本批恰好一条保留 anchor Finding（拆分多条 Finding 的 anchor 不可作 target）且 source 不含 target、三要素布尔全真；`suppressed_by_precedent[].cluster_id` 参与覆盖；四类终态集合互斥且并集覆盖全部输入 cluster（含 `C-EMPIRICAL` 合成 cluster）。Go 侧按来源 cluster `MaxPriority` 与 `verdict`/`impact` 确定性归一化 `severity`（`confirmed`: P0/P1 -> blocking，P2 -> advisory；`plausible`: `crash|data_loss|security` -> blocking，其余 advisory）。Round 2 `delta_new_findings` 可携带可选 `failure_scenario`（`<=300` 字节）、`priority`（0–2，缺省 2）、`confidence`（0–1，缺省 0.5），缺省不改变既有状态机与退出码。
- **第 2..N 轮增量复核（Round 2..N）**：
  ```json
  {
    "finding_updates": [
      {
        "finding_id": "F-001",
        "next_status": "fixed",
        "reviewer_note": "...",
        "nominate_precedent": {
          "suggested_id": "...",
          "kind": "exemption",
          "suggested_scope": ["..."],
          "rationale": "..."
        }
      }
    ],
    "delta_new_findings": [
      {
        "lenses": ["lead_reviewer"],
        "severity": "blocking",
        "file": "...",
        "start_line": 1,
        "end_line": 5,
        "title": "...",
        "summary": "...",
        "failure_scenario": "可选：具体输入/状态链与错误结果（<=300 字节）",
        "priority": 2,
        "confidence": 0.5,
        "evidence": "...",
        "rule_or_spec_ref": "...",
        "requires_verification": true,
        "verification_level": "new_regression_test",
        "is_downstream_breakage": false
      }
    ],
    "suppressed_by_precedent": []
  }
  ```
  `delta_new_findings` 返回后仍须经过引擎后置 **Delta Scope Lock** 行区间硬过滤；在 Spec 21 下，当 `delta_new_findings` 指向本轮未改动代码行且来源含 `spec`（或本轮触发 `Spec` 变更重审）时，仅当 Go 引擎解析 `rule_or_spec_ref` / `evidence` 中的 `spec_path:start-end` 并与 `<spec_delta_diff>` 在对应 `Spec` 文件上的变更行区间（扩展至所属最小 Markdown 标题小节范围）确有交集时才豁免增量锁，引用未改旧条款的条目即使标记 `is_downstream_breakage: true` 仍由 `delta_scope_lock_filtered` 拦截。输出经单根因精简规范化（`title <= 80` 字符、`summary <= 750` 字节（Spec 26 由 `400` 字节放宽；Lead Round 1 与 Hunter 的 `summary` 须以经过反事实闭环自检的 `Fix:` 收尾，Round 2 delta 保持既有状态机、`Fix:` 非强制，可选 `failure_scenario`/`priority`(0–2 默认 2)/`confidence`(0–1 默认 0.5)）、`<= 2` 段证据引用），`advisory` 每会话保留上限 `15` 条（Spec 26 由 `10` 条提升；仅对活跃 advisory（`open|partial`；closed/`lateBlocking` 不参与）在 Round 1/Reply 按来源 cluster 跨猎手共识 > 维度权重 `security > correctness > architecture > spec > standards` > 优先级/置信度 > 具体规则/规格或证据引用 > 规范路径与起始行号重排，保留既有 Finding ID，被挤出者移出活跃列表；Round 2 delta 使用 consensus=1 fallback 键；废除单猎手下纯路径字典序淘汰），不进入 Round 2..N `<findings_ledger>` 与 `<closed_findings_anchors>`；`IsFinalCheck` 终检仅附 `<advisory_dedupe_hints>` 单行 `file:line | title` 去重提示，不重发摘要与证据正文。
- **Lead Reviewer 验证包与工具策略（Spec 21；Round 1 工具策略已由 Spec 23 §六取代）**：Spec 21 原 Round 1 请求为 `DisableTools: true`、`MaxTurns: 0`（Spec 23 起按候选可执行性条件开放只读工具），prompt 仅含 `<candidate_clusters>`（每簇附 `<= 6 KiB eff` 的 `<r0_snippet>`），不含 `<net_diff>`。Round 2..N 非终检请求不含 `<delta_diff>` 与 `<net_diff>`，按每条 `open`/`partial` 阻塞 **Finding** 输出 `<verification_packet finding_id="...">`（含紧凑 `history_summary`、`author_response`、匹配原文件与相关测试/引用文件的 `<delta_hunks>` 以及相关 `<cr_empirical_test_run>` 摘录），其余未归属增量以 `<unowned_delta_summary truncated="true|false">` 摘要（`<= 16 KiB eff`，超限截断）；验证包完整且无截断时 `DisableTools: true`、`MaxTurns: 0`，`IsFinalCheck` 或任何截断时 `DisableTools: false` 并在 prompt 中限定最多 `1` 轮并行 `Read`。`finding_updates` 仅输出本轮待审阻塞项（`open`/`partial`）的状态变化，Go 侧过滤非待审项。阻塞准入要求三要件（`1x–10x` 可触发条件、非空源码/文档/执行证据行、数据丢失/安全/静默假绿/崩溃/契约破坏后果）与单根因精简契约写入 Round 1 与 Round 2..N prompt；Go 侧对归一化 Lead **Finding** 执行空白折叠与 UTF-8 安全截断（标题按 rune `<= 80` 字符、摘要 `<= 750` 字节；Spec 26 由 `400` 字节放宽）。

## 六、Spec 23 增量协议与遥测契约（`PR-1` ～ `PR-4`）

- **Lead Reviewer 条件工具与零候选短路**：`LeadRound1PromptInput.EnableTools` 区分带工具核验（`DisableTools=false`、`MaxTurns=6`、`SandboxRepoReadOnly`）与零工具快路径（`DisableTools=true`、`MaxTurns=0`）；`telemetry.RunnerInvocationPayload.verify_tool_triggered` 记录是否触发工具核验。`ErrMaxTurns`/`ErrTimeout` 触发一次零工具 `--json-schema` 收尾重试，状态复用 `schema_retry_ok`/`schema_retry_failed`，诊断码为 `zero_tool_retry_ok`/`zero_tool_retry_failed`。`prepass.Clusters` 为空且全部成功透镜报告无未解析散文时直接返回 `APPROVED`（`0` 次 Lead 调用）。
- **`simplification` 与 `--style`**：默认 `lenses.simplification.enabled: false`；`cr start --style` 仅对当前会话临时启用，不写盘修改 `config.yaml`；无新增 `config.yaml` 键。`memory.CanonicalDocs.HasExplicitStandards()` 仅在存在 `CODING_STANDARDS.md`/`AGENTS.md`/`CLAUDE.md`/`GLOSSARY.md`/ADR 时为真；`README.md`/`CONTRIBUTING.md`/`docs/architecture-blueprint.md` 不单独构成显式标准门禁。
- **封闭 6 域安全信号**：`AnalyzeSecuritySignals(netDiff, changedFiles)` 返回 `{active, domains}`，域枚举固定为 `auth_session`、`web_http_headers_cors`、`injection_sql_exec`、`filesystem_path_traversal`、`tls_crypto_secrets`、`dependency_supply_chain_ci`；`runner_invocation.security_signals` 记录命中域，合并主审按域注入有界安全清单（`<= 1.5 KiB eff/域`，总 `<= 6 KiB eff`，`+0` 调用）。
- **能力下钳与双池路由**：`PackingProfile` 新增 `HeavyPackingProfile`/`LightPackingProfile`/`LensPackingProfile` 与 `PlanWaveShards`/`WaveShardPlan`；`singleSessionFileCap` 为 `Tier S: 15`、`Tier A: 8`、`Tier B: 5` 并受显式 `session.shard_max_files`/`shard_max_diff_bytes` 向下钳位。分支 1–6 覆盖 `NoHeavyHost`/`DocHeavyHost`/`ProductionHeavyHost`；`LensRunSummary`、`LensReport`（`reviewer`/`replay`）与 `runner_invocation` 新增可选 `lens_tier`、`absorbed_lenses`、`zero_tool`。`protocol.LeadNewFinding`/`LeadDeltaFinding`/`Finding` 新增可选 `lens_tier`（Go 填充，不入 LLM JSON Schema），Round 2 以 `Finding.LensTier` 驱动 `hasActiveHeavyFinding`。
- **两段式 `verification` 与 `VerificationMode`**：新增 `protocol.VerificationMode`（`empirical_exec` | `static_readonly_fallback`），映射至 `VerificationOutcome.Mode` 与 `runner_invocation.verification_mode`。阶段 1 由 Go 进程在宿主内核沙箱可用时于 `/tmp/cr-verify-*` 确定性执行基线测试；阶段 2 在 Runner 无原生沙箱（如 `qodercli` 保持 `Read,Grep,Glob` 锁，严禁解锁 `Bash`/`Write`）或宿主沙箱不可用时走 `SandboxRepoReadOnly` 静态反证，`EnvUnavailable=false` 且报告顶部强制 `[STATIC READ-ONLY FALSIFICATION — NO PROBE EXECUTED]`、剥离 `VERIFICATION_STATUS: pass`；此模式 `runner_invocation.sandbox_mode` 记为 `repo-read-only`。Round 2 `RunReplyVerification` 为纯 Go 确定性测试执行，宿主沙箱不可用时 `Status=env_unavailable` 且 `PassedScopes == nil`，绝不以静态回退合成假绿。
- **零 Token 静态诊断**：可选 `<cr_static_diagnostics tool="go vet">` 由 `CollectStaticDiagnostics` 在 `<= 15 s` 硬超时内运行，重定向临时/缓存环境变量与 `GOFLAGS=-mod=readonly`/`GOPROXY=off` 确保零写被审仓库，仅保留改动 `.go` 文件告警并截断至 `<= 4 KiB eff`，注入合并主审第 1 轮 Lead 提示词；其摘要写入 `waveCheckpoint.taskFingerprint` 的 `StaticDiagnosticsDigest`，变更即失效旧缓存（`prompt_schema_version=5`）。

## 七、`cr v2` 增量协议与配置契约（ADR-0015 / Spec 24）

- **配置扩展**：
  - `session.default_tier`: `"base"` | `"plus"`（默认 `"base"`），控制 `cr start` 未显式传 `--tier` 时的默认审查档位。
  - `models.plus`: 可选跨家族猎手配置列表（每项含 `runner`、`model`、可选 `pricing`），在 `--tier plus` 下与 `models.heavy` 并发执行于每个重 LCU。
- **CLI 命令扩展**：
  - `cr start --tier base|plus`：选择单猎手 `base` 或跨家族双猎手 `plus` 模式。
  - `cr bench [--repo <dir>] [--base <ref>] [--instruction <path>] [--tier base|plus] [--exec-verify] [--blind=true|false] [--hermetic=true|false]`：解析 Validation Bench `instruction.md` base64 坐标（`merge_base_sha > base_commit > base_sha > greptile-base`），默认物化盲审快照并运行 Round 1，严格向 `stdout` 输出 `{"comments": [{"file_path", "start_line", "end_line", "severity", "body"}]}` JSON；成功退出 `0`，仅运行期故障/预检失败退出 `1`。
  - `cr bench suite --data-dir <dir> [--preset distributed-12|distributed-54|all] [--tasks ...] [--repos ...] [--max-files N] [--limit N] [--tier base|plus] [--runner <name>] [--model <model>] [--concurrency N] [--hermetic=true|false] [--blind=true|false] [--exec-verify] [--grader-cmd <cmd>] [--grader-runner claude] [--grader-model claude-sonnet-5-5] [--judge-precision] [--structured-turns 1|2] [--max-cost-usd 5.0] [--reserve-per-pr-usd X] [--json] [--out <dir>] [--keep-snapshots]`：批量评测 Validation Bench 预设/过滤子集，输出人类可读表或 `--json` 结构化 `SuiteReport`（字段：`schema_version`、`preset`、`tier`/`tier_requested`、`runner`/`runners`、`grader`/`grader_runner`/`grader_model`、`judge_runner`/`judge_model`、`hermetic`/`hermetic_mode`、`blind`、`budget_halted`/`budget_halted_reason`/`budget_overrun_usd`、`max_cost_usd`、`reserve_per_pr_usd`、`total_cost_usd`/`cost_accuracy`、`completed_prs`/`failed_prs`/`skipped_budget_prs`、`p0_p1_recall`/`overall_recall`/`raw_precision`/`judged_precision`/`f1`、`unmatched_comments`/`judged_true_positives`/`unjudged_comments`、`audit{contacted_hosts,blocked_egress_attempts,blocked_egress_scope}`、`results[]`）；`--out` 写入 `report.json`、`prs/<task>/result.json`、`review.json`、`grading.json`（含 `pair_scores` 与 `issue_best_matches`，见 §八）及 `stage_diagnostics.json`。预算触顶/超预留等待飞行中 PR 完成并以 `exit 0` 输出报告；存在失败 PR 时输出报告并 `exit 1`。
  - **Hermetic 与盲审契约**：`--hermetic=true` 硬拒 `agy`/`qoder`/未知 Runner；`claude` 要求 `ANTHROPIC_API_KEY`/`runners.claude.api_key_env`/`apiKeyHelper` 之一并使用 `--bare`、`Read,Grep,Glob` 只读工具；`codex` 使用仅含 `auth.json` 的隔离 `CODEX_HOME` 并禁用 `browser_use`/`computer_use`/`apps`/`plugins`/`hooks`/`multi_agent`/`image_generation`；Runner 子进程经 `HTTPS_PROXY` 指向进程内白名单代理并由 macOS Seatbelt 限制出网与文件访问（Linux v0.1 Fail-Closed）。盲审快照仅含两枚合成提交（`cr-bench <snapshot@invalid>`、固定 epoch 与 `base snapshot`/`head snapshot` 消息）并剥离第三方评审/Agent 配置；`--blind=false` 保留原始提交历史但仍做配置剥离。`Round1Result` 新增 `cost_usd`/`cost_accuracy`/`invocations[]` 供预算结算。
- **内部推理与阶段角色**：
  - `ReasoningEffort` 新增 `"xhigh"`（Codex `-c model_reasoning_effort="xhigh"`，Agy `--effort xhigh`）。
  - Stage 1 使用 `Role: "hunter"`（直出 `HunterOutputSchema` JSON）与多 LCU 全局规格对齐 `Role: "spec_contract"`；Stage 2/3 使用 `Role: "lead_reviewer"`（`LeadRound1JSONSchema` / `LeadRound2JSONSchema`）。
- **Codex Runner 安全与计费契约**：移除 `ReadOnlyDirs -> --add-dir` 可写根映射；强制注入 `-c approval_policy="never"`、`-c web_search="disabled"`、`--disable collab`、`--disable multi_agent_v2` 及新建临时会话 `--ephemeral`；累加 `cached_input_tokens`、`cache_write_input_tokens`、`turn.completed` 轮次并钳制 `uncached_input_tokens = max(0, input - cached - cache_write)`。

## 八、状态生命周期五视角、三态反证与漏斗归因协议契约（ADR-0017 / Spec 26）

本节定义 [ADR-0017](./adr/0017-in-context-lifecycle-angles-and-three-state-refutation.md) 与 [Spec 26](./specs/26-state-lifecycle-contract-tracing-and-three-state-falsification/spec.md) 对 `cr v2` 协议、参数与基准产物的增量契约：

- **`HunterOutputSchema` 与 `LeadRound1JSONSchema` 扩展**：
  - 候选与首轮仲裁新增必填 `failure_scenario`（具体输入/状态链与错误结果）；`LeadRound1JSONSchema` 新增 `verdict`（`"confirmed"` | `"plausible"`）。
  - `summary` 须包含经过反事实闭环自检的 `Fix:`，UTF-8 安全截断上限由 `400` 字节放宽至 `750` 字节，`Fix:` 尾段 `<=300` 字节，`failure_scenario <=300` 字节；基准 `comments[].body` 顺序为 `**title** -> summary 非 Fix 前缀 -> Failure scenario -> Fix: 尾段 -> Evidence`，匹配关键段最坏 `80+~40+300+300=720 <= 800` 字符完整保留，summary 前缀按剩余预算截断，evidence 在 800 窗口后另设上限。
  - 三态举证倒置：`CONFIRMED` 保留（P0/P1 → `blocking`，P2 → `advisory`）；源码存在真实无守卫缺陷机制的 `PLAUSIBLE` 保留（崩溃/丢数据/安全泄露 → `blocking`，其余 → `advisory`）；`REFUTED` 当 `basis` 为 `guard_line`/`type_guarantee`/`adr_quote` 时须引用可验证的 `guard_ref`；`basis=no_mechanism`（纯臆测、无对应代码机制）可无 `guard_ref`。
- **聚类、装箱与 Advisory 容量参数**：
  - `gateClusterLineDist`: `20 -> 6` 行；仅当 `(缺陷机制, 触发条件, 代码修复)` 三要素全部重合时才允许合并。
  - 200K+ 档位重型 LCU：`HardBytes` `88 KiB -> 64 KiB`、`MaxFiles` `18 -> 8`；重型（primary 与显式 `models.plus[]`）自适应轮次 `MaxTurns = min(10, max(5, 4 + len(Files)))`，light 保持 `StructuredMaxTurns` 归一化（默认 1，bench 默认 2），`spec_contract` 3、falsifier 4；`<=8` 文件且有效 diff `<=64 KiB` 才单重型 LCU，10–15 文件在字节允许时拆 2 片；bench heavy 预留按 `projected_heavy_units=max(1,ceil(changed_files/8))` × `adaptive_turn_factor=max(1, ceil(adaptiveMaxTurns/6.0))` 放大。
  - `AdvisorySessionCap`: `10 -> 15`；`LeadNewFinding`/`Finding` 透传 `source_cluster_ids` 与来源 cluster 元数据（`source_hunters`、`cluster_max_priority`、`cluster_max_confidence`），排序权重同上；仅对活跃 advisory（`open|partial`；closed 与 `lateBlocking` 不参与）在 Round 1/Reply 会话全量重排保留前 15 条，保留既有 Finding ID（输出为排序顺序），被挤出者从 `state.Findings` 活跃列表移除；Round 2 delta 使用 fallback 键（consensus=1、lenses 维度权重、可选 `priority` 默认 2、可选 `confidence` 默认 0.5）。
- **`Round1Result.StageDiagnostics` 与 `prs/<task>/stage_diagnostics.json`**：
  - 零 Token 采集四阶段漏斗计数与受限丢弃摘要（不改变单 PR `cr bench` 严格向 `stdout` 输出 `{"comments": [...]}` 的契约）：
    ```json
    {
      "schema_version": 1,
      "truncated": false,
      "stage1_candidates": 4,
      "stage2a_dropped_count": 1,
      "stage2a_surviving_candidates": 3,
      "stage2a_clusters": 2,
      "stage2_synthetic_clusters": 0,
      "stage2_synthetic_candidates": 0,
      "stage2a_dropped": [
        { "file": "pkg/unrelated.go", "line": 41, "candidate_count": 1, "reason": "off_diff" }
      ],
      "stage2b_refuted_clusters": 1,
      "stage2b_refuted_candidates": 1,
      "stage2b_merged_clusters": 0,
      "stage2b_merged_candidates": 0,
      "stage2b_suppressed_clusters": 0,
      "stage2b_suppressed_candidates": 0,
      "stage2b_kept_clusters": 1,
      "stage2b_kept_candidates": 2,
      "stage2b_dropped": [
        { "cluster_id": "C-002", "file": "pkg/wal/index.go", "line": 88, "candidate_count": 1, "reason": "refuted_with_guard", "guard_ref": "pkg/wal/index.go:72" }
      ],
      "stage2b_merged": [],
      "stage2b_suppressed": [],
      "advisory_trimmed_findings": 0,
      "advisory_trimmed": [],
      "final_findings": 2,
      "final_kept_findings_emitted": 2
    }
    ```
  - `hasEmpiricalFailure` 时合成 `C-EMPIRICAL` 并追加到第一个 falsifier batch，计入 `stage2_synthetic_clusters/candidates`（缺省 0，不并入 `stage1_candidates`/`stage2a_surviving_*`）。计数闭合：`stage1_candidates == stage2a_dropped_count + stage2a_surviving_candidates`；`stage2a_clusters + stage2_synthetic_clusters == refuted_clusters + merged_clusters + suppressed_clusters + kept_clusters`；`stage2a_surviving_candidates + stage2_synthetic_candidates == refuted_candidates + merged_candidates + suppressed_candidates + kept_candidates`；`final_kept_findings_emitted == final_findings + advisory_trimmed_findings`；`stage2a_dropped[].reason ∈ {invalid_file, missing_content, off_diff, precedent}`；`stage2b_dropped[].reason ∈ {refuted_with_guard, refuted_no_mechanism}`；摘要 `<= 120` runes、JSON `<= 16 KiB`（超限截断明细并置 `truncated: true`，计数不截断）。`StageDiagnostics` 不写入 `session.json` 或 `cr start --json`；`--out` 对每个已派发 PR 写出 `stage_diagnostics.json`（无 Round 1 结果的失败 PR 写 `{schema_version:1,available:false,error}`；`skipped_budget` 不写）。
- **`grading.json` 逐对打分持久化**：
  - `pair_scores_source`：`builtin` | `external_best_only` | `external_unavailable`；
  - `pair_scores[]`：保存全部 `(issue_index, comment_index, confidence)` 三元组并按 `(issue_index, comment_index)` 升序排列；零 issue/零 comment 时无论来源均为 `[]`；否则外部 `--grader-cmd` 恒为 `null`；
  - `issue_best_matches[]`：按 Ground Truth 顺序每条缺陷一条，字段 `issue_id`、可空 `best_comment_index`（无配对/无法反查 `null`）、可空 `best_confidence`（builtin 恒取全部 pairs 的 argmax 评论，低于 0.6 的 0.55 必须保留；仅无配对/无 comment 为 `null`；external 无 `confidence` 字段为 `null`）、`matched`（builtin: `best_comment_index != null && best_confidence != null && best_confidence >= 0.6`；external: 按 `found`），用于识别 `0.50–0.59` 擦边样本；外部按规范化 `filePath`+`line`+`body` 精确反查 `matchedComment`，重复取最小下标；保留既有 `unmatchedComments`/`issueResults`。
- **`cr eval` 回归接口兼容扩展**：`--case` 支持逗号分隔多个 case ID（trim/去重；未知 ID 启动前 `exit 1`）；评测 `Anchor` 新增向后兼容 `required_keywords`（同一条 Finding AND 命中，缺省不启用），`keywords` 保持 OR；关键词检索面包含 `Finding.FailureScenario`。
