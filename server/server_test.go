package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	agent2 "agent/agent"
	"agent/plugins"
)

func TestServerRoutesAndStaticAssets(t *testing.T) {
	ag := agent2.NewAgent()
	ag.Model = "test-model"
	_ = ag.EnableMemorySupport(t.TempDir())
	_ = ag.Register(&plugins.Time{})

	srv := New(ag, "web")
	h := srv.Handler()

	for _, path := range []string{"/", "/style.css", "/app.js", "/api/meta", "/api/tools", "/api/metrics", "/api/sessions"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s", path, rec.Code, rec.Body.String())
		}
	}

	// 验证会话消息列表接口
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+ag.CurrentSessionID()+"/messages", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET session messages returned %d", rec.Code)
	}
	var body map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if _, ok := body["messages"]; !ok {
		t.Fatalf("missing messages field: %v", body)
	}
}

func TestAntigravityControlEndpoints(t *testing.T) {
	ag := agent2.NewAgent()
	ag.Model = "gpt-4o"
	_ = ag.EnableMemorySupport(t.TempDir())
	ag.Messages = append(ag.Messages,
		agent2.Message{Role: "user", Message: "q1"},
		agent2.Message{Role: "assistant", Message: "a1"},
	)

	h := New(ag, "web").Handler()

	// 1. 切换模型
	req := httptest.NewRequest(http.MethodPost, "/api/models", bytes.NewBufferString(`{"model":"deepseek-chat"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || ag.Model != "deepseek-chat" {
		t.Fatalf("POST /api/models failed: code=%d model=%s body=%s", rec.Code, ag.Model, rec.Body.String())
	}

	// 2. 切换权限模式
	req = httptest.NewRequest(http.MethodPost, "/api/permissions", bytes.NewBufferString(`{"mode":"readonly"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || ag.GetPermissionMode() != agent2.PermissionReadOnly {
		t.Fatalf("POST /api/permissions failed: code=%d mode=%s", rec.Code, ag.GetPermissionMode())
	}

	// 3. 中途插队与清空
	req = httptest.NewRequest(http.MethodPost, "/api/chat/queue", bytes.NewBufferString(`{"message":"steer"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || ag.QueuedCount() != 1 {
		t.Fatalf("POST /api/chat/queue failed: code=%d count=%d", rec.Code, ag.QueuedCount())
	}
	req = httptest.NewRequest(http.MethodDelete, "/api/chat/queue", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || ag.QueuedCount() != 0 {
		t.Fatalf("DELETE /api/chat/queue failed: code=%d count=%d", rec.Code, ag.QueuedCount())
	}

	// 4. 消息回退
	req = httptest.NewRequest(http.MethodPost, "/api/sessions/rollback", bytes.NewBufferString(`{"turn_index":0}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/sessions/rollback failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var rb struct {
		Content string `json:"content"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &rb)
	if rb.Content != "q1" {
		t.Fatalf("expected rolled back content q1, got %q", rb.Content)
	}

	// 5. 工作区文件探索与 Diff API
	for _, fsPath := range []string{"/api/fs/tree?path=.&depth=1", "/api/fs/files", "/api/fs/diff"} {
		req = httptest.NewRequest(http.MethodGet, fsPath, nil)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d %s", fsPath, rec.Code, rec.Body.String())
		}
	}
}
