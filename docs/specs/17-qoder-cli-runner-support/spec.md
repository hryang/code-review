# 17: 内置 `qoder`（`qodercli`）无头只读 Runner、工具级沙箱硬锁与全链路协同

**Status:** ready-for-agent

> **演进说明（ADR-0009 / Spec 18 / Spec 19）**：本规格中关于有状态 `--resume` **Lead Reviewer**、`DefaultConcurrency = 10` 以及分批状态字段（`batch_coverage.json`、`defer_arch_to_holistic`、`holistic_final`、`spec_pinned`）的描述已被 [ADR-0009](../../adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md)、[Spec 18](../18-wave-sharded-execution-and-token-latency-optimization/spec.md) 与 [Spec 19](../19-claude-runner-heavy-light-tiers-and-cost-telemetry/spec.md) 取代：**Lead Reviewer 恒为无状态**（`Ephemeral: true`、`ResumeToken: ""`）；`--resume <token>` 仅作为通用 Runner 可选能力，由调用方显式传入 token 时使用；默认并发为 `10`；分批状态与 `spec_pinned` 已移除。

## Problem Statement

当前 `cr` 遵循“优先封装本机已鉴权无头智能体 CLI 作为评审后端”的架构决策（[ADR-0005](../../adr/0005-agent-cli-runners-over-direct-llm-sdks.md)），但内置一等 `Runner` 仅注册了 `agy` 与 `codex` 两类适配器，尚未原生支持 Qoder CLI（官方可执行文件名为 `qodercli`），给使用 Qoder 生态的开发者与团队带来四类现实阻碍：

1. **无法将 Qoder 作为 `Lead Reviewer` 或一等 `Review Lens` 后端**：在 `config.yaml`、`cr learn --runner` 或 `cr eval --runner` 中指定 `qoder`（或 `qodercli`）会直接报 `unsupported runner`；虽然单路 **Review Lens** 可勉强用 `command:` 自定义命令调用，但该模式不支持有状态 **Lead Reviewer** 的多轮 `ResumeToken` 续接与 JSON Schema 校验重试，也无法传递 `model`、`ReadOnlyDirs`（`--add-dir`）或参与 `cr doctor --probe-runners` 健康探测。
2. **配置名与真实二进制名不一致易导致环境诊断误报**：用户按直觉在配置与命令行中书写规范名 `qoder`，而 Qoder CLI 官方安装器落地在 `PATH`（如 `~/.local/bin/qodercli`）的可执行文件名为 `qodercli`；若环境检查直接按配置字面量执行 `LookPath("qoder")`，会在已正常安装 `qodercli` 的机器上误报二进制缺失。
3. **无头非交互模式下的物理只读保证与第三方 MCP 越权隐患**：`qodercli` 采用 `--permission-mode` 搭配 `--tools` / `--allowed-tools` / `--disallowed-tools` 控制能力边界；若仅传 `--permission-mode dont_ask` 而不显式锁定内置工具集并隔离用户全局 MCP 服务，用户本地预授权的 `Write`/`Edit`/`Bash` 或具备写能力的外部 MCP 工具仍可能打破被审仓库 `100%` 物理零写入不变量（[ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)），反之又可能在读取 `--add-dir` 会话补丁目录时因无人工确认而被静默拒绝，同时并发启动 7 路透镜还会重复拉起大量外部 MCP 子进程拖慢首轮耗时。
4. **会话残留、动态索引误删风险与空 `stderr` 排障盲区**：高频并发运行 7 路无状态 **Review Lens** 若默认落盘会话会持续堆积本地历史记录，而 `qodercli --delete-session <index>` 采用动态列表序号而非稳定 UUID 删除，并发清理极易误删用户正在使用的交互式会话；此外，当 `qodercli` 未登录或鉴权失效时（实测退出码 `1`、`stderr` 为空、错误信息写往 `stdout` 如 `Not logged in · Please run /login`），若仅捕获 `stderr` 将丢失真实根因。

## Solution

将 **`qoder`**（兼容别名 **`qodercli`**）纳入 `cr` 与 `agy`、`codex` 平齐的内置一等 `Runner`，基于实测 `qodercli` 无头参数契约实现零配置摩擦寻址、工具级强只读硬锁、原生免落盘无状态执行与全子命令协同：

- **规范名归一与双二进制自动寻址（`qoder` -> `qodercli` 优先、回退 `qoder`）**：
  - `config.yaml`（`lead_reviewer.runner` 与 `lenses.<id>.runner`）、透镜 Frontmatter、`cr learn --runner`、`cr eval --runner` 与 `cr doctor` 全面支持 `"qoder"`（大小写不敏感，同时兼容书写 `"qodercli"` 并在内部归一为规范标识 `"qoder"`，确保 `cr doctor` 去重探测且 `qoder` 与 `qodercli` 别名切换时不误清空显式配置的 `model`）。
  - 统一二进制解析器优先在 `PATH` 上查找官方 `qodercli`，未命中时回退查找 `qoder`；从默认 `agy` 切换为 `qoder` 且未显式指定 `model` 时，复用模型对账规则自动清空 `agy` 专属 `gemini-*` 默认模型名（不传 `-m`，直接采用用户 Qoder 默认模型），显式配置 `model` 时透传 `-m <model>`。
- **双沙箱模式工具级强隔离 + `--strict-mcp-config` 零外部 MCP 挂载**：
  - 统一以 `-p`（`--print`）无头模式运行，通过 `-w <WorkDir>` 锚定工作目录、`--output-format json` 请求结构化输出、完整提示词 `100%` 经 **`stdin`** 流式传入（对首字符为 `/` 的载荷自动加安全前缀防斜杠命令误解析），并默认附加 **`--strict-mcp-config`**（不传 `--mcp-config`），彻底阻断用户全局第三方写权限 MCP 工具注入并省去 7 路并发透镜启动外部 MCP 子进程的开销。
  - **`repo-read-only` 模式**（所有常规 **Review Lens**、**Lead Reviewer**、`cr learn` 提炼器与 `cr doctor` 探针）：强制组合 `--permission-mode dont_ask`、`--tools Read,Grep,Glob`、`--allowed-tools Read,Grep,Glob`、`--disallowed-tools Write,Edit,MultiEdit,NotebookEdit,Bash,Agent,TodoWrite`，并通过 `--add-dir` 挂载全部 `ReadOnlyDirs`（含仓外会话补丁目录与物化透镜资产目录）——物理卸载一切写文件、Shell 执行与嵌套子智能体派生工具，同时确保只读查阅仓库源码与仓外补丁零交互弹窗、零误拒。
  - **`ephemeral-worktree-exec` 模式**（`verification` **Review Lens**）：因当前 `qodercli` 缺少原生操作系统级沙箱标志、在 `--permission-mode dont_ask` 下放行 `Bash` 会破坏隔离边界，**`QoderRunner` 在启动子进程前 Fail-Closed 拒绝执行**并返回包装 `runner.ErrSandboxUnavailable` 的错误；`internal/verify` 将其映射为 `EnvUnavailable = true` 与 `warnings[].code = "verification_env_unavailable"`，避免无沙箱执行宿主机 Shell 命令。
- **原生零落盘一次性会话 vs 白名单校验的多轮 `Lead Reviewer` 续接**：
  - 当 `Ephemeral == true && ResumeToken == ""`（默认 `keep_runner_sessions: false` 下的全部 **Review Lens**、架构零工具重试、`cr learn` 提炼与 `cr doctor` 探针）时，直接附加 **`--no-session-persistence`**，从源头实现零会话文件落盘与零事后清理子进程；当用户显式开启 `session.keep_runner_sessions: true` 时自动省略该标志（仅 `cr doctor` 探针恒带 `--no-session-persistence`），保留无头透镜会话供离线排障。
  - 当调用方显式传入 `ResumeToken`（通用 Runner 续接能力；ADR-0009 下 **Lead Reviewer** 恒为无状态不使用此分支）时：先对 `ResumeToken` 执行严格白名单正则校验（拦截以 `-` 开头的非法标志注入或路径穿越，校验失败立即 Fail-Fast 报错拒跑），通过后附加 `--resume <token>` 续接上下文。**严禁在任何自动清理路径调用按动态序号删除的 `--delete-session <index>`**，从根本上杜绝并发误删用户活跃交互会话。
- **结构化输出/错误双态解析与 Qoder 技能生态打通**：
  - 输出解析器同时兼容 `--output-format json` 单对象信封与 `stream-json` 行流事件（缓冲区上限 `4 MiB`），提取正文、`structured_output`、`session_id` 与 Token `usage`；当 JSON 信封标记 `is_error: true`（即便进程退出码为 `0`）时严格判定为执行失败，绝不将错误文本冒充正常评审报告放行；当非零退出且 `stderr` 为空时，自动从 JSON 错误字段或纯文本 `stdout` 提取单行脱敏根因（如未登录提示）。
  - `cr skill setup` 与 `cr skill remove` 将 `~/.qoder` 纳入受支持宿主目录（存在 `~/.qoder` 时自动创建/清理 `~/.qoder/skills/<name>` 软链接）；外部透镜技能按名解析在 `.agents/skills` / `~/.agents/skills` 之后兼容回退查找 `.qoder/skills/<skill>/SKILL.md` 与 `~/.qoder/skills/<skill>/SKILL.md`。

## User Stories

1. 作为已安装并登录 Qoder CLI（`qodercli`）的开发者，我希望在 `config.yaml` 中将 `lead_reviewer.runner` 或任意 `lenses.<id>.runner` 配置为 `qoder` 后，无需手工指定二进制全路径或额外配置 API Key，即可直接驱动 `cr start` 与 `cr reply` 完成多轮代码评审。
2. 作为习惯按可执行文件名配置的开发者，我希望在配置文件或命令行 `--runner` 参数中填写 `qodercli` 与填写 `qoder` 等效工作，且 `cr doctor` 不会将同一后端重复探测两次，混合书写时也不会误清空我显式配置的 `model`。
3. 作为从默认 `agy` 切换到 `qoder` 的用户，我希望当只修改 `runner: qoder` 而未填写 `model` 时，系统自动清除 `agy` 专属的 `gemini-*` 默认模型名，直接复用我在 Qoder 中配置的默认模型；而当我显式配置 `model: <model-name>` 时，系统准确通过 `-m <model-name>` 透传给 `qodercli`。
4. 作为注重异构模型交叉互审的团队维护者，我希望可以自由组合不同后端（例如用 `agy` 或 `codex` 跑 **Lead Reviewer**、用 `qoder` 跑 `correctness` / `security` **Review Lens**，或反过来由 `qoder` 担任 **Lead Reviewer** 仲裁多路透镜），以消除单一模型家族的同源盲区。
5. 作为被审业务仓库维护者，我希望即使我本机 `~/.qoder` 全局配置曾经放开过文件写入、Shell 执行或挂载了具备写文件能力的第三方 MCP 服务，`cr` 在 `repo-read-only` 模式下调用 `qodercli` 时依然从命令行参数层彻底卸载写文件、Shell 与外部 MCP 工具，确保被审仓库及 `.git/` 保持 `100%` 物理零写入。
6. 作为各路只读 **Review Lens** 与 **Lead Reviewer** 的执行子进程，我希望在 `--permission-mode dont_ask` 无头模式下，`Read`、`Grep`、`Glob` 工具对被审工作区及所有 `--add-dir` 挂载目录（包括 `~/.cr/` 下的会话补丁文件与物化透镜参考清单）均无需人工确认即可直接读取，绝不发生挂起等待输入或权限误拒。
7. 作为运行实证验证的安全维护者，我希望当 `verification` **Review Lens** 配置为 `runner: qoder` 时，因 `qodercli` 缺乏原生 OS 级沙箱标志，系统在启动子进程前 Fail-Closed 拒跑并优雅降级为 `verification_env_unavailable` 告警（推荐改用具备原生沙箱的 `agy`/`codex` 运行 `verification`），绝不在 `--permission-mode dont_ask` 下暴露无沙箱宿主机 `Bash`。
8. 作为处理大体积重构的开发者，我希望超过 `200～512 KiB`（或以 `/` 开头）的评审提示词 `100%` 通过 `stdin` 完整送达 `qodercli`，既不会触碰操作系统命令行 `ARG_MAX` 长度上限或被进程列表泄露源码，也不会被 CLI 误解析为交互式斜杠命令，且超过 `64 KiB` 的长 JSON 输出行不会被流扫描器截断报错。
9. 作为驱动多轮修复闭环的 **Author Agent**，我希望当 `qoder` 担任有状态 **Lead Reviewer** 时，首轮自动遵守 `[JSON_SCHEMA_CONTRACT]` 输出合法仲裁 JSON（偶发格式漂移或包裹 Markdown 代码围栏时自动剥离/触发至多 `1` 次带校验错误反馈的重试）并持久化 `session_id`；后续 `cr reply` 通过 `--resume <session_id>` 准确延续前序轮次审理上下文。
10. 作为高频使用 `cr` 的 Qoder 用户，我希望默认 `keep_runner_sessions: false` 下每轮并发运行的 7 路 **Review Lens**、`cr learn` 历史 PR 提炼与 `cr doctor --probe-runners` 探针均通过 `--no-session-persistence` 原生做到零会话落盘，既不污染我的 `qodercli --list-sessions` 历史列表，也绝不会因调用 `--delete-session <index>` 误删我同时在另一个终端进行的交互式 Qoder 会话。
11. 作为排查评审异常的维护者，我希望当显式设置 `session.keep_runner_sessions: true` 时，无头 **Review Lens** 调用自动保留 Qoder 本地会话记录以便事后复盘，而 `cr doctor` 健康探针依然保持无痕探测。
12. 作为安全维护者，我希望当 `session.json` 中的 `resume_token` 意外损坏或被篡改为类似 `--dangerously-skip-permissions` 的非法字符串时，`QoderRunner` 在启动子进程前直接拦截报错，彻底阻断命令行标志注入。
13. 作为尚未执行 `qodercli login` 或登录态过期的开发者，我希望运行 `cr doctor --probe-runners` 或 `cr start` 时，系统能直接展示 `qodercli` 写往 `stdout` 的具体鉴权提示（如 `Not logged in · Please run /login`），也能准确拦截 `is_error: true` 的 JSON 错误响应，绝不只报笼统的“非零退出”或把报错文字当成“零问题评审报告”假绿放行。
14. 作为使用 `cr learn` 与 `cr eval` 的维护者，我希望 `cr learn --runner qoder` 与 `cr eval --runner qoder` 均原生可用，且通过 `cr stats` 能看到 `qoder` 调用的耗时与 Token 消耗统计。
15. 作为在 Qoder IDE 或 `qodercli` 中交互编码的开发者，我希望运行 `cr skill setup` 时，若本机存在 `~/.qoder` 目录，系统自动安装 `~/.qoder/skills/cr` 软链接指向薄 Stub `SKILL.md`（`cr skill remove` 同步安全清理），且在 `.qoder/skills/` 或 `~/.qoder/skills/` 下安装的自定义评审技能可直接通过 `skill: <name>` 挂载为 **Review Lens**。

## Implementation Decisions

- **规范标识归一与双二进制寻址契约**：
  - 定义内置常量规范名 `"qoder"`、默认首选可执行文件名 `"qodercli"` 与备选可执行文件名 `"qoder"`。
  - 提供统一的 Runner 名称归一化函数：将首尾空白剥离并转小写后的 `"qoder"` 与 `"qodercli"` 统一映射为规范名 `"qoder"`（其余名称保持既有小写归一）。
  - 在配置与透镜 Frontmatter 模型对账（`ReconcileRunnerModel` / `DefaultModelForRunner`）中按归一化后的规范名比对前后 Runner：从 `"agy"` 切至 `"qoder"` 且未显式提供 `model` 时清空默认模型为 `""`；在 `"qoder"` 与 `"qodercli"` 别名之间切换时视为同一 Runner，保留既有显式 `model`。
  - 提供统一的二进制路径解析接口供 Runner 执行层与 `cr doctor` 共用：
    - 若调用方为 `QoderRunner` 显式注入了非空 `Binary` 路径（如单测伪 CLI 路径），直接使用该 `Binary`；
    - 否则依次调用 `LookPath("qodercli")` 与 `LookPath("qoder")`，返回首个命中的可执行路径；两者均未命中时返回包装 `ErrRunnerUnavailable` 的清晰诊断信息（同时指明已查找 `qodercli` 与 `qoder`）。

- **`QoderRunner` 无头命令行构造与沙箱/工具硬锁协议**：
  - **工作目录与严格 MCP 隔离**：构造参数固定包含 `--strict-mcp-config`（不附加 `--mcp-config`，屏蔽一切外部用户级/项目级 MCP 服务）与 `--permission-mode dont_ask`；当 `req.WorkDir` 非空时传入 `-w <WorkDir>`（同时将子进程 `Dir` 设为 `req.WorkDir`）；遍历非空 `req.ReadOnlyDirs` 依次附加 `--add-dir <dir>`。
  - **按 `SandboxMode` 硬锁工具集（未知 `SandboxMode` 严格报错拒跑）**：
    1. **`repo-read-only`（默认及所有只读评审/提炼/探针场景）**：附加 `--tools Read,Grep,Glob`、`--allowed-tools Read,Grep,Glob`、`--disallowed-tools Write,Edit,MultiEdit,NotebookEdit,Bash,Agent,TodoWrite`。
    2. **`ephemeral-worktree-exec`（Fail-Closed）**：在调用 `execCommand` 启动子进程前直接返回包装 `runner.ErrSandboxUnavailable` 的错误，由 `verify.Executor.RunVerification` 捕获并置位 `outcome.EnvUnavailable = true`、`outcome.Reason = runErr.Error()`（输出 `warnings[].code = "verification_env_unavailable"`）。
  - **会话持久化与安全恢复**：
    - 定义会话 ID 白名单正则 `^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`；
    - 当 `strings.TrimSpace(req.ResumeToken) != ""` 时：若不匹配白名单正则，立即在启动子进程前返回参数校验错误；匹配时附加 `--resume <token>`（此分支**绝不**附加 `--no-session-persistence`）；
    - 当 `strings.TrimSpace(req.ResumeToken) == ""` 且 `req.Ephemeral == true` 时：附加 `--no-session-persistence`；
    - `QoderRunner` **不实现**调用 `--delete-session <index>` 的并发删除接口，依靠 `--no-session-persistence` 原生消除一次性调用落盘。
  - **模型、输出格式与 `stdin` 载荷护栏**：
    - 当 `strings.TrimSpace(req.Model) != ""` 时附加 `-m <model>`；
    - 固定附加 `--output-format json` 与末尾 `-p`（**严禁**在命令行位置参数中拼接任何提示词文本）；
    - 构造 `stdin` 文本：若去除前导空白后的提示词以 `/` 开头，前置 `"Prompt:\n"` 防止触发 CLI 斜杠命令；若 `strings.TrimSpace(req.JSONSchema) != ""`，在提示词尾部追加与 `agy` 一致的 `[JSON_SCHEMA_CONTRACT]` 强约束头与 JSON Schema 原文（禁止调用任何编辑工具、要求直接输出唯一合法 JSON 对象且不加代码围栏），经进程组隔离执行器流入 `stdin`。

- **输出信封、Token 计量与双通道错误诊断解析**：
  - 支持解析单对象 JSON 信封与多行 `stream-json` NDJSON 事件流（单行扫描缓冲上限 `4 MiB`），在非 JSON 纯文本输出时平滑回退为原始文本：
    - **会话标识提取**：按 `session_id` → `conversation_id` → `thread_id` 优先级提取非空标识；当本次启用了 `--no-session-persistence`（`req.Ephemeral && req.ResumeToken == ""`）时，强制将返回的 `RunResult.ResumeToken` 置空，确保上层状态机不记录不可恢复的临时 ID；
    - **正文与结构化载荷提取**：优先提取 `structured_output`（非空且非 `null`），否则按 `result` → `response` → `text` → `content` → `output`（及流式助手消息项）提取文本；当 `expectJSON == true` 时剥离外围 Markdown 代码围栏后填入 `RunResult.JSON` 供 `RunWithSchemaRetry` 校验；
    - **Token 用量提取**：直接读取 `usage.input_tokens` 与 `usage.output_tokens` 写入 `RunResult.Tokens`；
    - **`is_error` 假绿熔断与空 `stderr` 根因提取**：
      1. 若 JSON 信封或终态 `result` 事件显式携带 `is_error == true`（或等价错误状态 `status == "error"`），即使子进程退出码为 `0`，也必须提取其错误信息（来自 `error`、`result` 或 `message` 字段，经单行脱敏限长 `512` 字节）并返回包装 `ErrNonZeroExit` 的非空错误，严禁将报错文本当作正常透镜报告返回；
      2. 若子进程非零退出（`ErrNonZeroExit`）且 `stderr` 为空，依次尝试从 `stdout` 的 JSON 错误字段及非空纯文本行提取脱敏根因拼入返回错误。

- **全子命令、诊断探针与 Qoder 技能目录协同**：
  - **`cr doctor`**：`collectRunners` 对 Runner 名称做规范名归一（合并 `qoder` 与 `qodercli` 为 `runner:qoder` / `runner_probe:qoder`），使用共用二进制解析器检查 `qodercli` / `qoder` 可执行路径，并在 `--probe-runners` 下对所配置的各模型执行 `Ephemeral: true` 只读健康探针。
  - **`cr learn` 与 `cr eval`**：`--runner` 标志及帮助文档扩展支持 `qoder`（兼容 `qodercli`），`cr learn` 提炼器在从 `agy` 覆写为 `qoder` 且未传 `--model` 时自动清空 `agy` 默认模型。
  - **`cr skill setup|remove` 与外部透镜技能发现**：
    - 宿主技能安装器的受支持宿主列表新增 `".qoder"`（存在 `~/.qoder` 目录时自动维护 `~/.qoder/skills/<name>` -> `~/.agents/skills/<name>` 软链接及归属校验卸载）；
    - 外部透镜按技能名（非路径）解析时，按 `.agents/skills/<skill>`（仓内）→ `.qoder/skills/<skill>`（仓内）→ `~/.agents/skills/<skill>`（用户级）→ `~/.qoder/skills/<skill>`（用户级）顺序查找 `SKILL.md` 及其同级伴生原则目录，并同步更新缺失技能错误提示。

## Testing Decisions

- **好测试的核心判准**：
  - 默认测试套件 `100%` 离线、零真实网络与账号登录依赖、零内部辅助函数脆弱 Mock，统一在**顶层 `cli.Execute` 命令边界 + 真实子进程伪可执行脚本边界**断言外部可观测行为（子进程实际收到的 `argv`、`stdin` SHA-256 哈希与字节长度、工作目录、`--add-dir` 可读性、进程组孙进程生命周期、CLI `--json` 输出与退出码、以及被审仓库字节哈希 `100%` 零写入）。
- **测试接缝（100% 复用既有双层外部边界接缝，零新增接缝）**：
  1. **子进程适配边界（既有 `TestHelperProcess` 伪 CLI 可执行脚本接缝）**：
     - **参数、只读工具硬锁与 `> 512 KiB` 大载荷测试**：验证 `repo-read-only` 生成完整标志集合（含 `--strict-mcp-config`、`--permission-mode dont_ask`、`--tools`、`--allowed-tools`、`--disallowed-tools`、`-w`、`--add-dir`、`-m`、`--output-format json`、`-p`），且 `ephemeral-worktree-exec` 在启动子进程前 Fail-Closed 返回 `ErrSandboxUnavailable` 并被 `verify.Executor` 映射为 `EnvUnavailable = true`；验证 `> 512 KiB` 及 `/` 开头提示词 `100%` 经 `stdin` 无损送达且 `argv` 零泄露；验证 `--add-dir` 目录内哨兵文件可读；
     - **会话持久化、安全恢复与注入拦截测试**：验证 `Ephemeral: true` 传入 `--no-session-persistence` 且返回空 `ResumeToken`；验证 `Ephemeral: false` 首轮提取 JSON / `stream-json`（含 `> 64 KiB` 超长单行）中的 `session_id` 与 Token `usage`，次轮传入 `--resume <id>` 且不带 `--no-session-persistence`；验证非法 `ResumeToken`（如 `--dangerously-skip-permissions`、`../escape`）在子进程启动前直接报错阻断；
     - **故障诊断与进程组清理测试**：验证退出码 `0` 但 JSON `is_error: true` 时严格报错不假绿；验证退出码 `1`、`stderr` 为空且 `stdout` 为纯文本 `Not logged in · Please run /login`（或 JSON 错误）时错误链包含该精确根因；验证超时触发时按 `-pgid` 强杀伪脚本派生的后台睡眠孙进程且零孤儿残留；验证 `PATH` 仅存在 `qodercli` 或仅存在 `qoder` 时的优先级寻址与双缺失报错。
  2. **顶层 CLI 贯通接缝（既有 `cli.Execute` + 临时 Git 仓库 + `PATH` 伪 `qodercli` 脚本）**：
     - 在 `config.yaml` 配置 `runner: qoder`（及混合 `qodercli` 别名）驱动 `cr start --json` → `cr reply --json` 多轮收敛：断言模型对账清空 `gemini-*` 默认值、首轮 JSON Schema 损坏自动触发 `1` 次带错误提示重试并成功恢复、次轮 `--resume` 续接通过、被审仓库 `100%` 零写入；
     - 驱动 `cr doctor --probe-runners --json`（验证 `runner:qoder` 与 `runner_probe:qoder` 在仅安装 `qodercli` 时全绿通过，未登录失败时清晰展示根因）、`cr learn --runner qoder --input <prs.json>`、`cr eval --runner qoder`；
     - 在临时 `HOME` 创建 `.qoder` 目录驱动 `cr skill setup --json` 与 `cr skill remove --json` 验证 `~/.qoder/skills/cr` 软链接生命周期，并验证 `.qoder/skills/<custom>/SKILL.md` 可被 `cr lens list --json` 正常解析；
     - 在按需开启的 `-tags=live_runner` 真机冒烟测试中增补 `qoder` 条目（当本机存在 `qodercli`/`qoder` 且已登录时验证真机只读问答与目标文件零改动）。
- **既有测试先例（Prior Art）**：
  - 复用 `Runner` 子进程测试中的 `TestHelperProcess` 伪可执行捕获框架与 `-pgid` 孙进程回收测试、配置层的跨 Runner 模型对账表驱动测试、`cr doctor` 多模型探针测试以及宿主技能软链安装/卸载测试。

## Out of Scope

- 在 `cr` 内部绕过 `qodercli` 直接对接 Qoder 私有云端 HTTP/WebSocket 接口或自行管理账号 OAuth 登录态（鉴权统一由用户执行 `qodercli login` 管理，严守 [ADR-0005](../../adr/0005-agent-cli-runners-over-direct-llm-sdks.md)）。
- 调用 `qodercli --delete-session <index>` 自动按列表序号删除历史有状态会话（序号非稳定主键，并发执行存在误删用户活跃会话的数据安全风险）。
- 修改 `cr` 默认内置 `DefaultRunner`（仍保持 `"agy"`，确保既有零配置用户行为 `100%` 向后兼容）。

## Further Notes

- 实施本规格时，需同步更新跨模块协议与配置文件键树速查文档及 `README.md`（在受支持 `runner` 枚举、异构模型示例、`cr doctor`、`cr learn`/`cr eval` `--runner` 参数及 `cr skill setup` 宿主目录说明中增补 `qoder` / `qodercli`）。
- 本规格严格遵循独立 CLI 引擎架构（[ADR-0001](../../adr/0001-cli-engine-with-thin-skill-adapters.md)）、多透镜分片隔离并发与账本驱动无状态主审（[ADR-0009](../../adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md)）、优先封装本机无头只读 Agent CLI（[ADR-0005](../../adr/0005-agent-cli-runners-over-direct-llm-sdks.md)）以及被审仓库 `100%` 物理零写入不变量（[ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)）。

## 自证伪回执

- **[P1 概念与边界]**：零新增 `config.yaml` 配置键，将用户习惯的逻辑标识 `"qoder"` 与官方落地二进制 `"qodercli"` 通过统一规范名归一（`qodercli -> qoder`）与双二进制寻址（`qodercli` 优先、回退 `qoder`）收口于单一解析层，封堵 `cr doctor` 按字面量 `LookPath("qoder")` 误报缺失、重复探测同一后端以及别名切换误清空显式 `model` 的三处不一致。
- **[P2 不变量与状态演进]**：封堵 4 处安全与状态逃逸——① 针对 `qodercli` 无独立 `-s read-only` 标志的特点，在 `repo-read-only` 下同时施加 `--permission-mode dont_ask`、`--tools Read,Grep,Glob`、`--allowed-tools Read,Grep,Glob`、`--disallowed-tools Write,Edit,...,Bash,Agent` 与 `--strict-mcp-config`，彻底阻断全局预授权写工具或第三方写权限 MCP 服务击穿 `ADR-0008` 零写仓不变量；② 一次性透镜/探针调用原生启用 `--no-session-persistence` 源头零落盘（并与 `keep_runner_sessions: true` 正交联动），坚决弃用非幂等的 `--delete-session <index>` 防并发误删用户交互会话；③ 对 `--resume <token>` 强制前置白名单正则校验，阻断损坏 `session.json` 引发的 `--dangerously-skip-permissions` 参数注入；④ 首字符 `/` 提示词加前缀护栏防斜杠命令误触发。
- **[P3 规模算账与最坏退化]**：完整提示词（`1x` `30～190 KiB`、`5x` `> 512 KiB`）全走 `stdin` 绕开操作系统 `ARG_MAX` 上界，输出流扫描缓冲扩至 `4 MiB` 防大响应超 `64 KiB` 行截断；`--strict-mcp-config` 消除 `DefaultConcurrency = 10` 下每轮重复拉起 `7 × M` 个外部 MCP 子进程的启动毛刺与内存开销，`--no-session-persistence` 省去每轮 `7` 次事后会话清理子进程。
- **[P4 故障隔离与可诊断性]**：封堵“`is_error: true` 但退出码 `0` 被当成无缺陷报告假绿放行”的致命隐患；针对实测 `qodercli` 未登录时 `stderr` 为空、错误信息写往 `stdout`（`Not logged in · Please run /login`）的行为增加 JSON 与纯文本双路 `stdout` 脱敏根因提取，并沿用独立进程组 `-pgid` 确保超时强杀零孤儿孙进程残留。
- **已免疫显式权衡（Fixed Point）**：对有状态 **Lead Reviewer**（每批次仅 `1` 个会话）保留 Qoder 本地会话而不调用基于动态列表序号的 `--delete-session <index>` 自动删除（见 `Out of Scope`），以接受每批次留下 `1` 条极轻量主审会话记录，换取并发运行下 `100%` 零误删用户活跃交互式 Qoder 会话的数据安全保证（占调用总数 `85%～90%` 的透镜/探针/提炼调用已由 `--no-session-persistence` 实现 `100%` 零落盘）。
