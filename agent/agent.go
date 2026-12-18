package agent

import (
	"agent/tool"
	"context"
	"fmt"
	"net/http"
	"os"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/log"
)

const (
	// PermissionReadOnly 只读模式：拦截所有高风险写/执行工具。
	PermissionReadOnly = "readonly"
	// PermissionAsk 默认模式：高风险工具需人工确认（支持会话级白名单）。
	PermissionAsk = "ask"
	// PermissionFast 快速审查模式：首次非高危 L1 操作确认一次，批准后本会话自动放行全部 L1；L2 仍逐次审批。
	PermissionFast = "fast"
	// PermissionAuto 自动模式：高风险工具自动放行。
	PermissionAuto = "auto"

	// ScopeFastL1 会话级“全部非高危(L1)放行”白名单标识。
	ScopeFastL1 = "*:L1_ELEVATED"
)

type Agent struct {
	SystemPrompt     string    `json:"systemPrompt"`
	Model            string    `json:"model"`
	BaseUrl          string    `json:"baseUrl"`
	ApiKey           string    `json:"apiKey"`
	Messages         []Message `json:"messages"`
	Client           *http.Client
	registry         *tool.Registry
	MaxStep            int64        `json:"max_step"` // <=0 表示不限步数（受 Doom Loop 熔断、MaxRunDuration 与 TokenBudget 兜底）
	SubAgentMaxStep    int64        `json:"sub_agent_max_step,omitempty"`
	AdaptiveSteps      bool         `json:"adaptive_steps,omitempty"`
	StepExtendSize     int          `json:"step_extend_size,omitempty"`
	MaxHistory         int          `json:"max_history"`
	MaxContextTokens   int          `json:"max_context_tokens"`
	Profile            string       `json:"profile"`
	WorkDir            string       `json:"work_dir,omitempty"`
	AuditLogPath       string       `json:"-"`
	EnableFileMentions bool         `json:"enable_file_mentions"`
	MemoryStore        *MemoryStore `json:"-"`
	CurrentSession   *Session     `json:"-"`
	EnableMemory     bool         `json:"enable_memory"`
	RAGStore         *RAGStore    `json:"-"`
	EnableRAG        bool         `json:"enable_rag"`
	AutoInjectRAG    bool         `json:"auto_inject_rag"`
	RAGDir           string       `json:"rag_dir"`
	Metrics          *Metrics     `json:"-"`

	// TokenBudget 单会话 token 预算（0 = 不限）。超限时 runLoopCore 直接中止并提示。
	TokenBudget int64 `json:"token_budget"`
	// tokensUsed 当前会话已消耗 token 数（NewSession/SwitchSession 时清零）。
	tokensUsed int64

	// ToolTimeout 单工具默认超时（<=0 时回退默认 60s；SubAgentTool 使用自身 180s 超时）。
	ToolTimeout time.Duration `json:"-"`
	// MaxRunDuration 单次 Run 的最大总时长预算（<=0 表示不限，默认 10m；超限触发软着陆总结）。
	MaxRunDuration time.Duration `json:"-"`
	// ToolMaxRetries 只读工具（L0_SAFE）瞬态失败最大重试次数。
	ToolMaxRetries int `json:"tool_max_retries,omitempty"`

	// Skills 渐进式技能注册表（由 EnableSkills 初始化）。
	Skills *SkillRegistry `json:"-"`

	// Router 多模型健康路由与自动故障转移器（由 EnableModelFailover 初始化）。
	Router          *ModelRouter        `json:"-"`
	OnModelFailover func(FailoverEvent) `json:"-"`

	// ExperienceStore 跨会话经验与避坑记忆存储（由 EnableExperiences 初始化）。
	ExperienceStore  *ExperienceStore `json:"-"`
	EnableExperience bool             `json:"enable_experience"`

	// Checkpoints 会话内时间旅行检查点管理器（支持保存、回退、分叉与 Diff）。
	Checkpoints *CheckpointManager `json:"-"`

	// ToolCache 确定性 L0 只读工具缓存（写操作自动失效）。
	ToolCache *ToolCache `json:"-"`

	// DryRun 预演沙箱管理器（拦截写操作进入暂存队列，支持一键原子提交或丢弃）。
	DryRun *DryRunManager `json:"-"`

	// ToolDiscovery 动态工具发现控制器（超出阈值时仅挂载核心工具，通过 search_tools 按需解锁）。
	ToolDiscovery *ToolDiscovery `json:"-"`

	// ScratchDir 大工具输出落盘目录（为空时回退 ~/.goagent/scratch）。
	ScratchDir string `json:"-"`
	// EnablePromptCache 是否在请求静态 system 消息上附加 cache_control 断点。
	EnablePromptCache bool `json:"enable_prompt_cache,omitempty"`

	// Events 统一事件总线（广播推理、工具、状态、队列、容灾与轨迹事件，保留各 On* 回调兼容）。
	Events *EventBus `json:"-"`

	// Tasks 后台命令与守护进程管理器。
	Tasks *TaskManager `json:"-"`

	// Hooks 声明式生命周期钩子引擎（仅宿主 Profile 启用）。
	Hooks *HookEngine `json:"-"`

	// 异步子智能体结果缓存。
	subAgentsMu sync.RWMutex
	subAgents   map[string]SubAgentRunResult

	// 运行模式（execute / plan）与规划审批回调。
	runModeMu                 sync.RWMutex
	runMode                   string
	LastPlan                  string                                                      `json:"last_plan,omitempty"`
	OnPlanApprovalWithContext PlanApprovalFunc                                            `json:"-"`
	OnAskUserWithContext      func(ctx context.Context, req AskUserRequest) (AskUserResponse, error) `json:"-"`

	// mcpMu / mcpClients 记录已启动的 MCP 客户端，供 Agent.Close() 优雅回收子进程。
	mcpMu      sync.Mutex
	mcpClients []*MCPClient

	// TraceDir 运行态 JSONL 轨迹目录（默认 ~/.goagent/traces）。
	TraceDir string `json:"-"`
	// DisableTrace 关闭磁盘轨迹记录。
	DisableTrace bool `json:"-"`
	// OnTraceEvent 轨迹事件实时回调。
	OnTraceEvent func(ev TraceEvent) `json:"-"`

	// OnToolConfirm 如果不为空，在执行高风险工具前会被调用（阻塞直到人工决定）。
	// 返回 approved=false 表示本次不执行，工具结果会写“被拒绝”，模型据此调整。
	OnToolConfirm func(call ToolCall) (approved bool, reason string)

	// OnToolConfirmWithContext 带上下文的审批回调，中断或插话取消时可立即解除阻塞。
	OnToolConfirmWithContext func(ctx context.Context, call ToolCall) (approved bool, reason string)

	// OnToolEvent 如果不为空，工具开始/结束时会回调，供 UI 展示执行过程。
	// phase: "start" | "confirm" | "denied" | "done" | "error"
	OnToolEvent func(call ToolCall, phase string, result string)

	// OnInputInjected 在运行中途排队消息被注入上下文时回调，供 SSE 通知前端。
	OnInputInjected func(in QueuedInput)

	// OnQueueChange 当待注入/插话/续跑队列发生变化时回调。
	OnQueueChange func(queue []QueuedInput)

	// OnRunStateChange 当运行阶段或步数变化时回调。
	OnRunStateChange func(status RunStatus)

	// OnReasoningChunk 收到推理模型（reasoning_content）增量时实时回调。
	OnReasoningChunk func(chunk string)

	// OnStepsUpdate 任务步骤清单更新时回调，供 UI 展示 Live Task Checklist。
	OnStepsUpdate func(steps []TaskStep)

	// OnStepBudgetReached 当显式设置了 MaxStep > 0 且即将耗尽时回调；返回 >0 表示动态追加步数继续执行。
	OnStepBudgetReached func(currentStep, maxStep int) int `json:"-"`

	// UndoLastFileChange 撤销最近一次磁盘文件改动（由 bootstrap 绑定到 FileSandbox.History）。
	UndoLastFileChange func() (string, error)

	// ChangeWorkDir 动态切换工作区目录（由 bootstrap 绑定）。
	ChangeWorkDir func(dir string) (string, error)

	// 任务步骤清单
	stepsMu      sync.RWMutex
	CurrentSteps []TaskStep

	// 高风险工具集合（需要人工确认）；nil 表示用默认集合。
	riskyTools map[string]bool

	// 权限与会话级白名单
	permMu         sync.RWMutex
	confirmMu      sync.Mutex
	PermissionMode string
	sessionAllowed map[string]bool

	// 中途插队引导队列（使用独立锁，避免阻塞在 runMu 上）
	queueMu      sync.Mutex
	queuedInputs []QueuedInput
	queueSeq     atomic.Int64

	// 运行态与中断/插话控制句柄（使用独立锁，绝不阻塞在 runMu 上）
	ctrlMu  sync.Mutex
	runCtrl *runControl

	// 可选模型与自定义端点列表
	AvailableModels     []string
	defaultBaseURL      string
	defaultAPIKey       string
	usingCustomEndpoint bool
	modelEndpoints      map[string]ModelEndpoint
	modelStorePath      string

	// runMu 串行化 Run/RunStream，保护 Messages 和会话切换。
	runMu sync.Mutex
}

type Function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

func (a *Agent) trimMessage() {
	if len(a.Messages) <= a.MaxHistory {
		return
	}
	difference := len(a.Messages) - a.MaxHistory
	startIdxR := difference
	startIdxL := startIdxR - 1
	outIdx := -1
	for startIdxL >= 1 || startIdxR < len(a.Messages) {
		if startIdxL >= 1 {
			if a.Messages[startIdxL].Role == "user" {
				outIdx = startIdxL
				break
			}
			startIdxL--
		}
		if startIdxR < len(a.Messages) {
			if a.Messages[startIdxR].Role == "user" {
				outIdx = startIdxR
				break
			}
			startIdxR++
		}
	}
	if outIdx == -1 {
		// 兜底：窗口内找不到 user 边界时（例如全是 tool/assistant），
		// 直接保留 system + 尾部 MaxHistory 条，防止上下文无限增长。
		// 切点向后跳过开头的 tool 消息，避免切断 tool_calls 与 tool 结果的配对。
		outIdx = difference
		for outIdx < len(a.Messages) && a.Messages[outIdx].Role == "tool" {
			outIdx++
		}
		if outIdx >= len(a.Messages) {
			outIdx = len(a.Messages) - 1
		}
	}
	a.Messages = append([]Message{a.Messages[0]}, a.Messages[outIdx:]...)
}

// EnableMemorySupport 启用记忆功能
func (a *Agent) EnableMemorySupport(dir string) error {
	if a.EnableMemory {
		return nil // 已启用
	}
	store, err := NewMemoryStore(dir)
	if err != nil {
		return fmt.Errorf("初始化记忆存储失败: %w", err)
	}
	a.MemoryStore = store
	a.EnableMemory = true
	// 创建默认会话
	a.CurrentSession = store.Create("默认会话")
	a.tokensUsed = 0
	a.ClearSteps()
	if len(a.CurrentSession.Messages) > 0 {
		a.Messages = append(a.Messages, a.CurrentSession.Messages...)
	}
	return nil
}

// NewSession 创建新会话（与 Run 互斥）
func (a *Agent) NewSession(title string) error {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if !a.EnableMemory || a.MemoryStore == nil {
		return fmt.Errorf("记忆功能未启用，请先调用 EnableMemorySupport")
	}
	a.CurrentSession = a.MemoryStore.Create(title)
	a.tokensUsed = 0
	a.ClearSteps()
	if a.Checkpoints != nil {
		a.Checkpoints.Clear()
	}
	if a.ToolCache != nil {
		a.ToolCache.InvalidateAll("new_session")
	}
	if a.ToolDiscovery != nil {
		a.ToolDiscovery.ResetActivated()
	}
	a.Messages = []Message{
		{
			Role:    "system",
			Message: a.SystemPrompt,
		},
	}
	return nil
}

// ListSessions 列出所有会话
func (a *Agent) ListSessions() []*Session {
	if !a.EnableMemory || a.MemoryStore == nil {
		return nil
	}
	return a.MemoryStore.List()
}

// SwitchSession 切换会话（与 Run 互斥：不能在模型跑一半时换掉 Messages）
func (a *Agent) SwitchSession(id string) error {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if !a.EnableMemory || a.MemoryStore == nil {
		return fmt.Errorf("记忆功能未启用")
	}
	s, ok := a.MemoryStore.Get(id)
	if !ok {
		return fmt.Errorf("会话不存在: %s", id)
	}
	a.CurrentSession = s
	a.tokensUsed = 0
	a.ClearSteps()
	if a.Checkpoints != nil {
		a.Checkpoints.Clear()
	}
	if a.ToolCache != nil {
		a.ToolCache.InvalidateAll("switch_session")
	}
	if a.ToolDiscovery != nil {
		a.ToolDiscovery.ResetActivated()
	}
	a.Messages = []Message{}
	if len(s.Messages) > 0 {
		a.Messages = append(a.Messages, s.Messages...)
	} else {
		a.Messages = append(a.Messages, Message{
			Role:    "system",
			Message: a.SystemPrompt,
		})
	}
	return nil
}

// GetSessionMessages 返回指定会话的持久化消息副本（供前端回显历史对话）。
func (a *Agent) GetSessionMessages(id string) ([]Message, error) {
	if !a.EnableMemory || a.MemoryStore == nil {
		return nil, fmt.Errorf("记忆功能未启用")
	}
	s, ok := a.MemoryStore.Get(id)
	if !ok {
		return nil, fmt.Errorf("会话不存在: %s", id)
	}
	out := make([]Message, len(s.Messages))
	copy(out, s.Messages)
	return out, nil
}

// DeleteSession 删除会话（若删除当前会话则同步清空 CurrentSession 引用）。
func (a *Agent) DeleteSession(id string) error {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if !a.EnableMemory || a.MemoryStore == nil {
		return fmt.Errorf("记忆功能未启用")
	}
	if err := a.MemoryStore.Delete(id); err != nil {
		return err
	}
	if a.CurrentSession != nil && a.CurrentSession.ID == id {
		a.CurrentSession = nil
	}
	return nil
}

// CurrentSessionID 返回当前会话 ID（供 UI 使用）
func (a *Agent) CurrentSessionID() string {
	if a.CurrentSession != nil {
		return a.CurrentSession.ID
	}
	return ""
}

// saveMessages 保存当前消息到会话（剥离大体积 Base64 图片数据避免 JSON 膨胀）。
func (a *Agent) saveMessages() error {
	if !a.EnableMemory || a.MemoryStore == nil || a.CurrentSession == nil {
		return nil
	}
	sanitized := make([]Message, len(a.Messages))
	for i, m := range a.Messages {
		sanitized[i] = m
		if len(m.Attachments) > 0 {
			atts := make([]Attachment, len(m.Attachments))
			for j, att := range m.Attachments {
				atts[j] = att
				if len(att.Base64) > 1024 {
					atts[j].Base64 = "" // 仅保留文件名与 MIME 元信息，避免会话文件暴涨
				}
			}
			sanitized[i].Attachments = atts
		}
	}
	return a.MemoryStore.ReplaceMessages(a.CurrentSession.ID, sanitized)
}

// EnableRAGSupport 启用 RAG 知识库：加载目录下 .txt/.md 并建索引，同时注册 search_knowledge 工具按需检索。
// dir 为空时默认 ./knowledge。embedding 不可用时自动退化为 TF-IDF。
func (a *Agent) EnableRAGSupport(ctx context.Context, dir string) error {
	if dir == "" {
		if v := os.Getenv("KNOWLEDGE_DIR"); v != "" {
			dir = v
		} else {
			dir = "knowledge"
		}
	}
	embedder := NewOpenAIEmbeddingService(a.BaseUrl, a.ApiKey)
	store := NewRAGStore(embedder)
	if os.Getenv("RAG_FORCE_TFIDF") == "1" {
		store.UseTFIDF = true
	}
	n, err := store.LoadDirectory(ctx, dir)
	if err != nil {
		return fmt.Errorf("加载知识库失败: %w", err)
	}
	a.RAGStore = store
	a.EnableRAG = n > 0
	a.RAGDir = dir

	// 注册 search_knowledge 工具（如果尚未注册）
	if a.registry != nil {
		if _, err := a.registry.GetTool("search_knowledge"); err != nil {
			_ = a.Register(&SearchKnowledgeTool{agent: a})
		}
	}

	log.Info("RAG 知识库已启用", "dir", dir, "chunks", n)
	return nil
}

// RAGStatus 返回知识库当前状态（供 UI 查询）。
func (a *Agent) RAGStatus() map[string]interface{} {
	status := map[string]interface{}{
		"enable": a.EnableRAG,
		"dir":    a.RAGDir,
		"chunks": 0,
	}
	if a.RAGStore != nil {
		status["chunks"] = a.RAGStore.ChunkCount()
	}
	return status
}

// GetMetrics 返回当前运行时指标快照。
func (a *Agent) GetMetrics() MetricsSnapshot {
	return a.Metrics.Snapshot()
}

// SetSystemPrompt 更新系统提示词，并把 Messages[0] 同步为新的 system 消息（与 Run 互斥）。
func (a *Agent) SetSystemPrompt(prompt string) error {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	a.SystemPrompt = prompt
	if len(a.Messages) > 0 && a.Messages[0].Role == "system" {
		a.Messages[0].Message = prompt
	} else {
		a.Messages = append([]Message{{Role: "system", Message: prompt}}, a.Messages...)
	}
	return nil
}

// Run 是统一入口，main.go 直接调用。
// 同一 Agent 上的 Run/RunStream/SwitchSession 串行执行，避免并发请求互相踩 Messages。
func (a *Agent) Run(ctx context.Context, input string) (string, error) {
	return a.RunWithAttachments(ctx, input, nil)
}

// RunWithAttachments 带附件的非流式运行入口。
func (a *Agent) RunWithAttachments(ctx context.Context, input string, attachments []Attachment) (string, error) {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	a.prepareRunContext(ctx, input)
	return a.runLoopCore(ctx, input, attachments, nil)
}

// RunStream 同 Run，但会把模型增量文本回调给 onChunk，供前端打字机显示。
func (a *Agent) RunStream(ctx context.Context, input string, onChunk func(string)) (string, error) {
	return a.RunStreamWithAttachments(ctx, input, nil, onChunk)
}

// RunStreamWithAttachments 带附件的流式运行入口（线程安全）。
func (a *Agent) RunStreamWithAttachments(ctx context.Context, input string, attachments []Attachment, onChunk func(string)) (string, error) {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	a.prepareRunContext(ctx, input)
	return a.runLoopCore(ctx, input, attachments, onChunk)
}

// RunWithMemory 带记忆的运行（Run 的别名，保持兼容）
func (a *Agent) RunWithMemory(ctx context.Context, input string) (string, error) {
	return a.Run(ctx, input)
}

func (a *Agent) prepareRunContext(ctx context.Context, input string) {
	if err := a.TrimWithSummary(ctx); err != nil {
		log.Warn("摘要修剪失败，回退普通修剪", "err", err)
		a.trimMessage()
	}
	if a.EnableExperience && a.ExperienceStore != nil {
		a.InjectExperiences(input)
	}
	if a.EnableRAG && a.AutoInjectRAG {
		a.RetrieveAndInject(ctx, input)
	}
	if a.Hooks != nil {
		if res, err := a.Hooks.Run(ctx, HookSessionStart, "session", ""); err == nil && strings.TrimSpace(res.Output) != "" {
			a.Messages = append(a.Messages, Message{
				Role:    "system",
				Message: "[SessionStart Hook]\n" + res.Output,
			})
		}
	}
}

func (a *Agent) runLoopCore(ctx context.Context, input string, attachments []Attachment, onChunk func(string)) (finalOut string, finalErr error) {
	runStart := time.Now()
	runCtx, finishRun := a.beginRun(ctx)
	defer finishRun()

	stopReason := "completed"
	defer func() {
		status := "ok"
		detail := ""
		if finalErr != nil {
			status = "error"
			detail = finalErr.Error()
			if IsInterrupted(finalErr) {
				stopReason = "interrupted"
			} else if stopReason == "completed" {
				stopReason = "error"
			}
		}
		a.RecordTrace(TraceEvent{
			Type:       "run_finished",
			DurationMs: time.Since(runStart).Milliseconds(),
			Status:     status,
			Detail:     detail,
			StopReason: stopReason,
		})
	}()

	defer func() {
		if r := recover(); r != nil {
			stack := string(debug.Stack())
			if len(stack) > 1200 {
				stack = stack[:1200]
			}
			log.Error("Agent 主循环捕获 panic，已拦截并交由模型诊断", "recover", r, "stack", stack)
			if runCtx.Err() != nil {
				stopReason = "interrupted"
				finalOut = ""
				finalErr = a.wrapInterruptError(runCtx.Err())
				return
			}
			stopReason = "panic_recovered"
			diagOut := a.recoverWithModelDiagnosis(runCtx, fmt.Sprintf("%v", r), onChunk)
			finalOut = diagOut
			finalErr = nil
		}
	}()

	userContent := input
	if a.EnableFileMentions {
		userContent = ExpandFileMentions(a.WorkDir, input)
	}
	if a.Checkpoints != nil {
		a.saveCheckpointLocked(fmt.Sprintf("auto:turn-%d", countUserTurns(a.Messages)+1), true)
	}
	a.Messages = append(a.Messages, Message{
		Role:        "user",
		Message:     userContent,
		Attachments: attachments,
	})
	_ = a.saveMessages()

	injectOne := func(q QueuedInput) {
		qMsg := q.Message
		if a.EnableFileMentions {
			qMsg = ExpandFileMentions(a.WorkDir, qMsg)
		}
		a.Messages = append(a.Messages, Message{
			Role:        "user",
			Message:     qMsg,
			Attachments: q.Attachments,
		})
		if a.OnInputInjected != nil {
			a.OnInputInjected(q)
		}
		a.emitEvent(EventInputInjected, q)
		_ = a.saveMessages()
	}

	injectByModes := func(modes ...InputMode) int {
		queued := a.drainQueuedByModes(modes...)
		for _, q := range queued {
			injectOne(q)
		}
		return len(queued)
	}

	var full strings.Builder
	maxSteps := int(a.MaxStep)
	unlimited := maxSteps <= 0
	if unlimited {
		maxSteps = 0
	}
	lastFP := ""
	repeatCount := 0
	var recentFPs []string
	consecutiveErrRounds := 0
	doomStrikes := 0
	const maxDoomStrikes = 3
	nearLimitWarned := false
	durationExceeded := false
	doomLoopExceeded := false
	actualSteps := 0
	extendBudget := func(delta int) {
		if unlimited || delta <= 0 {
			return
		}
		maxSteps += delta
	}

	for i := 0; unlimited || i < maxSteps; i++ {
		if runCtx.Err() != nil {
			stopReason = "interrupted"
			return "", a.wrapInterruptError(runCtx.Err())
		}
		if a.MaxRunDuration > 0 && time.Since(runStart) >= a.MaxRunDuration {
			durationExceeded = true
			break
		}
		actualSteps = i + 1
		if a.TokenBudget > 0 && a.tokensUsed >= a.TokenBudget {
			stopReason = "token_budget_exceeded"
			return "", fmt.Errorf("会话 token 预算已用尽（预算 %d，已用 %d），请调大 TOKEN_BUDGET 或精简上下文", a.TokenBudget, a.tokensUsed)
		}

		// 若步前已有 steer 或 inject 消息，先注入上下文再发起推理
		if a.consumeSteerPending() {
			n := injectByModes(InputModeSteer, InputModeInject)
			extendBudget(n)
		} else if n := injectByModes(InputModeSteer, InputModeInject); n > 0 {
			extendBudget(n)
		}

		// 循环内动态上下文压缩：单轮长工具链超过 MaxContextTokens 时自动压缩历史，防止撑爆窗口
		if a.MaxContextTokens > 0 && estimateMessagesTokens(a.Messages) > a.MaxContextTokens {
			beforeMsgs := len(a.Messages)
			if err := a.TrimWithSummary(runCtx); err != nil {
				log.Warn("循环内摘要压缩失败，回退普通修剪", "err", err)
				a.trimMessage()
			}
			a.RecordTrace(TraceEvent{
				Type:   "context_trimmed",
				Step:   i + 1,
				Detail: fmt.Sprintf("messages: %d -> %d", beforeMsgs, len(a.Messages)),
			})
			_ = a.saveMessages()
		}

		if !unlimited && maxSteps >= 4 && i == maxSteps-2 && !nearLimitWarned {
			nearLimitWarned = true
			a.Messages = append(a.Messages, Message{
				Role:    "system",
				Message: "【步数提醒】剩余可执行步数不多，请停止非必要的重复探索，尽快收敛并汇总当前结果。",
			})
		}

		a.setRunPhase(RunPhaseThinking, i+1, maxSteps, nil)
		stepCtx, finishStep := a.beginStep(runCtx)
		stepStreamed := false
		llmStart := time.Now()
		reply, err := a.sendMessageStream(stepCtx, func(chunk string) {
			stepStreamed = true
			full.WriteString(chunk)
			if onChunk != nil {
				onChunk(chunk)
			}
		})
		finishStep()
		llmStatus := "ok"
		llmDetail := ""
		if err != nil {
			llmStatus = "error"
			llmDetail = err.Error()
		} else if reply != nil && len(reply.ToolCalls) > 0 {
			llmDetail = fmt.Sprintf("tool_calls=%d", len(reply.ToolCalls))
		}
		a.RecordTrace(TraceEvent{
			Type:       "model_called",
			Step:       i + 1,
			Model:      a.Model,
			DurationMs: time.Since(llmStart).Milliseconds(),
			Status:     llmStatus,
			Detail:     llmDetail,
		})

		if err != nil {
			// 1. 实时插话（Steer）触发的软打断：保留已有部分文本并立即转向处理新指示
			if a.consumeSteerPending() && runCtx.Err() == nil {
				if reply != nil && (strings.TrimSpace(reply.Message) != "" || strings.TrimSpace(reply.Reasoning) != "") {
					partial := *reply
					partial.ToolCalls = nil
					if strings.TrimSpace(partial.Message) != "" {
						partial.Message += "\n[已转向处理新指示]"
					}
					a.Messages = append(a.Messages, partial)
					_ = a.saveMessages()
				}
				n := injectByModes(InputModeSteer, InputModeInject)
				if n == 0 {
					extendBudget(1)
				} else {
					extendBudget(n)
				}
				repeatCount = 0
				lastFP = ""
				if stepStreamed && onChunk != nil {
					onChunk("\n\n")
					full.WriteString("\n\n")
				}
				continue
			}

			// 2. 硬中断（Interrupt / 外部 ctx 取消）：安全落盘已输出的部分回复后返回 ErrInterrupted
			if runCtx.Err() != nil {
				if reply != nil && (strings.TrimSpace(reply.Message) != "" || strings.TrimSpace(reply.Reasoning) != "") {
					partial := *reply
					partial.ToolCalls = nil
					if strings.TrimSpace(partial.Message) != "" {
						partial.Message += "\n[已中断]"
					}
					a.Messages = append(a.Messages, partial)
					_ = a.saveMessages()
				}
				return "", a.wrapInterruptError(runCtx.Err())
			}

			log.Error("大模型请求失败", "step", i+1, "err", err)
			return "", err
		}

		a.Messages = append(a.Messages, *reply)
		_ = a.saveMessages()

		if len(reply.ToolCalls) == 0 {
			repeatCount = 0
			lastFP = ""
			if n := injectByModes(InputModeSteer, InputModeInject); n > 0 {
				extendBudget(n)
				if full.Len() > 0 && onChunk != nil {
					onChunk("\n\n")
					full.WriteString("\n\n")
				}
				continue
			}
			if next, ok := a.popNextFollowUp(); ok {
				injectOne(next)
				extendBudget(1)
				if full.Len() > 0 && onChunk != nil {
					onChunk("\n\n")
					full.WriteString("\n\n")
				}
				continue
			}
			if onChunk != nil {
				return full.String(), nil
			}
			return reply.Message, nil
		}

		// 工具执行前检查是否刚收到实时插话：若已触发 Steer，避免执行过时工具并剥离未配对的 ToolCalls
		if a.consumeSteerPending() && runCtx.Err() == nil {
			lastIdx := len(a.Messages) - 1
			if lastIdx >= 0 && a.Messages[lastIdx].Role == "assistant" {
				if strings.TrimSpace(a.Messages[lastIdx].Message) != "" {
					a.Messages[lastIdx].ToolCalls = nil
					a.Messages[lastIdx].Message += "\n[已转向处理新指示]"
				} else {
					a.Messages = a.Messages[:lastIdx]
				}
				_ = a.saveMessages()
			}
			n := injectByModes(InputModeSteer, InputModeInject)
			extendBudget(n)
			repeatCount = 0
			lastFP = ""
			continue
		}

		toolNames := make([]string, len(reply.ToolCalls))
		for idx, tc := range reply.ToolCalls {
			toolNames[idx] = tc.Function.Name
		}
		log.Info("大模型决定调用工具", "step", i+1, "count", len(reply.ToolCalls))
		a.setRunPhase(RunPhaseTooling, i+1, maxSteps, toolNames)
		toolCtx, finishToolStep := a.beginStep(runCtx)
		toolResults := a.executeTools(toolCtx, reply.ToolCalls)
		finishToolStep()
		a.Messages = append(a.Messages, toolResults...)

		// Doom Loop 检测：连续 3 轮相同指纹、A-B-A-B 交替死循环、或连续 3 轮工具全报错时注入纠偏提示
		triggeredDoomThisStep := false
		fp := toolCallFingerprint(reply.ToolCalls)
		fpChanged := fp != lastFP
		if fp == lastFP && fp != "" {
			repeatCount++
		} else {
			lastFP = fp
			repeatCount = 1
		}
		if repeatCount >= 3 {
			log.Warn("检测到连续重复工具调用，注入纠偏提示", "fingerprint", fp)
			a.RecordTrace(TraceEvent{Type: "doom_loop_triggered", Step: i + 1, Status: "repeat", Detail: fp})
			a.Messages = append(a.Messages, Message{
				Role:    "system",
				Message: "【系统纠偏】你已连续 3 轮执行完全相同的工具调用。请停止重复操作，更换排查思路、调整参数，或直接向用户说明当前遇到的阻塞原因。",
			})
			repeatCount = 0
			doomStrikes++
			triggeredDoomThisStep = true
		}

		if fp != "" {
			recentFPs = append(recentFPs, fp)
			if len(recentFPs) > 4 {
				recentFPs = recentFPs[len(recentFPs)-4:]
			}
			if len(recentFPs) == 4 && recentFPs[0] == recentFPs[2] && recentFPs[1] == recentFPs[3] && recentFPs[0] != recentFPs[1] {
				log.Warn("检测到 A-B-A-B 交替工具循环，注入纠偏提示", "fpA", recentFPs[0], "fpB", recentFPs[1])
				a.RecordTrace(TraceEvent{Type: "doom_loop_triggered", Step: i + 1, Status: "alternating", Detail: recentFPs[0] + " <-> " + recentFPs[1]})
				a.Messages = append(a.Messages, Message{
					Role:    "system",
					Message: "【系统纠偏】检测到你在两个工具操作间交替循环且未取得新进展。请停止重复切换，直接基于已有信息收敛答案或说明阻塞原因。",
				})
				recentFPs = nil
				doomStrikes++
				triggeredDoomThisStep = true
			}
		}

		allErrThisRound := allToolErrors(toolResults)
		if allErrThisRound {
			consecutiveErrRounds++
			if consecutiveErrRounds >= 3 {
				log.Warn("检测到连续多轮工具全部失败，注入刹车提示", "rounds", consecutiveErrRounds)
				a.RecordTrace(TraceEvent{Type: "doom_loop_triggered", Step: i + 1, Status: "consecutive_errors"})
				a.Messages = append(a.Messages, Message{
					Role:    "system",
					Message: "【系统纠偏】工具已连续多轮执行失败，请停止盲目重试，分析根因或直接如实向用户说明阻塞原因。",
				})
				consecutiveErrRounds = 0
				doomStrikes++
				triggeredDoomThisStep = true
			}
		} else {
			consecutiveErrRounds = 0
			if fpChanged && !triggeredDoomThisStep {
				doomStrikes = 0
			}
		}

		_ = a.saveMessages()
		if runCtx.Err() != nil {
			return "", a.wrapInterruptError(runCtx.Err())
		}
		if doomStrikes >= maxDoomStrikes {
			doomLoopExceeded = true
			break
		}
		if a.consumeSteerPending() {
			n := injectByModes(InputModeSteer, InputModeInject)
			extendBudget(n)
		} else if n := injectByModes(InputModeSteer, InputModeInject); n > 0 {
			extendBudget(n)
		}

		// 若设置了显式 MaxStep 且本步即将耗尽：在仍有进展时自适应扩容，或交由 OnStepBudgetReached 回调决定
		if !unlimited && i+1 >= maxSteps {
			if a.AdaptiveSteps && !triggeredDoomThisStep && !allErrThisRound {
				chunk := a.StepExtendSize
				if chunk <= 0 {
					chunk = 20
				}
				maxSteps += chunk
				nearLimitWarned = false
				a.RecordTrace(TraceEvent{
					Type:   "step_budget_extended",
					Step:   i + 1,
					Status: "adaptive",
					Detail: fmt.Sprintf("+%d -> %d", chunk, maxSteps),
				})
			} else if a.OnStepBudgetReached != nil {
				if extra := a.OnStepBudgetReached(i+1, maxSteps); extra > 0 {
					maxSteps += extra
					nearLimitWarned = false
					a.RecordTrace(TraceEvent{
						Type:   "step_budget_extended",
						Step:   i + 1,
						Status: "hook",
						Detail: fmt.Sprintf("+%d -> %d", extra, maxSteps),
					})
				}
			}
		}
	}

	// 步数上限、死循环熔断或运行总时长软着陆：禁止继续调用工具，请求模型汇总已完成内容与未完成原因，避免直接报错丢弃前序工作
	wrapPrompt := "【步数上限软着陆】已达到本轮工具调用步数上限，请不要再调用任何工具，直接基于目前已收集到的全部信息与结果，清晰总结已完成的工作、当前结论以及尚未完成的部分（如有）。"
	if doomLoopExceeded {
		stopReason = "doom_loop_wrapup"
		wrapPrompt = "【死循环熔断软着陆】系统检测到连续多次重复调用或工具报错仍未收敛，已自动熔断工具循环。请不要再调用任何工具，直接基于目前已收集到的信息，向用户总结已完成内容、当前阻塞原因与后续建议。"
		log.Warn("多次触发 Doom Loop 仍未收敛，触发无工具软着陆总结", "strikes", doomStrikes)
	} else if durationExceeded {
		stopReason = "max_duration_wrapup"
		wrapPrompt = "【运行超时软着陆】已达到单次运行最长时长预算，请不要再调用任何工具，直接基于目前已收集到的全部信息与结果，清晰总结已完成的工作、当前结论以及尚未完成的部分（如有）。"
		log.Warn("达到运行总时长预算，触发无工具软着陆总结", "max_duration", a.MaxRunDuration)
	} else {
		stopReason = "max_step_wrapup"
		log.Warn("达到步数上限，触发无工具软着陆总结", "max_steps", maxSteps)
	}
	a.Messages = append(a.Messages, Message{
		Role:    "system",
		Message: wrapPrompt,
	})
	_ = a.saveMessages()
	if full.Len() > 0 && onChunk != nil {
		onChunk("\n\n")
		full.WriteString("\n\n")
	}
	if actualSteps <= 0 {
		actualSteps = maxSteps
	}
	a.setRunPhase(RunPhaseThinking, actualSteps, maxSteps, nil)
	wrapReply, wrapErr := a.sendMessageStreamNoTools(runCtx, func(chunk string) {
		full.WriteString(chunk)
		if onChunk != nil {
			onChunk(chunk)
		}
	})
	if wrapErr == nil && wrapReply != nil && strings.TrimSpace(wrapReply.Message) != "" {
		wrapReply.ToolCalls = nil
		a.Messages = append(a.Messages, *wrapReply)
		_ = a.saveMessages()
		if onChunk != nil {
			return full.String(), nil
		}
		return wrapReply.Message, nil
	}
	if doomLoopExceeded {
		return "", fmt.Errorf("检测到连续工具循环未收敛，已触发安全熔断")
	}
	if durationExceeded {
		return "", fmt.Errorf("超出单次运行最长时间预算: %s", a.MaxRunDuration)
	}
	return "", fmt.Errorf("超出循环次数上限: %d次", maxSteps)
}

func allToolErrors(results []Message) bool {
	if len(results) == 0 {
		return false
	}
	for _, r := range results {
		msg := strings.TrimSpace(r.Message)
		if !strings.HasPrefix(msg, "插件执行失败") &&
			!strings.HasPrefix(msg, "工具参数校验失败") &&
			!strings.HasPrefix(msg, "工具执行发生内部异常") &&
			!strings.HasPrefix(msg, "安全策略") &&
			!strings.HasPrefix(msg, "当前处于只读模式") {
			return false
		}
	}
	return true
}

// recoverWithModelDiagnosis 在主循环意外 panic 被拦截后，交由模型分析能否完成并向用户如实说明原因（绝不向用户输出 panic 堆栈）。
func (a *Agent) recoverWithModelDiagnosis(ctx context.Context, detail string, onChunk func(string)) string {
	a.Messages = append(a.Messages, Message{
		Role:    "system",
		Message: fmt.Sprintf("【系统异常恢复】上一步执行触发了内部异常（已安全拦截，未向用户输出 panic）：%s。请不要调用工具，直接分析该异常对当前任务的影响：如果换个方式或参数可以继续完成，请说明建议方案；如果当前确实无法完成，请如实向用户说明原因与限制。", detail),
	})
	_ = a.saveMessages()

	reply, err := a.sendMessageStreamNoTools(ctx, onChunk)
	if err == nil && reply != nil && strings.TrimSpace(reply.Message) != "" {
		reply.ToolCalls = nil
		a.Messages = append(a.Messages, *reply)
		_ = a.saveMessages()
		return reply.Message
	}
	fallback := "当前操作触发了内部异常，系统已安全拦截。该步骤暂时无法直接完成，请检查输入参数或运行环境后重试。"
	if onChunk != nil {
		onChunk(fallback)
	}
	return fallback
}

func toolCallFingerprint(calls []ToolCall) string {
	if len(calls) == 0 {
		return ""
	}
	parts := make([]string, len(calls))
	for i, c := range calls {
		parts[i] = c.Function.Name + ":" + strings.TrimSpace(c.Function.Arguments)
	}
	sort.Strings(parts)
	return strings.Join(parts, "|")
}

func (a *Agent) Register(t tool.Tool) error {
	err := a.registry.Register(t)
	if err != nil {
		return fmt.Errorf("注册失败, %w", err)
	}
	return nil
}

// GetAllToolDefinitions 返回所有已注册工具的定义（按名称排序，不受动态发现过滤影响）。
func (a *Agent) GetAllToolDefinitions() []ModelTool {
	toolsMap := a.registry.GetAllTools()
	names := make([]string, 0, len(toolsMap))
	for name := range toolsMap {
		names = append(names, name)
	}
	sort.Strings(names)
	definitions := make([]ModelTool, 0, len(names))
	for _, name := range names {
		definitions = append(definitions, ModelTool{
			Type:     "function",
			Function: toolsMap[name].Definition(),
		})
	}
	return definitions
}

func (a *Agent) GetToolDefinitions() []ModelTool {
	all := a.GetAllToolDefinitions()
	if a.ToolDiscovery != nil {
		return a.ToolDiscovery.FilterDefinitions(all)
	}
	return all
}

// NewAgent 构造 Agent，配置从环境变量读取：MODEL/MODELS/API_KEY/BASE_URL/MAX_STEP/MAX_RUN_DURATION/SYSTEM_PROMPT
func NewAgent() *Agent {
	maxStep, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("MAX_STEP")), 10, 64)
	if err != nil || maxStep <= 0 {
		maxStep = 0 // 默认不限步数，由 Doom Loop 熔断、MaxRunDuration 与 TokenBudget 兜底
	}
	maxRunDuration := 10 * time.Minute
	if rawDur := strings.TrimSpace(os.Getenv("MAX_RUN_DURATION")); rawDur != "" {
		if rawDur == "0" {
			maxRunDuration = 0
		} else if d, dErr := time.ParseDuration(rawDur); dErr == nil && d >= 0 {
			maxRunDuration = d
		}
	}
	cwd, _ := os.Getwd()
	systemPrompt := os.Getenv("SYSTEM_PROMPT")
	if systemPrompt == "" {
		systemPrompt = ComposeSystemPrompt(cwd)
	}
	model, models := parseAvailableModels(os.Getenv("MODEL"), os.Getenv("MODELS"))
	baseURL := strings.TrimRight(os.Getenv("BASE_URL"), "/")
	apiKey := os.Getenv("API_KEY")
	tokenBudget, _ := strconv.ParseInt(os.Getenv("TOKEN_BUDGET"), 10, 64)
	if tokenBudget < 0 {
		tokenBudget = 0
	}
	ag := &Agent{
		SystemPrompt:       systemPrompt,
		Model:              model,
		AvailableModels:    models,
		ApiKey:             apiKey,
		BaseUrl:            baseURL,
		defaultBaseURL:     baseURL,
		defaultAPIKey:      apiKey,
		modelEndpoints:     make(map[string]ModelEndpoint),
		MaxStep:            maxStep,
		StepExtendSize:     20,
		MaxHistory:         20,
		MaxContextTokens:   24000,
		WorkDir:            cwd,
		EnableFileMentions: true,
		EnablePromptCache:  os.Getenv("ENABLE_PROMPT_CACHE") == "1",
		TokenBudget:        tokenBudget,
		ToolTimeout:        60 * time.Second,
		MaxRunDuration:     maxRunDuration,
		ToolMaxRetries:     1,
		PermissionMode:     PermissionAsk,
		runMode:            ModeExecute,
		sessionAllowed:     make(map[string]bool),
		Messages: []Message{
			{
				Role:    "system",
				Message: systemPrompt,
			},
		},
		Client: &http.Client{
			Timeout: 120 * time.Second,
		},
		registry:     tool.NewToolRegistry(),
		EnableMemory: false,
		Metrics:      NewMetrics(),
		Checkpoints:  NewCheckpointManager(defaultMaxCheckpoints),
		ToolCache:    NewToolCache(defaultToolCacheTTL, defaultToolCacheMaxEntries),
		DryRun:       NewDryRunManager(),
		Events:       NewEventBus(),
	}
	ag.Tasks = ag.initTaskManager()
	return ag
}

// SetPermissionMode 切换权限模式（readonly / ask / fast / auto）。
func (a *Agent) SetPermissionMode(mode string) error {
	switch mode {
	case PermissionReadOnly, PermissionAsk, PermissionFast, PermissionAuto:
	default:
		return fmt.Errorf("无效权限模式: %s", mode)
	}
	a.permMu.Lock()
	a.PermissionMode = mode
	a.permMu.Unlock()
	return nil
}

// GetPermissionMode 返回当前权限模式。
func (a *Agent) GetPermissionMode() string {
	a.permMu.RLock()
	defer a.permMu.RUnlock()
	if a.PermissionMode == "" {
		return PermissionAsk
	}
	return a.PermissionMode
}

// AllowToolForSession 将指定工具加入当前会话的免确认白名单。
func (a *Agent) AllowToolForSession(name string) {
	if name == "" {
		return
	}
	a.permMu.Lock()
	if a.sessionAllowed == nil {
		a.sessionAllowed = make(map[string]bool)
	}
	a.sessionAllowed[name] = true
	a.permMu.Unlock()
}

// GrantFastL1ForSession 在当前会话一键放行全部 L1_ELEVATED 非高危操作（L2 极高危仍逐次审批）。
func (a *Agent) GrantFastL1ForSession() {
	a.AllowToolForSession(ScopeFastL1)
}

// IsFastL1Granted 返回当前会话是否已解锁“全部非高危(L1)放行”。
func (a *Agent) IsFastL1Granted() bool {
	return a.isSessionAllowed(ScopeFastL1)
}

func (a *Agent) isSessionAllowed(name string) bool {
	a.permMu.RLock()
	defer a.permMu.RUnlock()
	return a.sessionAllowed[name]
}

// ClearSessionAllowed 清空本会话已放行的工具白名单。
func (a *Agent) ClearSessionAllowed() {
	a.permMu.Lock()
	a.sessionAllowed = make(map[string]bool)
	a.permMu.Unlock()
}

// GetSessionAllowed 返回当前会话已放行的工具名列表。
func (a *Agent) GetSessionAllowed() []string {
	a.permMu.RLock()
	defer a.permMu.RUnlock()
	out := make([]string, 0, len(a.sessionAllowed))
	for k, v := range a.sessionAllowed {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// GetRiskyTools 返回当前受控的高风险工具列表。
func (a *Agent) GetRiskyTools() []string {
	src := defaultRiskyTools
	if a.riskyTools != nil {
		src = a.riskyTools
	}
	out := make([]string, 0, len(src))
	for k, v := range src {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// RollbackToUserTurn 回退到第 turnIndex（0-based）条用户消息之前，并返回该用户消息原文以便重新编辑。
func (a *Agent) RollbackToUserTurn(turnIndex int) (string, error) {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if turnIndex < 0 {
		return "", fmt.Errorf("无效回退索引: %d", turnIndex)
	}
	seen := 0
	targetIdx := -1
	for i, m := range a.Messages {
		if m.Role == "user" {
			if seen == turnIndex {
				targetIdx = i
				break
			}
			seen++
		}
	}
	if targetIdx == -1 {
		return "", fmt.Errorf("未找到第 %d 轮用户消息", turnIndex)
	}
	rolledText := a.Messages[targetIdx].Message
	a.Messages = append([]Message{}, a.Messages[:targetIdx]...)
	_ = a.saveMessages()
	return rolledText, nil
}

// EstimateContextTokens 返回当前上下文的近似 Token 数。
func (a *Agent) EstimateContextTokens() int {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	return estimateMessagesTokens(a.Messages)
}

func (a *Agent) setSteps(steps []TaskStep) {
	cp := make([]TaskStep, len(steps))
	copy(cp, steps)
	a.stepsMu.Lock()
	a.CurrentSteps = cp
	a.stepsMu.Unlock()
	if a.OnStepsUpdate != nil {
		a.OnStepsUpdate(cp)
	}
	a.emitEvent(EventSteps, cp)
}

// GetSteps 返回当前任务步骤清单副本。
func (a *Agent) GetSteps() []TaskStep {
	a.stepsMu.RLock()
	defer a.stepsMu.RUnlock()
	cp := make([]TaskStep, len(a.CurrentSteps))
	copy(cp, a.CurrentSteps)
	return cp
}

// EvaluateToolRisk 返回某次工具调用的四级风控判定（供审批 UI 与执行层共享）。
func (a *Agent) EvaluateToolRisk(call ToolCall) PolicyDecision {
	return EvaluateToolPolicy(a.WorkDir, call, a.riskyTools)
}

// AllowScopeForSession 将特定作用域（如 "run_command:go" 或 "write_file:workspace"）加入本会话免审批白名单。
func (a *Agent) AllowScopeForSession(scopeKey string) {
	a.AllowToolForSession(scopeKey)
}

// ClearSteps 清空当前任务步骤清单。
func (a *Agent) ClearSteps() {
	a.setSteps(nil)
}
