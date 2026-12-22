# Review Lens 严格 1:1 挂载上游 SOTA Skill、内置去壳基线并支持快照隔离沙箱动手证伪

为使各审查维度直接继承开源社区顶尖实践、避免自行缝合或缩写提示词造成质量劣化，我们决定遵循严格的 `1 Review Lens = 1 单一上游 SOTA Skill` 映射原则（支持单 Skill 按子轴挂载如 `code-review` 的 `spec` / `standards`，以及伴生原则只读协同挂载如 `pstack` 的 `interrogate` + `principle-prove-it-works`）：运行期全程零联网，**默认使用编译嵌入二进制的构建期静态去壳留核（Shell-Stripped）锁定快照**（不自动抢占宿主 `~/.agents/skills/` 中的交互式同名技能，避免误撞与噪音）；用户可通过 `<CR_HOME>/lenses/<id>.md` 定制 `cr` 专属透镜，并在配置中通过**正交的 `skill`（指令源）与 `command`（执行器进程）**按需显式挂载外部 Skill 或原生/自定义 CLI 命令；由 `cr` 顶层引擎统一接管无侵入快照补丁、四级全仓广谱规格嗅探、本仓规范/命中路径 **Precedent**/Linter/项目信任边界以及测试拓扑的预编译注入，通过 `--add-dir` 只读挂载透镜附属 `references/` 知识树供按需懒加载查阅，外层包裹非交互执行信封并保留原生 Markdown 输出交由 **Lead Reviewer** 统一归一化仲裁；同时，针对实证类 `verification` **Review Lens**（挂载 `backnotprop/pstack` 的 `interrogate` + `principle-prove-it-works`），基于当轮无侵入快照 `TreeSHA` 在系统临时目录派生一次性无外网隔离沙箱副本，结合预编译的窄作用域受影响测试拓扑，允许其独立编译、跑单测并编写一次性对抗探针“动手证伪”（仅真实运行失败证实的问题得以存活），在严保开发者真实工作区 100% 零污染的前提下消除纯静态阅读盲区。

## Considered Options

- **自维护或跨仓库拼凑混合透镜提示词**：破坏 `.agents/skills/<skill-name>/` 的 1:1 目录覆盖语义，且对透镜强加 JSON Schema 易压制模型深度推理。
- **直接裸跑未去壳且仅挂载原始代码仓的交互式 `SKILL.md`**：易触发私有辅助脚本缺失、交互反问挂起、原地改写工作区文件、漏审未追踪新文件、误判本地 CLI 信任边界或盲跑全量慢测试超时。
- **所有透镜一律纯静态只读看代码**：无法发现并发竞态、边界崩溃或永真假断言单测，也无法独立动手证伪 **Author Agent** 的自证测试摘要。
- **运行期提供 `cr lens sync` 联网拉取上游最新 Skill**：与 `npx skills` 重复建设，且未经离线黄金评测集门禁把关的上游即时变更可能引发线上质量退化。
