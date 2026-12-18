# GoAgent / 枢 AXIS 架构与开发指南

> 本文档既是项目级工程架构说明，也是 `agent/agentmd.go` 自动注入系统提示词的规则文件（单文件上限 `12000` Unicode 字符）。编写或修改本文件时请保持精炼准确，避免超出上限被截断。

---

## 1. 项目定位与设计理念

- **项目名称**：GoAgent / 枢 AXIS（Go 1.27+，Go Module 名为 `agent`）
- **核心架构**：**底层 Core 引擎 + 中间桥接层 + 上层多端应用（Web / CLI / Desktop App）**
- **设计目标**：
  1. **一核三端**：所有推理循环、工具调度、风控策略、记忆与 RAG、多智能体编排全部沉淀在 Core 层，CLI / Web / Desktop 共享同一套能力底座。
  2. **零耦合内核**：Core 层不直接依赖 HTTP、WebSocket/SSE、终端 ANSI/readline 或 Wails GUI；所有跨层交互均通过回调函数（Hooks）与接口注入完成。
  3. **Web 与 Desktop 同源**：`ui/` 通过 `embed.FS` 将 `AXIS` 前端资源内嵌进二进制，`server/` 提供统一 REST + SSE 协议，Desktop 端通过 Wails v3 WebView 加载本地随机端口上的同一套服务。

---

## 2. 三层架构全景图与依赖方向

```text
+-----------------------------------------------------------------------+
|  上层应用层 (Presentation / Entrypoints)                                |
|  - CLI 终端 (main.go)          : 直连 Core，REPL / 单次模式 / 斜杠命令   |
|  - Web 服务 (cmd/web/main.go)  : 沙箱模式，暴露公网/局域网 HTTP + SSE     |
|  - Desktop (cmd/desktop/main.go): 宿主模式，Wails v3 窗口 + 本地随机端口  |
+-----------------------------------+-----------------------------------+
                                    | 单向调用（仅依赖桥接层与 Core 公开 API）
                                    v
+-----------------------------------------------------------------------+
|  中间桥接层 (Bridge Layer)                                             |
|  - bootstrap/ : 装配桥（Profile 策略、依赖注入、tools_config.json 加载） |
|  - server/    : 协议桥（HTTP REST API + SSE 事件流 + 审批通道挂起/唤醒）  |
|  - ui/        : 资源桥（//go:embed assets/* 托管 AXIS 同源静态前端）     |
+-----------------------------------+-----------------------------------+
                                    | 单向调用（装配、回调挂载、工具注册）
                                    v
+-----------------------------------------------------------------------+
|  底层 Core 层 (Core Engine & Capabilities)                             |
|  - agent/     : ReAct 推理引擎、风控策略、记忆/RAG、多智能体、路由与容灾   |
|  - tool/      : Tool 接口契约（ToolDefinition + Execute）与并发 Registry |
|  - plugins/   : 文件沙箱、代码检索、Git 探针、命令执行、HTTP/Search/OS   |
|  - platform/  : 跨平台 OS 适配（Windows / Darwin / Linux）与路径规范化   |
+-----------------------------------------------------------------------+
```

**单向依赖铁律**：上层 → 桥接层 → Core。**Core 层严禁反向导入 `bootstrap`、`server`、`ui`、`cmd` 或任何终端/HTTP/GUI 细节**。

---

## 3. 第一层：底层 Core（核心引擎与能力底座）

### 3.1 `agent/` 核心内核（按职责划分）

| 职责域 | 核心文件 | 关键能力说明 |
| :--- | :--- | :--- |
| **主体与推理循环** | `agent.go`, `exec.go`, `request.go`, `message.go`, `prompt.go`, `summarize.go`, `mention.go`, `steps.go` | `Agent` 状态机、OpenAI 兼容流式请求、ReAct 工具调用循环、上下文 Token 估算与摘要压缩、`@file` 引用展开、`TaskStep` 任务清单 |
| **并发控制与插话** | `control.go` | 使用独立锁（`ctrlMu` / `queueMu`）管理运行中止与中途排队消息（`QueuedInput`），绝不阻塞在 `runMu` 上 |
| **记忆、知识与演进** | `memory.go`, `rag.go`, `experience.go`, `skills.go`, `agentmd.go` | 跨轮会话持久化（`MemoryStore`）、本地知识库向量/关键词检索（`RAGStore`）、避坑经验（`ExperienceStore`）、渐进式 `SkillRegistry`、分层 `AGENT.md` 加载 |
| **多智能体与编排** | `multiagent.go`, `pipeline.go` | 子智能体派发（`SubAgentTool`，独立 180s 超时）与多阶段流水线编排 |
| **多模型路由与容灾** | `router.go`, `models.go` | 多模型端点映射（`ModelEndpoint`）、健康探测与自动故障转移（`ModelRouter` / `EnableModelFailover`） |
| **四级风控与审计** | `policy.go`, `audit.go` | 按“工具 + 参数作用域”判定风险等级（`L0_SAFE` ~ `L3_FORBIDDEN`），配合三种权限模式（`readonly` / `ask` / `auto`）执行拦截与审计日志 |
| **稳定性与可观测** | `checkpoint.go`, `dryrun.go`, `toolcache.go`, `tooldiscovery.go`, `metrics.go`, `trace.go`, `mcp.go` | 会话时间旅行快照/回退/分叉；写操作预演暂存（`DryRunManager`）；L0 只读缓存（写自动失效）；超阈值按需工具发现；指标统计与 JSONL 轨迹；MCP 客户端 |

### 3.2 `tool/` 工具抽象层

- `tool/tool.go`：定义极简工具契约 `Tool` 接口（`Definition() ToolDefinition` + `Execute(ctx context.Context, argument string) (string, error)`）。
- `tool/registry.go`：提供并发安全的 `Registry`（`Register`、`GetTool`、`GetAllTools` 快照副本）。

### 3.3 `plugins/` 标准插件库

- **文件沙箱与历史撤销**（`filesandbox.go`）：`ListDir`、`ReadFile`、`WriteFile`、`EditFile`、`DeleteFile`、`Mkdir`、`FileSandbox.History.UndoLast`。支持受限工作区与 `Unrestricted` 全机路径两种模式。
- **代码与文件检索**（`codesearch.go`, `fileinfo.go`, `gittools.go`）：`GrepSearch`、`FindFiles`、`FileInfo`、`GitInspect`。
- **命令与网络**（`runcommand.go`, `httpclient.go`, `search.go`）：`RunCommand`（受 `AllowShell` 与 `Unrestricted` 控制）、`HttpClient`、`Search`。
- **基础与宿主 OS 工具**（`calculator.go`, `time.go`, `weather.go`, `ostools.go`）：`Calculator`、`Time`、`Weather`，以及仅在宿主 Profile 注册的 `SysInspect`、`Clipboard`、`OpenTarget`。

### 3.4 `platform/` 跨平台底座

- `os_windows.go`、`os_darwin.go`、`os_linux.go`、`path.go`：封装操作系统命令包装、路径规范化与敏感凭据/工作区边界判断辅助函数。

### 3.5 Core 对外回调契约

Core 通过以下回调将事件与交互权交给上层或桥接层：
- **流式与状态**：`OnReasoningChunk`、`OnStepsUpdate`、`OnRunStateChange`、`OnModelFailover`、`OnTraceEvent`
- **工具与队列**：`OnToolEvent(call, phase, result)`（`start` / `confirm` / `denied` / `done` / `error`）、`OnInputInjected`、`OnQueueChange`
- **风险审批**：`OnToolConfirm` / `OnToolConfirmWithContext`（阻塞等待用户确认或上下文取消）
- **环境绑定**：`ChangeWorkDir`、`UndoLastFileChange`（由 `bootstrap` 绑定到插件实例）

---

## 4. 第二层：桥接层（装配桥 + 协议桥 + 资源桥）

### 4.1 装配桥：`bootstrap/`（`bootstrap.go`, `toolsconfig.go`）

`bootstrap.NewAgent(ctx, opts)` 负责加载 `.env`、初始化 Agent 内核组件、按 `Profile` 注入工具集与环境边界，并加载 `tools_config.json`：

| Profile | 工厂函数 | 工作区限制 (`UnrestrictedFS`) | Shell 执行 (`AllowShell`) | 宿主 OS 工具 (`SysInspect`/`Clipboard`/`OpenTarget`) | 典型端 |
| :--- | :--- | :---: | :---: | :---: | :--- |
| `web` | `WebOptions()` | 锁定 `WorkDir` (`false`) | 禁用 (`false`) | 不注册 | `cmd/web` |
| `cli` | `CLIOptions()` | 全机路径 (`true`) | 允许 (`true`) | 注册 | `main.go` |
| `desktop` | `DesktopOptions()` | 全机路径 (`true`) | 允许 (`true`) | 注册 | `cmd/desktop` |
| `host` | `HostOptions()` | 全机路径 (`true`) | 允许 (`true`) | 注册 | 通用兼容别名 |

- **组件初始化**：统一装配 `EnableMemory`、`EnableRAG`、`EnableMCP`（读取 `MCP_COMMAND` / `MCP_ARGS`）、`EnableMultiAgent`、`EnableSkills`、`EnableExperiences` 与 `EnableModelFailover(60s)`。
- **工具热配置（`tools_config.json`）**：按 `TOOLS_CONFIG` 环境变量 → `<workDir>/tools_config.json` → `~/.goagent/tools_config.json` 顺序加载，支持 `disabled`（跳过注册）与 `risky`（覆盖默认高风险名单）。

### 4.2 协议桥：`server/`（`server.go`, `fs.go`, `bridge.go`）

`server.New(ag, mode)` 为 Web 与 Desktop 提供完全一致的 HTTP REST + SSE 协议：

- **REST API 路由分组**：
  - **对话与插话队列**：`POST /api/chat/stream`、`POST/DELETE /api/chat/queue`
  - **审批与上传**：`POST /api/confirm`、`POST /api/upload`
  - **元信息与可观测**：`GET /api/meta`、`GET /api/metrics`、`GET /api/health/models`、`GET /api/cache/stats`、`DELETE /api/cache`
  - **模型、权限、工具与 Prompt**：`GET/POST /api/models`、`GET/POST /api/permissions`、`GET /api/tools`、`GET/POST /api/prompt`
  - **会话管理**：`GET/POST/DELETE /api/sessions`、`GET /api/sessions/{id}/messages`、`POST /api/sessions/switch`、`POST /api/sessions/rollback`
  - **文件系统视图**：`GET /api/fs/tree`、`GET /api/fs/files`、`GET /api/fs/read`、`GET /api/fs/diff`
  - **RAG 与经验库**：`GET /api/rag/status`、`POST /api/rag/dir`、`GET/POST /api/experiences`、`DELETE /api/experiences/{id}`
  - **时间旅行与预演沙箱**：`GET/POST /api/checkpoints`、`POST /api/checkpoints/restore|fork`、`GET/POST /api/dryrun`、`POST /api/dryrun/commit|discard`
  - **宿主能力桥（三端统一）**：`GET /api/native/ping`、`POST /api/native/call`。由 `server.WithHost(h)` 包装 `s.Handler()` 提供，**不在 `server.go` 的路由表里**，不侵入基础协议。Desktop 注入 `cmd/desktop/native_bridge.go` 的 `desktopHost`（Wails 窗控 + 原生目录选择），Web 注入 `server.NoopHost{}`。ping 恒 200 返回 `{"native": bool}`——Web 端也有该端点但为 `false`，前端不再靠 404 猜能力；call 的业务失败返回 `200 + {"ok":false,"error"}`。
- **SSE 事件桥接机制**：
  - `handleChatStream` 在请求期间临时挂载 Agent 回调，并在结束时通过 `defer` 还原与清理排队输入。
  - 推送标准事件：`chunk`、`reasoning`、`tool`、`fs_changed`、`confirm`、`steps`、`injected`、`failover`、`metrics`、`context`、`error`、`done`。
  - **审批挂起/唤醒**：触发 `OnToolConfirm` 时生成 `confirm_id` 并在 `confirms` map 注册 channel，向前端发送 `confirm` 事件；阻塞等待 `POST /api/confirm` 唤醒（2 分钟超时或客户端断开自动取消）。

### 4.3 资源桥：`ui/`（`embed.go`, `assets/`）

- `ui/embed.go` 使用 `//go:embed assets/*` 将 `AXIS`（枢）前端（`index.html`、`style.css`、`app.js`、`brand.png`）直接编译进二进制。
- `server.go` 统一挂载 `GET /`、`GET /style.css`、`GET /app.js`，确保 Web 与 Desktop 共享 100% 同源的界面与交互逻辑。

---

## 5. 第三层：上层应用（CLI / Web / Desktop App）

| 端 | 入口文件 | 装配 Profile | 通信路径 | 核心特性 |
| :--- | :--- | :--- | :--- | :--- |
| **CLI** | `main.go` | `CLIOptions()` | **直连 Core**（无 HTTP） | `readline` 交互 / `-p` 单次模式、`-mode` / `-model` 参数、`glamour` Markdown 渲染、彩色 Diff、终端 L1/L2 审批、完整斜杠命令 |
| **Web** | `cmd/web/main.go` | `WebOptions()` | `server.Handler()` | 监听 `:PORT`（默认 `8080`），沙箱隔离工作区，适合浏览器远程或团队受控访问 |
| **Desktop** | `cmd/desktop/main.go` | `DesktopOptions()` | Wails v3 + 本地 `server` | 启动时在 `127.0.0.1:0` 拉起本地 HTTP + SSE 服务，Wails WebView 加载该 URL，兼得本机宿主工具权限与 AXIS 同源 UI |

**三端桥接挂载**：`server.WithHost(h)` 是宿主能力的统一入口——Web 挂 `server.NoopHost{}`（`native=false`，call 返回明确错误而非 404），Desktop 挂 `desktopHost`（Wails 原生能力，窗口创建后以带锁延迟注入宿主引用），CLI 无前端不注入。三端共用同一套 `/api/native/*` 端点语义，前端 `HostBridge` 只按 `native` 字段经 `Platform.cap` 点亮 `data-cap` 槽位，业务代码里没有散落的 `if (desktop)`。

**CLI 常用斜杠命令**：`/cd`、`/mode`、`/model`、`/undo`、`/rewind`、`/diff`、`/steps`、`/audit`、`/new`、`/clear`、`/list`、`/load`、`/delete`、`/tools`、`/stats`、`/rag`、`/health`、`/lessons`、`/checkpoint`、`/checkpoints`、`/restore`、`/fork`、`/cache`、`/dryrun`、`/staged`、`/commit`、`/discard`、`/help`。

---

## 6. 核心数据流与安全风控闭环

### 6.1 对话与流式执行闭环
1. 用户在 CLI / Web / Desktop 发起输入（或运行中途通过队列插话）。
2. Core 获取 `runMu` 进入 `RunStream` / `RunStreamWithAttachments` ReAct 循环：组装系统提示词与分层 `AGENT.md`、注入 RAG/经验上下文、调用 LLM 流式输出。
3. 若模型发起工具调用，Core 先检查 `ToolDiscovery`、`ToolCache`（L0 命中直接返回）或 `DryRun`（写操作进入暂存），再经 `policy.go` 判定风险后执行并回填工具结果。
4. 推理片段、工具阶段、任务步骤与指标通过回调实时回传至 CLI 终端或 `server` SSE 流。

### 6.2 四级风险审批闭环（`agent/policy.go`）
`EvaluateToolPolicy(workDir, call, customRisky)` 结合工具名与目标路径/命令作用域输出四级判定：
- **`L3_FORBIDDEN`**：绝对禁区（如私钥、核心系统凭据路径、高危破坏命令），任何模式均硬拦截。
- **`L2_CRITICAL`**：极高危操作（如工作区外写入、`delete_file`、敏感 `.env`/密钥读取、`open_target`、写入剪贴板），**即使处于 `auto` 模式也强制逐次审批，且禁止记住（`AllowSessionTrust = false`）**。
- **`L1_ELEVATED`**：可控高风险（如工作区内文件写改、`run_command` 常规命令、工作区外只读），`readonly` 下拦截，`ask` 下弹窗/终端审批（支持作用域级会话记住），`auto` 下自动放行。
- **`L0_SAFE`**：工作区内只读操作，自动放行并可命中 `ToolCache`。

---

## 7. 开发与扩展指南（AI Agent 与贡献者守则）

### 7.1 架构红线
1. **严守单向依赖**：`agent/`、`tool/`、`plugins/`、`platform/` 严禁引用 `bootstrap`、`server`、`ui`、`cmd`。
2. **Core 零端侧耦合**：新增内核能力不得在 `agent/` 中写死 `fmt.Print`、HTTP 响应或 GUI 弹窗，必须通过回调字段或结构化返回值对外暴露。
3. **严禁绕过风控边界**：不得擅自降低 `L2_CRITICAL` / `L3_FORBIDDEN` 的拦截级别，也不得在 Web Profile 中默认开启 `AllowShell` 或 `UnrestrictedFS`。
4. **工具统一通过 `bootstrap` 装配**：所有新插件实现 `tool.Tool` 后，需在 `bootstrap.NewAgent` 注册并遵守 `isHostProfile` 与 `toolsCfg.IsDisabled` 检查。
5. **保持 Web / Desktop 同源**：前端功能与样式变更统一落在 `ui/assets/`，不要为 Desktop 单独分叉前端代码。
6. **维护 `AGENT.md` 上限**：本文件由 `agent/agentmd.go` 自动载入，需严格控制在 `12000` 字符以内。

### 7.2 常见扩展路径
- **新增工具插件**：在 `plugins/` 实现 `tool.Tool` → 在 `agent/policy.go` 补充风险判定（如有写/执行副作用）→ 在 `bootstrap/bootstrap.go` 注册。
- **新增端侧能力（REST / SSE）**：在 `agent/` 暴露方法或回调 → 在 `server/server.go` 注册路由或 SSE 事件 → 在 `ui/assets/app.js` 对接交互。
- **修改同源 UI**：编辑 `ui/assets/index.html`、`ui/assets/style.css`、`ui/assets/app.js`，同时对 Web 与 Desktop 生效。

### 7.3 配置与常用命令
- **关键环境变量（`.env`）**：`BASE_URL`、`API_KEY`、`MODEL`、`PORT`（Web 默认 `8080`）、`SYSTEM_PROMPT`、`TOOLS_CONFIG`、`MCP_COMMAND`、`MCP_ARGS`。
- **分层指令优先级**：全局 `~/.goagent/AGENT.md` → 项目根目录 `<workDir>/AGENT.md`（冲突时项目级优先）。
- **常用运行与测试命令**：
  - 启动 CLI：`go run .`（支持 `-p "..."`、`-mode readonly|ask|auto`、`-model ...`）
  - 启动 Web：`go run ./cmd/web`
  - 启动 Desktop：`go run ./cmd/desktop`
  - 全量测试：`go test ./...`
