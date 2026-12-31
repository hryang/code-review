# 以确定性预编译的 Shard Context Pack 取代运行期模型自主探查，并以分类轮次上限防失控

> **Refined by:** [ADR-0012](./0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md)（四角色规格分层、同片内聚架构分片与按决策分级主审仲裁）、[ADR-0013](./0013-capability-tiered-packing-orthogonal-lenses-and-normalized-evidence.md)（三类产物依赖完备度与非 Go 存量源码全文预装）、[ADR-0014](./0014-heavy-primary-cached-review-light-edge-sweep-and-conditional-verify.md)（`ctxpack` 转型为重模型合并主审第 `1` 轮热启动预打包并保留有界深跳只读工具）。

我们在 [ADR-0009](./0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md) 与 [ADR-0010](./0010-heavy-light-model-tiers-and-prefix-aligned-shard-inlining.md) 之后实测发现：light **Review Lens** 平均每次调用 `15.3` 轮工具循环（最少 `6` 轮），单次输入为首轮 prompt 的 `6.5x～41x`，最大会话中 light 透镜占 `96%` 的 Token。根因是分片 prompt 同时要求“最多 2 轮工具调用”与“锁超出 ±3 行必须 Read 完整函数、签名变更必须 Grep 调用方”，模型服从后者，把外围作用域与调用方这类确定性信息留到运行期逐轮手动采集，每轮重发全部历史。我们决定：在每个 **Review Shard** 调用模型之前，由 `cr` 以纯 Go 确定性地预编译 **Shard Context Pack**——带 `-`/`+` 标记的完整外围作用域（R0）、契约类变更符号的 1-hop 调用点切片（R1）与删除文件骨架——在单一共享预算内按“保底 + 共享池 + 轮转升级”分配，超出部分按包聚合为指针并以 `<cr_unexpanded>` 显式告知模型（禁止静默截断），整体置于 `lens_id` 之前供同分片全部透镜共享前缀缓存；`spec` 透镜同理内联规格文档正文（其缺的是规格而非函数作用域）；同时删除互斥的 `MANDATORY TOOL RULES`，改为“仅对未展开项使用工具”的软预算，并对支持的 Runner（当前仅 `claude --max-turns`）按“透镜类别 × Pack 是否完整”施加防失控硬上限，触顶后走一次无状态零工具收尾重试。语法解析分层：Go 使用标准库 `go/parser`；其余语言后续采用纯 Go 的 Tree-sitter 运行时（WASM + wazero 或纯 Go 重写运行时，经原型验收后选定），在此之前非 Go 文件只提供 hunk 窗口；**不引入 CGO**。设计论证见 [token-and-cost-optimization.md](../token-and-cost-optimization.md)。

## Considered Options

- **保持现状，仅调整 prompt 措辞**：软预算实测会被 `MUST` 类指令与模型习惯突破（最少 `6` 轮）；只删指令不补上下文会直接损失召回。
- **只加硬轮次上限，不预编译上下文**：模型不知道预算，会在探查中途被截断；纯截断等于用召回换 Token。
- **自建直连模型 API 的 Runner，实现“分叉后丢弃历史”的星型编排**：需要推翻 [ADR-0005](./0005-agent-cli-runners-over-direct-llm-sdks.md)（多套 API Key、自建只读沙箱与会话恢复）；而实测输入放大来自探查而非 CLI 本身（**Lead Reviewer** 仅 `4.0x`）。保留为带条件的后续选项：预编译落地后 light 仍 `> 6 turns/次`，或 `agy` 不回报缓存与轮次阻碍 heavy 成本优化时重开。
- **以缓存命中率为硬目标（透镜尾部压到 `≤ 300 tok`）**：放宽到 `2,000 tok` 每 PR 仅多 `$0.006～$0.066`，却装不下透镜规则与 **Precedent**，且与 [ADR-0007](./0007-mountable-sota-skill-lenses-with-vendored-baseline.md) 原版 Skill 挂载冲突。
- **R0/R1 固定分额预算**：一层触顶而另一层空闲时浪费空间；纯共享池则会被单个巨型函数独占，丢失全部调用方。
- **官方 Tree-sitter + CGO**：解析在 `cr` 时间尺度上占总墙钟 `< 1%`，却会破坏 [ADR-0006](./0006-go-static-binary-with-decoupled-skill-stub.md) 的六平台 `CGO_ENABLED=0` 交叉编译、`go install` 与 `make lint` 流水线。
- **括号 / 缩进启发式解析非 Go 语言**：Python 装饰器、JS 模板字符串、Rust 宏、注释内括号会截错作用域，模型误以为看到完整函数，形成静默假绿。

## 自证伪回执

- **[P1 概念与边界]**：预编译收口为 `internal/ctxpack` 单函数深模块（`Compile(src, netDiff, budget) Pack`），按层暴露 builder 的浅接口方案淘汰；不新增配置项与领域术语；“Tree-sitter 还是 `CGO_ENABLED=0`”拆为“是否需要语法树”与“用何种运行时”，排除 CGO。
- **[P2 不变量与状态演进]**：R0 保留 `-` 行防删除鉴权假绿；`src` 只读本轮 `TreeSHA` 防快照漂移；同分片全部透镜共用同一 Pack（预算取各透镜下钳上限的最小值）保证前缀字节一致；轮次触顶不得伪装为普通 `ok`。
- **[P3 规模算账与最坏退化]**：1x（`github.com/hryang/code-review` 基于 `0fd065c` 的 `Spec 16–19` 变更，合入 `0fd065c..b018081`，light 部分）Gross Input `20.3M → 5.5M～7.2M`（`−64%～−73%`），5x `101M → 36M`；新增 `Cap` 已二阶重检（保底 + 共享池 + 轮转防抢占、指针按包聚合防膨胀、单文件降级保证拆分终止）；统一硬上限 `4` 会误杀 `verification`（实测 `11`/`23` 轮）与 `spec`（实测 `50` 轮），改为分类取值并按 p99 校准、目标触顶率 `≤ 2%`。
- **[P4 故障隔离与可诊断性]**：单文件读取或解析失败降级为指针并计数，不拖垮整个 shard；`ctxpack_*` 遥测记录各层用量、折叠数与降级数；`agy` 无缓存 / 轮次遥测，收益以 `claude` light 透镜为主度量面。
- **已免疫显式权衡（Fixed Point）**：接受 shard 数可能增至 `1.3x` 以换取平均 `≤ 4` 轮；接受收尾重试丢弃触顶前的探查结果以换取不引入有状态恢复；接受非 Go 文件在纯 Go Tree-sitter 运行时落地前只有 hunk 窗口。
