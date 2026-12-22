# 对被审仓库严格物理零写入，全部状态收口至 `~/.cr/` 并以代码级边界硬锁

为使 `cr` 成为任意业务仓库均可零痕迹安全接入的纯粹评审引擎，同时避免运行态文件受 `git clean -fdx` 误删或形成隐形规则源，我们决定确立**被审仓库物理零写入不变量（100% Zero-Write Repository Invariant）**：`cr` 严禁在被审业务仓库及其 `.git/` 目录内创建、修改或删除任何文件或目录（**不再在业务仓库内创建 `.review/`，也不改动 `.gitignore`、`.git/info/exclude`、规范文档或 Linter 配置**）。`cr` 的全部默认配置、全局自定义透镜、资产解压缓存、仓库级学习草稿、本地临时判例缓冲、双流遥测与多 `git worktree` 会话态统一收口至用户主目录下的单一根路径 **`~/.cr/`**（支持 `CR_HOME` 整体重定向）；若用户希望将配置文件纳入仓库或其他位置管理，通过全局标志 **`cr --config <path>`**（或 `CR_CONFIG`）显式加载。为从代码层面根除越界写盘风险，仓外状态写入统一经由基于 Go 1.27 标准库 `*os.Root`（`os.OpenRoot`）封装的 `internal/statefs` 句柄完成，并辅以 `go/ast` 架构单测禁止面向仓库的业务包直接调用裸 `os` 写删 API、只读子进程沙箱及 E2E 工作区字节哈希校验。同时，正式 Git 追踪的工程文档（`GLOSSARY.md`、`CODING_STANDARDS.md`、`docs/adr/`）与确定性自动检查（Linter/单测）成为 **Author Agent** 编码时唯一依据的真相源；本地 `~/.cr/repos/<repo-slug>-<hash8>/precedents/` 中已确认的 **Precedent** 定位为评审期临时缓冲池，只要非空，`cr start` / `cr reply` / `cr status` 即发出非阻塞 `unpromoted_precedents` 告警，引导 **Author Agent** 或人类将其固化进正式文档或 Linter 后通过 `cr learn rm` 清理。

## Considered Options

- **在业务仓库内维护 `<repo>/.review/`（原 `ADR-0003` 的存储方案）**：虽利于随仓库共享配置与判例，但打破了对仓库零写入的纯粹性，不仅 `cr` 快照需特判排除 `.review/`、易遭 `git clean -fdx` 清空本地统计与会话，还会诱发“藏在本地工具目录里的第二套隐形规则”。
- **按 XDG 规范拆分为 `~/.config/cr`、`~/.local/share/cr` 与 `~/.cache/cr` 三目录**：在 Linux 桌面生态下更标准，但要求用户记忆与清理三个深层路径，且测试隔离需分别覆盖多个环境变量；采用单一 `~/.cr/` 与 `CR_HOME` 整体重定向（兼容与 `~/.claude/`、`~/.codex/`、`~/.gemini/` 一致的单目录心智，有 XDG 需求的用户可通过 `CR_HOME="$HOME/.local/share/cr"` 一键迁走）更简洁直观。
- **允许 `cr` 自动原地改写 `CODING_STANDARDS.md`、`docs/adr/` 或 `.golangci.yml`**：极易破坏未暂存修改、制造合并冲突或引入触发红灯的半成品规则，违背“`cr` 只读诊断、**Author Agent** 负责修改验证”的职责分离原则。
