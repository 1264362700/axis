package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	agent2 "agent/agent"
	"agent/tool/builtin"
	"agent/internal/ui"
)

type confirmDecision struct {
	Approved    bool   `json:"approved"`
	Reason      string `json:"reason"`
	AlwaysAllow bool   `json:"always_allow"`
}

type confirmEntry struct {
	toolName string
	tier     string
	ch       chan confirmDecision
}

// fast 模式核心能力通过可选接口探测：核心尚未合入 fast API 时（如旧分支），
// 桥接层仍可正常编译与运行，只是 fast 放行能力为空操作。
type fastL1Granter interface{ GrantFastL1ForSession() }
type fastL1Checker interface{ IsFastL1Granted() bool }

// 模型管理增强能力同样通过可选接口探测：Core 尚未合入这些 API 时（如当前分支），
// 桥接层仍可正常编译运行，并降级到现有的 FetchRemoteModels + AddModel 组合。
type modelSyncer interface {
	SyncRemoteModels(ctx context.Context) ([]string, error)
}
type modelFetcherFrom interface {
	FetchRemoteModelsFrom(ctx context.Context, baseURL, apiKey string) ([]string, error)
}
type modelStoreEnabler interface {
	EnableModelStore(path string) error
}

// fastL1Granted 查询核心当前会话是否已一键放行全部 L1_ELEVATED 非高危操作。
func (s *Server) fastL1Granted() bool {
	if c, ok := any(s.agent).(fastL1Checker); ok {
		return c.IsFastL1Granted()
	}
	return false
}

// grantFastL1 调用核心一键放行全部 L1_ELEVATED 操作（不影响 L2_CRITICAL / L3_FORBIDDEN）。
func (s *Server) grantFastL1() bool {
	if g, ok := any(s.agent).(fastL1Granter); ok {
		g.GrantFastL1ForSession()
		return true
	}
	return false
}

// riskTierLabel 返回风控等级的展示文案（与 UI 保持一致）。
func riskTierLabel(tier string) string {
	switch tier {
	case agent2.RiskL0Safe:
		return "安全操作"
	case agent2.RiskL1Elevated:
		return "可控风险"
	case agent2.RiskL2Critical:
		return "极高危操作"
	case agent2.RiskL3Forbidden:
		return "禁止操作"
	default:
		return "待评估"
	}
}

type planDecision struct {
	Approved bool   `json:"approved"`
	Feedback string `json:"feedback"`
}

// Server 为 Web 与 Desktop 提供统一的 HTTP REST + 结构化 SSE 接口及共享静态资源。
type Server struct {
	agent         *agent2.Agent
	mode          string
	workDir       string
	sandbox       *builtin.FileSandbox
	confirmMu     sync.Mutex
	confirms      map[string]confirmEntry
	confirmID     atomic.Uint64
	planApprovals map[string]chan planDecision
	askUsers      map[string]chan agent2.AskUserResponse

	// 最近项目（工作区）列表：/api/workspace/* 维护，持久化到用户配置目录。
	wsMu       sync.Mutex
	wsProjects []string
	wsLoaded   bool

	// 会话扩展元数据（归档标记 + 占位标题自动生成）：桥接层维护，不改变核心会话文件格式。
	sessMu         sync.Mutex
	sessArchived   map[string]bool
	sessMetaLoaded bool
	sessMetaFile   string // 仅测试注入：覆盖默认的 axis/sessions_meta.json 路径

	// 模型持久化是否启用：桥接层记录，Core 的 EnableModelStore 合入后由 POST /api/models/store 点亮。
	modelStoreOn atomic.Bool
}

// New 创建统一服务实例，mode 通常为 "web" 或 "desktop"。
func New(ag *agent2.Agent, mode string) *Server {
	wd, _ := os.Getwd()
	return &Server{
		agent:         ag,
		mode:          mode,
		workDir:       wd,
		sandbox:       builtin.NewFileSandbox(wd),
		confirms:      make(map[string]confirmEntry),
		planApprovals: make(map[string]chan planDecision),
		askUsers:      make(map[string]chan agent2.AskUserResponse),
		sessArchived:  make(map[string]bool),
	}
}

// Handler 返回注册了所有静态资源与 API 路由的 http.Handler。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.serveAsset("assets/index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET /style.css", s.serveAsset("assets/style.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /app.js", s.serveAsset("assets/app.js", "application/javascript; charset=utf-8"))

	mux.HandleFunc("POST /api/chat/stream", s.handleChatStream)
	mux.HandleFunc("POST /api/chat/queue", s.handleChatQueue)
	mux.HandleFunc("DELETE /api/chat/queue", s.handleChatQueueClear)
	mux.HandleFunc("POST /api/confirm", s.handleConfirm)
	mux.HandleFunc("POST /api/upload", s.handleUpload)
	mux.HandleFunc("GET /api/meta", s.handleMeta)
	mux.HandleFunc("GET /api/metrics", s.handleMetrics)
	mux.HandleFunc("GET /api/tools", s.handleTools)
	mux.HandleFunc("GET /api/models", s.handleModelsGet)
	mux.HandleFunc("POST /api/models", s.handleModelsSet)
	mux.HandleFunc("POST /api/models/add", s.handleModelsAdd)
	mux.HandleFunc("POST /api/models/remove", s.handleModelsRemove)
	mux.HandleFunc("GET /api/models/remote", s.handleRemoteModels)
	mux.HandleFunc("POST /api/models/sync", s.handleModelsSync)
	mux.HandleFunc("POST /api/models/fetch", s.handleModelsFetchFrom)
	mux.HandleFunc("POST /api/models/store", s.handleModelsStore)
	mux.HandleFunc("GET /api/permissions", s.handlePermissionsGet)
	mux.HandleFunc("POST /api/permissions", s.handlePermissionsSet)
	mux.HandleFunc("GET /api/sessions", s.handleListSessions)
	mux.HandleFunc("GET /api/sessions/{id}/messages", s.handleSessionMessages)
	mux.HandleFunc("POST /api/sessions", s.handleNewSession)
	mux.HandleFunc("POST /api/sessions/switch", s.handleSwitchSession)
	mux.HandleFunc("POST /api/sessions/rename", s.handleRenameSession)
	mux.HandleFunc("POST /api/sessions/archive", s.handleArchiveSession)
	mux.HandleFunc("POST /api/sessions/rollback", s.handleRollback)
	mux.HandleFunc("DELETE /api/sessions", s.handleDeleteSession)
	mux.HandleFunc("GET /api/rag/status", s.handleRAGStatus)
	mux.HandleFunc("POST /api/rag/dir", s.handleRAGSetDir)
	mux.HandleFunc("GET /api/prompt", s.handlePromptGet)
	mux.HandleFunc("POST /api/prompt", s.handlePromptSet)
	mux.HandleFunc("GET /api/fs/tree", s.handleFSTree)
	mux.HandleFunc("GET /api/fs/files", s.handleFSFiles)
	mux.HandleFunc("GET /api/fs/read", s.handleFSRead)
	mux.HandleFunc("GET /api/fs/diff", s.handleFSDiff)

	mux.HandleFunc("GET /api/health/models", s.handleModelHealth)
	mux.HandleFunc("GET /api/cache/stats", s.handleCacheStats)
	mux.HandleFunc("DELETE /api/cache", s.handleCacheClear)
	mux.HandleFunc("GET /api/experiences", s.handleExperiencesGet)
	mux.HandleFunc("POST /api/experiences", s.handleExperiencesAdd)
	mux.HandleFunc("DELETE /api/experiences/{id}", s.handleExperiencesDelete)
	mux.HandleFunc("GET /api/checkpoints", s.handleCheckpointsList)
	mux.HandleFunc("POST /api/checkpoints", s.handleCheckpointsSave)
	mux.HandleFunc("POST /api/checkpoints/restore", s.handleCheckpointsRestore)
	mux.HandleFunc("POST /api/checkpoints/fork", s.handleCheckpointsFork)
	mux.HandleFunc("GET /api/dryrun", s.handleDryRunGet)
	mux.HandleFunc("POST /api/dryrun", s.handleDryRunSet)
	mux.HandleFunc("POST /api/dryrun/commit", s.handleDryRunCommit)
	mux.HandleFunc("POST /api/dryrun/discard", s.handleDryRunDiscard)
	mux.HandleFunc("GET /api/tasks", s.handleTasksList)
	mux.HandleFunc("GET /api/tasks/{id}", s.handleTaskStatus)
	mux.HandleFunc("DELETE /api/tasks/{id}", s.handleTaskKill)
	mux.HandleFunc("GET /api/mode", s.handleModeGet)
	mux.HandleFunc("POST /api/mode", s.handleModeSet)
	mux.HandleFunc("POST /api/plan/approve", s.handlePlanApprove)
	mux.HandleFunc("POST /api/ask_user", s.handleAskUserSubmit)

	return mux
}

func (s *Server) serveAsset(assetPath, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := ui.Assets.ReadFile(assetPath)
		if err != nil {
			http.Error(w, "asset not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(data)
	}
}

func (s *Server) handleMeta(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"mode":               s.mode,
		"model":              s.agent.Model,
		"models":             s.agent.GetModels(),
		"workdir":            s.workDir,
		"rag":                s.agent.RAGStatus(),
		"metrics":            s.agent.GetMetrics(),
		"permission_mode":    s.agent.GetPermissionMode(),
		"fast_l1_granted":    s.fastL1Granted(),
		"risky_tools":        s.agent.GetRiskyTools(),
		"session_allowed":    s.agent.GetSessionAllowed(),
		"context_tokens":     s.agent.EstimateContextTokens(),
		"max_context_tokens": s.agent.MaxContextTokens,
		"dry_run":            s.agent.IsDryRun(),
		"model_store":        s.modelStoreOn.Load(),
		"staged_count":       len(s.agent.ListStaged()),
		"cache_stats":        s.agent.ToolCacheStats(),
	})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.agent.GetMetrics())
}

func (s *Server) handleModelsGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"current":    s.agent.Model,
		"models":     s.agent.GetModels(),
		"endpoints":  s.agent.GetModelEndpoints(),
		"persistent": s.modelStoreOn.Load(),
	})
}

func (s *Server) handleModelsAdd(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model   string `json:"model"`
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	if err := s.agent.AddModel(agent2.ModelEndpoint{
		Model:   req.Model,
		BaseURL: req.BaseURL,
		APIKey:  req.APIKey,
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"current":   s.agent.Model,
		"models":    s.agent.GetModels(),
		"endpoints": s.agent.GetModelEndpoints(),
	})
}

func (s *Server) handleModelsRemove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model string `json:"model"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	if !s.agent.RemoveModel(req.Model) {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "无法移除该模型（可能是当前使用中的模型或不存在）"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"current":   s.agent.Model,
		"models":    s.agent.GetModels(),
		"endpoints": s.agent.GetModelEndpoints(),
	})
}

func (s *Server) handleModelsSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model string `json:"model"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	if err := s.agent.SetModel(req.Model); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"current": s.agent.Model,
		"models":  s.agent.GetModels(),
	})
}

// handleRemoteModels 从当前生效的上游端点（GET /v1/models）拉取可用模型列表。
// 仅做协议转换：拉取逻辑由 Core 层 FetchRemoteModels 提供，错误文案已脱敏。
func (s *Server) handleRemoteModels(w http.ResponseWriter, r *http.Request) {
	items, err := s.agent.FetchRemoteModels(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"models":     items,
		"current":    s.agent.Model,
		"local":      s.agent.GetModels(),
		"count":      len(items),
		"persistent": s.modelStoreOn.Load(),
	})
}

// syncModels 把远端可用模型增量并入本地可选列表。
// Core 合入 SyncRemoteModels 后走核心实现（含自动落盘）；未合入时降级为 FetchRemoteModels + AddModel。
func (s *Server) syncModels(ctx context.Context) ([]string, error) {
	if c, ok := any(s.agent).(modelSyncer); ok {
		return c.SyncRemoteModels(ctx)
	}
	items, err := s.agent.FetchRemoteModels(ctx)
	if err != nil {
		return nil, err
	}
	local := make(map[string]bool, 8)
	for _, m := range s.agent.GetModels() {
		local[m] = true
	}
	added := make([]string, 0, len(items))
	for _, it := range items {
		// 本分支 Core 的 FetchRemoteModels 返回 []string（模型 ID 列表）。
		id := strings.TrimSpace(it)
		if id == "" || local[id] {
			continue
		}
		if err := s.agent.AddModel(agent2.ModelEndpoint{Model: id}); err != nil {
			continue
		}
		local[id] = true
		added = append(added, id)
	}
	return added, nil
}

// handleModelsSync 拉取远端模型并增量并入可选列表（不切换当前模型）。
func (s *Server) handleModelsSync(w http.ResponseWriter, r *http.Request) {
	added, err := s.syncModels(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":         true,
		"added":      len(added),
		"synced":     added,
		"models":     s.agent.GetModels(),
		"current":    s.agent.Model,
		"persistent": s.modelStoreOn.Load(),
	})
}

// handleModelsFetchFrom 从指定端点拉取模型列表（不改当前生效端点），需 Core 提供 FetchRemoteModelsFrom。
// API Key 只在本次请求内使用，绝不回显到响应或写入日志。
func (s *Server) handleModelsFetchFrom(w http.ResponseWriter, r *http.Request) {
	var req struct {
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	base := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	low := strings.ToLower(base)
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "接口地址必须以 http:// 或 https:// 开头"})
		return
	}
	c, ok := any(s.agent).(modelFetcherFrom)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "当前核心未提供指定端点拉取能力（FetchRemoteModelsFrom）"})
		return
	}
	items, err := c.FetchRemoteModelsFrom(r.Context(), base, strings.TrimSpace(req.APIKey))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"models":   items,
		"count":    len(items),
		"base_url": base,
		"current":  s.agent.Model,
		"local":    s.agent.GetModels(),
	})
}

// handleModelsStore 启用 Core 的模型持久化（仅允许默认路径 ~/.goagent/models.json，不接受任意路径）。
func (s *Server) handleModelsStore(w http.ResponseWriter, r *http.Request) {
	c, ok := any(s.agent).(modelStoreEnabler)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "当前核心未提供模型持久化能力（EnableModelStore）"})
		return
	}
	if err := c.EnableModelStore(""); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	s.modelStoreOn.Store(true)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":         true,
		"persistent": true,
		"models":     s.agent.GetModels(),
		"current":    s.agent.Model,
	})
}

func (s *Server) handlePermissionsGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"mode":            s.agent.GetPermissionMode(),
		"risky_tools":     s.agent.GetRiskyTools(),
		"session_allowed": s.agent.GetSessionAllowed(),
		"fast_l1_granted": s.fastL1Granted(),
	})
}

func (s *Server) handlePermissionsSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode                string   `json:"mode"`
		ClearSessionAllowed bool     `json:"clear_session_allowed"`
		RiskyTools          []string `json:"risky_tools,omitempty"`
		GrantFastL1         bool     `json:"grant_fast_l1"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	if req.Mode != "" {
		if err := s.agent.SetPermissionMode(req.Mode); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
			return
		}
	}
	if req.ClearSessionAllowed {
		s.agent.ClearSessionAllowed()
	}
	if req.RiskyTools != nil {
		s.agent.SetRiskyTools(req.RiskyTools)
	}
	if req.GrantFastL1 {
		s.grantFastL1()
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"mode":            s.agent.GetPermissionMode(),
		"risky_tools":     s.agent.GetRiskyTools(),
		"session_allowed": s.agent.GetSessionAllowed(),
		"fast_l1_granted": s.fastL1Granted(),
	})
}

func (s *Server) handleTools(w http.ResponseWriter, r *http.Request) {
	defs := s.agent.GetAllToolDefinitions()
	type toolInfo struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	tools := make([]toolInfo, 0, len(defs))
	for _, d := range defs {
		tools = append(tools, toolInfo{
			Name:        d.Function.Name,
			Description: d.Function.Description,
		})
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	writeJSON(w, http.StatusOK, map[string]interface{}{"tools": tools})
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	if !s.agent.EnableMemory || s.agent.MemoryStore == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"sessions": []interface{}{}, "current": s.agent.CurrentSessionID()})
		return
	}
	current := s.agent.CurrentSessionID()
	sessions := s.agent.ListSessions()
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].UpdatedAt.After(sessions[j].UpdatedAt)
	})
	archived := s.sessionArchivedSet()
	type sessionInfo struct {
		ID        string `json:"id"`
		Title     string `json:"title"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		Count     int    `json:"count"`
		Archived  bool   `json:"archived"`
	}
	list := make([]sessionInfo, 0, len(sessions))
	for _, se := range sessions {
		// 占位标题（「默认会话」「新会话」等）且已有对话时，按首条用户消息自动生成标题。
		if sessionPlaceholderTitle(se.Title) {
			if t := deriveSessionTitle(se.Messages); t != "" {
				se.Title = t
				_ = s.writeSessionFile(se)
			}
		}
		// 过滤每次启动由核心新建的空占位会话（非当前会话、无对话内容）。
		if se.ID != current && !hasConversation(se.Messages) && sessionPlaceholderTitle(se.Title) {
			continue
		}
		list = append(list, sessionInfo{
			ID:        se.ID,
			Title:     se.Title,
			CreatedAt: se.CreatedAt.Format("2006-01-02 15:04:05"),
			UpdatedAt: se.UpdatedAt.Format("01-02 15:04"),
			Count:     len(se.Messages),
			Archived:  archived[se.ID],
		})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"sessions": list, "current": current})
}

// sessionPlaceholderTitle 判断会话标题是否为默认占位名称。
func sessionPlaceholderTitle(title string) bool {
	switch strings.TrimSpace(title) {
	case "", "默认会话", "新会话", "未命名会话", "Untitled":
		return true
	}
	return false
}

// hasConversation 判断会话中是否存在实际的用户/助手消息。
func hasConversation(msgs []agent2.Message) bool {
	for _, m := range msgs {
		if m.Role == "user" || m.Role == "assistant" {
			return true
		}
	}
	return false
}

// deriveSessionTitle 从会话消息中提取首条用户消息作为标题（首行、压缩空白、超长截断）。
func deriveSessionTitle(msgs []agent2.Message) string {
	for _, m := range msgs {
		if m.Role != "user" {
			continue
		}
		text := strings.TrimSpace(m.Message)
		if text == "" {
			continue
		}
		if i := strings.IndexAny(text, "\r\n"); i >= 0 {
			text = text[:i]
		}
		text = strings.Join(strings.Fields(text), " ")
		// 去掉常见的 markdown 前缀，避免标题以 #/-/` 开头
		text = strings.TrimLeft(text, "#>-*` ")
		if text == "" {
			continue
		}
		runes := []rune(text)
		if len(runes) > 28 {
			text = string(runes[:28]) + "…"
		}
		return text
	}
	return ""
}

// sessionMetaPath 返回会话扩展元数据文件路径（用户配置目录 axis/sessions_meta.json）。
func (s *Server) sessionMetaPath() string {
	if s.sessMetaFile != "" {
		return s.sessMetaFile
	}
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "axis", "sessions_meta.json")
}

// ensureSessionMetaLocked 首次访问时加载归档会话集合（调用方需持有 sessMu）。
func (s *Server) ensureSessionMetaLocked() {
	if s.sessMetaLoaded {
		return
	}
	s.sessMetaLoaded = true
	if s.sessArchived == nil {
		s.sessArchived = make(map[string]bool)
	}
	raw, err := os.ReadFile(s.sessionMetaPath())
	if err != nil {
		return
	}
	var meta struct {
		Archived []string `json:"archived"`
	}
	if json.Unmarshal(raw, &meta) != nil {
		return
	}
	for _, id := range meta.Archived {
		if strings.TrimSpace(id) != "" {
			s.sessArchived[id] = true
		}
	}
}

func (s *Server) saveSessionMetaLocked() {
	path := s.sessionMetaPath()
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	ids := make([]string, 0, len(s.sessArchived))
	for id, on := range s.sessArchived {
		if on {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	raw, err := json.MarshalIndent(map[string]any{"archived": ids}, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(path, raw, 0o644)
}

// sessionArchivedSet 返回当前归档会话 ID 集合副本。
func (s *Server) sessionArchivedSet() map[string]bool {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	s.ensureSessionMetaLocked()
	out := make(map[string]bool, len(s.sessArchived))
	for id, on := range s.sessArchived {
		if on {
			out[id] = true
		}
	}
	return out
}

// writeSessionFile 把会话写回核心会话目录（保持 UpdatedAt 不变，用于重命名与自动标题）。
func (s *Server) writeSessionFile(se *agent2.Session) error {
	if se == nil || s.agent.MemoryStore == nil {
		return errors.New("会话存储未启用")
	}
	raw, err := json.MarshalIndent(se, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(s.agent.MemoryStore.Dir, se.ID+".json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return os.WriteFile(path, raw, 0o644)
	}
	return nil
}

func (s *Server) handleRenameSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	title := strings.Join(strings.Fields(strings.TrimSpace(req.Title)), " ")
	if title == "" {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "会话标题不能为空"})
		return
	}
	if runes := []rune(title); len(runes) > 60 {
		title = string(runes[:60])
	}
	if !s.agent.EnableMemory || s.agent.MemoryStore == nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "记忆功能未启用"})
		return
	}
	se, ok := s.agent.MemoryStore.Get(req.ID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "会话不存在"})
		return
	}
	se.Title = title
	if err := s.writeSessionFile(se); err != nil {
		writeInternalError(w, "重命名会话失败", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "id": se.ID, "title": title})
}

func (s *Server) handleArchiveSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID       string `json:"id"`
		Archived *bool  `json:"archived"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	if strings.TrimSpace(req.ID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "缺少会话 id"})
		return
	}
	if !s.agent.EnableMemory || s.agent.MemoryStore == nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "记忆功能未启用"})
		return
	}
	if _, ok := s.agent.MemoryStore.Get(req.ID); !ok {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "会话不存在"})
		return
	}
	archived := true
	if req.Archived != nil {
		archived = *req.Archived
	}
	s.sessMu.Lock()
	s.ensureSessionMetaLocked()
	if archived {
		s.sessArchived[req.ID] = true
	} else {
		delete(s.sessArchived, req.ID)
	}
	s.saveSessionMetaLocked()
	s.sessMu.Unlock()

	// 归档当前会话时自动切换：优先切到最近的非归档会话，没有则新建一个会话。
	if archived && req.ID == s.agent.CurrentSessionID() {
		if next := s.pickNextActiveSession(req.ID); next != "" {
			_ = s.agent.SwitchSession(next)
		} else if err := s.agent.NewSession("新会话"); err != nil {
			writeInternalError(w, "切换会话失败", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":       true,
		"archived": archived,
		"current":  s.agent.CurrentSessionID(),
	})
}

// pickNextActiveSession 返回除 skipID 外最近更新的未归档且有内容的会话 ID。
func (s *Server) pickNextActiveSession(skipID string) string {
	archived := s.sessionArchivedSet()
	sessions := s.agent.ListSessions()
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].UpdatedAt.After(sessions[j].UpdatedAt)
	})
	for _, se := range sessions {
		if se.ID == skipID || archived[se.ID] {
			continue
		}
		if !hasConversation(se.Messages) && sessionPlaceholderTitle(se.Title) {
			continue
		}
		return se.ID
	}
	return ""
}

type viewMsg struct {
	Role        string              `json:"role"`
	Content     string              `json:"content"`
	Reasoning   string              `json:"reasoning,omitempty"`
	TurnIndex   int                 `json:"turn_index"`
	Attachments []agent2.Attachment `json:"attachments,omitempty"`
}

func buildViewMessages(msgs []agent2.Message) []viewMsg {
	out := make([]viewMsg, 0, len(msgs))
	turn := 0
	for _, m := range msgs {
		if m.Role == "user" {
			out = append(out, viewMsg{
				Role:        m.Role,
				Content:     m.Message,
				TurnIndex:   turn,
				Attachments: m.Attachments,
			})
			turn++
		} else if m.Role == "assistant" && (strings.TrimSpace(m.Message) != "" || strings.TrimSpace(m.Reasoning) != "") {
			out = append(out, viewMsg{
				Role:      m.Role,
				Content:   m.Message,
				Reasoning: m.Reasoning,
				TurnIndex: -1,
			})
		}
	}
	return out
}

func (s *Server) handleSessionMessages(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	msgs, err := s.agent.GetSessionMessages(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"messages":       buildViewMessages(msgs),
		"context_tokens": s.agent.EstimateContextTokens(),
	})
}

func (s *Server) handleRollback(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TurnIndex int `json:"turn_index"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	rolledText, err := s.agent.RollbackToUserTurn(req.TurnIndex)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	var msgs []viewMsg
	if id := s.agent.CurrentSessionID(); id != "" {
		if raw, gErr := s.agent.GetSessionMessages(id); gErr == nil {
			msgs = buildViewMessages(raw)
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"content":        rolledText,
		"messages":       msgs,
		"context_tokens": s.agent.EstimateContextTokens(),
	})
}

func (s *Server) handleNewSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title string `json:"title"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "新会话"
	}
	if err := s.agent.NewSession(title); err != nil {
		writeInternalError(w, "创建会话失败", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"id": s.agent.CurrentSessionID(), "title": title})
}

func (s *Server) handleSwitchSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	if err := s.agent.SwitchSession(req.ID); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"id": s.agent.CurrentSessionID()})
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	if err := s.agent.DeleteSession(req.ID); err != nil {
		writeInternalError(w, "删除会话失败", err)
		return
	}
	s.sessMu.Lock()
	s.ensureSessionMetaLocked()
	if s.sessArchived[req.ID] {
		delete(s.sessArchived, req.ID)
		s.saveSessionMetaLocked()
	}
	s.sessMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]interface{}{"deleted": req.ID})
}

func (s *Server) handleRAGStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.agent.RAGStatus())
}

func (s *Server) handleRAGSetDir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Dir string `json:"dir"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := s.agent.EnableRAGSupport(ctx, req.Dir); err != nil {
		writeInternalError(w, "更新 RAG 知识库目录失败", err)
		return
	}
	writeJSON(w, http.StatusOK, s.agent.RAGStatus())
}

func (s *Server) handlePromptGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{"prompt": s.agent.SystemPrompt})
}

func (s *Server) handlePromptSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Prompt string `json:"prompt"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	if err := s.agent.SetSystemPrompt(req.Prompt); err != nil {
		writeInternalError(w, "保存系统提示词失败", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"prompt": s.agent.SystemPrompt})
}

func (s *Server) handleConfirm(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ConfirmID   string `json:"confirm_id"`
		Approved    bool   `json:"approved"`
		Reason      string `json:"reason"`
		AlwaysAllow bool   `json:"always_allow"`
		FastAllow   bool   `json:"fast_allow"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	s.confirmMu.Lock()
	entry, ok := s.confirms[req.ConfirmID]
	if ok {
		delete(s.confirms, req.ConfirmID)
	}
	s.confirmMu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "审批请求已过期或不存在"})
		return
	}
	// L2_CRITICAL 极高危操作不受“本会话始终允许”和 fast 放行影响，必须逐次审批。
	if req.Approved && req.AlwaysAllow && entry.toolName != "" && entry.tier != agent2.RiskL2Critical {
		s.agent.AllowToolForSession(entry.toolName)
	}
	// fast_allow：批准非 L2 操作时一键放行本会话全部 L1_ELEVATED（ScopeFastL1）。
	fastApplied := false
	if req.Approved && req.FastAllow && entry.tier != agent2.RiskL2Critical {
		fastApplied = s.grantFastL1()
	}
	entry.ch <- confirmDecision{Approved: req.Approved, Reason: req.Reason, AlwaysAllow: req.AlwaysAllow}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":              true,
		"session_allowed": s.agent.GetSessionAllowed(),
		"fast_l1_granted": s.fastL1Granted(),
		"fast_l1_applied": fastApplied,
	})
}

func (s *Server) handleChatQueue(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Message     string              `json:"message"`
		Attachments []agent2.Attachment `json:"attachments,omitempty"`
		Mode        string              `json:"mode,omitempty"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	if strings.TrimSpace(req.Message) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "消息不能为空"})
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	var item agent2.QueuedInput
	var steered bool
	switch mode {
	case "", string(agent2.InputModeSteer):
		item, steered = s.agent.Steer(req.Message, req.Attachments)
	case string(agent2.InputModeInject), string(agent2.InputModeFollowUp):
		item, _ = s.agent.Enqueue(agent2.EnqueueRequest{
			Message:     req.Message,
			Attachments: req.Attachments,
			Mode:        agent2.InputMode(mode),
		})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "不支持的队列模式"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"queued":  s.agent.QueuedCount(),
		"id":      item.ID,
		"mode":    item.Mode,
		"steered": steered,
	})
}

func (s *Server) handleChatQueueClear(w http.ResponseWriter, r *http.Request) {
	s.agent.ClearQueuedInputs()
	writeJSON(w, http.StatusOK, map[string]interface{}{"queued": 0})
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Message     string              `json:"message"`
		Attachments []agent2.Attachment `json:"attachments,omitempty"`
	}
	if err := readJSONBody(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Message = strings.TrimSpace(req.Message)
	if req.Message == "" {
		http.Error(w, "消息不能为空", http.StatusBadRequest)
		return
	}
	if s.agent.ApiKey == "" || s.agent.BaseUrl == "" || s.agent.Model == "" {
		http.Error(w, "未配置 BASE_URL / API_KEY / MODEL 环境变量", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	var sseMu sync.Mutex
	sendEvent := func(eventName string, payload interface{}) {
		b, err := json.Marshal(payload)
		if err != nil {
			return
		}
		sseMu.Lock()
		defer sseMu.Unlock()
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, b)
		flusher.Flush()
	}

	prevConfirmWithCtx := s.agent.OnToolConfirmWithContext
	prevPlanApproval := s.agent.OnPlanApprovalWithContext
	prevAskUser := s.agent.OnAskUserWithContext
	unsub := s.agent.Subscribe(func(ev agent2.Event) {
		switch ev.Type {
		case agent2.EventTool:
			td, ok := ev.Data.(agent2.ToolEventData)
			if !ok {
				return
			}
			sendEvent("tool", map[string]interface{}{
				"id":        td.Call.ID,
				"name":      td.Call.Function.Name,
				"arguments": td.Call.Function.Arguments,
				"phase":     td.Phase,
				"detail":    td.Detail,
			})
			if td.Phase == "done" {
				switch td.Call.Function.Name {
				case "write_file", "edit_file", "delete_file", "mkdir":
					sendEvent("fs_changed", map[string]string{"tool": td.Call.Function.Name})
				}
			}
		case agent2.EventReasoning:
			if chunk, ok := ev.Data.(string); ok {
				sendEvent("reasoning", map[string]string{"text": chunk})
			}
		case agent2.EventSteps:
			sendEvent("steps", map[string]interface{}{"steps": ev.Data})
		case agent2.EventInputInjected:
			if in, ok := ev.Data.(agent2.QueuedInput); ok {
				sendEvent("injected", map[string]interface{}{
					"message":     in.Message,
					"attachments": in.Attachments,
				})
			}
		case agent2.EventFailover:
			sendEvent("failover", ev.Data)
		case agent2.EventRetry:
			sendEvent("retry", ev.Data)
		case agent2.EventTask:
			sendEvent("task", ev.Data)
		case agent2.EventPlan:
			sendEvent("plan", ev.Data)
		case agent2.EventAskUser:
			sendEvent("ask_user", ev.Data)
		}
	})
	defer func() {
		unsub()
		s.agent.OnToolConfirmWithContext = prevConfirmWithCtx
		s.agent.OnPlanApprovalWithContext = prevPlanApproval
		s.agent.OnAskUserWithContext = prevAskUser
		s.agent.ClearQueuedInputs()
	}()

	s.agent.OnToolConfirmWithContext = func(confirmCtx context.Context, call agent2.ToolCall) (bool, string) {
		cid := fmt.Sprintf("cfm_%d", s.confirmID.Add(1))
		ch := make(chan confirmDecision, 1)
		risk := s.agent.EvaluateToolRisk(call)
		s.confirmMu.Lock()
		s.confirms[cid] = confirmEntry{toolName: call.Function.Name, tier: risk.Tier, ch: ch}
		s.confirmMu.Unlock()

		sendEvent("confirm", map[string]interface{}{
			"confirm_id":      cid,
			"tool_call_id":    call.ID,
			"name":            call.Function.Name,
			"arguments":       call.Function.Arguments,
			"tier":            risk.Tier,
			"tier_label":      riskTierLabel(risk.Tier),
			"reason":          risk.Reason,
			"permission_mode": s.agent.GetPermissionMode(),
			"fast_l1_granted": s.fastL1Granted(),
		})

		cleanup := func() {
			s.confirmMu.Lock()
			delete(s.confirms, cid)
			s.confirmMu.Unlock()
		}

		select {
		case dec := <-ch:
			return dec.Approved, dec.Reason
		case <-confirmCtx.Done():
			cleanup()
			return false, "运行已中断或被新指令接管"
		case <-r.Context().Done():
			cleanup()
			return false, "客户端已取消连接"
		case <-time.After(2 * time.Minute):
			cleanup()
			return false, "审批超时"
		}
	}

	s.agent.OnPlanApprovalWithContext = func(planCtx context.Context, plan string) (bool, string) {
		pid := fmt.Sprintf("plan_%d", s.confirmID.Add(1))
		ch := make(chan planDecision, 1)
		s.confirmMu.Lock()
		s.planApprovals[pid] = ch
		s.confirmMu.Unlock()

		sendEvent("plan", map[string]interface{}{
			"plan_id": pid,
			"phase":   "approval_required",
			"plan":    plan,
		})
		cleanup := func() {
			s.confirmMu.Lock()
			delete(s.planApprovals, pid)
			s.confirmMu.Unlock()
		}
		select {
		case dec := <-ch:
			return dec.Approved, dec.Feedback
		case <-planCtx.Done():
			cleanup()
			return false, "运行已中断"
		case <-r.Context().Done():
			cleanup()
			return false, "客户端已取消连接"
		case <-time.After(3 * time.Minute):
			cleanup()
			return false, "规划审批超时"
		}
	}

	s.agent.OnAskUserWithContext = func(askCtx context.Context, askReq agent2.AskUserRequest) (agent2.AskUserResponse, error) {
		aid := fmt.Sprintf("ask_%d", s.confirmID.Add(1))
		ch := make(chan agent2.AskUserResponse, 1)
		s.confirmMu.Lock()
		s.askUsers[aid] = ch
		s.confirmMu.Unlock()

		sendEvent("ask_user", map[string]interface{}{
			"ask_id":    aid,
			"questions": askReq.Questions,
		})
		cleanup := func() {
			s.confirmMu.Lock()
			delete(s.askUsers, aid)
			s.confirmMu.Unlock()
		}
		select {
		case resp := <-ch:
			return resp, nil
		case <-askCtx.Done():
			cleanup()
			return agent2.AskUserResponse{}, askCtx.Err()
		case <-r.Context().Done():
			cleanup()
			return agent2.AskUserResponse{}, r.Context().Err()
		case <-time.After(3 * time.Minute):
			cleanup()
			return agent2.AskUserResponse{}, fmt.Errorf("等待用户回答超时")
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()

	_, err := s.agent.RunStreamWithAttachments(ctx, req.Message, req.Attachments, func(chunk string) {
		sendEvent("chunk", map[string]string{"text": chunk})
	})
	if err != nil {
		slog.Error("对话流式执行失败", "err", err)
		sendEvent("error", map[string]string{"error": sanitizeClientError(err)})
	}
	sendEvent("metrics", s.agent.GetMetrics())
	sendEvent("context", map[string]int{
		"tokens":     s.agent.EstimateContextTokens(),
		"max_tokens": s.agent.MaxContextTokens,
	})
	sendEvent("done", map[string]bool{"ok": err == nil})
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	const maxSize = 20 << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxSize)
	if err := r.ParseMultipartForm(maxSize); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "上传文件过大或解析失败: " + err.Error()})
		return
	}
	files := r.MultipartForm.File["files"]
	if len(files) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "没有文件"})
		return
	}
	type uploadResponse struct {
		URL  string `json:"url"`
		Name string `json:"name"`
		Mime string `json:"mime"`
	}
	var results []uploadResponse
	for _, fh := range files {
		f, err := fh.Open()
		if err != nil {
			writeInternalError(w, "打开上传文件失败", err)
			return
		}
		data, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil {
			writeInternalError(w, "读取上传文件失败", err)
			return
		}
		mimeType := mime.TypeByExtension(filepath.Ext(fh.Filename))
		if mimeType == "" {
			mimeType = http.DetectContentType(data)
		}
		b64 := base64.StdEncoding.EncodeToString(data)
		results = append(results, uploadResponse{
			URL:  "data:" + mimeType + ";base64," + b64,
			Name: fh.Filename,
			Mime: mimeType,
		})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"files": results})
}

func readJSONBody(r *http.Request, dst interface{}) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("读取请求失败: %w", err)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("解析请求失败: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleModelHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{"models": s.agent.GetModelHealth()})
}

func (s *Server) handleCacheStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.agent.ToolCacheStats())
}

func (s *Server) handleCacheClear(w http.ResponseWriter, r *http.Request) {
	if s.agent.ToolCache != nil {
		s.agent.ToolCache.InvalidateAll("api")
	}
	writeJSON(w, http.StatusOK, s.agent.ToolCacheStats())
}

func (s *Server) handleExperiencesGet(w http.ResponseWriter, r *http.Request) {
	if s.agent.ExperienceStore == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"experiences": []interface{}{}})
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	var items []agent2.Experience
	if q != "" {
		items = s.agent.ExperienceStore.Recall(q, 20)
	} else {
		items = s.agent.ExperienceStore.List("")
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"experiences": items})
}

func (s *Server) handleExperiencesAdd(w http.ResponseWriter, r *http.Request) {
	if s.agent.ExperienceStore == nil {
		http.Error(w, "经验记忆功能未启用", http.StatusBadRequest)
		return
	}
	var req agent2.Experience
	if err := readJSONBody(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	saved, err := s.agent.ExperienceStore.Remember(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (s *Server) handleExperiencesDelete(w http.ResponseWriter, r *http.Request) {
	if s.agent.ExperienceStore == nil {
		http.Error(w, "经验记忆功能未启用", http.StatusBadRequest)
		return
	}
	id := r.PathValue("id")
	if !s.agent.ExperienceStore.Forget(id) {
		http.Error(w, "经验不存在", http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleCheckpointsList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{"checkpoints": s.agent.ListCheckpoints()})
}

func (s *Server) handleCheckpointsSave(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Label string `json:"label"`
	}
	_ = readJSONBody(r, &req)
	cp := s.agent.SaveCheckpoint(req.Label)
	writeJSON(w, http.StatusOK, cp)
}

func (s *Server) handleCheckpointsRestore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := readJSONBody(r, &req); err != nil || strings.TrimSpace(req.ID) == "" {
		http.Error(w, "请提供检查点 id", http.StatusBadRequest)
		return
	}
	cp, err := s.agent.RestoreCheckpoint(req.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, cp)
}

func (s *Server) handleCheckpointsFork(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := readJSONBody(r, &req); err != nil || strings.TrimSpace(req.ID) == "" {
		http.Error(w, "请提供检查点 id", http.StatusBadRequest)
		return
	}
	newID, err := s.agent.ForkFromCheckpoint(req.ID, req.Title)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"session_id": newID})
}

func (s *Server) handleDryRunGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"enabled": s.agent.IsDryRun(),
		"staged":  s.agent.ListStaged(),
	})
}

func (s *Server) handleDryRunSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := readJSONBody(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.agent.SetDryRun(req.Enabled)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"enabled": s.agent.IsDryRun(),
		"staged":  s.agent.ListStaged(),
	})
}

func (s *Server) handleDryRunCommit(w http.ResponseWriter, r *http.Request) {
	results, err := s.agent.CommitStaged(r.Context())
	if err != nil {
		writeInternalError(w, "提交预演变更失败", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"results": results})
}

func (s *Server) handleDryRunDiscard(w http.ResponseWriter, r *http.Request) {
	n := s.agent.DiscardStaged()
	writeJSON(w, http.StatusOK, map[string]int{"discarded": n})
}

func (s *Server) handleTasksList(w http.ResponseWriter, r *http.Request) {
	if s.agent.Tasks == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"tasks": []agent2.TaskInfo{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"tasks": s.agent.Tasks.List()})
}

func (s *Server) handleTaskStatus(w http.ResponseWriter, r *http.Request) {
	if s.agent.Tasks == nil {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "任务管理器未启用"})
		return
	}
	id := r.PathValue("id")
	info, logText, err := s.agent.Tasks.Status(id, 8192)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"task": info, "log": logText})
}

func (s *Server) handleTaskKill(w http.ResponseWriter, r *http.Request) {
	if s.agent.Tasks == nil {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "任务管理器未启用"})
		return
	}
	id := r.PathValue("id")
	if err := s.agent.Tasks.Kill(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"killed": id})
}

func (s *Server) handleModeGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"mode":      s.agent.GetRunMode(),
		"last_plan": s.agent.LastPlan,
	})
}

func (s *Server) handleModeSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode string `json:"mode"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	if err := s.agent.SetRunMode(req.Mode); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"mode": s.agent.GetRunMode()})
}

func (s *Server) handlePlanApprove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PlanID   string `json:"plan_id"`
		Approved bool   `json:"approved"`
		Feedback string `json:"feedback"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	s.confirmMu.Lock()
	ch, ok := s.planApprovals[req.PlanID]
	if ok {
		delete(s.planApprovals, req.PlanID)
	}
	s.confirmMu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "规划审批请求已过期或不存在"})
		return
	}
	ch <- planDecision{Approved: req.Approved, Feedback: req.Feedback}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAskUserSubmit(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AskID   string            `json:"ask_id"`
		Answers map[string]string `json:"answers"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	s.confirmMu.Lock()
	ch, ok := s.askUsers[req.AskID]
	if ok {
		delete(s.askUsers, req.AskID)
	}
	s.confirmMu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "提问请求已过期或不存在"})
		return
	}
	ch <- agent2.AskUserResponse{Answers: req.Answers}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// sanitizeClientError 兜底过滤内部网络/URL/运行时错误细节，避免直接暴露给前端用户。
func sanitizeClientError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "请求已取消"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "请求处理超时，请稍后重试"
	}
	var urlErr *url.Error
	var netOpErr *net.OpError
	if errors.As(err, &urlErr) || errors.As(err, &netOpErr) {
		return "模型服务连接异常，请稍后重试"
	}
	msg := strings.TrimSpace(err.Error())
	low := strings.ToLower(msg)
	for _, kw := range []string{
		"http://", "https://", "post \"", "get \"",
		"dial tcp", "lookup ", "x509:", "tls:",
		"connection refused", "connection reset", "eof",
		"runtime error:", "goroutine ",
	} {
		if strings.Contains(low, kw) {
			return "模型服务连接异常，请稍后重试"
		}
	}
	return msg
}

func writeInternalError(w http.ResponseWriter, op string, err error) {
	slog.Error(op, "err", err)
	writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": "服务器内部错误，请稍后重试"})
}
