---
name: go-agent-conventions
description: Tool Wrapper 模式示例：在本 Go Agent 仓库编写或修改 Go 代码时，按需加载架构约定、路径安全与风控规则。
---

# Go Agent 仓库开发规范（Tool Wrapper）

当你在本仓库（`agent/`、`bootstrap/`、`plugins/`、`server/`）编写、重构或调试 Go 代码时，必须遵循本仓库的核心工程约定。

## 执行步骤
1. 调用 `load_skill(name="go-agent-conventions", file="references/architecture-rules.md")` 读取完整架构与安全红线。
2. 严禁跳过 `references/architecture-rules.md` 直接修改 `agent/policy.go`、`agent/exec.go` 或 `plugins/` 下的核心文件。
3. 修改完成后，使用 `go test ./...` 或对应包测试验证无回归。
