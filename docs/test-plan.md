# `cr` 系统测试计划与共享测试基座设计

本文档是与 [architecture-blueprint.md](./architecture-blueprint.md) 平级的全局测试设计蓝图，统合 [CODING_STANDARDS.md](../CODING_STANDARDS.md) 第 4 节的工程红线与 [Spec 01](./specs/01-review-session-and-cli/spec.md) ～ [Spec 26](./specs/26-state-lifecycle-contract-tracing-and-three-state-falsification/spec.md) 各自的 `Testing Decisions`，定义**四层测试金字塔、跨规格共享测试基座、全链路 E2E 与混沌故障注入矩阵以及研发发版准出门禁**。

---

## 一、核心测试原则与三大安全不变量

1. **最高层外部行为接缝优先（Behavior over Implementation）**：
   - **主测试接缝（Primary Seam）**：在独立临时 Git 仓库与隔离临时 `HOME` / `CR_HOME` 上直接驱动 `cr` 顶层 CLI 命令入口，仅在最外层外部智能体子进程边界替换 `Runner` 接口；断言范围严格限定于可观测外部契约（stdout JSON/文本、stderr 诊断告警、语义退出码 `0 / 10 / 20 / 1`、`<CR_HOME>/repos/<key>/` 持久化终态及被审仓库物理零写入）。
   - **子进程适配接缝（Adapter Seam）**：针对外部 CLI 驱动层（`agy`、`codex`），使用轻量伪可执行脚本离线验证管道、参数、沙箱隔离与进程组清理，禁止对内部辅助函数编写脆弱 Mock。
2. **默认测试离线确定性秒级全绿**：
   - 默认命令 `CGO_ENABLED=0 go test -race ./...` 必须在**零外网、零真实大模型调用、零污染宿主 `$HOME` 与全局 Git 配置**的前提下稳定快速通过。
3. **每次主接缝用例强制校验的三大安全不变量**：
   - **不变量 A（被审仓库物理零写入 & Git 零侵入）**：被审仓库全目录树（含 `.git/index` 原始字节 SHA-256、`HEAD` 提交哈希与所有业务源码文件）在多轮 `cr` 操作前后分毫不差，且绝无 `.review/` 目录产生；L1 `internal/arch_test.go` 通过 `go/ast` 门禁禁止业务包直接调用裸 `os` 写删 API。
   - **不变量 B（零临时残留）**：每轮结束或异常退出后，位于 `<CR_HOME>` 的私有临时索引（`tmp.index`）、排他锁文件与 `verification` **Review Lens** 的 `/tmp/cr-verify-*` 隔离副本 100% 回收清理。
   - **不变量 C（Git 洁净与隐私隔离）**：`git status --porcelain` 前后零变化；`<CR_HOME>/repos/<key>/stats/*.jsonl` 绝不包含业务源码、Diff 正文或提示词明文。

---

## 二、四层测试金字塔、构建标签与执行矩阵

| 层级 | 范围与目标 | 构建标签 / 触发命令 | 预算与网络 | 触发时机 |
| :--- | :--- | :--- | :--- | :--- |
| **L0 静态分析与格式门禁** | `golangci-lint` v2（`default: all` 80 项活跃分析器，含 `exhaustive` / `tagliatelle` `snake_case` / `gosec` / `iface` / `tparallel`）+ `gofumpt`/`gci` 格式零差异 + Uber `nilaway` 跨函数空指针静态证明 | 无标签（默认）<br>`make lint` | `< 10s`，离线 | **每次编码完成后第 1 步必跑**（先于测试） |
| **L1 纯逻辑契约测** | 跨层 `**` Glob 匹配、Frontmatter 解析、行区间重叠判定（Delta Scope Lock）、`Precedent` 孤儿前缀探测、分位数与 `Precision @ Blocking` 数学计算 | 无标签（默认）<br>`CGO_ENABLED=0 go test -race ./...` | `< 2s`，离线 | Lint 通过后必跑 |
| **L2 顶层 CLI 主接缝 + 伪 CLI 适配测** | 覆盖 **Spec 01 ～ Spec 06** 全部外部行为契约、`512 KB` `stdin`、`--add-dir` 参数翻译、`-pgid` 孙进程级联回收、Schema 一次重试与故障注入 | 无标签（默认）<br>`CGO_ENABLED=0 go test -race ./...` | `< 15s`，离线 | 每次 PR / 工单合并必跑 |
| **L3 真机异构 `Runner` 冒烟测** | 使用本机真实 `agy` 与 `codex` 对微型仓库挂载真实 `SKILL.md` 执行初审、次轮复核与 `/tmp` 隔离实证，验证零挂起、零改写与 JSON Schema 合规 | `live_runner`<br>`CGO_ENABLED=0 go test -v -tags=live_runner ./...` | `<= 120s`，需本机已登录 CLI | 修改 `Runner` / 沙箱驱动或发版前按需运行 |
| **L4 黄金样本与多轮对抗评测门禁** | 基于 `testdata/eval/` 至少 15 个基准样本（正样本、干净负样本、3 组对抗剧本、判例消融对）与外部原版工具同题对标跑分 | `eval_suite`<br>`CGO_ENABLED=0 go test -v -tags=eval_suite ./...` | 按样本集计，需真实 `Runner` | 更新内置 SOTA 透镜快照、**Lead Reviewer** 提示词或阶段发版前必跑 |

### L4 黄金评测硬性准出指标（与 [Spec 04](./specs/04-skill-stub-and-offline-eval-suite/spec.md)、[Spec 08](./specs/08-learn-and-precedent-lifecycle/spec.md) 对齐）

- **缺陷与动态实证正样本**（`>= 6` 个，含 `>= 2` 个需 `/tmp` 沙箱探针证实的运行时缺陷）：`Recall @ Blocking >= 85%`，且不低于同模型外部单轮基线；
- **干净代码负样本**（`>= 3` 个）：`Clean-Diff Zero-Blocking Rate == 100%`；
- **多轮对抗仿真剧本**（3 组）：空头 **Rebuttal** 驳回率 `100%`、未动旧代码增量锁零越界率 `100%`、有据 `ADR` 抗辩收敛率 `100%`；
- **`Precedent` 消融对比**（`>= 3` 对 / 6 次运行）：加载判例后目标豁免误报消除率 `100%`；
- **`learn` 黄金 PR 语料子集**（`>= 2` 组混合多 PR 语料，含跨 PR 隐性/架构/API 规则、有争议结论的特例豁免、一次性单行 Bug、已被 `CODING_STANDARDS.md`/`.golangci.yml` 覆盖的历史规则及机器人/LGTM 噪音）：
  - `learn_noise_rejection == 100%`（噪音与已覆盖规则零泄漏）；
  - `learn_consensus_recall >= 85%` 且辩论结论极性翻转率 `== 0%`；
  - `learn_scope_tightness == 100%`（模块级规则严禁偷懒放大为 `**`）；
  - `learn_closed_loop_lift == 100%`（现场 `Learn -> Accept -> Start` 闭环验证：新增捕获目标局部违规且消除目标特例误报；无 learn 基线已命中的 `closed_loop_must_catch` 锚点记为 `closed_loop_already_caught`，不计入 lift 分母也不判失败）；
  - **发版前真仓留出回测（Holdout Backtest）**：按时间 80%（学习输入）/ 20%（盲测验证）切分真实仓库已合并 PR，人工有效采纳率目标 `>= 70%`；运行期由 `cr stats` 持续追踪 `pr-learn:*` 的真实命中与推翻率。

---

## 三、跨规格共享测试基座（Shared Test Harness）

为防止后续按工单拆分实现时各自重复造测试辅助代码，统一沉淀以下四组共享夹具（置于测试支撑包中供全部 **Spec 01 ～ Spec 06** 用例复用）：

1. **`RepoFixture`（多态真实临时 Git 仓库 + 隔离 `HOME`）**
   - 一键构造混合工作区态：已提交分支分叉、已暂存改动、未暂存改动、未 `git rm` 的直接删除、重命名、`.gitignore` 忽略项、超过 `1 MiB` 未追踪大文件、含 `\x00` 的未追踪二进制文件；
   - 提供隔离临时 `HOME` 目录模拟 `~/.agents/skills/`、`.gemini/config/` 与 `.claude/`（精确控制哪些宿主目录存在）；
   - 内建 `SnapshotRealGitState()` 与 `AssertWorkspaceUntouched()` 自动断言真实 `.git/index` 字节 SHA-256、`HEAD` 与工作区内容零变动。
2. **`ScriptedRunner`（主接缝确定性录放替身）**
   - 按 `(round, role)` 返回预设原生 Markdown（模拟 **Review Lens**）或结构化 JSON（模拟 **Lead Reviewer**），支持注入延迟超时、`env_unavailable`、首次损坏 JSON + 次次合规 JSON（测重试）、Token 用量字段以及错误退出；
   - 全量记录收到的 `RunRequest`（`WorkDir`、`SandboxMode`、`ReadOnlyDirs`、`Prompt`、`JSONSchema`、`ResumeToken`、`Model`），供测试用例精确断言 `<cr_context>`、`<cr_test_topology>`、`axis_focus` 与 `--add-dir` 挂载树。
3. **`FakeAgentCLI`（适配接缝跨进程伪可执行脚本/小程序）**
   - 离线模拟 `agy` 与 `codex` CLI 契约：校验 `argv` 中不含大体积 Diff/Prompt、无损接收并回显 `> 512 KB` `stdin` 载荷、验证 `--add-dir` 目录可读、派生后台睡眠孙进程以验证超时/中断时按 `-pgid` 整树级联清理无残留、并验证 `JSONSchema` 模式与原生 Markdown 模式切换。
4. **`SandboxProbe`（隔离沙箱逃逸与回收断言器）**
   - 验证 `ephemeral-worktree-exec` 模式下工作目录位于 `/tmp/cr-verify-*` 且允许编译运行测试与临时探针，同时校验真实业务仓库目录未被写入任何探针文件，并在 `cr start` 返回后断言临时副本目录已被彻底销毁。

---

## 四、分规格（Spec 01 ～ Spec 09）核心验收矩阵

| 规格 | 必测外部行为用例组 | 关键断言 |
| :--- | :--- | :--- |
| **[Spec 01](./specs/01-review-session-and-cli/spec.md)** | 零侵入快照与双粒度 Diff、基准解析（`--base` / `merge-base` / `HEAD`）、空 Diff 短路、大/二进制跳过、6 轮分批修复收敛、行为修复验证门禁、空头 **Rebuttal** 拦截、Delta Scope Lock、`>40%` 重度改写终审补验、单点停滞（2 次抗辩驳回 / 3 次停滞 / 12 轮）与 `cr status` / `cr guide` | `0 / 10 / 20 / 1` 语义退出码准确；被审仓库与 `.git/index` / `HEAD` 100% 物理零写入；未触碰旧代码零新阻塞；`advisory` 永不阻塞 |
| **[Spec 02](./specs/02-multi-lens-arbitration-and-runners/spec.md)** | 默认内置 `vendored` 零误撞隔离、`<CR_HOME>/lenses/<id>.md` 覆盖、正交 `skill` / `command` 四象限挂载（显式 `skill` 缺失报错、自定义 `command` + `skill` 组合注入 `skill_dir`、原生命令 `codex review` 挂载）、**Lead Reviewer** 本仓优先压制与去重、证据 `evidence` 强约束、单透镜超时降级 vs 全败 `exit 1`、伪 CLI `512 KB` `stdin` 与 `-pgid` 清理 | 透镜不加 JSON Schema；主审 Schema 损坏最多重试 1 次；异构 `runner`/`model` 路由生效；孙进程零孤儿残留 |
| **[Spec 03](./specs/03-escalation-precedents-and-attribution/spec.md)** | `~/.cr/repos/<key>/` 状态隔离与仓库零写入、`scope` 跨层 `**` 匹配、未 `accept` 候选草稿隔离、孤儿 `scope` 与 `unpromoted_precedents` 告警、`cr resolve` 三分支（`uphold` / `overrule` / `exempt`）、高价值 **Rebuttal** 提名草稿、`cr learn list/accept/reject/rm` | 被审仓库 `git status --porcelain` 100% 零变更；`exempt` 转正后新会话即刻压制同类误报并提示固化后 `rm` |
| **[Spec 04](./specs/04-skill-stub-and-offline-eval-suite/spec.md)** | `cr skill setup/remove` 临时 `HOME` 软链创建与宿主机目录克制、默认 `/cr` 与 `/code-review` 安全并存、非 `cr` 同名技能防误删保护、评测跑分器在预设替身下的满分/漏报/误报/顺从/越界计分准确性 | 不创建本机未装宿主的父配置目录；`remove` 仅删 `cr` 托管项；计分引擎数学误差为 `0` |
| **[Spec 05](./specs/05-builtin-sota-lens-contracts/spec.md)** | 四级全仓广谱规格嗅探（非标路径 `rfcs/` 命中与回显 `resolved_spec_path`）、无规格跳过并输出 `spec_source_not_found` 与 `/to-spec` 引导、静态四镜专属 `<cr_context>` 与 `--add-dir`（`checklist.md`、`references/**`、`ponytail` 原则、信任边界、`focus_ranges`、依赖变更高亮）、`verification` `<cr_test_topology>` 窄目标映射与三步证伪、`env_unavailable` 降级、`cr lens list` 外部兼容性体检 | 绝不看代码逆向编造假规格；`standards` 纯 Fowler 异味仅 `advisory`；`simplification` 锁定 `full` 档位不挑战 `Spec`；`verification` 原仓零探针残留 |
| **[Spec 06](./specs/06-local-telemetry-and-stats/spec.md)** | `events.jsonl` 与 `outcomes.jsonl` 字段完整性、零源码/Diff/提示词明文泄漏扫描、故障会话 `session_aborted` 留存、`<CR_HOME>/repos/<key>/stats/` 只读降级、`telemetry.enabled: false` 与 `--no-telemetry` 关闭、单文件体积轮转 `.1` 跨文件聚合、`cr stats`（`--since` / `--lens` / `--last` / `--json`）及空仓库 `exit 0` | 遥测失败绝不改变主流程退出码；`session_id` 去重无重记；损坏尾行容错跳过；僵尸零命中判例准确标出 |
| **[Spec 07](./specs/07-doctor-eval-and-runner-diagnostics/spec.md)** | 纯只读 `cr doctor`（6 类检查、回显 `cr_home`/`repo_state_dir`、缺失 `lead_reviewer` `exit 1`、部分透镜缺失 `warn`+`exit 0`、孤儿/未转正 **Precedent** 告警且零删文件、`--probe-runners` 模拟鉴权失败）、纯 `stdout` `cr eval`（默认目录探测、`--subset` 含 `learn`/`--case`/`--baseline`、达标 `exit 0` vs 红线失败 `exit 10`）、`CodexRunner`/`AgyRunner` 空 `stderr` JSONL 错误摘要提取与 `<cr_execution_override>` 封底约束 | 全离线秒级通过；`doctor` 与 `eval` 绝不写仓库或删文件；`stdout` 错误摘要单行截断 `<= 512B`；封底禁令位于 `</cr_lens_instructions>` 之后 |
| **[Spec 08](./specs/08-learn-and-precedent-lifecycle/spec.md)** | `~/.cr/` 迁移与 `CR_HOME` 隔离、`--config <path>` / `CR_CONFIG` 优先级、多 `git worktree` 共享 `precedents/`/`stats/` 且隔离 `sessions/`、`internal/statefs` `*os.Root` 逃逸拦截、`internal/arch_test.go` `go/ast` 禁写扫描、`unpromoted_precedents` 告警、`cr learn`（顶层 `reviews`/`comments`/`body`/`changed_files` + 行内线程、`[bot]`/短评/40 行裁剪、零线程短路、`LinterConfigs` 注入、三段式正文、`enforcement_hint` 三分类含 `adr_decision`、`--dry-run`、伪 `gh`、`list`/`accept`/`reject`/`rm`）与 `cr eval --subset learn` 四项量化门禁 | 全周期被审仓库字节快照 100% 零变动；`*os.Root` 与 AST 测试拦截任何越界写盘；新提炼草稿严禁写入 `precedents/`；`learn` 噪音零泄漏与闭环增益达标 |
| **[Spec 09](./specs/09-release-distribution-and-upgrade/spec.md)** | `cr version --json` 构建元数据、离线 `httptest.NewServer` 驱动 `cr upgrade`（`--check`、成功解包原子替换、`0o755` 权限保留、SHA-256 篡改/缺失拦截、`--force`/`--version`）、`scripts/install.sh` 离线语法与校验和验证、`.goreleaser.yaml` / CI 工作流 / npm 壳包配置解析 | SHA-256 失配返回 `exit 1` 且原可执行文件字节零变化；零新增 CGO 或第三方 Go 依赖 |

---

## 五、跨规格全链路 E2E 剧本与故障注入清单

### 1. 主干全链路 E2E 剧本（端到端单测覆盖，离线 `ScriptedRunner` 驱动）

1. 在干净临时 `HOME` 执行 `cr skill setup` → 验证 `/cr` Stub 就位且与模拟既有 `/code-review` 并存；
2. 执行 `cr guide` → 验证协议指令包含最新退出码与 JSON 格式；
3. 在含混合未提交改动与 `src/hot-path/` 敏感文件的真实临时 Git 仓库运行 `cr lens list --json` → 验证 6 路透镜来源解析正确；
4. 运行 `cr start --json`（退出码 `10`）→ 验证 `spec`/`standards`/`correctness`/`simplification`/`verification`/`security` 并发接收各自专属上下文包与 `--add-dir`；
5. 连续运行 6 轮 `cr reply --json`：中间依次覆盖“无验证证据被拦截”“空依据 **Rebuttal** 被驳回”“增量锁定拦截未动旧代码新挑刺”“有据 **Rebuttal** 采纳”“累计改写 `> 40%` 触发终审补验”“同一 **Finding** 连续 2 次抗辩被拒触发 `ESCALATED`（退出码 `20`）”；
6. 人类运行 `cr resolve <session-id> --action exempt` → 会话直达 `APPROVED`（退出码 `0`）并在候选目录自动生成 `exemption` 草稿；
7. 运行 `cr learn accept <id>` → 草稿原子移入 `<CR_HOME>/repos/<key>/precedents/`；
8. 发起第二场 `cr start --json` → 验证新 **Precedent** 即刻命中并压制同类原始发现，同时 `warnings` 输出 `unpromoted_precedents` 提醒转正后 `cr learn rm <id>`；
9. 运行 `cr stats --json` → 验证会话数、平均收敛轮数、P50/P95 耗时、护栏拦截计数、`Precision @ Blocking` 与新判例压制命中数全部精确闭合，且被审仓库全目录树（含 `.git/index` 与 `HEAD`）字节 SHA-256 自始至终零变动、无 `.review/` 目录。

### 2. 八类故障与混沌注入用例表

| # | 故障/极端场景 | 期望系统可观测行为 |
| :--- | :--- | :--- |
| 1 | 同一仓库并发启动两个 `cr reply` | 后入进程被排他文件锁安全拦截，返回退出码 `1`，先入进程状态零损坏 |
| 2 | 状态落盘途中模拟中断/重启 | `session.json` 保持前一轮原子完整快照，重跑 `cr reply` 可无缝衔接 |
| 3 | `Runner` 运行期收到 `SIGINT` / `SIGTERM` 或超时 | 整棵子进程树（含派生孙进程）按 `-pgid` 回收，`tmp.index` 与 `/tmp/cr-verify-*` 销毁，`events.jsonl` 记录 `session_aborted` / `timeout` |
| 4 | 并发 5 路透镜中 1 路超时/崩溃，4 路成功 | 记入 `warnings` 与 `events.jsonl`，用其余 4 路结果继续由 **Lead Reviewer** 仲裁完成；仅全败时返回退出码 `1` |
| 5 | **Lead Reviewer** 首次返回非法 JSON | 自动附带校验错误信息发起 1 次修正重试：成功记 `schema_retry_ok` 继续，二次失败记 `schema_retry_failed` 并返回退出码 `1` |
| 6 | `<CR_HOME>/repos/<key>/stats/` 被设为只读无写权限 | 主命令 `stderr` 打印单行告警，评审结果与退出码 `0 / 10 / 20` 不受任何影响 |
| 7 | 工作区存在 `> 1 MiB` 或含 `\x00` 的未追踪新文件 | 快照跳过写入 Git 对象库并记录跳过清单，不撑爆 `.git/objects` |
| 8 | 工作区相对基准为空 Diff | `cr start` 短路退出，零外部 `Runner` 子进程被拉起 |

---

## 六、研发与发版准出门禁清单

- **每次编码完成与常规工单合入（PR / Ticket Done）**：**1. 先执行 `make lint`（L0 零告警、格式零差异）** → **2. 再执行 `make test`（`CGO_ENABLED=0 go test -race ./...`，L1 + L2 全绿）**（或一键运行 `make check`）+ `git status` 检查无临时测试产物残留。
- **涉及 `Runner` 驱动或沙箱变更**：在 L1 + L2 全绿基础上，额外执行 `CGO_ENABLED=0 go test -v -tags=live_runner ./...`（L3）验证真实 `agy` 与 `codex`。
- **涉及内置 SOTA 透镜快照同步、去壳规则或 **Lead Reviewer** 仲裁提示词变更**：必须通过 `CGO_ENABLED=0 go test -v -tags=eval_suite ./...`（L4）全部红线指标并附前后对比报告。

## 七、Spec 23 回归测试矩阵（组 A ～ 组 E）

- **组 A（维度归因与 Round 2 透传）**：合并主审以规范 `Role: "correctness"`、`LensTier: "heavy"`、非空 `AbsorbedLenses` 运行；`[dimension]` 标签与缺省 `rep.LensID` 归因；`ProductionHeavyHost` `Finding.LensTier == "heavy"` 在 Round 2 恒路由 `models.heavy`（`heavy_source_finding`），分支 2 `light` 与旧版空值仍走 `models.light`；多条 `[{light},{heavy}]` 不早退；回放快照兼容单透镜报告与新标签格式。
- **组 B（Lead Reviewer 零候选短路与条件工具）**：零候选且报告均为 `"No issues found"`/空/内置 vendored 解析 0 候选时 `0` 次 Lead 调用直接 `APPROVED`；外部 `ADR-0007` 自由格式散文不短路；可执行候选（`models.light`、零工具 `models.heavy`、`citation_unverified`、极性冲突、权威/豁免争议）触发 `DisableTools=false`/`MaxTurns=6`/`SandboxRepoReadOnly` 并断言 `verify_tool_triggered`；`ErrMaxTurns`/`ErrTimeout` 触发单次零工具 `--json-schema` 收尾并记录 `zero_tool_retry_ok`。
- **组 C（默认降噪与信号精度）**：默认 `simplification` `0` 调用，`cr start --style` 仅会话内启用；无显式标准仓库跳过 `standards`（`no_documented_standards`），`README.md` 不作为回退；`AnalyzeSecuritySignals` 封闭 6 域正负样本（含删除守卫、`go.mod`/CI `pull_request_target`/安装钩子与 `.md`/注释/Lockfile 纯哈希负样本）。
- **组 D（五分支路由、双池与断路器）**：`HeavyPackingProfile`/`LightPackingProfile`/`LensPackingProfile`、`singleSessionFileCap` `15/8/5` 下钳、`IsContractPath`/`ClassifyPath` 契约与夹具隔离、`PlanWaveShards` 双池与 `PureTestOrFixture` 隔离、`sortShardUnits` 同包交错文件不打碎生产片、三类宿主模式与五分支状态矩阵、分支 4/5 `spec` 与 `architecture` 吸收边界、动态安全清单与合并知识包字段并集/上限、`taskFingerprint` 哈希新字段、双模式 `checkArchShardCapBreaker` 与 routine model breaker 豁免。
- **组 E（两段式验证、防假绿与静态诊断）**：`qodercli` 保持 `Read,Grep,Glob` 且阶段 1 Go 基线 + 阶段 2 `SandboxRepoReadOnly` 返回 `VerificationMode=static_readonly_fallback`、`EnvUnavailable=false`、遥测 `sandbox_mode=repo-read-only` 并清理临时副本；Round 1 静态回退报告强制非实证前缀并剥离 `VERIFICATION_STATUS: pass`；Round 2 宿主沙箱不可用时 `ReplyVerifyEnvUnavailable` 且 `PassedScopes == nil`，未实证项保持 fail-closed `partial`（`ACTIVE`/`exit 10`）；`<cr_static_diagnostics>` 经 mock `go` 校验仅保留改动文件告警（`<= 4 KiB eff`）、`>15 s` 超时静默降级、零写仓与检查点摘要变更失效。全部组 A–E 在离线 `make test`（`-race`、`ScriptedRunner`）下 `$0.00` 执行。

## 八、`cr v2`（Spec 24–26）回归测试与 24 例可追溯漏检同构探针矩阵

### 1. Spec 24（`cr v2`）与 Spec 25（`cr bench suite`）离线 `-race` 基线验收

- **四阶段强类型流水线（Spec 24）**：确定性验证 `Compile -> Hunt -> Falsify -> Prove` 单向 DAG、`0` 候选 `0` Token 短路 `APPROVED`、多语言 `ctxpack` `R0/R1` 作用域提取与 `[DIFF HUNK]`/`[UNTOUCHED CONTEXT]` 边界、`--tier plus` 副猎手降级、`ErrMaxTurns`/`ErrTimeout` 零工具 JSON 收尾兜底，以及 `CodexRunner` 移除可写 `--add-dir` 与 `cached_input_tokens` 累加。
- **防泄漏盲审与预算熔断（Spec 25）**：验证双合成提交盲审快照（零真实提交/reflog/远端/replace refs/alternates 与官方第三方配置 + `.codex` 剥离）、hermetic 模式硬拒 `agy`/`qoder`/未知 Runner、进程内白名单代理与 macOS Seatbelt 约束（Linux v0.1 fail-closed），以及预算预留账本在缺 usage 保守计费与超预留 `budget_overrun_usd` 场景下安全停机。

### 2. Spec 26 洁净室「诱饵 + 目标」双锚点同构探针矩阵（[Spec 26](./specs/26-state-lifecycle-contract-tracing-and-three-state-falsification/spec.md) / [ADR-0017](./adr/0017-in-context-lifecycle-angles-and-three-state-refutation.md)）

严禁拷贝 Validation Bench 真实 PR 源码、ground-truth 原文或 canary 字符串；针对已登记的 `24` 例可追溯漏检（`6` P1 + `18` P2；原始复盘 `26` 例中另 `2` 个 P2 因无 issue ID 明确跳过，覆盖口径统一按 24/24）在同一函数或紧耦合模块内同时植入表层 `Decoy #1` 与深层状态/契约 `Target #2`，`must_catch` 要求全部锚点同时命中并通过 `required_keywords`（同 Finding AND）校验根因/上游 `Fix:` 闭环与 `failure_scenario` 检索面（以下 6 项探针路径均已落地并通过离线 33 条套件，均 `requires_exec_probe: false` 且无 `adversarial_rounds`）：

- `testdata/eval/pos-08-durability-early-return-and-exception-close.yaml`（Go：WAL 异常跳过清理 `Decoy` + 滚段后长度相等 early-return 漏 fsync 与缓存/API 回收缺失 `Target`）
- `testdata/eval/pos-09-upstream-stale-aggregation-and-fix-closure.yaml`（Go：下游覆盖错 key `Decoy` + 上游聚合旧内存值闭环、`overhead` 重复计入、不可行 resize 丢默认值与部分 status 丢失 `Target`）
- `testdata/eval/pos-10-connection-half-close-lifecycle-matrix.yaml`（C++：full close 丢失缓冲误记 reset `Decoy` + 8–18 行本端 half-close EOF Target A、同簇 `<=6` 行不同机制双 Finding 用例、另一关闭路径绕过异步 filter 与对账旧 allow 留存 `Target`）
- `testdata/eval/pos-11-compile-phase-macro-discriminant-assumption.yaml`（Rust：平台表索引上界 `Decoy` + proc-macro 宏展开前 discriminant 假设、引用计数热路径深拷贝与空 authority 校验缺失 `Target`）
- `testdata/eval/pos-12-silent-unknown-fallback-and-id-contract.yaml`（Python：旧副本时序 `Decoy` + 查找失败静默回退 `unknown` ID、ID 与硬编码契约失配与只读 `@property` 副作用 `Target`）
- `testdata/eval/sec-02-multi-file-uri-credential-leak-and-port-path.yaml`（Go 10 文件靠后字典序命名：listing 编码 `Decoy` + 带端口 URI 拼路径、返回路径未脱敏凭据 `security` 与导出字段删除破坏调用方 `Target`）

### 3. 七项确定性白盒 / CLI 离线回归测（`$0.00`，`-race`）

1. 同函数 `8–18` 行独立缺陷不合并，同簇 `<=6` 行不同机制拆成两条 Finding，仅 `(机制, 触发, 修复)` 三要素全真且 `merges[]` 覆盖闭合时去重；
2. 三态证伪器保留带真实无守卫代码机制的 `PLAUSIBLE` 候选、经 `refutations[].guard_ref` 可验证守卫判 `REFUTED`、`guard_ref` 缺失/无效触发重试，且 Clean PR `0` 候选维持 `0` 次 `lead_reviewer` 短路；
3. `750B` 摘要窗口保留 `Fix:` 尾部，`cr bench` 评论体前 800 字符完整包含 `failure_scenario` 与 `Fix:`，`--case a,b,c` 逗号多选与 `required_keywords` 合取匹配生效；
4. 超过 `15` 条 Advisory 时，字母序靠后的 `security`/`correctness` 高优先级缺陷优先于靠前低优先级建议保留；
5. 经 `cli.Execute` 运行 `cr bench suite --out`，断言 `stage_diagnostics.json` 四阶段计数闭合（含同簇拆分单次计数）且 `<=16 KiB` 截断口径生效，`grading.json` 含 `pair_scores_source`（`builtin|external_best_only|external_unavailable`）、`pair_scores` 与 `issue_best_matches`（可清晰区分 `0.50–0.59` 擦边样本；外部 grader 完整字段与缺失字段两种退化口径正确）。
6. 全量 ScriptedRunner fixture（Hunter/Lead 输出）迁移补齐新必填字段并保持覆盖闭合合法，既有 27 条黄金用例行为 100% 不变。
7. 文档同步验收：`docs/protocol-and-config-schema.md`、`architecture-blueprint.md`、`test-plan.md`、ADR-0017 与 Spec 26 字段/计数一致且 `docscheck` 通过。

### 4. 三层渐进验证工作流

- **Layer 1（每次提交必跑，`$0.00`）**：`make lint`（含 `nilaway`）+ `make test`（`-race`，含上述 7 项单测、既有 27 条黄金用例、`statefs` 零写仓 AST 门禁与 `docscheck`）；
- **Layer 2（合成探针活跑，估算 `~$0.35–0.45`）**：在与基线相同的 `--runner`/配置下运行 `cr eval --runner <same> --case <逗号分隔探针ID,...> --json`（`--case` 逗号多选由 Ticket 01 落地），基线预期 Red 非零/退出 `10`，转绿后退出 `0` 且至少 `5/6` 探针双锚点全中；
- **Layer 3（定向 Validation Bench A/B 复测，估算 `~$0.60`、封顶 `--max-cost-usd 1.50`）**：通过 `cr bench suite --out --hermetic` 用 `--tasks` 精确复测 6 个 P1 任务（Kafka/Kubernetes/Envoy/Daft/Rust/vLLM 对应 task ID 见 Spec 26），结合 `stage_diagnostics.json` 与 `pair_scores`/`issue_best_matches` 核验召回与擦边分数变化。
