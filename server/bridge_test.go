package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type stubHost struct {
	available  bool
	lastAction string
	lastArgs   map[string]any
	res        map[string]any
	err        error
}

func (h *stubHost) Available() bool { return h.available }

func (h *stubHost) Call(action string, args map[string]any) (map[string]any, error) {
	h.lastAction = action
	h.lastArgs = args
	return h.res, h.err
}

func newBridgeHandler(h Host) http.Handler {
	return (&Server{}).WithHost(h)
}

func decodeJSON(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是合法 JSON: %v, body=%s", err, w.Body.String())
	}
	return out
}

func TestBridgePingWebIs200WithFalse(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/native/ping", nil)
	w := httptest.NewRecorder()
	newBridgeHandler(NoopHost{}).ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("Web ping 应为 200，实际 %d", w.Code)
	}
	data := decodeJSON(t, w)
	if data["native"] != false {
		t.Fatalf("Web ping native 应为 false，实际 %v", data["native"])
	}
}

func TestBridgePingDesktopIs200WithTrue(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/native/ping", nil)
	w := httptest.NewRecorder()
	newBridgeHandler(&stubHost{available: true}).ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("Desktop ping 应为 200，实际 %d", w.Code)
	}
	if decodeJSON(t, w)["native"] != true {
		t.Fatal("Desktop ping native 应为 true")
	}
}

func TestBridgeCallWebReturnsExplicitJSON(t *testing.T) {
	body := bytes.NewBufferString(`{"action":"window.minimize"}`)
	r := httptest.NewRequest(http.MethodPost, "/api/native/call", body)
	w := httptest.NewRecorder()
	newBridgeHandler(NoopHost{}).ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("Web call 业务失败应为 200 + ok:false，实际 %d", w.Code)
	}
	data := decodeJSON(t, w)
	if data["ok"] != false {
		t.Fatalf("ok 应为 false，实际 %v", data["ok"])
	}
	if !strings.Contains(strings.TrimSpace(data["error"].(string)), "Web") {
		t.Fatalf("error 应说明 Web 端不可用，实际 %v", data["error"])
	}
}

func TestBridgeCallDispatchAndMerge(t *testing.T) {
	host := &stubHost{available: true, res: map[string]any{"path": "/tmp/work"}}
	body := bytes.NewBufferString(`{"action":"workspace.pick"}`)
	r := httptest.NewRequest(http.MethodPost, "/api/native/call", body)
	w := httptest.NewRecorder()
	newBridgeHandler(host).ServeHTTP(w, r)
	if host.lastAction != "workspace.pick" {
		t.Fatalf("action 未正确分发，实际 %q", host.lastAction)
	}
	data := decodeJSON(t, w)
	if data["ok"] != true || data["path"] != "/tmp/work" {
		t.Fatalf("响应应合并 ok 与宿主字段，实际 %v", data)
	}
}

func TestBridgeCallMethodGuard(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/native/call", nil)
	w := httptest.NewRecorder()
	newBridgeHandler(&stubHost{available: true}).ServeHTTP(w, r)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/native/call 应 405，实际 %d", w.Code)
	}
}

func TestBridgePassthroughToBaseHandler(t *testing.T) {
	// /app.js 由基础 mux 的静态资源路由处理；若未被透传而误入桥接层会返回 JSON。
	r := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	w := httptest.NewRecorder()
	newBridgeHandler(NoopHost{}).ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("静态资源应透传并返回 200，实际 %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("Content-Type 应来自静态资源路由，实际 %q", ct)
	}
}
