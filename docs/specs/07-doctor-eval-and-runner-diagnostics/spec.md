# 07: 纯只读环境自检（cr doctor）、评测门禁 CLI（cr eval）与真机诊断加固

**Status:** ready-for-agent

## Problem Statement

Phase 1 完成并经过本机端到端实机冒烟验证后，在研发、排查与 CI 集成环节暴露出四类摩擦：
1. **故障后置爆发**：当前缺少统一的纯只读环境自检入口，只有在发起 `cr start` 后才发现外部 `Runner` 二进制缺失、配置文件拼写错误、`~/.cr/`（`CR_HOME`）或 `/tmp` 隔离沙箱目录不可写，或 `~/.cr/repos/<key>/precedents/` 中堆积了孤儿/待转正 **Precedent**。
2. **评测能力缺少 CLI 入口**：[internal/eval](../../../internal/eval) 跑分器与 15 个黄金样本已经就绪，但目前仅能通过 `go test` 调用，业务仓库无法独立运行自定义样本集、按子集/单用例调试，也无法在 CI 中对比基线并按退出码拦截退化。
3. **外部 `Runner` 报错信息被吞**：实机调用 `codex` 遇 `401 InvalidApiKey` 时，错误信息输出在 JSONL `stdout` 而 `stderr` 为空，导致终端仅打印 `exit status 1`，排障成本高。
4. **外部原版 Skill 的近因效应风险**：目前 `BuildLensPrompt` 仅在 Prompt 开头放置无头只读约束，而在 `<cr_lens_instructions>` 末尾直接结束；当直接挂载 `~/.agents/skills/` 中的原版交互式 `SKILL.md` 时，模型更容易顺着末尾段落尝试调用宿主提问或子智能体派生工具。

## Solution

新增两个 100% 遵守 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)（对被审仓库物理零写入）的 CLI 子命令 `cr doctor` 与 `cr eval`，并落地两处低侵入真机诊断加固：
- **`cr doctor`（100% 纯只读体检）**：默认毫秒级零联网、零大模型调用，回显解析后的 `cr_home` 与 `repo_state_dir` 并执行 6 类健康检查（`git`、`config`、`runners`、`lenses`、`precedents`、`state_and_sandbox`），绝不删除或修改任何文件（孤儿或已转正 **Precedent** 清理统一引导至 `cr learn rm`）；可选 `--probe-runners` 发起轻量 `30s` 只读探针提前暴露鉴权/密钥问题。
- **`cr eval`（仅输出至 `stdout`）**：将现有 `internal/eval` 封装为标准 CLI 门禁命令，支持自定义评测目录、子集/单用例过滤、基线对比、JSON/Markdown 双格式输出至标准输出（不设向仓库任意路径写文件的 `--out` 标志）与语义退出码（`0` 通过 / `10` 门禁未达标 / `1` 运行错误）。
- **两处真机加固**：① `CodexRunner` 与 `AgyRunner` 在非零退出且 `stderr` 为空时，从 JSONL `stdout` 提取并净化结构化错误摘要写入 `ErrNonZeroExit`；② 在 `BuildLensPrompt` 的 `</cr_lens_instructions>` 后追加极简 `<cr_execution_override>` 封底约束块，压制近因效应。

## User Stories

1. 作为人类开发者，我希望运行 `cr doctor` 在 `<200ms` 零联网、零大模型调用前提下，一次查清 `cr_home`、`repo_state_dir`、`git` 仓库状态、配置合法性、已配置 `Runner` 可执行文件、**Review Lens** 解析来源与兼容性告警、孤儿及未转正 **Precedent** 以及 `~/.cr/` 与临时沙箱目录可写性，以便在 `cr start` 前提前发现环境问题。
2. 作为人类开发者，我希望在切换或排查本机 `agy` / `codex` 登录态与密钥时运行 `cr doctor --probe-runners`，对每个配置的 `Runner` 发起轻量 `30s` 只读探针并在输出中直接看到脱敏后的真实报错（如 `401 InvalidApiKey`），以便快速定位鉴权或网络故障。
3. 作为人类开发者，我希望 `cr doctor` 保持 100% 纯只读（绝不自动删判例或改配置），当检测到失效 `scope` 孤儿或尚未转正的本地 **Precedent** 时仅给出清晰告警并引导我使用 `cr learn rm --orphans` / `cr learn rm <id>` 处置。
4. 作为人类开发者，我希望 `cr doctor --json` 输出严格 `snake_case` 结构化诊断结果，且仅当 `summary.errors > 0` 时返回退出码 `1`（纯 `warn` 仍返回 `0`），以便脚本与 CI 区分致命错误与建议提示。
5. 作为人类开发者，我希望运行 `cr eval` 直接对本仓库或自定义目录（`--dir <path>`）执行黄金样本评测，支持按 `--subset` / `--case` 快速复测单一场景，支持 `--baseline <report.json>` 对比召回率与干净样本零阻塞率，并将完整报告直接打印至 `stdout`（方便管道重定向 `> report.json`，严格不写目标仓库）。
6. 作为 CI 维护者，我希望 `cr eval --json` 严格区分三种退出码：达标 `0`、门禁失败 `10`、参数/YAML/运行错误 `1`，以便流水线在提示词或规则变更引发质量退化时准确阻断。
7. 作为人类开发者，我希望当 `codex` 或 `agy` 因密钥失效、配额耗尽或模型不可用返回非零退出码且 `stderr` 为空时，错误信息中能直接呈现从 JSONL `stdout` 提取的单行摘要，而不是无意义的 `exit status 1`。
8. 作为人类开发者，我希望在 `BuildLensPrompt` 挂载任何外部 `SKILL.md` 时，Prompt 末尾都带有简短的 `<cr_execution_override>` 封底禁令，明确禁止调用交互提问工具、嵌套子智能体工具与原地改写仓库文件，降低近因效应引发挂起的概率。

## Implementation Decisions

- **`cr doctor [--probe-runners] [--json]` 契约（纯只读）**：
  - 响应顶层回显解析后的 `cr_home`（如 `/Users/me/.cr`）与 `repo_state_dir`（如 `/Users/me/.cr/repos/code-review-8f3a1c2b`，若不在 Git 仓库内可为空并记 `git` 告警/错误）。
  - 依次检查 6 个固定 `category`：
    1. `git`：`git` 二进制可用性、当前目录位于有效 Git 工作区，以及 `git rev-parse --git-common-dir` 解析成功（用于定位仓外状态键）；
    2. `config`：按 `cr --config <path>` > `CR_CONFIG` > `<CR_HOME>/config.yaml` > 默认值加载并校验全部枚举/超时字段（显式指定的 `--config` 文件缺失或 YAML 语法错误记为 `error`）；
    3. `runners`：收集 `lead_reviewer` 与所有 `enabled: true` 的 **Review Lens**（跳过原生 `command` 透镜，优先使用 `lens.ResolveAll` 结果）所引用的 `Runner` 及去重后的 `model` 列表，执行 `exec.LookPath` 校验（`lead_reviewer` 或全部启用透镜均缺失二进制时记为 `error`，仅部分可选透镜缺失时记为 `warn`）。启用 `--probe-runners` 时，在临时空目录中按去重后的 `(runner, model)` 组合逐一执行 `30s` 超时的只读临时探针（`SandboxRepoReadOnly`、`Ephemeral: true`，单 `Runner` 任一模型失败立即短路返回 `error` 并附模型名与净化后的错误摘要），以便在 `cr start` / `cr learn` 前提前暴露不可用的默认模型标识或账号套餐不匹配。
    4. `lenses`：调用 `lens.ResolveAll`，逐镜检查解析来源（`repo` / `external` / `vendored` / `native_cmd`）并将 `CheckCompatibility` 发现项输出为 `warn`；
    5. `precedents`：调用 `memory.LoadPrecedents` 读取 `<repo_state_dir>/precedents/`；将孤儿 `scope` 记为 `warn`（`hint: "run cr learn rm --orphans"`），将非空未转正的本地判例记为 `warn`（`unpromoted_precedents`，`hint: "promote into linter/canonical docs, then run cr learn rm <id>"`）；
    6. `state_and_sandbox`：检查 `os.TempDir()`（用于 `/tmp/cr-verify-*` 隔离快照与临时索引）、`<CR_HOME>` 及 `<CR_HOME>/cache/lenses/` 的读写权限（通过临时目录/探针检测并在结束后立即清理）。
  - 退出码规则：`summary.errors == 0` → `0`；`summary.errors > 0` → `1`。
  - CLI `Dependencies` 增加可选 `RunnerFactory`（默认 `runner.NewByName`），便于在单测中离线注入探测替身验证 `--probe-runners`。

- **`cr eval [--dir <path>] [--subset <name>] [--case <id>] [--runner <agy|codex>] [--baseline <report.json>] [--min-recall <float>] [--json]` 契约**：
  - 复用 `internal/eval` 既有加载、运行、评分、基线对比与 Markdown 格式化能力；不得在 `internal/cli` 复制评测计算逻辑。
  - `--dir` 默认解析：若 `<repoRoot>/testdata/eval` 存在则使用；否则返回退出码 `1` 并提示通过 `--dir <path>` 指定样本目录。
  - **纯只读无 `--out`**：评测报告一律输出至 `stdout`（JSON 或 Markdown），由调用方决定是否通过 Shell 重定向落盘，严格遵守 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)。
  - `--subset` 仅接受 `positive` / `negative` / `adversarial` / `ablation` / `learn`；`--case` 支持按精确用例 ID 过滤；过滤结果为空时报错返回退出码 `1`。
  - `--min-recall` 仅允许 `[0, 1]` 范围覆盖 `Thresholds.MinRecall`；默认沿用 `eval.DefaultThresholds()`（干净负样本零阻塞 `100%`、无据 **Rebuttal** 驳回 `100%`、增量作用域锁干净率 `100%`、**Precedent** 消融误报消除 `100%`，以及 `learn` 子集 4 项准出红线：`learn_noise_rejection == 100%`、`learn_consensus_recall >= 85%` 且零极性翻转、`learn_scope_tightness == 100%`、`learn_closed_loop_lift == 100%`）。
  - `--baseline <report.json>`：读取历史 `SuiteReport` 或外部基线 JSON（兼容 `internal/eval.CompareBaseline`），写入 `report.Baseline` 字段并在报告中展示差异。
  - CLI `Dependencies` 增加可选 `EvalRunnerFactory func(c *eval.Case, variant string) protocol.Runner`（为空时按 `--runner` 或默认 `agy` 调用 `runner.NewByName`）。
  - 退出码规则：`report.Passed == true` → `0`；`report.Passed == false` → `10`（`ExitChangesRequested`）；参数/目录/YAML/IO/未知 Runner 错误 → `1`。

- **Runner `stdout` 结构化错误摘要提取**：
  - `internal/runner/codex.go`：非零退出且 `stderr` 空白时，扫描 JSONL `stdout` 提取最后一条 `type: "error"` 或 `type: "turn.failed"` 的 `message` / `error.message`。
  - `internal/runner/agy.go`：非零退出且 `stderr` 空白时，优先从 `stream-json` `event: "result"` 的 `result.error` 提取，其次匹配 `AGY_ERROR:` 行或单对象 envelope 的 `error` 字段。
  - 统一经由净化函数压缩换行与空白并截断至 `<= 512` 字节，拼入 `ErrNonZeroExit` 错误链，确保不含大段 Diff 或敏感 Prompt 回显。

- **`<cr_execution_override>` 封底约束**：
  - 在 `internal/reviewer/context.go` 的 `BuildLensPrompt` 末尾（`</cr_lens_instructions>` 之后）追加简短固定封底块 `<cr_execution_override>`，显式禁止调用 `ask_question` / `AskUserQuestion`、禁止调用 `invoke_subagent` / `define_subagent` / `run_workflow`、禁止修改被审仓库文件，并重申当前为只读单进程无头审查；当自定义 `command` 与 `skill` 组合时在 `<cr_context>` 附带 `skill_dir` 与 `companion_dirs`。

## Testing Decisions

- **好测试的核心判准**：
  - 全部默认测试零外网、零真实大模型调用，通过顶层 `cli.Execute` 与真实临时 Git 仓库 + 隔离临时 `CR_HOME` 断言 stdout JSON/文本、退出码及**被审仓库零写入**。
- **被测模块与测试接缝**：
  1. **主测试接缝（CLI 入口 + 注入依赖替身）**：
     - `cr doctor`：覆盖健康仓库（exit `0`、`errors: 0`、正确回显 `cr_home` & `repo_state_dir`）、缺失 `lead_reviewer` 二进制（exit `1`）、仅部分透镜缺失（exit `0` + `warn`）、非法配置 YAML（exit `1`）、孤儿与未转正 **Precedent** 告警且原文件未被删除、`--probe-runners` 模拟 `401 InvalidApiKey` 失败输出与成功输出、`--json` 完整 schema 校验。
     - `cr eval`：覆盖 `testdata/eval` 默认探测、指定 `--dir` / `--subset`（含 `learn` 子集 4 项红线聚合指标） / `--case`、门禁全绿退出码 `0`、红线未达标退出码 `10`、`--baseline` 对比字段、以及非法 `--subset`/空目录退出码 `1`。
  2. **子进程适配接缝（`internal/runner` 与 `internal/reviewer` 单测）**：
     - 伪 CLI 脚本模拟 `codex`（空 `stderr` + JSONL `401 InvalidApiKey`）和 `agy`（空 `stderr` + `stream-json` `status: "ERROR"` / `AGY_ERROR:`）非零退出，断言 `ErrNonZeroExit` 包含截断单行错误摘要；断言 `BuildLensPrompt` 在 `</cr_lens_instructions>` 之后稳定包含 `<cr_execution_override>` 封底禁令。
- **既有测试先例**：
  - 复用 `internal/testutil` 的 `RepoFixture`、`ScriptedRunner` 及 `internal/cli/cmd_lens_test.go`、`cmd_stats_test.go` 风格。

## Out of Scope

- 在 `cr doctor` 中删除或修改任何判例/配置文件（清理动作统一收敛至 **Spec 08** 的 `cr learn rm`）。
- 在 `cr doctor` 中自动修改用户 `~/.codex/config.toml`、`~/.gemini/` 登录态或安装缺失二进制。
- 为外部 `~/.agents/skills/` 自动做复杂 Markdown 章节级运行期去壳编译器。

## Further Notes

- 对应 [docs/architecture-blueprint.md](../../architecture-blueprint.md) §4/§6 Phase 2 中的 `cr eval` 与 `cr doctor`；JSON 输出契约同步登记至 [docs/protocol-and-config-schema.md](../../protocol-and-config-schema.md) §4.4–§4.5。
