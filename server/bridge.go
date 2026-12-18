package server

import (
	"encoding/json"
	"errors"
	"net/http"
)

// Host 是宿主能力的统一抽象。三端各自注入实现：
//   - Desktop：cmd/desktop 的 desktopHost，调 Wails 窗口与原生目录对话框；
//   - Web：NoopHost，Available=false，Call 返回明确错误（而非 404）；
//   - CLI：无前端，不注入。
//
// 统一后三端共用同一套 /api/native/* 端点语义，前端不再靠 HTTP 404 猜能力。
type Host interface {
	Available() bool
	Call(action string) (map[string]any, error)
}

// ErrNativeUnavailable 是 NoopHost.Call 返回的标准错误。
var ErrNativeUnavailable = errors.New("native host unavailable: 当前为 Web 沙箱端")

// NoopHost 用于 Web 端：声明原生能力不可用，并给出明确 JSON 响应。
type NoopHost struct{}

func (NoopHost) Available() bool { return false }

func (NoopHost) Call(string) (map[string]any, error) { return nil, ErrNativeUnavailable }

// WithHost 在统一 HTTP 服务前包装一层宿主桥：
//
//	GET  /api/native/ping -> {"native": bool}，恒 200（Web 端也有端点，只是 false）
//	POST /api/native/call -> action 分发给注入的 Host
//	其余请求原样透传给 s.Handler()
//
// 注意：本方法不修改 s.Handler() 的任何路由，因此与 server.go 的并行开发完全解耦。
func (s *Server) WithHost(h Host) http.Handler {
	if h == nil {
		h = NoopHost{}
	}
	next := s.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/native/ping":
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				writeNativeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET required"})
				return
			}
			writeNativeJSON(w, http.StatusOK, map[string]any{"native": h.Available()})
			return
		case "/api/native/call":
			serveNativeCall(w, r, h)
			return
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func writeNativeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func serveNativeCall(w http.ResponseWriter, r *http.Request, h Host) {
	if r.Method != http.MethodPost {
		writeNativeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || req.Action == "" {
		writeNativeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid action"})
		return
	}
	res, err := h.Call(req.Action)
	if err != nil {
		// 业务失败用 200 + ok:false，前端 apiJSON 不抛错、能拿到 error 文案
		writeNativeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if res == nil {
		res = map[string]any{}
	}
	if _, ok := res["ok"]; !ok {
		res["ok"] = true
	}
	writeNativeJSON(w, http.StatusOK, res)
}
