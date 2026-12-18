package main

import (
	"encoding/json"
	"net/http"
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// nativeBridge 在桌面端 WebView 所加载的外部 HTTP 服务之前挂一层薄代理：
//   - /api/native/* 由 Wails 宿主直接处理（窗口控制、原生目录选择），
//   - 其余请求原样转发给统一的 server.Handler()。
//
// Web 端不注入这层代理，因此这些端点天然 404，前端按能力表降级——
// 这正是"同源设计系统 + 能力分层"在传输层的落地。
type nativeBridge struct {
	next http.Handler

	mu  sync.RWMutex
	app *application.App
	win application.Window
}

// attach 在窗口创建后注入宿主引用。HTTP 服务先于窗口启动，故用带锁的延迟注入。
func (b *nativeBridge) attach(app *application.App, win application.Window) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.app, b.win = app, win
}

func (b *nativeBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.Path) >= 11 && r.URL.Path[:11] == "/api/native" {
		b.handleNative(w, r)
		return
	}
	b.next.ServeHTTP(w, r)
}

func writeNativeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (b *nativeBridge) handleNative(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/native/ping":
		writeNativeJSON(w, http.StatusOK, map[string]any{"ok": true, "native": true})
		return
	case "/api/native/call":
		b.handleCall(w, r)
		return
	default:
		writeNativeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "unknown native endpoint"})
	}
}

func (b *nativeBridge) handleCall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeNativeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeNativeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid body"})
		return
	}

	b.mu.RLock()
	app, win := b.app, b.win
	b.mu.RUnlock()

	switch req.Action {
	case "window.minimize":
		if win == nil {
			writeNativeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "window not ready"})
			return
		}
		win.Minimise()
	case "window.maximize":
		if win == nil {
			writeNativeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "window not ready"})
			return
		}
		if win.IsMaximised() {
			win.UnMaximise()
		} else {
			win.Maximise()
		}
	case "window.close":
		if win == nil {
			writeNativeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "window not ready"})
			return
		}
		win.Close()
	case "window.focus":
		if win == nil {
			writeNativeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "window not ready"})
			return
		}
		win.Focus()
	case "workspace.pick":
		if app == nil {
			writeNativeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "host not ready"})
			return
		}
		path, err := pickWorkspace(app, win)
		if err != nil {
			writeNativeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeNativeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": path})
	default:
		writeNativeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "unknown action: " + req.Action})
		return
	}

	writeNativeJSON(w, http.StatusOK, map[string]any{"ok": true, "action": req.Action})
}

// pickWorkspace 调起原生目录选择对话框。用户取消时返回空路径与 nil 错误。
func pickWorkspace(app *application.App, win application.Window) (string, error) {
	dialog := app.Dialog.OpenFile().
		CanChooseDirectories(true).
		CanChooseFiles(false).
		CanCreateDirectories(false).
		SetButtonText("选择工作区")
	if win != nil {
		dialog.AttachToWindow(win)
	}
	path, err := dialog.PromptForSingleSelection()
	if err != nil {
		return "", err
	}
	return path, nil
}
