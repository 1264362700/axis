package main

import (
	"context"
	_ "embed"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"agent/internal/bootstrap"
	"agent/internal/server"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

//go:embed tray.png
var appIcon []byte

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	cfg := newConfigStore()
	snap := cfg.Snapshot()

	opts := bootstrap.DesktopOptions()
	// 恢复上次使用的工作区（由 bridge 的 WorkspaceChangeListener 持久化）
	if snap.LastWorkspace != "" {
		if info, err := os.Stat(snap.LastWorkspace); err == nil && info.IsDir() {
			opts.WorkDir = snap.LastWorkspace
		}
	}

	ag, err := bootstrap.NewAgent(context.Background(), opts)
	if err != nil {
		log.Fatalf("初始化 Agent 失败: %v", err)
	}

	// 在本地随机可用端口启动统一 HTTP + SSE 服务，与 Web UI 共用同一套前端与能力
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatalf("监听本地端口失败: %v", err)
	}
	srv := server.New(ag, "desktop")
	// 挂统一宿主桥：/api/native/* 由 server.WithHost 分发给 Wails 宿主，其余透传给统一服务。
	host := &desktopHost{cfg: cfg}
	httpSrv := &http.Server{Handler: srv.WithHost(host)}
	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("本地 UI 服务异常退出: %v", err)
		}
	}()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}()

	width, height := snap.Width, snap.Height
	if width < 960 || height < 600 {
		width, height = 1280, 820
	}

	url := fmt.Sprintf("http://%s/", ln.Addr().String())
	app := application.New(application.Options{
		Name:        "AXIS",
		Description: "枢 AXIS — 桌面端",
		Icon:        appIcon,
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})

	win := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:    "枢 AXIS",
		Width:    width,
		Height:   height,
		MinWidth: 960,
		MinHeight: 600,
		// 无边框：使用页面内的 .titlebar 作为标题栏（含品牌、会话路径与窗控按钮），
		// 由 ui/assets 里的 --wails-draggable 拖拽区负责移动窗口。
		Frameless:        true,
		InitialPosition:  application.WindowCentered,
		BackgroundColour: application.NewRGB(10, 10, 10),
		DevToolsEnabled:  true,
		URL:              url,
	})
	// 窗口创建完成后注入宿主引用，之后前端的 window.* / workspace.pick 才可用。
	host.attach(app, win)

	// 关闭窗口不退出：隐藏到系统托盘，托盘菜单「退出 AXIS」才真正结束进程
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if host.quitting.Load() {
			return
		}
		if w, h := win.Size(); w > 0 && h > 0 && !win.IsMaximised() {
			host.cfg.Update(func(c *desktopConfig) {
				c.Width = w
				c.Height = h
			})
		}
		e.Cancel()
		win.Hide()
	})

	// 系统托盘（桌面端专属）
	tray := app.SystemTray.New()
	tray.SetIcon(appIcon)
	tray.SetTooltip("枢 AXIS")
	menu := app.NewMenu()
	menu.Add("显示主窗口").OnClick(func(ctx *application.Context) {
		win.Show()
		win.Focus()
	})
	menu.AddSeparator()
	menu.Add("退出 AXIS").OnClick(func(ctx *application.Context) {
		if w, h := win.Size(); w > 0 && h > 0 && !win.IsMaximised() {
			host.cfg.Update(func(c *desktopConfig) {
				c.Width = w
				c.Height = h
			})
		}
		host.quitting.Store(true)
		app.Quit()
	})
	tray.SetMenu(menu)
	tray.OnClick(func() {
		win.Show()
		win.Focus()
	})

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
