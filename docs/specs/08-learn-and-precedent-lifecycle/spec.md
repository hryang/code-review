# 08: `~/.cr/` 零写仓状态隔离迁移与统一 `cr learn` 学习生命周期

**Status:** ready-for-agent

## Problem Statement

Phase 1 原型将运行态、判例草稿、生效判例与遥测全部存放在被审仓库 `<repo>/.review/` 下，并使用了拗口易拼错的 `cr precedent` 命令，在实践评审中暴露出四类设计摩擦：
1. **打破被审仓库零写入纯粹性**：向业务仓库写入 `.review/` 及其 `.gitignore` 会污染工作区、可能被 `git clean -fdx` 一键清空历史遥测与会话，且需要快照引擎额外特判跳过 `.review/`。
2. **第二套隐形规则源风险**：若允许规则长期留在本地判例库中，而 **Author Agent** 写代码时只读受 Git 追踪的正式文档（`CODING_STANDARDS.md`、`GLOSSARY.md`、`docs/adr/`）与 Linter 配置，就会造成“评审按暗规则扣分、编码按明规则写代码”的割裂。
3. **缺少存量仓库冷启动挖掘与统一简洁命令**：新项目接入时希望直接从历史已合并 PR 人工评审讨论中挖掘规则草稿（并自动过滤已被现有 Linter 覆盖的机械问题），且不希望在顶层堆叠 `precedent` / `promote` / `learn --from-prs` 多个分散动词。
4. **缺少代码级写边界硬锁**：仅靠规范文档约定“不写业务仓库”不足以阻止未来误改动向 `repoRoot` 写文件。

## Solution

全面落地 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)，将全部运行态迁出仓库至单一根目录 **`~/.cr/`**（`CR_HOME`），用 Go 1.27 `*os.Root` + `go/ast` 架构单测在代码层面硬锁仓外写边界，并将学习/判例生命周期统一收敛至极简命令树 **`cr learn`**（兼容保留 `precedent` 隐藏别名）：
- **单一根路径 `~/.cr/` 与显式配置加载**：默认配置位于 `~/.cr/config.yaml`，支持全局标志 `cr --config <path>`（或环境变量 `CR_CONFIG`）加载用户放在仓库内或其他位置的配置文件；多 `git worktree` 按 `git-common-dir` 共享 `candidates/`、`precedents/` 与 `stats/`，按各自 worktree 隔离 `workspace.lock` 与 `sessions/`。
- **代码级零写仓硬锁**：新增 `internal/statefs` 基于 Go 1.27 标准库 `os.OpenRoot` 封装全部仓外状态写删操作；新增 `internal/arch_test.go` 扫描所有面向仓库的包，禁止直接调用裸 `os` 写删 API。
- **临时缓冲池定位 + `unpromoted_precedents` 告警**：正式 Git 追踪文档与确定性自动检查（Linter/单测）是 **Author Agent** 唯一真相源；只要本地 `<repo_state_dir>/precedents/` 非空，`cr start` / `cr reply` / `cr status` 自动发出 `unpromoted_precedents` 非阻塞告警，提醒将其固化进 Linter 或正式文档后通过 `cr learn rm` 清空。
- **统一 `cr learn` 四动作命令树**：无子命令直接 `cr learn` 从历史已合并 PR 挖掘草稿至 `candidates/`（复用本机 `gh` 或离线 `--input <prs.json>`，结合现有 Linter 配置去重并标注 `enforcement_hint`）；配合 `cr learn list`、`cr learn accept`、`cr learn reject` 与 `cr learn rm` 完成人工审批与转正后清理。

## User Stories

1. 作为人类开发者，我希望在任意业务仓库（甚至只读挂载卷 `:ro`）运行 `cr` 时，业务仓库及 `<repo>/.git/` 下 **100% 零字节新建或修改**（不建 `.review/`，不改 `.gitignore`），即使执行 `git clean -fdx` 也不会丢失历史评审统计与会话。
2. 作为人类开发者，我希望只需记住一个根目录 **`~/.cr/`**（并可通过 `CR_HOME` 整体重定向）即可管理默认配置、全局透镜、资产缓存与所有仓库的本地评审数据，同时能通过 `cr --config <path>` 或 `CR_CONFIG` 显式加载团队放在仓库内（如 `docs/cr.yaml`）的配置文件。
3. 作为使用多 `git worktree` 并行开发的工程师，我希望同一主仓库派生的多个 worktree 自动共享本地 `precedents/` 与 `stats/`，同时各自拥有独立的 `workspace.lock` 与活跃 `sessions/`，互不争锁。
4. 作为 `cr` 维护者，我希望通过 Go 1.27 `*os.Root` 句柄与 `go/ast` 架构单测在代码层面强制保证面向仓库的业务包绝不会误向业务仓库写文件，任何越界写盘在编译期/测试期即被阻断。
5. 作为人类开发者，我希望直接运行 `cr learn`（无需多余的 `--from-prs` 标志），零 GitHub SDK 依赖复用本机 `gh` 登录态（或 `--input ./prs.json` 离线文件），同时采集已合并 PR 的**顶层架构/API 讨论**（PR 描述、Review 总评、顶层评论）与行内评审线程，提炼包含“原则 + 权衡背景 + 仓内正面范例”的草稿到 `~/.cr/repos/<key>/candidates/`，并自动剔除 `[bot]` 评论、短寒暄、一次性行级 Bug 以及已被现有规范或 Linter 覆盖的规则。
6. 作为人类开发者，我希望每条提炼草稿都包含 `enforcement_hint`（`mechanical_check`、`judgment_rule` 或 `adr_decision`），提醒我在转正时将机械约束落地为 Linter/`go/ast` 架构单测、将语义判断/API 契约写入 `CODING_STANDARDS.md`，将系统级架构取舍沉淀进 `docs/adr/`。
7. 作为人类开发者，我希望运行 `cr learn list [--candidates | --active]`、`cr learn accept <id>`、`cr learn reject <id>` 完成人工审批把关；未经 `accept` 的草稿绝不进入评审上下文。
8. 作为 **Author Agent** 或人类开发者，我希望当本地 `~/.cr/repos/<key>/precedents/` 中存在尚未转正的已接受判例时，`cr start` / `cr reply` / `cr status` 都在 `warnings` 与文本摘要中发出 `unpromoted_precedents` 告警并提醒我固化进 Linter 或正式文档，待完成验证后运行 `cr learn rm <id>`（或 `--orphans` / `--all`）安全移除。

## Implementation Decisions

- **`~/.cr/`（`CR_HOME`）路径解析与 `internal/statefs` 契约**：
  - `CR_HOME` 解析优先级：显式环境变量 `CR_HOME`（若设为空则回退）→ `filepath.Join(homeDir, ".cr")`。
  - 仓库键（`repo_key`）计算：执行只读 `git rev-parse --path-format=absolute --git-common-dir`（兼容降级旧版 Git），取规范路径父目录 basename（清洗为安全 `[a-z0-9-]` slug）+ `"-"` + `sha256(canonical_common_dir)[:8]`。
  - Worktree 键（`wt_key`）计算：对规范化 `repoRoot` 取 `sha256(canonical_repo_root)[:8]`。
  - 目录布局：
    - `<CR_HOME>/config.yaml`
    - `<CR_HOME>/lenses/<lens-id>.md`
    - `<CR_HOME>/cache/lenses/`
    - `<CR_HOME>/repos/<repo-slug>-<hash8>/meta.json`（记录 `repo_root`、`git_common_dir`、`updated_at`）
    - `<CR_HOME>/repos/<repo-slug>-<hash8>/candidates/<id>.md`
    - `<CR_HOME>/repos/<repo-slug>-<hash8>/precedents/<id>.md`
    - `<CR_HOME>/repos/<repo-slug>-<hash8>/stats/{events,outcomes}.jsonl`（含 `.1` 备份）
    - `<CR_HOME>/repos/<repo-slug>-<hash8>/worktrees/<wt-hash8>/workspace.lock`
    - `<CR_HOME>/repos/<repo-slug>-<hash8>/worktrees/<wt-hash8>/sessions/<session-id>/{session.json, round-<k>.patch, round-<k>.delta.patch, tmp.index}`
  - **Go 1.27 `*os.Root` 强隔离封装**：
    - `internal/statefs` 创建 `<CR_HOME>/repos/<repo_key>/` 后通过 `os.OpenRoot` 返回受内核目录 FD 约束的句柄，暴露 `MkdirAll`、`ReadFile`、`WriteFileAtomic`、`OpenAppend`、`Rename`、`Remove`、`ReadDir`；严禁任何路径逃逸或经软链逃出 `<CR_HOME>/repos/<repo_key>/`。
  - **`go/ast` 架构静态门禁（`internal/arch_test.go`）**：
    - 扫描 `internal/cli`、`internal/session`、`internal/memory`、`internal/telemetry`、`internal/config`、`internal/reviewer`、`internal/eval` 非测试 `.go` 文件，禁止直接调用 `os.WriteFile`、`os.Create`、`os.CreateTemp`、`os.Mkdir`、`os.MkdirAll`、`os.Rename`、`os.Remove`、`os.RemoveAll`（如需创建 `/tmp` 临时文件或原子写，统一经由 `internal/statefs` 或受控白名单函数）。
    - 明确白名单放行：`internal/statefs`（锚定 `CR_HOME`）、`internal/snapshot`（锚定 `CR_HOME` 会话临时索引）、`internal/verify`（锚定 `os.TempDir()/cr-verify-*`）、`internal/lens`（锚定 `CR_HOME/cache/lenses`）、`internal/skill`（锚定 `HomeDir/.agents/skills`）、`internal/upgrade`（锚定 `os.Executable()` 同目录）、`internal/runner`（锚定 `os.TempDir()` 临时输出/schema 文件）。

- **全局 `--config <path>` / `CR_CONFIG` 配置加载优先级**：
  - `CLI 标志` **>** `cr --config <path>`（显式指定时若文件不存在或解析失败立即退出码 `1`） **>** `CR_CONFIG` 环境变量 **>** `<CR_HOME>/config.yaml`（缺失忽略） **>** 内置默认值。
  - 删除 `internal/config.EnsureLocalGitignore`（不再向业务仓库写 `.gitignore`）；若用户把自定义透镜放到仓库外部或 `<CR_HOME>/lenses/`，由 `config.yaml` 或 `lens.ResolveAll` 按只读方式加载（保留对仓库只读 `.agents/skills/<skill>/SKILL.md` 的扫描）。

- **`unpromoted_precedents` 告警契约**：
  - 每当 `cr start`、`cr reply` 或 `cr status` 运行且 `<repo_state_dir>/precedents/` 中存在 `>= 1` 条活跃 **Precedent** 时，在 `warnings` 数组追加：
    - `code: "unpromoted_precedents"`
    - `message`: 列出待转正 **Precedent** 数量与 ID（最多展示前 5 个），提示将机械规则固化进 Linter/单测、将语义规则与豁免写入 `CODING_STANDARDS.md` / `GLOSSARY.md` / `docs/adr/`，完成后运行 `cr learn rm <id>` 清空缓冲。
  - 该告警非阻塞，绝不改变 `0 / 10 / 20` 语义退出码。

- **统一 `cr learn` 命令树契约（`precedent` 保留为隐藏兼容别名）**：
  1. **`cr learn [--limit <N>] [--since <date|dur>] [--repo <owner/name>] [--input <prs.json>] [--runner <agy|codex>] [--model <name>] [--dry-run] [--json]`**：
     - 无子命令或直接跟 flag 时进入历史已合并 PR 挖掘模式（无 `--from-prs` 标志）；
     - `--limit` 默认 `20`（范围 `1..100`）；`--since` 支持 `RFC3339`、`YYYY-MM-DD`、`time.ParseDuration` 及 `Nd` 简写；
     - Live 模式复用本机 `gh` CLI 只读调用：通过 `gh pr list --state merged --json number,title,body,mergedAt,files,reviews,comments` 拉取每个 PR 的设计动机、变更文件列表（`changed_files`）、顶层 Review 总评（`state`/`author`/`body`）与顶层讨论评论，再经 `gh api repos/{owner}/{repo}/pulls/{number}/comments` 拉取行内代码评论（防止漏掉发生于 PR 顶层的架构与 API 设计交锋）；缺失或未登录时报错退出码 `1` 并提示 `gh auth login` 或 `--input`；离线模式通过 `--input <prs.json>` 读取标准化 JSON（零联网）；
     - 确定性预过滤：PR `body` 截断至 `<= 60` 行 / `4 KB`；过滤 `[bot]` / `-bot`、`< 20` 字符寒暄短评（`lgtm`/`nit`/`+1` 等）、裁切 `diff_hunk` 至末尾 `40` 行；过滤后若无任何有效顶层讨论或行内线程，直接退出码 `0` 不调 `Runner`；
     - 注入 `CanonicalDocs` + 已有 `LinterConfigs`（`reviewer.DetectLinterConfigs`）+ 已有 `precedents/` 与 `candidates/` 摘要，通过 `SandboxRepoReadOnly` `Runner` + `RunWithSchemaRetry`（默认复用 `lead_reviewer` 的 `runner`、模型（`agy` 下默认 `gemini-4-carbon-high`）及 `lead_reviewer.timeout` 上限（默认 `600s`，与多轮深度蒸馏及 Schema 重试预算一致）；显式传入 `--runner` 且未指定 `--model` 时按 `config.ReconcileRunnerModel` 自动切换或清空模型）产出 `{ candidates: [{ suggested_id, kind, scope, title, principle, rationale, good_example, enforcement_hint, source_prs }] }`（自动丢弃一次性行级 Bug 及已被现有规范/Linter 覆盖的规则，严禁编造无 PR 讨论依据的宏观空话）；
     - 候选草稿 Markdown 正文按三段式落盘：`Principle`（清晰可判定原则）+ `Why / Trade-off`（系统风险与权衡背景）+ `Good Example`（若 PR 中存在正面落地实现，引用真实仓内文件路径/接口名或简短范式，无则留空）；
     - `enforcement_hint` 枚举：`"mechanical_check"`（建议硬化为 Linter/`go/ast` 架构单测）| `"judgment_rule"`（建议合入 `CODING_STANDARDS.md`）| `"adr_decision"`（建议沉淀进 `docs/adr/`）；
     - 非 `--dry-run` 时**仅**通过 `statefs` 写入 `<repo_state_dir>/candidates/<id>.md`（`source: "pr-learn:#..."`），**严禁写入 `precedents/`**。
  2. **`cr learn list [--candidates] [--active] [--json]`**：展示本地草稿与活跃待转正判例（含 `[ORPHAN]` 与转正提醒）。
  3. **`cr learn accept <id> [--kind rule|exemption] [--scope <glob>]... [--json]`**：原子将草稿从 `candidates/` 移入 `precedents/`，并在输出附带转正提醒。
  4. **`cr learn reject <id> [--json]`**：删除指定草稿。
  5. **`cr learn rm [<id>] [--orphans] [--all] [--dry-run] [--json]`**：
     - 精确传入 `<id>` 删除 `<repo_state_dir>/precedents/<id>.md`；
     - `--orphans` 删除所有绑定目录已消失的孤儿判例；`--all` 清空所有已转正判例；`--dry-run` 仅预览待删列表不执行删除；
     - `<id>`、`--orphans`、`--all` 三者互斥且至少指定其一。
  - **兼容别名**：保留顶层 `cr precedent` 别名映射到 `cr learn`（不在 `cr --help` 主列表强调，确保既有测试与脚本过渡平滑）。
  - 更新 `cr guide` 与 `skills/cr/SKILL.md` 指引，说明 `cr learn` 入口及 `unpromoted_precedents` 告警语义（**Author Agent** 写代码仅依据正式文档与 Linter，不要求在编码前调用 `cr learn list` 查暗规则）。

- **语义退出码**：
  - `0`：全部 `cr learn` 操作成功（含零有效线程或 `--dry-run`）；
  - `1`：参数非法、`gh` 不可用/未认证、`--input` 解析失败、Schema 重试失败或目标 ID 不存在。

## Testing Decisions

- **好测试的核心判准**：
  - 全程零外网、零真实 GitHub API 与零真实大模型调用；所有测试以隔离的 `CR_HOME = t.TempDir()` + 真实临时 Git 仓库驱动顶层 `cli.Execute`。
- **被测模块与测试接缝**：
  1. **仓库零写入与 `*os.Root` 沙箱测试**：
     - 对真实临时 Git 仓库运行完整 `start` → `reply` → `resolve` → `learn accept` → `stats` 周期，对 `<repoRoot>`（含 `.git/index` 与 `HEAD`）执行运行前后全目录树快照比对，**硬性断言零新增、零修改、零删除**，且无 `.review/` 目录产生；
     - `internal/statefs` 单测验证 `../escape`、绝对路径与内部向外软链全部被 `*os.Root` 内核级拦截；
     - `internal/arch_test.go` 运行 `go/ast` 扫描并验证全仓达标；
     - 多 `git worktree` 测试验证两个 worktree 共享 `precedents/` 与 `stats/`，同时拥有各自独立的 `sessions/` 与 `workspace.lock`。
  2. **`--config` 与 `unpromoted_precedents` 测试**：
     - 验证 `--config <repo/docs/cr.yaml>` 覆盖 `<CR_HOME>/config.yaml`；显式缺失文件返回退出码 `1`；
     - 验证 `precedents/` 非空时 `start` / `reply` / `status` 均发出 `unpromoted_precedents` 告警，执行 `cr learn rm <id>` 后告警消失。
  3. **`cr learn` 挖掘、架构/API 原则提炼与生命周期测试**：
     - 离线 `--input <prs.json>` 验证 PR 顶层 `body`/`reviews`/`comments`/`changed_files` 与行内线程合并采集、`body`（`60` 行 / `4 KB`）与 `diff_hunk`（`40` 行）裁剪、`[bot]`/短评过滤、零线程短路、`LinterConfigs` 注入、三段式正文（`Principle` / `Why / Trade-off` / `Good Example`）、`enforcement_hint` 三分类（含 `adr_decision`）、去重、`--dry-run` 零写盘与 `candidates/` 严格隔离；
     - 伪 `gh` 脚本验证 `gh pr list --state merged --json ...` 与 `gh api .../comments` 只读调用参数及未登录报错指引；
     - `list` / `accept` / `reject` / `rm <id>` / `rm --orphans --dry-run` / `rm --all` 全覆盖；
     - **L4 效果评测门禁（`cr eval --subset learn`）**：详见 [docs/test-plan.md](../../test-plan.md) §2，通过 `testdata/eval/learn-*.yaml` 黄金 PR 语料检验 `learn_noise_rejection == 100%`、`learn_consensus_recall >= 85%`（零极性翻转）、`learn_scope_tightness == 100%` 与 `learn_closed_loop_lift == 100%`（`Learn -> Accept -> Start` 闭环增益）；发版前辅以真仓 80%/20% 时间切分留出回测（人工采纳率目标 `>= 70%`）及运行期 `cr stats` 追踪 `pr-learn:*` 命中与推翻率。
- **既有测试先例**：
  - 升级 `internal/testutil.RepoFixture` 内建隔离临时 `CR_HOME`，确保现有测试套件平滑切换至 `~/.cr/` 架构。

## Out of Scope

- 自动迁移旧版 `<repo>/.review/` 目录到 `~/.cr/`（`cr` 尚未正式发 `v0.1.0`，保持零历史包袱）。
- 自动改写被审仓库的 `CODING_STANDARDS.md`、`GLOSSARY.md`、`docs/adr/` 或 `.golangci.yml`（严格遵守 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)）。
- 从沉默合入、无评论交锋的历史代码中强行逆向猜测宏观系统架构（宏观架构仍由正向 `ADR`/`Spec` 定义）。
- 对历史 PR 评论建立黑盒向量库或 RAG 检索索引（与 [ADR-0003](../../adr/0003-git-tracked-canonical-docs-and-scoped-precedents.md) 相悖）。

## Further Notes

- JSON 载荷契约同步冻结于 [docs/protocol-and-config-schema.md](../../protocol-and-config-schema.md) §2、§4.6。
- 对应 [docs/architecture-blueprint.md](../../architecture-blueprint.md) §3.4、§4.2。
