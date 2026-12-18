package main

import (
	"encoding/base64"
	"fmt"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// desktopHost 实现 server.Host：把统一桥接层的原生动作委派给 Wails 窗口与对话框。
// HTTP 服务先于窗口启动，故用带锁的延迟注入（attach）。
type desktopHost struct {
	mu       sync.RWMutex
	app      *application.App
	win      application.Window
	cfg      *configStore
	quitting atomic.Bool // 托盘「退出」置位，放行 WindowClosing 钩子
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

// OnWorkspaceChange 实现 server.WorkspaceChangeListener：记住上次工作区，下次启动恢复。
func (h *desktopHost) OnWorkspaceChange(path string) {
	if h.cfg != nil {
		h.cfg.Update(func(c *desktopConfig) { c.LastWorkspace = path })
	}
}

// Call 返回 map[string]any，由 server/bridge.go 统一编码为 JSON 响应。
// 业务失败返回 error（bridge 会转成 200 + {"ok":false,"error":...}）。
func (h *desktopHost) Call(action string, args map[string]any) (map[string]any, error) {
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
		// 关闭动作会走 WindowClosing 钩子 → 隐藏到系统托盘（托盘菜单「退出」才真正退出）
		win.Close()
	case "window.focus":
		if win == nil {
			return nil, fmt.Errorf("窗口尚未就绪")
		}
		win.Focus()
	case "window.hide":
		if win == nil {
			return nil, fmt.Errorf("窗口尚未就绪")
		}
		win.Hide()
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
	case "files.pick":
		paths, err := pickAttachments(app, win)
		if err != nil {
			return nil, err
		}
		files := make([]attachFile, 0, len(paths))
		if len(paths) > 0 {
			files, err = readFilesAsAttachments(paths)
			if err != nil {
				return nil, err
			}
		}
		return map[string]any{"ok": true, "files": files}, nil
	case "shell.reveal":
		path := strings.TrimSpace(argString(args, "path"))
		if path == "" {
			return nil, fmt.Errorf("缺少 path 参数")
		}
		if err := revealInFileManager(path); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "path": path}, nil
	case "shell.openTerminal":
		path := strings.TrimSpace(argString(args, "path"))
		if path == "" {
			return nil, fmt.Errorf("缺少 path 参数")
		}
		if err := openTerminalAt(path); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "path": path}, nil
	default:
		return nil, fmt.Errorf("未知动作: %s", action)
	}
	return map[string]any{"ok": true, "action": action}, nil
}

func argString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	if v, ok := args[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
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

// pickAttachments 调起原生文件多选对话框（桌面端专属附件入口）。
func pickAttachments(app *application.App, win application.Window) ([]string, error) {
	dialog := app.Dialog.OpenFile().
		CanChooseFiles(true).
		CanChooseDirectories(false).
		SetTitle("选择附件").
		SetButtonText("添加附件")
	if win != nil {
		dialog.AttachToWindow(win)
	}
	paths, err := dialog.PromptForMultipleSelection()
	if err != nil {
		return nil, err
	}
	return paths, nil
}

const (
	maxAttachFiles = 8
	maxAttachTotal = 20 << 20 // 与 /api/upload 保持一致：总上限 20MB
)

type attachFile struct {
	URL  string `json:"url"`
	Name string `json:"name"`
	Mime string `json:"mime"`
}

// readFilesAsAttachments 把本地文件读成与 /api/upload 相同形状的 data URL。
func readFilesAsAttachments(paths []string) ([]attachFile, error) {
	if len(paths) > maxAttachFiles {
		paths = paths[:maxAttachFiles]
	}
	total := int64(0)
	out := make([]attachFile, 0, len(paths))
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			continue
		}
		total += info.Size()
		if total > maxAttachTotal {
			return nil, fmt.Errorf("附件总大小超过 20MB 上限")
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("读取文件失败: %s", filepath.Base(p))
		}
		mimeType := mime.TypeByExtension(filepath.Ext(p))
		if mimeType == "" {
			mimeType = http.DetectContentType(data)
		}
		out = append(out, attachFile{
			URL:  "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data),
			Name: filepath.Base(p),
			Mime: mimeType,
		})
	}
	return out, nil
}

// revealInFileManager 在系统文件管理器中打开目录，或定位到指定文件。
func revealInFileManager(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return fmt.Errorf("路径不存在: %s", abs)
	}
	switch runtime.GOOS {
	case "windows":
		if info.IsDir() {
			return exec.Command("explorer.exe", abs).Start()
		}
		return exec.Command("explorer.exe", "/select,"+abs).Start()
	case "darwin":
		if info.IsDir() {
			return exec.Command("open", abs).Start()
		}
		return exec.Command("open", "-R", abs).Start()
	default:
		dir := abs
		if !info.IsDir() {
			dir = filepath.Dir(abs)
		}
		return exec.Command("xdg-open", dir).Start()
	}
}

// openTerminalAt 在系统终端中打开指定目录（Windows 优先 Windows Terminal）。
func openTerminalAt(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("不是有效目录: %s", abs)
	}
	switch runtime.GOOS {
	case "windows":
		if wt, err := exec.LookPath("wt.exe"); err == nil {
			return exec.Command(wt, "-d", abs).Start()
		}
		return exec.Command("cmd.exe", "/c", "start", "", "cmd.exe", "/K", "cd", "/d", abs).Start()
	case "darwin":
		return exec.Command("open", "-a", "Terminal", abs).Start()
	default:
		if term, err := exec.LookPath("x-terminal-emulator"); err == nil {
			return exec.Command(term, "-e", "bash", "-lc", fmt.Sprintf("cd %q && exec bash", abs)).Start()
		}
		return exec.Command("gnome-terminal", "--working-directory="+abs).Start()
	}
}
