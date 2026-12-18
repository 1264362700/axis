package main

import (
	"fmt"
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// desktopHost 实现 server.Host：把统一桥接层的原生动作委派给 Wails 窗口与对话框。
// HTTP 服务先于窗口启动，故用带锁的延迟注入（attach）。
type desktopHost struct {
	mu  sync.RWMutex
	app *application.App
	win application.Window
}

func (h *desktopHost) attach(app *application.App, win application.Window) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.app = app
	h.win = win
}

func (h *desktopHost) Available() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.app != nil && h.win != nil
}

// Call 返回 map[string]any，由 server/bridge.go 统一编码为 JSON 响应。
// 业务失败返回 error（bridge 会转成 200 + {"ok":false,"error":...}）。
func (h *desktopHost) Call(action string) (map[string]any, error) {
	h.mu.RLock()
	app, win := h.app, h.win
	h.mu.RUnlock()
	if app == nil {
		return nil, fmt.Errorf("宿主尚未就绪")
	}

	switch action {
	case "window.minimize":
		if win == nil {
			return nil, fmt.Errorf("窗口尚未就绪")
		}
		win.Minimise()
	case "window.maximize":
		if win == nil {
			return nil, fmt.Errorf("窗口尚未就绪")
		}
		if win.IsMaximised() {
			win.UnMaximise()
		} else {
			win.Maximise()
		}
	case "window.close":
		if win == nil {
			return nil, fmt.Errorf("窗口尚未就绪")
		}
		win.Close()
	case "window.focus":
		if win == nil {
			return nil, fmt.Errorf("窗口尚未就绪")
		}
		win.Focus()
	case "window.state":
		if win == nil {
			return nil, fmt.Errorf("窗口尚未就绪")
		}
		return map[string]any{"ok": true, "maximized": win.IsMaximised()}, nil
	case "workspace.pick":
		path, err := pickWorkspace(app, win)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "path": path}, nil
	default:
		return nil, fmt.Errorf("未知动作: %s", action)
	}
	return map[string]any{"ok": true, "action": action}, nil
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
