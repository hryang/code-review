# 03: Escalation 人工裁决、作用域化 Precedent 沉淀与终态归因

**Status:** ready-for-agent

## Problem Statement

无状态的代码评审工具即使单轮能力再强，在长期服务同一个业务仓库时也会暴露三大痛点：
1. **重复报团队早已豁免的假阳性**：业务仓库往往存在诸多经过深思熟虑的局部特例（如热路径允许手写参数化原生 SQL、特定遗留目录暂缓某项规范）；如果每次评审都忘记这些上下文，**Author Agent** 和人类开发者就会在同一个模块反复遭遇相同的无效阻塞。
2. **记忆自动写入易污染 vs. 纯手工维护没人写**：若允许智能体在协商后不经人工确认就静默改写仓库规则文件，一次错误妥协就会永久污染后续所有评审；但若要求开发者从零手工编写规则配置与路径表达式，由于摩擦过高，团队知识几乎永远无法沉淀下来。
3. **分歧挂起后缺乏闭环出口与质量度量**：当 **Review Session** 因抗辩死锁或修复停滞进入 **Escalation** 后，若缺乏结构化的人工拍板出口和会话终态归因记录，既无法把人类的裁决即时转化为下次生效的 **Precedent**，也无法客观度量哪个 **Review Lens** 总是误报、哪条判例正在真正发挥作用。

## Solution

建立“仓库 Git 追踪正式文档/Linter 为唯一真相源 + 仓外 `~/.cr/`（`CR_HOME`）本地缓冲隔离 + 人工裁决即沉淀（Human-Gated Capture） + 零打标终态归因”闭环（存储路径已由 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md) 演进更新）：
- 全部运行态（活跃会话、待确认候选判例草稿、已确认但待转正的本地 **Precedent** 缓冲池、本地归因统计账本）统一收口至仓外 `~/.cr/repos/<repo-slug>-<hash8>/`，被审仓库 **100% 物理零写入**。
- 提供 `cr resolve` 命令供人类对处于 **Escalation** 的会话做出权威裁决（`uphold` 维持阻塞指导继续修复、`overrule` 推翻误报、`exempt` 确立局部豁免）；结合裁决结果以及会话中获采纳的高价值 **Rebuttal**，由系统自动起草带路径作用域建议的候选 **Precedent** 草稿。
- 提供统一的 `cr learn list|accept|reject|rm`（兼容保留 `precedent` 隐藏别名，详见 **Spec 08**）人工门禁命令完成审批转正、缓冲管理与转正后清理；只要本地 `precedents/` 非空，`cr start` / `cr reply` / `cr status` 即发出非阻塞 `unpromoted_precedents` 告警推动固化进正式文档或 Linter，并在每次 **Review Session** 结束时向本地归因账本记录终态数据。

## User Stories

1. 作为人类开发者，我希望 `cr` 在加载业务仓库评审上下文时自动读取仓库根目录既有的规范层文档（领域术语表、架构决策记录与编码规范文档）并赋予最高优先级，以便评审方天然理解本仓库的核心概念与全局架构红线。
2. 作为人类开发者，我希望 `cr` 对被审仓库 **100% 物理零写入**（不建 `.review/`、不改 `.gitignore`），全部会话快照、候选草稿、本地 **Precedent** 缓冲与统计账本全部隔离在 `~/.cr/repos/<repo-slug>-<hash8>/` 下，以便绝不污染业务工作区也不怕 `git clean -fdx`。
3. 作为人类开发者，我希望每条已确认的 **Precedent** 都以带 YAML Frontmatter（唯一标识、`rule` 或 `exemption` 类型、支持 `**` 的路径 `scope` 数组、来源引用与创建日期）的可读 Markdown 文件存放，以便团队可以在日常 PR 中像审查代码一样直观审查每一条新增评审判例。
4. 作为 **Lead Reviewer**，我希望在评审一次变更时仅收到 `scope` 与本轮变更文件路径相匹配的 **Precedent** 子集，以便上下文高度聚焦当前受影响模块，不会被仓库其他无关模块的判例稀释注意力。
5. 作为人类开发者，我希望当某条已生效 **Precedent** 绑定的 `scope` 静态目录前缀因仓库重构已不复存在时，`cr` 在运行评审或列出判例时输出非阻塞的失效路径告警，以便我及时清理或迁移过期判例、防止规则腐化。
6. 作为人类开发者，我希望位于候选草稿目录中尚未经过人类显式确认转正的候选 **Precedent** 绝不会被自动注入任何评审会话中生效，以便彻底杜绝未经人工把关的智能体妥协污染评审标准。
7. 作为人类开发者，我希望当 **Review Session** 进入 `ESCALATED` 状态时，运行 `cr resolve [<session-id>]` 能够清晰看到触发 **Escalation** 的每条 **Finding** 的代码位置、原始评审依据以及各轮 `fix` / **Rebuttal** 的完整交锋摘要，以便在几十秒内掌握分歧全貌并拍板。
8. 作为人类开发者，我希望既能在交互式终端引导下运行 `cr resolve`，也能通过命令行标志位（指定目标 **Finding**、裁决结论 `uphold | overrule | exempt`、裁决说明及可选作用域）非交互式完成裁决并支持 `--json` 输出，以便同时适配人工终端操作与宿主工具桥接。
9. 作为人类开发者，我希望当我对某条升级 **Finding** 裁决为 `uphold`（确认评审方阻塞有效）并附上人工指导说明时，系统重置该 **Finding** 的单点停滞计数并将 **Review Session** 恢复为 `ACTIVE` 状态（退出码 `10`），以便 **Author Agent** 带着我给出的明确修改方向继续完成后续修复闭环。
10. 作为人类开发者，我希望当我对某条升级 **Finding** 裁决为 `overrule`（推翻单次误报）时，该 **Finding** 立即标记为人工推翻关闭，并允许我按需选择是否为其生成一条候选 **Precedent** 草稿，以便既能快速放行偶发误报、又能按需固化防复发规则。
11. 作为人类开发者，我希望当我对某条升级 **Finding** 裁决为 `exempt`（确立模块级刻意设计豁免）时，系统在关闭该 **Finding** 的同时自动根据目标文件所在目录推导建议路径 Glob，在候选目录生成一份格式完备的 `exemption` 候选 **Precedent** 草稿，以便省去从零手写 YAML 与规则正文的时间。
12. 作为人类开发者，我希望当 `cr resolve` 处理完会话中所有处于 `escalated` 状态的 **Finding** 后，若会话内已无任何剩余未关闭的 `blocking` **Finding**，系统直接将 **Review Session** 更新为 `APPROVED`（退出码 `0`），以便无需再空跑一轮无意义的 `cr reply`。
13. 作为人类开发者，我希望当人工裁决涉及无局部目录边界的全仓性术语或架构取舍时，`cr resolve` 的输出能主动提示考虑将其晋升记录至正式规范文档（`GLOSSARY.md`、`CODING_STANDARDS.md` 或 `docs/adr/`），以便防止把全局架构决策碎片化地塞进局部判例。
14. 作为人类开发者，我希望在正常通过的 **Review Session** 中，如果某条获 **Lead Reviewer** 采纳的 **Rebuttal** 揭示了仓库此前未成文的模块级设计约束，系统在会话完结时自动在候选目录生成一条提名草稿并在终端/JSON 摘要中温和提示，以便不放过日常多轮博弈中浮现的隐性领域知识。
15. 作为人类开发者，我希望运行 `cr learn list`（兼容 `cr precedent list`，支持筛选待审候选草稿或已生效缓冲判例，支持 `--json`）能一目了然地查看所有待确认草稿及现有判例（含失效作用域标记），以便随时检视知识库状态。
16. 作为人类开发者，我希望运行 `cr learn accept <id>`（支持在转正时微调覆盖 `--scope` 或 `--kind`）能校验格式并将候选草稿原子移入 `~/.cr/repos/<key>/precedents/` 目录，运行 `cr learn reject <id>` 能干净删除不需要的候选草稿，并在将规则固化进正式文档或 Linter 后通过 `cr learn rm <id>` 清空本地缓冲。
17. 作为人类开发者，我希望每当一场 **Review Session** 进入终态（通过或完成最终人工裁决）时，系统无需我做任何额外标注，就自动向本地归因账本追加一条结构化归因记录（涵盖会话轮数、各 **Review Lens** 产出的阻塞项中真实修复/被抗辩撤回/被人工维持/被人工推翻或豁免的分布，以及各 **Precedent** 的命中与压制次数），以便为后续客观评估评审信噪比积累真实一手数据。

## Implementation Decisions

- **`~/.cr/`（`CR_HOME`）仓外状态目录契约（见 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)）**：
  - 仓库内不设 `.review/` 目录、不写入 `.gitignore`；全部运行态统一收口至 `<CR_HOME>/repos/<repo-slug>-<hash8>/` 并经 Go 1.27 `*os.Root`（`internal/statefs`）硬锁。
  - 仓库级共享：`meta.json`、`candidates/`、`precedents/`（本地临时缓冲池，非空时在 `start` / `reply` / `status` 发出 `unpromoted_precedents` 非阻塞告警）与 `stats/`；worktree 级隔离：`worktrees/<wt-hash8>/{workspace.lock, sessions/}`。
- **双层领域知识加载与作用域匹配规则**：
  - 规范层加载器在目标仓库根目录按约定探测领域术语表（单上下文或多上下文映射）、架构决策目录以及编码规范文档（若无独立 `CODING_STANDARDS.md`，兼容提取 `AGENTS.md` 或 `CLAUDE.md` 中的规范说明）；缺失任一文件均静默继续、绝不报错。
  - 判例层加载器解析正式判例目录下所有 Markdown 文件：必填元数据包含 `id`、`kind`（仅限 `rule` 或 `exemption`）、非空 `scope` 路径 Glob 数组、`source` 与创建日期。
  - 路径匹配采用支持 `**` 的跨层级相对路径 Glob：仅当本轮变更文件集合中至少有一个路径命中某条 **Precedent** 的任一 `scope` 模式时，该判例才进入当轮评审上下文。
  - 孤儿作用域巡检：提取每条 `scope` 模式首个通配符前的静态路径前缀；若某判例的所有 `scope` 静态前缀在当前工作区均不存在，生成非阻塞告警附入会话与列表输出。
- **`cr resolve` 人工裁决状态流转契约**：
  - 仅允许对处于 `ESCALATED` 状态的 **Review Session** 执行裁决（对非 `ESCALATED` 会话调用返回退出码 `1` 并提示当前状态）。
  - 三种裁决动作语义：
    1. `uphold`：人类确认阻塞问题成立并附指导意见；目标 **Finding** 状态转回 `open`，其连续抗辩被拒计数与连续修复无进展计数清零，人工指导意见记入该 **Finding** 历史供下一轮编码与复核参考；
    2. `overrule`：人类判定该 **Finding** 属误报并附理由；目标 **Finding** 状态转为终态 `overruled`（若传入起草判例标志或理由指向通用规则，同步生成候选判例草稿）；
    3. `exempt`：人类确认该做法在特定模块属刻意豁免；目标 **Finding** 状态转为终态 `exempted`，并默认自动在候选草稿目录生成一条 `kind: exemption` 的候选 **Precedent**（默认 `scope` 推导为目标文件所在直接子目录的 `**` 模式，支持 `--scope` 显式指定；若 `scope` 为全仓通配 `**`，同步输出建议晋升至正式规范文档或 `ADR` 的提示）。
  - 会话终态判定：单次或分批完成所有 `escalated` 项裁决后，若会话内仍存在处于 `open` 或 `partial` 的 `blocking` 项，会话恢复为 `ACTIVE`（返回退出码 `10`）；若所有 `blocking` 项均已进入闭环终态（`fixed`、`rebuttal_accepted`、`overruled`、`exempted`），会话直接转为 `APPROVED`（返回退出码 `0`）并触发归因落盘。
- **高价值 `Rebuttal` 候选提名与 `cr learn`（别名 `cr precedent`）门禁管理**：
  - 在 `cr reply` 增量复核中，当 **Lead Reviewer** 采纳某条 **Rebuttal** 并判定其依据揭示了值得复用的模块级隐性约束（而非单纯指出评审方看错了某行代码）时，由引擎在候选目录落盘一份候选草稿并在响应 JSON 与终端摘要的 `candidate_precedents` 字段中提示，绝不直接写入正式判例目录。
  - `cr learn` 子命令组（完整契约见 **Spec 08**）：`list` 展示待审草稿与已生效缓冲判例；`accept <id>` 校验元数据合法性与 ID 唯一性后原子移入 `precedents/`；`reject <id>` 移除草稿；`rm` 移除已转正或孤儿判例。
- **运行期终态归因账本（`outcomes.jsonl`）契约**：
  - 采用单行追加式 JSON Lines 格式记录每场抵达终态的 **Review Session**（含来源 `lenses`、严重度、关联规范或 **Precedent** ID、最终关闭方式、经历轮数以及 `exemption` **Precedent** 压制命中计数）。完整的双流遥测契约（运行期 `events.jsonl` + 终态 `outcomes.jsonl`）、隐私零外发、轮转策略与 Phase 1 只读聚合报表命令 `cr stats [--json]` 统一由 **Spec 06** 定义。

## Testing Decisions

- **好测试的核心判准**：
  - 全部通过顶层 CLI 命令序列（`cr start` → `cr reply` → `cr resolve` → `cr learn` → 下一场 `cr start`）与隔离临时 `CR_HOME` 内文件系统及退出码的可观测变化来验证完整知识闭环，不耦合内部解析器私有结构。
- **被测模块与主测试接缝（Primary Seam）**：
  - 复用 **Spec 01** 的 **CLI 入口 + 确定性 `Runner` 替身** 主接缝，在真实临时 Git 仓库与隔离 `CR_HOME` 上重点验证以下外部行为场景：
    1. **仓库物理零写入与状态隔离**：完整跑完一场包含升级裁决、候选草稿生成、判例 `accept` 与归因写入的会话后，断言被审仓库 `git status --porcelain` **100% 零变化**且无 `.review/` 目录产生。
    2. **路径作用域精准匹配与候选隔离**：预置 `src/hot-path/**` 豁免判例与一条尚未 `accept` 的候选草稿；当变更仅触及 `src/api/` 时断言两者均未传入评审请求；当变更触及 `src/hot-path/batch.go` 时断言仅已确认判例被准确注入，候选草稿依然严格隔离；删除 `src/legacy/` 目录后断言指向该目录的旧判例触发孤儿路径 `warnings`。
    3. **`cr resolve` 三种裁决分支闭环**：
       - 对死锁会话执行 `uphold` 后断言会话回到 `ACTIVE`（退出码 `10`）、停滞计数清零，且下一轮 `cr reply` 能顺利携带人工指导修复至 `APPROVED`；
       - 执行 `exempt` 后断言会话在无其他阻塞项时直接变为 `APPROVED`（退出码 `0`），同时候选目录自动产出预填好路径 Glob 的草稿；再执行 `cr learn accept` 后开启第二场新会话，验证新判例立即生效压制同类误报并输出 `unpromoted_precedents` 告警！
    4. **终态归因账本完整性**：断言会话结束时 `outcomes.jsonl` 准确记录各来源 **Review Lens** 的采纳/撤回/人工推翻明细及 **Precedent** 压制命中次数。
- **既有测试先例（Prior Art）**：
  - 延续 **Spec 01** 与 **Spec 02** 的临时 Git 仓库端到端 CLI 测试夹具。

## Out of Scope

- `cr skill setup|remove` 宿主技能安装器与离线黄金样本基准评测跑分器（归属 **Spec 04**）。
- 统一双流本地遥测（`events.jsonl`）、隐私零外发/体积轮转契约与 `cr stats [--json]` 聚合报表命令（归属 **Spec 06**，同样在 **Phase 1** 交付）。
- 从远端已合并 PR 批量抓取人类评审对话提炼候选判例（`cr learn`）、`~/.cr/` 迁移（`*os.Root` + `go/ast` 门禁）与 `cr learn rm` 清理（归属 **Spec 08**）。

## Further Notes

- 本规格遵循 [ADR-0003](../../adr/0003-git-tracked-canonical-docs-and-scoped-precedents.md)（显式规范最高优先级与作用域化 **Precedent**，拒绝黑盒原始评论向量检索）与 [ADR-0008](../../adr/0008-strict-repo-read-only-and-user-home-state-dir.md)（对被审仓库物理零写入，状态收口 `~/.cr/`）。
- 当开发者或 **Author Agent** 将某条本地缓冲 **Precedent** 固化进 `CODING_STANDARDS.md`、`GLOSSARY.md`、`docs/adr/` 或确定性 Linter/测试后，执行 `cr learn rm <id>` 移除原文件，避免同一规则在两层重复维护。
