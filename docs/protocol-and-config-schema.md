# `cr` 跨模块协议、状态枚举与配置文件键树速查表

本文档冻结 [Spec 01](./specs/01-review-session-and-cli/spec.md) ～ [Spec 20](./specs/20-shard-context-pack-and-turn-caps/spec.md)共享的**退出码、状态枚举、`~/.cr/`（`CR_HOME`）持久化文件名、配置文件键树、CLI `--json` 载荷及 `Lead Reviewer` 输出 Schema**，避免多工单并行实施时出现字段名或枚举值漂移。

全局标志与环境变量：`--config <path>`（显式指定配置文件，优先级高于 `CR_CONFIG` 与 `<CR_HOME>/config.yaml`）、`--no-telemetry`、`CR_HOME`（默认 `~/.cr`）、`CR_CONFIG`。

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
| `escalation_reason` | `"rebuttal_deadlock"` \| `"stalled_fix"` \| `"max_rounds"` \| `"author_escalate"` \| `"token_budget_exceeded"` |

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
  - `wave_checkpoint/`：单快照（单一 `TreeSHA`）检查点目录（Spec 18），含 `manifest.json`（绑定 `whole_repo_tree_sha`, `base_tree_sha`, `precedents_sha`, `config_sha`）与 `<fingerprint_hex>.json`；任一指纹变动或传入 `--no-cache` 立即清空重建
  - `sessions/<session-id>/session.json`：会话与 **Finding** 账本（同目录临时文件 + `os.Rename` 原子替换；每条 `Finding` 维护可选 `history[]` 保存历轮状态与精简问答原文，支撑 ADR-0009 无状态 Round 2..N 仲裁；持久化 `resolved_spec_path` 与 `cumulative_input_tokens` 等字段）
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
    # runner: agy                       # agy | codex | qoder | claude；默认管辖 architecture 与 lead_reviewer（上下文窗口 < 64k 直接报错拒跑）   # 与 models.{heavy,light} 二选一：显式配置会覆盖 tier
    # model: gemini-4-carbon-high       # 未显式覆写 lead_reviewer 时默认 agy 下 Round 1/2..N 沿用 ADR-0009 动态路由   # 与 models.{heavy,light} 二选一：显式配置会覆盖 tier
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
  # model: gemini-4-carbon-medium       # 覆盖优先级：显式角色/透镜 {runner,model} > lenses.<id>.tier > models.{heavy,light} > 内置默认；切换非 agy runner 且未显式配 model 时自动清空   # 与 models.{heavy,light} 二选一：显式配置会覆盖 tier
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

> **Shard Context Pack 与分类轮次上限契约（Spec 20 / [ADR-0011](./adr/0011-deterministic-shard-context-pack-over-runtime-exploration.md)）**：shard 级静态透镜的 `<cr_inline_shard_diff>` 由 `<cr_shard_context complete="true|false">`（内含 `<cr_diff>`、`<cr_scope form="full|hunk_window">`、`<cr_callers>`、`<cr_unexpanded>`）取代，仍位于 `lens_id` 之前；同一 shard 预算取全部 shard 透镜下钳上限的最小值（light 基准 `64 KiB eff`），每 shard 只编译一次；删除 `MANDATORY TOOL RULES`。`RunRequest.MaxTurns` 初值：shard 静态透镜 Pack 完整 `4` / 不完整 `8`，`spec` 规格与 diff 均内联 `4` / 否则 `12`，`verification`、`architecture` 与 **Lead Reviewer** 不设（内部常量，按 p99 校准，目标触顶率 `<= 2%`）。`stats/events.jsonl` 的 `runner_invocation` 新增可选字段 `max_turns`、`ctxpack_complete`、`ctxpack_r0_bytes`、`ctxpack_r1_bytes`、`ctxpack_folded`、`ctxpack_unexpanded`、`ctxpack_parse_fallbacks`、`spec_docs_bytes`、`spec_docs_omitted`。`spec` 透镜以 `<cr_spec_docs complete="true|false">` 内联已解析规格正文（复用权威文档双上限装箱，基准 `32 KiB eff / 48 KiB raw`，放不下的列入 `omitted_spec_docs`），全波 diff 不超过 light 内联上限时一并内联。

---

## 四、CLI `--json` 输入与输出载荷契约

开启 `--json` 时，`stdout` 仅输出单一合法 JSON 对象，诊断与进度日志一律输出至 `stderr`。`cr guide` 动态打印的协议必须与本节保持一致。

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
  "counts": {
    "blocking_open": 1,
    "blocking_fixed": 0,
    "blocking_escalated": 0,
    "advisory_total": 1
  },
  "escalation_reason": null,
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
      "summary": "Write 路径直接操作共享 map。",
      "evidence": "go test -race ./pkg/store 触发 WARNING: DATA RACE at cache.go:47",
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

标准 `warnings[].code` 枚举：`"spec_source_not_found"`、`"lens_timeout"`、`"lens_failed"`、`"verification_env_unavailable"`、`"orphan_precedent_scope"`、`"unpromoted_precedents"`、`"skipped_untracked_files"`、`"corrupt_telemetry_lines"`、`"high_token_amplification"`、`"lens_max_turns"`（Spec 20：透镜触及轮次硬上限后经零工具收尾重试产出报告，内容未完成核查）。
`architecture` 透镜激活时，触发的确定性结构信号列表（`design_doc_change` | `topology_or_manifest_change` | `contract_or_boundary_change` | `substantial_code_rewrite` | `explicit_config`）同时记录于 `<cr_knowledge_pack>` 与本地遥测事件 `stats/events.jsonl`（`runner_invocation.architecture_signals`）；跳过时记录 `lens_runs[].skip_reason: "no_architectural_signals"`。`architecture` 触发零工具单轮超时兜底重试时，遥测 `stats/events.jsonl` 的 `runner_invocation.skip_or_error_code` 记录 `"zero_tool_retry_ok"` 或 `"zero_tool_retry_failed"`。Spec 20 将同一零工具重试推广到 `claude` 轮次触顶：首个调用事件记 `status: "error"`、`skip_or_error_code: "max_turns_exceeded"`，重试事件沿用上述两个值。

**Spec 16 & Spec 18 文档语义分类、CJK 双上限与 `Wave Sweep` 单状态机契约**：
- **文档语义分类优先级**（移除 `>= 25` 行启发式）：`T2A`（锁文件）→ 显式 `T0`（`--spec`/`spec_paths`/架构蓝图）→ `T2B`（测试夹具文档：`testdata/`、`fixtures/`、`__fixtures__/`、`__snapshots__/`、`*_test.<docExt>`、`*.snap`）→ `T0`（构建清单含 `CMakeLists.txt`/`requirements*.txt`/`constraints*.txt`，以及路径权威文档如 `docs/specs/**/spec.md`、`docs/test-plan*` 与治理基名）→ 豁免样板叙述文档（`README*`、`CHANGELOG*`、`LICENSE*`、`COPYING*`）→ 结构化标记晋升 `T0`（命中英文或 14 个中文结构标记的非豁免文档）→ 运行时/技能文档资产 `T1`（`SKILL.md`、`skills/`/`vendored/`/`.agents/`/`.qoder/`/`.claude/`/`.cursor/` 或非文档根目录代码树 `.txt` 资产）→ 普通说明文档（在 `<cr_inline_production_diff>` 中硬剔除并计入 `excluded_non_design_docs`，绝不内联进入 Carbon 提示词）。
- **语言无关四层分片隔离（`Review Shard`）**：`Tier 0`（设计/规格/治理/测试方案文档）→ `Tier 1`（全部语言业务源码、配对测试、测试夹具与运行时/技能文档资产，按 `depgraph` 自底向上聚合）→ `Tier 2`（多生态 Manifest/Lockfile 与 CI/根目录配置）→ `Tier 3`（普通/豁免非设计文档，不触发 `architecture`）。跨层强制切分，同层按 `64 KiB eff / 45 文件` 装箱并发执行（`concurrency: 10`）；纯文档分片自动对 `correctness`/`simplification`/`security`/`verification` 记录 `skip_reason: "no_code_changes"`。
- **CJK 双上限字节预算**：`EffectivePromptBytes(s)` 按每个 UTF-8 rune/非法字节计 `min(utf8_byte_size, 2)`；`architecture` 内联上限为 `160 KiB eff / 240 KiB raw`（超限时按 `140 KiB eff / 210 KiB raw` 并发拓扑切分），`<cr_authority_docs>` 上限为 `32 KiB eff / 48 KiB raw`。
- **波次全局单例与无状态主审归并（ADR-0009）**：`spec` 与隔离沙箱 `verification`（Go 零 Token 预跑基线 + `5～6` 轮自愈探针）每波次全局各运行 `1` 次；`Lead Reviewer` 统一无状态（`Ephemeral: true`、`ResumeToken: ""`），Round 1 报告总长 `> 96 KiB` 时按 `<= 80 KiB` 分组并行归并再由 Go 确定性去重合并；Round 2..N 折叠已 `fixed` 项为单行锚点、无损保留 `open`/`partial` 项与 `history[]` + `<delta_diff>`（`<= 64 KiB` 内联，绝不重发全量 `<net_diff>`）。
- **前置结构硬熔断（启动子进程前 `< 5ms` 拦截，退出码 `1`）**：① 默认配置下常规透镜禁调含 `"carbon"` / `"opus"` 模型（显式 config/frontmatter 或显式 tier 模型除外）；② `architecture` 内联区 `0` 普通文档 / `0` 锁文件；③ 单波次 `architecture` 分片数受模型窗口钳位后的 dual-cap 约束：`<= max(1, max(ceil(uncovered_eff_bytes / ShardEff), ceil(uncovered_raw_bytes / ShardRaw)))`（`>=200k`: `140 KiB / 210 KiB`；`128k`: `84 KiB / 126 KiB`；`64k`: `42 KiB / 63 KiB`）。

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
Round 2..N 实证预跑与后置确定性钳制（Spec 12）：未开启 `--no-exec-verify` 且存在需验证的 `action: "fix"` 响应时，`cr reply` 在调用 `Lead Reviewer` 前于临时目录 `/tmp/cr-verify-*` 物化最新 `TreeSHA` 执行窄范围两层测试（复用 `verification.timeout`），将真实输出注入 `<cr_empirical_test_run>`；`Lead Reviewer` 返回后，若某条 `fix` 项 `verification_level == "new_regression_test"` 且自 `opened_round` 起的累计 Diff 未触及测试且无 `unverified_reason`，强制钳制 `fixed` → `partial`（记录遥测护栏 `"missing_regression_test"`）；若临时沙箱实跑出现非 `env_unavailable` 的真实编译/测试失败，强制钳制 `fixed` → `partial`（记录 `"empirical_test_failed"`）。

### 4.3 `cr lens list --json` 与 `cr stats --json` 顶层键

- **`cr lens list --json`**：`{ schema_version, lenses: [{ id, enabled, always, paths, resolved_source, origin_path, runner, model, sandbox_mode, axis_focus, compatibility_warnings: [{ code, message }] }] }`
- **`cr stats --json`**：`{ schema_version, window: { since, lens, last }, warnings, sessions: { total, approved, escalated, aborted, avg_rounds, p95_rounds }, latency: { snapshot_p50_ms, context_compile_p50_ms, total_cost_usd, exact_cost_usd, estimated_cost_usd, by_role: [{ role, runs, skipped, timeout_rate, env_unavailable_rate, schema_retry_rate, p50_ms, p95_ms, input_tokens, uncached_input_tokens, cache_write_tokens, cached_tokens, output_tokens, cost_usd, cost_accuracy }] }, lenses: [{ lens, blocking_total, fixed, upheld_then_fixed, rebuttal_accepted, overruled, exempted, precision_at_blocking }], precedents: [{ id, kind, hits, zero_hit }] }`

### 4.4 `cr doctor --json`（Spec 07，纯只读）

`{ schema_version, cr_home, repo_state_dir, checks: [{ category, name, status, message, hint }], summary: { ok, warnings, errors } }`
- `category`：`"git"` | `"config"` | `"runners"` | `"lenses"` | `"precedents"` | `"state_and_sandbox"`
- `status`：`"ok"` | `"warn"` | `"error"`（仅 `summary.errors > 0` 返回退出码 `1`）
- `qoder` 与 `qodercli` 按规范名去重为单一 `runner:qoder` / `runner_probe:qoder` 检查项（优先解析 `qodercli`，回退 `qoder`）；`claude` 输出 `runner:claude` / `runner_probe:claude`，并在 `runners.claude.env` 命中疑似明文密钥键名时发 `StatusWarn`、在任意 `heavy` 角色解析到 `< 64k` 上下文窗口时发 `StatusError`。

### 4.5 `cr eval --json`（Spec 07，纯 `stdout`）

直接序列化 `internal/eval.SuiteReport`：
`{ schema_version, total_cases, passed_cases, failed_cases, recall, exec_probe_recall, clean_zero_blocking, hollow_rebuttal_rejection, delta_scope_lock_clean, adr_rebuttal_acceptance, precedent_ablation_suppression, precedent_rule_hit_rate, learn_noise_rejection, learn_consensus_recall, learn_scope_tightness, learn_closed_loop_lift, avg_rounds, total_duration_ms, total_input_tokens, total_cost_usd, avg_turns, thresholds, baseline, results, gate_failures, passed }`
- Spec 20：`results[]` 每项新增 `input_tokens`、`num_turns`、`cost_usd`；Runner 不回报时省略对应字段及汇总值
- `--subset` 合法值：`"positive"` | `"negative"` | `"adversarial"` | `"ablation"` | `"learn"` | `"architecture"`
- `--runner` 合法值：`"agy"` | `"codex"` | `"qoder"` | `"claude"`（兼容别名 `"qodercli"`，归一化为 `"qoder"`）
- 退出码：`passed: true` → `0`；`passed: false` → `10`；运行错误 → `1`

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
        "summary": "...",
        "evidence": "非空源码位置/调用链/报错堆栈引用",
        "rule_or_spec_ref": "...",
        "requires_verification": true,
        "verification_level": "new_regression_test"
      }
    ],
    "suppressed_by_precedent": [
      { "precedent_id": "...", "lens": "...", "reason": "...", "file": "path/to/file.go", "start_line": 10, "end_line": 20 }
    ]
  }
  ```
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
  `delta_new_findings` 返回后仍须经过引擎后置 **Delta Scope Lock** 行区间硬过滤。
