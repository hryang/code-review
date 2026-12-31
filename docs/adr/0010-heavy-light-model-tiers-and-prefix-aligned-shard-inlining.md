# 以 heavy/light 两级模型抽象收口异构路由与内部推理调度，并通过前缀对齐分片内联打通跨透镜缓存

> **Refined by:** [ADR-0012](./0012-role-stratified-context-co-located-arch-shards-and-decision-tiered-arbitration.md)（四角色规格分层、同片内聚架构分片与按决策分级主审仲裁）、[ADR-0013](./0013-capability-tiered-packing-orthogonal-lenses-and-normalized-evidence.md)（四档模型能力静态装箱与内部推理分级降档）、[ADR-0014](./0014-heavy-primary-cached-review-light-edge-sweep-and-conditional-verify.md)（生产代码翻转至高缓存单会话重模型合并主审、`models.light` 收敛为 `Tier 1` 纯测试/夹具片、`Tier 2` 配置清单片、`Tier 3` 普通文档片与边角补盲）。

我们在 [ADR-0009](./0009-wave-sharded-lenses-and-stateless-ledger-lead-reviewer.md) 将多视角评审拆解为单轮并发 **Review Shard** 与无状态账本驱动 **Lead Reviewer** 后，跨后端异构路由（如 `agy` + `claude`/DeepSeek）仍受困于八角色扁平配置、重复读补丁空转与跨透镜前缀缓存断裂。我们决定以运行期无关的 **`models: { heavy, light }` 两级模型抽象**收口默认路由：**`models.heavy`** 默认承载 `architecture` 与 **Lead Reviewer**（在配置结构上天然锁死 `Arbiter >= Max(Source)`，且若 `heavy` 角色最终解析到的模型上下文窗口 **`< 64k`** Tokens［`< 65,536`］则直接 Fail-Fast 报错 `exit 1`，拒绝以过小窗口承担四平面证伪与多轮裁决职责）；**`models.light`** 默认承载其余全部 `6` 路 **Review Lens**（`spec`、`standards`、`correctness`、`simplification`、`security` 及通过原生子命令内核沙箱运行的 `verification`）；**推理等级调度**（当前保守默认：内置 `light` 六路透镜 `spec`/`standards`/`simplification`/`correctness`/`security`/`verification` 统一用 `EffortHigh`，常规 `heavy` 归并用 `EffortMedium`，`architecture` 四平面证伪、**Rebuttal** 裁决与 `final_check` 用 `EffortHigh`；后续再基于评测优化降档）与**单向向下上下文窗口钳位**（`min(注意力质量最优上限, 模型窗口安全预算)`）均严格收口于程序内部，零暴露配置项。同时，在每个 **Review Shard** 的提示词布局中，将跨透镜共用的分片元数据、`<cr_diff_manifest>` 与受 `<= 64 KiB` / 窗口下钳门控的 `<cr_inline_shard_diff>`（`[D]` 整文件删除以 `<= 2 KiB` 顶层声明骨架替代全文 `-` 行，防 `ENOENT` 盲区与分片膨胀）置于 `lens_id` 与透镜专属 `<cr_lens_instructions>` **之前**，把同分片跨透镜前缀缓存命中率从 `0%` 提升至 `80%+`，并省去每路透镜首轮必发的 `.patch` 读取往返。

## Considered Options

- **八角色扁平配置 `runner`/`model` 副本（原默认写法）**：升级某路 **Review Lens**（如 `architecture`）时极易漏改 `lead_reviewer`，静默制造“弱主审裁决强专家”的 `Arbiter < Max(Source)` 倒挂。
- **向用户暴露 `effort` / `thinking` / `context_window` / `inline_max_bytes` 配置项，或对全部 `light` 透镜一刀切关闭推理（`EffortNone`）**：暴露过多旋钮会产生 `2×2` 冲突配置矩阵；而对 `correctness`/`security`/`verification` 关闭推理在 DeepSeek 上整场仅省 `$0.0022～$0.0057`，却会令跨分支并发与两跳数据流缺陷召回率下滑 `~15%～25%`。
- **随 `1M` 大窗口等比例向上放大内联阈值，或将 `< 64k` 模型向下钳位后勉强用作 `heavy`**：向上突破 `64 KiB`（`light`）/ `160 KiB`（`heavy`）会触发 Lost-in-the-Middle 注意力稀释与丧失并发加速；而 `< 64k` 模型无法同时容纳四平面指令、权威规范、增量 Diff、跨包调用方与高强度推理输出，放行只会引发爆窗或伪证伪。
- **将 `verification` 强行绑定在 `agy` 沙箱，而不利用 `claude --settings` 原生子命令内核沙箱**：`claude` 支持仅对派生的 `Bash` 子进程施加 Seatbelt/`bwrap` 隔离（`failIfUnavailable: true`、`allowUnsandboxedCommands: false`、禁外网放回环），让 `claude` 父进程正常请求外部 API 与被测代码无外网隔离得以同时成立。

## 自证伪回执

- **[P1 概念与边界]**：用 `heavy`/`light` 替代含贬义误导的 `strong`/`weak`，保持 `GLOSSARY.md` 纯净无实现泄漏；保留 `ADR-0009` 单状态机不变量与 `ADR-0007` 的 `1 Review Lens = 1 Skill` 隔离边界；将推理等级、窗口钳位与前缀布局收口为内部表驱动机制，零新增冗余旋钮。
- **[P2 不变量与状态演进]**：① 任意 `heavy` 职责解析到 `< 64k` 上下文窗口在配置校验、`cr doctor` 与执行前硬拒（`exit 1`）；② `[D]` 整文件删除保留磁盘完整补丁并在内联区保留 `<= 2 KiB` 顶层声明骨架，杜绝工作区 `ENOENT` 盲区；③ 把共用分片块移至 `lens_id` 之前修复原布局第 2 行即打断前缀缓存的缺陷，并保留 `2` 轮只读工具预算强制核验签名变更调用方。
- **[P3 规模算账与最坏退化]**：`1x`（`150 KiB`）下 `claude + deepseek-chat` 承担 `6` 路 `light`（`8` 次调用）仅 `~$0.060`（`¥0.43`），`agy` 配额降 **`88.8%～96.5%`**；`5.4x`（`805 KiB`、`78` 文件）下 `light`（`23` 次调用）仅 `~$0.186`（`¥1.35`），`agy` 配额较 `~4.9M` 基线降 **`93.2%`**；`128k` `heavy` 模型自动下钳 `architecture` 内联至 `96 KiB eff` / `84 KiB` 分片（与熔断器 3 同源联动），规避 `132.8k > 128k` 爆窗。
- **[P4 故障隔离与可诊断性]**：`claude` `ephemeral-worktree-exec` 强制 `failIfUnavailable: true` 并在沙箱不可用时映射为 `verification_env_unavailable`，禁用进程内 `Write`/`Edit` 使写操作 `100%` 经由 `Bash` 内核沙箱；显式指定 `reasoner` 模型名时自动跳过 `--thinking disabled` 防服务端参数冲突。
- **已免疫显式权衡（Fixed Point）**：拒绝为 `heavy` 提供 `< 64k` 降级容忍模式（即使牺牲极少数私有小窗模型作为主审的可用性），以及拒绝随 `1M` 窗口放大内联阈值（牺牲理论最大单包吞吐），换取跨模型确定性的质量下限与零注意力稀释。
