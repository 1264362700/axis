# GoAgent / 枢 AXIS

基于 Go 构建的**“一核三端”**多智能体引擎与工作台：**底层 Core 引擎**（零端侧耦合）+ **中间桥接层**（装配 / REST+SSE 协议 / 内嵌同源 UI）+ **CLI / Web / Desktop** 三端应用。

---

## 1. 核心特性全景

### 1.1 ReAct 推理与高韧性内核（`agent/`）
- **流式推理与思考链**：OpenAI 兼容 `/v1/chat/completions` 流式响应，支持 `reasoning_content` / `reasoning` 实时增量透出与图片/文本多模态附件（模型不支持图片时自动降级纯文本说明重试）。
- **无固定步数截断 + 进展驱动续期**：默认 `MaxStep = 0`（不限步数），不再因写死步数提前打断长任务；支持显式 `MAX_STEP > 0` + `AdaptiveSteps`（有进展自动续期）与 `OnStepBudgetReached` 回调。
- **多重安全兜底**：
  - **Doom Loop 三振出局熔断**：自动识别连续 3 轮相同工具调用、A-B-A-B 交替死循环、连续 3 轮工具全报错，注入纠偏提示；连续未收敛达到 3 次时自动熔断并触发无工具软着陆总结。
  - **预算与时长上限**：支持 `MaxRunDuration`（默认 `10m`，`MAX_RUN_DURATION=0` 不限）与 `TokenBudget`，超限时软着陆总结而非直接丢弃前序工作。
  - **Panic 自愈与工具容错**：主循环与单个工具执行均内置 `recover()` 拦截；只读工具（`L0_SAFE`）瞬态失败自动退避重试；单工具独立超时隔离；入参 Schema 预校验拦截无效参数。
  - **动态上下文压缩**：启动前与工具循环内超过 `MaxContextTokens` 时自动调用 `Summarizer` 压缩旧历史（保证不产生孤立 `tool` 消息）。

### 1.2 实时人机协同与统一事件总线
- **非阻塞分级队列（`control.go`）**：独立于 `runMu` 的 `ctrlMu` / `queueMu`，支持运行中随时 **硬中断（Interrupt）**、**实时插话转向（Steer）**、**步间注入（Inject）** 与 **轮后追问（FollowUp）**。
- **统一事件总线（`events.go`）**：并发安全、带 `recover()` 隔离的 `EventBus`，通过 `ag.Subscribe(func(ev Event))` 订阅全部状态通知（`reasoning`、`tool`、`steps`、`run_state`、`queue`、`input_injected`、`failover`、`trace`），同时保留原有 `On*` 回调兼容。

### 1.3 多模型健康路由与熔断容灾（`router.go`, `models.go`）
- 支持多模型端点配置（`AddModel` / `SetModel` / `GetModelEndpoints`），自动脱敏 API Key。
- 启用 `EnableModelFailover(cooldown)` 后，主模型遇到 `429` / `5xx` / `402` / `404` 或网络异常（且尚未向前端输出部分流式内容）时，自动将主模型放入冷却熔断期并即时切换至健康备用模型继续当前请求，同时广播 `failover` 事件。
- 支持角色模型绑定（如 `Router.SetModelRole("summarize", ...)` 将上下文摘要分流至轻量模型）。

### 1.4 四级风控引擎与脱敏审计（`policy.go`, `audit.go`）
- 按**工具名 + 目标路径/命令作用域**判定四级风险，配合 `readonly` / `ask` / `auto` 三种权限模式：
  - `L3_FORBIDDEN`：私钥、核心凭据路径、高危破坏命令，任何模式均硬拦截。
  - `L2_CRITICAL`：工作区外写入、`delete_file`、敏感 `.env`/密钥读取、`open_target`、写剪贴板，**即使在 `auto` 模式下也强制逐次人工审批且禁止记住**。
  - `L1_ELEVATED`：工作区内写改与常规命令，`ask` 模式下支持按工具或作用域会话级放行。
  - `L0_SAFE`：工作区内只读操作，自动放行。
- **安全审计日志**：`RecordAudit` 自动对参数和原因中的 `sk-` / `Bearer` / `token=` / `password=` 等敏感信息做 `***MASKED***` 脱敏，并支持 `5MB` 自动轮转（`audit.jsonl` → `audit.jsonl.1`）。

### 1.5 预演沙箱（Shadow Dry-Run，[dryrun.go](file:///d:/Personal/go/learngo/agent/agent/dryrun.go)）
- 开启 `SetDryRun(true)` 后，所有 `L1_ELEVATED` / `L2_CRITICAL` 写操作与命令会被拦截进**暂存变更队列（`StagedAction`）**而不落盘或执行，模型可继续完成全量规划与汇总。
- 用户审阅后可调用 `CommitStaged` 按 FIFO 顺序原子执行（严格受 `PermissionReadOnly` 与 `L3_FORBIDDEN` 门禁保护并清空工具缓存），或调用 `DiscardStaged` 一键丢弃。

### 1.6 时间旅行检查点、会话分叉与 Diff（[checkpoint.go](file:///d:/Personal/go/learngo/agent/agent/checkpoint.go)）
- 每轮对话开始前自动保存 `auto:turn-N` 检查点，支持手动保存（`SaveCheckpoint`）、回退（`RestoreCheckpoint`，回退前自动创建 `auto:before-restore` 支持“撤销回退”）、从任意检查点分叉出全新独立会话（`ForkFromCheckpoint`）以及对比两个检查点的消息/轮次/工具/Token 差异（`DiffCheckpoints`）。

### 1.7 跨会话经验库、渐进式技能、动态工具发现与 L0 缓存
- **跨会话经验记忆（`experience.go`）**：工作区（`<workDir>/.goagent/experiences.jsonl`）与全局（`~/.goagent/experiences.jsonl`）双作用域 JSONL 持久化，内置 `remember_lesson` / `recall_lessons` 工具，每次运行前按中英文相关性自动召回注入。
- **渐进式技能（`skills.go`）**：扫描 `~/.goagent/skills` 与 `<workDir>/.goagent/skills` 下的 `SKILL.md`，常驻仅注入精简 L1 目录，通过 `load_skill` 按需加载 L2 正文与 L3 参考附件（带路径穿越防护）。
- **动态工具发现（`tooldiscovery.go`）**：可选开启 `EnableToolDiscovery(threshold)`，工具数超阈值时仅暴露核心高频工具，模型通过 `search_tools` 按需解锁扩展工具。
- **L0 只读工具缓存（`toolcache.go`）**：对确定性只读工具按规范化 JSON 参数缓存结果（默认 TTL 30s），写操作、切换目录/会话或恢复检查点时自动失效。

### 1.8 多智能体协同与 DAG 质检流水线（`multiagent.go`, `pipeline.go`）
- 内置 `researcher`、`coder`、`reviewer` 最小权限专家团（禁止子 Agent 递归派发），支持并发派发与 `SubAgentMaxStep` 独立配置。
- 内置 `run_pipeline` 工具（`RunPipeline`）：按有向无环图（Kahn 环路检测）并行编排任务节点，支持 `{{node_id}}` 依赖输出注入与 `review_by` 审稿打回自动返工闭环。

### 1.9 本地 RAG、会话持久化、MCP 与标准插件库
- **RAG（`rag.go`）**：并发安全（`sync.RWMutex`）的本地知识库，支持 OpenAI Embedding 向量检索与离线 TF-IDF 自动降级。
- **会话持久化（`memory.go`）**：基于安全 Session ID 校验的 JSON 持久化存储（自动剥离大体积 Base64 图片）。
- **MCP 接入（`mcp.go`）**：基于 `mark3labs/mcp-go` 接入外部 stdio MCP Server，支持 `Agent.Close()` 优雅回收子进程。
- **标准插件库（`tool/builtin/`）**：文件沙箱（含 `UndoLast` 撤销栈）、`grep_search` / `find_files`、Git 探针、受控命令执行、HTTP/Search、计算器/时间/天气，以及宿主端专用 `sys_inspect` / `clipboard` / `open_target`。

---

## 2. 三层架构与依赖铁律

```text
上层应用层 (cmd/cli | cmd/web | cmd/desktop | cmd/eval)
        │  单向调用
        ▼
中间桥接层 (internal/bootstrap/ | internal/server/ | internal/ui/ | internal/cli/)
        │  单向调用
        ▼
底层 Core 层 (agent/ | tool/ | tool/builtin/ | internal/platform/)
```

- **单向依赖**：Core 层严禁导入 `internal/bootstrap`、`internal/server`、`internal/ui`、`internal/cli`、`cmd`。
- **端侧零耦合**：Core 只提供纯 Go API、结构化返回值与 `EventBus`/Hooks；斜杠命令解析（CLI）与 HTTP/SSE 协议转换（`server`）均归属端侧或桥接层。
- 详细架构规范与开发守则见 [AGENT.md](AGENT.md)。

---

## 3. 快速开始

### 3.1 环境配置（`.env`）
```env
BASE_URL=https://openrouter.ai/api/v1
API_KEY=your_api_key
MODEL=your_default_model
MODELS=backup_model_1,backup_model_2
MAX_STEP=0               # 0 表示不限步数（默认）；>0 启用显式步数上限
MAX_RUN_DURATION=10m     # 单次运行总时长预算，0 表示不限
TOKEN_BUDGET=0           # 单会话 Token 预算，0 表示不限
PORT=8080                # Web 服务端口
```

### 3.2 启动三端
```bash
# 1. CLI 终端交互模式（或 -p "单次提问"）
go run ./cmd/cli

# 2. Web 服务（工作区沙箱隔离，禁用通用 Shell）
go run ./cmd/web

# 3. Desktop 桌面端（Wails v3 + 宿主权限 + AXIS 同源前端）
go run ./cmd/desktop
```

### 3.3 常用 CLI 斜杠命令
- **工作区与权限**：`/cd [目录]`、`/mode [readonly|ask|auto]`、`/model [name]`、`/health`
- **预演沙箱**：`/dryrun [on|off]`、`/staged`、`/commit`、`/discard`
- **时间旅行与撤销**：`/checkpoint [标签]`、`/checkpoints`、`/restore <id>`、`/fork <id> [标题]`、`/undo`、`/rewind [n]`
- **记忆、知识与缓存**：`/lessons [add|del|关键词]`、`/rag [目录]`、`/cache [clear]`
- **观测与会话**：`/diff`、`/steps`、`/audit [n]`、`/tools`、`/stats`、`/new`、`/list`、`/load`、`/delete`、`/help`

---

## 4. 测试与验证

```bash
go vet ./...
go build ./...
go test ./... -count=1
```
