# AGENTS.md

Read `CODING_STANDARDS.md` before planning, writing, or reviewing code in this repository.

## Pre-Design & Discussion Rigor Gate (方案讨论 / 架构选型 / Spec / ADR 前必过)

在任何**交互式方案讨论（`/grill*`、`/plan`、设计问答）、架构选型推荐**，以及起草 `Spec` / `ADR` 或重大结构性设计前，必须先执行以下三道前置自查门禁（详见 `CODING_STANDARDS.md §1.4` 与 `docs/agents/architecture-falsification.md`）：

1. **前置四平面自证伪**：给出任何推荐选项（含 `➡️` 默认建议）前，先按 `P1–P4` 完成反例钻探及高危机制（`Reset`/`Cache`/`Shard`/`Cap`）二阶重检，当场淘汰被严格占优反例击穿的方案，严禁把未自检破洞抛给用户抓虫；
2. **正反例成对推导**：任何非平凡架构、状态机、缓存、分片或模型路由取舍，必须同时给出至少 `1` 个具体正例状态链与 `1` 个反例/边界失效状态链（`Trigger -> State Trace -> Consequence/Guard`）；
3. **实测定量算账优先**：先查阅代码与本地遥测事实，给出 `单次开销 × 1x 常规规模` 与 `× 5x 峰值规模` 的 Token、墙钟耗时或字节估算算式，禁用无数字支撑的定性形容词（如“大幅降低”“开销很小”“差不多”）。

`Spec` 与 `ADR` 定稿末尾仍须附 3～6 行 **《自证伪回执》**。

## Post-Coding Verification Order (每次编码完成后必跑)

- **Bug fix -> regression test required**：修复任何途径（开发排障、评测/基准实测、遥测剖析或代码评审）发现的 Bug 时，同次改动必须包含在原触发路径上先红（_red_）后绿（_green_）的回归测试（详见 `CODING_STANDARDS.md §4.4`）。

每次完成 Go 代码编写或修改后，**必须严格按“先 Lint、后测试”顺序验证**：
1. 先执行 `make lint`（校验 `.golangci.yml`、`gofumpt`/`gci` 格式零差异、`golangci-lint` v2 `default: all` 80 项分析器及 Uber `nilaway` 跨函数空指针证明），将所有问题清零；
2. Lint 100% 通过后再执行 `make test`（`CGO_ENABLED=0 go test -race ./...`），或直接运行 `make check`（串行先 `lint` 后 `test`）。

严禁通过放宽 `.golangci.yml` 规则或添加无具体分析器名与理由的裸 `//nolint` 注释绕过检查（确属误报时必须使用 `//nolint:<linter> // <reason>`）。

## Agent skills

### Issue tracker

Feature specs live as versioned markdown files at `docs/specs/<feature-slug>/spec.md`, while implementation tickets live as local scratch files under `.scratch/<feature-slug>/issues/`. See `docs/agents/issue-tracker.md`.

### Domain docs

Single-context layout (`GLOSSARY.md` and `docs/adr/` at the repo root). See `docs/agents/domain.md`.

### Architecture falsification

Canonical 4-Plane Architectural Falsification & Fixed-Point Convergence protocol lives at `docs/agents/architecture-falsification.md` (mirrored verbatim into the standalone `architecture` Review Lens companion skill).
