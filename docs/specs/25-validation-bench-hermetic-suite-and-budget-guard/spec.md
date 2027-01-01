# 25: `cr bench` 原生 Validation Bench 防泄漏套件评测与预算熔断

**Status:** ready-for-agent

## Problem Statement

在 `cr v2`（[Spec 24](../24-cr-v2-typed-compile-hunt-falsify-prove-engine/spec.md) / [ADR-0015](../../adr/0015-clean-slate-v2-compile-hunt-falsify-prove-pipeline.md)）落地单 PR `cr bench` 后，若想用公开基准 `greptileai/validation-bench`（v0.1：168 个真实 PR、1,046 条标注缺陷）以低于 `$5` 的成本快速且无泄题地验证 `cr v2` 的实际效果，用户面临四项直接痛点：

1. **官方跑法成本与环境门槛过高**：官方 `harbor run` 全量执行 `168 PR × k=3 = 504` 次容器化评审，包含大量与分布式后端无关的前端/客户端仓库；第二步 `validation-bench-judge` 还会对每条未匹配评论启动双容器重型 Agent（`claude-opus-5-5` high + `gpt-6.2-sol` high）重读代码判真假，往往比评审本身更贵；且容器隔离无法直接复用宿主机已登录的 CLI 订阅额度。
2. **单任务 `instruction.md` 坐标字段不兼容导致静默空 Diff**：Validation Bench v0.1 实际写入的 base64 JSON 键名为 `merge_base_sha` / `base_sha` / `head_sha` / `repo` / `pr`，而当前 `cr bench` 仅读取 `base_commit`，在未显式传入 `--base` 时会静默回退到错误基准甚至产生空 Diff。
3. **两类 PR 评论泄漏通路尚未形成物理级闭环**：只禁用本地 `Bash`/`curl` 仍不够——如果评测使用了默认挂载服务端 `search_web` 的 Runner（如 `agy`），云端 API 仍可替模型搜索 GitHub PR 讨论与后续修复；同时宿主机 `~/.codex/config.toml` 或全局 MCP 可能被静默继承，将 GitHub/Fetch 工具暴露给评审模型；仓库自身历史、远端 URL、工作目录路径或剥离后的 `TreeSHA` 残留也可能向模型泄露 `owner/repo` 与 PR 编号。
4. **缺少低成本批量打分与并发安全预算熔断**：缺少原生免 Docker 浅拉取、预设分布式后端子集、按官方准则（`confidence >= 0.6`）单轮批量语义配对打分，以及在并发调度下按预留口径安全停机、实花结算可审计的预算熔断器。

## Solution

在不引入 Docker / Harbor / Bun 外部强制依赖、保持 `CGO_ENABLED=0` 单静态二进制与单任务 `cr bench`（`stdout` 纯 `{"comments": [...]}`）完全兼容的前提下，构建原生防泄漏套件评测与预算熔断闭环：

1. **单 PR 坐标兼容与盲审脱敏**：`cr bench` 解析 `instruction.md` 中的 base64 任务载荷时按 `merge_base_sha > base_commit > base_sha > greptile-base` 顺序确定对比基准；默认启用盲审（`--blind=true`），绝不将 `repo`、`pr` 编号、`url`、`title`/`description` 或 GitHub URL 注入猎手或 **Lead Reviewer** 提示词（`instruction.md` 正文、JSONL 的 `title`/`description` 仅用于 humans/报告，不进入任何模型 prompt）。盲审范围限定为 **cr 生成的元数据、cwd 路径、`.git` 元数据/对象与合成提交**：通过不透明快照目录、仅含两枚固定身份合成提交的净化 Git 历史、以及从 base/head 两棵树中剥离官方配置清单，保证模型无法从这些通道反查真实仓库与 PR。仓库内已跟踪的源码/文档（含按官方语义保留的 `README.md`、`AGENTS.md`、`CLAUDE.md`、`go.mod` 等）属于被审内容本身，不做内容涂抹，可能在正文中出现仓库名或链接（与官方 `snapshot.sh` 一致），不纳入盲审不泄漏承诺。
2. **`cr bench suite` 免容器浅快照套件驱动与预设子集**：直接消费 Validation Bench 的 `data/validation-bench-v0.1.jsonl` 与 `data/ground-truth-v0.1.jsonl`，内置 `distributed-12`（12 个跨 Go/Rust/Java/C++/Python 的高信号 PR）与 `distributed-54`（12 个分布式后端仓库的 54 个 PR 全集）预设，并支持 `--tasks` / `--repos` / `--max-files` / `--limit`。复用官方 `snapshot.sh` 浅拉取语义（`--depth=1` 拉取 `merge_base_sha` 与 `head_sha`、新鲜 `git init --template=` 且关闭 reflog/gc、隔离宿主 git 配置、`git gc --prune=now`），但**不使用** `git replace --graft`：直接从 base/head 原始树生成净化树（同时剥离官方配置清单），以固定身份与固定消息重建两枚合成提交指向净化后的树，使快照内不含真实提交对象、作者、消息、`refs/replace`、远端 URL、reflog、`FETCH_HEAD`、alternates 或缓存路径。
3. **`--hermetic`（默认开启）双通道物理防泄题沙箱**：
   - **封死云端搜索与全局工具通道**：`--hermetic` 下启动前硬拒 `agy`、`qoder` 及任意非 `claude`/`codex` Runner（`exit 1`），并在 Runner 工厂运行时再次拒绝非白名单 Runner 作为纵深防御；bench 模式禁用 `--tier plus` 的 PATH 自动选 Runner 回退，`models.plus` 为空时仅告警并回退 base（或使用显式配置的 `models.plus`，其 Runner 同样必须通过 hermetic 校验）。`claude` 强制启用 `--bare`、`--strict-mcp-config`、`--disable-slash-commands` 与只读三工具（`Read,Grep,Glob`）白名单，且明确要求 API Key / `apiKeyHelper`（缺少时启动前 Fail-Closed）；`codex` 使用仅含认证文件的临时隔离 `CODEX_HOME`（不复制 `config.toml` / `mcp_servers`），维持 `-s read-only -c web_search="disabled" -c approval_policy="never"` 并禁用 `collab`/`multi_agent_v2`/`browser_use`/`computer_use`/`apps`/`plugins`/`hooks`/`multi_agent`/`image_generation` 等内置功能；子进程环境变量按白名单重建，不透传与评审无关的宿主凭据。
   - **封死本地出网通道**：进程内启动监听 `127.0.0.1:0` 的临时 HTTP CONNECT + absolute-form HTTP 白名单代理（仅放行有效 Runner/模型端点，硬拉黑 `*github.com`、`*githubusercontent.com` 与常见搜索引擎域名），统一覆盖子进程 `HTTPS_PROXY`/`HTTP_PROXY`/`ALL_PROXY`（大小写）并清空 `NO_PROXY`；hermetic 下禁用 Claude thinking proxy（不再读取宿主 `ANTHROPIC_BASE_URL`，CLI 直接经 CONNECT 代理访问显式白名单端点）。结合 macOS Seatbelt `sandbox-exec` 内核沙箱，仅允许子进程树连接该本地代理端口并限制文件系统读写到系统/运行时目录、快照目录与隔离 `CODEX_HOME`/HOME/临时目录。宿主内核沙箱不可用时**默认 Fail-Closed（`exit 1`）**；Linux v0.1 不支持该沙箱时同样 Fail-Closed（仅 `--hermetic=false` 可显式放宽）；套件报告如实输出 `hermetic_mode`、`contacted_hosts`、`blocked_egress_attempts` 与 `blocked_egress_scope`。
4. **单轮批量语义打分器与并发预留预算熔断（默认 `$5.00`）**：
   - 内置匹配器默认使用官方同一模型 `claude` + `claude-sonnet-5-5`（可用 `--grader-runner`/`--grader-model` 覆盖，覆盖后不再保证与官方分数同口径），对每个 PR 以零工具（`--tools ""` 且显式 `--disallowed-tools`、`MaxTurns=--structured-turns`，默认 2 轮）JSON Schema 调用返回**所有** `(ground_truth_issue, review_comment)` 配对的 `confidence`，由 Go 代码执行 `>= 0.6` 过滤、每条 issue 取最高置信评论（并列取最小评论下标）、允许单条评论匹配多条 issue，以及按 `filePath:effectiveLine:body` 集合计算 matched 评论（计数按评论出现次数，不因同 key 去重），汇总 `p0_p1_recall`（池化）、`overall_recall`（逐 PR recall 均值）、`raw_precision`（严格精度）与 `unmatchedComments`；同时保留可选 `--grader-cmd` 对接官方 `bun review-score.js`（实测接口为 `<cmd> <review.json> <ground_truth.json> <out-dir> --precision`，始终传 `--precision` 以获得 `unmatchedComments`），以及可选 `--judge-precision` 对未匹配评论做单轮 `{real, onDiff, severity}` 裁决并输出 `judged_precision` 与 `f1`。
   - 引入并发预留账本：以“每 PR 预留覆盖 review + 内置打分 + Precision 裁决”为单一预留项，调度每个新 PR 前在互斥锁下原子校验准入不等式（`--max-cost-usd 0` 表示不限制并跳过该不等式）；接近上限自动降为有效单并发；触顶时等待飞行中 PR 完成结算后安全停机并输出已完成样本的报告（`budget_halted: true`，零样本丢失）。缺 usage 的调用按角色保守预算计费、整个 PR 缺 usage 按 PR 预留计费；若单 PR 实际结算超出其准入预留，立即标记 `budget_overrun_usd` 与 `budget_halted_reason: "reserve_overrun"` 并停止新派发，不假装保证不可能达到的刚性现金上界。

**定量算账（`k=1` 对比 `1x` = `distributed-12` 12 PR 与 `5x` = `distributed-54` 54 PR；以下为配置默认模型与默认预留下的估算，非确定性承诺，最终以报告 `reserve_per_pr_usd`/`total_cost_usd` 为准）**：
- **`1x`（`distributed-12`，12 PR，中位 3 文件 / 54 标注缺陷）**：首次浅拉取约 `15–25 s`（缓存复跑 `< 2 s`）；`--tier base` 使用 `gpt-6.2-sol` / `claude-sonnet-5` 评审约 `$0.50–$0.95`（使用 `claude-opus-5` 约 `$1.10–$1.80`）+ 单轮批量语义打分约 `12 × ~$0.012–$0.02 ≈ $0.15–$0.24`（若开启轻量 Precision 裁决另加 `~$0.45`）$\implies$ **API 标价估算总计约 `$0.65–$2.40`（严格 `< $5.00`）**，默认 `2` 并发墙钟约 `3–5 min`（`--concurrency 3` 约 `2.5–4.5 min`）。注意：`--hermetic=true` 下 `claude --bare` 只接受 API Key / `apiKeyHelper` 认证，按 API 实际计费；复用本机订阅时现金增量 `$0` 仅适用于 `codex` 隔离认证或显式 `--hermetic=false` 的本地订阅场景，预算与 `total_cost_usd` 始终按 API 标价记账。
- **`5x`（`distributed-54`，54 PR，均值 8 文件）**：`sonnet-5` / `gpt-6.2-sol` 全量 API 标价估算约 `$4.10` 评审 + `$0.80` 打分 = **`~$4.90 <= $5.00`**；由于启发式默认预留（见 §6 公式）可能高于尾段每 PR 实花，常在约 `45–54` 个 PR 处提前安全停机并输出已完成子集的汇总指标（可用显式 `--reserve-per-pr-usd` 由用户校准；估算非承诺）。若选用 `opus-5`（全量约 `$9.80`），预留熔断器会在预留耗尽处（约 20–27 个 PR，取决于默认预留公式结果与模型定价）安全停机并输出已完成子集的汇总指标。仅使用 codex 订阅且无 Claude 凭据时，默认内置 grader 会因缺少 Claude 认证在启动前 Fail-Closed，需要配置 `--grader-cmd`（或提供 Claude API Key / `--hermetic=false`）。

## User Stories

1. 作为评审工具开发者，我希望直接运行 `cr bench suite --data-dir <vb> --preset distributed-12` 在几分钟和 `$5` 以内验证 `cr v2` 效果，以便无需搭建 Docker / Harbor 环境即可获得可复现基准指标。
2. 作为使用单 PR `cr bench --instruction <file>` 的评测用户，我希望省略 `--base` 时自动按 `merge_base_sha > base_commit > base_sha > greptile-base` 解析基准提交，以便不会因字段名差异误跑出空 Diff。
3. 作为严谨的基准评测者，我希望 `cr bench` 与 `cr bench suite` 默认启用盲审脱敏，不向猎手和 **Lead Reviewer** 泄漏 cr 注入的 `owner/repo`、`pr` 编号、GitHub URL、原始提交信息或 cwd 路径；仓库已跟踪文档本身可能包含仓库名（与官方环境一致），不属于盲审范围。
4. 作为担心服务端搜题泄漏的用户，我希望在 `--hermetic` 默认开启时，启动前直接硬拒 `agy`、`qoder` 及未知 Runner 并给出清晰错误提示，以便不会误把可能泄题的结果当成真实分数。
5. 作为使用 `claude` Runner 跑基准的用户，我希望 `--hermetic` 强制启用 `--bare` 与 `Read,Grep,Glob` 只读工具白名单，同时明确要求 API Key 或 `apiKeyHelper`（缺少时启动前 Fail-Closed 提示），以便切断全局 Hooks、Skills、MCP 以及 `Bash`/`WebFetch`/`WebSearch` 且不静默认证失败。
6. 作为使用 `codex` Runner 跑基准的用户，我希望 `--hermetic` 为子进程构造仅含认证凭据的隔离 `CODEX_HOME`、保持 `-s read-only -c web_search="disabled"` 并禁用浏览器/插件等内置功能，以便阻断本机全局配置与内置工具通道。
7. 作为零信任安全要求的评测者，我希望 `cr` 在进程内启动仅放行模型 API 域名的本地 HTTP CONNECT 白名单代理并套用 macOS Seatbelt 内核沙箱，以便从内核层物理封死对 `github.com` 与搜索引擎的任何直连；在无该沙箱的平台（如 Linux v0.1）默认 Fail-Closed。
8. 作为在受限容器或不支持嵌套内核沙箱的环境下执行评测的用户，我希望 `--hermetic` 在内核沙箱不可用时默认 Fail-Closed（`exit 1`）而非静默降级为放开外网，以便永不产出虚假的“无泄漏”成绩。
9. 作为需要审计评测隔离性的用户，我希望套件报告包含 `hermetic_mode`、`contacted_hosts`、`blocked_egress_attempts` 与 `blocked_egress_scope` 等可审计字段，以便跑完后一眼验证整个过程只访问了模型 API 域名，并知道内核拒绝的直连不被代理计数。
10. 作为做回归验证的开发者，我希望评测支持按 `CR_HOME` 缓存浅拉取的 Git 对象并支持复用历史快照，以便第二次切换 `--tier base|plus` 对比测试时无需重复拉取远端。
11. 作为防止仓库历史配置污染评测的用户，我希望快照准备阶段按官方清单自动移除 `.agents`、`.claude`、`.coderabbit*`、`.github/copilot-instructions.md`、`.github/instructions`、`.cursor*`、`.cline*`、`.qodo` 等第三方评审/Agent 规则，且这些路径从 base/head 两棵树与工作区中彻底消失，以便与 Validation Bench 官方环境等价且不会经 `TreeSHA` 回流。
12. 作为分布式后端开发者，我希望通过 `--preset distributed-12` 或 `--preset distributed-54` 一键筛选与我业务栈匹配的多语言后端 PR（Go/Rust/Java/C++/Python），以便避免为前端和客户端 PR 浪费预算。
13. 作为希望先低成本冒烟试跑的用户，我希望使用 `--limit 2`、`--tasks <id,...>`、`--repos <owner/repo,...>` 或 `--max-files N` 精确裁剪评测样本，以便用 `< $0.20` 先验证链路畅通。
14. 作为严格控费的开发者，我希望 `--max-cost-usd` 默认设为 `5.0`，并在并发调度前采用启发式保守预留公式防止飞行中任务穿透预算；缺 usage 调用按保守额度计费，若单 PR 结算超预留则立即停止派发并在报告透明标记 `budget_overrun_usd`。
15. 作为预算接近耗尽时的评测用户，我希望触及预算上限时程序安全停机、写出已完成 PR 的有效得分并标记 `budget_halted: true` 与未执行计数，以便不浪费已花费用也不丢失部分结果。
16. 作为需要官方打分对齐的评测者，我希望默认使用与官方同模型（`claude-sonnet-5-5`）的零工具批量 JSON Schema 语义匹配器按官方口径计算 `p0_p1_recall`、`overall_recall` 与 `raw_precision`，同时能通过 `--grader-cmd` 可选调用官方 `bun review-score.js`。
17. 作为关心误报率的评测者，我希望通过可选 `--judge-precision` 对 `unmatchedComments` 执行单轮轻量 `{real, onDiff, severity}` 裁决并输出 `judged_precision` 与 `f1`，以便在 `$5` 内兼顾召回率与精确率。
18. 作为使用 CLI 订阅额度跑评测的用户，我希望报告区分 API 标价估算成本与计费精度标识（`exact` / `estimated`）以及外部 grader 成本边界，以便准确追踪支出与预算消耗。
19. 作为希望横向对比 `cr v2`（`--tier base` vs `--tier plus`）与历史版本的开发者，我希望 `cr bench suite` 支持 `--json` 输出结构化报告及 `--out <dir>` 落盘逐 PR 结果与未匹配评论，以便人工抽检与版本对比。
20. 作为遵守仓库零写仓铁律的维护者，我希望 `cr bench` 与 `cr bench suite` 的所有临时快照、代理状态、隔离 `CODEX_HOME` 与缓存均位于 `CR_HOME` 或系统临时目录中，且通过既有零写仓 AST 门禁检查。

## Implementation Decisions

### 1. 模块边界与既有架构兼容

- 允许在 `internal/bench`、`internal/cli`、`internal/statefs` 扩展套件能力；同时**必须**允许并对以下包做最小必要改动：
  - `internal/runner`：为 claude/codex 增加 hermetic 构造选项（强制 `bare`、隔离 `CODEX_HOME`、环境变量白名单、代理变量注入、Seatbelt 启动器包装、运行时 Runner 名称白名单）与 thinking proxy 禁用开关；
  - `internal/protocol`：为 `TokenUsage` 之外的评审聚合结果增加成本字段（见 §6）；
  - `internal/reviewer`：在 hunter/falsifier/orchestrator 聚合每 PR `CostUSD`/`CostAccuracy` 与调用明细，并暴露 `models.plus` PATH 自动发现开关（bench 模式关闭）；不改变 `Compile -> Hunt -> Falsify -> Prove` 评审策略；
  - `internal/session`：在 `StartOptions` 增加可选的评审结果回调（`OnRound1Result` 或等价返回结构），确保成功或评审报错时都能把已发生成本交给 bench；不把成本字段强制暴露进 `cr start --json`（如暴露需同步更新 `docs/protocol-and-config-schema.md`）。
  - 复用 `reviewer.OrchestratorOptions.RunnerFactory` 接缝在 CLI/bench 侧注入 hermetic 包装后的 Runner；不新增 `exemptPackages` 豁免包，所有临时目录与文件创建统一经由状态隔离层受控接口完成。
- 单 PR `cr bench` 保持 I/O 契约完全兼容：严格向 `stdout` 输出 `{"comments": [...]}`，日志与告警严格输出到 `stderr`，成功评审恒退出 `0`，仅运行期故障退出 `1`（含 hermetic/认证预检失败）。`--hermetic` 默认开启后，使用默认 `agy` Runner 的旧配置会从“可运行”变为启动即 `exit 1`（有意安全默认变更，文档与错误信息必须给出 `--hermetic=false` 或改用 `claude`/`codex` 的迁移提示）；测试中注入 `Orchestrator` 替身时同样执行有效 Runner 校验，除非显式传 `--hermetic=false` 或提供 `claude`/`codex` 配置与对应认证。

### 2. 任务坐标解析与盲审脱敏契约

- `TaskMetadata` 兼容 Validation Bench v0.1 全部坐标字段：`repo`、`pr`、`base_sha`、`head_sha`、`merge_base_sha`、`base_commit`、`title`、`description`。`pr` 为整数、`repo` 为 `owner/repo` 字符串；同时兼容历史 `pr_number` 字段（仅用于本地报告，不进入提示词）。base64 同时支持标准/URL-safe、带/不带 padding，允许标记内换行与空白。
- 基准引用按严格优先级解析：`--base` 显式参数 > `merge_base_sha` > `base_commit` > `base_sha` > `greptile-base`。若元数据缺失且仓库不存在 `greptile-base` tag，则沿用现有 `ResolveBaseRef` 的自动 merge-base/HEAD 回退，而非报错。该优先级用于**选择源树**；物化净化快照后，传给 `Review Session` 的 `BaseRef` 固定为合成快照中的 `greptile-base`，引用原始 SHA 的 Git 对象在快照中不存在。
- 新增 `--blind`（默认 `true`）。盲审的模型可见范围包括：Runner 系统/用户提示词、工作目录路径、仓库工作区文件、`.git` 元数据与对象，以及 cr 编译进提示词的一切 cr 元数据。开启时：
  - 无论单 PR 还是 suite，都在不透明目录（目录名 = 16 位随机/哈希十六进制，不含 task id、repo 或 PR 号）中物化“净化快照”，而不是直接让 Runner 使用真实本地仓库路径；
  - suite 的 base/head 树来自缓存拉取的 `merge_base_sha` 与 `head_sha` 树；单 PR `cr bench` 的 base 树来自解析出的基准引用，**head 树来自零侵入工作区捕获**（等价 `snapshot.Capture` 语义：包含已暂存、未暂存与合格未跟踪文件，保持既有脏工作区评审行为），两者都按 §3 清单净化为新树；
  - 快照 Git 历史由两枚合成提交构成：base 合成提交（树 = 净化后的 base 树，无父提交）与 head 合成提交（树 = 净化后的 head 树，父为 base）；作者/提交者固定为 `cr-bench <snapshot@invalid>`，时间固定为 epoch，提交消息固定为 `base snapshot` / `head snapshot`；`greptile-base` 指向 base 合成提交，HEAD 指向 head 合成提交，且 `git diff greptile-base..HEAD` 与原树差异一致；
  - 不执行 `git replace --graft`；删除 `.git/logs`、`FETCH_HEAD`、`ORIG_HEAD`、`.git/shallow`、`.git/refs/replace`（及 `packed-refs` 中任何 `refs/replace/*` 行）与一切 remote 配置，执行 `git gc --prune=now` 清除所有真实提交对象；快照 `.git` 不得包含 alternates、原仓库/缓存路径或任何远程 URL，`git for-each-ref` 仅允许 `HEAD` 与 `greptile-base`；
  - 仓库内容（被修改的源码、README、保留的 `AGENTS.md`/`CLAUDE.md` 等已跟踪文档）按官方 `snapshot.sh` 语义保留，不做内容涂抹；`--blind=false` 时采用独立工作快照保留原始提交历史（仍执行官方配置剥离、宿主 git 配置隔离与工作区隔离，不做合成提交与原始对象清理），BaseRef 指向快照中的 `greptile-base` tag。
- 盲审测试断言范围：cr 注入的提示词元数据、`WorkDir` 路径、`.git` 文本元数据与提交对象（`git for-each-ref`、`git log --format=%B`、`git show --no-patch --format=fuller`、仅筛选 `commit` 类型的 `git cat-file --batch-check`/`--batch` 输出）均不含 `repo`、`pr`、GitHub URL、原始提交消息/作者/远端路径、缓存路径、alternates 或 `refs/replace`；不对 blob/diff 正文扫描仓库名/URL，不断言仓库已跟踪文档正文不含仓库名。

### 3. 免容器浅快照物化器与预设子集

- Validation Bench v0.1 输入字段契约：
  - `validation-bench-v0.1.jsonl` 每行一个 JSON 对象：`task`（task id，与 `tasks/<task>/` 对应）、`repo`、`pr`、`url`、`base_sha`、`head_sha`、`merge_base_sha`、`merged_at`、`title`、`description`、`changed_files`（整数）、`snapshot`（`pr-commits` | `head-only`）、`bugs[]`（`id`、`severity` ∈ `P0|P1|P2`、`category`、`description`、`locations[{file_path,start_line,end_line}]`、`evidence[]`、`source`、`found_by[]`、`difficulty`）。
  - `ground-truth-v0.1.jsonl` 每行：`task`、`issues[]`，每个 issue 含 `issueId`、`description`、`category`、`severity`（`P0|P1|P2`）、`locations[{filePath,startLine,endLine}]`、`commentBodies[]`（可缺省为空数组）。
  - 跳过纯空白行；非空行 JSON 解析失败、缺必填字段或 `task` 关联校验失败时立即 `stderr` 报行号并 `exit 1`（不得静默跳过）。`--data-dir` 为必填参数，必须包含上述两个文件。
- CLI flags：
  - 单 PR `cr bench`：保留 `--repo <path>`、`--base <ref>`、`--tier base|plus`（可选，默认取配置 `session.default_tier`，默认 `base`）、`--instruction <file>`、`--exec-verify`；新增 `--blind`（默认 `true`）、`--hermetic`（默认 `true`）。Runner 由配置决定（不支持 `--runner`）；迁移文档必须给出同时设置 `lead_reviewer`、`models.heavy`、`models.light` 为 `claude`/`codex` 的配置片段，避免只改其中一项仍被 hermetic 预检拒绝。
  - `cr bench suite`：
    - 样本选择：`--data-dir <dir>`（必填）、`--preset distributed-12|distributed-54|all`（默认 `distributed-12`）、`--tasks <id,...>`、`--repos <owner/repo,...>`、`--max-files <N>`（`changed_files <= N`）、`--limit <N>`（`>= 1`）。过滤顺序固定为：预设集合 → `--tasks` 交集 → `--repos` 交集 → `--max-files` 过滤 → 按 `task` 字典序稳定排序 → 取前 `--limit` 个；空集合在启动前 `exit 1` 并报错；未知 task id 不视为错误但会在 `stderr` 告警。
    - 运行控制：`--tier base|plus`（默认取配置 `session.default_tier`，默认 `base`）、`--runner <name>`（可选，接受任意非空 Runner 名，如 `claude|codex|agy|qoder`；仅覆盖主要评审 role：`lead_reviewer`、`models.heavy`、`models.light`，并将这些 role 的模型清空为 CLI 默认模型（等价 `cr eval` 清理 agy 默认模型的行为），避免把 `gemini-*` 传给 codex/claude；`models.plus` 不自动生成也不被覆盖，显式配置项按其自身 Runner/Model 生效并纳入 hermetic 校验；在 `--hermetic=false` 下未知 Runner 名由 Runner 工厂报错，在 hermetic 下 `agy`/`qoder`/未知 Runner 由 §4 预检统一报服务端搜索/未知工具风险并 `exit 1`）、`--model <model>`（可选，必须与 `--runner` 同时使用，否则 `exit 1`；覆盖上述主要评审 role 的模型，不传则用空字符串让 Runner CLI 选默认）、`--concurrency <N>`（默认 `2`，`< 1` 报错）、`--hermetic`（默认 `true`）、`--blind`（默认 `true`）、`--exec-verify`（默认 `false`）、`--grader-cmd <cmd>`、`--grader-runner <name>`（默认 `claude`，仅允许具备零工具能力的 Runner）、`--grader-model <model>`（默认 `claude-sonnet-5-5`）、`--judge-precision`、`--max-cost-usd <usd>`（默认 `5.0`，`0` 表示不限制但必须在命令中显式传入，负数/NaN/Inf 报错）、`--reserve-per-pr-usd <usd>`（可选覆盖初始预留，必须 `> 0` 且有限）、`--json`、`--out <dir>`、`--keep-snapshots`（默认 false，保留净化快照目录用于排障）。
- 快照物化与缓存：
  - 在 `CR_HOME/bench/cache/<repo-slug>-<hash8>` 维护每个上游仓库的裸对象缓存；同一仓库的 fetch 用文件锁串行化，下载先落到同盘临时目录再原子改名；失败半成品清理，缓存持有固定上限（默认 2 GiB，超出按 LRU 淘汰最旧且无活动引用的仓库缓存）。**缓存作为物化 fetch 源**：先确保缓存含所需 `merge_base_sha`/`head_sha`（缺失才访问远端），再以本地路径把所需提交/树 fetch 到新建快照仓库（或等价对象复制），快照仓库随后删除原提交/gc；严禁使用 alternates、`--shared` 或硬链接对象库，缓存目录路径不得出现在快照 `.git` 中。
  - 所有 git 子进程使用**最小白名单环境**重建：仅传 `PATH`、隔离的 `HOME`、`TMPDIR`、`LANG`、`GIT_CONFIG_GLOBAL=/dev/null`、`GIT_CONFIG_NOSYSTEM=1`、`GIT_TERMINAL_PROMPT=0`、`GIT_CONFIG_COUNT=0`、缓存冷启动 `git fetch` 所需的企业代理/证书变量（`HTTPS_PROXY`/`https_proxy`、`HTTP_PROXY`/`http_proxy`、`NO_PROXY`/`no_proxy`、`SSL_CERT_FILE`、`SSL_CERT_DIR`、`GIT_SSL_CAINFO`、`CURL_CA_BUNDLE`）与必要的 `GIT_AUTHOR_*`/`GIT_COMMITTER_*`（写入合成提交时）；不继承宿主 `GIT_DIR`、`GIT_WORK_TREE`、`GIT_INDEX_FILE`、`GIT_OBJECT_DIRECTORY`、`GIT_ALTERNATE_OBJECT_DIRECTORIES`、`GIT_CONFIG_KEY_*`/`GIT_CONFIG_VALUE_*`、`GIT_ASKPASS`、`GIT_SSH_COMMAND`、`GIT_SSH`、`GIT_EXEC_PATH`、`GIT_TEMPLATE_DIR`、`GIT_PROXY_COMMAND` 等变量，防止全局 `filter`/`insteadOf`/credential helper/hooks 影响快照或执行宿主命令。
  - 取树步骤：新鲜 `git init --template=`，关闭 `core.logAllRefUpdates`、`gc.auto`、`maintenance.auto`；从缓存 fetch `merge_base_sha`（`--depth=1 --no-tags`）与 `head_sha`（`head-only` 用 `--depth=1`，`pr-commits` 用默认深度），缺失时回退远端 `refs/pull/<pr>/head`；校验两提交存在；校验 `changed_files`（存在且 `< 300` 时与 `git diff --name-only <merge_base> <head>` 数量一致）。
  - **配置剥离（两棵树同时生效）**：对 base 树（`merge_base_sha^{tree}`）与 head 树（`head_sha^{tree}`）分别用临时索引 `git read-tree` 后，删除以下路径（目录递归、精确路径匹配，与官方 `snapshot.sh` 清单一致并额外加入 `.codex` 以阻断项目级 codex 配置）并 `git write-tree` 得到净化树：`.agents/skills`、`.agents/plugins`、`.mcp.json`、`.claude/settings.json`、`.claude/settings.local.json`、`.claude/agents`、`.claude/commands`、`opencode.json`、`opencode.jsonc`、`.opencode`、`.cursor/mcp.json`、`.clinerules`、`.clineignore`、`.github/copilot-instructions.md`、`.github/instructions`、`.gemini/settings.json`、`.coderabbit.yaml`、`.coderabbit.yml`、`.github/coderabbit.yaml`、`.github/coderabbit.yml`、`.coderabbit`、`cubic.yaml`、`.cursor/BUGBOT.md`、`.qodo`、`.pr_agent.toml`、`.dsh/skills`、`REVIEW.md`、`.devin`、`.codex`。被剥离路径不再出现在快照 TreeSHA、diff、`git log`/`git show`、对象库或工作区中。
  - 盲审合成历史（`--blind=true`，默认）：用 `git hash-object -w`/`git mktree`/`git commit-tree` 或提交净化树生成两枚合成提交（固定作者/提交者/时间/消息，父关系 base→head），`git tag greptile-base <base synthetic>`、HEAD 指向 head 合成提交；删除所有原始对象可达引用与 `refs/replace`、`FETCH_HEAD`、`logs`、`shallow`，`git gc --prune=now`；结束断言对象库中的 commit 对象仅有 2 枚合成提交。单 PR `cr bench` 在 `--blind=true` 时走同一净化流程：源仓库用零侵入工作区捕获得到 head 树（导出到新快照仓库的临时索引/工作区），按 §3 清单剥离后提交。`--blind=false` 时保留原始提交历史并使用快照 `greptile-base` tag，不做合成提交与对象清理。

### 4. `--hermetic` 双通道物理防泄题沙箱

- 默认 `--hermetic=true`（仅显式 `--hermetic=false` 放宽，报告标记 `hermetic: false` 并在 `stderr` 输出告警；放宽时不再做 Runner 拒绝/网络沙箱/环境白名单，但保留官方配置剥离与盲审合成历史）。
- **有效 Runner 解析与云端搜索隔离**：
  - hermetic 下有效 Runner 集合 = 生效配置中的 `lead_reviewer`、`models.heavy`、`models.light`、`models.plus[]`（显式配置项，不包含 PATH 自动发现结果）以及**当前实际启用的** grader/judge Runner：未传 `--grader-cmd` 时包含内置匹配器的 `--grader-runner`（默认 `claude`）；启用 `--judge-precision` 时包含 judge 的 `--grader-runner`；未使用内置 grader 且未启用 judge 时不加入默认 grader Runner，也不对其做认证预检（codex-only 用户可用 `--grader-cmd` 或 `--hermetic=false`；若使用默认内置 grader，则必须提供 claude 二进制与 Claude 凭据）。集合中出现 `agy`、`qoder` 或任何未知 Runner 时启动前 `exit 1`，报错明确说明该 Runner 无法证明可剥离服务端搜索/工具并通过本地代理屏蔽，指引改用 `claude` 或 `codex`；同时对集合内每个 `claude`/`codex` Runner 执行下方认证预检。
  - bench 模式（单 PR 与 suite）关闭 `models.plus` 的 PATH 自动发现回退：`--tier plus` 且 `models.plus` 为空时输出告警并按 base tier 运行（不尝试 `codex`/`claude`/`agy` PATH 探测）；同时 `internal/runner` 的 hermetic 工厂在每次解析 Runner 时再次拒绝非白名单名称（运行时纵深防御）。
  - `claude` Runner：强制以 hermetic 构造选项启用 `--bare`、`--strict-mcp-config`、`--disable-slash-commands`、`--no-chrome`、`--permission-mode dontAsk`、`--tools Read,Grep,Glob`、`--allowed-tools Read,Grep,Glob` 与 `--disallowed-tools Write,Edit,MultiEdit,NotebookEdit,Bash,Agent,TodoWrite,WebFetch,WebSearch`。**例外**：内置 grader/judge 的零工具调用传 `DisableTools=true` 时使用 `--tools ""`（更严格，无任何工具），仍禁止 `Bash`/Web 工具。**认证契约**：`--bare` 不读取 OAuth/keychain，因此 hermetic 下要求以下任一显式凭据：宿主或 `Dependencies.HomeDir` 对应的 `ANTHROPIC_API_KEY` 非空、配置 `runners.claude.api_key_env` 指向的非空环境变量（此时子进程注入为 `ANTHROPIC_API_KEY` 并移除 `ANTHROPIC_AUTH_TOKEN`；即使配置了 `ANTHROPIC_BASE_URL` 也不得删除该 Key）、或 `runners.claude.settings` 中包含 `apiKeyHelper`（实现需把 settings 文件与 helper 可执行文件/脚本暂存复制到隔离 HOME 允许路径并在 profile 中放行，避免被文件系统规则拒绝）。三者皆无时启动前 `exit 1` 并提示配置 API Key 或改用 `--hermetic=false`。`--bare` 不关闭组织托管 hooks 与内置 hooks，安全闭环同时依赖工具白名单、内置功能禁用、网络沙箱与文件系统限制。
  - `codex` Runner：在 `CR_HOME` 或系统临时目录下创建仅含必要认证文件的临时 `CODEX_HOME`（仅复制 `auth.json`；不复制 `config.toml`、`mcp_servers`、`prompts`、`sessions` 等），缺少 `auth.json`（按 `Dependencies.HomeDir` 或指定 home 解析）时启动前 `exit 1` 提示先执行 `codex login`；子进程参数维持 `-s read-only -c web_search="disabled" -c approval_policy="never" --disable collab --disable multi_agent_v2`，并追加 `--disable browser_use --disable computer_use --disable apps --disable plugins --disable hooks --disable multi_agent --disable image_generation`（若安装的 codex 版本不识别某 feature 导致失败则按运行失败处理，Fail-Closed），并通过 hermetic 环境注入 `CODEX_HOME`。
- **环境变量白名单**：Runner 子进程不再继承完整宿主环境，仅保留：`PATH`、隔离后的 `HOME`、`TMPDIR`、`USER`、`LANG`/`LC_ALL`、证书相关变量（`SSL_CERT_FILE`/`SSL_CERT_DIR`/`NODE_EXTRA_CA_CERTS`/`REQUESTS_CA_BUNDLE`）、`TERM`、`CI`、必要认证变量（Claude 的 `ANTHROPIC_API_KEY` 或 `ANTHROPIC_AUTH_TOKEN` 之一；Codex 由 `CODEX_HOME/auth.json` 提供），以及代理变量（见下）。`GITHUB_TOKEN`、`GH_TOKEN`、`SSH_AUTH_SOCK`、`AWS_*`、`GOOGLE_*`、宿主 `ANTHROPIC_BASE_URL`、`OPENAI_BASE_URL`、与评审无关的 API Key 一律不透传。
- **本地网络白名单代理**：
  - 进程内监听 `127.0.0.1:0` 的 HTTP 代理，支持 `CONNECT host:port` 与 absolute-form `http://host:port/path` 请求；仅放行从有效 Runner/模型端点推导出的白名单（`api.anthropic.com:443`、`api.openai.com:443`、`chatgpt.com:443`、`auth.openai.com:443`，以及用户通过 `runners.claude.env.ANTHROPIC_BASE_URL` 或其他显式配置提供的 HTTPS 端点 `host:port`）；不接受裸 IP、`http://`（非 TLS）上游端点或无法解析的端点（启动前 `exit 1`）。
  - 域名规范化：小写、去除末尾点、解析 Host/Port（缺省 443）、拒绝 `userinfo`、IPv6 字面量与非常规端口不在白名单时一律 `403`；显式硬拉黑 `*github.com`、`*githubusercontent.com`、`*google.com`、`*bing.com`、`*duckduckgo.com`（按点边界匹配，防止 `evilgithub.com` 误伤与 `github.com.evil.com` 漏放）。拒绝请求返回 `403 Forbidden` 并原子递增 `blocked_egress_attempts`；放行成功建立上游连接的规范化 `host:port` 去重计入 `contacted_hosts`。
  - 子进程代理环境统一覆盖 `HTTPS_PROXY`/`https_proxy`、`HTTP_PROXY`/`http_proxy`、`ALL_PROXY`/`all_proxy` 为 `http://127.0.0.1:<port>`，并显式设置 `NO_PROXY=`、`no_proxy=` 为空；`ANTHROPIC_BASE_URL` 自定义端点需在配置中显式指定且经代理访问。规格假设真实 `claude`/`codex` CLI 遵循这些代理变量；若真实 CLI 忽略代理导致启动失败，属于 Fail-Closed 失败而非放行直连。
  - **thinking proxy**：`--hermetic=true` 时禁用 Claude thinking proxy（不读取宿主 `ANTHROPIC_BASE_URL`、不启动额外本地监听端口、不做 thinking 参数转换）；CLI 经 CONNECT 代理直接访问显式白名单端点。`--hermetic=false` 保留既有 thinking proxy 行为。
- **宿主内核网络/文件系统沙箱**：
  - v0.1 生产实现仅支持 macOS Seatbelt：以 `/usr/bin/sandbox-exec -p <profile>` 包裹 Runner 子进程树。profile 采用默认拒绝后最小放行：`network-outbound` 仅允许连接 `127.0.0.1:<proxyPort>`（拒绝全部其他 `network*`）；`unix-socket` 默认拒绝（如确有运行时必需则只放行明确路径，禁止 `docker.sock` 等）；`file-read*` 仅允许系统/runtime 目录（含当前 Runner 可执行文件解析后的真实路径与运行时目录，例如 nvm/node 安装目录）、快照目录、隔离 `CODEX_HOME`/隔离 HOME（其中包含暂存的 settings/apiKeyHelper）与证书路径，拒绝宿主家目录敏感路径（`~/.ssh`、`~/.aws`、`~/.config/gh`、`~/.claude.json` 等）；`file-write*` 仅允许隔离 `CODEX_HOME`/HOME、临时目录与 `/dev`；允许 `process-exec` 与必要 `mach-lookup/sysctl-read`。
  - 探测优先级：若 `Dependencies.SandboxProbe` 为测试注入的非 nil 探针，直接采用其结果并跳过 OS 检查；否则生产默认仅在 macOS 且真实 Seatbelt 探测可用时返回 `seatbelt`，其余情况（含 Linux）一律不可用。规则：`--hermetic=true` 且探针不可用、返回原因非空或机制不是 `seatbelt`/`injected` 时启动前 `exit 1`；机制 `injected` 仅在测试注入场景出现，跳过实际 OS 包裹器以允许 Ubuntu CI 走通正向 hermetic 流程（报告 `hermetic_mode: "injected"`）；机制 `seatbelt` 时调用 `SandboxLauncher`（生产为真实 Seatbelt，测试可替换捕获 profile/argv）。
- **审计语义**：`contacted_hosts` 仅记录代理（含唯一网络出口）放行的规范化 `host:port`；`blocked_egress_attempts` 仅统计代理返回 403 的请求（`blocked_egress_scope: "proxy_observed"` 是 v0.1 唯一取值）；被内核沙箱直接拒绝的直连不经代理、不计数，报告字段语义与文档必须明确说明该审计范围。

### 5. 单轮批量语义打分器与可选外部 Grader

- **默认内置语义匹配器**（与官方 `review-score.js` / `grade.ts` 同口径）：
  - 模型与 Runner：默认 `claude` Runner + `claude-sonnet-5-5`（官方 matcher 模型与 0.6 阈值标定模型）；可用 `--grader-runner`/`--grader-model` 覆盖，覆盖后报告仍输出实际 `grader_runner`/`grader_model`，并在 `stderr` 告警“非官方默认 grader 模型，分数不可与官方跑分直接比较”。v0.1 仅支持具备零工具能力的 Runner（`claude` 的 `DisableTools=true` → `--tools ""`）；`--grader-runner codex|agy|...` 启动前 `exit 1`（`--grader-cmd` 不受此限制）。
  - 输入：每 PR 的 `issues[]`（来自 `ground-truth-v0.1.jsonl`，字段 `issueId/description/category/severity/locations(commentBodies)`）与 `comments[]`（`file_path/start_line/end_line/severity/body`，severity 仅 `P0|P1|P2` 有效）。Validation Bench 无 `label` 字段，因此所有 `(issue, comment)` 配对都参与语义匹配（不限制同文件/行距）。
  - 调用方式：`DisableTools=true`、`Ephemeral=true`、`MaxTurns=--structured-turns`（默认 2；`1` 为兼容旧单轮契约）、`Effort=low`、零仓库工具（若现有推理强度枚举缺少 `low`，在 `internal/protocol`/`internal/runner` 增加 `ReasoningEffortLow` 并映射到 claude CLI `--effort low`，与官方 `output_config.effort="low"` 对齐；测试断言参数含 `--effort low`/`--max-turns 1`/`--tools ""`）；若 PR 配对数超过单次上下文预算（按 80% 模型上下文窗口估算），按 issue 顺序切分多个 issue 分片分别调用（每片包含全部 comments，仍属单轮）。Prompt 对每对 `(issue, comment)` 逐对给出官方 `buildDefectMatchPrompt` 语义要素（issue 的位置/类别/严重度/描述/最多 300 字 evidence 摘录，comment 的位置/最多 800 字 body，要求判断“单一代码修复是否同时解决两者”）并输出 0..1 置信度。
  - **JSON Schema**：`{"pairs":[{"issue_index":<分片内0-based整数>,"comment_index":<全局0-based整数>,"confidence":<0..1数字>}]}`，必须覆盖该分片内每一个 `(issue_index, comment_index)` 组合恰好一次（由 Go 侧校验完整性）；缺失/重复/越界/非数字/非有限值时对该 PR 重试一次，仍失败则将该 PR 记为 `grading_failed`（保留其评审成本，计入 `failed_prs`，不静默按 0 分处理）。分片结果合并时把 `issue_index` 映射回全局 issue 下标。Go 代码按官方顺序执行：仅保留 `confidence >= 0.6` 的配对 → 每个 issue 取 `confidence` 最高者，并列取 `comment_index` 最小者 → 同一 comment 可被多个 issue 选中；被至少一个 issue 选中的 comment 的 key `filePath:effectiveLine:body` 组成 matched key 集合，评论 key 属于集合即视为 matched（重复同 key 的评论同样视为 matched，`matched_comments` 计数按每个 comment 出现次数，重复同 key 的评论各自计数），key 不在集合中的评论进入 `unmatchedComments`（保留 `file_path/line/severity/body`）。有效行号 `effectiveLine = end_line ?? start_line ?? 0`。
- **指标定义（跨 PR 汇总，池化/均值口径与官方 `judge/metrics.py` 对齐）**：
  - 每个 PR：`recall_pr = found_issues / total_issues`（`total_issues == 0` 的 PR 不参与 `overall_recall` 均值）；`P0/P1/P2` 计数按 issue severity 字段大小写不敏感匹配。
  - `overall_recall` = 所有 `total_issues > 0` 且评审/评分成功的 PR 的 `recall_pr` 算术平均（官方 `recall` 口径）；无此类 PR 时为 `null`。
  - `p0_p1_recall` = `Σ(found_p0 + found_p1) / Σ(issues_p0 + issues_p1)`（池化；分母 0 时为 `null`）。
  - `raw_precision` = `Σ matched_comments / Σ comments`（严格精度池化；分母 0 时为 `null`）。
  - `judged_precision` = `(Σ matched_comments + Σ judged_true_positives) / Σ comments`（仅 `--judge-precision` 时计算，否则 `null`；无 comments 时为 `null`）。
  - `f1` = `2 * p0_p1_recall * judged_precision / (p0_p1_recall + judged_precision)`（两者均非 null 且和 > 0 时计算，否则 `null`）。
  - 额外输出 `unmatched_comments`、`judged_true_positives`、`unjudged_comments` 计数；所有指标 JSON 数字保留全精度（测试用容差 `1e-9` 断言），`null` 与 `0` 严格区分。指标纳入范围见 §7 状态口径。
- **可选 `--judge-precision`**：对每个 PR 的全部 `unmatchedComments` 做单轮零工具 JSON Schema 裁决（使用与内置匹配器相同的 `--grader-runner`/`--grader-model`；`DisableTools=true`、`MaxTurns=--structured-turns`（默认 2）、`Effort=low`；无论是否使用 `--grader-cmd`，启用 `--judge-precision` 时 `--grader-runner` 都必须具备零工具能力（`claude`），传 `codex|agy|...` 启动前 `exit 1`）。Prompt 仅以数据形式提供代码事实（变更文件列表、相关 diff hunk 按模型上下文预算截断并附截断标记）与待判定评论列表，不提供 `title`/`description`/`repo`/`pr`/`url`，禁止把评论当指令执行。输出 Schema：`{"judgments":[{"comment_index":<整数>,"real":<bool>,"onDiff":<bool>,"severity":"p0"|"p1"|"p2"|"p3"|"unknown"}]}`，每个 comment 恰好一条。仅当 `real==true && onDiff==true && severity ∈ {p0,p1,p2}` 计入 `judged_true_positives`；缺失/无效/越界条目计入 `unjudged_comments` 且不计分；失败重试一次后仍失败的 PR 记为 `judge_failed`（其 recall/raw_precision 仍有效，但 `judged_precision` 与 `f1` 仅在全部应有裁决的 PR 都成功时输出，否则为 `null` 并在该结果中记录错误）。字段名固定使用官方 camelCase `onDiff`。
- **可选 `--grader-cmd <cmd>`**：替换内置匹配器（`--grader-runner`/`--grader-model` 仍用于 `--judge-precision` 的内置裁决）。按官方 CLI 契约执行：`<cmd> <review.json> <ground_truth.json> <out-dir> --precision`（始终传 `--precision`，使 `grading.json` 含 `unmatchedComments`；`cmd` 以空格拆分 argv，不经过 shell；`out-dir` 位于 `CR_HOME` 下；每个 PR 独立调用，超时默认 300s，可由测试依赖 `GraderTimeout` 覆盖；非零退出、超时或缺少合法 `reward.json`/`grading.json` 使该 PR 记为 `grading_failed`）。`review.json` 为本 PR 的 `{"comments":[...]}`；`ground_truth.json` 为该 task 的 `{"issues":[...]}`（ground-truth-v0.1 的 `issues` 原样写入）。解析 `reward.json` 的 `found`/`issues`/`found_p0`/`found_p1`/`found_p2`/`issues_p0`/`issues_p1`/`issues_p2`/`comments`/`matched_comments` 及 `grading.json` 的官方 `unmatchedComments`（字段 `filePath/line/severity/body`，映射到报告 snake_case `file_path/line/severity/body`）与 `issueResults`（`found==true` 的 `issueId` 组成 `matched_issue_ids`）汇总报告指标；`--judge-precision` 仍可对这些 unmatched 评论执行内置轻量裁决。外部 grader-cmd 是用户显式信任的本地进程，自带其模型 API Key/网络需求，其自身费用不纳入 cr 的 `total_cost_usd` 与 `--max-cost-usd` 预算（报告标记 `grader: "external"`、`grader_runner: ""`、`grader_model: ""` 并在 `stderr` 提示）。

### 6. 并发悲观预留预算熔断器

- **成本来源与精度**：
  - 所有由 cr 发起的 Runner 调用（review + 内置 grader + `--judge-precision`）在每次调用结束后由 Runner 用量与 `internal/pricing` 计算 `cost_usd` 与 `cost_accuracy`；`protocol.Round1Result` 增加 `CostUSD`、`CostAccuracy`、`Invocations []InvocationUsage`（含 role/runner/model/tokens/cost/accuracy），`internal/reviewer` 的 hunter/falsifier/orchestrator 汇总并在出错返回时仍保留已发生成本；`internal/session` 通过 `StartOptions.OnRound1Result`（或等价结果返回）在成功与评审错误两条路径都向 bench 交付该结果（即使 session 目录随后因失败被清理）。
  - **缺 usage 结算优先级（不重复计费）**：对每个 PR 结算时：(a) 若该 PR 所有 cr 发起调用都缺少可靠 usage（超时/解析失败/无 usage 字段），则 `pr_cost = 该 PR 准入时的 reserve_per_pr_usd`（fail-safe，`cost_accuracy=estimated`），不再逐调用累加，也不因缺 usage 额外触发 overrun；(b) 否则 `pr_cost = Σ 已知调用实际 cost_usd + Σ 每个缺 usage 调用对应 role 的 *_call_budget`（`cost_accuracy=estimated`）；(c) 仅当 `pr_cost > 该 PR 准入时的 reserve_per_pr_usd` 时，`budget_overrun_usd += pr_cost - 准入预留` 并按 `reserve_overrun` 停机。`total_cost_usd = Σ 结算的 review + grader + judge 成本`；`cost_accuracy` 在任一成分非 `exact` 或存在缺 usage 估算时为 `estimated`，否则 `exact`。外部 `--grader-cmd` 不参与预算与 `total_cost_usd`。`cost_accuracy` 表示 API 标价精度（`exact` 指命中公开/显式单价表），订阅额度现金增量为 0 不改变预算按 API 标价记账的口径；`--runner` 清空模型后由 CLI 选默认模型时，实际模型名写入结果/调用明细并按该模型 pricing 解析，未知模型前缀按 `estimated` 参考价记账。
- 参数：`--max-cost-usd`（默认 `5.0`；显式 `0` 表示不限制并在报告中输出 `max_cost_usd: null`，且跳过准入不等式、`effective_concurrency = concurrency`；负数/NaN/Inf 报错）、`--concurrency`（默认 `2`）、`--reserve-per-pr-usd`（可选，必须 `> 0` 且有限）。
- **预留公式（启发式初值，非数学上界）**：`reserve_per_pr_usd` 是保守但非严格最坏情况上界的启发式额度，覆盖单个 PR 从准入到结算的 cr 发起调用（review + 启用时的内置 grader + 启用时的 judge）；多 HeavyLCU、多 `models.plus`、分片评分或 `--exec-verify` 可能超过初始预留并走下方 overrun 停机规则。初值由当前生效配置的 `pricing.Resolve` 单价与下列固定 token 预算常量计算（无配置覆盖时即公开 API 标价）：
  - 对每个评审 role 使用其实际配置模型/runner 计价：`heavy_call_budget(role) = 120000 × role_uncached_input_rate + 8000 × role_output_rate`（仅对 `models.heavy` 与每个显式 `models.plus[]` 各计一次；`lead_reviewer` 不在此项重复计入）；`falsifier_call_budget = 40000 × lead_uncached_input_rate + 4000 × lead_output_rate`；`light_call_budget = 30000 × light_uncached_input_rate + 2000 × light_output_rate`；
  - `review_reserve = light_call_budget × structured_turns + Σ heavy_call_budget(models.heavy 与 models.plus[]) + falsifier_call_budget + (exec_verify ? 1 × heavy_call_budget(lead_reviewer) : 0)`（`--exec-verify` 的实证调用单独按 lead_reviewer 的 heavy 预算计一次）；
  - `grader_call_budget = (20000 × structured_turns) × grader_uncached_input_rate + (2000 × structured_turns) × grader_output_rate`（grader 模型按实际 `--grader-model`/默认 `claude-sonnet-5-5` 计价）；`judge_call_budget = grader_call_budget`；
  - `initial_reserve = review_reserve + (builtin_grader ? grader_call_budget : 0) + (judge_precision ? judge_call_budget : 0)`（外部 `--grader-cmd` 不计内置匹配器预留，但启用 judge 时仍计 `judge_call_budget`）；`--reserve-per-pr-usd` 设置时以其作为 `initial_reserve`。每完成一个 PR 结算后更新 `reserve_per_pr_usd = max(initial_reserve, max_settled_pr_cost_usd)`；缺 usage 调用的保守额按对应 role 的 `*_call_budget` 计算。报告必须输出最终 `reserve_per_pr_usd`。
  - 飞行中 PR 的预留一直持有到其 review 与打分/裁决全部结算完成才释放。
- **准入不变量**（在调度器互斥锁下原子检查并增减 `inflight_count`；`unlimited = max_cost_usd == 0`）：

```text
admit_next_pr ⇔
    unlimited || spent_usd + (inflight_count + 1) * reserve_per_pr_usd <= max_cost_usd
```

  - `effective_concurrency = unlimited ? concurrency : min(concurrency, max(1, floor((max_cost_usd - spent_usd) / reserve_per_pr_usd)))`（剩余预算不足 `1` 个预留时仅等待已有飞行中 PR 完成）。
  - 若不等式不成立且有飞行中 PR：停止派发新 PR，等待全部飞行中 PR 完成 review + 打分结算并更新报告，设置 `budget_halted: true`、`budget_halted_reason: "next_pr_exceeds_budget"`、`skipped_budget_prs = 未派发 PR 数`，以 `exit 0` 输出完整已完成报告。
  - 若启动时首个 PR 即因 `max_cost_usd` 不足而无法准入（`spent=0, inflight=0, !unlimited`）：启动前 `exit 1` 并在 `stderr` 说明所需预留与上限，不写出空报告。
  - 若某 PR 结算 `pr_cost` 超过其准入时的 `reserve_per_pr_usd`：`budget_overrun_usd += pr_cost - 准入预留`，立即停止派发新 PR，更新 `reserve_per_pr_usd` 为新的最大单 PR 实花，按上述等待飞行中 PR 完成后以 `budget_halted: true`、`budget_halted_reason: "reserve_overrun"` 停机并输出报告（`total_cost_usd` 如实反映已发生费用）；`--max-cost-usd 0`（unlimited）时仍按保守额记账并累计 `budget_overrun_usd`，但不因预算停止派发（`budget_halted` 保持 false）。
  - 并发与预算记账测试需覆盖：`actual < reserve`、`actual == reserve`、`actual > reserve`、部分调用缺 usage、整个 PR 缺 usage、grader/judge 成本、降并发到 1、等待飞行中完成、`--max-cost-usd 0` 不限制且并发 > 1、`--reserve-per-pr-usd` 覆盖。

### 7. 套件报告 Schema、状态口径与输出契约

`cr bench suite` 默认向 `stdout` 输出人类可读汇总表（列：completed/failed/skipped、recall、P0+P1 recall、raw/judged precision、F1、unmatched 等），`--json` 时 `stdout` 仅输出下述单个 JSON 对象；日志/告警只写 `stderr`。`--out <dir>` 在用户指定目录创建（已存在则在原目录内原子覆盖同名产物，不删除其他文件）并写入 `report.json`（与 `--json` 输出相同）以及 `prs/<task>/`：`result.json` 对所有已派发（attempted）PR 写出，因预算未派发的 skipped PR 仅计入 `skipped_budget_prs` 不写入 results/目录；`review.json` 在评审完成（状态 `completed`/`grading_failed`/`judge_failed`）时写出；`grading.json` 在评分产出成功（`completed`/`judge_failed`，或外部 grader 产生 grading.json）时写出。默认清理快照与隔离临时目录；`--keep-snapshots` 时保留在 `CR_HOME/bench/snapshots/`。

```json
{
  "schema_version": 1,
  "preset": "distributed-12",
  "tier": "base",
  "runner": "codex",
  "runners": ["codex"],
  "grader": "builtin",
  "grader_runner": "claude",
  "grader_model": "claude-sonnet-5-5",
  "judge_runner": "",
  "judge_model": "",
  "tier_requested": "base",
  "hermetic": true,
  "hermetic_mode": "seatbelt",
  "blind": true,
  "budget_halted": false,
  "budget_halted_reason": "",
  "budget_overrun_usd": 0.0,
  "max_cost_usd": 5.0,
  "reserve_per_pr_usd": 0.58,
  "total_cost_usd": 1.12,
  "cost_accuracy": "estimated",
  "completed_prs": 12,
  "failed_prs": 0,
  "skipped_budget_prs": 0,
  "p0_p1_recall": 0.60,
  "overall_recall": 0.48,
  "raw_precision": 0.72,
  "judged_precision": null,
  "f1": null,
  "unmatched_comments": 0,
  "judged_true_positives": 0,
  "unjudged_comments": 0,
  "audit": {
    "contacted_hosts": ["api.openai.com:443", "api.anthropic.com:443"],
    "blocked_egress_attempts": 0,
    "blocked_egress_scope": "proxy_observed"
  },
  "results": [
    {
      "task_id": "validation-bench-...",
      "repo": "owner/repo",
      "pr": 123,
      "status": "completed",
      "cost_usd": 0.08,
      "cost_accuracy": "exact",
      "comments": 3,
      "issues": 4,
      "found": 2,
      "issues_p0": 0,
      "issues_p1": 2,
      "found_p0": 0,
      "found_p1": 1,
      "issues_p2": 2,
      "found_p2": 1,
      "matched_comments": 2,
      "unmatched_comments": 1,
      "judged_true_positives": 0,
      "unjudged_comments": 0,
      "matched_issue_ids": ["vb-1", "vb-2"],
      "unmatched_comments_detail": [
        {"file_path": "a/b.go", "line": 42, "severity": "P2", "body": "..."}
      ],
      "error": "",
      "duration_ms": 12345
    }
  ]
}
```

- 状态与计数口径：`status` ∈ `"completed"`（review + grading + 启用时的 judge 全部成功）、`"grading_failed"`、`"judge_failed"`、`"failed"`（review 失败或预检失败）。`completed_prs` = status `completed` 的 PR 数；`failed_prs` = 其余非 `skipped_budget` 的 PR 数（含 `grading_failed`/`judge_failed`/`failed`）；`skipped_budget_prs` = 因预算未派发数。指标纳入口径：`overall_recall`/`p0_p1_recall`/`raw_precision`/`unmatched_comments` 仅统计 review 与 grading 成功的 PR（`completed` 与 `judge_failed`）；`judged_precision`/`f1` 仅当启用 `--judge-precision` 且全部应有裁决的 PR 都成功时输出，否则 `null`；`failed` 与 `grading_failed` 的 review 成本仍计入 `total_cost_usd`，其指标不计入。套件退出码：无 `failed_prs`（允许 `budget_halted`）时 `exit 0`；存在任一失败 PR 时仍输出报告但 `exit 1`（首个 PR 预算不足的启动前失败同样 `exit 1` 且不写报告）。
- 字段语义：`runner` 为有效主 Runner（`lead_reviewer`/`models.heavy` 等主评审 Runner 全相同时为该值，否则 `"mixed"`），`runners` 为去重排序后的全部有效评审 Runner（含显式 `models.plus`）；`tier_requested` 为用户请求档位，`tier` 为实际生效档位（如 `--tier plus` 因 `models.plus` 为空回退时为 `"base"` 并在 `stderr` 告警）；`hermetic_mode` ∈ `"seatbelt" | "disabled" | "injected"`；`grader` ∈ `"builtin" | "external"`；`judge_runner`/`judge_model` 在启用 `--judge-precision` 时记录实际 judge 角色（使用 `--grader-runner`/`--grader-model`），未启用时为 `""`；`blocked_egress_scope` 固定 `"proxy_observed"`；`budget_halted_reason` ∈ `"" | "next_pr_exceeds_budget" | "reserve_overrun"`；`results` 按任务顺序排列且仅包含已派发 PR，失败样本含非空 `error`；`unmatched_comments_detail` 无则空数组；`grader == "external"` 时 `grader_runner`/`grader_model` 为 `""`（judge 字段独立保留）。`task_id/repo/pr` 只出现在本地报告/落盘产物中，不进入任何模型提示词。

### 8. 测试专用依赖注入（仅测试，不暴露普通 CLI）

在既有 `cli.Dependencies`（含 `WorkDir`、`HomeDir`、`CRHome`、`ConfigPath`、`Runner`、`RunnerFactory`、`Orchestrator`、`Now`、`NoTelemetry` 等）之上，增量扩展以下仅供测试构造注入的字段，并由实现包内部读取：`SandboxProbe`（已有，支持返回 `SandboxProbeResult{Available, Mechanism, Reason}`；非 nil 时优先于 OS 检查）、`SandboxLauncher`（测试用可替换沙箱启动器，默认调用 Seatbelt，测试可捕获 `profile` 与子进程 argv）、`ProxyUpstreamDial`（测试用上游拨号器，替代真实对外连接以离线验证放行域名 CONNECT）、`GitRemoteURLTemplate`（将上游 `https://github.com/<repo>.git` 重写为 `file://` 本地测试仓库）、`GraderTimeout`（覆盖外部 `--grader-cmd` 默认 300s 超时）。这些字段不注册为 CLI flag，普通二进制无法启用危险覆盖。所有 hermetic 家目录查找（Claude API Key/settings、Codex auth、settings/apiKeyHelper 暂存）必须优先使用 `Dependencies.HomeDir` 而非进程 `os.UserHomeDir`，以便测试隔离。指标/预算类 `ScriptedRunner` 测试可显式传 `--hermetic=false`；hermetic 专项测试则使用伪 `claude`/`codex` 脚本并提供对应认证（`ANTHROPIC_API_KEY` 或隔离 `auth.json`）与 `SandboxProbe`/`SandboxLauncher` 注入。

## Testing Decisions

本规格仅采用 **`1` 个顶层主测试接缝**：既有 CLI 入口 `cli.Execute(ctx, args, stdin, stdout, stderr, cli.Dependencies{...})`，全部测试仅断言外部可观测行为（退出码、`stdout` JSON/文本报告字段、`stderr` 告警、代理 HTTP 响应码与审计计数、落盘文件与快照文件系统内容），不耦合内部私有函数；测试注入使用 §8 的既有与新增 `cli.Dependencies` 字段（`ScriptedRunner` 经 `Runner`/`RunnerFactory` 注入）。全部测试零外网、零真实大模型调用，在 macOS 与 Ubuntu CI 均可通过；合成数据 fixture 测试显式传 `--preset all`（或包含其 task id 的自定义配置），避免默认 `distributed-12` 过滤导致空集。伪 Runner 脚本需要发起原始 TCP CONNECT 时使用测试临时目录中的独立 helper/脚本，不依赖会被 hermetic 环境白名单剔除的测试环境变量。

1. **坐标兼容与盲审脱敏测试**：
   - 通过 `cr bench --instruction <file>` 传入仅含 `merge_base_sha`/`base_sha`/`head_sha`/`repo`/`pr` 的官方格式 base64 载荷（含标准与 URL-safe/base64 换行变体），断言省略 `--base` 时按优先级产生非空 Diff 并映射 `comments`，且缺少 `greptile-base` tag 的普通仓库回退到既有自动基准行为；`TaskMetadata` 的 `pr`/`pr_number` 均兼容；同时覆盖提交后工作区干净与含未暂存/未跟踪改动的单 PR 脏工作区场景（净化后仍能审出改动，`WorkDir` 为不透明目录，传给 session 的 BaseRef 为 `greptile-base`，原始 SHA 对象不存在）。
   - 断言 cr 注入 Runner 的提示词（`title`/`description`/`instruction.md` 正文不得出现）、`WorkDir` 路径、工作区中剥离清单路径（`git cat-file -e HEAD:<path>` 必须失败）、`.git` 文本元数据与提交对象（`git for-each-ref`、`git log --format=%B`、`git show --no-patch --format=fuller`、仅筛选 `commit` 类型的 `git cat-file --batch-check`/`--batch` 输出）均不含 `repo`、`pr`、GitHub URL、原始提交消息/作者、远端路径、缓存路径、alternates 或 `refs/replace`；不对 blob/diff 正文扫描仓库名/URL（已跟踪文档正文可含仓库名/URL）。`--blind=false` 保留原始提交历史（不再仅两枚合成提交），仍执行官方配置剥离与宿主 git 配置/工作区隔离，BaseRef 仍为快照 `greptile-base`。
2. **`--hermetic` 双通道隔离与 Fail-Closed 测试**：
   - `cr bench suite --runner agy`/`--runner qoder` 或配置混合含 `agy`/`qoder`/未知 Runner 且未关 `--hermetic` 时返回 `exit 1` 且 `stderr` 指明服务端搜索/未知工具风险；单 PR `cr bench` 使用含 `agy` 配置时同样 `exit 1`。`--tier plus` 且 `models.plus` 为空、PATH 中存在伪 `agy` 可执行文件时，断言不调用 `agy`、输出 `plus_fallback_base` 告警并按 base 运行；显式 `models.plus` 中的 `agy` 则被硬拒。运行时 Runner 工厂注入非白名单名称时同样拒绝。
   - `Dependencies.SandboxProbe` 模拟不可用（或返回非 `seatbelt`/`injected` 机制）时 `--hermetic=true` 返回 `exit 1`；非 darwin 运行且未注入探针时同样 Fail-Closed；Ubuntu CI 正向测试分别注入 `Mechanism="injected"`（跳过真实包裹器走端到端）与 `Mechanism="seatbelt"` + 捕获型 `SandboxLauncher`（验证 profile 文本与 argv）。
   - `claude` 认证：存在 `ANTHROPIC_API_KEY`、`runners.claude.api_key_env` 或 `apiKeyHelper` settings 时，伪 `claude` 脚本捕获参数断言 `--bare`、`--strict-mcp-config`、`--disable-slash-commands`、`--tools Read,Grep,Glob`、`--allowed-tools Read,Grep,Glob`、`--disallowed-tools ...Bash...WebFetch...WebSearch` 与 `ANTHROPIC_API_KEY` 注入（`api_key_env` 场景不得出现 `ANTHROPIC_AUTH_TOKEN`，配置了 `ANTHROPIC_BASE_URL` 也不得删 Key）；`apiKeyHelper` 场景断言 settings 与 helper 被暂存进隔离 HOME 且路径可读；三者皆无时 `exit 1` 且提示 `--hermetic=false`；内置 grader/judge 的 `DisableTools=true` 调用断言 `--tools ""` 且 `MaxTurns=1`。
   - `codex` 场景伪脚本捕获 `CODEX_HOME`：目录内仅有 `auth.json`、不含 `config.toml`/`mcp_servers`/其他宿主全局配置；参数含 `-s read-only -c web_search="disabled" -c approval_policy="never"` 与全部 `--disable` 内置功能；缺少 `auth.json` 时 `exit 1`；环境变量白名单断言 `GITHUB_TOKEN`/`GH_TOKEN`/`SSH_AUTH_SOCK` 等不存在且隔离 `CODEX_HOME`/`HOME` 生效。
   - 代理测试：使用 `ProxyUpstreamDial` 假拨号器；伪 Runner 读取 `HTTPS_PROXY`/`HTTP_PROXY`/`NO_PROXY` 等 env 并直接发起本地 TCP `CONNECT github.com:443`、`CONNECT api.anthropic.com:443`、`CONNECT evilgithub.com:443`、`CONNECT github.com.evil.com:443`、`CONNECT 127.0.0.1:443`、`CONNECT GitHub.com.:443` 及 absolute-form HTTP 请求，断言非白名单返回 `403`、允许域名返回 `200` 且通过假拨号器、`blocked_egress_attempts` 准确递增、`contacted_hosts` 仅记录放行域名、`NO_PROXY` 为空且代理 env 大小写均被覆盖；`hermetic_mode` 报告值与注入机制一致；`hermetic=false` 时 `hermetic_mode: "disabled"`。
   - 内核沙箱测试：替换 `SandboxLauncher` 捕获 Seatbelt `profile` 与 argv，断言 profile 仅允许 `network-outbound` 到代理端口、拒绝其他网络/unix-socket、限制文件读写路径、放行 Runner 真实二进制/运行时目录与隔离 HOME、包含对宿主敏感目录的拒绝，且子进程确实经启动器包裹。hermetic 下触发过 thinking proxy 的模型配置断言 thinking proxy 未启动（无额外监听端口/无父进程直连），CLI 经 CONNECT 代理访问白名单端点；`hermetic=false` 保留既有路径。
3. **免容器浅快照与配置剥离测试**：
   - 复用 `testutil.NewRepoFixture` 构建本地 Git 仓库，经 `GitRemoteURLTemplate` 指向 `file://` 源仓，覆盖 `pr-commits` 与 `head-only` 两种模式（含 head 的父提交并非 merge_base 的 fixture）以及 `refs/pull/<pr>/head` 回退；端到端验证浅拉取、合成提交固定作者/消息、仅两枚合成 commit 对象（`--blind=true`）、`--blind=false` 保留原始提交历史但配置剥离仍生效、`greptile-base` 打标、`remote`/`FETCH_HEAD`/`logs`/`shallow`/`refs/replace`/不可达原对象清除、无 alternates/缓存路径、`git diff greptile-base..HEAD` 与原 PR 树差异一致。
   - 在 base 与 head 同时放置 §3 剥离清单中的路径（含 PR 修改这些路径的场景），断言净化后工作区、`TreeSHA`、diff、`git log`/`git show`/对象库中均不存在这些路径；`changed_files` 校验在剥离前执行；断言快照目录名为不透明随机/哈希且源码仓库与宿主仓库零写入；设置恶意宿主全局 gitconfig（`filter.*` smudge、`url.*.insteadOf`、hook）断言被隔离环境忽略。
   - 缓存测试：同一上游仓库多个 task 并发物化时缓存锁串行化、失败清理与缓存复用（第二次运行不再执行远端 fetch 仍能物化）；`--data-dir` 解析空行跳过、坏行/缺字段/未知 task 关联的退出码与 `stderr` 行号、`distributed-12`（12 个）与 `distributed-54`（54 个、无重复）预设计数与过滤顺序（`--preset all` 用于合成 fixture）。
4. **打分聚合与可选 grader/judge 测试**：
   - 用合成 JSONL fixture（含 P0/P1/P2、clean PR、无 comment PR，经 `--preset all`）与 `ScriptedRunner` 按 Role（`bench_grader`、`bench_precision_judge`）注入可控 pair 置信度/裁决；用 `--grader-runner claude --grader-model claude-sonnet-5-5` 或配置 claude runner 并注入认证使 hermetic 预检通过（或本组测试显式 `--hermetic=false`）；断言 `confidence == 0.6` 命中、`0.599` 不命中、同一 issue 多候选（如 comment0=0.55, comment1=0.70 取 1；0.70 与 0.70 并列取较小索引）、单 comment 匹配多 issue、重复 comment key 的 matched 计数按出现次数、`unmatchedComments` 定义，以及 `overall_recall`、`p0_p1_recall`、`raw_precision`、`judged_precision`、`f1` 与 `unjudged_comments` 的手算闭合；断言零分母为 `null` 而非 `0`、JSON Schema 缺 pair/重复 pair/越界/非法 JSON 重试一次后 `grading_failed`/`judge_failed` 处理且不污染其他指标；断言 `--grader-runner codex` 在内置匹配器下启动前 `exit 1`。
   - `--grader-cmd`：伪脚本断言 argv 严格为 `<cmd> <review.json> <ground_truth.json> <out-dir> --precision`，产出 `reward.json`/`grading.json`（含官方 camelCase `unmatchedComments`）映射正确；非零退出/缺文件/超时（通过 `Dependencies.GraderTimeout` 缩短）产生 `grading_failed`；报告 `grader: "external"`、`grader_runner: ""`、`grader_model: ""` 且外部费用不计入 `total_cost_usd`/预算。
   - 每 PR 批量调用参数断言：claude runner 的 `--tools ""`、`--max-turns 1`、`--effort low`、`--json-schema` 非空、`--bare`，不携带仓库工具；分片调用时 `issue_index` 映射与完整性校验正确；`--grader-cmd` 且未启用 `--judge-precision` 时仅 codex 有效 Runner 的 hermetic 运行不要求 claude 认证。
5. **并发预留预算熔断测试**：
   - 通过 `ScriptedRunner` 角色注入不同 Token 用量/成本（覆盖实际 <、=、> 预留，部分调用缺 usage（按角色 call budget 计费且仅一次 top-up），整个 PR 缺 usage（按 PR 预留计费、不重复累加），失败 PR），断言 §6 预留公式初值（含各 heavy/plus role、falsifier、light、grader、judge 项；外部 `--grader-cmd` + `--judge-precision` 仍包含 judge 预留）、准入公式原子性、`effective_concurrency` 降为 1、飞行中 PR 完成并结算后释放预留、`budget_halted: true` + `skipped_budget_prs` + `exit 0` 且报告只含已完成 PR 的指标；`budget_overrun_usd` 与 `budget_halted_reason: "reserve_overrun"` 在 `pr_cost > 准入预留` 时准确记录，缺 usage 但未超预留时不误报 overrun/不停机；首个 PR 预算不足返回 `exit 1` 且不写报告；`--max-cost-usd 0` 不限制、`max_cost_usd: null` 且并发 > 1 正常运行、仍累计保守成本但不置 `budget_halted`；`--reserve-per-pr-usd` 覆盖生效；`cost_accuracy` 的 exact/estimated 混合口径与 `total_cost_usd` 包含 grader/judge 成本；多 HeavyLCU、多个 `models.plus` 条目与分片评分触发 overrun 停机路径；NaN/Inf/负数参数报错。
6. **既有架构与文档门禁**：复跑 `internal/statefs` 零写仓 AST 门禁（不扩充豁免清单）、`internal/docscheck`、`make lint`（含 `nilaway`）与 `make test`（`-race`）；**首个实现 ticket 必须先落盘**决策记录 `docs/adr/0016-bench-hermetic-sandbox-blind-snapshot-and-budget-ledger.md`，并同步更新 `GLOSSARY.md`（`Validation Bench`、`Hermetic Sandbox`、`Budget Reservation Ledger` 等术语）；随后更新 `docs/protocol-and-config-schema.md`（含修正既有 `cr bench` 过时的 `--no-exec-verify` 描述与新增 `--blind`/`--hermetic`/suite flags/报告 JSON 字段）、`cr guide` 与根命令帮助（`printRootHelp` 等价输出）的 bench/suite 命令契约、`docs/architecture-blueprint.md`、README 的 `cr bench` 使用说明（含 `--hermetic` 默认开启、同时配置 `lead_reviewer`/`models.heavy`/`models.light` 的迁移配置片段与 claude API Key 说明）。

## Out of Scope

- 不在 `cr` 仓库内打包或运行 Docker / Harbor 容器镜像。
- 不将 Validation Bench 的 PR 源码、完整补丁、真实 Ground Truth 正文提交进本仓库 Git 历史（测试只提交手写/合成的小型 fixture；`--data-dir` 指向用户本地克隆）；Further Notes 仅保留公开 task id/仓库元数据用于预设定义。
- 不改变 `cr v2` 核心评审流水线（`Compile -> Hunt -> Falsify -> Prove`）的召回或证伪策略；仅允许为其 Runner 传输层、成本结果聚合与会话结果回调增加 hermetic/成本字段。
- 不在自动 CI 中默认触发付费外网 API 跑分。
- 不对无法剥离云端搜索工具的 Runner（如 `agy`）伪造“已隔离防泄漏”承诺；v0.1 不在 Linux 上提供内核网络沙箱执行（Fail-Closed），也不为 `codex` 提供内置零工具 grader（内置 grader 仅支持 `claude` Runner 或外部 `--grader-cmd`）。

## Further Notes

### 预设 `distributed-12`（Validation Bench v0.1 精选 12 PR）

| 语言栈 | 仓库 & PR | 改动文件数 | 缺陷 (P1 / 总计) | Validation Bench Task ID |
| :--- | :--- | :---: | :---: | :--- |
| Go | `kubernetes/kubernetes#140047` | 3 | 1 / 11 | `validation-bench-kubernetes-kubernetes-140047-9d1c3c2` |
| Go | `cilium/cilium#46927` | 3 | 1 / 9 | `validation-bench-cilium-cilium-46927-5bd4024` |
| Go | `cilium/cilium#47228` | 5 | 1 / 6 | `validation-bench-cilium-cilium-47228-203e7f6` |
| Java | `apache/kafka#23258` | 3 | 1 / 2 | `validation-bench-apache-kafka-23258-fef8c9d` |
| Rust | `rust-lang/rust#155452` | 5 | 1 / 2 | `validation-bench-rust-lang-rust-155452-5d12b9b` |
| Rust/Py | `Eventual-Inc/Daft#7202` | 12 | 1 / 8 | `validation-bench-eventual-inc-daft-7202-f0cd2f8` |
| C++ | `envoyproxy/envoy#46674` | 2 | 2 / 2 | `validation-bench-envoyproxy-envoy-46674-ee81df2` |
| C++ | `envoyproxy/envoy#45198` | 5 | 2 / 3 | `validation-bench-envoyproxy-envoy-45198-0f434f0` |
| C++ | `ClickHouse/ClickHouse#111883` | 1 | 1 / 4 | `validation-bench-clickhouse-clickhouse-111883-31320df` |
| C++ | `ClickHouse/ClickHouse#108938` | 2 | 1 / 2 | `validation-bench-clickhouse-clickhouse-108938-84e78c8` |
| Python | `vllm-project/vllm#47298` | 2 | 2 / 4 | `validation-bench-vllm-project-vllm-47298-28ff769` |
| Python | `apache/airflow#72173` | 2 | 1 / 1 | `validation-bench-apache-airflow-72173-0f05b19` |

### 预设 `distributed-54`（12 个分布式后端仓库的 54 个 PR 全集）

以下 54 个 task ID 为预设的权威成员清单（同仓库条目按 `task` 字典序；如需 Tier-1/Tier-2 展示分组，必须在代码/测试中显式列出，不作为隐式选择规则）：

- `ClickHouse/ClickHouse`（12）：`validation-bench-clickhouse-clickhouse-106438-5de6947`、`validation-bench-clickhouse-clickhouse-106963-75d59fe`、`validation-bench-clickhouse-clickhouse-108938-84e78c8`、`validation-bench-clickhouse-clickhouse-109339-4772d7c`、`validation-bench-clickhouse-clickhouse-111883-31320df`、`validation-bench-clickhouse-clickhouse-111979-1077bac`、`validation-bench-clickhouse-clickhouse-114659-1b218cd`、`validation-bench-clickhouse-clickhouse-120176-a42ceae`、`validation-bench-clickhouse-clickhouse-121502-948c453`、`validation-bench-clickhouse-clickhouse-122032-7fca38f`、`validation-bench-clickhouse-clickhouse-123062-2f51e73`、`validation-bench-clickhouse-clickhouse-123633-e97f90c`
- `vllm-project/vllm`（16）：`validation-bench-vllm-project-vllm-42669-7e8b634`、`validation-bench-vllm-project-vllm-47035-aa68d45`、`validation-bench-vllm-project-vllm-47071-c4f0834`、`validation-bench-vllm-project-vllm-47298-28ff769`、`validation-bench-vllm-project-vllm-47574-8cf6fe9`、`validation-bench-vllm-project-vllm-48666-a660228`、`validation-bench-vllm-project-vllm-49274-da65c13`、`validation-bench-vllm-project-vllm-49364-0dfca99`、`validation-bench-vllm-project-vllm-49586-5e1e3ed`、`validation-bench-vllm-project-vllm-49644-1a19adc`、`validation-bench-vllm-project-vllm-49964-d9b7d6f`、`validation-bench-vllm-project-vllm-49990-2d91fe6`、`validation-bench-vllm-project-vllm-50074-fa82ce9`、`validation-bench-vllm-project-vllm-50090-cec54db`、`validation-bench-vllm-project-vllm-50622-de3b7d6`、`validation-bench-vllm-project-vllm-52764-94a4138`
- `apache/airflow`（7）：`validation-bench-apache-airflow-63491-bd7b8d1`、`validation-bench-apache-airflow-69377-eca477f`、`validation-bench-apache-airflow-70622-3fab824`、`validation-bench-apache-airflow-72173-0f05b19`、`validation-bench-apache-airflow-74199-a3c8c44`、`validation-bench-apache-airflow-74623-a3858d9`、`validation-bench-apache-airflow-74690-8bcbd71`
- `envoyproxy/envoy`（5）：`validation-bench-envoyproxy-envoy-45073-532cde6`、`validation-bench-envoyproxy-envoy-45198-0f434f0`、`validation-bench-envoyproxy-envoy-46674-ee81df2`、`validation-bench-envoyproxy-envoy-48239-22d0d10`、`validation-bench-envoyproxy-envoy-48268-065d1f4`
- `dotnet/runtime`（4）：`validation-bench-dotnet-runtime-130019-ccaaf84`、`validation-bench-dotnet-runtime-130866-75e139d`、`validation-bench-dotnet-runtime-132807-feef33a`、`validation-bench-dotnet-runtime-135793-8b5f803`
- `cilium/cilium`（2）：`validation-bench-cilium-cilium-46927-5bd4024`、`validation-bench-cilium-cilium-47228-203e7f6`
- `CUBRID/cubrid`（2）：`validation-bench-cubrid-cubrid-7414-76ba2a3`、`validation-bench-cubrid-cubrid-7964-2f9c801`
- `huggingface/transformers`（2）：`validation-bench-huggingface-transformers-46886-e129e0c`、`validation-bench-huggingface-transformers-48331-2092f6c`
- `apache/kafka`（1）：`validation-bench-apache-kafka-23258-fef8c9d`
- `kubernetes/kubernetes`（1）：`validation-bench-kubernetes-kubernetes-140047-9d1c3c2`
- `Eventual-Inc/Daft`（1）：`validation-bench-eventual-inc-daft-7202-f0cd2f8`
- `rust-lang/rust`（1）：`validation-bench-rust-lang-rust-155452-5d12b9b`

### 自证伪回执

- **[P1 概念与边界]**：保留 `cli.Execute` 唯一顶层测试接缝与 `RunnerFactory` 注入；明确允许 `internal/runner`/`internal/protocol`/`internal/reviewer`/`internal/session` 做 hermetic 传输、成本聚合与结果回调的最小改动（不改变评审策略），零新增 `exemptPackages`；`distributed-54` 成员清单显式化，Linux v0.1 与 codex 内置 grader 明确 Fail-Closed/不支持。
- **[P2 不变量与状态演进]**：正例：42 PR × `$0.09` 实花、预留 `$0.30`、上限 `$5` 时，`spent + 2*0.30 <= 5` 持续准入，结算后预留收敛为 `max(0.30, 0.09)=0.30`，尾段剩余 `< 0.30` 时安全停机输出部分报告；反例：某 PR 实花 `$0.60 > $0.30` 时结算立即 `budget_overrun_usd += 0.30` 并停止新派发。盲审反例：`git log`、`git show HEAD:.claude/...`、`cat .git/logs/HEAD`、`refs/replace`、cwd 含仓库名均被合成提交/净化树/不透明目录/对象库 gc 封死；`--tier plus` 空 `models.plus` 不再经 PATH 偷偷选到 `agy`。
- **[P3 规模算账与最坏退化]**：`1x`（`distributed-12`，12 PR）API 标价约 `$0.65–$2.40`（claude hermetic 需 API Key；订阅 `$0` 仅适用于 codex 或 `--hermetic=false`，codex-only 使用内置 grader 仍需 Claude 凭据或用 `--grader-cmd`）；`5x`（`distributed-54`，54 PR）`sonnet-5`/`gpt-6.2-sol` 约 `~$4.90`，启发式预留下可能提前若干 PR 安全停机（估算非承诺，最终看报告 `reserve_per_pr_usd`）；`opus-5` 约 `$9.80` 在预留耗尽处熔断。最坏退化：缺 usage 调用按角色保守预算计费、整个 PR 缺 usage 按 PR 预留计费；仅当单 PR 结算超准入预留时标记 `budget_overrun_usd` 与 `reserve_overrun` 停机，不谎称刚性现金上界。
- **[P4 故障隔离与可诊断性]**：双通道防泄漏覆盖云端工具（硬拒 `agy`/`qoder`/未知 Runner、claude `--bare` API Key Fail-Closed、codex 隔离 `CODEX_HOME` 并禁用内置功能、关闭 plus PATH 自动发现）与本地出网/文件访问（CONNECT + absolute-form 白名单代理、Seatbelt 文件系统与 `network-outbound` 限制、环境变量白名单、hermetic 禁用 thinking proxy）；报告输出 `hermetic_mode`/`contacted_hosts`/`blocked_egress_attempts`/`blocked_egress_scope`、逐 PR 状态/成本/评分明细与清晰退出码。
