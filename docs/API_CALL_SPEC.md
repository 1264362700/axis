# 大模型接口调用与 Function Calling 协议规范

本文档梳理基于 OpenAI 兼容标准接口（如 DeepSeek、通义千问、Kimi、OpenAI 等）的调用协议与 Function Calling 报文时序规范。

---

## 一、请求接口与鉴权

- **Method**: `POST`
- **URL**: `{BASE_URL}/v1/chat/completions`
- **Headers**:
  ```http
  Content-Type: application/json
  Authorization: Bearer <API_KEY>
  ```
  > 注意：`Bearer` 与 Key 之间必须有且仅有一个空格。

---

## 二、报文结构体与 JSON 协议映射

### 1. 工具声明定义（Tools）
每个工具包装为一个 `ModelTool`：
```json
{
  "type": "function",
  "function": {
    "name": "Calculator",
    "description": "适用于两个数字的加减乘除",
    "parameters": {
      "type": "object",
      "properties": {
        "a": { "type": "number", "description": "第一个数字" },
        "b": { "type": "number", "description": "第二个数字" },
        "operation": { "type": "string", "enum": ["add", "subtract", "multiply", "divide"] }
      },
      "required": ["a", "b", "operation"],
      "additionalProperties": false
    }
  }
}
```

### 2. 消息体核心字段（Message）
| 字段名 | JSON 标签 | 角色/说明 |
| :--- | :--- | :--- |
| `Role` | `json:"role"` | `system` / `user` / `assistant` / `tool` |
| `Content` | `json:"content,omitempty"` | 消息文本内容；工具执行结果填在此处 |
| `ToolCalls`| `json:"tool_calls,omitempty"` | 当 assistant 决定调用工具时返回的数组 |
| `ToolCallID`| `json:"tool_call_id,omitempty"` | 当 role 为 `tool` 时必须携带，对应触发此工具的调用 ID |

---

## 三、Function Calling 完整交互时序图

```mermaid
sequenceDiagram
    autonumber
    actor User as 用户终端
    participant Agent as Go 本地程序
    participant LLM as 大模型 API

    User->>Agent: 输入："5乘以5等于多少"
    Note over Agent: 上下文添加: user: "5乘以5等于多少"
    Agent->>LLM: 第一次 POST: 带 tools + messages
    LLM-->>Agent: 返回: assistant, 带 tool_calls (id: call-xxx, func: Calculator)
    
    Note over Agent: 1. 上下文追加: assistant (带 tool_calls)<br/>2. 本地执行 Calculator.Execute(...) 计算出 25<br/>3. 上下文追加: tool (tool_call_id: call-xxx, content: "25")

    Agent->>LLM: 第二次 POST: 带完整 3 条上下文
    LLM-->>Agent: 返回: assistant, content: "5 乘以 5 等于 25"
    Note over Agent: 上下文追加: 最终 assistant 文本回答
    Agent-->>User: 终端打印回答
```

---

## 四、双向上下文数据结构对比

在发起第二次请求时，发送给大模型的 `messages` 数组真实形态如下：

```json
[
  {
    "role": "user",
    "content": "5乘以5等于多少"
  },
  {
    "role": "assistant",
    "content": null,
    "tool_calls": [
      {
        "id": "call-73ca928a-e338-4f7b-adf8-1c9ecc906a7f",
        "type": "function",
        "function": {
          "name": "Calculator",
          "arguments": "{\"a\":5,\"b\":5,\"operation\":\"multiply\"}"
        }
      }
    ]
  },
  {
    "role": "tool",
    "tool_call_id": "call-73ca928a-e338-4f7b-adf8-1c9ecc906a7f",
    "content": "25"
  }
]
```
大模型依据上下文中的 `tool_call_id` 与上一步发起的 `tool_calls[0].id` 成功配对后，即可精准生成最终答复。

---

## 五、模型列表获取（`GET /v1/models`）

除 `chat/completions` 外，OpenAI 兼容服务通常还提供模型发现接口，用于动态拉取当前 API Key 可用的模型，避免把模型名写死在 `MODEL` / `MODELS` 环境变量里。

### 1. 请求接口与鉴权

- **Method**: `GET`
- **URL**: `{BASE_URL}/v1/models`
- **Headers**:
  ```http
  Accept: application/json
  Authorization: Bearer <API_KEY>
  ```
- **URL 拼接规则**：`BASE_URL` 可能已包含 `/v1`（如 `https://openrouter.ai/api/v1`），也可能不包含（如 `https://api.deepseek.com`）。必须先去掉尾部 `/`，若 `BASE_URL` 以 `/v1` 结尾则只拼接 `/models`，否则拼接 `/v1/models`，严禁出现 `/v1/v1/models`。项目内由 `agent/request.go` 的 `buildOpenAIEndpoint` 统一处理。
- 使用当前**生效端点**：若通过 `AddModel` / `SetModel` 切换到自定义端点，则拉取该自定义端点（含其独立 API Key）的模型列表。

### 2. 响应报文结构

标准形态（`data` 数组，顺序由上游决定）：

```json
{
  "object": "list",
  "data": [
    {
      "id": "deepseek/deepseek-r1:free",
      "object": "model",
      "created": 1700000000,
      "owned_by": "deepseek"
    },
    {
      "id": "qwen/qwen3-coder:free",
      "object": "model",
      "owned_by": "alibaba"
    }
  ]
}
```

只需关注 `id`（模型名，等价于 `chat/completions` 请求体中的 `model` 字段），`name` / `owned_by` 可作为展示辅助信息。

**兼容形态**：部分厂商返回 `{"models":[...]}` 或直接返回顶层数组 `[{"id":"..."}]`；解析时三种形态都要支持，并对 `id` 去空白、去重、丢弃空值，条数设上限（本项目 `1000`）防止异常响应打爆内存。

### 3. 错误处理与脱敏

| 状态码 | 含义 | 处理 |
| :--- | :--- | :--- |
| `401` | API Key 无效/过期 | 提示检查 `API_KEY` |
| `404` | 端点不支持 `/v1/models` | 提示检查 `BASE_URL`，仍可手动添加模型 |
| `429` | 限流 | 提示稍后重试 |
| `5xx` | 上游不可用 | 提示稍后重试 |

- 网络异常统一映射为友好文案（超时 / 连接失败 / 中断），不暴露底层堆栈。
- 上游错误正文可能回显密钥，**返回前端与写日志前必须把 `API_KEY` 替换为 `***MASKED***`**。
- 请求带 `15s` 超时，响应体读取上限 `4MB`。

### 4. 与本地模型配置的关系

远端列表只做**发现**，不自动覆盖本地配置：

```text
GET /api/models/remote  →  agent.FetchRemoteModels()  →  GET {BASE_URL}/v1/models
        │                          │
        │                          └─ 返回 []RemoteModel（id / name / owned_by）
        └─ 前端「获取服务端模型」展示 + 筛选，点击「添加」
                 ↓
        POST /api/models/add  →  agent.AddModel()  →  加入 AvailableModels，可再设为当前模型
```

本地模型仍由 `MODEL` / `MODELS` 与 `POST /api/models/add` 维护，远端拉取失败不影响已有模型与对话功能。

### 5. 本项目 REST 端点

- `GET /api/models/remote`：返回 `{"models":[{"id":...,"name":...,"owned_by":...}], "current":..., "local":[...], "count":N}`；上游失败返回 `502` 与 `{"error":"<脱敏友好文案>"}`。
- `GET /api/models`：本地可选模型与端点配置（`current` / `models` / `endpoints` / `persistent`）。
- `POST /api/models/sync`：拉取远端并增量并入可选列表；Core 合入 `SyncRemoteModels` 后自动落盘，未合入时桥接层降级为 `FetchRemoteModels` + `AddModel`。
- `POST /api/models/fetch`：从请求体指定的 `base_url` / `api_key` 拉取列表（仅本次请求使用，不回显密钥、不改当前生效端点），需 Core 提供 `FetchRemoteModelsFrom`。
- `POST /api/models/store`：启用 `~/.goagent/models.json` 持久化（仅默认路径，不接受任意路径），需 Core 提供 `EnableModelStore`。
- `POST /api/models/add`、`POST /api/models/remove`、`POST /api/models`：添加 / 移除 / 切换模型。
