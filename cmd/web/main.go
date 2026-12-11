package main

import (
	"context"
	"log"
	"net/http"
	"os"

	"agent/bootstrap"
	"agent/server"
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
	log.Printf("GoAgent Web UI 监听 http://localhost%s", addr)
	if err := http.ListenAndServe(addr, srv.Handler()); err != nil {
		log.Fatal(err)
	}
}
