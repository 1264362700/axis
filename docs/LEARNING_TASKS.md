# Go AI Agent 学习任务与进阶路线

本项目旨在基于 Go 语言从零实现工业级 AI Agent，涵盖从纯文本会话到 Function Calling（工具调用）插件化架构的演进。

---

## 阶段一：基础会话与上下文管理（已掌握）

### 核心成果（对应 `agent1.go`）
- [x] **环境变量与配置**：利用 `godotenv` 解析 `API_KEY`、`BASE_URL`、`MODEL`。
- [x] **Chat API 请求**：封装标准 HTTP POST 请求与 Context 超时控制（`60s`）。
- [x] **基础上下文记忆**：维护 `Messages` 切片（`system`、`user`、`assistant`），支持持续对话。
- [x] **CLI 交互循环**：使用 `bufio.Scanner` 实现终端交互式问答。

---

## 阶段二：Function Calling 插件化架构（当前阶段）

### 核心成果（对应 `agent2.go` + `agent/` + `plugins/`）
- [x] **接口契约设计**：抽象 `Tool` 接口（`Definition()` 与 `Execute(arguments string)`）。
- [x] **插件注册中心**：实现 `ToolRegistry`，管理已注册工具并防重。
- [x] **JSON Schema 工具声明**：在 `Calculator` 中实现标准 JSON Schema 传参规范。
- [x] **工具调用决策识别**：捕获大模型返回的 `tool_calls`。

### 踩坑复盘与要点纪律
1. **JSON 标签必须严格小写/下划线**：
   - `ToolDefinition` 的 `name`、`description`、`parameters` 必须显式声明 tag，否则序列化为大写引发 `400 BadRequest`。
   - `ToolCallID` 必须对应 `tool_call_id`；`ToolChoice` 必须对应 `tool_choice`。
2. **Type 必须为小写 `"function"`**：大写 `"Function"` 会导致接口不识别。
3. **闭环上下文三要素**：
   - 第一次模型回复（包含 `tool_calls` 的 Assistant 消息）必须放入上下文。
   - 本地工具执行结果构造为 `role: "tool"` + `tool_call_id: call.ID` 放入上下文。
   - 携带完整上下文发起第二次 `sendMessage`，由大模型生成最终自然语言回答。

---

## 阶段三：核心引擎进阶（已全部掌握 ✅）

### 任务 1：多步推理与循环工具调用（ReAct 闭环）
- [x] **目标**：支持大模型在一个问题中多次连续调用工具，设置 `MaxStep` 熔断上限防止死循环。

### 任务 2：多工具与并发执行
- [x] **目标**：使用 `sync.WaitGroup` + 预分配切片实现多工具并发调度，确保无数据竞态。

### 任务 3：流式输出（SSE / Stream）
- [x] **目标**：开启 `stream: true`，实现逐字打字机输出与流式 `tool_calls` JSON 碎片拼图重组。

### 任务 4：错误自愈机制（Error Feedback）
- [x] **目标**：插件执行报错时不中断进程，将错误信息作为 `tool` 结果回传给模型，触发自我修正。

### 任务 5：上下文窗口管理与交互优化
- [x] **目标**：实现双指针 `trimMessage()` 安全修剪历史记录（保留 `system` 且不破坏 `tool_calls` 成对关系），接入 `readline` 与 `glamour` 终端排版。

---

## 阶段四：实战生产力工具扩展（已完成 ✅）

- [x] **本地文件沙箱助手（`read_file` / `list_dir`）**：读取指定工作区内的文件与目录，重点掌握路径安全校验（防止越权访问系统敏感目录）。
- [x] **联网信息获取插件（HTTP Client）**：接入免 Key 公网 API（如天气接口 `wttr.in`）或网页正文抓取，处理网络超时与数据清洗。
- [x] **受控终端命令执行（`run_command`）**：支持白名单命令执行（如 `git status`、`go test`），实现代码检查与测试闭环。

---

## 阶段五：记忆工程与知识库（RAG & Memory）

- [x] **持久化长期记忆**：将 `a.Messages` 持久化至 JSON，存放在 `~/.goagent/sessions`，支持多会话管理（`/new`、`/list`、`/load`、`/delete`、`/help`）。`agent/memory.go` + `agent.go` EnableMemorySupport。
- [x] **上下文摘要压缩（Summarization）**：触发修剪时自动调用大模型总结老对话为“前情提要”注入 `system`。`agent/summarize.go` + `TrimWithSummary`，失败自动退化为普通修剪。
- [x] **轻量级 RAG（检索增强生成）**：文档切分（段落+字节上限）+ Embedding 向量化（OpenAI 兼容 `/v1/embeddings`）+ 余弦相似度检索。向量服务不可用时自动退化为 TF-IDF 检索，保证离线可用。`agent/rag.go`：`RAGStore`、`OpenAIEmbeddingService`、chunk 切分、双路径检索、系统消息注入并替换旧 RAG 消息。单元测试通过。

---

## 阶段六：前沿协议与多智能体架构（Multi-Agent & MCP）

- [x] **多智能体协同（Multi-Agent）**：主从派发模式（Orchestrator-Workers）。`agent/multiagent.go`：`SubAgentTool` 把子 Agent 包装成工具注册进主 Agent，主模型通过 Function Calling 决定派发；默认专家团 researcher/coder/reviewer 各有人设 system prompt；子 Agent 继承模型配置与普通插件，但不继承 SubAgentTool（防递归）、不继承记忆与 RAG（即用即弃）；主循环的 WaitGroup 并发调度使多个子 Agent 并行执行；子 Agent 失败时错误回传主模型触发自我修正；单任务 180s 超时熔断。单元测试覆盖防递归、参数校验、端到端派发（mock LLM SSE）与配置隔离。
- [x] **接入 MCP（Model Context Protocol）协议**：对接 mark3labs/mcp-go SDK（stdio 传输，JSON-RPC）。`agent/mcp.go`：`NewStdioMCPClient` 启动服务端进程并完成 initialize → tools/list 握手；`MCPToolWrapper` 把服务端工具包装成本地 `tool.Tool` 注册进主 Agent 注册中心；`Agent.EnableMCP(command, args...)` 接入。`main.go` 读取 `MCP_COMMAND` / `MCP_ARGS` 环境变量自动启用。单元测试 `agent/mcp_test.go` 覆盖初始化握手、工具列表、工具调用、空参、超时熔断（mock MCPCaller）；`agent/testdata/mock_mcp_server/` 为 stdio JSON-RPC mock 服务端。`go vet` / `go test` / `go build` 全部通过。
- [x] **可观测性与评估**：`agent/metrics.go` 线程安全统计 LLM 请求次数、失败数、Prompt/Completion/Total Token 消耗（SSE `stream_options.include_usage`）、平均延迟与各工具调用次数/成功率/平均耗时；CLI `/stats` 与 Web/Desktop 指标弹窗实时展示。

---

## 阶段七：工程化收口与统一 UI 升级（已完成 ✅）

- [x] **P0 核心引擎修复**：`tool.Tool` 透传 `context.Context` 消除 goroutine 泄漏；`agent/request.go` 合并流式/非流式、严格校验 HTTP 状态码、复用 `a.Client`；`agent/multiagent.go` 真正注入专家 `SystemPrompt`、按角色最小权限分配工具集并继承 `OnToolConfirm`/`OnToolEvent`。
- [x] **P1 智能度与安全加固**：`agent/prompt.go` 注入环境与协作规范；`agent/rag.go` 增加相似度阈值过滤并工具化为 `search_knowledge`；`agent/summarize.go` 引入 Token 预算触发摘要并剥离持久化大体积 Base64；`plugins/filesandbox.go` 增加 `EvalSymlinks` 防符号链接逃逸，`plugins/runcommand.go` 默认移除通用 shell 解释器。
- [x] **P2 统一装配与高颜值 UI**：`bootstrap/bootstrap.go` 消除 CLI/Web/Desktop 三端重复装配；`ui/` + `server/server.go` 实现 Web 与 Desktop 100% 一致的深/浅双主题界面、Markdown/代码块复制、可折叠实时工具卡片、高风险工具弹窗审批与历史会话回显。
