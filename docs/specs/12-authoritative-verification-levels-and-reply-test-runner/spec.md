# 12: 评审权威分级 `verification_level` 与 `cr reply` 临时沙箱实证测试预跑器

**Status:** ready-for-agent

## Problem Statement

当前 `cr` 对修复验证与回归测试仍存在三处系统性漏洞：

1. **职责倒置，Author Agent 被迫自行猜是否补测试**：`Finding` 仅暴露布尔字段 `requires_verification`，未区分“只需跑通既有检查”与“必须新增回归测试”；`cr guide` 把 T1/T2/T3 判定推给 **Author Agent** 自行决定，导致跳过 `cr guide` 或偏保守的外部智能体漏补回归测试或盲写琐碎测试。
2. **修 Bug 只跑旧测试也能过关的逻辑后门**：被评审新抓出的 Bug 在未修改的旧测试套件上原本就是 `PASS` 的；但当前 `schema.go` 的 `ANTI-TRIVIAL RULES` 误写了 “existing tests or command output already prove the fix”，叠加前置门禁只查 `verification.command` / `output_summary` 非空，使“修 Bug 一行测试不补、只贴旧测试 PASS”得以放行。
3. **Round 2..N（`cr reply`）未亲自运行测试**：Round 1 会在 `/tmp/cr-verify-*` 物化快照并运行实证 `verification` 透镜，但 Round 2..N 仅以 `repo-read-only` 调用 `Lead Reviewer`，实质采信 **Author Agent** 自报的 `verification.output_summary`，违背 `principle-prove-it-works` 反代理原则。

## Solution

将“要不要补回归测试、测试是否真实通过且覆盖 Bug、是否琐碎”的决策权与执行验证权完全收归评审引擎（`cr`），同时保持 **零额外 LLM 调用** 与 **`ADR-0008` 100% 被审仓库物理零写入**：

- **权威枚举 `verification_level`（向下兼容 `requires_verification`）**：在 `Finding`、`LeadNewFinding`、`LeadDeltaFinding` 上引入单枚举 `verification_level`：
  - `"none"`：免执行验证（文档、注释、死代码删除、纯机械重构）。
  - `"existing_checks"`：运行既有测试/Lint/编译检查通过即可，**无需新增测试**（既有红灯修复、Lint/编译/配置接线校验）。
  - `"new_regression_test"`：**必须新增或扩展覆盖原 Bug 触发路径的回归测试并实跑通过**（所有被既有测试漏掉的真实逻辑、边界、状态机、并发、安全、故障恢复 Bug 及核心行为漏实现）。
  - 统一由 `protocol.NormalizeVerification` 强约束派生 `requires_verification = (verification_level != "none")`；兼容旧版 `session.json` 或缺失枚举的载荷（`requires_verification: true` → `"existing_checks"`，`false` → `"none"`）。
- **`cr reply` 确定性两层窄范围实证测试预跑器（`0` 额外 LLM 往返）**：
  - `Lead Reviewer` Round 2 维持 `repo-read-only`（保留 `ResumeToken` 连续性与严格 JSON 输出）；
  - 在调 `Lead Reviewer` 前，当未开启 `--no-exec-verify`、配置中 `verification` 透镜启用且本轮存在 `verification_level != "none"` 的符合条件 `action: "fix"` 响应（或 `IsFinalCheck`）时，`internal/verify` 将最新 `TreeSHA` 物化至 `/tmp/cr-verify-*`（隔离 `HOME`/`TMPDIR`/`XDG_CACHE_HOME`/`GOCACHE` 至 `<tmpDir>/.cr-*`、`CI=1`、无外网、`procgroup` 进程组清理，复用 `verification.timeout` 默认 `300s`，绝不执行未授信的 `ReplyPayload` shell 字符串）：
    - 若配置了 `verification.test_cmd`，执行该显式命令；
    - 否则执行两层窄范围命令：**Layer 1 (`changed_tests`)**（对 Go 改动 `*_test.go` 用 `go/parser` 做函数行区间相交，精准识别新增 `func TestXxx` 与并入既有表驱动 `func TestYyy` 的新用例；并支持 Python/Rust 改动测试）与 **Layer 2 (`impacted_packages`)**（仅跑受影响包，绝不默认全仓 `go test ./...`）。
  - 按 `--- FAIL:` 区块识别沙箱/基础设施错误（`operation not permitted`、`network is unreachable`、`no route to host`、`can't assign requested address`、Docker daemon 离线、DNS 解析失败及对应 errno `1|49|51|101|113`；刻意排除泛化的 `permission denied`/`read-only file system`/`connection refused`/`os error 61` 以免掩盖真实失败）归类为 `env_unavailable`，避免环境限制误杀正确修复或掩盖同包真实逻辑失败。
  - 将受控 `<= 16 KiB` UTF-8 安全实测输出渲染为 `<cr_empirical_test_run>` 注入 `Lead Reviewer` Round 2 Prompt。
- **后置确定性钳制 + 多轮 `opened_round` 连续性**：
  - 记录 `Finding.opened_round`；计算 `FindingTestTouched[findingID]` 覆盖 **`RoundTreeSHAs[opened_round-1] .. curTreeSHA` 累计 Diff**（因此第 2 轮补了测试被判 `partial`、第 3 轮仅修生产代码时，依然能识别并执行第 2 轮补的测试）。
  - 不在 `applyPreflightGates` 提前拦截缺测试修复（以免跳过 `Lead Reviewer` 漏掉 `delta_new_findings` 回归）；改为在 `Lead Reviewer` 返回后做两道确定性钳制（`fixed` → `partial`）：
    - **Clamp A（`missing_regression_test`）**：`action == "fix"`、`verification_level == "new_regression_test"`、`!FindingTestTouched[f.ID]` 且 `unverified_reason` 为空。
    - **Clamp B（`empirical_test_failed`）**：`action == "fix"`、`verification_level != "none"` 且 `replyVerify.HardFailure == true`（排除 `env_unavailable`）。
- **单向防摇摆规则**：`Lead Reviewer` Round 2 中，对于 `"new_regression_test"` 项，只要测试真实覆盖了原 Bug 触发条件且在 `<cr_empirical_test_run>` 中实跑通过，必须放行 `fixed`，不得因测试组织形式/命名挑剔而扣留 `partial`；对 `"existing_checks"` / `"none"` 项严禁索要新增测试。

## User Stories

1. 作为 **Author Agent**，我希望每条 **Finding** 直接标明 `verification_level`（`"none"` / `"existing_checks"` / `"new_regression_test"`），不再自行猜测要不要写新测试。
2. 作为仓库维护者，我希望任何修 Bug 不补回归测试（仅重跑旧测试贴 `PASS`）或伪造 `output_summary: "PASS"` 的提交，都会在 `cr reply` 阶段被真实沙箱实跑与后置门禁确定性拦截为 `partial`（`exit 10`）。
3. 作为人类开发者，我希望常规 `cr reply` 仅增加几秒确定性测试耗时（零额外 LLM 轮次），不会因为禁网沙箱阻断同包无关测试（如回环端口测试）或测试风格争执而陷入死循环。

## Implementation Decisions

- **枚举与兼容策略**：`protocol.VerificationLevel` 三值 `"none" | "existing_checks" | "new_regression_test"`，附 `Valid() bool` 与 `NormalizeVerification(level VerificationLevel, legacyRequires bool) (VerificationLevel, bool)`；`store.Load` 自动回填历史 `session.json`。
- **零仓库写入与 AST 门禁安全**：所有 `/tmp/cr-verify-*` 物化、临时文件写入、环境隔离与子进程运行全部收敛于 `internal/verify/reply_runner.go`，保证 `TestZeroRepoWriteASTGate` 全绿；宿主环境探测支持 Seatbelt 时以 `/usr/bin/sandbox-exec` 强制禁网且仅允许写入 `<tmpDir>` 与 `/dev`；若已在外部 Seatbelt 沙箱中嵌套或处于非 macOS 平台，自动回退并解除指向原仓库依赖目录（`node_modules`/`.venv`/`venv`/`vendor`）的符号链接，且所有缓存（`GOCACHE`/`HOME`/`TMPDIR`/`PYTHONPYCACHEPREFIX`/`CARGO_TARGET_DIR`/`NPM_CONFIG_CACHE`）严格收口于 `<tmpDir>` 内，严禁写入 `<repoRoot>` 或宿主目录。
- **CGO 自适应**：仅在父进程未强制 `CGO_ENABLED=0` 且确需时才考虑 `-race`；避免在 `CGO_ENABLED=0` 下触发 `go: -race requires cgo` 编译错误。
- **遥测与告警**：新增 `GuardrailMissingRegressionTest = "missing_regression_test"` 与 `GuardrailEmpiricalTestFailed = "empirical_test_failed"`；沙箱实跑记录 `runner_invocation`（`role: "verification_reply"`），若降级为 `env_unavailable` 则追加 `WarningVerificationEnvUnavailable`。

## Testing Decisions

- **`internal/protocol/protocol_test.go`**：表驱动验证 `VerificationLevel.Valid()` 与 `NormalizeVerification`（含旧版兼容回填与非法值归一化）。
- **`internal/verify/verify_test.go`**：验证 `DiffTouchesTests`（Go/TS/Python/Rust 内联 `#[test]`）与 `Executor.RunReplyVerification`（`go/parser` 命中既有表驱动 `func TestXxx` 新增子用例、绿灯 vs 红灯、`env_unavailable` 权限错误分级、真实工作区零写入）。
- **`internal/reviewer/override_test.go`**：验证 Round 1 / Round 2 Prompt 含 `verification_level` 契约、单向防摇摆规则及 `<cr_empirical_test_run>` 块渲染。
- **`internal/cli/cmd_reply_test.go`**：顶层 `cli.Execute` 端到端验证——(a) `"new_regression_test"` 缺测试修复被后置钳制为 `partial`（`exit 10`）且不跳过 `delta_new_findings`；(b) 伪造 `output_summary: "PASS"` 但实际测试失败被 `/tmp/cr-verify-*` 捕获并钳制为 `partial`；(c) 第 2 轮补测试（`partial`）+ 第 3 轮仅修生产代码，凭借 `opened_round` 跨轮识别并实跑第 2 轮测试收敛至 `APPROVED`（`exit 0`）。

## Out of Scope

- 在 `cr reply` 额外串行拉起第二轮大模型 `verification` 透镜（会使单轮 reply 耗时从 `~55s` 暴涨至 `~164s`）。
- 跨 Git 树机械拆补丁将“新测试”回贴到“旧生产代码”编译验证（易因新增字段/方法引发编译假红灯，反事实断言有效性交由 `Lead Reviewer` 语义核查）。
- 为 `verification_level` 新增硬编码的 `45s` 短超时魔数（直接复用 `verification.timeout` 默认 `300s`）。

## Further Notes

- 同步更新 [CODING_STANDARDS.md](../../../CODING_STANDARDS.md) §4 与 [docs/protocol-and-config-schema.md](../../protocol-and-config-schema.md)。
- 将内置 `DefaultConcurrency` 由 `4` 调整为 `7`，与内置 7 路 **Review Lens** 数量对齐（常规及敏感路径全激活均可单波并发执行），同步更新 [docs/protocol-and-config-schema.md](../../protocol-and-config-schema.md) 与 [README.md](../../../README.md)。

## Design Self-Grilling Receipt（四平面自证伪回执）

- **[P1 概念与边界]**：废弃易混淆的 `"command"` 名称，收敛为单枚举 `verification_level`（`"none" | "existing_checks" | "new_regression_test"`）并由 `NormalizeVerification` 单一函数强约束派生 `requires_verification`，消除非法组合；把防琐碎与验证决策权收归评审引擎。
- **[P2 不变量与状态演进]**：封堵 3 处逃逸——① 若在 `applyPreflightGates` 拦截缺测试修复会跳过 `Lead Reviewer` 并漏掉 `delta_new_findings` 回归，改为后置确定性钳制；② 新增 `opened_round` 追踪累计 Diff，封堵第 2 轮补测试、第 3 轮只改生产代码时的误拦；③ 使用 `go/parser` AST 行区间相交识别既有表驱动测试函数内的新增子用例。
- **[P3 规模算账与最坏退化]**：取消每轮额外大模型 `verification` 透镜调用（`+109s`），改为确定性 `/tmp/cr-verify-*` 窄范围两层实跑（`+2~10s`，`0` 额外 LLM 成本）；废弃拍脑袋 `45s` 超时，直接复用 `verification.timeout`（默认 `300s`）；`<cr_empirical_test_run>` 硬限 `<= 16 KiB` UTF-8 安全输出。
- **[P4 故障隔离与可诊断性]**：Layer 1（改动测试）与 Layer 2（受影响包）分开运行并按 `--- FAIL:` 区块识别 `env_unavailable`，防止禁网沙箱阻断回环端口旧测试（如 `cmd_upgrade_test.go`）造成死锁，同时不掩盖同包真实逻辑断言失败；`TestZeroRepoWriteASTGate` 保证零仓库写入。
- **已免疫显式权衡（Fixed Point）**：反事实有效性（回退修复代码新测试是否必挂）交由 `Lead Reviewer` 语义核查而非脆弱的跨树机械拆补丁；无法单测的系统边界允许填写客观 `unverified_reason` 经 `Lead Reviewer` 与 `stalled_fix_limit` 安全收敛。
