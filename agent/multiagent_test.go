package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestAgent 构造一个不依赖真实 LLM 的主 Agent 骨架（只测结构逻辑）
func newTestAgent(t *testing.T) *Agent {
	t.Helper()
	a := NewAgent()
	a.Model = "test-model"
	a.BaseUrl = "http://127.0.0.1:1" // 不存在的地址，确保测试不会真调 LLM
	a.ApiKey = "test"
	return a
}

func TestNewChildAgentExcludesSubAgents(t *testing.T) {
	a := newTestAgent(t)
	if err := a.Register(&stubTool{name: "calc"}); err != nil {
		t.Fatal(err)
	}
	if err := a.EnableMultiAgent(); err != nil {
		t.Fatalf("EnableMultiAgent failed: %v", err)
	}

	child, err := a.newChildAgent()
	if err != nil {
		t.Fatalf("newChildAgent failed: %v", err)
	}

	// 子 Agent 不应继承任何 SubAgentTool（防递归）
	tools := child.registry.GetAllTools()
	for name := range tools {
		if name == "researcher" || name == "coder" || name == "reviewer" {
			t.Errorf("child agent should not inherit SubAgentTool %q", name)
		}
	}
	// 子 Agent 应继承普通插件
	if _, ok := tools["calc"]; !ok {
		t.Errorf("child agent should inherit normal tool %q", "calc")
	}
	// 子 Agent 配置继承
	if child.Model != a.Model || child.BaseUrl != a.BaseUrl {
		t.Errorf("child config mismatch: model=%s baseUrl=%s", child.Model, child.BaseUrl)
	}
	if child.MaxStep != subAgentMaxStep {
		t.Errorf("child MaxStep = %d, want %d", child.MaxStep, subAgentMaxStep)
	}
}

func TestSubAgentToolValidation(t *testing.T) {
	a := newTestAgent(t)
	sub := &SubAgentTool{
		Name:         "tester",
		RoleDesc:     "测试专家",
		SystemPrompt: "你是测试专家",
		parent:       a,
	}

	// 非法 JSON
	if _, err := sub.Execute(context.Background(), "not-json"); err == nil {
		t.Errorf("expected error for invalid json")
	}
	// 空 task
	if _, err := sub.Execute(context.Background(), `{"task": "  "}`); err == nil {
		t.Errorf("expected error for empty task")
	}
	// Definition 结构
	def := sub.Definition()
	if def.Name != "tester" || def.Description != "测试专家" {
		t.Errorf("definition mismatch: %+v", def)
	}
}

func TestSubAgentToolExecutesChild(t *testing.T) {
	// 用本地 httptest 模拟一个不做工具调用、直接回复的 LLM
	server := newMockLLMServer(t, mockLLMConfig{
		content: "调研完成：GoAgent 是一个 Go 语言 AI Agent 学习项目。",
	})
	defer server.Close()

	a := NewAgent()
	a.Model = "mock"
	a.ApiKey = "test"
	a.BaseUrl = server.URL

	sub := &SubAgentTool{
		Name:         "researcher",
		RoleDesc:     "调研专家",
		SystemPrompt: "你是调研专家",
		parent:       a,
	}
	out, err := sub.Execute(context.Background(), `{"task": "调研 GoAgent 项目"}`)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if !strings.Contains(out, "调研完成") || !strings.Contains(out, "researcher") {
		t.Errorf("unexpected output: %s", out)
	}
}

func TestRAGNotInheritedByChild(t *testing.T) {
	// 建一个临时知识库
	dir := t.TempDir()
	doc := "# 说明\n\nGoAgent 支持多智能体协同。"
	if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte(doc), 0644); err != nil {
		t.Fatal(err)
	}
	a := newTestAgent(t)
	store := NewRAGStore(nil)
	store.UseTFIDF = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := store.LoadDirectory(ctx, dir); err != nil {
		t.Fatal(err)
	}
	a.RAGStore = store
	a.EnableRAG = true

	child, err := a.newChildAgent()
	if err != nil {
		t.Fatal(err)
	}
	if child.RAGStore != nil || child.EnableRAG {
		t.Errorf("child should not inherit RAG store")
	}
	if child.MemoryStore != nil || child.EnableMemory {
		t.Errorf("child should not inherit memory store")
	}
}

func TestSubAgentReceivesSystemPromptAndLeastPrivilege(t *testing.T) {
	var capturedSystem string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &req); err == nil && len(req.Messages) > 0 {
			if req.Messages[0].Role == "system" {
				capturedSystem = req.Messages[0].Content
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"ok"}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := NewAgent()
	a.Model = "mock"
	a.ApiKey = "test"
	a.BaseUrl = srv.URL
	a.OnToolConfirm = func(call ToolCall) (bool, string) { return true, "" }
	_ = a.Register(&stubTool{name: "read_file"})
	_ = a.Register(&stubTool{name: "run_command"})
	_ = a.Register(&stubTool{name: "write_file"})
	if err := a.EnableMultiAgent(); err != nil {
		t.Fatal(err)
	}

	revTool, err := a.registry.GetTool("reviewer")
	if err != nil {
		t.Fatal(err)
	}
	revSub := revTool.(*SubAgentTool)
	if _, err := revSub.Execute(context.Background(), `{"task": "审查代码"}`); err != nil {
		t.Fatalf("reviewer execute failed: %v", err)
	}
	if !strings.Contains(capturedSystem, "审稿专家") {
		t.Errorf("expected reviewer system prompt to be sent, got: %q", capturedSystem)
	}

	// 验证最小权限隔离和 OnToolConfirm 继承
	child, err := a.newChildAgentWithConfig(revSub.SystemPrompt, revSub.AllowedTools)
	if err != nil {
		t.Fatal(err)
	}
	if child.OnToolConfirm == nil {
		t.Errorf("expected child to inherit OnToolConfirm")
	}
	tools := child.registry.GetAllTools()
	if _, ok := tools["read_file"]; !ok {
		t.Errorf("expected reviewer to have read_file")
	}
	if _, ok := tools["run_command"]; ok {
		t.Errorf("reviewer should not have run_command")
	}
	if _, ok := tools["write_file"]; ok {
		t.Errorf("reviewer should not have write_file")
	}
}

func TestAsyncSubAgentExecution(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"async done\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := NewAgent()
	a.Model = "mock"
	a.ApiKey = "test"
	a.BaseUrl = srv.URL
	if err := a.EnableMultiAgent(); err != nil {
		t.Fatal(err)
	}

	resTool, err := a.registry.GetTool("researcher")
	if err != nil {
		t.Fatal(err)
	}
	out, err := resTool.Execute(context.Background(), `{"task":"异步调研","async":true}`)
	if err != nil {
		t.Fatalf("async execute failed: %v", err)
	}
	var initResp struct {
		SubagentID string `json:"subagent_id"`
		Status     string `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &initResp); err != nil {
		t.Fatalf("invalid async json: %v", err)
	}
	if initResp.SubagentID == "" || initResp.Status != "running" {
		t.Fatalf("unexpected async init response: %+v", initResp)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		res, ok := a.GetSubAgentResult(initResp.SubagentID)
		if ok && res.Status == "completed" {
			if res.Output != "async done" {
				t.Fatalf("expected 'async done', got %q", res.Output)
			}
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("async subagent did not complete in time")
}
