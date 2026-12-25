# 09: 全渠道跨平台静态分发、校验自升级（cr upgrade）与开源门面文档

**Status:** ready-for-agent

## Problem Statement

目前 `cr` 仅支持开发者在本机通过 `go install ./cmd/cr` 从源码编译安装，且 `cli.Version` 硬编码为 `"0.1.0-dev"` 无法注入构建元数据，缺少以下对外发布闭环：
1. **无 CI 质量门禁与自动化跨平台发版**：缺乏 `.github/workflows/ci.yml` 自动执行 Lint-First 门禁，以及单 Tag 自动产出 `darwin`/`linux`/`windows` 全平台 `CGO_ENABLED=0` 静态二进制、SHA-256 校验和与 Homebrew / npm 薄壳包的 GoReleaser 流水线。
2. **非 Go 用户安装与升级门槛高**：缺少零 Go 依赖的一键安装脚本（`scripts/install.sh`）以及内置 SHA-256 校验与原子替换的 `cr upgrade` 自更新命令。
3. **缺少开源仓库入口文档**：项目根目录尚未提供 `README.md`，新用户无法在 1 分钟内了解 `cr` 定位、架构、安装方法、零写仓 `~/.cr/` 布局、`--config` / `cr learn` 工作流与内置 6 路 SOTA **Review Lens** 许可清单。

## Solution

落地 [ADR-0006](../../adr/0006-go-static-binary-with-decoupled-skill-stub.md) 定义的全渠道纯静态单二进制分发与自升级体系（零新增第三方 Go 依赖、零 CGO）：
- **构建期 `-ldflags` 版本注入与 `cr version --json`**：将 `cli.Version` 改为可链接变量并新增 `Commit` / `BuildDate`，保持默认文本输出向后兼容并支持 `--json`。
- **CI 与 GoReleaser 流水线**：新增 `.github/workflows/ci.yml`（强制 `make lint` → `make test`）、`.goreleaser.yaml` 与 `.github/workflows/release.yml`（覆盖 `darwin/linux/windows` × `amd64/arm64` + `checksums.txt` + Homebrew Tap 发布配置模板，在外部 `hryang/homebrew-tap` 仓库与 `HOMEBREW_TAP_GITHUB_TOKEN` 就绪前于 `.goreleaser.yaml` 中注释暂缓启用），并提供 `packaging/npm/` 跨平台二进制薄壳包模板。
- **POSIX 一键安装脚本 `scripts/install.sh`**：自动探测 OS/架构、强制校验 `checksums.txt` SHA-256 后原子安装至 `${CR_INSTALL_DIR:-$HOME/.local/bin}/cr`。
- **内置 `cr upgrade` 自升级子命令**：纯标准库（`net/http`、`crypto/sha256`、`archive/tar`、`compress/gzip`、`archive/zip`）查询 GitHub Releases、强校验 SHA-256 后在目标目录原子替换当前可执行文件。
- **根目录 `README.md`**：精炼清晰的开源首页文档，串联安装、`/cr` 薄 Stub 接入、被审仓库零写入（`~/.cr/` & `--config`）、核心工作流与开源致谢。

## User Stories

1. 作为仓库维护者，我希望每次 Push 与 PR 都由 GitHub Actions 自动按“先 `make lint`（含 `golangci-lint` + `nilaway`）、后 `make test`（含 `-race`）”门禁校验，防止退化合入 `main`。
2. 作为仓库维护者，我希望推送 `vX.Y.Z` Git Tag 后由 GoReleaser 自动编译 6 组平台架构的 `CGO_ENABLED=0` 静态二进制归档、注入精确 `Version`/`Commit`/`BuildDate` 元数据、生成 `checksums.txt` 并发布至 GitHub Releases（并在外部 Tap 仓库与密钥就绪后启用 Homebrew Tap 发布）。
3. 作为非 Go 环境开发者，我希望运行 `install.sh` 或安装 npm 薄壳包即可在不安装 Go 工具链的前提下完成校验安装，并立即运行 `cr skill setup` 挂载 `/cr`。
4. 作为已安装 `cr` 的开发者，我希望先运行 `cr upgrade --check [--json]` 确认是否有新版本（不下载二进制），再运行 `cr upgrade`（支持 `--version vX.Y.Z` 与 `--force`）自动校验 SHA-256 并安全原子升级本地 `cr` 二进制；若校验和不匹配或下载中断，原可执行文件必须完好无损。
5. 作为首次访问仓库的开发者，我希望在根目录 `README.md` 一眼看懂 `cr` 的多轮隔离架构、零写入仓库承诺（状态全在 `~/.cr/`）、安装方式、核心命令、7 路内置 **Review Lens** 及许可证来源与 `config.yaml` 示例。

## Implementation Decisions

- **构建期版本元数据与 `cr version [--json]`**：
  - 在 `internal/cli` 将 `Version` 改为包级变量：
    - `Version = "0.2.1-dev"`
    - `Commit = "unknown"`
    - `BuildDate = "unknown"`
  - GoReleaser 通过 `-ldflags "-s -w -X github.com/hryang/code-review/internal/cli.Version={{.Version}} -X github.com/hryang/code-review/internal/cli.Commit={{.ShortCommit}} -X github.com/hryang/code-review/internal/cli.BuildDate={{.Date}}"` 注入；
  - `cr version` 无参数输出保持 `cr <Version> (schema v1)` 向后兼容；传入 `--json` 输出 `{ schema_version, version, commit, build_date }`。

- **`cr upgrade [--check] [--version <vX.Y.Z>] [--force] [--repo <owner/name>] [--json]` 契约**：
  - 新增纯标准库包 `internal/upgrade`（零 CGO、零新增外部依赖）：
    - 默认仓库 `--repo` 为 `hryang/code-review`；
    - 支持注入 `BaseURL`、`HTTPClient`、`GOOS`/`GOARCH`、`TargetPath` 与 `CurrentVersion`，确保单测 100% 通过 `httptest.NewServer` 离线运行；
    - 请求超时默认值：元数据查询 `15s`，归档下载 `120s`；对 `checksums.txt`（`<= 1 MiB`）与二进制归档（`<= 100 MiB`）施加 `io.LimitReader` 大小上限；
    - **归档命名约定**（与 `.goreleaser.yaml` 严格对齐）：
      - 归档名：`cr_<version_no_v>_<os>_<arch>.tar.gz`（Windows 为 `.zip`）；
      - 校验文件：`checksums.txt`（标准 `<sha256-hex>  <filename>` 行格式）。
    - **强安全校验**：
      - `--check` 仅查询目标 Release 元数据并返回 `current_version`、`latest_version`、`update_available`、`upgraded: false`（当前版本已等于目标版本且未传 `--force` 时，幂等跳过下载并返回退出码 `0`）；
      - 下载完成后**必须**在解压前校验归档 SHA-256 与 `checksums.txt` 完全匹配，缺失对应条目或哈希不一致时立即中止返回退出码 `1`；
      - 解压时防范 Zip-Slip / 路径穿越，仅提取精确匹配 `cr`（或 `cr.exe`）的普通文件；
      - 写入目标可执行文件同目录临时文件（权限 `0o755`），关闭并核对非空后再通过 `os.Rename` 原子替换。
  - **版本比较**：轻量纯 stdlib SemVer（`vMAJOR.MINOR.PATCH` 可选预发布后缀）比较，无法解析的 `dev` 版本在未传 `--force` 时正常视为可升级目标。

- **CI、GoReleaser 与多渠道安装产物**：
  - `.github/workflows/ci.yml`：触发于 `push` (`main`) 与 `pull_request`，使用 Go `1.27`，安装固定版本 `golangci-lint v2.16.0` 与 `nilaway`，串行执行 `make lint` → `make test`。
  - `.goreleaser.yaml`（v2 语法）：`CGO_ENABLED=0` 构建 `cmd/cr`，产出 `darwin/linux/windows` × `amd64/arm64` 归档与 `checksums.txt`，保留指向 `hryang/homebrew-tap` 的 `brews:` 配置模板并默认注释暂缓启用，待外部 Tap 仓库与 `HOMEBREW_TAP_GITHUB_TOKEN` 配置完成后取消注释启用。
  - `.github/workflows/release.yml`：仅在 `v*` Tag 触发，先跑 `make check` 再运行 `goreleaser release --clean`。
  - `scripts/install.sh`（POSIX `sh`）：支持 `CR_VERSION`、`CR_REPO`、`CR_INSTALL_DIR`（默认 `$HOME/.local/bin`）与 `CR_BASE_URL`（离线测试用），优先使用 `sha256sum`（回退 `shasum -a 256`）强校验后再解包并原子安装 `cr`，末尾打印 `cr skill setup` 下一步指引。
  - `packaging/npm/`：轻量 npm 壳包模板（`package.json`、`bin/cr.js`、`README.md`），运行时转发至对应平台静态二进制。
  - `README.md`：包含项目定位、Mermaid 核心工作流图、零写仓 `~/.cr/` 目录说明与 `--config <path>`、多渠道安装、`cr skill setup` 与 `/cr` 接入、`cr start/reply/status/resolve/learn/lens/stats/doctor/eval/upgrade` 命令速查表、7 路内置 SOTA **Review Lens** 及上游许可证署名、最小 `config.yaml` 示例及 `make check` 开发贡献指引。

- **语义退出码**：
  - `0`：检查完成（含已是最新版本）或升级成功；
  - `1`：参数非法、网络/API 错误、缺少对应平台资产、SHA-256 校验失败、解包异常或目标路径不可写。

## Testing Decisions

- **好测试的核心判准**：
  - 全部默认测试 100% 离线（`httptest.NewServer` + 临时目录二进制），严禁访问公网 GitHub。
- **被测模块与测试接缝**：
  1. **主测试接缝（CLI 入口 + `internal/upgrade` 注入 `httptest.NewServer`）**：
     - `cr version --json`：校验 `schema_version`、`version`、`commit`、`build_date` 键树完整，文本输出保持 `cr <version> (schema v1)`；
     - `cr upgrade --check --json`：验证有新版时 `update_available: true` 且不请求归档 URL；已是最新版时 `update_available: false`；
     - `cr upgrade` 成功路径：服务端下发真实 `.tar.gz`（含假 `cr` 文件）及匹配 `checksums.txt`，验证原子替换后目标文件字节更新且保留 `0o755` 权限；
     - `cr upgrade` 篡改拦截：修改归档任意 1 字节或缺失 `checksums.txt` 条目，断言返回退出码 `1` 且原目标二进制字节保持 100% 未变；
     - `--force` 强制重装与 `--version vX.Y.Z` 定向安装路径测试。
  2. **安装脚本离线测试（`scripts/install.sh`）**：
     - 通过 `sh -n scripts/install.sh` 语法校验，并在测试中使用本地 `httptest`（配合 `CR_BASE_URL`、`CR_INSTALL_DIR`）验证成功安装与 SHA-256 失配拦截。
  3. **配置与静态文件校验**：
     - 验证 `.goreleaser.yaml`、`.github/workflows/ci.yml`、`.github/workflows/release.yml` 与 `packaging/npm/package.json` 格式合法（YAML/JSON 可解析，平台矩阵齐全）。
- **既有测试先例**：
  - 复用 `internal/cli` 的 `Dependencies` 注入与表驱动测试风格。

## Out of Scope

- 代码签名（Apple Developer ID 公证 / Windows Authenticode EV 证书）。
- 在 CI 中自动创建或推送外部 `hryang/homebrew-tap` 仓库及 npm registry 账号发布令牌（`.goreleaser.yaml` 默认将 `brews:` 配置模板注释暂缓启用，待维护者在外部仓库与 GitHub Settings 配齐 secret 后启用）。
- 自动在 `cr upgrade` 后强制覆盖用户已定制的 `~/.agents/skills/cr/SKILL.md`（遵循 [ADR-0006](../../adr/0006-go-static-binary-with-decoupled-skill-stub.md) 解耦原则，薄 Stub 与二进制版本解耦）。

## Further Notes

- 对应 `docs/architecture-blueprint.md` §4/§6 Phase 2 的全渠道分发与 `cr upgrade`；JSON 契约同步登记至 [docs/protocol-and-config-schema.md](../../protocol-and-config-schema.md) §4.7。
