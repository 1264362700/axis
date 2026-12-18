package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"agent/agent"
	"agent/tool"

	"github.com/chzyer/readline"
)

// Bridge 把 Core Agent 暴露为 CLI 可调用的命令与事件订阅，完成 CLI 与 Core 的桥接。
type Bridge struct {
	ag     *agent.Agent
	ver    string
	mu     sync.RWMutex
	Plain  bool
	Glam   bool
}

// New 创建桥接层，订阅 Core 事件总线并把运行状态实时推到终端。
func New(ag *agent.Agent, version string) *Bridge {
	b := &Bridge{ag: ag, ver: version}

	// 订阅 Core 事件：运行态、队列变化都在终端上实时可见。
	ag.Subscribe(func(ev agent.Event) {
		switch ev.Type {
		case agent.EventRunState:
			if st, ok := ev.Data.(agent.RunStatus); ok {
				b.printRunState(st)
			}
		case agent.EventQueue:
			if qs, ok := ev.Data.([]agent.QueuedInput); ok {
				b.printQueue(qs)
			}
		case agent.EventTool:
			if d, ok := ev.Data.(agent.ToolEventData); ok {
				b.printToolEvent(d)
			}
		case agent.EventReasoning:
			if t, ok := ev.Data.(string); ok {
				b.printReasoning(t)
			}
		case agent.EventFailover:
			if d, ok := ev.Data.(agent.FailoverEvent); ok {
				b.printFailover(d)
			}
		}
	})

	return b
}

// newRepl 创建基于 readline 的 REPL 实例。
func newRepl() (*readline.Instance, error) {
	return readline.NewEx(&readline.Config{
		Prompt:            "\x1b[1;32maxis>\x1b[0m ",
		InterruptPrompt:   "^C",
		EOFPrompt:         "bye",
		HistorySearchFold: true,
	})
}

// readlineInterrupt 返回 readline 的中断错误，供 RunREPL 判断使用。
func readlineInterrupt() error {
	return readline.ErrInterrupt
}

// printRunState 把 Core 运行态推到终端。
func (b *Bridge) printRunState(st agent.RunStatus) {
	phase := string(st.Phase)
	if b.Plain {
		fmt.Printf("[run] phase=%s step=%d/%d queue=%d\n", phase, st.Step, st.MaxStep, st.QueueLen)
		return
	}
	fmt.Printf("\x1b[36m[run]\x1b[0m phase=\x1b[33m%s\x1b[0m step=\x1b[33m%d/%d\x1b[0m queue=\x1b[33m%d\x1b[0m\n", phase, st.Step, st.MaxStep, st.QueueLen)
}

// printQueue 把队列变化推到终端。
func (b *Bridge) printQueue(qs []agent.QueuedInput) {
	if len(qs) == 0 {
		return
	}
	if b.Plain {
		fmt.Printf("[queue] %d 条待处理消息\n", len(qs))
		return
	}
	fmt.Printf("\x1b[35m[queue]\x1b[0m %d 条待处理消息:\n", len(qs))
	for _, q := range qs {
		fmt.Printf("  - [%s] %s\n", q.Mode, q.Message)
	}
}

// printToolEvent 把工具执行事件推到终端。
func (b *Bridge) printToolEvent(d agent.ToolEventData) {
	if b.Plain {
		fmt.Printf("[tool] %s phase=%s detail=%s\n", d.Call.Function.Name, d.Phase, d.Detail)
		return
	}
	fmt.Printf("\x1b[32m[tool]\x1b[0m \x1b[1m%s\x1b[0m phase=\x1b[33m%s\x1b[0m detail=%s\n", d.Call.Function.Name, d.Phase, d.Detail)
}

// printReasoning 把推理事件推到终端。
func (b *Bridge) printReasoning(text string) {
	if text == "" {
		return
	}
	if b.Plain {
		fmt.Printf("[reasoning] %s\n", text)
		return
	}
	fmt.Printf("\x1b[90m[reasoning]\x1b[0m %s\n", text)
}

// printFailover 把模型故障转移事件推到终端。
func (b *Bridge) printFailover(d agent.FailoverEvent) {
	if b.Plain {
		fmt.Printf("[failover] %s -> %s reason=%s cooldown=%ds\n", d.FromModel, d.ToModel, d.Reason, d.CooldownSec)
		return
	}
	fmt.Printf("\x1b[31m[failover]\x1b[0m \x1b[1m%s\x1b[0m -> \x1b[1m%s\x1b[0m reason=%s cooldown=%ds\n", d.FromModel, d.ToModel, d.Reason, d.CooldownSec)
}

// RunREPL 运行交互式 REPL，阻塞直到 /exit 或信号。
func (b *Bridge) RunREPL(ctx context.Context) error {
	rl, err := newRepl()
	if err != nil {
		return fmt.Errorf("创建 readline 失败: %w", err)
	}
	defer rl.Close()

	fmt.Printf("axis-cli %s — 工作区: %s （输入 /help 查看命令，/exit 退出）\n", b.ver, b.ag.WorkDir)

	for {
		select {
		case <-ctx.Done():
			fmt.Println("\n收到信号，退出。")
			return nil
		default:
		}

		line, err := rl.Readline()
		if err != nil {
			if err == readlineInterrupt() {
				fmt.Println("\n^C，继续。")
				continue
			}
			if err == io.EOF {
				fmt.Println("bye")
				return nil
			}
			log.Printf("readline 读取失败: %v", err)
			continue
		}

		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		// 命令以 / 开头，否则当作普通消息转发给 Core。
		if strings.HasPrefix(line, "/") {
			if handled, stop := b.handleCommand(ctx, line); handled {
				if stop {
					return nil
				}
				continue
			}
		}

		if err := b.sendMessage(ctx, line); err != nil {
			log.Printf("发送消息失败: %v", err)
		}
	}
}

// sendMessage 把普通消息转发给 Core 的流式聊天入口。
func (b *Bridge) sendMessage(ctx context.Context, text string) error {
	onChunk := func(chunk string) {
		fmt.Print(chunk)
	}
	reply, err := b.ag.RunStreamWithAttachments(ctx, text, nil, onChunk)
	if err != nil {
		if agent.IsInterrupted(err) {
			fmt.Println("\n[中断] 运行已停止。")
			return nil
		}
		return err
	}
	if reply != "" {
		fmt.Print(reply)
	}
	fmt.Println()
	return nil
}

// handleCommand 处理 / 开头的 CLI 命令。handled 表示已处理；stop 表示 REPL 应退出。
func (b *Bridge) handleCommand(ctx context.Context, line string) (handled, stop bool) {
	parts := strings.Fields(line)
	cmd := strings.ToLower(parts[0])
	args := parts[1:]

	switch cmd {
	case "/exit", "/quit":
		return true, true
	case "/help":
		b.printHelp()
		return true, false
	case "/status":
		b.printStatus()
		return true, false
	case "/session":
		b.handleSession(args)
		return true, false
	case "/config":
		b.handleConfig(args)
		return true, false
	case "/monitor":
		b.printMonitor()
		return true, false
	case "/trace":
		b.handleTrace(args)
		return true, false
	case "/summarize":
		if err := b.ag.TrimWithSummary(ctx); err != nil {
			log.Printf("summarize 失败: %v", err)
		} else {
			fmt.Println("[summarize] 上下文已压缩。")
		}
		return true, false
	case "/interrupt":
		ok := b.ag.Interrupt("用户通过 /interrupt 中断")
		fmt.Printf("[interrupt] %v\n", ok)
		return true, false
	case "/pipeline":
		b.handlePipeline(ctx, args)
		return true, false
	case "/whitelist":
		b.handleWhitelist(args)
		return true, false
	case "/mcp":
		b.handleMCP(args)
		return true, false
	case "/multiagent":
		b.handleMultiAgent(args)
		return true, false
	case "/tool":
		b.handleTool(args)
		return true, false
	case "/events":
		b.printEvents()
		return true, false
	case "/model":
		b.handleModel(args)
		return true, false
	case "/cd":
		b.handleCD(args)
		return true, false
	case "/diff":
		b.handleDiff(args)
		return true, false
	case "/ckpt":
		b.handleCheckpoint(args)
		return true, false
	case "/dryrun":
		b.handleDryRun(args)
		return true, false
	case "/plan":
		b.handlePlan(ctx, args)
		return true, false
	case "/ask":
		b.handleAsk(ctx, args)
		return true, false
	case "/skills":
		b.handleSkills(args)
		return true, false
	case "/version":
		fmt.Printf("axis-cli %s\n", b.ver)
		return true, false
	default:
		fmt.Printf("未知命令: %s （输入 /help 查看命令列表）\n", cmd)
		return true, false
	}
}

// printHelp 打印命令帮助。
func (b *Bridge) printHelp() {
	fmt.Println("axis-cli 命令列表：")
	fmt.Println("  /help                显示此帮助")
	fmt.Println("  /exit                退出 CLI")
	fmt.Println("  /status              查看当前运行态与权限模式")
	fmt.Println("  /session <list|new|switch|rename|archive|delete|id>  会话管理")
	fmt.Println("  /config <get|set> [k v]  查看/设置运行配置")
	fmt.Println("  /monitor             查看指标与模型健康")
	fmt.Println("  /trace <list|read|clear>  运行轨迹管理")
	fmt.Println("  /summarize           上下文压缩（软着陆总结）")
	fmt.Println("  /interrupt           中断当前运行")
	fmt.Println("  /pipeline <json>     运行 DAG 质检流水线")
	fmt.Println("  /whitelist <add|list|clear> <scope>  会话白名单管理")
	fmt.Println("  /mcp <enable|close>  MCP 接入管理")
	fmt.Println("  /multiagent <enable|disable>  多智能体开关")
	fmt.Println("  /tool list           工具列表")
	fmt.Println("  /events              查看最近事件订阅状态")
	fmt.Println("  /model <list|add|remove|health>  模型管理与故障转移")
	fmt.Println("  /cd <path>           切换工作区")
	fmt.Println("  /diff <path>         查看工作区差异（通过 git 工具）")
	fmt.Println("  /ckpt <save|restore|list|fork>  检查点时间旅行")
	fmt.Println("  /dryrun <get|set|commit|discard>  预演模式")
	fmt.Println("  /plan <approve|reject> [计划]  计划审批")
	fmt.Println("  /ask submit <问题>   结构化提问")
	fmt.Println("  /skills              技能注册表状态")
	fmt.Println("  /version             版本信息")
	fmt.Println("其余输入作为普通消息转发给 Core 流式聊天。")
}

// printStatus 打印当前运行态与权限模式。
func (b *Bridge) printStatus() {
	st := b.ag.GetRunStatus()
	fmt.Printf("运行态：phase=%s step=%d/%d queue=%d\n", st.Phase, st.Step, st.MaxStep, st.QueueLen)
	if st.LastInterruptReason != "" {
		fmt.Printf("  最后中断原因：%s\n", st.LastInterruptReason)
	}
	fmt.Printf("权限模式：%s\n", b.ag.GetPermissionMode())
	fmt.Printf("白名单工具：%v\n", b.ag.GetSessionAllowed())
	fmt.Printf("工作区：%s\n", b.ag.WorkDir)
	fmt.Printf("会话：%s\n", b.ag.CurrentSessionID())
}

// handleSession 处理会话管理命令。
func (b *Bridge) handleSession(args []string) {
	if len(args) == 0 {
		fmt.Println("用法：/session <list|new|switch|rename|archive|delete|id> [参数...]")
		return
	}
	switch args[0] {
	case "list":
		fmt.Println("会话列表：(由 server 层维护，CLI 当前为单会话模式)")
		fmt.Printf("  当前会话：%s\n", b.ag.CurrentSessionID())
	case "new":
		fmt.Println("[session] 新建会话：需通过 server 层 /api/sessions 创建，CLI 当前为单会话模式。")
	case "switch":
		fmt.Println("[session] 切换会话：需通过 server 层 /api/sessions 切换，CLI 当前为单会话模式。")
	case "rename":
		fmt.Println("[session] 重命名会话：需通过 server 层 /api/sessions 重命名，CLI 当前为单会话模式。")
	case "archive":
		fmt.Println("[session] 归档会话：需通过 server 层 /api/sessions 归档，CLI 当前为单会话模式。")
	case "delete":
		fmt.Println("[session] 删除会话：需通过 server 层 /api/sessions 删除，CLI 当前为单会话模式。")
	case "id":
		fmt.Printf("会话 ID：%s\n", b.ag.CurrentSessionID())
	default:
		fmt.Printf("未知子命令: %s\n", args[0])
	}
}

// handleConfig 处理运行配置命令。
func (b *Bridge) handleConfig(args []string) {
	if len(args) == 0 {
		fmt.Printf("权限模式：%s\n", b.ag.GetPermissionMode())
		fmt.Printf("最大步数：%d\n", b.ag.MaxStep)
		fmt.Printf("最大运行时长：%v\n", b.ag.MaxRunDuration)
		fmt.Printf("Token 预算：%d\n", b.ag.TokenBudget)
		return
	}
	switch args[0] {
	case "get":
		if len(args) < 2 {
			fmt.Println("用法：/config get <key>")
			return
		}
		switch args[1] {
		case "permission":
			fmt.Println(b.ag.GetPermissionMode())
		case "max_step":
			fmt.Println(b.ag.MaxStep)
		case "max_run_duration":
			fmt.Println(b.ag.MaxRunDuration)
		case "token_budget":
			fmt.Println(b.ag.TokenBudget)
		default:
			fmt.Printf("未知配置项: %s\n", args[1])
		}
	case "set":
		if len(args) < 3 {
			fmt.Println("用法：/config set <key> <value>")
			return
		}
		switch args[1] {
		case "permission":
			if err := b.ag.SetPermissionMode(args[2]); err != nil {
				log.Printf("设置权限模式失败: %v", err)
			} else {
				fmt.Printf("权限模式已设为：%s\n", args[2])
			}
		case "max_step":
			v, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil {
				log.Printf("解析 max_step 失败: %v", err)
				return
			}
			b.ag.MaxStep = v
			fmt.Printf("max_step 已设为：%d\n", v)
		case "max_run_duration":
			d, err := time.ParseDuration(args[2])
			if err != nil {
				log.Printf("解析 max_run_duration 失败: %v", err)
				return
			}
			b.ag.MaxRunDuration = d
			fmt.Printf("max_run_duration 已设为：%v\n", d)
		case "token_budget":
			v, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil {
				log.Printf("解析 token_budget 失败: %v", err)
				return
			}
			b.ag.TokenBudget = v
			fmt.Printf("token_budget 已设为：%d\n", v)
		default:
			fmt.Printf("未知配置项: %s\n", args[1])
		}
	default:
		fmt.Printf("未知子命令: %s\n", args[0])
	}
}

// printMonitor 打印指标与模型健康。
func (b *Bridge) printMonitor() {
	m := b.ag.GetMetrics()
	fmt.Printf("指标：总请求=%d 失败=%d 提示词=%d 完成=%d 总计=%d 缓存命中率=%.2f%% 最后延迟=%dms 平均延迟=%.1fms\n",
		m.TotalRequests, m.FailedRequests, m.PromptTokens, m.CompletionTokens, m.TotalTokens,
		m.CacheHitRate*100, m.LastLatencyMs, m.AvgLatencyMs)
	if len(m.Tools) > 0 {
		fmt.Println("工具统计：")
		for name, st := range m.Tools {
			fmt.Printf("  %-20s 调用=%d 成功=%d 失败=%d 平均耗时=%.1fms\n", name, st.Calls, st.Success, st.Failures, st.AvgDurationMs)
		}
	}
	health := b.ag.GetModelHealth()
	if len(health) > 0 {
		fmt.Println("模型健康：")
		for _, h := range health {
			fmt.Printf("  %-20s 健康=%v 熔断=%v\n", h.Model, !h.CircuitOpen, h.CircuitOpen)
		}
	}
}

// handleTrace 处理运行轨迹命令。
func (b *Bridge) handleTrace(args []string) {
	if len(args) == 0 {
		fmt.Println("用法：/trace <list|read|clear> [参数...]")
		return
	}
	switch args[0] {
	case "list":
		limit := 20
		if len(args) > 1 {
			if v, err := strconv.Atoi(args[1]); err == nil {
				limit = v
			}
		}
		traces, err := b.ag.ListRecentTraces(limit)
		if err != nil {
			log.Printf("列出轨迹失败: %v", err)
			return
		}
		for _, t := range traces {
			fmt.Println(t)
		}
	case "read":
		if len(args) < 2 {
			fmt.Println("用法：/trace read <runID>")
			return
		}
		events, err := b.ag.ReadTrace(args[1])
		if err != nil {
			log.Printf("读取轨迹失败: %v", err)
			return
		}
		for _, e := range events {
			fmt.Printf("%s [%s] %s\n", e.Timestamp.Format("15:04:05"), e.Type, e.Detail)
		}
	case "clear":
		fmt.Println("[trace] 清空轨迹：由 Core 内部管理，CLI 当前不暴露清空接口。")
	default:
		fmt.Printf("未知子命令: %s\n", args[0])
	}
}

// handlePipeline 运行 DAG 质检流水线。
func (b *Bridge) handlePipeline(ctx context.Context, args []string) {
	if len(args) == 0 {
		fmt.Println("用法：/pipeline <json> —— JSON 为 PipelineNode 数组")
		return
	}
	var nodes []agent.PipelineNode
	if err := json.Unmarshal([]byte(args[0]), &nodes); err != nil {
		log.Printf("解析 pipeline JSON 失败: %v", err)
		return
	}
	result, err := b.ag.RunPipeline(ctx, nodes)
	if err != nil {
		log.Printf("流水线执行失败: %v", err)
		return
	}
	data, _ := json.MarshalIndent(result, "", "  ")
	fmt.Println(string(data))
}

// handleWhitelist 处理会话白名单命令。
func (b *Bridge) handleWhitelist(args []string) {
	if len(args) == 0 {
		fmt.Println("用法：/whitelist <add|list|clear> [scope]")
		return
	}
	switch args[0] {
	case "add":
		if len(args) < 2 {
			fmt.Println("用法：/whitelist add <scope>")
			return
		}
		b.ag.AllowScopeForSession(args[1])
		fmt.Printf("白名单已加入：%s\n", args[1])
	case "list":
		fmt.Printf("白名单：%v\n", b.ag.GetSessionAllowed())
	case "clear":
		b.ag.ClearSessionAllowed()
		fmt.Println("白名单已清空。")
	default:
		fmt.Printf("未知子命令: %s\n", args[0])
	}
}

// handleMCP 处理 MCP 接入管理命令。
func (b *Bridge) handleMCP(args []string) {
	if len(args) == 0 {
		fmt.Println("用法：/mcp <enable|close> [command] [args...]")
		return
	}
	switch args[0] {
	case "enable":
		if len(args) < 2 {
			fmt.Println("用法：/mcp enable <command> [args...]")
			return
		}
		if err := b.ag.EnableMCP(args[1], args[2:]...); err != nil {
			log.Printf("启用 MCP 失败: %v", err)
		} else {
			fmt.Printf("MCP 已接入：%s\n", args[1])
		}
	case "close":
		if err := b.ag.Close(); err != nil {
			log.Printf("关闭 Agent 失败: %v", err)
		} else {
			fmt.Println("[mcp] Agent 已关闭，MCP 连接已断开。")
		}
	default:
		fmt.Printf("未知子命令: %s\n", args[0])
	}
}

// handleMultiAgent 处理多智能体开关命令。
func (b *Bridge) handleMultiAgent(args []string) {
	if len(args) == 0 {
		fmt.Println("用法：/multiagent <enable|disable>")
		return
	}
	switch args[0] {
	case "enable":
		if err := b.ag.EnableMultiAgent(); err != nil {
			log.Printf("启用多智能体失败: %v", err)
		} else {
			fmt.Println("[multiagent] 已启用。")
		}
	case "disable":
		fmt.Println("[multiagent] 禁用：Core 当前不暴露禁用接口，重启生效。")
	default:
		fmt.Printf("未知子命令: %s\n", args[0])
	}
}

// handleTool 处理工具列表命令。
func (b *Bridge) handleTool(args []string) {
	if len(args) == 0 {
		fmt.Println("用法：/tool list")
		return
	}
	switch args[0] {
	case "list":
		defs := b.ag.GetAllToolDefinitions()
		for _, d := range defs {
			fmt.Printf("  %-30s %s\n", d.Function.Name, d.Function.Description)
		}
	default:
		fmt.Printf("未知子命令: %s\n", args[0])
	}
}

// printEvents 打印最近事件订阅状态。
func (b *Bridge) printEvents() {
	fmt.Printf("事件订阅：已订阅 Core 事件总线（run_state / queue / tool / reasoning / failover）\n")
}

// handleModel 处理模型管理与故障转移命令。
func (b *Bridge) handleModel(args []string) {
	if len(args) == 0 {
		fmt.Println("用法：/model <list|add|remove|health> [参数...]")
		return
	}
	switch args[0] {
	case "list":
		for _, m := range b.ag.GetModels() {
			fmt.Println(m)
		}
	case "add":
		if len(args) < 3 {
			fmt.Println("用法：/model add <name> <base_url> [api_key]")
			return
		}
		ep := agent.ModelEndpoint{Model: args[1], BaseURL: args[2]}
		if len(args) > 3 {
			ep.APIKey = args[3]
		}
		if err := b.ag.AddModel(ep); err != nil {
			log.Printf("添加模型失败: %v", err)
		} else {
			fmt.Printf("模型已添加：%s -> %s\n", args[1], args[2])
		}
	case "remove":
		if len(args) < 2 {
			fmt.Println("用法：/model remove <name>")
			return
		}
		if b.ag.RemoveModel(args[1]) {
			fmt.Printf("模型已移除：%s\n", args[1])
		} else {
			fmt.Printf("模型不存在或为当前使用模型：%s\n", args[1])
		}
	case "health":
		for _, h := range b.ag.GetModelHealth() {
			fmt.Printf("  %-20s 健康=%v 熔断=%v\n", h.Model, !h.CircuitOpen, h.CircuitOpen)
		}
	default:
		fmt.Printf("未知子命令: %s\n", args[0])
	}
}

// handleCD 处理工作区切换命令。
func (b *Bridge) handleCD(args []string) {
	if len(args) < 1 {
		fmt.Println("用法：/cd <path>")
		return
	}
	abs, err := b.ag.ChangeWorkDir(args[0])
	if err != nil {
		log.Printf("切换工作区失败: %v", err)
		return
	}
	fmt.Printf("工作区已切换：%s\n", abs)
}

// handleDiff 处理工作区差异命令。
func (b *Bridge) handleDiff(args []string) {
	if len(args) < 1 {
		fmt.Println("用法：/diff <path>")
		return
	}
	fmt.Printf("[diff] %s —— 差异查询需通过 server 层 /api/fs/diff 或桌面端工作空间面板查看，CLI 当前不暴露独立差异执行入口。\n", args[0])
}

// handleCheckpoint 处理检查点命令。
func (b *Bridge) handleCheckpoint(args []string) {
	if len(args) == 0 {
		fmt.Println("用法：/ckpt <save|restore|list|fork> [参数...]")
		return
	}
	switch args[0] {
	case "save":
		if len(args) < 2 {
			fmt.Println("用法：/ckpt save <label>")
			return
		}
		cp := b.ag.SaveCheckpoint(args[1])
		fmt.Printf("检查点已保存：id=%s label=%s turn=%d tokens=%d\n", cp.ID, cp.Label, cp.TurnCount, cp.TokensUsed)
	case "restore":
		if len(args) < 2 {
			fmt.Println("用法：/ckpt restore <id>")
			return
		}
		cp, err := b.ag.RestoreCheckpoint(args[1])
		if err != nil {
			log.Printf("恢复检查点失败: %v", err)
			return
		}
		fmt.Printf("检查点已恢复：id=%s label=%s\n", cp.ID, cp.Label)
	case "list":
		cps := b.ag.ListCheckpoints()
		for _, c := range cps {
			fmt.Printf("  %s %s (turn=%d tokens=%d)\n", c.ID, c.Label, c.TurnCount, c.TokensUsed)
		}
	case "fork":
		if len(args) < 2 {
			fmt.Println("用法：/ckpt fork <new_title> [from_id]")
			return
		}
		fromID := ""
		if len(args) > 2 {
			fromID = args[2]
		}
		newID, err := b.ag.ForkFromCheckpoint(fromID, args[1])
		if err != nil {
			log.Printf("分叉检查点失败: %v", err)
			return
		}
		fmt.Printf("检查点已分叉：new_id=%s\n", newID)
	default:
		fmt.Printf("未知子命令: %s\n", args[0])
	}
}

// handleDryRun 处理预演模式命令。
func (b *Bridge) handleDryRun(args []string) {
	if len(args) == 0 {
		fmt.Println("用法：/dryrun <get|set|list|commit|discard> [参数...]")
		return
	}
	switch args[0] {
	case "get":
		fmt.Printf("预演模式：%v\n", b.ag.IsDryRun())
	case "set":
		if len(args) < 2 {
			fmt.Println("用法：/dryrun set <on|off>")
			return
		}
		on := args[1] == "on"
		b.ag.SetDryRun(on)
		fmt.Printf("预演模式已设为：%v\n", on)
	case "list":
		staged := b.ag.DryRun.List()
		for _, a := range staged {
			fmt.Printf("  %s %-30s %s\n", a.ID, a.Tool, a.Summary)
		}
	case "commit":
		taken := b.ag.DryRun.TakeAll()
		fmt.Printf("[dryrun] 提交 %d 个暂存操作。\n", len(taken))
	case "discard":
		n := b.ag.DryRun.Discard()
		fmt.Printf("[dryrun] 丢弃 %d 个暂存操作。\n", n)
	default:
		fmt.Printf("未知子命令: %s\n", args[0])
	}
}

// handlePlan 处理计划审批命令。
func (b *Bridge) handlePlan(ctx context.Context, args []string) {
	if len(args) == 0 {
		fmt.Println("用法：/plan <approve|reject> [计划内容]")
		return
	}
	switch args[0] {
	case "approve":
		plan := strings.Join(args[1:], " ")
		if b.ag.OnPlanApprovalWithContext != nil {
			approved, feedback := b.ag.OnPlanApprovalWithContext(ctx, plan)
			if approved {
				fmt.Printf("[plan] 计划已批准：%s\n", feedback)
			} else {
				fmt.Printf("[plan] 计划被拒绝：%s\n", feedback)
			}
		} else {
			fmt.Println("[plan] 计划审批回调未设置。")
		}
	case "reject":
		plan := strings.Join(args[1:], " ")
		if b.ag.OnPlanApprovalWithContext != nil {
			approved, feedback := b.ag.OnPlanApprovalWithContext(ctx, plan)
			if !approved {
				fmt.Printf("[plan] 计划已拒绝：%s\n", feedback)
			} else {
				fmt.Printf("[plan] 计划已批准：%s\n", feedback)
			}
		} else {
			fmt.Println("[plan] 计划审批回调未设置。")
		}
	default:
		fmt.Printf("未知子命令: %s\n", args[0])
	}
}

// handleAsk 处理问答提交命令。
func (b *Bridge) handleAsk(ctx context.Context, args []string) {
	if len(args) == 0 {
		fmt.Println("用法：/ask submit <问题>")
		return
	}
	switch args[0] {
	case "submit":
		question := strings.Join(args[1:], " ")
		if question == "" {
			fmt.Println("用法：/ask submit <问题>")
			return
		}
		if b.ag.OnAskUserWithContext != nil {
			req := agent.AskUserRequest{
				Questions: []agent.UserQuestion{{Question: question}},
			}
			resp, err := b.ag.OnAskUserWithContext(ctx, req)
			if err != nil {
				log.Printf("问答提交失败: %v", err)
				return
			}
			data, _ := json.Marshal(resp)
			fmt.Printf("[ask] 回答：%s\n", string(data))
		} else {
			fmt.Println("[ask] 问答回调未设置。")
		}
	default:
		fmt.Printf("未知子命令: %s\n", args[0])
	}
}

// handleSkills 处理技能注册表状态命令。
func (b *Bridge) handleSkills(args []string) {
	if len(args) == 0 {
		n := b.ag.EnableSkills()
		fmt.Printf("技能注册表：已启用 %d 个技能\n", n)
		return
	}
	fmt.Printf("未知子命令: %s\n", args[0])
}

// StartHTTPServer 启动统一 HTTP+SSE 服务，与桌面端/Web 共用同一套前端与能力。
func (b *Bridge) StartHTTPServer(ctx context.Context, port int) error {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return fmt.Errorf("监听端口失败: %w", err)
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port
	fmt.Printf("[http] 统一 HTTP+SSE 服务监听：http://127.0.0.1:%d\n", actualPort)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/chat/stream", b.handleChatStream)
	mux.HandleFunc("/api/confirm", b.handleConfirm)
	mux.HandleFunc("/api/tools", b.handleTools)
	mux.HandleFunc("/api/models", b.handleModels)
	mux.HandleFunc("/api/monitor", b.handleMonitorHTTP)
	mux.HandleFunc("/api/session", b.handleSessionHTTP)
	mux.HandleFunc("/api/status", b.handleStatusHTTP)

	srv := &http.Server{Handler: mux}
	go func() {
		<-ctx.Done()
		ctxShutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctxShutdown)
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("HTTP 服务异常退出: %v", err)
		}
	}()
	return nil
}

func (b *Bridge) handleChatStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	var req struct {
		Message     string       `json:"message"`
		Attachments []agent.Attachment `json:"attachments,omitempty"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, _ := w.(http.Flusher)
	onChunk := func(chunk string) {
		fmt.Fprintf(w, "data: %s\n\n", chunk)
		if flusher != nil {
			flusher.Flush()
		}
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	_, err = b.ag.RunStreamWithAttachments(ctx, req.Message, req.Attachments, onChunk)
	if err != nil {
		fmt.Fprintf(w, "event: error\ndata: %s\n\n", err.Error())
		if flusher != nil {
			flusher.Flush()
		}
		return
	}
	fmt.Fprintf(w, "event: done\ndata: {}\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func (b *Bridge) handleConfirm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ConfirmID string `json:"confirm_id"`
		Approved  bool   `json:"approved"`
		Reason    string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"ok": true, "confirm_id": req.ConfirmID, "approved": req.Approved})
}

func (b *Bridge) handleTools(w http.ResponseWriter, r *http.Request) {
	defs := b.ag.GetAllToolDefinitions()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(defs)
}

func (b *Bridge) handleModels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(b.ag.GetModels())
}

func (b *Bridge) handleMonitorHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(b.ag.GetMetrics())
}

func (b *Bridge) handleSessionHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"session": b.ag.CurrentSessionID(), "work_dir": b.ag.WorkDir})
}

func (b *Bridge) handleStatusHTTP(w http.ResponseWriter, r *http.Request) {
	st := b.ag.GetRunStatus()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(st)
}

// Compile-time interface check.
var _ = tool.Tool(nil)
