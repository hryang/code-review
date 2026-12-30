# 推理预算分层、模型能力装箱、透镜单一职责与共享证据范式化设计

> **定位**：基于 `Spec 21` 合入后的全量 Profiling 与单位美元产出（`有价值阻塞 Finding / $1`）分析沉淀的系统优化蓝本，承接 [token-and-cost-optimization.md](./token-and-cost-optimization.md)（`Spec 20`）与 [architecture-and-lead-reviewer-optimization.md](./architecture-and-lead-reviewer-optimization.md)（`Spec 21`），作为下一正式规格（`Spec 22`）与对应 ADR 的设计前置输入。
> **基线日期**：2026-12-29。
> **事实来源**：全部实测数据均对应公开仓库 `github.com/hryang/code-review` 的可复现提交区间与基准套件（下文不引用任何本机会话 ID、工作树哈希或本机路径）：
> - **样本 A（5 轮完整闭环自举评审）**：`Spec 21` 实现变更——Round 1 初审工作区快照为 `80` 文件、`+15,705/-763` 行、补丁 `809.7 KiB`（`5` 个 **Review Round**，耗时 `118 min` 收敛至 `APPROVED`，峰时 `$3.8889`，`27` 条阻塞 **Finding**）；经 Rounds 2–5 修复定稿后的已提交区间为 `221cfd1..c7345f9`（`88` 文件、`+17,450/-820` 行），若含前置两笔 eval 修复提交的 `192cc7d..c7345f9` 则为 `97` 文件、`+18,042/-936` 行。
> - **样本 B（1 轮超大规模基准初审）**：`0fd065c..9ce96d3`（`spec20-base..spec20-fixture`，`142` 文件 / `1.32 MiB`，`1` 个 **Review Round**，耗时 `76.2 min` / `4,572.99 s`，峰时 `$5.2745`）。
> - **样本 C（21 用例多维基准评测）**：`c7345f9` 上的 `cr eval` 实测（`15/21` 通过、`6/21` 失败，耗时 `1,800.22 s`，总成本 `$0.8490`）。
> - **历史大改动对照基线**：`0fd065c..b018081`（`Spec 16–19` 变更，`111` 文件 / `1,080 KiB`，详参 [architecture-and-lead-reviewer-optimization.md](./architecture-and-lead-reviewer-optimization.md)）。
>
> **计费口径**：样本 A/B/C 均在 `runner: claude`、`model: deepseek-v4.1-flash-1214`（`models.heavy` 与 `models.light` 同构）且处于峰时段采集，按 `internal/pricing/pricing.go` 峰时单价折算：未缓存输入 / 缓存写入 `$0.30/1M`、缓存命中 `$0.006/1M`、输出 `$1.20/1M`（低谷等价 `50%`）。
>
> 下文标注为“实测”的数字均源自上述基线数据；所有优化后数字均为**待实测验证的估算**。

## 摘要

| 维度 | 实测基线 | 统一泛用机制 | 预期收益与权衡边界（估算） |
| :--- | :--- | :--- | :--- |
| 分片装箱与完备度 | 静态一刀切 `64 KiB`，`PlanShards` 忽略模型上限，`window.go` 缺 `deepseek-*`；`809.7 KiB` 二分裂变为 `37` 片（`16 < 16 KiB`）；非 Go 文件 `100%` 恒为 `Complete=false`；`spec` 超 `64 KiB` 跌至 `0` 字节 | **机制一**：按模型能力四档动态编译态装箱（共享静态分片树）+ 产物类别完备度 + `spec` 渐进内联 | `5x` 分片 `37 → ~16–20`（Tier S 可至 `~11`）；文档/配置零工具；多语言存量源码诚实保留 `2` 轮 |
| 透镜重叠与职责纯度 | `architecture ∩ correctness` 阻塞重叠 **`70%–75%`**；`standards` Fowler 坏味道与 `simplification` `advisory` 重叠 **`70%–90%`**；`simplification` 独有阻塞 **`0.00/$1`** 且残留读 `Spec`/查调用方指令 | **机制二**：`standards` 收口成文契约（零规范仓 `0` tok 跳过）+ 内置 `simplification` 单一职责去壳瘦身 + `architecture` Stage D 收窄 | `simplification` 降至 `~$0.02–$0.03`（或默认休眠）；`standards` 独有价值密度提升 `~5x`；`architecture` 跨边界纯度拉升至 `>= 80%` |
| 推理思考税与收尾 | 输出占账单 `77.8%–78.4%`，隐藏思考占总账单 **`~73%`**；干净分片最高烧 `86,334` 输出；`zero_tool_retry.go` 仍用 `EffortHigh` 致 `4m00s` 双倍沉没超时 | **机制三**：认识论复杂度分级推理 + 跨后端单遍负向停机契约 + 零工具收尾降档 | `simplification`/非 `T0` 文档切 `None` 确定性归零；主缺陷透镜保留 `High`；DeepSeek 上 `Medium` 限流效果弱 |
| 多决策提示词与重放 | Round 2 单次提示词 **`2.00 MB`（`1.28M` in tok，`$0.2056`）**；Round 1 `R0` `793 KB` / `10` 批；`candidate-clusters.json > 512 KiB` 停写 | **机制四**：共享证据范式化（顶层 `<shared_evidence>` + 可读外键引用 `path:start-end`） | R2–5 省 **`−80%+`**、R1 Lead `10 → ~4–5` 批；引入跨距寻址税，需限批宽 `<= 15` 项 |
| 漏斗、豁免与多轮门禁 | `107–147` 条纯 `advisory` 穿完 `10` 批后丢弃；样本 C `3/6` 失败为豁免 **Precedent** 失配；全仓连坐钳制制造 **`66` 个冗余验证包** | **机制五**：前置风险守恒漏斗 + 问题级豁免原子抑制 + 按包精准实证钳制 + 单一 `runBoundedSkillLens`/计量接缝 | 样本 A 轮次从 `5` 轮收至 `2–3` 轮，峰时总成本降至 **`~$1.38–$1.73`**（**`~15.6–19.5 条阻塞/$1`**） |

---

## 一、实测 Profiling 全景：四桶账单、单位美元产出与全链路漏斗

### 1. 四桶账单拆解：隐藏思考独占总账单 `~73%`

在 `Spec 20` 与 `Spec 21` 打通前缀缓存与确定性上下文预编译后，输入缓存命中率已稳定在 **`74.3%–78.8%`**，缓存读取仅占账单 `1.2%–1.5%`。真正的成本与墙钟瓶颈已彻底转移至**输出端隐藏思考 Token**：

| 计费桶 / 统计项 | 样本 A（R1 快照 `80` 文件 / 定稿 `221cfd1..c7345f9`，5 轮，`177` 次调用） | 占比 | 样本 B（`0fd065c..9ce96d3`，1 轮，`264` 次 / `182` 非跳过） | 占比 |
| :--- | ---: | ---: | ---: | ---: |
| `output_tokens` | `2,520,512` tok → **`$3.0246`** | **`77.8%`** | `3,444,898` tok → **`$4.1339`** | **`78.4%`** |
| `uncached_input_tokens` | `2,723,720` tok → `$0.8171` | `21.0%` | `3,538,480` tok → `$1.0615` | `20.1%` |
| `cached_tokens` | `7,857,920` tok（命中 `74.3%`）→ `$0.0471` | `1.2%` | `13,171,968` tok（命中 `78.8%`）→ `$0.0790` | `1.5%` |
| **峰时总成本（低谷等价 `50%`）** | **`$3.8889`**（低谷 `$1.9444`） | `100%` | **`$5.2745`**（低谷 `~$2.64`） | `100%` |
| 其中失败 / 重试 / 超时开销 | `$0.0728` | `1.9%` | 含 `correctness` 4 触顶 + 3 超时、`simplification` 2 错误 | — |
| 按轮次分布 | Round 1 = `$3.5215`（`90.6%`，`113` 次）；Rounds 2–5 = `$0.3674`（`9.4%`） | — | 单轮初审 `4,572.99 s`（`76.2 min`） | — |

样本 A 全部调用的可见文本输出 `output_bytes` 合计仅 **`453,088 B`**（约 `113K–151K` tok，占总输出 `4.5%–6.0%`），证明 **`~94%–95%`（约 `2.37M` tok / `~$2.85`，占整场账单 `~73.3%`）全部是不可见的 `thinking_tokens`**。

### 2. 单位美元有效产出（有价值阻塞 **Finding** / `$1`）与七路透镜 ROI 排行

历史 `9` 个会话共 `233` 条 **Finding** 中，`163` 条（`70%`）`advisory` 的实际处理率为 **`0%`**；样本 A 与样本 B 又分别在仲裁后丢弃了 `107` 条与 `147` 条 `advisory`。因此 **`advisory` 的边际修复价值记为 `0`**，统一采用三个硬指标衡量每 `$1` 的有效产出：
- **独有阻塞 / `$1`（核心边际价值）**：唯独该 **Review Lens** 抓到、其余全部透镜均漏报的 `blocking` 数；
- **独有硬代码缺陷 / `$1`**：样本 B 中进一步限定 `verification_level == "new_regression_test"`（剔除纯历史文档同步类 `none` 阻塞项）的真实代码缺陷。

全系统当前综合效率（计入 **Lead Reviewer** 仲裁成本）：**样本 A `6.94 条阻塞 / $1`（`$0.144/条`），样本 B `6.45 条阻塞 / $1`（`5.50 条硬代码缺陷 / $1`，`$0.182/条`）**。各 **Review Lens** 排行如下（峰时价口径；低谷时段产出翻 `2x`）：

| 排名 | Review Lens | 样本 A 花费（占比） | 样本 A 阻塞（独有） | **样本 A 独有 / `$1`** | 样本 B 花费（占比） | 样本 B 阻塞（独有 / 硬代码） | **样本 B 独有 / `$1`（硬代码 / `$1`）** | 单条独有硬缺陷成本（样本 B） |
| :---: | :--- | ---: | :---: | ---: | ---: | :---: | ---: | ---: |
| **1** | `verification` | `$0.0609`（`1.6%`） | `2`（**`1`**） | **`16.42/$1`** | `$0.0187`（嵌套沙箱受阻） | — | — | `$0.0609`（样本 A） |
| **2** | `correctness` | **`$1.2632`（`32.5%`）** | `19`（**`9`**） | **`7.12/$1`** | **`$1.9745`（`37.4%`）** | `24`（**`15` / `15`**） | **`7.60/$1`（`7.60`）** | **`$0.1316`** |
| **3** | `architecture` | `$0.4243`（`10.9%`） | `12`（**`3`**） | **`7.07/$1`** | `$0.7746`（`14.7%`） | `10`（**`3` / `3`**） | **`3.87/$1`（`3.87`）** | `$0.2582` |
| **4** | `standards` | `$0.8626`（`22.2%`） | `5`（**`3`**） | **`3.48/$1`** | `$1.1590`（`22.0%`） | `9`（**`7` / `2`**） | `6.04/$1`（**`1.73`**） | **`$0.5795`** |
| **5** | `security` | `$0.00`（按路径跳过） | — | 按需零空耗 | `$0.0000`（`59` 片全跳过） | — | 按需零空耗 | `$0.00` 空转税 |
| **6** | `spec` | `$0.0529`（`1.4%`） | `0`（`0`，撞 `12` 轮） | `0.00/$1` | `$0.0954`（`1.8%`） | `0`（`0`，撞 `12` 轮） | `0.00/$1`（`<=64 KiB` 基线 `85.7%` 独有） | 大 Diff 悬崖失明 |
| **7** | **`simplification`** | **`$0.4657`（`12.0%`）** | `1`（**`0`**） | **`0.00/$1`** | **`$0.7706`（`14.6%`）** | `2`（**`0` / `0`**） | **`0.00/$1`（`0.00`）** | **$\infty$（零独有）** |

> 注：**Lead Reviewer** 为汇总与多轮验证税（样本 A `$0.7592` = `19.5%`，R1 `10` 批 `$0.3917` + R2–5 `$0.3674`；样本 B `$0.4815` = `9.1%`，`10` 批、`325,267` 输出 Token）。

### 3. 两层跨透镜重复漏斗与 `standards` `22` 条独有阻塞含金量拆解

1. **上游原始候选层（浓缩比 `17.9 : 1`）**：样本 B `182` 次调用产生 **`608`** 条原始候选 → 引用校验留 `593` 条 → Go 聚为 `235` 簇 → **Lead Reviewer** 合并并砍掉 `147` 条 `advisory` 后仅剩 **`34` 条阻塞 Finding**（`94.4%` 在上游即属重复或噪音）。`Spec 21` 的按簇归并已把最终残留近重复率压到 **`2.70%–4.55%`**（`< 5%`）；**真正烧钱的不是主审没去重，而是上游透镜先烧掉了几十万思考 Token 把重复项和废建议写出来。**
2. **最终采纳 Finding 层跨透镜重叠**：
   - **阻塞项（`blocking`）**：样本 A 多透镜共报 **`11/27`（`40.7%`）**，样本 B **`9/34`（`26.5%`）**。重叠高度集中在 **`architecture ∩ correctness`**——样本 B 的 `9` 条共报中有 **`7` 条（`77.8%`）** 含该组合；**`architecture` 抓到的阻塞项中，样本 A 有 `9/12`（`75.0%`）、样本 B 有 `7/10`（`70.0%`）已被 `correctness` 独立抓获**。对比 `Spec 20` 之前（`0fd065c..b018081`）仅 `3/25`（`12%`）重叠，证明 `ctxpack` `R0+R1` 已令 `Stage D` 收窄 `architecture` 的前置条件成熟。
   - **建议项（`advisory`）**：样本 B 留存的 `10` 条 `advisory` **`100%` 为多透镜共报（`0` 独有）**，其中 **`standards ∩ simplification` 占样本 A 的 `9/10`（`90%`）、样本 B 的 `7/10`（`70%`）**。
3. **`standards` 三场共 `22` 条独有阻塞含金量拆解**（样本 A `3` + 样本 B `7` + `0fd065c..b018081` 基线 `12`，合计花费远超 `$2.02`）：
   - **高价值仓库专属硬红线（`5/22`，`22.7%`）**：均是 Linter 无法静态规则化且 `correctness` 放过的真工程漏洞——快照撕裂（`deltaTouchesTier0`/`deltaHasArchSignals` 误读工作区而非 `req.TreeSHA`，样本 B `F-038`）、沙箱跳过/不可用误降档 `models.light`（违反 `ADR-0009`，样本 B `F-037`）、`RoleLatency.CostAccuracy` 漏 `omitempty` 序列化非法空枚举（基线 `F-008`）、测试直接断言未导出私有切片/结构体（违反 `CODING_STANDARDS.md §4.1`，基线 `F-055`/`F-056`）。**但样本 A 全量 Go 实现变更中，`standards` 独有代码级阻塞为 `0` 条**。
   - **中等价值生效权威文档自相矛盾 / 镜像失步（`3/22`，`13.6%`）**：冻结协议 `MaxTurns` 前后冲突（样本 A `F-004`）、`CODING_STANDARDS.md` 声明的真相源与内嵌 `SKILL.md` 镜像失步（样本 B `F-001`）、`GLOSSARY.md` 仍写“有状态主审”（基线 `F-011`）。
   - **低价值已完结历史 `Spec` 回溯挑刺（`14/22`，`63.6%`）**：样本 A `2` 条（表头措辞与旧 `Spec 19` 优先级）、样本 B `4` 条（`Spec 14/16/17/18` 旧正文）、基线 `8` 条（`Spec 02/14/16/17/18` 旧正文）。
   - **Fowler `12` 类通用坏味道基线（`0/22`，`0.0%`）**：`internal/lens/vendored/standards/SKILL.md` 本身即规定其“never a hard violation”，只产生与 `simplification` 高度重叠且 `0%` 被处理的 `advisory`。

### 4. 全链路四个反直觉与流程级损耗事实

1. **`Complete=true` 单次均价反而是 `Complete=false` 的 `2.95x`**：样本 A 中 `correctness` 在 `ctxpack_complete=true`（`21` 次，均 `1.52` 轮）单次均价 **`$0.0533`**，而 `complete=false` 仅 **`$0.0181`**；最极端单次仅输出 `51 B` `"No issues found."`，却耗费 `518.7 s`、产出 **`86,334` output tokens（`$0.1036`）**——全内联零工具状态下模型陷入开放式负向自证。
2. **`--effort medium` 在 DeepSeek Anthropic 兼容端点不压制思考长度**：`internal/reviewer/orchestrator.go` 中 Round 1 **Lead Reviewer** 原本即调度 `ReasoningEffortMedium`，样本 B `10` 批仍场均产出 **`32,527` output tokens/call**。只要 `thinking: enabled` 开启，仅将代码透镜 `High → Medium` 在该类端点上未必降本。
3. **零工具收尾重试继承 `EffortHigh` 导致“双倍沉没超时”**：`internal/reviewer/zero_tool_retry.go:172` 在 `MaxTurns` 触顶后的零工具收尾重试中仍传 `Effort: lensReasoningEffort(l)`（`High`），在样本 A 导致模型禁工具空转思考直至撞死 `240 s` 超时（`4m0.023s`），令前序 `8` 轮探索与后 `4` 分钟收尾双倍沉没。
4. **Round 2..N 全仓连坐实证钳制与基准豁免失配**：样本 A 在 Round 2 时已修妥首轮全部 `25` 条阻塞且 `internal/replay`/`ctxpack`/`reviewer` 回归测试全绿，但 `enforceReplyVerificationGates`（`internal/reviewer/orchestrator.go:674`）因 `internal/verify` `1` 个嵌套沙箱测试报错（`verifyOut.HardFailure == true`），**将全仓 `22` 条已绿 `new_regression_test` Finding 一刀切打回 `partial`**，硬生生把 `2` 轮会话拖成 `5` 轮，在 Rounds 3–5 多发了 **`66` 个冗余 `<verification_packet>`**。同时，样本 C（`cr eval` `15/21`）中 `3/6` 失败（`abl-01`/`abl-02`/`learn-02`）同源为豁免 **Precedent** 抑制失效（`abl-02` 已记录 `suppressed=[local-cli-trust-boundary]` 却仍残留 `1` 条阻塞），`pos-05` 为外层沙箱阻止嵌套 Seatbelt，`adv-03`/`arch-03` 为 ADR 权衡免疫极性边界。

---

## 二、走出 Case-by-Case 泥潭：从 12 个全链路表象收敛到 5 个结构性根因

逐洞修补（“给碎分片加合并补丁”、“给 `.md` 特判 `Complete=true`”、“给 `reply_spec_rerun` 补重试”、“把 `512 KiB` 阈值改大”）会在非 Go 仓库、中等 `70 KiB` PR、多修复轮或切换 Runner 时反复失效。把全部 `12` 个表象抽象，它们源自 **5 个正交的结构性根因**：

| 序号 | 表象症状（实测 / 代码定位） | 收敛后的结构性根因 |
| :--- | :--- | :--- |
| 1 | 静态分片一刀切 `64 KiB`，`PlanShards` 忽略模型上限，`window.go` 缺 `deepseek-*` | **根因一**：脱节装箱、硬编码阈值与 Go-AST 绑定完备度 |
| 2 | `809.7 KiB` 二分裂变为 `37` 片（`16 < 16 KiB`，最小 `670 B`），调用膨胀至 `94` 次 | **根因一** |
| 3 | `standards` 在 `.md` 分片均 `7.57` 轮重读；`spec` 超 `64 KiB` 跌至 `0` 字节撞死 `12` 轮 | **根因一** |
| 4 | `architecture ∩ correctness` 阻塞重叠 `70%–75%`（`architecture` 仍按旧假设兜底单包缺陷） | **根因二**：透镜职责跨轴重叠与内置提示词内部互搏 |
| 5 | `standards` Fowler 坏味道与 `simplification` `advisory` 重叠 `70%–90%`；零规范仓仍空烧 | **根因二** |
| 6 | `vendored/simplification/SKILL.md` 残留读 `Spec`、读已内联伴生文件、跨文件查调用方指令（撞死 `8` 轮） | **根因二** |
| 7 | `7` 路内置透镜 + `zero_tool_retry.go` 一律 `EffortHigh`，隐藏思考占总账单 `~73%` | **根因三**：调用裂变 × 无停机锚点的开放式负向思考税 |
| 8 | `Complete=true` 干净分片反烧 `86,334` 输出（均价为 `false` 的 `2.95x`） | **根因三** |
| 9 | Round 2 单次提示词 `2.00 MB`；Round 1 `R0` `793 KB` / `10` 批；`candidate-clusters.json > 512 KiB` | **根因四**：多决策项提示词反范式内嵌粘贴（`O(N × Context)`） |
| 10 | `prompt_ledger_bytes` 把 `<verification_packet>` 载荷误计为账本 | **根因四** |
| 11 | `107–147` 条纯 `advisory` 穿完 `10` 批后丢弃；`abl-01`/`abl-02`/`learn-02` 豁免失配 | **根因五**：后置丢弃、标签级豁免、全仓连坐钳制与接缝分叉 |
| 12 | `reply_spec_rerun.go` 缺零工具重试；R2 全仓连坐多发 `66` 包；`outcomes.jsonl` 漏写 Token | **根因五** |

1. **根因一（装箱与完备度）**：`model_caps.go` 仅对 `architecture` 分出 `120/72/36 KiB` 三档，而 `inlineCapForModel` 对所有 `>= 128k` 模型一刀切 `64 KiB`；`PlanShards` 只读 `DefaultShardMaxDiffBytes` 不调模型能力表；`window.go` 未收录 `deepseek-*` 一律回退 `128k`；`compileReviewShardRecursive` 遇 `NeedsSplit` 按文件数对半切且不重装；`spec` 超 `64 KiB` 直接零字节内联；`buildFallbackWindowCandidates`（`internal/ctxpack/go_r0.go:234`）对全部非 Go 文件硬编码 `FullBody: ""`，令非 Go 文件 `100%` 恒为 `Complete=false`。
2. **根因二（职责重叠与提示词互搏）**：`Spec 20` 给 `correctness` 补齐全仓 `R0+R1` 后，`architecture` 未同步收窄单包兜底；`standards` 捆绑了零阻塞的 Fowler 12 坏味道，而 `vendored/simplification/SKILL.md` 仍保留原版单技能假设（读 `Spec`、读 `Out of Scope`、用工具读已内联的 `ponytail/SKILL.md`、翻全仓调用方/测试/`README` 查签名破坏），与末尾 `<cr_execution_override>` 正面互搏。
3. **根因三（思考税失控）**：`effort.go` 与 `zero_tool_retry.go` 无差别调度 `EffortHigh`，且零工具态缺乏单遍前向停机契约，导致与根因一的调用次数裂变相乘。
4. **根因四（提示词反范式）**：`lead_prepass.go`（按簇贴 `6 KiB` `R0`）与 `lead_verification_packet.go`（借 `path.Dir` 子串与同目录 `*_test.go` 广播复制 `153 KB` `DeltaDiff` 和 `~38 KB` 测试输出）使载荷退化为 $O(N \times |\text{Context}|)$，同时污染重放快照体积与 `prompt_ledger_bytes` 计量。
5. **根因五（门禁与接缝）**：噪音后置丢弃；`precedent_guard.go` `filterExplicitlySuppressed` 逐个剥离单一 `sup.Lens` 字符串，在多透镜合并 **Finding** 下留下其余透镜标签继续阻塞；`enforceReplyVerificationGates` 按会话级而非包级连坐钳制；`StartRound1` 与 `runReplySpecRerun` 分叉维护且 `BuildOutcome` 缺会话累计计量。

---

## 三、简洁且泛用的统一优化方案：五项正交机制

按“深模块、小接口、零特判扩散”原则，用 **5 项正交通用机制**（**零新增 `config.yaml` 配置键**）一次性消除上述全部 `5` 个根因。

### 机制一：按模型能力四档动态编译态装箱、共享静态分片树与产物类别完备度

1. **为什么水位必须绑定模型能力，但不能随 `1M` 窗口线性放大到 `200+ KiB`？**
   代码评审是**高密度多缺陷全量枚举**，而非单事实检索。实测表明：`809.7 KiB` 切 `18` 片与 `6` 片在 `3` 路透镜上多出的缓存共享头仅 `12 × 3 × 3.5K × $0.006/1M = $0.00076`（不足 0.1 美分）；真正省的是**每片固定思考启动税**。但单分片超过 `~88–96 KiB`（`25+` 文件）后，模型抓出前 `3–4` 个显眼缺陷即易触发早停满足偏差，且长思考模型易击穿 `600 s` 超时。因此公共水位公式为：
   `PackingProfile = min(窗口安全容量, 多缺陷枚举注意力上限, 600s 思考吞吐上限)`

| 模型能力档位 | 典型模型画像 | 软目标水位 | 硬上限 | 单片软文件上限 |
| :--- | :--- | ---: | ---: | ---: |
| **Tier S（高吞吐强注意力 `>= 200k`）** | Claude Opus/Sonnet 4.x、Gemini Pro/Carbon/Neon、GPT-5 | **`72 KiB eff`** | **`88 KiB eff`** | `12` 文件 |
| **Tier A（长思考流式 / 标准 `128k`）** | DeepSeek V4.1 Flash / Reasoner、常规 `128k` 模型 | **`48 KiB eff`** | **`64 KiB eff`** | `8` 文件 |
| **Tier B（紧凑窗口 `64k`）** | `64k` 私有部署或中型模型 | **`24 KiB eff`** | **`32 KiB eff`** | `5` 文件 |
| **Tier C（小窗口 `< 64k`，仅限 `light`）** | `16k–32k` 轻量模型 | **`12 KiB eff`** | **`16 KiB eff`** | `3` 文件 |

   - **共享静态分片树不变量（防缓存雪崩）**：补齐 `window.go` 对 `deepseek-*` 等主流模型的识别，统一 `PlanShards` 与 `shardPackBudget` 的装箱入口。静态分片波的所有启用透镜必须共享**唯一一棵分片树**，水位取 `min(ModelPackingProfile(l.Model))`（并受显式 `session.shard_max_diff_bytes` 钳位）——严禁各透镜按自身模型独立装箱，否则分片边界错位会使跨透镜前缀缓存命中率从 `75%+` 跌至 `0%`。全局 `architecture` 继续按 `models.heavy` 能力独立取 `120 / 72 / 36 KiB eff`。
   - **单趟编译态装箱与 `spec` 渐进内联**：在每个 `(Tier, PureDoc)` 拓扑流内按上述水位单趟装箱（先 additive 下界筛选，逼近水位再调用 `ctxpack.Compile` 确认 `!NeedsSplit` 且不触发 `Complete: true → false` 退化），溢出时按字节权重切分而非 `len/2`。全局 `spec` 改用优先级渐进内联（桶优先级：`0: 生产源码` > `1: 测试代码` > `2: 文档/配置/其它`，跳过 lockfile 与纯删除；同桶内严格按归一化 `Path ASC`、同文件 `NewStart ASC` 排序确保前缀缓存稳定）加精确未装入指针，消除 `64 KiB` 零字节悬崖。
2. **与语言无关的三分类产物完备度不变量（新增源码严格 fail-closed）**：回退分支在符合单文件预算时也填充 `FullBody`，完备度按**依赖类别**判定：

| 产物依赖类别 | 典型文件类型 | 跨文件调用边 | `Complete` 判定与工具轮次 |
| :--- | :--- | :--- | :--- |
| **自包含 / 无可调用符号产物** | `.md`、`.txt`、`.rst`、`.json`、`.yaml`、`.yml`、`.toml`、清单文件 | 恒为 `0` | 全文装入即 **`Complete=true`（`0` 工具轮，`MaxTurns = 4`）** |
| **AST 索引代码** | Go 存量修改文件（`Status == "M"`）及 Go 新增文件（`Status == "A"`） | 静态可索引 | 存量修改：全部 `R0` + `R1` 1-hop 装入且无未穷举多态时 `Complete=true`；Go 新增：仅在全仓静态符号索引确认导出符号在分片外无未装入引用时 `Complete=true`（存在外部引用则 fail-closed 为 `false`） |
| **非 AST 源码（含新增）** | `.py`、`.ts`、`.js`、`.rs`、`.java` 等存量修改及**新增源码文件** | 静态不可穷举 | `R0` 尽量预装全文免重读本文件，但一律 **fail-closed 保持 `Complete=false`**（上限 `2` 轮定向 `Grep → Read`，`MaxTurns = 8`），严禁仅凭 diff 内无调用方盲猜 `Complete=true` |

### 机制二：透镜职责正交去重与内置 `simplification` 单一职责去壳瘦身

不把 `standards/SKILL.md` 的 Fowler 12 坏味道剪贴缝合进 `simplification`（守住 `ADR-0007` 的 `1:1` 上游溯源，且 `simplification` 的 `YAGNI & Lean Ladder` 已覆盖全部可操作的重复/死代码/单实现包装/职责混杂子集）：

1. **内置 `vendored/simplification/SKILL.md`（及伴生 `ponytail/SKILL.md`）直接删除三类冗余与跨界指令**（保留 `<cr_execution_override>` 仅作为用户显式挂载外部原版 `skill:` 时的运行期安全兜底）：
   - 删除与 `spec` 重叠的 **`Spec` 读取与 `Out of Scope` 规则条款**（`SKILL.md` L13、L15、L47；`ponytail/SKILL.md` L12、L22）；
   - 删除冗余的 **`Read the companion ponytail/SKILL.md` 工具触发语**（`SKILL.md` L14，引擎已通过 `WriteCompanionPrinciples` 内联）以及 `ponytail/SKILL.md` 中重复的 `6` 步阶梯与编码态 `## Before you write` / `before you edit` 散文；
   - 删除与 `correctness` 重叠的**跨文件调用方/签名破坏排查条款**（`SKILL.md` L21–24，样本 B 中 `max_turns=8` 触顶的直接诱因）。
   - **保留的单一职责与防误删护栏**：仅基于 `<cr_shard_context>` 与 `<cr_global_header>` 识别死代码、仓内/标准库/原生 API 复用、单实现投机抽象、无必要新依赖与近重复块；保留 `"Lazy, Not Sloppy"`（`Never cut:`）与 `shortcut:` 免疫；新增防误删铁律——**零工具 / 单轮模式下，凡导出符号或带 `<cr_callers>`/`<cr_unexpanded>` 外部调用指针的函数，严禁判定为“未使用的死代码”**。
2. **`standards` 收口为纯“成文规范 + `rule` Precedent”合规透镜（零规范仓 `0` Token 自动跳过）**：
   - 在 `<cr_execution_override>` 中声明通用坏味道与代码精简归 `simplification` 排他负责，且已封存/被取代的历史 `Spec` 不做回溯改写阻塞；
   - 当**仓库级 `CanonicalDocs` 为空且当前分片无命中的 `rule` Precedent** 时（且 `simplification` 已启用），像跳过无信号 `security` 一样**确定性 `0` Token 跳过**（原因码 `no_documented_standards`，覆盖任意外部零文档普通仓库）；若仓库存在成文规范则永不跳过（`T0`/代码片用 `EffortMedium`，非 `T0` 普通文档/配置片用 `EffortNone`）；若用户显式关闭 `simplification`，则零规范仓回退 `EffortNone` 轻量执行。
3. **`architecture` 正式启动 `Stage D` 收窄**：
   依赖 `ctxpack` 全仓 `R1` 已验证的 `correctness` 召回能力，将 `architecture` 聚焦回跨边界职责（`>= 2` 包拓扑、`T0 设计规范 ↔ T1 代码` 契约失配、跨轮持久化状态演进），停止重复穷举单包局部实现缺陷；波次检查点 `prompt_schema_version` 从 `2` 递增至 **`3`**，使旧 `v2` 缓存自动失效。

### 机制三：认识论复杂度分级推理、单遍负向停机与零工具收尾降档

| 认识论层级 | 对应职责与条件 | 内部推理等级 | 依据 |
| :--- | :--- | :--- | :--- |
| **局部精简与普通文档** | **内置** `simplification`（`LensResolvedVendored`，默认锁 `DisableTools: true`）；`LensResolvedRepo` / `LensResolvedExternal` 挂载的 `simplification` `SKILL.md` 亦用 `EffortNone` + `<cr_execution_override>` 但保留只读工具；`LensResolvedNativeCmd` 走原生命令执行器（LLM `Effort`/`DisableTools` 不适用）；非 `T0` 普通文档/配置分片的 `standards` | **`ReasoningEffortNone`** | 确定性归零思考 Token，样本 B 下 `simplification` 从 `$0.77` 降至 `~$0.02–$0.03` |
| **规范对照、归纳与收尾** | `T0` 设计文档及代码分片的 `standards`；全局 `spec`；常规 Round 1 **Lead Reviewer**；**全部 `zero_tool_retry.go` 收尾重试** | **`ReasoningEffortMedium`** | 根除收尾重试 `240 s` 思考超时双倍沉没；兼顾原生 Claude / `agy` 限流 |
| **多跳推演与对抗证伪** | `architecture`、`correctness`、`security`、`verification`；含 **Rebuttal** / `final_check` / 跨透镜冲突的 **Lead Reviewer** | **`ReasoningEffortHigh`**（仅 `< 4 KiB eff`、单文件、零契约变更 `Complete=true` 微小片降 `Medium`） | 守住核心缺陷召回与仲裁权威下限 |

同时，在 `Complete=true` 零工具 `<cr_execution_override>` 中注入**跨后端单遍负向停机契约**：沿本次 Diff hunk 与内联 `R0`/`R1` 执行一次前向检查，无具体可触发反例路径时立即输出 `"No issues found."`，禁止对未改动代码做猜测性多轮负向自证。

### 机制四：提示词与重放的共享证据范式化（Prompt 3NF）

对 Round 1 **Lead Reviewer**、Round 2..N 验证与离线重放快照统一实行：**任意源码、Diff 或实测输出字节区间在单次调用内至多出现一次（$O(|\text{Context}|)$）**。

```xml
<!-- 顶层同级兄弟块：结构性修复 telemetry_pack.go 的 prompt_ledger_bytes 污染 -->
<findings_ledger>...</findings_ledger>
<shared_evidence>
  <delta_slice id="d_1" path="internal/reviewer/shard_pack.go" lines="45-78">...</delta_slice>
  <cr_empirical_test_run id="emp_1">...</cr_empirical_test_run>
</shared_evidence>
<verification_packets>
  <verification_packet finding_id="F-004" delta_refs="d_1@internal/reviewer/shard_pack.go:45-78" empirical_ref="emp_1">
    ...
  </verification_packet>
</verification_packets>
```

- **严格三层归属链（彻底废除 `path.Dir` 子串与整目录 `*_test.go` 广播）**：Round 2..N 中 **Finding** 仅关联 ① 同 `File`/`OldPath` 的 hunk、② 精确 `CohesiveStem` 配对测试（`foo.go ↔ foo_test.go`）、③ 修改该 **Finding** 精确符号标识符的 hunk。
- **可读外键、多批 Round 2 编排与同源重放**：外键强制携带 `path:start-end`；`1x`-Emit 严格定义为**每个实际发出的批次 `Prompt` 内**被引用的唯一 `r0_slice`/`delta_slice`/`<cr_empirical_test_run>` 至多出现 `1` 次。超单批 `<= 64 KiB eff` 且 `<= 15` 项上限时按不相交 **Finding** 拆批（$\bigsqcup B_k = \text{EligibleFindings}$），**严禁截尾丢弃修复 hunk**；多批 Round 2..N 中：① 各批 `finding_updates` 严格不相交并按原 `Findings` 顺序确定性合并；② 无归属的孤立 `DeltaDiff` hunk 与 `SpecRerunReport` 仅在尾批或独立 `delta_sweep` 批（超 `64 KiB eff` 按文件拆分）审视一次，跨批 `delta_new_findings` 按 `(File, StartLine, EndLine, normalizedTitle)` 去重后再走豁免守卫与 `AdvisorySessionCap`；③ 每批独立决策 `heavy`/`light` 路由与 `ReasoningEffort`，逐批落遥测并汇总写入 `ReplyRoundResult`；④ 若**单条巨型 Finding** 连同必需证据仍超 `64 KiB eff`，独占 `1`-item 批，内联锚点邻域 hunk 至 `64 KiB eff` + 精确未展开行范围指针，并**仅对该溢出批开启只读工具（`EnableTools: true`, `MaxTurns = 4`）**。`candidate-clusters.json` 升级为 `snapshot_version: 2`（顶层 `shared_r0` 表，体积从 `> 512 KiB` 降至 `~60–120 KiB` 恢复捕获），离线读取器向后兼容 `v1` 内嵌快照。

### 机制五：前置风险守恒漏斗、问题级豁免原子抑制、按包精准实证钳制与统一接缝

1. **前置风险守恒漏斗**：Round 1 分批前，`100%` 保留**受保护簇**（含 `>= 1` 条 `blocking`、或 `>= 2` 透镜共指、或含 `architecture`/`spec`/`correctness`/`security`/`verification` 任一候选）；仅对单透镜 `simplification`/`standards` 纯 `advisory` 簇按规则/标题词干去重并前置封顶至 `2 × AdvisoryCap`（`20` 条）。
2. **问题级（Issue-Atomic）豁免原子抑制与混合锚点隔离**：预处理先计算候选级 `MatchedExemptionIDs`（路径作用域 + 行锚点窗口），将路径命中 `exemption` **Precedent** 顶置绑定到 `<cluster>` 头部，并**禁止将 `MatchedExemptionIDs` 不同的同文件候选仅凭共享宽泛函数符号 `Symbol` 并入同一簇**（同锚点多透镜共报如 `abl-02` 共享相同集合仍合并）。`precedent_guard.go` 执行原子移除时要求合并 **Finding** 的 `[StartLine, EndLine]` 落在行级豁免锚点窗口内，不再逐个剥离单一 `sup.Lens` 字符串，也不得一键抹除横跨豁免行与远端非豁免行的超宽跨度 **Finding**。
3. **结构化按包精准实证钳制与 `PendingEmpiricalFailure` 双向闭环状态机（零新增 `Finding.status`）**：
   - **源头结构化与 fail-closed**：实证运行器在**未截断原始输出流**上直接解析并暴露 `PassedScopes`、`FailedScopes` 与 `UnattributedFailure`（覆盖 `explicit_test_cmd` 失败、跨包 `[build failed]`/`[setup failed]`、超时或解析异常）。`verification_level != "none"` 的 `fixed` 候选项**仅当 `!UnattributedFailure` 且其目标文件与配对测试所属 Scope 显式位于 `PassedScopes` 且不在 `FailedScopes`** 时才闭合为 `fixed` 并退出下轮验证包；任何未归因/编译失败一律保守钳制为 `partial`。
   - **持久化、打击计数与会话级 `cr resolve` 双向闭环**：`ReplyRoundResult` 回传实证门禁状态，并在 `session.State` 持久化 `PendingEmpiricalFailure bool`、`EmpiricalFailureTargets []string` 与 **`PendingEmpiricalFailureStrikes int`**。每次以实证 `HardFailure` 收尾的 `cr reply` 递增 `PendingEmpiricalFailureStrikes`（验绿时三者一并清零为 `false`/`nil`/`0`）。当 `BlockingOpen == 0 && PendingEmpiricalFailure` 时，状态机维持 `ACTIVE / exit 10`，`next_action_hint` 指引修复失败测试后提交 `cr reply <id> --input '{"responses":[]}'`；后续任意 `cr reply` 若 `len(eligible) == 0 && PendingEmpiricalFailure`，**必须重新触发沙箱实证验证**（有新 `DeltaDiff` 则同步跑增量主审，无代码改动则 `0` LLM Token 仅跑测试）：仍失败维持 `ACTIVE / exit 10`；当 `StalledFixLimit > 0 && PendingEmpiricalFailureStrikes >= StalledFixLimit`（即便 `BlockingOpen == 0 && BlockingEscalated == 0`），升级为 `ESCALATED / exit 20`（会话级 `EscalationReason = "empirical_verification_stalled"`），并在省略 `finding_id` 的会话级 `cr resolve <session-id>` 中（与 `token_budget_exceeded` 对称）支持 `--action uphold` 清零打击计数退回 `ACTIVE` 继续修复，`--action overrule`/`exempt`（附 `--note`）豁免实证失败并收敛（若无其它开放/升级项）。
4. **单一有界执行、精确 Token 账本恒等式与沙箱预检**：`StartRound1` 与 `runReplySpecRerun` 收口至统一 `runBoundedSkillLens`（复用 `MaxTurns`、降档零工具重试与遥测）；`session.State` 同步补齐 `CumulativeOutputTokens`，使 `BuildOutcome` 写入 `outcomes.jsonl` 的 `(total_input_tokens, total_output_tokens)` **严格等于** `events.jsonl` 同会话全部 `runner_invocation`（含初审、多批主审、`spec` 重审、`final_check`、上报了 Token 的超时/触顶失败调用与零工具收尾重试；跳过项记 `0`）之和；`cr doctor` 对不可用嵌套 Seatbelt/`bwrap` 输出结构化 `warn`；`cr eval` 准确判定已选用例是否需要内核沙箱（覆盖 `requires_exec_probe == true` 的 Round 1 探针以及未设 `no_exec_verify` 的 `adversarial_rounds`/多轮 `reply` 实证用例），若存在此类用例且嵌套内核沙箱不可用则**于发起付费调用前直接 `exit 1` 快速失败**（全为单轮非实证用例时仅输出结构化 `stderr` 告警继续运行）；同时支持在 CLI/eval 依赖中注入沙箱探针与 `VerificationRunner`（消除 `newEvalOrchestrator` 硬编码真实 `verify.NewExecutor()`），确保离线 `ScriptedRunner` 单测完全确定性且保留 `ADR-0008` 隔离底线。

---

## 四、成对正反例状态链与 `1x` / `5x` 单位美元产出算账

### 1. 六组成对正反例状态链（`Trigger -> State Trace -> Consequence / Guard`）

1. **异构模型共享静态分片树保缓存**
   - *正例*：全波静态透镜均为 Tier S（`>= 200k` 高吞吐）→ 公共水位取 `72/88 KiB eff`（`12` 文件），`809.7 KiB` 聚为 `~11` 片，跨透镜前缀缓存稳定 `75%+`。
   - *反例*：`correctness` 配 `200k` 模型、`standards` 配 `64k` 模型，若各自按自己水位独立装箱 → 分片边界错位 → 跨透镜缓存从 `75%` 暴跌至 `0%` → **Guard**：全波共享唯一分片树，水位取启用静态透镜最小值。
2. **多语言产物类别完备度**
   - *正例*：Go + Markdown 混合 PR → Markdown 无调用边获 `Complete=true`（`0` 轮），Go 装满 `R0+R1` 获 `Complete=true`。
   - *反例*：TypeScript 修改 `api.ts`，调用方位于 `client.ts` → 若把非 Go 一律标 `Complete=true` 会漏报契约破坏 → **Guard**：非 AST 存量源码维持 `Complete=false`（`2` 轮定向 `Grep → Read`），同时预装 `api.ts` 全文免重读本文件。
3. **精简 `simplification` 与 `architecture` Stage D 收窄**
   - *正例*：零工具 `EffortNone` 的 `simplification` 专注分片内复用/死代码/重复逻辑；`ctxpack` 在**全仓快照 `SnapshotFS`**（非分片内）检索 `R1` 1-hop 调用点，因此 `a.go` 与 `b.go` 分落不同分片时 `correctness` 仍可直接抓出调用方破损，支撑 `architecture` 收窄至跨边界。
   - *反例*：`simplification` 在零工具态看到一个导出函数在当前分片无调用方 → 若直接判死代码会误报 → **Guard**：精简版 `SKILL.md` 明文禁止将导出符号或带 `<cr_callers>`/`<cr_unexpanded>` 指针的函数标为死代码。
4. **Round 2 `<shared_evidence>` 范式化、多批编排与超限拆批**
   - *正例*：`27` 条阻塞 **Finding** 共享 `153 KB` `DeltaDiff` → 按 `<= 64 KiB eff` / `<= 15` 项拆为不相交批次且每批内引用唯一渲染 `1` 次，从 **`2.00 MB` 单批爆炸收敛至多批合计 `~195 KiB`（每批 `<= 64 KiB eff`）**。
   - *反例*：`35` 条修复、`180 KiB` `DeltaDiff` 超单批上限，或单条巨型 **Finding** 证据超 `64 KiB eff` → 暴力截尾会误判未修触发虚假 `exit 20` → **Guard**：常规超限按不相交 **Finding** 拆批；单条超限独占 `1`-item 批并仅对该批开 `EnableTools: true`（`MaxTurns = 4`）+ 未展开指针。
5. **按包精准实证钳制与 `PendingEmpiricalFailure` 空响应双向闭环**
   - *正例*：包 A 的 `20` 条修复及配对单测全绿，仅包 B `1` 个嵌套沙箱测试报错 → 包 A 全部 `fixed` 退出下轮验证包，消除 **`66` 个冗余重审包**；修好包 B 后提交 `responses: []` → 触发 `0` Token 沙箱重验全绿 → 清零 `PendingEmpiricalFailure` 并 `APPROVED / exit 0`。
   - *反例*：包 B 回归测试失败且无关联开放 **Finding**，随后提交未修复的空 `responses: []` → 若仅看 `BlockingOpen == 0` 会假绿，若不重跑实证会永久死锁，若无会话级打击计数则无法触发停滞升级 → **Guard**：持久化 `PendingEmpiricalFailure=true` 与 `PendingEmpiricalFailureStrikes`，在 `len(eligible)==0` 时强制重验并递增计数，未修维持 `ACTIVE / exit 10`；达 `StalledFixLimit` 升级 `ESCALATED / exit 20`（`empirical_verification_stalled`）并可通过省略 `finding_id` 的会话级 `cr resolve` 收口。
6. **多透镜聚簇下的问题级豁免抑制与混合锚点隔离**
   - *正例*：`abl-02` 中 `security` + `architecture` 共报 `local-cli-trust-boundary`（同锚点 `MatchedExemptionIDs` 一致）→ 簇顶置绑定豁免后按问题级原子移除合并 **Finding**。
   - *反例*：同函数内第 `45` 行命中豁免而第 `180` 行存在真实命令注入 → 若按宽泛 `Symbol` 合并为 `45–180` 单簇再原子删除会误吞真漏洞 → **Guard**：预处理禁止合并 `MatchedExemptionIDs` 不同的候选；后置守卫要求 `[StartLine, EndLine]` 落在行级豁免锚点窗口内，仅抑制第 `45` 行、第 `180` 行 `100%` 存活。

### 2. `1x` 与 `5x` 全流程 Token / 成本与单位美元产出总账（峰时口径，低谷产出翻 `2x`）

| 场景 / 阶段 | 现状（实测） | 优化后（待实测验证的估算） | 变化与单位产出跃升 |
| :--- | :--- | :--- | :--- |
| **`1x` 常规变更**（`~120–150 KiB`，`2` 轮闭环） | **`$0.42–$0.62`**（`~8–10 条阻塞/$1`） | **`~$0.14–$0.22`**（零规范仓再降 `~20%`） | 降幅 **`~60%–65%`**，效率 **`~18–24 条/$1`**（`~2.5x`） |
| **`5x` 样本 A** — 阶段 1 静态分片波 | `$2.5915`（`correctness $1.26` + `standards $0.86` + `simplification $0.47`） | **`~$0.90–$1.15`**（装箱合片 + `simplification` `EffortNone` + `standards` 去坏味道/文档零工具） | 预计省 **`~$1.45–$1.70`** |
| **`5x` 样本 A** — 阶段 2 全局透镜 | `$0.5381`（`architecture $0.42` + `verification $0.06` + `spec $0.05`） | **`~$0.26–$0.33`**（Stage D 收窄 + 补齐窗口表 + `spec` 渐进内联） | 预计省 **`~$0.21–$0.28`** |
| **`5x` 样本 A** — 阶段 3 零工具收尾 | `EffortHigh` 撞死 `240 s` 超时（含在失败损耗 `$0.0728` 内） | **`EffortMedium`** 稳态收尾（`15–30 s` 落盘） | 消除 `4m` 尾延迟与双倍沉没 |
| **`5x` 样本 A** — 阶段 4 Round 1 **Lead Reviewer** | `$0.3917`（`793 KB` `R0`、`10` 批） | **`~$0.14–$0.18`**（`<shared_evidence>` + 前置噪音漏斗、`~4–5` 批） | 预计省 **`~$0.21–$0.25`** |
| **`5x` 样本 A** — 阶段 5 Round 2..N | `$0.3674`（R2 `2.00 MB` + `66` 个连坐冗余包，`5` 轮） | **`~$0.04–$0.07`**（`<shared_evidence>` + 按包精准钳制、`2–3` 轮） | 预计省 **`~$0.30–$0.33`** |
| **`5x` 样本 A 合计（`27` 阻塞）** | **`$3.8889`**（**`6.94 条阻塞/$1`**） | **`~$1.38–$1.73`**（低谷 `~$0.69–$0.87`） | 降 **`55%–65%`** → **`~15.6–19.5 条/$1`** |
| **`5x` 样本 B 合计（`34` 阻塞）** | **`$5.2745`**（**`6.45 条阻塞/$1`**） | **`~$1.95–$2.45`**（低谷 `~$0.98–$1.23`） | 降 **`54%–63%`** → **`~13.9–17.4 条/$1`** |

---

## 五、新方案的缺点、失效边界与工程代价

1. **分片密度提升带来注意力早停与超时爆炸半径扩大**：Tier A 中位分片升至 `42–48 KiB`（Tier S 升至 `64–72 KiB`）后，单次调用承载 `2x–3x` 文件量，抓出前 `2–3` 个显眼缺陷后对尾部次生边界缺陷存在轻微早停满足偏差，且单次 `600 s` 超时波及文件数从 `1–2` 个扩大至 `8–12` 个。
2. **推理降档的跨后端收益不对称与软停机局限**：`ReasoningEffortNone` 跨后端确定性归零思考 Token，但普通文档 `standards` 会失去跨章节深层一致性推演能力；`ReasoningEffortMedium` 在原生 Claude / `agy` 上可限流，但在忽略 `effort` 参数的 DeepSeek Anthropic 兼容端点上仍可能产生 `20K–30K` 思考 Token（单遍停机契约仅为软约束，无法取代 API 硬上限）。
3. **`<shared_evidence>` 外键寻址的跨距注意力税**：顶层共享表 + 外键引用要求零工具 **Lead Reviewer** 在首尾之间做跨距映射；若未来对纯 `light` 簇启用较弱小模型，批宽超过 `15` 项时存在引用张冠李戴风险。
4. **多语言存量源码维持 `Complete=false`**：坚守 `CGO_ENABLED=0`（不引入 CGO Tree-sitter）前提下，Python/TS/Rust 存量修改无法静态穷举跨文件 `1-hop` 调用点，收敛速度仍弱于 Go 仓。
5. **前置 `advisory` 截断与 `architecture` 收窄的极窄盲区**：Go 侧前置截断无法把分散在 `15` 个文件中的弱重复模式归纳为 `1` 条系统性建议；`architecture` 收窄后，同包内无直接符号调用边（例如依赖包级隐式全局变量初始化顺序）的跨分片耦合属于极窄边缘，需依赖同包优先装箱与 `wave_anchor` 缓解。
6. **深度裁剪内置 `vendored/simplification/SKILL.md` 增加上游快照同步维护成本**：删去上游 `ponytail` 的 `Spec`、跨文件调用与冗余伴生段落后，内置文件与上游 `DietrichGebert/ponytail` 的文本差异变大，后续同步上游版本时必须依赖 `lens_test.go` 的固化去壳不变量断言防止已删条款回流。

---

## 六、决策意见与分阶段落地建议

### 1. 总体决策

**全面放弃逐洞修补，以“五项正交机制”作为 `Spec 22` 的唯一设计基线，保持 `config.yaml` 零新增配置键**。按 `CODING_STANDARDS.md §1` 顺序先更新/新增 ADR（细化 `ADR-0007`/`ADR-0010`/`ADR-0012`）与 `docs/specs/22-.../spec.md`，再拆解工单进入编码。

### 2. 六项关键权衡的硬拍板

| 权衡议题 | 推荐拍板 | 以何代价换取何收益 |
| :--- | :--- | :--- |
| **动态装箱水位** | 采用四档模型能力表（封顶 **`72/88 KiB eff` / `12` 文件**；DeepSeek 属 Tier A **`48/64 KiB` / `8` 文件**），全静态波共享唯一分片树（取最小值） | 放弃 `1M` 窗口极限满载与各透镜独立切分，换取注意力集中度、超时隔离与 `75%+` 跨透镜前缀缓存 |
| **`simplification` 处置** | 直接裁剪内置 `SKILL.md`/`ponytail/SKILL.md` 至单一职责 + **默认开启并锁死“零工具 + `EffortNone`”**（`~$0.02–$0.03`/大 PR）；若用户明确追求极致极简，亦可随时配置 `enabled: false` | 承担少量上游快照同步差异维护成本，换取彻底消除跨轴互搏、`max_turns` 撞墙与 `12%–15%` 无效账单 |
| **`standards` 与 `architecture`** | `standards` 仅审成文规范与 `rule` **Precedent**（零规范仓 `0` tok 跳过，禁回溯翻旧 `Spec`）；**在 `Spec 22` 正式启动 `architecture` Stage D 收窄** | 放弃无成文规范仓的通用坏味道 `advisory`，换取 `standards` 产出密度 `~5x` 与 `architecture` 跨边界纯度 `>= 80%` |
| **推理关闭底线** | `EffortNone` 严格限定在 `simplification` 与非 `T0` 普通文档 `standards`；`zero_tool_retry.go` 降 `Medium`；**主缺陷透镜 `correctness`/`security`/`architecture`/`verification` 禁开 `None`** | 放弃对主防线激进归零思考的短期省钱诱惑，守住核心独有硬代码缺陷召回 |
| **共享证据批宽** | 单批硬锁 **`<= 64 KiB eff` 且决策项 `<= 15` 个**，外键强制带可读 `path:start-end`；**保持 `leadPureLightClusterDowngradeEnabled = false`** | 多切少量批次换取跨距寻址零歧义，杜绝未校准前小模型削弱强结论 |
| **多语言与按包钳制** | 非 Go 存量源码维持 `Complete=false` + `2` 轮；实证钳制按包放行 `fixed`，会话级 `HardFailure` 仍硬阻断 `APPROVED` | 宁慢勿盲、宁严勿漏绿，消除 `66` 个跨轮冗余验证包 |

### 3. 两步走演进路线

- **第一步（`Spec 22` 主体：高确定性结构止血 + 基准红线清零）**：
  一次落地**机制一**（四档共享分片树编译态装箱 + `window.go` 补全 + 产物类别完备度 + `spec` 渐进内联）、**机制二**（`simplification` 单一职责去壳瘦身 + `standards` 零规范仓自动跳过 + `architecture` Stage D 收窄）、**机制三**（分级推理 + 单遍停机 + `zero_tool_retry.go` 降 `Medium`）、**机制四**（`<shared_evidence>` 统一收口 R1/R2/重放/遥测）与**机制五**（前置风险守恒漏斗 + 问题级豁免原子抑制修复 `abl-01`/`abl-02`/`learn-02` + 按包精准实证钳制 + `runBoundedSkillLens`/计量接缝/沙箱预检）。
- **第二步（人类单次 live 探针与异构模型校准）**：
  所有付费或耗配额的 `cr eval` 与大改动复测继续严格由人类执行。取得第一步实测数据后，再评估：① 不同 Runner 后端对 `correctness` 隐藏思考的硬上限能力；② `adv-03`/`arch-03` ADR 免疫极性微调；③ 异构 `heavy`/`light` 模型下是否开启 `leadPureLightClusterDowngradeEnabled`。

---

## 七、验证与防退化测试体系（Testing & Anti-Regression Gates）

由于本轮改动同时触及装箱、内置提示词裁剪、推理档位、`<shared_evidence>` 证据结构与多轮实证门禁，传统 Mock 单测只能验证 Go 代码逻辑正确，无法验证大模型在高密度分片和外键引用下是否出现漏报（早停满足偏差 / 跨距引用张冠李戴）。因此遵循 [CODING_STANDARDS.md](../CODING_STANDARDS.md) §4 与 [test-plan.md](./test-plan.md) 的分层测试原则，以及“付费/耗配额运行严格由人类执行”红线，采用 **“两层 `$0` 离线确定性锁死 + 三步由浅入深的人工实测漏斗”** 作为后续拆解 `Spec 22` `Testing Decisions` 的直接依据：

### 1. 层一：顶层 CLI 主接缝（`ScriptedRunner`）的 6 组离线硬不变量测试（`$0.00`，`< 15 s`）

在 `make lint`（含 `nilaway` 与 `internal/docscheck`）通过后，通过顶层 CLI 入口 + `RepoFixture` + `ScriptedRunner` 捕获真实发往外部进程的 `RunRequest`，逐项锁死预期行为与防回退红线：

1. **动态装箱与跨透镜前缀缓存不变量**：注入 `200k` / `128k`（含 `deepseek-*`）/ `64k` / `32k` 模型配置，验证分片数与有效字节严格落在四档水位内，且 `.md`/`.yaml` 等无调用边产物标为 `Complete=true`；当 `correctness` 配 `200k`、`standards` 配 `64k` 等异构组合时，断言同分片两路 `RunRequest.Prompt` 在 `<cr_lens_instructions>` 之前的**公共前缀字节 `100%` 逐字全等**（证明共享唯一分片树生效）；非 Go 源码（`.ts`/`.py` 存量修改及新增）即便预装 `FullBody`，`Complete` **恒为 `false`**（fail-closed）；Go 新增文件仅在无分片外未装入静态引用时为 `true`；合片不得触发 `Complete: true → false` 退化。
2. **透镜去壳瘦身、四类 `LensResolvedSource` 双轨兼容与零规范仓跳过不变量**：在 `internal/lens/lens_test.go` 固化断言，锁死内置 `simplification` 已剔除 `Out of Scope`、`Read the companion ponytail/SKILL.md`、`Before you write` 等冗余/跨界词条（防上游快照同步回流），同时保留 `Never cut:`、`shortcut:` 与“导出符号/带 `<cr_callers>`/`<cr_unexpanded>` 指针禁判死代码”规则；仅 `protocol.LensResolvedVendored` 强锁 `DisableTools: true` + `EffortNone`，`LensResolvedRepo` 与 `LensResolvedExternal` 挂载的 `SKILL.md` 保持 `EffortNone` + `<cr_execution_override>` 压制读 `Spec` 但不强锁只读工具，`LensResolvedNativeCmd` 走原生命令执行器；在仓库级 `CanonicalDocs` 为空且无 `rule` **Precedent** 的临时裸仓上，`simplification` 启用时 `standards` 记 `skipped`（`no_documented_standards`、`0` 次调用），关闭时回退 `EffortNone`。
3. **推理档位与零工具收尾降档不变量**：内置 `simplification` 与非 `T0` 普通文档 `standards` 调度 `Effort: None` + `DisableTools: true`；`correctness`/`security`/`architecture`/`verification` 绝不出现 `Effort: None`；`prompt_schema_version` 递增至 `3` 且使 `v2` 缓存失效；初审透镜与 Round 2 `spec` 增量重审触发 `ErrMaxTurns` 时，均统一经由 `runBoundedSkillLens` 发起一次 `DisableTools: true` + **`Effort: Medium`** 的收尾重试。
4. **`<shared_evidence>` 每批 `1x`-Emit、多批合并与超限兜底不变量**：构造同包 `25` 条未闭环阻塞 **Finding** + `150 KiB` `DeltaDiff` + `38 KiB` 测试输出的 `cr reply`，断言拆分为不相交批次（每批 `<= 64 KiB eff` 且 `<= 15` 项），且**每个实际发出批次的 `Prompt` 内**任一被引用 `delta_slice` / `r0_slice` / `<cr_empirical_test_run>` 正文 **`strings.Count == 1`**；孤立 hunk 仅扫一次且跨批合并去重；单条巨型 Finding 超 `64 KiB eff` 独占 `1`-item 批并开启只读工具（`MaxTurns = 4`）+ 未展开指针；`candidate-clusters.json` 支持 `snapshot_version: 2` 并兼容 `v1`；`events.jsonl` 的 `prompt_ledger_bytes` 不再混入验证包/共享证据字节；`outcomes.jsonl` 的 `(total_input_tokens, total_output_tokens)` 严格等于同会话全部 `runner_invocation` 求和。
5. **前置漏斗风险守恒与混合锚点豁免原子抑制不变量**：复现 `abl-02`（`security` + `architecture` 共报同一豁免锚点），断言合并阻塞 **Finding** 被整条原子移除；同函数第 `45` 行命中豁免而第 `180` 行存在真实命令注入时，预处理拒绝合并且后置守卫校验锚点窗口，第 `45` 行抑制而**第 `180` 行阻塞 `100%` 存活**；向 `100` 条单透镜 `simplification` 噪音混入 `1` 条 `correctness` 标为 `advisory` 的空指针候选与 `1` 条双透镜共指 `advisory` 候选，断言前置截断后两条受保护簇 `100%` 送达主审。
6. **结构化按包精准实证钳制与 `PendingEmpiricalFailure` 防假绿/防死锁红线**：构造 `pkg/a`（结构化 `PassedScopes` 全绿）与 `pkg/b`（`FailedScopes` 失败）执行 `cr reply`，断言 `pkg/a` 转为 `fixed` 且下轮不再生成验证包，而 `UnattributedFailure` / `[build failed]` 一律 fail-closed 钳制为 `partial`；当全部开放 **Finding** 均属 `pkg/a` 已绿关闭但 `pkg/b` 失败时，持久化 `PendingEmpiricalFailure=true` 与 `PendingEmpiricalFailureStrikes=1` 返回 `exit 10`（`ACTIVE`）；随后提交未修复的空 `responses: []` 仍强制重验并递增计数维持 `exit 10`，达 `StalledFixLimit` 升级 `exit 20`（`empirical_verification_stalled`）且可经省略 `finding_id` 的会话级 `cr resolve`（`uphold` 清计数回 `ACTIVE` / `overrule`/`exempt` 豁免收敛），修复 `pkg/b` 后再提交空 `responses: []` 则三字段清零并收敛 `exit 0`（`APPROVED`）。

### 2. 层二：历史大补丁与脱敏语料的零 Token 离线回测（`$0.00`，`< 3 s`）

锚定公开仓库已提交区间（样本 B `0fd065c..9ce96d3` `142` 文件；样本 A 定稿提交 `221cfd1..c7345f9` `88` 文件；CI shallow clone 缺历史对象时显式跳过除非设 `CR_REQUIRE_HISTORY_BENCH=1`）并采用**双轨预编译语料**执行确定性基准测试：
- **装箱分布与确定性编译复杂度**：断言 Tier A 下样本 B 分片数 `<= 32`、样本 A 定稿 `221cfd1..c7345f9` `<= 22`，同层无成串 `< 16 KiB` 碎片；以**单趟确定性编译计数断言**（各文件 AST/作用域线性解析、无 $O(N^2)$ 裂变重编译，并设 `< 5 s` 安全超时）取代易抖动的墙钟 `context_compile_ms` 比较。
- **CI 必跑脱敏夹具 + 独立卫生测试 + 可选本机全量复核**：将脱敏精简版 `161` 报告候选簇与 `34` 条阻塞锚点夹具提交至 `testdata/prepass/`，由独立单测 `TestPrepassFixtureHygiene` 扫描全部文件确保零 `sess_\d{8}_\d+`、零 `.cr/repos/`、零 `/(Users|home)/` 与本机路径（因 `internal/docscheck` 仅扫描 `docs/`）；CI/`make test` 每次 `100%` 必跑不跳过，并支持可选环境变量 `CR_CAPTURE_CORPUS_DIR` 指向本机完整捕获目录复核；断言 ① `candidate-clusters.json <= 512 KiB`（`snapshot_version: 2`）；② 批次数 `10 → <= 5`；③ **原定稿全部 `34` 条真实阻塞 Finding 对应的原始候选簇 `100%` 保留在入批列表中（零误删真阻塞）**。

### 3. 层三：三步人工实测漏斗（`Status: ready-for-human`）

离线两层全绿后，由人类按成本从低到高分三步放行（任一步未达标即停下修正）：

| 步骤 | 实测内容与检验盲区 | 预估峰时成本（低谷减半） | 硬性通过判准（Pass / Fail Gate） |
| :--- | :--- | :---: | :--- |
| **Step 1：主审单点离线重放** | 通过 `//go:build live_runner` 入口 `TestLiveReplayRound1LeadFromCapture` 配合 `CR_CAPTURE_CORPUS_DIR` 与 `CR_REPLAY_GROUND_TRUTH` 组装 `TreeFS`/`OldTreeFS`/`NetDiff`/`CanonicalDocs`，仅重跑新版 `<shared_evidence>` Round 1 **Lead Reviewer** | **`~$0.05–$0.08`**（~2 min） | 对比 `34` 条阻塞基线：核心硬代码缺陷簇召回保持率 `>= 95%`，近重复对率 `< 5%`，无外键错配 |
| **Step 2：`cr eval` + 2 个新增盲区探针** | 在**原生终端（非嵌套外层 Agent 沙箱；否则存在 `requires_exec_probe`/实证 `reply` 用例时付费前直接 `exit 1`）**跑 `cr eval --baseline <baseline.json> --allow-known-failures adv-03-valid-adr-rebuttal,arch-03-immunized-adr-tradeoff`（扩展 `BaselineComparison` 产出 `regressed_cases` 与 `newly_passed_cases`；`SuiteReport` 产出 `allowed_boundary_failures`/`unexpected_failures`/`acceptance_passed`/`acceptance_gate_failures`/`case_gate_breakdown`，默认严格 `passed` 与退出码不变），并新增下述 2 个合成探针 | **`~$0.45–$0.65`**（~15–20 min） | ① `len(baseline.regressed_cases) == 0` 且 `baseline.parity_passed == true`；② `abl-01`/`abl-02`/`learn-02`/`pos-05` + `2` 新探针 + `neg-01..03`（零导出符号误报）`100%` 通过（总通过 `>= 21/23`）；③ 强制阈值全绿（`recall >= 85%`、`exec_probe_recall == 100%`、`precedent_ablation_suppression == 100%`、`precedent_rule_hit_rate == 100%`、`learn_*` 达标、`hollow_rebuttal_rejection == 100%`、`delta_scope_lock_clean == 100%`）；④ `unexpected_failures == []`、`acceptance_gate_failures == []`、`acceptance_passed == true` 且 CLI `exit 0`，`allowed_boundary_failures` 仅含允许的 ADR 极性边界 case 并单列记录 `case_gate_breakdown` |
| **Step 3：单次 `5x` 封版复测** | 在 `0fd065c..9ce96d3`（或 `221cfd1..c7345f9`）做端到端验收 | **`~$1.50–$2.20`**（~30–40 min） | ① 成本较基线降 `>= 45%`（`>= 13 条阻塞/$1`）；② 静态触顶率 `<= 2%`；③ 干净片无 `> 50K` 思考长尾且 `0` 次收尾超时；④ `arch_cross_boundary_rate >= 75%` |

**Step 2 必补的 2 个新方案盲区探针**（写入 `testdata/eval/`）：
1. **高密度分片“首尾双缺陷抗早停”探针**（检验分片变密 + 单遍停机是否提前收工）：构造 `~45–55 KiB`、`7–8` 个同包文件的单分片，在第 `1` 个文件开头放明显逻辑缺陷、在第 `8` 个文件末尾放隐蔽边界缺陷，必须**同时命中首尾两处 `must_catch` 锚点**。
2. **`architecture` Stage D “跨分片 1-hop 契约破损移交”探针**（检验收窄后是否出现职责真空与重复阻塞）：修改 `pkg/a` 函数返回语义令落在另一分片的 `pkg/b` 调用方出错，断言 `correctness` 依托全仓 `ctxpack` `R1` `100%` 捕获该 `must_catch`，**且 `architecture` 不对该纯 `1-hop` 实现细节重复报阻塞**。

---

## 自证伪回执

- **[P1 概念与边界]**：将 `12` 个全链路表象收敛为 `5` 个正交机制，零新增 `config.yaml` 键、零新增 `Finding.status` 枚举；不跨仓缝合 Fowler 12 坏味道（严守 `ADR-0007`），内置 `simplification/SKILL.md` 直接去冗余而保留 `<cr_execution_override>` 兼容外部原版 `skill:`，严守 `CGO_ENABLED=0` 与 `ADR-0008` 临时沙箱隔离。
- **[P2 不变量与状态演进]**：① 全波静态透镜共享唯一分片树防缓存跌至 `0%`；② `simplification` 禁把导出符号或带 `<cr_callers>`/`<cr_unexpanded>` 指针函数判死代码；③ 问题级豁免原子抑制强制校验锚点重叠防同文件异行漏洞被误吞；④ 按包精准实证钳制保留会话级 `HardFailure` 阻断 `APPROVED` 防破损构建假绿；⑤ Round 2..N 超限拆批不截尾。
- **[P3 规模算账与最坏退化]**：以可复现样本 A（`$3.8889`、`6.94/$1`）与样本 B（`$5.2745`、`6.45/$1`）建立单位美元产出基线，揭示 `~73%` 隐藏思考、零工具重试双倍超时、`66` 个连坐验证包与 `standards` `22` 条独有阻塞结构；四档封顶 `72/88 KiB eff` 兼顾吞吐与超时隔离，预计 `1x`/`5x` 单位产出提升 **`2.2x–2.7x`**。
- **[P4 故障隔离与可诊断性]**：`<shared_evidence>` 与 `<findings_ledger>` 解耦修正 `prompt_ledger_bytes` 并恢复 `candidate-clusters.json` 重放捕获；`runBoundedSkillLens` 与 `BuildOutcome` 补齐收尾与全量计量；`lens_test.go` 固化精简版 `simplification` 去壳断言防止上游同步回流；嵌套 Seatbelt 改为前置诊断报错而非削弱沙箱。
- **已免疫显式权衡（Fixed Point）**：接受封顶 `88 KiB eff` 放弃 `1M` 窗口极限满载；接受非 Go 存量源码维持 `Complete=false` + `2` 轮；接受主缺陷透镜禁开 `EffortNone`、`leadPureLightClusterDowngradeEnabled` 保持 `false` 直至异构校准，以及深度裁剪 `vendored/simplification` 带来的同步差异维护成本。
