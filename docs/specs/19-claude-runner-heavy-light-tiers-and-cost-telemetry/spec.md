# 19: 内置 `claude` Runner、`heavy`/`light` 两级模型路由、前缀对齐分片内联与端到端成本遥测

**Status:** ready-for-agent

## Problem Statement

在 [Spec 18](../18-wave-sharded-execution-and-token-latency-optimization/spec.md) 单轮并发分片（`Wave Sweep`）落地后，我们在本仓基于 `0fd065c` 的 `Spec 16–18` 变更（`78` 文件 / `824,464 B`，`805 KiB`，相对 `150 KiB` 常规规模为 **`5.4x`**，合入 `0fd065c..b018081`）上实测单 `agy` Helium 后端：并发池成功将串行 `2,485.9s`（`41.4 min`）压缩至 `427.9s`（`7.1 min`），但仅完成的 `34` 次 `agy` Helium 调用就消耗了 **`3,692,925 in + 476,810 out = 4,169,735` Tokens**（整场预计 **`~4.9M` Tokens**），迫使任务因消耗过高而提前终止。根因集中在四个相互叠加的瓶颈：

1. **缺乏原生 `runner: claude` 一等后端**：当前内置 `runner` 白名单仅支持 `agy`、`codex`、`qoder`；若通过 `command:` 挂载 `claude`（`v2.1.358`）对接 DeepSeek Anthropic 兼容端点（`https://api.deepseek.com/anthropic`），走的是纯文本 `NativeCmdRunner`，既丢失全部 Token/缓存/轮次遥测，也缺少 `--add-dir`、JSON Schema 重试与子命令级 OS 内核沙箱（而 `claude` 的 `-w` 是创建 git worktree 而非工作目录，`--permission-mode` 为驼峰 `dontAsk`，且无 `-m` 短参，直接沿用 `qodercli` 惯例必然出错）。
2. **八角色扁平模型配置缺乏 `heavy`/`light` 抽象与内部推理调度**：每改换一个轻后端都要重复覆写 `6` 个透镜配置，且容易在升级 `architecture` 时漏改 `lead_reviewer` 引发 `Arbiter < Max(Source)` 倒挂；同时 `architecture` 现有 `160 KiB eff + 32 KiB` 内联预算按 Gemini `1M` 窗口制定，一旦将 `heavy` 配为 `128k` 模型（如 `deepseek-reasoner`），首轮输入（`~80.8k`）+ `2` 轮调用方查验（`~20k`）+ 思考输出预留（`32k`）达 **`132.8k > 128k`** 直接爆窗，若误配 `< 64k` 模型更无法可靠承担四平面证伪与多轮裁决。
3. **多轮累计 Token 漏算与缺乏端到端成本可见性**：实查本机 `claude v2.1.358` 内部实现，多轮工具循环下顶层 `usage` 仅保留**最后一轮**数值，真正的跨轮总和在 `modelUsage` 中；且 Anthropic/DeepSeek 协议将未命中缓存的新输入（`input_tokens`）与命中前缀缓存的输入（`cache_read_input_tokens`，便宜 `10x`）拆分汇报，非官方模型名还会触发 `markUnknownModelCost`（记 `$0` 或错套单价）。同时 `cr` 现有 `protocol.TokenUsage` 与 `cr stats` 尚未贯通 `cached_tokens`、`cost_usd` 与计费精度标识。
4. **分片首轮 `.patch` 读取空转税、跨透镜前缀缓存断裂与 `[D]` 删文件膨胀**：上述 `Spec 16–18` 实测中 `12` 个代码分片 × `3` 路 Helium 透镜共产生 `36` 次独立会话，均值 `~105k` 输入 Tokens——既因为常规分片未内联本身已切到 `<= 64 KiB` 的补丁（迫使每个分片耗掉 `1～2` 轮工具调 `Read(.patch)`），也因为原 [compile.go](../../../internal/reviewer/compile.go)（v1 时代为 `context.go`）第 `2` 行即写入 `lens_id: <id>` 直接打断了同分片多透镜之间的前缀缓存（跨透镜补丁命中率 **`0%`**）；此外 `6` 个整文件删除（`~300 KiB` 全为 `-` 行）按全文体积计入 `64 KiB` 桶，凭空多拆出 **`5` 个代码分片（`+15` 次调用）**。

## Solution

将原生 **`claude` Runner**（含 DeepSeek 兼容端点隔离与子命令级 OS 内核沙箱）、**`models: { heavy, light }` 两级模型路由（[ADR-0010](../../adr/0010-heavy-light-model-tiers-and-prefix-aligned-shard-inlining.md)）**、**内部推理等级调度与单向窗口钳位（含 `heavy < 64k` 硬拒）**、**前缀对齐分片 Diff 内联与 `[D]` 骨架瘦身**、以及**四桶累计 Token 与端到端成本遥测（仅可观测，不做费用/Token 熔断）**整合为单一高内聚交付：

- **两级 `models: { heavy, light }` 抽象 + 内部四档推理调度 + `heavy < 64k` Fail-Fast 护栏**：
  - `models.heavy` 默认管辖 `architecture` 与 **Lead Reviewer** 的 heavy 决策（默认 `agy` + `gemini-4-carbon-high`）；`models.light` 默认管辖其余全部 `6` 路透镜与 Round 2..N 例行 `fix` 核验（默认 `agy` + `gemini-helium-high`）；未显式锁定 `lead_reviewer` 时按 Spec 21 决策粒度在 `models.heavy` / `models.light` 间解析（纯 `light` 簇降档开关初值 `false`），显式锁定 `lead_reviewer.{runner,model}` 时始终优先（Spec 21 / ADR-0012 细化）。
  - 内部按职责自动决策推理等级（当前保守默认：六个 `light` 内置透镜（`spec`、`standards`、`simplification`、`correctness`、`security`、`verification`）全部使用 `EffortHigh`；常规 `heavy` 归并用 `EffortMedium`；`architecture` 证伪、**Rebuttal** 裁决与 `final_check` 用 `EffortHigh`；后续再基于评测优化降档），零新增配置旋钮。
  - 内置模型上下文窗口目录仅做**单向向下安全钳位**（`>= 200k` 保持现状，`128k` 与未知模型下钳 `architecture` 内联至 `96 KiB eff / 84 KiB` 分片，`64k` 进一步下钳），且**任何 `heavy` 职责解析到 `< 64k`（`< 65,536` Tokens）模型时直接 Fail-Fast 报错（`exit 1`）**。
- **原生 `claude` Runner 与 `runners.claude` 端点/并发隔离**：
  - 正确对接 `claude v2.1.358` 无头参数（`cmd.Dir` 取代 `-w`、`--model` 取代 `-m`、驼峰 `--permission-mode dontAsk`、`--permission-prompts none`、`--strict-mcp-config`、`--disable-slash-commands`、`--no-chrome`、`stdin` 传输提示词与前导 `/` 防护）。
  - 支持 `runners.claude: { settings, api_key_env, env, bare, max_concurrency: 5 }`，既可零污染复用 `~/.claude/settings.json`，也可通过独立 `settings` / `api_key_env` + `bare: true` 与日常交互式 Claude Code 彻底解耦，不在 `config.yaml` 落盘明文密钥。
  - **`verification` 原生子命令内核沙箱**：`ephemeral-worktree-exec` 禁用进程内 `Write`/`Edit` 工具（仅开 `Read,Grep,Glob,Bash`），通过临时 `0600` `--settings` JSON 强制开启 `claude` 内置 `sandbox`（底层 macOS Seatbelt / Linux `bwrap`，`failIfUnavailable: true`、`autoAllowBashIfSandboxed: true`、`allowUnsandboxedCommands: false`、写权限锁死 `/tmp/cr-verify-*`、禁外网放回环），让 `verification` 无缝运行在 `models.light`（如 `claude + deepseek-chat`）。
- **前缀对齐 `<cr_inline_shard_diff>` 与 `[D]` 顶层声明骨架压缩**：
  - 重排常规分片透镜 Prompt：将跨透镜完全一致的分片元数据、`<cr_diff_manifest>` 与 `<cr_inline_shard_diff>` 移至 `lens_id` 与透镜专属 `<cr_lens_instructions>` **之前**，把同分片跨透镜前缀缓存命中率从 `0%` 提升至 **`80%+`**，并把内联分片工具预算聚焦为 **`2` 轮**专用于完整函数上下文与变更签名调用方核验。
  - 仅在 `shard.EffBytes <= inlineCapForModel(lens.Model)` 时内联（超大单文件回退按行号区间 `Read`）；对 `[D]` 整文件删除保留磁盘完整 `.shard.patch`，装箱计重封顶 `2 KiB` 并在内联区提取 `<= 2 KiB` 已删顶层声明骨架（既消掉 `300 KiB` 膨胀，又避免工作区 `ENOENT` 盲区）。
- **四桶累计 Token 与 `exact` / `estimated` 端到端成本遥测（零费用熔断）**：
  - `ClaudeRunner` 按 `modelUsage[*]` 跨轮求和（并与顶层 `usage` 逐分量取 `max`），采集 `uncached_input_tokens`、`cache_write_tokens`、`cached_tokens`、`output_tokens`、`input_tokens = uncached + cache_write + cached` 与 `num_turns`。
  - 由 `cr` 内置单价表（支持 `models.{heavy,light}.pricing` 覆盖）统一计算美元成本：公开 API 模型（如 `deepseek-*`、`claude-*`、`gpt-*`）标记 `cost_accuracy: "exact"`；订阅/Credits 黑盒模型（如 `agy`、非 BYOK `qoder`）及未配单价的未知模型按所属档位参考价折算并标记 `cost_accuracy: "estimated"`，写入 `events.jsonl` 并在 `cr stats`（文本与 `--json`）展示。**本次不引入任何费用或计费折算熔断逻辑**。
- **定量收益预估（`heavy = agy/carbon`，`light = claude/deepseek-chat`）**：
  - **`1x` 常规规模（`150 KiB`、`20` 文件）**：`light`（`8` 次调用含 `verification`）约 **`~185k` 未缓存 + `~90k` 缓存命中 + `~14k` 输出 = `$0.060`（`≈ ¥0.43`）**，墙钟 `~22～30s`；`heavy` 仅 `1～2` 次 `agy` 调用（`~34k～108k` Tokens，较 `965k` 基线省 **`88.8%～96.5%`** `agy` 配额）。
  - **`5.4x` 峰值规模（`805 KiB`、`78` 文件，对应本仓基于 `0fd065c` 的 `Spec 16–18` 变更，合入 `0fd065c..b018081`）**：`light`（`23` 次调用含 `verification`）约 **`~575k` 未缓存 + `~270k` 缓存命中 + `~42k` 输出 = `$0.186`（`≈ ¥1.35`**，改用 `deepseek-reasoner` 约 `$0.204` / `¥1.48`），墙钟 **`~55～75s`**；`heavy`（`3` 个 `architecture` 分片 + `2` 个主审归并片）约 **`~333k`** `agy` Tokens（较 `~4.9M` 基线省 **`93.2%`** `agy` 配额）。

## User Stories

1. 作为希望用低成本模型承担常规分片巡检的开发者，我希望只需在 `~/.cr/config.yaml` 配置 `models.light: { runner: claude, model: deepseek-chat }`（及 `runners.claude` 端点隔离），即可一键将 `spec`、`standards`、`correctness`、`simplification`、`security` 与 `verification` 全部切到 `claude + deepseek-chat`，而 `architecture` 保持 `models.heavy`，未显式锁定的 **Lead Reviewer** 按 Spec 21 决策粒度路由（高风险 heavy 决策走 `models.heavy`，例行 `fix` 核验走 `models.light`）。
2. 作为维护 `Arbiter >= Max(Source)` 安全底线的团队负责人，我希望当配置 `models.heavy` 时 **`architecture` 与未显式锁定的 `lead_reviewer` heavy 决策路由同步切换**，避免只升透镜不升仲裁器造成的倒挂；同时显式锁定 `lead_reviewer.{runner,model}` 时始终优先，且当我把某个高敏透镜（如 `security`）设 `tier: heavy` 或显式覆写 `runner`/`model` 时，能按清晰优先级覆盖默认档位。
3. 作为防止劣质配置静默降级的工程师，我希望当 `models.heavy`、`lead_reviewer`、`lenses.architecture` 或任意 `tier: heavy` 透镜解析到上下文窗口 **`< 64k`** 的模型（如 `gpt-3.5-turbo` 或 `custom-32k`）时，`cr` 在配置校验、`cr doctor` 与 `cr start` 启动子进程前直接报错退出 `exit 1`，明确指出角色名、模型名与 `< 64k` 窗口拒绝原因。
4. 作为不想折腾推理参数的开发者，我希望 `cr` 自动根据透镜职责下发推理强度（当前保守默认：`spec`/`standards`/`simplification`/`correctness`/`security`/`verification` 全部开启 `high`，`architecture`/反驳/终审开启 `high`，常规 Lead Reviewer 归并用 `medium`；后续再基于评测细化降档），且当我显式配置 `deepseek-reasoner` 等强制推理模型名时自动跳过 `--thinking disabled` 不触发服务端参数报错。
5. 作为把 `models.heavy` 切到 `128k` 窗口模型（如 `deepseek-reasoner`）的用户，我希望 `architecture` 的内联 Diff 与权威文档预算自动按 `128k` 档位下钳至 `96 KiB eff / 84 KiB` 分片（与前置熔断器 3 联动），绝不撞穿 `128k` 窗口报 `400`。
6. 作为日常在终端使用官方 Claude Code 的开发者，我希望 `cr` 支持独立的 `runners.claude`（`settings`、`api_key_env`、`env`、`bare`、`max_concurrency`），让无头评审既能以 `bare: true` 剥离日常 `CLAUDE.md`/Hooks/Plugins 底座税，又绝不会干扰我日常的 `~/.claude/settings.json`，且 `config.yaml` 中无需写入明文 API Key。
7. 作为注重仓库零写入安全边界的维护者，我希望 `claude` 在 `repo-read-only` 模式下硬锁 `Read,Grep,Glob` 并禁用 `Bash`/写工具/外部 MCP；在 `verification`（`ephemeral-worktree-exec`）模式下禁用进程内 `Write`/`Edit` 并通过 `--settings` 强制开启 `Bash` 子命令级 OS 内核沙箱（`failIfUnavailable: true`、禁外网放回环、写权限锁死 `/tmp/cr-verify-*`），若沙箱不可用则 Fail-Closed 优雅降级为 `verification_env_unavailable`。
8. 作为处理 `50+` 文件大改动重构的开发者，我希望每个 `<= 64 KiB` **Review Shard** 的 Diff 以“前缀对齐”顺序置前内联（同分片多透镜共享同一前缀吃满 `0.1x` Prefix Cache 并省掉必发的 Turn-1 `.patch` 读取往返），同时保留 `2` 轮只读工具预算强制查阅锁/控制流完整函数上下文与跨包调用方。
9. 作为执行大规模旧文件清理重构的开发者，我希望 `[D]` 整文件删除不再把几百 KB 死代码 `-` 行塞满 `64 KiB` 分片导致额外裂变，而是在内联区保留 `<= 2 KiB` 已删顶层符号声明骨架并在磁盘 `.shard.patch` 保留全文兜底，确保透镜仍能精准 `Grep` 悬空引用。
10. 作为关心真实账单而非虚胖逻辑 Token 的负责人，我希望 `cr` 通过 `modelUsage` 跨轮精准采集未缓存输入、缓存写入、缓存命中与输出 Token，并在 `cr stats`（文本与 `--json`）清晰展示各角色的 `UNCACHE_IN`、`CACHE_HIT`、`OUT_TOK`、`COST_USD` 与精度标记（`exact` 官方单价 vs `estimated` 订阅/Credits 估算价）。
11. 作为希望防止并发拉爆限流与本机内存的用户，我希望 `runners.claude.max_concurrency`（默认 `5`）按 Runner 独立限制并发子进程数，避免 `10` 路 `claude` 进程同时打向 DeepSeek 触发 `429` 或占满 `~2 GB` 内存。
12. 作为生态用户，我希望 `cr doctor --probe-runners`、`cr learn --runner claude`、`cr eval --runner claude`、`cr skill setup|remove`（维护 `~/.claude/skills/cr`）与外部透镜 `.claude/skills/<skill>/SKILL.md` 解析全部开箱可用，且 `cr doctor` 对 `runners.claude.env` 中的疑似明文密钥键名发出警告。

## Implementation Decisions

- **配置键树扩展与两级模型解析（`internal/config`、`internal/lens`、`internal/reviewer`）**：
  - 新增 `models: { heavy, light }`（每项含 `{ runner, model, pricing? }`，`pricing` 含 `{ input_per_1m, cache_read_per_1m, cache_write_per_1m, output_per_1m }`）。
  - 新增 `lenses.<id>.tier`（可选 `"heavy" | "light"`）与 `runners.claude`（`{ settings, api_key_env, env, bare, max_concurrency }`，`max_concurrency` 默认 `5`）。
  - **覆盖优先级**（由高到低）：
    1. 显式配置的角色/透镜 `runner` 或 `model`（如 `lead_reviewer.{runner,model}` 或 `lenses.<id>.{runner,model}`，或前端 `SKILL.md`/自定义 `lenses/*.md` 的 `runner`/`model`）；
    2. 显式配置的 `lenses.<id>.tier`（`"heavy" | "light"`）；
    3. `models.heavy`（默认管辖 `lenses.architecture`）或 `models.light`（默认管辖其余 `6` 路内置与未指定档位的自定义透镜）；未显式锁定 `lead_reviewer` 时按 Spec 21 决策粒度解析 `models.heavy` / `models.light`（Round 1 heavy 触发批与 Round 2..N 高风险复核强制 `models.heavy`，其余例行 `fix` 核验走 `models.light`；Round 1 纯 `light` 簇降档开关初值 `false`，即走 `models.heavy`）；
    4. 内置默认（`heavy = agy + gemini-4-carbon-high`，`light = agy + gemini-helium-high`）。
  - **规范名归一**：`internal/config` 与 `internal/runner` 的 `CanonicalName` 同步注册 `"claude"`（小写去空白），`ResolveBinary("claude")` 与 `NewByName("claude")` 对接 `ClaudeRunner`。

- **内置模型上下文窗口目录、`heavy < 64k` 硬拒与单向向下钳位**：
  - 实现纯函数 `ResolveModelContextWindow(runnerName, model string) int`（零配置键、零网络调用）：
    - 显式小窗口标识（`(?i)(?:^|[-_/:])(4|8|16|32)k(?:$|[-_/:.])`、`gpt-3.5*`、`gpt-4-0613`、`gpt-4-32k` 等）返回对应 `< 64k` 窗口（`4096..32768`）；
    - `(?i)(?:^|[-_/:])64k(?:$|[-_/:.])` 返回 `65536`（`64k`）；
    - `deepseek-*` 与未知私有自定义模型名保守兜底返回 `131072`（`128k`）；
    - `claude-*`、`gpt-4.1*`、`gpt-5*`、`o3*`、`o4*` 返回 `>= 200000`；`gemini-*` 返回 `1000000`。
  - **`heavy < 64k` Fail-Fast 硬不变量**：凡承担 `heavy` 职责的有效模型（`models.heavy`、`lead_reviewer`、`lenses.architecture`、以及任意 `tier: heavy` 透镜；native `command:` 透镜除外）若 `ResolveModelContextWindow(runner, model) < 65536`，在 `Config.Validate()`、`cr doctor`（`StatusError`）以及执行前预检（返回 `exit 1`）**立即拒跑**，报错文案必须明确包含角色名、模型名与识别到的 `< 64k` 窗口大小。
  - **单向向下内联钳位表**（绝不随 `1M` 窗口向上放大）：

    | 模型窗口档位 | `light` 分片内联上限 | `heavy`（`architecture`）内联 / 单分片 / 权威文档上限（eff / raw） |
    | :--- | :--- | :--- |
    | `>= 200k` | `64 KiB` | `160 / 240 KiB`、`140 / 210 KiB`、`32 / 48 KiB` |
    | `128k`（含 `deepseek-*` 与未知兜底） | `64 KiB` | `96 / 144 KiB`、`84 / 126 KiB`、`24 / 36 KiB` |
    | `64k` | `32 KiB`（`<= 32k` 的 `light` 下钳至 `16 KiB`） | `48 / 72 KiB`、`42 / 63 KiB`、`16 / 24 KiB` |
    | `< 64k` | `16 KiB` | **直接报错拒跑（`exit 1`）** |

  - `arch_shards.go` 的拓扑切分上限与 `circuit_breaker.go` 的分片上限熔断器 3（`checkArchShardCapBreaker`）必须共用同一 `archInlineCapsForModel(model)` 函数，避免出现“按 `84 KiB` 切了 `3` 片却被旧 `140 KiB` 常量误熔断”的二阶失配。

- **内部职责推理等级自动调度（`protocol.ReasoningEffort`，零配置旋钮）**：
  - 在 `protocol.RunRequest` 新增内部字段 `Effort ReasoningEffort`（`"" | "none" | "medium" | "high"`，**不暴露至 `config.yaml` 与 CLI**）：
    - `light` 内置透镜（`spec`、`standards`、`simplification`、`correctness`、`security`、`verification`）→ `EffortHigh`（当前保守默认：先全部统一开启 high，后续再基于评测优化降档）；
    - `heavy` 归并/常规核验（Round 1 `lead_reviewer`、无 `rebut` 且非 `final_check` 的 Round 2..N）→ `EffortMedium`；
    - `heavy` 证伪/对抗终审（`architecture`、含 `action: "rebut"` 的 Round 2..N、`IsFinalCheck`）→ `EffortHigh`；
    - 未列出的自定义透镜 → `EffortMedium`。
  - 各 `Runner` 翻译规则：
    - **`claude`**：`EffortNone` → `--thinking disabled`（若 `model` 含 `reasoner` 则自动省略防服务端参数报错）；`EffortMedium` → `--thinking enabled --effort medium`；`EffortHigh` → `--thinking enabled --effort high`。
    - **`agy`**：`EffortNone` → `--effort none`；`EffortMedium` → `--effort medium`（当模型名未自带 `-medium`/`-high` 后缀或显式一致时传入）；`EffortHigh` → `--effort high`。
    - **`codex`**：`EffortNone` → `-c model_reasoning_effort="low"`；`EffortMedium` → `-c model_reasoning_effort="medium"`；`EffortHigh` → `-c model_reasoning_effort="high"`。
    - **`qoder`**：无独立开关，内部无感忽略。

- **`ClaudeRunner` 无头执行与隔离沙箱契约（`internal/runner` 的 `claude` 适配）**：
  - **基础参数（绝不使用 `-w` 与 `-m`）**：通过 `execSpec.Dir = req.WorkDir` 设定工作目录；固定传入 `--strict-mcp-config`、`--disable-slash-commands`、`--no-chrome`、`--permission-prompts none`、`--output-format json`、`-p`；模型通过 `--model <model>` 传递；完整 Prompt（前导 `/` 加 `"Prompt:\n"` 防护）`100%` 经 `stdin` 传递。
  - **并发限流**：当 `runners.claude.max_concurrency > 0`（默认 `5`）时，在 `ClaudeRunner` 内通过带缓冲信号量限制并发子进程数。
  - **端点与密钥隔离（`runners.claude`）**：支持加载 `settings`（展开 `~/`）；若配置 `api_key_env`，运行期从宿主机环境变量 `os.Getenv(api_key_env)` 读取并注入子进程 `ANTHROPIC_AUTH_TOKEN`（绝不写入日志或报错信息）；叠加 `env` 键值（`cr doctor` 对匹配 `(?i)(key|token|secret|password)` 的键名发出 `StatusWarn` 提醒改用 `api_key_env`）；`bare: true` 时附加 `--bare`。
  - **双沙箱模式硬锁**：
    1. **`repo-read-only`**：附加 `--permission-mode dontAsk --tools Read,Grep,Glob --allowed-tools Read,Grep,Glob --disallowed-tools Write,Edit,MultiEdit,NotebookEdit,Bash,Agent,TodoWrite,WebFetch,WebSearch` 及全部 `--add-dir <ReadOnlyDirs>`。
    2. **`ephemeral-worktree-exec`（`verification` 隔离执行）**：附加 `--permission-mode dontAsk --tools Read,Grep,Glob,Bash --allowed-tools Read,Grep,Glob,Bash --disallowed-tools Write,Edit,MultiEdit,NotebookEdit,Agent,TodoWrite,WebFetch,WebSearch`（禁止进程内直接写文件），并合并生成 `0600` 权限临时 `--settings` 文件（执行完毕 `defer` 删除），强制注入：
       ```json
       {
         "sandbox": {
           "enabled": true,
           "failIfUnavailable": true,
           "autoAllowBashIfSandboxed": true,
           "allowUnsandboxedCommands": false,
           "filesystem": { "allowWrite": ["<WorkDir>"], "denyWrite": ["<ReadOnlyDirs...>"] },
           "network": { "allowedDomains": [], "allowLocalBinding": true }
         }
       }
       ```
       若输出/错误表明内核沙箱启动失败（如 `sandbox` unavailable），映射为包装 `ErrSandboxUnavailable` 的错误（由 `verify.Executor` 降级为 `verification_env_unavailable`）。
  - **会话与结构化输出**：`Ephemeral && ResumeToken == ""` 时附加 `--no-session-persistence`（且返回空 `ResumeToken`）；`ResumeToken != ""` 先经 `^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$` 校验再传 `--resume <token>`；`JSONSchema != ""` 时传入 `--json-schema <schema>` 并保留 `[JSON_SCHEMA_CONTRACT]` + `cleanJSONPayload` 兜底；`is_error: true` 即使退出码 `0` 也返回错误；非零退出且 `stderr` 为空时从 `stdout` 提取单行脱敏根因。
  - **外部技能兼容**：`lens.ResolveAll` 按 `.agents/skills` → `.claude/skills` → `.qoder/skills` → `~/.agents/skills` → `~/.claude/skills` → `~/.qoder/skills` 顺序解析（`~/.claude/skills/cr` 已由 `internal/skill` 管理）。

- **前缀对齐 `<cr_inline_shard_diff>` 与 `[D]` 已删文件骨架**：
  - 调整 `BuildLensPrompt`（非 `architecture` 常规分片透镜）：`<cr_context>` 顶部先输出跨透镜共享块——`base_ref`、`snapshot_patch_path`、共用只读约束、`<cr_shard_scope>`、`<cr_diff_manifest>` 与 `<cr_inline_shard_diff>`——随后再输出 `lens_id`、`axis_focus`、`asset_dirs`、透镜专属工具预算、`<cr_knowledge_pack>` 与 `<cr_lens_instructions>`。
  - 仅当分片有效字节 `<= inlineCapForModel(lens.Model)` 时注入 `<cr_inline_shard_diff complete="true">`；排除 `T2A` Lockfile 正文；对于 `[D]`（`deleted file mode`）整文件删除：磁盘 `.shard.patch` 保持完整补丁，装箱计重使用 `min(effBytes, 2048)`，内联区仅输出 `<= 2 KiB` 的语言无关顶层声明骨架（匹配 `func` / `type` / `class` / `def` / `interface` / `struct` / `enum` / `export` / `const` / `CREATE TABLE` 等声明行并附补丁行号范围）。
  - 已完整内联的常规分片透镜工具预算收紧为 **`2` 轮**（第 `3` 轮强制输出自由 Markdown），并写明强制规则：锁/资源/控制流超出 `±3` 行可见范围时必须 `Read` 完整函数，导出签名/结构体/错误契约/`[D]` 符号变更时必须 `Grep` 调用方。

- **四桶累计 Token 解析与 `exact` / `estimated` 端到端成本遥测（不做熔断）**：
  - `ClaudeRunner` 汇总 JSON `modelUsage` 映射内各模型条目（逐项求和 `inputTokens`、`cacheCreationInputTokens`、`cacheReadInputTokens`、`outputTokens`），并与顶层 `usage` 做**逐分量 `max`** 兜底；统一写入 `protocol.TokenUsage`：
    - `UncachedInputTokens`、`CacheWriteTokens`、`CachedInputTokens`、`OutputTokens`；
    - `InputTokens = UncachedInputTokens + CacheWriteTokens + CachedInputTokens`（保证跨 Runner 口径一致）；
    - `NumTurns`、`CostUSD`、`CostAccuracy`（`"exact"` | `"estimated"`）。
  - 内置单价模块（`internal/pricing`）：
    - 公开 API 前缀表（`deepseek-chat` / `deepseek-reasoner` `$0.28 / $0.028 / $0.42` 每 `1M`，`claude-*`、`gpt-*` / `o3*` 对应官方公开单价）→ `exact`（若用户配了 `models.{heavy,light}.pricing` 则以用户配置优先并标 `exact`）；
    - 订阅/Credits 后端（`agy`、未命中公开 API 单价表的 `qoder` 非 BYOK）及未知模型名 → 回退到所属档位参考价（`heavy`: `$2.50 / $0.25 / $12.50` 每 `1M`；`light`: `$0.50 / $0.05 / $2.50` 每 `1M`），标 `estimated`。
  - 透传至 `events.jsonl`（`runner_invocation` 新增 `uncached_input_tokens`、`cache_write_tokens`、`cached_tokens`、`num_turns`、`cost_usd`、`cost_accuracy`）与 `cr stats`（文本表新增 `CACHE_TOK`、`COST($)`，JSON 新增 `latency.total_cost_usd`、`latency.exact_cost_usd`、`latency.estimated_cost_usd` 与 `by_role[]` 对应字段）。
  - **明确不做**：不新增 `session.max_cost_usd` 或计费加权 Token 熔断器（既有 `session.max_input_tokens` 保持默认 `0` 不变）。

## Testing Decisions

- **好测试的核心判准**：`100%` 离线、零真实 API/登录依赖、零网络，统一在最高层外部接缝（`TestHelperProcess` 伪 CLI 子进程边界 + `cli.Execute` 端到端临时 Git 仓库接缝）断言外部可观测行为（`argv`、`stdin` 哈希/字节、临时 `--settings` 内容、进程组孙进程回收、退出码、`cr stats --json` 与被审仓库零写入）。
- **核心验证矩阵（5 组纵切测试）**：
  1. **`ClaudeRunner` 子进程契约与双沙箱测试**：断言无 `-w`/`-m`、有 `--model`/`--strict-mcp-config`/`--disable-slash-commands`/`--no-chrome`/`--permission-mode dontAsk`/`--permission-prompts none`、`cmd.Dir == req.WorkDir`、前导 `/` 与 `> 512 KiB` Prompt 走 `stdin`；验证 `runners.claude.{settings,api_key_env,env,bare,max_concurrency}`（含密钥不泄露至报错与并发信号量上限）；验证 `repo-read-only` 禁 `Bash`/写工具；验证 `ephemeral-worktree-exec` 传入含 `failIfUnavailable: true`、`allowUnsandboxedCommands: false`、`allowWrite: [WorkDir]`、`allowedDomains: []`、`allowLocalBinding: true` 的 `0600` 临时 `--settings`（并在退出后删除）且禁用 `Write`/`Edit`，沙箱启动失败映射为 `ErrSandboxUnavailable` -> `verification_env_unavailable`；验证 `--thinking disabled` 在 `deepseek-reasoner` 下自动跳过。
  2. **`modelUsage` 四桶累计解析与 `cr stats` 端到端成本遥测**：构造顶层 `usage` 仅含末轮（`4k`）而 `modelUsage` 含多轮累计（`26k` 未缓存 + `48k` 缓存命中 + `2k` 缓存写 + `1.2k` 输出）的伪 `claude` JSON 响应，断言 `ClaudeRunner` 汇总为 `InputTokens = 76k`、`CachedInputTokens = 48k`、`CostUSD` 精确对齐 `deepseek-chat` 单价（`exact`），而 `agy`/`qoder` 默认走档位参考价（`estimated`）；断言 `cr stats --json` 与文本输出准确聚合 `exact_cost_usd`、`estimated_cost_usd`、`total_cost_usd` 与缓存命中数。
  3. **`models: { heavy, light }` 路由优先级、`heavy < 64k` Fail-Fast 硬拒与向下窗口钳位**：表驱动覆盖 `explicit > tier > models.{heavy,light} > built-in defaults`（未显式锁定 `lead_reviewer` 时按 Spec 21 决策粒度解析 `models.heavy` / `models.light`）；断言 `models.heavy` / `lead_reviewer` / `lenses.architecture` / `tier: heavy` 解析到 `32k` 或 `gpt-3.5-turbo` 时，`Config.Validate()`、`cr doctor` 与 `cr start` 均硬拒报错（`exit 1`）；断言 `128k` `heavy` 模型将 `architecture` 内联与分片上限同步下钳至 `96 KiB / 84 KiB` 且不误触发前置熔断器 3。
  4. **前缀对齐分片内联与 `[D]` 顶层声明骨架**：在 `Wave Sweep` 多透镜同分片场景断言 `standards`、`correctness`、`simplification` 生成的 Prompt 在 `lens_id` **之前**的共享分片字节前缀 `100%` 逐字节相等（`strings.HasPrefix`）；构造含 `300 KiB` `[D]` 整文件删除的变更，断言不裂变出多余代码分片、内联区保留 `<= 2 KiB` 已删顶层符号声明（如 `func DeletedEntry`）、磁盘 `.shard.patch` 保留全文且超 `64 KiB` 分片回退 `complete="false"`。
  5. **全子命令协同**：驱动 `cr doctor --probe-runners --json`（验证 `runner:claude`、`runner_probe:claude` 与 `runners.claude.env` 明文密钥键警告）、`cr learn --runner claude`、`cr eval --runner claude` 与 `.claude/skills/<name>/SKILL.md` 透镜加载。
- **既有测试先例（Prior Art）**：复用 `internal/runner/qoder.go` 配套的 `TestHelperProcess` 伪可执行脚本框架、`internal/cli/cmd_qoder_test.go`、`internal/cli/cmd_wave_sweep_test.go`、`internal/cli/cmd_stats_test.go` 与 `internal/doctor/doctor_test.go`。

## Out of Scope

- **端到端费用或计费折算加权 Token 熔断器（`session.max_cost_usd` 等）**：按本次收敛决策从简不做，仅保留可观测遥测展示与既有可选 `session.max_input_tokens`（默认 `0`）。
- **向用户暴露推理等级、上下文窗口大小或内联阈值配置项**：全部收口为内部表驱动逻辑，保持 `config.yaml` 极简。
- **绕过 `claude` CLI 直连 DeepSeek/Anthropic HTTP API**：严守 [ADR-0005](../../adr/0005-agent-cli-runners-over-direct-llm-sdks.md) 仅封装本机无头 CLI 的架构约束。
- **修改 `docs/agents/architecture-falsification.md` 或 `.golangci.yml`**。

## Further Notes

- 实施本规格建议通过 `/tdd` 按垂直切片推进（1. `internal/pricing` + 窗口目录 + `config.go` `models.{heavy,light}` 与 `heavy < 64k` 硬拒；2. `ClaudeRunner` + `runners.claude` + 双沙箱；3. 内部 `ReasoningEffort` 翻译 + 窗口下钳联动熔断器 3；4. 前缀对齐分片内联 + `[D]` 声明骨架；5. 四桶成本遥测 + `cr stats` + `doctor`/`learn`/`eval` + 外部 `.claude/skills`）。
- 关联文档：[ADR-0010](../../adr/0010-heavy-light-model-tiers-and-prefix-aligned-shard-inlining.md)、[ADR-0009](../../adr/0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md)、[ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)、[ADR-0005](../../adr/0005-agent-cli-runners-over-direct-llm-sdks.md)、[architecture-blueprint.md](../../architecture-blueprint.md) 与 [protocol-and-config-schema.md](../../protocol-and-config-schema.md)。

## 自证伪回执

- **[P1 概念与边界]**：采用 `heavy`/`light` 替代含贬义误导的 `strong`/`weak`，零暴露 `effort`/`context_window`/`inline_max_bytes` 配置项，并从简排除费用熔断；通过 `models.heavy` 管辖 `architecture` 与 `lead_reviewer` 的 heavy 决策，并将 `Arbiter >= Max(Source)` 细化至决策粒度（Spec 21）。
- **[P2 不变量与状态演进]**：① 封堵 `claude` `-w`（建 worktree）/ `-m` / `dont_ask` 参数误用与 `--bare` 吞没 `~/.claude/settings.json` 鉴权失败；② 封堵顶层 `usage` 末轮漏算与非官方模型 `markUnknownModelCost` `$0` 盲区；③ 封堵 `128k` `heavy` 模型下 `132.8k > 128k` 爆窗与 `< 64k` 小窗模型承担 `heavy` 职责；④ 封堵原 `lens_id` 置顶打断跨透镜 Prefix Cache 与 `[D]` 全剥离引发的工作区 `ENOENT` 盲区；⑤ `arch_shards.go` 与熔断器 3 共用同一窗口钳位函数。
- **[P3 规模算账与最坏退化]**：`1x`（`150 KiB`）`light`（`8` 次 `claude + deepseek-chat`）约 `$0.060`（`¥0.43`）、`heavy` `agy` 省 **`88.8%～96.5%`**；`5.4x`（`805 KiB`、`78` 文件）`light`（`23` 次调用）约 `$0.186`（`¥1.35`）、墙钟 `~55～75s`、`heavy` `agy` 较 `~4.9M` 省 **`93.2%`**；`runners.claude.max_concurrency: 5` 限制 Node/Bun 峰值 RSS 与突发 `429`。
- **[P4 故障隔离与可诊断性]**：`verification` 禁用进程内 `Write`/`Edit` 并由 `claude` 内置 `sandbox`（`failIfUnavailable: true`、`allowUnsandboxedCommands: false`）硬锁 `/tmp/cr-verify-*` 与禁外网放回环，不可用时降级 `verification_env_unavailable`；`api_key_env` 避免明文密钥落盘，`cr doctor` 主动警告 `env` 中疑似密钥键名；`exact`/`estimated` 双态标记避免订阅制估算价冒充精确账单。
- **已免疫显式权衡（Fixed Point）**：拒绝为 `heavy` 接受 `< 64k` 模型、拒绝在无 `cost` 熔断前提下增加加权 Token 复杂公式、拒绝因追求极致低价而关闭 `correctness`/`security`/`verification` 推理（每场仅省 `$0.0022～$0.0057`），换取配置极简、可预测的质量底线与真实端到端成本可见性。
