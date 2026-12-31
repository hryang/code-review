# Coding & Engineering Standards

本文件定义 `cr` 仓库的硬性研发治理、编码与测试规范。任何人工评审、`/code-review` 或 `cr` 自身的 `standards` / `spec` **Review Lens** 均以本文件为硬约束依据。

---

## 1. 设计先行门禁（Doc-First Change Governance）

任何功能新增、外部行为契约调整或架构变化，**在编写业务代码前必须先落盘对应的设计文档**：

1. **领域概念变更**：引入新领域概念或调整既有概念边界前，必须先更新 [GLOSSARY.md](./GLOSSARY.md)（保持纯领域定义，严禁混入实现细节）。
2. **架构取舍变更**：满足“难以逆转、无上下文会困惑、真实权衡”的架构变化，必须先新增或替换 [docs/adr/](./docs/adr/) 中的 ADR，并同步更新 [docs/architecture-blueprint.md](./docs/architecture-blueprint.md)。
3. **功能与行为契约变更**：任何新功能或对外协议（CLI 子命令、标志位、退出码、JSON Schema、`~/.cr/` 文件格式与 `config.yaml` 键树）变更前，必须先在 `docs/specs/<feature-slug>/spec.md` 完成或更新正式规格说明书（可通过 `/to-spec` 生成，再经 `/to-tickets` 在 `.scratch/<feature-slug>/issues/` 拆解垂直切片执行），跨模块共享的 JSON 字段、状态枚举与 `config.yaml` 键树以 [docs/protocol-and-config-schema.md](./docs/protocol-and-config-schema.md) 为准。无对应 Spec / ADR 支撑的功能或架构变更在代码评审中视为 `Blocking` **Finding**。
4. **方案讨论与架构设计前置自证伪**：在任何交互式方案讨论（`/grill*`、`/plan`、技术选型问答）及撰写新 `Spec`、`ADR` 或重大结构性设计方案推荐/定稿前，必须先遵循 [docs/agents/architecture-falsification.md](./docs/agents/architecture-falsification.md)（《四平面架构证伪与不动点收敛》唯一真相源）完成三项硬门禁：① 内部完成 `P1–P4` 反例证伪与高危补丁（`Reset`/`Cache`/`Shard`/`Cap`）二阶增量重检，主动拦截占优破洞；② 对非平凡取舍成对给出正例与反例/边界失效状态链（`Trigger -> State Trace -> Consequence/Guard`）；③ 先查代码/遥测事实并给出 `单次开销 × 1x` 与 `× 5x` 定量算账（禁用无数字支撑的空泛形容词）。新 `Spec` 与 `ADR` 末尾须附 3～6 行 **《自证伪回执》**。

---

## 2. 领域统一语言（Ubiquitous Language）

代码中的导出类型名、JSON/YAML 字段名、CLI 提示文案、测试命名与文档必须严格使用 [GLOSSARY.md](./GLOSSARY.md) 定义的标准术语（`Author Agent`、`Review Lens`、`Lead Reviewer`、`Review Session`、`Finding`、`Rebuttal`、`Escalation`、`Precedent`），严禁使用术语表中 `_Avoid_` 列出的同义词。

---

## 3. Go 构建、子进程与文件系统安全红线

1. **纯静态单二进制与极简依赖**：
   - 锁定 **Go 1.27** 与 `CGO_ENABLED=0`；严禁引入任何含 CGO 依赖的第三方包。
   - 优先使用 Go 标准库；仅在 YAML Frontmatter 解析或 `**` 跨层级路径 Glob 匹配等标准库未覆盖处引入纯 Go 轻量依赖。
2. **外部子进程大输入与进程组生命周期**：
   - **大文本禁入 `argv`**：发往外部 Agent CLI（`agy`、`codex`、`claude`）的 Prompt 与 Diff 必须经由 `stdin` 管道或会话目录内的只读文件传递，严禁拼接进命令行参数（防操作系统 `ARG_MAX` 溢出）。
   - **独立进程组级联清理**：启动外部子进程必须启用独立进程组（如 `Setpgid: true`），在 `context.Context` 超时或收到中断信号时按进程组清理整棵子进程树，禁止遗留孤儿进程。
   - **真实工作区只读与临时快照隔离实证硬约束**：调用外部 Agent CLI 执行静态 **Review Lens** 或 **Lead Reviewer** 时，必须显式开启只读沙箱；执行需要编译、跑测试或写证伪探针的实证 `verification` **Review Lens** 时，必须将当轮快照 `TreeSHA` 物化至系统临时目录下的独立一次性副本，并开启无外网且**仅允许写入该临时副本目录**的内核级沙箱（结束后自动销毁），严禁授予开发者真实业务工作区任何写权限。
3. **被审仓库 100% 物理零写入与 Git 零侵入不变量（见 [ADR-0008](./docs/adr/0008-strict-repo-read-only-and-user-home-state-dir.md)）**：
   - `cr` 严禁在被审业务仓库及 `<repo>/.git/` 内创建、修改或删除任何文件或目录（不建 `.review/`，不改 `.gitignore`、`.git/info/exclude`、规范文档或 Linter 配置）。
   - 多轮快照与 Diff 计算必须使用位于 `~/.cr/`（`CR_HOME`）会话目录下的私有临时索引文件（`GIT_INDEX_FILE`），**严禁修改被审仓库真实的 `.git/index`、`HEAD` 或用户工作区文件**。
   - 快照遇到未追踪的二进制文件或超过大小阈值（默认 `1 MiB`）的大文件时，必须跳过 Git 对象写入并记录在跳过清单中。
4. **`~/.cr/` 本地状态边界（`*os.Root`）、持久化原子性与并发互斥**：
   - 全部仓库状态写入必须收口至 `internal/statefs` 并经由 Go 1.27 标准库 `*os.Root`（`os.OpenRoot`）硬锁在 `<CR_HOME>/repos/<repo-slug>-<hash8>/` 下；`go/ast` 架构测试强制禁止面向仓库的业务包直接调用裸 `os` 写删 API。
   - 会话状态（`session.json`）等关键持久化文件必须通过“同目录写临时文件 + `os.Rename`”实现崩溃原子更新；会修改会话状态的命令必须通过 `worktrees/<wt-hash8>/workspace.lock` 文件锁防止并发写损坏。

---

## 4. 静态检查、测试与质量门禁红线

全局四层测试金字塔（`L0–L4`）、共享测试夹具契约、跨规格全链路 E2E 剧本与故障注入清单见 [docs/test-plan.md](./docs/test-plan.md)。

### 静态检查与编码后 Lint 先行门禁（Lint-First Gate）

- 仓库使用 `.golangci.yml`（`golangci-lint` v2，采用 `linters.default: all` 实开 80 项活跃分析器——含 `exhaustive`/`gochecksumtype` 枚举穷举、`tagliatelle` `json`/`yaml` `snake_case` 契约锁死、`gosec`、`forbidigo`、`iface`、`tparallel` 等——以及 `gofumpt` + `gci` 格式化器）、Uber `nilaway`（跨函数空指针 Panic 静态证明器）与 `Makefile` 统一驱动检查。
- **硬性执行顺序**：每次完成代码编写或修改后（无论人类开发者还是 **Author Agent**），**第一步必须先执行并全绿通过 `make lint`**（`golangci-lint config verify` + `gofumpt`/`gci` 零差异 + `CGO_ENABLED=0 golangci-lint run ./...` + `CGO_ENABLED=0 nilaway`），之后才能运行测试、提交工单或标记任务完成；亦可直接运行 `make check`（强制串行先 `lint` 后 `test`）。
- 禁止使用裸 `//nolint` 吞没告警：`nolintlint` 强制要求指明具体分析器名称与原因（`//nolint:<linter> // <reason>`），并禁止为凑绿灯随意弱化 `.golangci.yml`。

1. **只测最高层外部行为接缝（Behavior over Implementation）**：
   - **主测试接缝（Primary Seam）**：在真实临时 Git 仓库（`t.TempDir()`）与隔离临时 `CR_HOME` 目录上直接驱动 `cr` 顶层命令处理入口，仅在最外层外部智能体进程边界替换 `Runner` 接口（注入确定性替身），通过外部可观测结果（stdout JSON/文本、语义退出码 `0/10/20/1`、`<CR_HOME>/repos/<key>/` 落盘产物及被审仓库工作区与 `.git/index` 字节 100% 零变化）断言行为；禁止对内部子包建繁琐 mock 或断言私有实现细节。
   - **子进程适配接缝（Adapter Seam）**：针对 `Runner` 子进程驱动层，使用轻量伪可执行脚本离线验证大体积 `stdin`、JSON Schema 解析与进程组超时回收；涉及本机真实 `agy` / `codex` 的契约冒烟测试统一使用 `//go:build live_runner` 标签隔离。
2. **离线确定性秒级全绿**：
   - 默认测试命令 `CGO_ENABLED=0 go test ./...` 必须在**零外网、零真实大模型调用**条件下稳定秒级通过。
3. **评审效果防退化红线**：
   - 任何涉及内置 **Review Lens** 或 **Lead Reviewer** 提示词、分级门禁与仲裁规则的变更，合入前必须通过离线黄金评测集红线（干净负样本零阻塞率 `100%`、无硬依据空头抗辩驳回率 `100%`、判例豁免误报消除率 `100%`）。
4. **发现即补测铁律（Mandatory Regression Test for Every Discovered Bug）**：
   - **全来源强制覆盖**：无论通过开发排障、评测与基准实测（`cr eval` / live benchmark）、遥测剖析还是人工/`cr` 代码评审发现的任何真实 Bug，修复该 Bug 的同一次变更**必须同步新增或扩展覆盖其原触发路径的自动化回归测试**（优先并入最高层外部行为接缝的表驱动或不变量测试套件）。
   - **红绿可证伪判准**：该回归测试在未含修复代码时必须对原故障触发条件稳定失败（_red_），合入修复后在离线 `make test`（`-race`）中稳定通过（_green_）；仅重跑未修改的既有测试通过不视为完成修复。
   - **评审硬门禁**：无配套回归测试的 Bug 修复（除非触及纯外部内核/硬件不可模拟边界，并在提交说明或评审响应中给出客观不可测依据），在人工评审及 `cr` 自身的 `standards` / **Lead Reviewer** 裁决中一律判定为 `Blocking` **Finding**。

### 分级验证与 Bug 回归测试门禁

- **评审侧拍板验证级别（Author Agent 无需猜测）**：每条 **Finding** 由 **Lead Reviewer** 权威标记 `verification_level` 枚举（兼容派生 `requires_verification = verification_level != "none"`）：
  1. `"new_regression_test"`：凡被既有测试漏掉的真实逻辑、边界、状态机、并发、安全或故障恢复 Bug 及核心行为漏实现。修复时**必须新增或扩展覆盖原 Bug 触发路径的回归测试**（优先并入既有表驱动/不变量测试），仅重跑未修改的旧测试一律不得放行 `fixed`（确属无法自动化测试的系统边界时，必须填写客观 `unverified_reason` 交由评审仲裁）。
  2. `"existing_checks"`：原本已失败的既有测试修复，或编译/Lint/配置接线检查——运行既有命令/测试通过即可，**无需新增测试**。
  3. `"none"`：文档、注释、死代码删除或纯机械重构——无需执行验证，亦不得堆砌充数测试。
- **防琐碎门禁与单向防摇摆律**：是否需要新增测试以及测试是否有效/琐碎，一律由评审方（`cr`）把关：对 `"new_regression_test"` 项，只要测试真实覆盖了故障触发条件且实跑通过，不得因组织形式或命名挑剔而阻断 `fixed`；对 `"existing_checks"` / `"none"` 项，严禁逼写额外测试。
- **Round 2..N 临时沙箱实跑验证**：`cr reply`（未开 `--no-exec-verify`）在调用 `Lead Reviewer` 之前，由 `cr` 进程将最新 `TreeSHA` 物化至系统临时目录 `/tmp/cr-verify-*` 隔离执行窄范围两层测试（Layer 1 变更测试函数/文件 + Layer 2 受影响包单测，复用 `verification.timeout` 默认 `300s`，真实仓库 100% 零写入，绝不盲跑 Author Agent 传入的 shell 字符串），并将真实输出注入 `<cr_empirical_test_run>` 配合确定性后置钳制（`missing_regression_test` / `empirical_test_failed`）。
