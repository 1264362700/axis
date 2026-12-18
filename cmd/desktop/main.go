package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"

	"agent/bootstrap"
	"agent/server"

	"github.com/wailsapp/wails/v3/pkg/application"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	ag, err := bootstrap.NewAgent(context.Background(), bootstrap.DesktopOptions())
	if err != nil {
		log.Fatalf("初始化 Agent 失败: %v", err)
	}

	// 在本地随机可用端口启动统一 HTTP + SSE 服务，与 Web UI 共用同一套前端与能力
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatalf("监听本地端口失败: %v", err)
	}
	srv := server.New(ag, "desktop")
	// 在统一 HTTP 服务前挂一层原生桥：/api/native/* 走 Wails 宿主，其余透传。
	bridge := &nativeBridge{next: srv.Handler()}
	httpSrv := &http.Server{Handler: bridge}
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

	url := fmt.Sprintf("http://%s/", ln.Addr().String())
	app := application.New(application.Options{
		Name:        "AXIS",
		Description: "枢 AXIS — 桌面端",
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})

	win := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:           "枢 AXIS",
		Width:           1180,
		Height:          780,
		DevToolsEnabled: true,
		URL:             url,
	})
	// 窗口创建完成后注入桥接，之后前端的 window.* / workspace.pick 才可用。
	bridge.attach(app, win)

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
