package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	agent2 "agent/agent"
	"agent/plugins"
	"agent/ui"
)

type confirmDecision struct {
	Approved    bool   `json:"approved"`
	Reason      string `json:"reason"`
	AlwaysAllow bool   `json:"always_allow"`
}

type confirmEntry struct {
	toolName string
	ch       chan confirmDecision
}

// Server 为 Web 与 Desktop 提供统一的 HTTP REST + 结构化 SSE 接口及共享静态资源。
type Server struct {
	agent     *agent2.Agent
	mode      string
	workDir   string
	sandbox   *plugins.FileSandbox
	confirmMu sync.Mutex
	confirms  map[string]confirmEntry
	confirmID atomic.Uint64
}

// New 创建统一服务实例，mode 通常为 "web" 或 "desktop"。
func New(ag *agent2.Agent, mode string) *Server {
	wd, _ := os.Getwd()
	return &Server{
		agent:    ag,
		mode:     mode,
		workDir:  wd,
		sandbox:  plugins.NewFileSandbox(wd),
		confirms: make(map[string]confirmEntry),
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
	mux.HandleFunc("GET /api/permissions", s.handlePermissionsGet)
	mux.HandleFunc("POST /api/permissions", s.handlePermissionsSet)
	mux.HandleFunc("GET /api/sessions", s.handleListSessions)
	mux.HandleFunc("GET /api/sessions/{id}/messages", s.handleSessionMessages)
	mux.HandleFunc("POST /api/sessions", s.handleNewSession)
	mux.HandleFunc("POST /api/sessions/switch", s.handleSwitchSession)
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
		"risky_tools":        s.agent.GetRiskyTools(),
		"session_allowed":    s.agent.GetSessionAllowed(),
		"context_tokens":     s.agent.EstimateContextTokens(),
		"max_context_tokens": s.agent.MaxContextTokens,
		"dry_run":            s.agent.IsDryRun(),
		"staged_count":       len(s.agent.ListStaged()),
		"cache_stats":        s.agent.ToolCacheStats(),
	})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.agent.GetMetrics())
}

func (s *Server) handleModelsGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"current": s.agent.Model,
		"models":  s.agent.GetModels(),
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

func (s *Server) handlePermissionsGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"mode":            s.agent.GetPermissionMode(),
		"risky_tools":     s.agent.GetRiskyTools(),
		"session_allowed": s.agent.GetSessionAllowed(),
	})
}

func (s *Server) handlePermissionsSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode                string   `json:"mode"`
		ClearSessionAllowed bool     `json:"clear_session_allowed"`
		RiskyTools          []string `json:"risky_tools,omitempty"`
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
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"mode":            s.agent.GetPermissionMode(),
		"risky_tools":     s.agent.GetRiskyTools(),
		"session_allowed": s.agent.GetSessionAllowed(),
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
	sessions := s.agent.ListSessions()
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].UpdatedAt.After(sessions[j].UpdatedAt)
	})
	type sessionInfo struct {
		ID        string `json:"id"`
		Title     string `json:"title"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		Count     int    `json:"count"`
	}
	list := make([]sessionInfo, 0, len(sessions))
	for _, se := range sessions {
		list = append(list, sessionInfo{
			ID:        se.ID,
			Title:     se.Title,
			CreatedAt: se.CreatedAt.Format("2006-01-02 15:04:05"),
			UpdatedAt: se.UpdatedAt.Format("01-02 15:04"),
			Count:     len(se.Messages),
		})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"sessions": list, "current": s.agent.CurrentSessionID()})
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
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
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
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
		return
	}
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
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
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
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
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
	if req.Approved && req.AlwaysAllow && entry.toolName != "" {
		s.agent.AllowToolForSession(entry.toolName)
	}
	entry.ch <- confirmDecision{Approved: req.Approved, Reason: req.Reason, AlwaysAllow: req.AlwaysAllow}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":              true,
		"session_allowed": s.agent.GetSessionAllowed(),
	})
}

func (s *Server) handleChatQueue(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Message     string              `json:"message"`
		Attachments []agent2.Attachment `json:"attachments,omitempty"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	if strings.TrimSpace(req.Message) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "消息不能为空"})
		return
	}
	n := s.agent.EnqueueInput(req.Message, req.Attachments)
	writeJSON(w, http.StatusOK, map[string]interface{}{"queued": n})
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

	prevEvent := s.agent.OnToolEvent
	prevConfirm := s.agent.OnToolConfirm
	prevInjected := s.agent.OnInputInjected
	prevReasoning := s.agent.OnReasoningChunk
	prevSteps := s.agent.OnStepsUpdate
	prevFailover := s.agent.OnModelFailover
	defer func() {
		s.agent.OnToolEvent = prevEvent
		s.agent.OnToolConfirm = prevConfirm
		s.agent.OnInputInjected = prevInjected
		s.agent.OnReasoningChunk = prevReasoning
		s.agent.OnStepsUpdate = prevSteps
		s.agent.OnModelFailover = prevFailover
		s.agent.ClearQueuedInputs()
	}()

	s.agent.OnToolEvent = func(call agent2.ToolCall, phase string, detail string) {
		sendEvent("tool", map[string]interface{}{
			"id":        call.ID,
			"name":      call.Function.Name,
			"arguments": call.Function.Arguments,
			"phase":     phase,
			"detail":    detail,
		})
		if phase == "done" {
			switch call.Function.Name {
			case "write_file", "edit_file", "delete_file", "mkdir":
				sendEvent("fs_changed", map[string]string{"tool": call.Function.Name})
			}
		}
	}

	s.agent.OnReasoningChunk = func(chunk string) {
		sendEvent("reasoning", map[string]string{"text": chunk})
	}

	s.agent.OnStepsUpdate = func(steps []agent2.TaskStep) {
		sendEvent("steps", map[string]interface{}{"steps": steps})
	}

	s.agent.OnModelFailover = func(ev agent2.FailoverEvent) {
		sendEvent("failover", ev)
	}

	s.agent.OnInputInjected = func(in agent2.QueuedInput) {
		sendEvent("injected", map[string]interface{}{
			"message":     in.Message,
			"attachments": in.Attachments,
		})
	}

	s.agent.OnToolConfirm = func(call agent2.ToolCall) (bool, string) {
		cid := fmt.Sprintf("cfm_%d", s.confirmID.Add(1))
		ch := make(chan confirmDecision, 1)
		s.confirmMu.Lock()
		s.confirms[cid] = confirmEntry{toolName: call.Function.Name, ch: ch}
		s.confirmMu.Unlock()

		sendEvent("confirm", map[string]interface{}{
			"confirm_id":   cid,
			"tool_call_id": call.ID,
			"name":         call.Function.Name,
			"arguments":    call.Function.Arguments,
		})

		select {
		case dec := <-ch:
			return dec.Approved, dec.Reason
		case <-r.Context().Done():
			s.confirmMu.Lock()
			delete(s.confirms, cid)
			s.confirmMu.Unlock()
			return false, "客户端已取消连接"
		case <-time.After(2 * time.Minute):
			s.confirmMu.Lock()
			delete(s.confirms, cid)
			s.confirmMu.Unlock()
			return false, "审批超时"
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 180*time.Second)
	defer cancel()

	_, err := s.agent.RunStreamWithAttachments(ctx, req.Message, req.Attachments, func(chunk string) {
		sendEvent("chunk", map[string]string{"text": chunk})
	})
	if err != nil {
		sendEvent("error", map[string]string{"error": err.Error()})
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
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
			return
		}
		data, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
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
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"results": results})
}

func (s *Server) handleDryRunDiscard(w http.ResponseWriter, r *http.Request) {
	n := s.agent.DiscardStaged()
	writeJSON(w, http.StatusOK, map[string]int{"discarded": n})
}
