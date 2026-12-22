# AGENTS.md

Read `CODING_STANDARDS.md` before planning, writing, or reviewing code in this repository.

## Pre-Design & Pre-Spec Falsification Gate (写架构方案 / Spec / ADR 前必过)

提出架构方案、起草 `Spec` / `ADR` 或进行重大结构性设计前，必须先遵循 `docs/agents/architecture-falsification.md`（见 `CODING_STANDARDS.md §1.4`），完成 `P1–P4` 反例证伪与二阶重检，并在定稿末尾附 3～6 行 **《自证伪回执》**。

## Post-Coding Verification Order (每次编码完成后必跑)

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
