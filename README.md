# 枢 AXIS

枢 AXIS 是一个基于 Go 的多智能体运行项目，提供 CLI、Web 和 Desktop 三种入口。
本 README 主要说明环境准备、配置、启动、命令和验证方式。

## 环境要求

- Go 1.27.3 或更高版本
- 可访问的 OpenAI 兼容聊天模型接口
- Desktop 运行需要桌面环境；`cmd/desktop` 使用 Wails v3

克隆并进入项目：

```bash
git clone https://github.com/1264362700/axis.git
cd axis
```

## 配置

在项目根目录创建 `.env`：

```env
BASE_URL=https://openrouter.ai/api/v1
API_KEY=your_api_key
MODEL=your_default_model
MODELS=backup_model_1,backup_model_2

# 可选
MAX_STEP=0
MAX_RUN_DURATION=10m
TOKEN_BUDGET=0
PORT=8080
ENABLE_PROMPT_CACHE=1
SYSTEM_PROMPT=
```

启动时会使用 `godotenv` 自动加载项目根目录的 `.env`。

| 变量 | 用途 |
| --- | --- |
| `BASE_URL` | OpenAI 兼容 API 地址 |
| `API_KEY` | 模型服务 API Key |
| `MODEL` | 默认模型名 |
| `MODELS` | 逗号分隔的备用模型名 |
| `MAX_STEP` | 最大推理步数；`0` 表示不限，默认不限 |
| `MAX_RUN_DURATION` | 单次运行时长上限；例如 `10m`，设为 `0` 表示不限 |
| `TOKEN_BUDGET` | 单次运行 Token 上限；`0` 表示不限 |
| `PORT` | Web 服务端口，默认 `8080` |
| `ENABLE_PROMPT_CACHE` | 设为 `1` 启用提示词缓存 |
| `SYSTEM_PROMPT` | 可选，自定义系统提示词 |

## 启动

### CLI

交互模式：

```bash
go run ./cmd/cli
```

指定工作区：

```bash
go run ./cmd/cli -workdir /path/to/workspace
```

初始权限模式：

```bash
go run ./cmd/cli -mode ask
```

支持的权限模式：

- `readonly`：只读，不允许写入或执行
- `ask`：高风险操作执行前询问
- `fast`：首次确认后放行当前会话的同级操作
- `auto`：自动放行可允许的操作；高危操作仍需确认

只执行一条指令后退出：

```bash
go run ./cmd/cli -p "帮我检查当前工作区的 Git 状态"
```

覆盖模型：

```bash
go run ./cmd/cli -model gpt-4.1
```

查看所有启动参数：

```bash
go run ./cmd/cli -help
```

### Web

启动：

```bash
go run ./cmd/web
```

默认访问地址：

```text
http://localhost:8080
```

修改端口：

```bash
PORT=3000 go run ./cmd/web
```

Web 模式使用受控沙箱：锁定启动工作区，默认禁用通用 Shell。

### Desktop

启动桌面端：

```bash
go run ./cmd/desktop
```

Desktop 会启动本地 HTTP/SSE 服务并加载同源 Web UI，同时具有宿主目录与 Shell 能力。

Desktop 窗口关闭后默认隐藏到系统托盘；从托盘菜单退出程序。

## CLI 常用命令

在 CLI 中输入 `/help` 查看完整命令列表。

| 命令 | 用途 |
| --- | --- |
| `/status` | 查看运行状态和权限模式 |
| `/mode <readonly\|ask\|fast\|auto>` | 查看或切换权限模式 |
| `/session <list\|new\|switch\|rename\|delete\|id>` | 管理会话 |
| `/cd <path>` | 切换工作区 |
| `/model <list\|use\|add\|remove\|remote\|fetch\|sync\|store\|health>` | 管理模型 |
| `/ckpt <save\|restore\|list\|fork>` | 保存、恢复或分叉检查点 |
| `/dryrun <get\|set\|list\|commit\|discard>` | 预演并提交或丢弃暂存操作 |
| `/undo` | 撤销最近一次文件改动 |
| `/rewind [n]` | 回退到第 `n` 轮之前 |
| `/rag [dir]` | 查看或重载本地知识库 |
| `/cache [clear]` | 查看或清空只读工具缓存 |
| `/lessons [add\|del\|关键词]` | 管理跨会话经验 |
| `/audit [n]` | 查看安全审计日志 |
| `/steps` | 查看当前任务步骤 |
| `/tasks [list\|status <id>\|kill <id>]` | 管理后台任务 |
| `/interrupt` | 中断当前运行 |
| `/queue [list\|add <msg>\|clear]` | 管理运行中插话队列 |
| `/attach [path\|list\|clear]` | 管理附件 |
| `/pipeline <json>` | 运行 DAG 质检流水线 |
| `/help` | 显示完整帮助 |
| `/exit` | 退出 CLI |

## MCP 与工具配置

### 启用一个 stdio MCP Server

```env
MCP_COMMAND=npx
MCP_ARGS=-y @modelcontextprotocol/server-filesystem /path/to/workspace
```

也可以在工作区根目录放置 `.goagent/mcp.json`，具体格式参考项目中的 MCP 接入实现。

### 禁用或覆盖工具风险配置

项目按以下顺序查找 `tools_config.json`：

1. `TOOLS_CONFIG` 指定的路径
2. 工作区根目录的 `tools_config.json`
3. `~/.goagent/tools_config.json`

示例：

```json
{
  "disabled": ["weather", "search"],
  "risky": ["run_command", "write_file", "delete_file"]
}
```

- `disabled`：启动时不注册的工具
- `risky`：覆盖默认高风险工具名单；空数组表示不额外覆盖风险名单

## RAG 与 Embedding

未配置独立 Embedding 服务时，RAG 会尝试使用主模型配置并在不可用时退化为 TF-IDF。

可指定独立服务：

```env
EMBEDDING_BASE_URL=https://api.example.com/v1
EMBEDDING_API_KEY=your_embedding_api_key
EMBEDDING_MODEL=text-embedding-3-small
RAG_FORCE_TFIDF=1
```

`RAG_FORCE_TFIDF=1` 会强制使用 TF-IDF，不调用 Embedding 接口。

## 构建与测试

格式化：

```bash
gofmt -w $(git ls-files '*.go')
```

静态检查：

```bash
go vet ./...
```

构建：

```bash
go build ./...
```

运行测试：

```bash
go test ./... -count=1
```

运行评测入口：

```bash
go run ./cmd/eval
```

指定 JSONL 评测集：

```bash
go run ./cmd/eval -file cases.jsonl -timeout 120
```

## 常见问题

### 启动后提示未配置模型

检查以下变量是否已写入根目录 `.env` 或当前进程环境：

```bash
BASE_URL
API_KEY
MODEL
```

### Web 页面无法连接模型

确认 `BASE_URL` 指向 OpenAI 兼容服务的根地址，并确认 `/v1/chat/completions` 可从当前网络访问。不要把聊天接口完整地址重复拼接到 `BASE_URL`。

### CLI 显示权限被拒绝

使用 `/mode ask` 或 `/mode fast`，再确认操作；`readonly` 模式下不可执行写入和 Shell 操作。

### 修改 `tools_config.json` 后未生效

重启进程。配置加载顺序为显式 `TOOLS_CONFIG`、工作区配置、全局 `~/.goagent/tools_config.json`。

## 开发说明

项目按 Core、桥接层和应用入口分层。修改前请阅读 [AGENT.md](AGENT.md)。
