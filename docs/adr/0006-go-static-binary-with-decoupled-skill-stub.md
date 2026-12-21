# 采用最新稳定版 Go 纯静态二进制配合版本解耦的双向 Stub Skill 分发

`cr` 会被运行在不同语言技术栈业务仓库中的编码智能体高频调用，同时需要兼顾原生二进制分发与 AI Skill 生态安装体验。我们决定采用最新稳定版 Go（`go 1.27`，`CGO_ENABLED=0`）构建零运行时依赖的单静态二进制，通过 GitHub Releases、安装脚本、Homebrew 与 npm 平台二进制壳包多渠道分发；同时由 `cr skill setup` 安装与版本解耦的极薄 Stub `SKILL.md`（实际工作流指引由 `cr guide` 动态输出），并在仓库保留标准 `skills/cr/` 目录兼容 `npx skills` 生态。

## Considered Options

- **Node.js / Python 脚本分发**：被审业务仓库自身的 Node 版本或 Python 虚拟环境极易与评审工具运行环境发生冲突。
- **在 `SKILL.md` 中硬编码完整 CLI 参数与协议细节**：每次升级 `cr` 二进制都会导致已安装的静态 `SKILL.md` 过期失步。
