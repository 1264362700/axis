---
name: release-pipeline
description: Pipeline 模式示例：带检查点门禁的四阶段发布前流水线（进度清单 → 脚本预检 → 审稿把关 → 交付汇总）。
---

# 发布前质量检查流水线（Pipeline）

当用户要求“发版前检查”、“跑一遍发布流水线”或“做上线前全量验收”时启用本技能。必须严格按顺序执行全部阶段，前一步门禁未通过时严禁进入下一步。

## 强制四阶段工作流
1. **阶段一 · 建立检查点清单**
   - 调用 `load_skill(name="release-pipeline", file="references/release-gates.md")` 了解各门禁通过标准。
   - 调用 `update_steps` 创建 4 个步骤并将第 1 步置为 `in_progress`。
2. **阶段二 · 脚本自动化预检（门禁 1）**
   - 调用 `run_skill_script(name="release-pipeline", script="scripts/preflight.ps1")` 执行静态检查与工作区状态核验。
   - 若脚本返回失败或 `[PREFLIGHT FAIL]`，立即停止后续阶段并报告阻塞项。
3. **阶段三 · 只读审稿门禁（门禁 2）**
   - 派发 `reviewer` 子智能体，要求其加载 `go-code-reviewer` 技能对当前工作区改动做只读审查。
   - 若审稿结论为 `[REJECT]`，必须先修复高危问题并重跑门禁，禁止跳过。
4. **阶段四 · 汇总交付**
   - 更新 `update_steps` 全部为 `done`，结合各门禁实测输出给出最终放行/阻塞结论。
