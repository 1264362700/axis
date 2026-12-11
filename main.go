package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	agent2 "agent/agent"
	"agent/bootstrap"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/log"
	"github.com/chzyer/readline"
)

func main() {
	promptFlag := flag.String("p", "", "单次非交互指令（执行完毕后直接退出）")
	modeFlag := flag.String("mode", "", "初始权限模式: readonly | ask | auto")
	modelFlag := flag.String("model", "", "覆盖推理模型名称")
	flag.Parse()

	log.SetLevel(log.WarnLevel)
	log.SetTimeFormat(time.Kitchen)

	ag, err := bootstrap.NewAgent(context.Background(), bootstrap.HostOptions())
	if err != nil {
		log.Fatal("初始化 Agent 失败", "err", err)
	}
	if *modeFlag != "" {
		if err := ag.SetPermissionMode(*modeFlag); err != nil {
			fmt.Fprintf(os.Stderr, "无效权限模式 %q: %v\n", *modeFlag, err)
			os.Exit(1)
		}
	}
	if *modelFlag != "" {
		if err := ag.SetModel(*modelFlag); err != nil {
			fmt.Fprintf(os.Stderr, "设置模型失败: %v\n", err)
			os.Exit(1)
		}
	}
	if ag.ApiKey == "" || ag.BaseUrl == "" || ag.Model == "" {
		fmt.Println("请先在 .env 中配置以下环境变量：BASE_URL / API_KEY / MODEL")
		return
	}

	var printMu sync.Mutex
	toolStarts := make(map[string]time.Time)
	inReasoning := false

	ag.OnReasoningChunk = func(chunk string) {
		printMu.Lock()
		defer printMu.Unlock()
		if !inReasoning {
			fmt.Print("\n\033[90m[思考] ")
			inReasoning = true
		}
		fmt.Print(chunk)
	}

	ag.OnStepsUpdate = func(steps []agent2.TaskStep) {
		printMu.Lock()
		defer printMu.Unlock()
		if inReasoning {
			fmt.Print("\033[0m\n")
			inReasoning = false
		}
		fmt.Println("\n\033[36m[任务清单]\033[0m")
		for _, s := range steps {
			icon := "○"
			color := "\033[90m"
			switch s.Status {
			case "done":
				icon, color = "✓", "\033[32m"
			case "in_progress":
				icon, color = "●", "\033[33m"
			case "failed":
				icon, color = "✕", "\033[31m"
			}
			fmt.Printf("  %s[%s] %s\033[0m\n", color, icon, s.Title)
		}
	}

	ag.OnToolEvent = func(call agent2.ToolCall, phase string, detail string) {
		printMu.Lock()
		defer printMu.Unlock()
		if inReasoning {
			fmt.Print("\033[0m\n")
			inReasoning = false
		}
		switch phase {
		case "start":
			toolStarts[call.ID] = time.Now()
			argPreview := strings.ReplaceAll(strings.TrimSpace(call.Function.Arguments), "\n", " ")
			if len(argPreview) > 80 {
				argPreview = argPreview[:80] + "..."
			}
			fmt.Printf("\n\033[33m[工具] ▶ %s\033[0m \033[90m%s\033[0m\n", call.Function.Name, argPreview)
		case "done":
			elapsed := time.Since(toolStarts[call.ID]).Round(time.Millisecond)
			delete(toolStarts, call.ID)
			fmt.Printf("\033[32m[工具] ✓ %s 完成 (%s)\033[0m\n", call.Function.Name, elapsed)
			if strings.Contains(detail, "```diff\n") {
				printColoredDiff(detail)
			}
		case "denied":
			delete(toolStarts, call.ID)
			fmt.Printf("\033[33m[工具] ⊘ %s 已拒绝: %s\033[0m\n", call.Function.Name, detail)
		case "error":
			delete(toolStarts, call.ID)
			fmt.Printf("\033[31m[工具] ✕ %s 失败: %s\033[0m\n", call.Function.Name, detail)
		}
	}

	stdinReader := bufio.NewReader(os.Stdin)
	ag.OnToolConfirm = func(call agent2.ToolCall) (bool, string) {
		if *promptFlag != "" {
			return false, "非交互模式默认拒绝高风险操作（请加 -mode auto）"
		}
		printMu.Lock()
		defer printMu.Unlock()
		if inReasoning {
			fmt.Print("\033[0m\n")
			inReasoning = false
		}
		fmt.Printf("\n\033[33m[审批] 模型请求执行高风险工具 %s\n参数: %s\n[y] 允许本次 / [a] 本会话始终允许 / [N] 拒绝: \033[0m",
			call.Function.Name, call.Function.Arguments)
		ans, _ := stdinReader.ReadString('\n')
		ans = strings.TrimSpace(strings.ToLower(ans))
		switch ans {
		case "y", "yes":
			return true, ""
		case "a", "always":
			ag.AllowToolForSession(call.Function.Name)
			return true, ""
		default:
			return false, "用户在终端拒绝执行"
		}
	}

	runTurn := func(input string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt)
		go func() {
			select {
			case <-sigCh:
				cancel()
			case <-ctx.Done():
			}
		}()
		defer func() {
			signal.Stop(sigCh)
			cancel()
		}()

		inReasoning = false
		firstChunk := true
		output, err := ag.RunStream(ctx, input, func(chunk string) {
			printMu.Lock()
			defer printMu.Unlock()
			if inReasoning {
				fmt.Print("\033[0m\n")
				inReasoning = false
			}
			if firstChunk {
				fmt.Print("\n\033[35mAgent>\033[0m ")
				firstChunk = false
			}
			fmt.Print(chunk)
		})
		if inReasoning {
			fmt.Print("\033[0m\n")
			inReasoning = false
		}
		fmt.Println()

		if err != nil {
			if ctx.Err() == context.Canceled {
				fmt.Println("\033[33m[已中断当前生成]\033[0m")
				return nil
			}
			return err
		}
		if firstChunk && output != "" {
			if rendered, rErr := glamour.Render(output, "dark"); rErr == nil {
				fmt.Print(rendered)
			} else {
				fmt.Println(output)
			}
		}
		fmt.Println()
		return nil
	}

	// 单次非交互执行模式 (-p)
	if strings.TrimSpace(*promptFlag) != "" {
		if err := runTurn(strings.TrimSpace(*promptFlag)); err != nil {
			fmt.Fprintf(os.Stderr, "Agent 错误: %v\n", err)
			os.Exit(1)
		}
		return
	}

	histPath := filepath.Join(os.TempDir(), "goagent_history.tmp")
	rl, err := readline.NewEx(&readline.Config{
		Prompt:            "\033[36myou>\033[0m ",
		HistoryFile:       histPath,
		InterruptPrompt:   "^C",
		EOFPrompt:         "exit",
		HistorySearchFold: true,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer rl.Close()

	fmt.Println("==========================================")
	fmt.Printf("  GoAgent CLI [%s] · 模型: %s · 权限: %s\n", ag.Profile, ag.Model, ag.GetPermissionMode())
	fmt.Println("  支持全机文件 & OS 工具 · @文件引用 · Ctrl+C 中断 · /help")
	fmt.Println("==========================================")

	for {
		line, err := rl.Readline()
		if err != nil {
			if err == readline.ErrInterrupt {
				continue
			}
			break
		}
		input := strings.TrimSpace(line)
		if input == "" {
			continue
		}
		if input == "exit" || input == "quit" {
			fmt.Println("GoAgent 已退出")
			break
		}
		if strings.HasPrefix(input, "/") {
			if err := handleCommand(ag, input); err != nil {
				fmt.Printf("\033[31m命令错误: %v\033[0m\n", err)
			}
			continue
		}
		if err := runTurn(input); err != nil {
			fmt.Printf("\033[31mAgent 错误: %v\033[0m\n\n", err)
		}
	}
}

func printColoredDiff(detail string) {
	idx := strings.Index(detail, "```diff\n")
	if idx < 0 {
		return
	}
	body := detail[idx+8:]
	if end := strings.Index(body, "```"); end >= 0 {
		body = body[:end]
	}
	for _, line := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++"):
			fmt.Printf("  \033[32m%s\033[0m\n", line)
		case strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---"):
			fmt.Printf("  \033[31m%s\033[0m\n", line)
		case strings.HasPrefix(line, "@@"):
			fmt.Printf("  \033[36m%s\033[0m\n", line)
		default:
			fmt.Printf("  \033[90m%s\033[0m\n", line)
		}
	}
}

func handleCommand(ag *agent2.Agent, input string) error {
	parts := strings.Fields(input)
	if len(parts) == 0 {
		return nil
	}
	cmd := parts[0]
	args := parts[1:]

	switch cmd {
	case "/cd":
		if ag.ChangeWorkDir == nil {
			return fmt.Errorf("未启用动态切换目录")
		}
		if len(args) == 0 {
			fmt.Printf("当前工作区: %s\n", ag.WorkDir)
			return nil
		}
		newDir, err := ag.ChangeWorkDir(strings.Join(args, " "))
		if err != nil {
			return err
		}
		fmt.Printf("已切换工作区至: %s\n", newDir)
		return nil

	case "/mode":
		if len(args) == 0 {
			fmt.Printf("当前权限模式: %s (可选: readonly | ask | auto)\n", ag.GetPermissionMode())
			return nil
		}
		if err := ag.SetPermissionMode(args[0]); err != nil {
			return err
		}
		fmt.Printf("权限模式已切换为: %s\n", ag.GetPermissionMode())
		return nil

	case "/model":
		if len(args) == 0 {
			fmt.Printf("当前模型: %s\n可选: %s\n", ag.Model, strings.Join(ag.GetModels(), ", "))
			return nil
		}
		if err := ag.SetModel(args[0]); err != nil {
			return err
		}
		fmt.Printf("模型已切换为: %s\n", ag.Model)
		return nil

	case "/undo":
		if ag.UndoLastFileChange == nil {
			return fmt.Errorf("未启用文件快照功能")
		}
		msg, err := ag.UndoLastFileChange()
		if err != nil {
			return err
		}
		fmt.Printf("\033[32m%s\033[0m\n", msg)
		return nil

	case "/rewind":
		idx := 0
		if len(args) > 0 {
			n, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("用法: /rewind <turn_index(0-based)>")
			}
			idx = n
		}
		rolled, err := ag.RollbackToUserTurn(idx)
		if err != nil {
			return err
		}
		fmt.Printf("已回退到第 %d 轮之前，被撤回内容：%s\n", idx, rolled)
		return nil

	case "/diff":
		c := exec.Command("git", "status", "--short")
		c.Dir = ag.WorkDir
		out, err := c.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git status 失败: %v", err)
		}
		text := strings.TrimSpace(string(out))
		if text == "" {
			fmt.Println("工作区干净，无未提交变更")
		} else {
			fmt.Println(text)
		}
		return nil

	case "/steps":
		steps := ag.GetSteps()
		if len(steps) == 0 {
			fmt.Println("当前暂无任务步骤清单")
			return nil
		}
		for i, s := range steps {
			fmt.Printf("%d. [%s] %s\n", i+1, s.Status, s.Title)
		}
		return nil

	case "/new":
		title := "新会话"
		if len(args) > 0 {
			title = strings.Join(args, " ")
		}
		if err := ag.NewSession(title); err != nil {
			return err
		}
		fmt.Printf("已创建新会话：%s\n", title)
		return nil

	case "/clear":
		if err := ag.NewSession("新会话"); err != nil {
			return err
		}
		fmt.Println("已清空当前上下文并开启新会话")
		return nil

	case "/list":
		sessions := ag.ListSessions()
		if len(sessions) == 0 {
			fmt.Println("暂无会话")
			return nil
		}
		fmt.Println("=== 会话列表 ===")
		for _, s := range sessions {
			current := ""
			if ag.CurrentSession != nil && s.ID == ag.CurrentSession.ID {
				current = " (当前)"
			}
			fmt.Printf("%s%s - %s (%d 条消息)\n", s.ID, current, s.Title, len(s.Messages))
		}
		return nil

	case "/load":
		if len(args) == 0 {
			return fmt.Errorf("用法: /load <session_id>")
		}
		if err := ag.SwitchSession(args[0]); err != nil {
			return err
		}
		fmt.Printf("已切换到会话：%s\n", args[0])
		return nil

	case "/delete":
		if len(args) == 0 {
			return fmt.Errorf("用法: /delete <session_id>")
		}
		if err := ag.DeleteSession(args[0]); err != nil {
			return err
		}
		fmt.Printf("已删除会话：%s\n", args[0])
		return nil

	case "/tools":
		defs := ag.GetToolDefinitions()
		fmt.Printf("=== 已注册工具 (%d) ===\n", len(defs))
		for _, d := range defs {
			fmt.Printf("- %s: %s\n", d.Function.Name, d.Function.Description)
		}
		return nil

	case "/stats":
		m := ag.GetMetrics()
		fmt.Println("=== 运行指标 ===")
		fmt.Printf("LLM 请求: %d (失败 %d) | 平均延迟: %.1f ms | 上下文估算: %d tokens\n",
			m.TotalRequests, m.FailedRequests, m.AvgLatencyMs, ag.EstimateContextTokens())
		fmt.Printf("Token 消耗: prompt=%d completion=%d total=%d\n", m.PromptTokens, m.CompletionTokens, m.TotalTokens)
		for name, st := range m.Tools {
			rate := 100.0
			if st.Calls > 0 {
				rate = float64(st.Success) * 100.0 / float64(st.Calls)
			}
			fmt.Printf("  - %-18s 调用=%d 成功率=%.0f%% 平均耗时=%.1fms\n", name, st.Calls, rate, st.AvgDurationMs)
		}
		return nil

	case "/rag":
		if len(args) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if err := ag.EnableRAGSupport(ctx, strings.Join(args, " ")); err != nil {
				return err
			}
		}
		st := ag.RAGStatus()
		fmt.Printf("RAG 状态: enable=%v dir=%v chunks=%v\n", st["enable"], st["dir"], st["chunks"])
		return nil

	case "/help":
		fmt.Println("内置命令：")
		fmt.Println("  /cd [目录]                - 查看或切换当前工作区目录")
		fmt.Println("  /mode [readonly|ask|auto] - 查看或切换权限模式")
		fmt.Println("  /model [name]             - 查看或切换推理模型")
		fmt.Println("  /undo                     - 撤销最近一次磁盘文件改动")
		fmt.Println("  /rewind [n]               - 回退对话到第 n 轮用户消息之前")
		fmt.Println("  /diff                     - 查看工作区 Git 变更摘要")
		fmt.Println("  /steps                    - 查看当前任务步骤清单")
		fmt.Println("  /tools                    - 查看已注册工具")
		fmt.Println("  /stats                    - 查看 Token 与工具统计")
		fmt.Println("  /rag [目录]               - 查看或重载本地知识库")
		fmt.Println("  /new [标题] | /clear      - 新建或清空会话")
		fmt.Println("  /list | /load | /delete   - 管理持久化会话")
		fmt.Println("  exit                      - 退出程序")
		return nil

	default:
		return fmt.Errorf("未知命令: %s，输入 /help 查看帮助", cmd)
	}
}
