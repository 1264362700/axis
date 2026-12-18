---
name: release-note-generator
description: Generator 模式示例：基于固定模板生成格式一致的版本变更说明（Release Notes）或 PR 摘要。
---

# 版本变更说明生成器（Generator）

当用户要求生成 Release Notes、版本更新日志、变更摘要或 PR 说明时启用本技能。

## 强制要求
1. **先读模板再生成**：首先调用 `load_skill(name="release-note-generator", file="assets/release-note-template.md")` 获取标准输出骨架。
2. **严格对齐章节**：必须保留模板中的全部一级与二级标题，不得擅自增删或改名；某项无内容时明确填写 `无`。
3. **事实依据**：所有改动条目必须来自实际 `git log` / `git diff` 或工具返回结果，严禁编造未验证的变更。
