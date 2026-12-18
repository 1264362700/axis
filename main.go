package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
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
	outputFormatFlag := flag.String("output-format", "text", "单次模式输出格式: text | json")
	flag.Parse()

	log.SetLevel(log.WarnLevel)
	log.SetTimeFormat(time.Kitchen)

	ag, err := bootstrap.NewAgent(context.Background(), bootstrap.CLIOptions())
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
			return false, "非交互模式默认拒绝高风险操作（请加 -mode auto，注意 L2 极高危操作仍需交互确认）"
		}
		dec := ag.EvaluateToolRisk(call)
		printMu.Lock()
		defer printMu.Unlock()
		if inReasoning {
			fmt.Print("\033[0m\n")
			inReasoning = false
		}
		if dec.Tier == agent2.RiskL2Critical || !dec.AllowSessionTrust {
			fmt.Printf("\n\033[31m[L2 极高危·不可记住] %s (%s)\n参数: %s\n[y] 允许本次 / [N] 拒绝: \033[0m",
				call.Function.Name, dec.Reason, call.Function.Arguments)
		} else {
			fmt.Printf("\n\033[33m[L1 风险审批] %s (%s)\n参数: %s\n[y] 允许本次 / [a] 本会话记住此类操作 / [N] 拒绝: \033[0m",
				call.Function.Name, dec.Reason, call.Function.Arguments)
		}
		ans, _ := stdinReader.ReadString('\n')
		ans = strings.TrimSpace(strings.ToLower(ans))
		switch ans {
		case "y", "yes":
			return true, ""
		case "a", "always":
			if dec.AllowSessionTrust {
				if dec.ScopeKey != "" {
					ag.AllowScopeForSession(dec.ScopeKey)
				} else {
					ag.AllowToolForSession(call.Function.Name)
				}
				return true, ""
			}
			return false, "L2 极高危操作禁止记住，请重新输入 y 单次允许"
		default:
			return false, "用户在终端拒绝执行"
		}
	}

	if *promptFlag == "" {
		ag.OnAskUserWithContext = func(ctx context.Context, req agent2.AskUserRequest) (agent2.AskUserResponse, error) {
			printMu.Lock()
			defer printMu.Unlock()
			if inReasoning {
				fmt.Print("\033[0m\n")
				inReasoning = false
			}
			answers := make(map[string]string, len(req.Questions))
			for idx, q := range req.Questions {
				if ctx.Err() != nil {
					return agent2.AskUserResponse{}, ctx.Err()
				}
				modeLabel := "单选"
				hint := "请输入编号或自定义内容，回车默认第 1 项"
				if q.MultiSelect {
					modeLabel = "多选"
					hint = "可输入多个编号(逗号/空格分隔)或自定义内容，回车默认第 1 项"
				}
				fmt.Printf("\n\033[36m[需要确认 %d/%d · %s]\033[0m %s\n", idx+1, len(req.Questions), modeLabel, q.Question)
				for i, opt := range q.Options {
					fmt.Printf("  %d) %s\n", i+1, opt)
				}
				fmt.Printf("\033[90m(%s)\033[0m > ", hint)
				line, _ := stdinReader.ReadString('\n')
				if ctx.Err() != nil {
					return agent2.AskUserResponse{}, ctx.Err()
				}
				answers[q.Question] = parseCLIAskAnswer(line, q)
			}
			return agent2.AskUserResponse{Answers: answers}, nil
		}

		ag.OnPlanApprovalWithContext = func(ctx context.Context, plan string) (bool, string) {
			printMu.Lock()
			defer printMu.Unlock()
			if inReasoning {
				fmt.Print("\033[0m\n")
				inReasoning = false
			}
			fmt.Printf("\n\033[36m[规划审批]\033[0m\n%s\n", plan)
			fmt.Print("\033[33m[y] 批准并执行 / [N] 拒绝（或直接输入修改意见）: \033[0m")
			line, _ := stdinReader.ReadString('\n')
			if ctx.Err() != nil {
				return false, "运行已中断"
			}
			raw := strings.TrimSpace(line)
			lower := strings.ToLower(raw)
			switch lower {
			case "y", "yes":
				return true, ""
			case "", "n", "no":
				return false, "用户在终端拒绝了当前计划"
			default:
				return false, raw
			}
		}
	}

	runTurn := func(input string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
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

	isHeadlessJSON := strings.EqualFold(strings.TrimSpace(*outputFormatFlag), "json") && (strings.TrimSpace(*promptFlag) != "")
	if isHeadlessJSON {
		ag.OnReasoningChunk = nil
		ag.OnStepsUpdate = nil
		ag.OnToolEvent = nil
	}

	// 检测管道 stdin（如 git diff | go run . -p "总结改动"）
	pipedInput := readPipedStdin()
	singlePrompt := strings.TrimSpace(*promptFlag)
	if pipedInput != "" || singlePrompt != "" {
		combined := singlePrompt
		if pipedInput != "" {
			if combined == "" {
				combined = "请分析以下标准输入内容：\n\n" + pipedInput
			} else {
				combined = combined + "\n\n【标准输入内容】\n" + pipedInput
			}
		}
		if strings.EqualFold(strings.TrimSpace(*outputFormatFlag), "json") {
			ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
			defer cancel()
			out, runErr := ag.Run(ctx, combined)
			payload := map[string]interface{}{
				"ok":      runErr == nil,
				"output":  out,
				"mode":    ag.GetPermissionMode(),
				"metrics": ag.GetMetrics(),
			}
			if runErr != nil {
				payload["error"] = runErr.Error()
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(payload)
			if runErr != nil {
				os.Exit(1)
			}
			return
		}
		if err := runTurn(combined); err != nil {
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

func readPipedStdin() string {
	info, err := os.Stdin.Stat()
	if err != nil {
		return ""
	}
	if (info.Mode() & os.ModeCharDevice) != 0 {
		return "" // 交互式终端
	}
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 64*1024))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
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

	case "/audit":
		limit := 10
		if len(args) > 0 {
			if n, err := strconv.Atoi(args[0]); err == nil && n > 0 {
				limit = n
			}
		}
		entries, err := ag.ReadRecentAudits(limit)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			fmt.Println("暂无安全审计记录")
			return nil
		}
		fmt.Printf("=== 最近 %d 条安全审计 ===\n", len(entries))
		for _, e := range entries {
			fmt.Printf("[%s] %-11s %-10s %-14s %s\n",
				e.Timestamp.Format("15:04:05"), e.Tier, e.Decision, e.Tool, e.Reason)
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

	case "/health":
		health := ag.GetModelHealth()
		if len(health) == 0 {
			fmt.Println("暂无模型健康数据（未配置模型或未启用故障转移）")
			return nil
		}
		fmt.Println("=== 模型健康与熔断状态 ===")
		for _, h := range health {
			state := "HEALTHY"
			if h.CircuitOpen {
				state = fmt.Sprintf("OPEN (until %s)", h.CooldownUntil.Format("15:04:05"))
			}
			fmt.Printf("- %-28s ok=%d fail=%d avg=%.0fms [%s]\n",
				h.Model, h.Successes, h.Failures, h.AvgLatencyMs, state)
		}
		return nil

	case "/lessons":
		if ag.ExperienceStore == nil {
			return fmt.Errorf("经验记忆功能未启用")
		}
		if len(args) == 0 {
			items := ag.ExperienceStore.List("")
			if len(items) == 0 {
				fmt.Println("暂无历史经验记忆")
				return nil
			}
			fmt.Printf("=== 跨会话经验记忆 (%d) ===\n", len(items))
			for _, it := range items {
				fmt.Printf("- [%s] (%s/%s hits=%d) %s\n", it.ID, it.Scope, it.Category, it.Hits, it.Lesson)
			}
			return nil
		}
		switch args[0] {
		case "add":
			if len(args) < 2 {
				return fmt.Errorf("用法: /lessons add <经验内容>")
			}
			saved, err := ag.ExperienceStore.Remember(agent2.Experience{
				Lesson:   strings.Join(args[1:], " "),
				Category: "fact",
			})
			if err != nil {
				return err
			}
			fmt.Printf("已记住经验 [%s]: %s\n", saved.ID, saved.Lesson)
		case "del", "rm":
			if len(args) < 2 {
				return fmt.Errorf("用法: /lessons del <id>")
			}
			if !ag.ExperienceStore.Forget(args[1]) {
				return fmt.Errorf("未找到经验 ID: %s", args[1])
			}
			fmt.Printf("已删除经验: %s\n", args[1])
		default:
			matched := ag.ExperienceStore.Recall(strings.Join(args, " "), 5)
			if len(matched) == 0 {
				fmt.Println("未找到匹配的历史经验")
				return nil
			}
			for _, it := range matched {
				fmt.Printf("- [%s] (%s/%s) %s\n", it.ID, it.Scope, it.Category, it.Lesson)
			}
		}
		return nil

	case "/checkpoint":
		label := strings.Join(args, " ")
		cp := ag.SaveCheckpoint(label)
		fmt.Printf("已保存检查点: %s (%s, turns=%d, msgs=%d)\n", cp.ID, cp.Label, cp.TurnCount, cp.MessageCount)
		return nil

	case "/checkpoints":
		cps := ag.ListCheckpoints()
		if len(cps) == 0 {
			fmt.Println("当前会话暂无检查点")
			return nil
		}
		fmt.Printf("=== 时间旅行检查点 (%d) ===\n", len(cps))
		for _, cp := range cps {
			fmt.Printf("- %s [%s] turns=%d msgs=%d (%s)\n",
				cp.ID, cp.Label, cp.TurnCount, cp.MessageCount, cp.CreatedAt.Format("15:04:05"))
		}
		return nil

	case "/restore":
		if len(args) == 0 {
			return fmt.Errorf("用法: /restore <checkpoint_id>")
		}
		cp, err := ag.RestoreCheckpoint(args[0])
		if err != nil {
			return err
		}
		fmt.Printf("已回退到检查点 %s (%s)，原状态已自动备份为 auto:before-restore\n", cp.ID, cp.Label)
		return nil

	case "/fork":
		if len(args) == 0 {
			return fmt.Errorf("用法: /fork <checkpoint_id> [新会话标题]")
		}
		title := ""
		if len(args) > 1 {
			title = strings.Join(args[1:], " ")
		}
		newID, err := ag.ForkFromCheckpoint(args[0], title)
		if err != nil {
			return err
		}
		fmt.Printf("已从检查点 %s 分叉并切换到新会话: %s\n", args[0], newID)
		return nil

	case "/cache":
		if len(args) > 0 && args[0] == "clear" {
			if ag.ToolCache != nil {
				ag.ToolCache.InvalidateAll("cli")
			}
			fmt.Println("已清空只读工具缓存")
			return nil
		}
		st := ag.ToolCacheStats()
		fmt.Printf("只读工具缓存: entries=%d hits=%d misses=%d invalidations=%d\n",
			st.Entries, st.Hits, st.Misses, st.Invalidations)
		return nil

	case "/dryrun":
		if len(args) == 0 {
			fmt.Printf("预演沙箱模式: %v (待提交暂存=%d)\n", ag.IsDryRun(), len(ag.ListStaged()))
			return nil
		}
		switch strings.ToLower(args[0]) {
		case "on", "true", "1":
			ag.SetDryRun(true)
			fmt.Println("已开启预演沙箱模式（写操作与命令将被暂存而不落盘）")
		case "off", "false", "0":
			ag.SetDryRun(false)
			fmt.Println("已关闭预演沙箱模式")
		default:
			return fmt.Errorf("用法: /dryrun [on|off]")
		}
		return nil

	case "/staged":
		staged := ag.ListStaged()
		if len(staged) == 0 {
			fmt.Println("当前暂存队列为空")
			return nil
		}
		fmt.Printf("=== 待提交暂存变更 (%d) ===\n", len(staged))
		for _, s := range staged {
			fmt.Printf("- %s [%s] %s\n", s.ID, s.Tier, s.Summary)
		}
		return nil

	case "/commit":
		results, err := ag.CommitStaged(context.Background())
		if err != nil {
			return err
		}
		if len(results) == 0 {
			fmt.Println("当前无待提交的暂存变更")
			return nil
		}
		for _, r := range results {
			if r.Error != "" {
				fmt.Printf("[FAIL] %s (%s): %s\n", r.ID, r.Summary, r.Error)
			} else {
				fmt.Printf("[OK]   %s (%s)\n", r.ID, r.Summary)
			}
		}
		return nil

	case "/discard":
		n := ag.DiscardStaged()
		fmt.Printf("已丢弃 %d 条暂存变更\n", n)
		return nil

	case "/help":
		fmt.Println("内置命令：")
		fmt.Println("  /cd [目录]                - 查看或切换当前工作区目录")
		fmt.Println("  /mode [readonly|ask|auto] - 查看或切换权限模式")
		fmt.Println("  /model [name]             - 查看或切换推理模型")
		fmt.Println("  /health                   - 查看多模型健康度与熔断状态")
		fmt.Println("  /lessons [add|del|关键词] - 管理或检索跨会话经验记忆")
		fmt.Println("  /checkpoint [标签]        - 保存当前执行检查点")
		fmt.Println("  /checkpoints              - 列出时间旅行检查点")
		fmt.Println("  /restore <id>             - 回退到指定检查点")
		fmt.Println("  /fork <id> [标题]         - 从检查点分叉出新会话")
		fmt.Println("  /cache [clear]            - 查看或清空只读工具缓存")
		fmt.Println("  /dryrun [on|off]          - 开关预演沙箱（暂存写操作）")
		fmt.Println("  /staged | /commit | /discard - 查看、提交或丢弃暂存变更")
		fmt.Println("  /undo                     - 撤销最近一次磁盘文件改动")
		fmt.Println("  /rewind [n]               - 回退对话到第 n 轮用户消息之前")
		fmt.Println("  /diff                     - 查看工作区 Git 变更摘要")
		fmt.Println("  /steps                    - 查看当前任务步骤清单")
		fmt.Println("  /audit [n]                - 查看最近 n 条安全审计日志")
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

// parseCLIAskAnswer 解析终端用户输入为结构化回答，支持单选/多选序号（1-based）及自定义文本。
func parseCLIAskAnswer(input string, q agent2.UserQuestion) string {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		if len(q.Options) > 0 {
			return q.Options[0]
		}
		return "已跳过"
	}

	if q.MultiSelect {
		parts := strings.FieldsFunc(trimmed, func(r rune) bool {
			return r == ',' || r == '，' || r == '、' || r == ' ' || r == '\t'
		})
		seen := make(map[string]bool, len(parts))
		picked := make([]string, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			val := p
			if idx, err := strconv.Atoi(p); err == nil && idx >= 1 && idx <= len(q.Options) {
				val = q.Options[idx-1]
			}
			if !seen[val] {
				seen[val] = true
				picked = append(picked, val)
			}
		}
		if len(picked) > 0 {
			return strings.Join(picked, "、")
		}
	}

	if idx, err := strconv.Atoi(trimmed); err == nil && idx >= 1 && idx <= len(q.Options) {
		return q.Options[idx-1]
	}
	return trimmed
}
