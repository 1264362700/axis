package main

import (
	"context"
	"log"
	"net/http"
	"os"

	"agent/internal/bootstrap"
	"agent/internal/server"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	ag, err := bootstrap.NewAgent(context.Background(), bootstrap.WebOptions())
	if err != nil {
		log.Fatalf("初始化 Agent 失败: %v", err)
	}
	if ag.ApiKey == "" || ag.BaseUrl == "" || ag.Model == "" {
		log.Println("警告: 未配置 BASE_URL / API_KEY / MODEL，聊天功能将不可用")
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	addr := ":" + port
	if port[0] == ':' {
		addr = port
	}

	srv := server.New(ag, "web")
	// 统一宿主桥：Web 端注入 NoopHost，/api/native/* 返回明确的 native=false
	// 而非 404，前端能力判定收口到同一套端点语义。
	log.Printf("AXIS Web UI 监听 http://localhost%s", addr)
	if err := http.ListenAndServe(addr, srv.WithHost(server.NoopHost{})); err != nil {
		log.Fatal(err)
	}
}
