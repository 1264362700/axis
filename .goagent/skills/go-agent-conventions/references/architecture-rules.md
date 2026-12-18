# Go Agent 仓库核心架构与安全规则

## 1. 路径安全与防穿越
- 凡涉及工作区、技能目录或记忆目录的相对路径解析，必须使用 `filepath.Clean` + `platform.IsSubPath(root, target)` 进行边界校验，拒绝绝对路径与 `..` 穿越。

## 2. 四级工具风控（EvaluateToolPolicy）
- 新增或修改工具时，必须在 `agent/policy.go` 的 `EvaluateToolPolicy` 中明确其风险等级：
  - `L0_SAFE`：纯只读或无副作用交互，自动放行。
  - `L1_ELEVATED`：工作区内写入或受控脚本执行，支持 `AllowSessionTrust` + 细粒度 `ScopeKey`。
  - `L2_CRITICAL`：工作区外写入、删除等不可逆操作，强制逐次审批。
  - `L3_FORBIDDEN`：私钥/凭据读取或路径穿越，硬拦截。

## 3. SystemPrompt 前缀缓存稳定性
- 会话运行期间不要修改 SystemPrompt 头部内容；动态追加的经验、记忆或检索上下文统一放在尾部或用户消息前，保证前缀缓存命中率。

## 4. 并发与锁规范
- `Agent` 状态字段（如 `Messages`、`runMode`、`subAgents`）均有独立互斥锁保护，禁止在持锁期间调用外部 LLM 或阻塞等待用户输入。
