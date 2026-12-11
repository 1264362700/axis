package agent

import (
	"agent/tool"
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/log"
)

type Agent struct {
	SystemPrompt     string    `json:"systemPrompt"`
	Model            string    `json:"model"`
	BaseUrl          string    `json:"baseUrl"`
	ApiKey           string    `json:"apiKey"`
	Messages         []Message `json:"messages"`
	Client           *http.Client
	registry         *tool.Registry
	MaxStep          int64        `json:"max_step"`
	MaxHistory       int          `json:"max_history"`
	MaxContextTokens int          `json:"max_context_tokens"`
	MemoryStore      *MemoryStore `json:"-"`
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

	// OnToolConfirm 如果不为空，在执行高风险工具前会被调用（阻塞直到人工决定）。
	// 返回 approved=false 表示本次不执行，工具结果会写“被拒绝”，模型据此调整。
	OnToolConfirm func(call ToolCall) (approved bool, reason string)

	// OnToolEvent 如果不为空，工具开始/结束时会回调，供 UI 展示执行过程。
	// phase: "start" | "confirm" | "denied" | "done" | "error"
	OnToolEvent func(call ToolCall, phase string, result string)

	// 高风险工具集合（需要人工确认）；nil 表示用默认集合。
	riskyTools map[string]bool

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

// DeleteSession 删除会话
func (a *Agent) DeleteSession(id string) error {
	if !a.EnableMemory || a.MemoryStore == nil {
		return fmt.Errorf("记忆功能未启用")
	}
	return a.MemoryStore.Delete(id)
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
		status["chunks"] = len(a.RAGStore.Chunks)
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
	if a.EnableRAG && a.AutoInjectRAG {
		a.RetrieveAndInject(ctx, input)
	}
}

func (a *Agent) runLoopCore(ctx context.Context, input string, attachments []Attachment, onChunk func(string)) (string, error) {
	a.Messages = append(a.Messages, Message{
		Role:        "user",
		Message:     input,
		Attachments: attachments,
	})
	_ = a.saveMessages()

	var full strings.Builder
	for i := 0; i < int(a.MaxStep); i++ {
		if a.TokenBudget > 0 && a.tokensUsed >= a.TokenBudget {
			return "", fmt.Errorf("会话 token 预算已用尽（预算 %d，已用 %d），请调大 TOKEN_BUDGET 或精简上下文", a.TokenBudget, a.tokensUsed)
		}
		reply, err := a.sendMessageStream(ctx, func(chunk string) {
			full.WriteString(chunk)
			if onChunk != nil {
				onChunk(chunk)
			}
		})
		if err != nil {
			log.Error("大模型请求失败", "step", i+1, "err", err)
			return "", err
		}

		a.Messages = append(a.Messages, *reply)
		_ = a.saveMessages()
		if len(reply.ToolCalls) == 0 {
			if onChunk != nil {
				return full.String(), nil
			}
			return reply.Message, nil
		}
		log.Warn("大模型决定调用工具", "step", i+1, "count", len(reply.ToolCalls))
		toolResults := a.executeTools(ctx, reply.ToolCalls)
		a.Messages = append(a.Messages, toolResults...)
		_ = a.saveMessages()
	}

	return "", fmt.Errorf("超出循环次数上限: %d次", a.MaxStep)
}

func (a *Agent) Register(t tool.Tool) error {
	err := a.registry.Register(t)
	if err != nil {
		return fmt.Errorf("注册失败, %w", err)
	}
	return nil
}

func (a *Agent) GetToolDefinitions() []ModelTool {
	var definitions []ModelTool
	for _, toolFunc := range a.registry.GetAllTools() {
		definitions = append(definitions, ModelTool{
			Type:     "function",
			Function: toolFunc.Definition(),
		})
	}
	return definitions
}

// NewAgent 构造 Agent，配置从环境变量读取：MODEL/API_KEY/BASE_URL/MAX_STEP/SYSTEM_PROMPT/TOKEN_BUDGET
func NewAgent() *Agent {
	maxStep, err := strconv.ParseInt(os.Getenv("MAX_STEP"), 10, 64)
	if err != nil || maxStep <= 0 {
		maxStep = 10
	}
	systemPrompt := os.Getenv("SYSTEM_PROMPT")
	if systemPrompt == "" {
		systemPrompt = BuildDefaultSystemPrompt("")
	}
	tokenBudget, _ := strconv.ParseInt(os.Getenv("TOKEN_BUDGET"), 10, 64)
	if tokenBudget < 0 {
		tokenBudget = 0
	}
	return &Agent{
		SystemPrompt:     systemPrompt,
		Model:            os.Getenv("MODEL"),
		ApiKey:           os.Getenv("API_KEY"),
		BaseUrl:          strings.TrimRight(os.Getenv("BASE_URL"), "/"),
		MaxStep:          maxStep,
		MaxHistory:       20,
		MaxContextTokens: 24000,
		TokenBudget:      tokenBudget,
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
	}
}
