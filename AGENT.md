# GoAgent / 枢 AXIS 架构与开发指南

> 本文档既是项目级工程架构说明，也是 `agent/agentmd.go` 自动注入系统提示词的规则文件（单文件上限 `12000` Unicode 字符）。编写或修改本文件时请保持精炼准确，避免超出上限被截断。

---

## 1. 项目定位与设计理念

- **项目名称**：GoAgent / 枢 AXIS（Go 1.27+，Go Module 名为 `agent`）
- **核心架构**：**底层 Core 引擎 + 中间桥接层 + 上层多端应用（Web / CLI / Desktop App）**
- **设计目标**：
  1. **一核三端**：推理、工具、风控、记忆与 RAG、多智能体全部沉淀在 Core，CLI/Web/Desktop 共享底座。
  2. **零耦合内核**：Core 不依赖 HTTP、SSE、终端或 GUI，通过回调与接口注入交互。
  3. **Web 与 Desktop 同源**：`internal/ui/` 通过 `embed.FS` 内嵌前端，`internal/server/` 提供 REST+SSE，Desktop 经 Wails v3 加载本地服务。

---

## 2. 三层架构全景图与依赖方向

```text
上层应用层 (cmd/cli | cmd/web | cmd/desktop | cmd/eval)
   │  单向调用（仅依赖桥接层与 Core 公开 API）
   ▼
中间桥接层 (internal/bootstrap/ | internal/server/ | internal/ui/ | internal/cli/)
   │  单向调用（装配、EventBus/回调挂载、工具注册）
   ▼
底层 Core 层 (agent/ 引擎 | tool/ 接口 | tool/builtin/ 内置工具 | internal/platform/ OS适配)
```

**单向依赖铁律**：上层 → 桥接层 → Core。**Core 层严禁反向导入 `internal/bootstrap`、`internal/server`、`internal/ui`、`internal/cli`、`cmd` 或任何终端/HTTP/GUI 细节**。

---

## 3. 第一层：底层 Core（核心引擎与能力底座）

### 3.1 `agent/` 核心内核（按职责划分）

| 职责域 | 核心文件 | 关键能力说明 |
| :--- | :--- | :--- |
| **主体与推理循环** | `agent.go`, `exec.go`, `request.go`, `message.go`, `prompt.go`, `summarize.go`, `context_pipeline.go`, `mention.go`, `steps.go` | `Agent` 状态机、OpenAI 兼容流式请求（支持 `EnablePromptCache` 静态+尾部双断点）、ReAct 循环（默认 `MaxStep=0` 不限步数 + `AdaptiveSteps` + Doom Loop 三振熔断）、大输出落盘 + L1 微压缩 + 单条截断/预算分块滚动摘要、`@file` 展开、`TaskStep` |
| **并发、模式与任务** | `control.go`, `events.go`, `taskruntime.go`, `mode.go`, `askuser.go`, `hooks.go` | 独立锁排队/插话、带 panic 隔离 `EventBus`、后台进程 `TaskManager`、`Plan/Execute` 状态机、`ask_user_question`、声明式 `hooks.json` 引擎 |
| **记忆、知识与演进** | `memory.go`, `rag.go`, `experience.go`, `skills.go`, `agentmd.go` | 路径安全会话持久化（`MemoryStore`）、并发安全 `RAGStore`（Embedding/TF-IDF）、跨会话避坑经验（`ExperienceStore`，均采用尾部追加保前缀稳定）、渐进式 `SkillRegistry`、分层 `AGENT.md` |
| **多智能体与编排** | `multiagent.go`, `worktree.go`, `pipeline.go` | 同步/异步子智能体派发（支持 `git worktree` 隔离分支）与有向无环图质检流水线（`RunPipeline`，支持审稿打回自动返工） |
| **多模型路由与容灾** | `router.go`, `models.go` | 多模型端点映射（`ModelEndpoint`）、`~/.goagent/models.json` 持久化与公开模型管理（`EnableModelStore`/`SaveModels`/`GetModels`/`GetModelEndpoints`/`AddModel`/`SetModel`/`RemoveModel`/`FetchRemoteModels`/`FetchRemoteModelsFrom`/`SyncRemoteModels`）、健康探测、冷却熔断与自动故障转移（`ModelRouter` / `EnableModelFailover`） |
| **四级风控与审计** | `policy.go`, `audit.go` | 四级风险判定（`L0_SAFE` ~ `L3_FORBIDDEN`）+ 四种权限模式（`readonly`/`ask`/`fast`/`auto`），密钥自动脱敏与 5MB 轮转 `audit.jsonl` |
| **稳定性与可观测** | `checkpoint.go`, `dryrun.go`, `toolcache.go`, `tooldiscovery.go`, `metrics.go`, `trace.go`, `mcp.go` | 时间旅行快照/回退/分叉/Diff；预演沙箱（`DryRunManager`，`CommitStaged` 受只读与 L3 保护）；L0 缓存；按需工具发现；指标与轨迹；MCP 客户端（`Agent.Close()` 优雅回收） |

### 3.2 `tool/` 工具抽象层

- `tool/tool.go`：定义极简工具契约 `Tool` 接口（`Definition() ToolDefinition` + `Execute(ctx context.Context, argument string) (string, error)`）。
- `tool/registry.go`：提供并发安全的 `Registry`（`Register`、`GetTool`、`GetAllTools` 快照副本）。

### 3.3 `tool/builtin/` 内置标准工具库

- **文件沙箱与历史撤销**（`filesandbox.go`）：`ListDir`、`ReadFile`、`WriteFile`、`EditFile`、`MultiEdit`、`MoveFile`、`CopyFile`、`DeleteFile`、`Mkdir`、`FileSandbox.History.UndoLast`。支持受限工作区与 `Unrestricted` 全机路径两种模式。
- **代码与文件检索**（`codesearch.go`, `fileinfo.go`, `gittools.go`）：`GrepSearch`、`FindFiles`、`FileInfo`、`GitInspect`。
- **命令与网络**（`runcommand.go`, `httpclient.go`, `search.go`）：`RunCommand`（受 `AllowShell` 与 `Unrestricted` 控制）、`HttpClient`（`http_get`）、`HttpRequest`（`http_request`）、`Search`。
- **基础与宿主 OS 工具**（`time.go`, `ostools.go`）：`Time`，以及仅在宿主 Profile 注册的 `SysInspect`、`Clipboard`、`OpenTarget`。

### 3.4 `internal/platform/` 跨平台底座

- `os_windows.go`、`os_darwin.go`、`os_linux.go`、`path.go`、`sandbox*.go`：封装操作系统命令包装、OS 级命令沙箱（`bwrap`/`sandbox-exec`/工作区约束）、路径规范化与边界判断辅助函数。

### 3.5 Core 对外回调契约

Core 通过统一事件总线与决策/环境回调将交互权交给上层或桥接层：
- **统一事件总线（推荐）**：`ag.Subscribe(func(ev Event))` 订阅全部通知事件（`reasoning`、`tool`、`steps`、`run_state`、`queue`、`input_injected`、`failover`、`trace`、`task`、`plan`、`ask_user`、`subagent`），内部独立 `recover()` 隔离。
- **传统通知回调（向后兼容）**：`OnReasoningChunk`、`OnStepsUpdate`、`OnRunStateChange`、`OnModelFailover`、`OnTraceEvent`、`OnToolEvent`、`OnInputInjected`、`OnQueueChange`。
- **阻塞决策 Hook**：`OnToolConfirmWithContext` / `OnToolConfirm`、`OnPlanApprovalWithContext`、`OnAskUserWithContext`、`OnStepBudgetReached`。
- **环境与生命周期**：`ChangeWorkDir`、`UndoLastFileChange`、`Agent.Close()`（优雅回收外部 MCP 子进程与后台任务）。

---

## 4. 第二层：桥接层（装配桥 + 协议桥 + 资源桥）

### 4.1 装配桥：`internal/bootstrap/`（`bootstrap.go`, `toolsconfig.go`）

`bootstrap.NewAgent(ctx, opts)` 负责加载 `.env`、初始化 Agent 内核组件、按 `Profile` 注入工具集与环境边界，并加载 `tools_config.json`：

| Profile | 工厂函数 | 工作区限制 (`UnrestrictedFS`) | Shell 执行 (`AllowShell`) | 宿主 OS 工具 (`SysInspect`/`Clipboard`/`OpenTarget`) | 典型端 |
| :--- | :--- | :---: | :---: | :---: | :--- |
| `web` | `WebOptions()` | 锁定 `WorkDir` (`false`) | 禁用 (`false`) | 不注册 | `cmd/web` |
| `cli` | `CLIOptions()` | 全机路径 (`true`) | 允许 (`true`) | 注册 | `cmd/cli` |
| `desktop` | `DesktopOptions()` | 全机路径 (`true`) | 允许 (`true`) | 注册 | `cmd/desktop` |
| `host` | `HostOptions()` | 全机路径 (`true`) | 允许 (`true`) | 注册 | 通用兼容别名 |

- **组件初始化**：统一装配 `EnableModelStore`（`~/.goagent/models.json`）、`EnableMemory`、`EnableRAG`、`EnableMCP`（读取 `MCP_COMMAND` / `MCP_ARGS`）、`EnableMultiAgent`、`EnableSkills`、`EnableExperiences` 与 `EnableModelFailover(60s)`，并在装配完成输出 `[SECURITY]` 权限边界声明日志。
- **工具热配置（`tools_config.json`）**：按 `TOOLS_CONFIG` 环境变量 → `<workDir>/tools_config.json` → `~/.goagent/tools_config.json` 顺序加载，支持 `disabled`（跳过注册）与 `risky`（覆盖默认高风险名单）。

### 4.2 协议桥：`internal/server/`（`server.go`, `fs.go`, `bridge.go`）

`server.New(ag, mode)` 为 Web 与 Desktop 提供完全一致的 HTTP REST + SSE 协议：

- **REST API 路由分组**：
  - **对话与插话队列**：`POST /api/chat/stream`、`POST/DELETE /api/chat/queue`
  - **审批与上传**：`POST /api/confirm`、`POST /api/upload`
  - **元信息与可观测**：`GET /api/meta`、`GET /api/metrics`（含 `cached_prompt_tokens`、`cache_creation_tokens`、`cache_hit_rate`）、`GET /api/health/models`、`GET /api/cache/stats`、`DELETE /api/cache`
  - **模型、权限、工具与 Prompt**：`GET/POST /api/models`、`GET /api/models/remote`（拉取上游 `/v1/models`）、`POST /api/models/sync|fetch|store`（远端增量同步/指定端点拉取/启用 `models.json` 持久化，Core 能力经可选接口探测）、`GET/POST /api/permissions`、`GET /api/tools`、`GET/POST /api/prompt`
  - **会话管理**：`GET/POST/DELETE /api/sessions`、`GET /api/sessions/{id}/messages`、`POST /api/sessions/switch`、`POST /api/sessions/rollback`
  - **文件系统视图**：`GET /api/fs/tree`、`GET /api/fs/files`、`GET /api/fs/read`、`GET /api/fs/diff`
  - **RAG 与经验库**：`GET /api/rag/status`、`POST /api/rag/dir`、`GET/POST /api/experiences`、`DELETE /api/experiences/{id}`
  - **时间旅行与预演沙箱**：`GET/POST /api/checkpoints`、`POST /api/checkpoints/restore|fork`、`GET/POST /api/dryrun`、`POST /api/dryrun/commit|discard`
  - **后台任务、模式与提问**：`GET /api/tasks`、`GET/DELETE /api/tasks/{id}`、`GET/POST /api/mode`、`POST /api/plan/approve`、`POST /api/ask_user`
  - **宿主能力桥（三端统一）**：`GET /api/native/ping`、`POST /api/native/call`。由 `server.WithHost(h)` 包装提供，Desktop 注入 `desktopHost`，Web 注入 `NoopHost{}`（ping 返回 `{"native": false}`）。
- **SSE 事件桥接机制**：
  - `handleChatStream` 通过 `s.agent.Subscribe(...)` 统一订阅 `EventBus` 事件（并在结束时 `defer unsub()`），同时挂载 `OnToolConfirmWithContext` 使 `Interrupt`/`Steer` 能即时唤醒阻塞中的审批。
  - 推送标准事件：`chunk`、`reasoning`、`tool`、`fs_changed`、`confirm`、`steps`、`injected`、`failover`、`metrics`、`context`、`error`、`done`。
  - **审批挂起/唤醒**：触发 `OnToolConfirm` 时生成 `confirm_id` 并在 `confirms` map 注册 channel，向前端发送 `confirm` 事件；阻塞等待 `POST /api/confirm` 唤醒（2 分钟超时或客户端断开自动取消）。

### 4.3 资源桥：`internal/ui/`（`embed.go`, `assets/`）

- `internal/ui/embed.go` 使用 `//go:embed assets/*` 将 `AXIS`（枢）前端（`index.html`、`style.css`、`app.js`、`brand.png`）直接编译进二进制。
- `server.go` 统一挂载 `GET /`、`GET /style.css`、`GET /app.js`，确保 Web 与 Desktop 共享 100% 同源的界面与交互逻辑。

---

## 5. 第三层：上层应用（CLI / Web / Desktop App）

| 端 | 入口文件 | 装配 Profile | 通信路径 | 核心特性 |
| :--- | :--- | :--- | :--- | :--- |
| **CLI** | `cmd/cli/main.go` | `CLIOptions()` | **直连 Core**（无 HTTP） | `readline` 交互 / `-p` 单次模式、`-mode` / `-model` 参数、`glamour` Markdown 渲染、彩色 Diff、终端 L1/L2 审批、完整斜杠命令 |
| **Web** | `cmd/web/main.go` | `WebOptions()` | `server.Handler()` | 监听 `:PORT`（默认 `8080`），沙箱隔离工作区，适合浏览器远程或团队受控访问 |
| **Desktop** | `cmd/desktop/main.go` | `DesktopOptions()` | Wails v3 + 本地 `server` | 启动时在 `127.0.0.1:0` 拉起本地 HTTP + SSE 服务，Wails WebView 加载该 URL，兼得本机宿主工具权限与 AXIS 同源 UI |

**三端桥接挂载**：`server.WithHost(h)` 统一宿主能力（Web 挂 `NoopHost{}`，Desktop 挂 `desktopHost`，CLI 不注入）；前端 `HostBridge` 按 `native` 经 `Platform.cap` 点亮 `data-cap` 槽位。

- **CLI 斜杠命令**（见 `README.md`）：`/cd`、`/mode`、`/model`、`/health`、`/lessons`、`/checkpoint`、`/restore`、`/fork`、`/dryrun`、`/commit`、`/discard`、`/undo`、`/diff`、`/steps`、`/audit`、`/tools`、`/stats`、`/rag`、`/new`、`/list`、`/load`、`/help`。

---

## 6. 核心数据流与安全风控闭环

### 6.1 对话与流式执行闭环
1. 用户发起输入（或运行中途通过队列插话）。
2. Core 获取 `runMu` 进入 ReAct 循环：组装系统提示与分层 `AGENT.md`、注入 RAG/经验上下文、调用 LLM 流式输出。
3. 模型发起工具调用时，依次经 `ToolDiscovery`、`ToolCache`（L0 命中返回）、`DryRun`（写操作暂存）与 `policy.go` 风控后执行回填。
4. 推理片段、工具阶段、任务步骤与指标通过 `EventBus` / 回调实时回传至端侧。

### 6.2 四级风险审批闭环（`agent/policy.go`）
`EvaluateToolPolicy(workDir, call, customRisky)` 结合工具名与目标路径/命令作用域输出四级判定：
- **`L3_FORBIDDEN`**：绝对禁区（私钥、核心凭据、高危破坏命令），任何模式均硬拦截。
- **`L2_CRITICAL`**：极高危操作（工作区外写入、`delete_file`、敏感 `.env`/密钥、`open_target`、写剪贴板），**`auto` 模式下也强制逐次审批且禁止记住（`AllowSessionTrust = false`）**。
- **`L1_ELEVATED`**：可控高风险（工作区内写改、`run_command`、工作区外只读），`readonly` 拦截，`ask` 审批（支持作用域记住），`fast` 首次确认后经 `GrantFastL1ForSession` 放行本会话全部 L1，`auto` 自动放行。
- **`L0_SAFE`**：工作区内只读操作，自动放行并可命中 `ToolCache`。

---

## 7. 开发与扩展指南（AI Agent 与贡献者守则）

### 7.1 架构红线（新窗口开发必读）
1. **单向依赖**：`agent/`、`tool/`、`tool/builtin/`、`internal/platform/` 严禁引用 `internal/bootstrap`、`internal/server`、`internal/ui`、`internal/cli`、`cmd`。
2. **Core 零端侧耦合**：内核不得写死 `fmt.Print`、HTTP 或 GUI，必须通过 `EventBus`、回调或返回值暴露。
3. **交互归属端侧/桥接**：`/` 命令解析、终端渲染与 HTTP/SSE 转换严禁进 `agent/`，Core 只提供强类型 API。
4. **严禁绕过风控**：不得降低 `L2_CRITICAL`/`L3_FORBIDDEN` 拦截（`DryRun.CommitStaged` 须守 `ReadOnly` 与 `L3`），Web Profile 禁默认开 `AllowShell`/`UnrestrictedFS`。
5. **统一装配**：新插件实现 `tool.Tool` 后在 `bootstrap.NewAgent` 注册并遵守 `isHostProfile` 与 `toolsCfg.IsDisabled`。
6. **并发与生命周期**：共享状态须加锁，外部句柄纳入 `Agent.Close()`，持久化 ID 防路径穿越，日志写入前脱敏。
7. **同源 UI**：前端变更统一在 `internal/ui/assets/`，勿为 Desktop 分叉。
8. **控制 `AGENT.md` 上限**：本文件自动载入提示词，严格控制在 `12000` 字符以内。

### 7.2 常见扩展路径
- **新增工具插件**：在 `tool/builtin/` 实现 `tool.Tool` → 在 `agent/policy.go` 补充风险判定（如有写/执行副作用）→ 在 `internal/bootstrap/bootstrap.go` 注册。
- **新增端侧能力（REST / SSE）**：在 `agent/` 暴露方法或回调 → 在 `internal/server/server.go` 注册路由或 SSE 事件 → 在 `internal/ui/assets/app.js` 对接交互。
- **修改同源 UI**：编辑 `internal/ui/assets/index.html`、`internal/ui/assets/style.css`、`internal/ui/assets/app.js`，同时对 Web 与 Desktop 生效。

### 7.3 配置与常用命令
- **关键环境变量（`.env`）**：`BASE_URL`、`API_KEY`、`MODEL`、`PORT`（Web 默认 `8080`）、`SYSTEM_PROMPT`、`TOOLS_CONFIG`、`MCP_COMMAND`、`MCP_ARGS`、`EMBEDDING_BASE_URL`、`EMBEDDING_API_KEY`、`EMBEDDING_MODEL`、`RAG_FORCE_TFIDF`、`ENABLE_PROMPT_CACHE`。
- **分层指令与扩展配置**：全局 `~/.goagent/` → 项目根目录 `<workDir>/`（`AGENT.md`、`.goagent/hooks.json`、`.goagent/mcp.json`）。
- **常用运行与测试命令**：
  - 启动 CLI：`go run ./cmd/cli`（支持 `-p "..."`、`-mode readonly|ask|auto`、`-model ...`）
  - 启动 Web：`go run ./cmd/web`
  - 启动 Desktop：`go run ./cmd/desktop`
  - 评测基准：`go run ./cmd/eval`（支持 `-file cases.jsonl`）
  - 全量测试：`go test ./...`
