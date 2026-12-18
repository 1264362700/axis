package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"agent/internal/bootstrap"
	"agent/internal/cli"
)

// version is injected by the build script (buildCommand below sets it).
var version = "dev"

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	var (
		workDir   = flag.String("workdir", "", "工作区目录（默认当前目录）")
		profile   = flag.String("profile", "cli", "宿主 profile（cli/desktop/web/host）")
		noMemory  = flag.Bool("no-memory", false, "禁用记忆")
		noRAG     = flag.Bool("no-rag", false, "禁用 RAG")
		noMCP     = flag.Bool("no-mcp", false, "禁用 MCP")
		noMulti   = flag.Bool("no-multi", false, "禁用多智能体")
		noShell   = flag.Bool("no-shell", false, "禁用系统 Shell")
		plain     = flag.Bool("plain", false, "关闭 ANSI 颜色与样式")
		port      = flag.Int("port", 0, "统一 HTTP+SSE 服务监听端口（0 表示随机端口，CLI 为纯终端模式时不启动）")
		noServer  = flag.Bool("no-server", true, "不启动 HTTP+SSE 服务（纯终端模式）")
		prompt    = flag.String("p", "", "单次非交互指令（执行完毕后直接退出）")
		modeFlag  = flag.String("mode", "", "初始权限模式: readonly | ask | fast | auto")
		modelFlag = flag.String("model", "", "覆盖当前推理模型名称")
		version_  = flag.Bool("version", false, "打印版本并退出")
	)
	flag.Parse()

	if *version_ {
		fmt.Printf("axis-cli %s\n", version)
		os.Exit(0)
	}

	if *workDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			log.Fatalf("获取当前目录失败: %v", err)
		}
		*workDir = wd
	}

	opts := bootstrap.Options{
		Profile:          *profile,
		WorkDir:          *workDir,
		EnableMemory:     !*noMemory,
		EnableRAG:        !*noRAG,
		EnableMultiAgent: !*noMulti,
		EnableMCP:        !*noMCP,
		AllowShell:       !*noShell,
		UnrestrictedFS:   isHostProfile(*profile),
	}

	ag, err := bootstrap.NewAgent(context.Background(), opts)
	if err != nil {
		log.Fatalf("初始化 Agent 失败: %v", err)
	}
	defer func() {
		if err := ag.Close(); err != nil {
			log.Printf("关闭 Agent 失败: %v", err)
		}
	}()

	if *modeFlag != "" {
		if err := ag.SetPermissionMode(*modeFlag); err != nil {
			log.Fatalf("无效权限模式: %v", err)
		}
	}
	if *modelFlag != "" {
		if err := ag.SetModel(*modelFlag); err != nil {
			log.Fatalf("设置模型失败: %v", err)
		}
	}

	// 桥接层：把 Core Agent 暴露为 CLI 可调用的命令与事件订阅。
	b := cli.New(ag, version)
	b.Plain = *plain
	b.NonInteractive = *prompt != ""
	b.MountInteractiveHooks()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 可选：启动统一 HTTP+SSE 服务，与桌面端/Web 共用同一套前端与能力。
	if !*noServer {
		if _, err := b.StartHTTPServer(ctx, *port); err != nil {
			log.Printf("HTTP+SSE 服务启动失败: %v", err)
		}
	}

	if *prompt != "" {
		if err := b.SendMessage(ctx, *prompt); err != nil && err != context.Canceled {
			log.Fatalf("执行指令失败: %v", err)
		}
		return
	}

	// 交互式 REPL：阻塞运行，直到用户输入 /exit 或收到信号。
	if err := b.RunREPL(ctx); err != nil && err != context.Canceled {
		log.Fatalf("CLI 退出异常: %v", err)
	}
}

func isHostProfile(profile string) bool {
	return profile == "host" || profile == "cli" || profile == "desktop"
}
