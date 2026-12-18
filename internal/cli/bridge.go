package cli

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"agent/agent"
	"agent/internal/server"
	"agent/tool"

	"github.com/chzyer/readline"
)

// Bridge 把 Core Agent 暴露为 CLI 可调用的命令与事件订阅，完成 CLI 与 Core 的桥接。
type Bridge struct {
	ag                 *agent.Agent
	ver                string
	mu                 sync.RWMutex
	printMu            sync.Mutex
	inReasoning        bool
	in                 *bufio.Reader
	out                io.Writer
	pendingAttachments []agent.Attachment
	Plain              bool
	Glam               bool
	NonInteractive     bool
}

// New 创建桥接层，订阅 Core 事件总线并把运行状态实时推到终端。
func New(ag *agent.Agent, version string) *Bridge {
	return NewWithIO(ag, version, os.Stdin, os.Stdout)
}

// NewWithIO 创建带自定义输入输出流的桥接层，便于测试与嵌入式调用。
func NewWithIO(ag *agent.Agent, version string, r io.Reader, w io.Writer) *Bridge {
	if r == nil {
		r = os.Stdin
	}
	if w == nil {
		w = os.Stdout
	}
	b := &Bridge{
		ag:  ag,
		ver: version,
		in:  bufio.NewReader(r),
		out: w,
	}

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

// MountInteractiveHooks 挂载终端交互式审批、结构化提问与规划审批回调。
// 非交互模式下仅保留默认拒绝高风险钩子，不挂载 OnAskUserWithContext（沿用 Core 文本提问降级）。
func (b *Bridge) MountInteractiveHooks() {
	b.ag.OnToolConfirmWithContext = func(ctx context.Context, call agent.ToolCall) (bool, string) {
		if b.NonInteractive {
			return false, "非交互模式默认拒绝高风险操作（请使用 -mode auto，注意 L2 极高危操作仍需交互确认）"
		}
		if ctx.Err() != nil {
			return false, "运行已中断"
		}
		dec := b.ag.EvaluateToolRisk(call)
		b.printMu.Lock()
		defer b.printMu.Unlock()
		b.resetReasoningLocked()
		mode := b.ag.GetPermissionMode()
		if dec.Tier == agent.RiskL2Critical || !dec.AllowSessionTrust {
			fmt.Fprintf(b.out, "\n[L2 极高危·不可记住] %s (%s)\n参数: %s\n[y] 允许本次 / [N] 拒绝: ",
				call.Function.Name, dec.Reason, call.Function.Arguments)
		} else if mode == agent.PermissionFast && !b.ag.IsFastL1Granted() {
			fmt.Fprintf(b.out, "\n[L1 风险审批·快速模式] %s (%s)\n参数: %s\n[y] 允许本次 / [f] 放行本会话全部非高危 / [a] 记住此类 / [N] 拒绝: ",
				call.Function.Name, dec.Reason, call.Function.Arguments)
		} else {
			fmt.Fprintf(b.out, "\n[L1 风险审批] %s (%s)\n参数: %s\n[y] 允许本次 / [a] 本会话记住此类操作 / [N] 拒绝: ",
				call.Function.Name, dec.Reason, call.Function.Arguments)
		}
		line, _ := b.in.ReadString('\n')
		if ctx.Err() != nil {
			return false, "运行已中断"
		}
		ans := strings.TrimSpace(strings.ToLower(line))
		switch ans {
		case "y", "yes":
			return true, ""
		case "f", "fast":
			if dec.Tier == agent.RiskL1Elevated && mode == agent.PermissionFast {
				b.ag.GrantFastL1ForSession()
				return true, ""
			}
			return false, "当前非快速模式或属于 L2 极高危操作"
		case "a", "always":
			if dec.AllowSessionTrust {
				if dec.ScopeKey != "" {
					b.ag.AllowScopeForSession(dec.ScopeKey)
				} else {
					b.ag.AllowToolForSession(call.Function.Name)
				}
				return true, ""
			}
			return false, "L2 极高危操作禁止记住，请重新输入 y 单次允许"
		default:
			return false, "用户在终端拒绝执行"
		}
	}

	if b.NonInteractive {
		return
	}

	b.ag.OnAskUserWithContext = func(ctx context.Context, req agent.AskUserRequest) (agent.AskUserResponse, error) {
		b.printMu.Lock()
		defer b.printMu.Unlock()
		b.resetReasoningLocked()
		answers := make(map[string]string, len(req.Questions))
		for idx, q := range req.Questions {
			if ctx.Err() != nil {
				return agent.AskUserResponse{}, ctx.Err()
			}
			modeLabel := "单选"
			hint := "请输入编号或自定义内容，回车默认第 1 项"
			if q.MultiSelect {
				modeLabel = "多选"
				hint = "可输入多个编号(逗号/空格分隔)或自定义内容，回车默认第 1 项"
			}
			fmt.Fprintf(b.out, "\n[需要确认 %d/%d · %s] %s\n", idx+1, len(req.Questions), modeLabel, q.Question)
			for i, opt := range q.Options {
				fmt.Fprintf(b.out, "  %d) %s\n", i+1, opt)
			}
			fmt.Fprintf(b.out, "(%s) > ", hint)
			line, _ := b.in.ReadString('\n')
			if ctx.Err() != nil {
				return agent.AskUserResponse{}, ctx.Err()
			}
			answers[q.Question] = ParseAskAnswer(line, q)
		}
		return agent.AskUserResponse{Answers: answers}, nil
	}

	b.ag.OnPlanApprovalWithContext = func(ctx context.Context, plan string) (bool, string) {
		b.printMu.Lock()
		defer b.printMu.Unlock()
		b.resetReasoningLocked()
		fmt.Fprintf(b.out, "\n[规划审批]\n%s\n", plan)
		fmt.Fprint(b.out, "[y] 批准并执行 / [N] 拒绝（或直接输入修改意见）: ")
		line, _ := b.in.ReadString('\n')
		if ctx.Err() != nil {
			return false, "运行已中断"
		}
		raw := strings.TrimSpace(line)
		switch strings.ToLower(raw) {
		case "y", "yes":
			return true, ""
		case "", "n", "no":
			return false, "用户在终端拒绝了当前计划"
		default:
			return false, raw
		}
	}
}

// ParseAskAnswer 解析终端用户输入为结构化回答，支持单选/多选序号（1-based）及自定义文本。
func ParseAskAnswer(input string, q agent.UserQuestion) string {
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

func (b *Bridge) resetReasoningLocked() {
	if b.inReasoning {
		fmt.Fprint(b.out, "\033[0m\n")
		b.inReasoning = false
	}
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
	b.printMu.Lock()
	defer b.printMu.Unlock()
	phase := string(st.Phase)
	if b.Plain {
		fmt.Fprintf(b.out, "[run] phase=%s step=%d/%d queue=%d\n", phase, st.Step, st.MaxStep, st.QueueLen)
		return
	}
	fmt.Fprintf(b.out, "\x1b[36m[run]\x1b[0m phase=\x1b[33m%s\x1b[0m step=\x1b[33m%d/%d\x1b[0m queue=\x1b[33m%d\x1b[0m\n", phase, st.Step, st.MaxStep, st.QueueLen)
}

// printQueue 把队列变化推到终端。
func (b *Bridge) printQueue(qs []agent.QueuedInput) {
	b.printMu.Lock()
	defer b.printMu.Unlock()
	if len(qs) == 0 {
		return
	}
	if b.Plain {
		fmt.Fprintf(b.out, "[queue] pending=%d\n", len(qs))
		return
	}
	fmt.Fprintf(b.out, "\x1b[34m[queue]\x1b[0m pending=\x1b[33m%d\x1b[0m\n", len(qs))
}

// printToolEvent 把工具执行事件推到终端。
func (b *Bridge) printToolEvent(d agent.ToolEventData) {
	b.printMu.Lock()
	defer b.printMu.Unlock()
	b.resetReasoningLocked()
	if b.Plain {
		fmt.Fprintf(b.out, "[tool:%s] %s %s\n", d.Phase, d.Call.Function.Name, d.Detail)
		return
	}
	fmt.Fprintf(b.out, "\x1b[35m[tool:%s]\x1b[0m \x1b[1m%s\x1b[0m %s\n", d.Phase, d.Call.Function.Name, d.Detail)
}

// printReasoning 把思考流推到终端。
func (b *Bridge) printReasoning(t string) {
	b.printMu.Lock()
	defer b.printMu.Unlock()
	if b.Plain {
		fmt.Fprint(b.out, t)
		return
	}
	if !b.inReasoning {
		fmt.Fprint(b.out, "\x1b[90m")
		b.inReasoning = true
	}
	fmt.Fprint(b.out, t)
}

// printFailover 把模型容灾切流推到终端。
func (b *Bridge) printFailover(d agent.FailoverEvent) {
	b.printMu.Lock()
	defer b.printMu.Unlock()
	b.resetReasoningLocked()
	if b.Plain {
		fmt.Fprintf(b.out, "[failover] %s -> %s reason=%s cooldown=%ds\n", d.FromModel, d.ToModel, d.Reason, d.CooldownSec)
		return
	}
	fmt.Fprintf(b.out, "\x1b[31m[failover]\x1b[0m \x1b[1m%s\x1b[0m -> \x1b[1m%s\x1b[0m reason=%s cooldown=%ds\n", d.FromModel, d.ToModel, d.Reason, d.CooldownSec)
}

// RunREPL 运行交互式 REPL，阻塞直到 /exit 或信号。
func (b *Bridge) RunREPL(ctx context.Context) error {
	rl, err := newRepl()
	if err != nil {
		return fmt.Errorf("创建 readline 失败: %w", err)
	}
	defer rl.Close()

	fmt.Fprintf(b.out, "axis-cli %s — 工作区: %s （输入 /help 查看命令，/exit 退出）\n", b.ver, b.ag.WorkDir)

	for {
		select {
		case <-ctx.Done():
			fmt.Fprintln(b.out, "\n收到信号，退出。")
			return nil
		default:
		}

		line, err := rl.Readline()
		if err != nil {
			if err == readlineInterrupt() {
				fmt.Fprintln(b.out, "\n^C，继续。")
				continue
			}
			if err == io.EOF {
				fmt.Fprintln(b.out, "bye")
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

		if err := b.SendMessage(ctx, line); err != nil {
			log.Printf("发送消息失败: %v", err)
		}
	}
}

// SendMessage 把普通消息转发给 Core 的流式聊天入口（避免重复打印 chunk 与最终汇总文本）。
func (b *Bridge) SendMessage(ctx context.Context, text string) error {
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	gotChunk := false
	onChunk := func(chunk string) {
		if chunk == "" {
			return
		}
		b.printMu.Lock()
		b.resetReasoningLocked()
		gotChunk = true
		fmt.Fprint(b.out, chunk)
		b.printMu.Unlock()
	}
	b.mu.Lock()
	atts := b.pendingAttachments
	b.pendingAttachments = nil
	b.mu.Unlock()

	reply, err := b.ag.RunStreamWithAttachments(runCtx, text, atts, onChunk)
	b.printMu.Lock()
	b.resetReasoningLocked()
	b.printMu.Unlock()
	if err != nil {
		if agent.IsInterrupted(err) {
			fmt.Fprintln(b.out, "\n[中断] 运行已停止。")
			return nil
		}
		return err
	}
	if !gotChunk && reply != "" {
		fmt.Fprint(b.out, reply)
	}
	fmt.Fprintln(b.out)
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
			fmt.Fprintf(b.out, "summarize 失败: %v\n", err)
		} else {
			fmt.Fprintln(b.out, "[summarize] 上下文已压缩。")
		}
		return true, false
	case "/interrupt":
		ok := b.ag.Interrupt("用户通过 /interrupt 中断")
		fmt.Fprintf(b.out, "[interrupt] %v\n", ok)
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
		b.handleDiff(ctx, args)
		return true, false
	case "/ckpt":
		b.handleCheckpoint(args)
		return true, false
	case "/dryrun":
		b.handleDryRun(ctx, args)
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
	case "/mode":
		b.handleMode(args)
		return true, false
	case "/lessons":
		b.handleLessons(args)
		return true, false
	case "/rag":
		b.handleRAG(ctx, args)
		return true, false
	case "/cache":
		b.handleCache(args)
		return true, false
	case "/undo":
		b.handleUndo()
		return true, false
	case "/rewind":
		b.handleRewind(args)
		return true, false
	case "/audit":
		b.handleAudit(args)
		return true, false
	case "/steps":
		b.handleSteps()
		return true, false
	case "/tasks":
		b.handleTasks(args)
		return true, false
	case "/prompt":
		b.handlePrompt(args)
		return true, false
	case "/attach":
		b.handleAttach(args)
		return true, false
	case "/queue":
		b.handleQueue(args)
		return true, false
	case "/version":
		fmt.Fprintf(b.out, "axis-cli %s\n", b.ver)
		return true, false
	default:
		fmt.Fprintf(b.out, "未知命令: %s （输入 /help 查看命令列表）\n", cmd)
		return true, false
	}
}

// printHelp 打印命令帮助。
func (b *Bridge) printHelp() {
	fmt.Fprintln(b.out, "axis-cli 命令列表：")
	fmt.Fprintln(b.out, "  /help                显示此帮助")
	fmt.Fprintln(b.out, "  /exit                退出 CLI")
	fmt.Fprintln(b.out, "  /status              查看当前运行态与权限模式")
	fmt.Fprintln(b.out, "  /mode [readonly|ask|fast|auto]  查看或切换权限模式")
	fmt.Fprintln(b.out, "  /session <list|new|switch|rename|delete|id>  会话管理")
	fmt.Fprintln(b.out, "  /config <get|set> [k v]  查看/设置运行配置")
	fmt.Fprintln(b.out, "  /prompt [get|set <内容>] 查看/设置 System Prompt")
	fmt.Fprintln(b.out, "  /monitor             查看指标与模型健康")
	fmt.Fprintln(b.out, "  /trace <list|read>   运行轨迹管理")
	fmt.Fprintln(b.out, "  /audit [n]           查看安全审计日志")
	fmt.Fprintln(b.out, "  /steps               查看当前任务步骤清单")
	fmt.Fprintln(b.out, "  /tasks [list|status <id>|kill <id>]  后台任务管理")
	fmt.Fprintln(b.out, "  /lessons [add|del|关键词]  跨会话经验记忆管理")
	fmt.Fprintln(b.out, "  /rag [dir]           查看或重载本地知识库")
	fmt.Fprintln(b.out, "  /cache [clear]       查看或清空只读工具缓存")
	fmt.Fprintln(b.out, "  /summarize           上下文压缩（软着陆总结）")
	fmt.Fprintln(b.out, "  /rewind [n]          回退对话到第 n 轮之前")
	fmt.Fprintln(b.out, "  /undo                撤销最近一次磁盘文件改动")
	fmt.Fprintln(b.out, "  /interrupt           中断当前运行")
	fmt.Fprintln(b.out, "  /queue [list|add <msg>|clear]  插队队列管理")
	fmt.Fprintln(b.out, "  /attach [<path>|list|clear]    附加图片/文件附件")
	fmt.Fprintln(b.out, "  /pipeline <json>     运行 DAG 质检流水线")
	fmt.Fprintln(b.out, "  /whitelist <add|list|clear> <scope>  会话白名单管理")
	fmt.Fprintln(b.out, "  /mcp <enable|close>  MCP 接入管理")
	fmt.Fprintln(b.out, "  /multiagent <enable> 多智能体开关")
	fmt.Fprintln(b.out, "  /tool list           工具列表")
	fmt.Fprintln(b.out, "  /events              查看最近事件订阅状态")
	fmt.Fprintln(b.out, "  /model <list|use|add|remove|remote|fetch|sync|store|health>  模型管理与持久化")
	fmt.Fprintln(b.out, "  /cd <path>           切换工作区")
	fmt.Fprintln(b.out, "  /diff [path]         查看工作区 Git 差异")
	fmt.Fprintln(b.out, "  /ckpt <save|restore|list|fork>  检查点时间旅行")
	fmt.Fprintln(b.out, "  /dryrun <get|set|list|commit|discard>  预演模式")
	fmt.Fprintln(b.out, "  /plan <on|off|status|submit> [计划]  规划模式管理")
	fmt.Fprintln(b.out, "  /ask submit <问题>   结构化提问测试")
	fmt.Fprintln(b.out, "  /skills              技能注册表状态")
	fmt.Fprintln(b.out, "  /version             版本信息")
	fmt.Fprintln(b.out, "其余输入作为普通消息转发给 Core 流式聊天。")
}

// printStatus 打印当前运行态与权限模式。
func (b *Bridge) printStatus() {
	st := b.ag.GetRunStatus()
	fmt.Fprintf(b.out, "运行态：phase=%s step=%d/%d queue=%d\n", st.Phase, st.Step, st.MaxStep, st.QueueLen)
	if st.LastInterruptReason != "" {
		fmt.Fprintf(b.out, "  最后中断原因：%s\n", st.LastInterruptReason)
	}
	fmt.Fprintf(b.out, "权限模式：%s (runMode=%s)\n", b.ag.GetPermissionMode(), b.ag.GetRunMode())
	fmt.Fprintf(b.out, "白名单工具：%v\n", b.ag.GetSessionAllowed())
	fmt.Fprintf(b.out, "工作区：%s\n", b.ag.WorkDir)
	fmt.Fprintf(b.out, "会话：%s\n", b.ag.CurrentSessionID())
}

// handleSession 处理会话管理命令（直连 Core 会话 API）。
func (b *Bridge) handleSession(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(b.out, "用法：/session <list|new|switch|rename|delete|id> [参数...]")
		return
	}
	switch args[0] {
	case "list":
		sessions := b.ag.ListSessions()
		if len(sessions) == 0 {
			fmt.Fprintln(b.out, "暂无持久化会话（未启用 Memory 或尚无会话）。")
			return
		}
		cur := b.ag.CurrentSessionID()
		for _, s := range sessions {
			mark := " "
			if s.ID == cur {
				mark = "*"
			}
			fmt.Fprintf(b.out, "%s %-20s %-24s msgs=%d (%s)\n", mark, s.ID, s.Title, len(s.Messages), s.UpdatedAt.Format("01-02 15:04"))
		}
	case "new":
		title := strings.TrimSpace(strings.Join(args[1:], " "))
		if err := b.ag.NewSession(title); err != nil {
			fmt.Fprintf(b.out, "[session] 新建失败: %v\n", err)
			return
		}
		fmt.Fprintf(b.out, "[session] 已新建并切换至：%s\n", b.ag.CurrentSessionID())
	case "switch":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/session switch <id>")
			return
		}
		if err := b.ag.SwitchSession(args[1]); err != nil {
			fmt.Fprintf(b.out, "[session] 切换失败: %v\n", err)
			return
		}
		fmt.Fprintf(b.out, "[session] 已切换至：%s\n", b.ag.CurrentSessionID())
	case "rename":
		if len(args) < 3 {
			fmt.Fprintln(b.out, "用法：/session rename <id> <new_title>")
			return
		}
		if !b.ag.EnableMemory || b.ag.MemoryStore == nil {
			fmt.Fprintln(b.out, "[session] 记忆功能未启用，无法重命名。")
			return
		}
		title := strings.Join(strings.Fields(strings.TrimSpace(strings.Join(args[2:], " "))), " ")
		if title == "" {
			fmt.Fprintln(b.out, "[session] 会话标题不能为空。")
			return
		}
		if runes := []rune(title); len(runes) > 60 {
			title = string(runes[:60])
		}
		se, ok := b.ag.MemoryStore.Get(args[1])
		if !ok {
			fmt.Fprintf(b.out, "[session] 会话不存在：%s\n", args[1])
			return
		}
		se.Title = title
		if err := b.ag.MemoryStore.Save(se); err != nil {
			fmt.Fprintf(b.out, "[session] 重命名失败: %v\n", err)
			return
		}
		fmt.Fprintf(b.out, "[session] 已重命名 %s -> %s\n", se.ID, title)
	case "delete":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/session delete <id>")
			return
		}
		if err := b.ag.DeleteSession(args[1]); err != nil {
			fmt.Fprintf(b.out, "[session] 删除失败: %v\n", err)
			return
		}
		fmt.Fprintf(b.out, "[session] 已删除：%s（当前会话：%s）\n", args[1], b.ag.CurrentSessionID())
	case "id":
		fmt.Fprintf(b.out, "会话 ID：%s\n", b.ag.CurrentSessionID())
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

// handleConfig 处理运行配置命令。
func (b *Bridge) handleConfig(args []string) {
	if len(args) == 0 {
		fmt.Fprintf(b.out, "权限模式：%s\n", b.ag.GetPermissionMode())
		fmt.Fprintf(b.out, "最大步数：%d\n", b.ag.MaxStep)
		fmt.Fprintf(b.out, "最大运行时长：%v\n", b.ag.MaxRunDuration)
		fmt.Fprintf(b.out, "Token 预算：%d\n", b.ag.TokenBudget)
		return
	}
	switch args[0] {
	case "get":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/config get <key>")
			return
		}
		switch args[1] {
		case "permission":
			fmt.Fprintln(b.out, b.ag.GetPermissionMode())
		case "max_step":
			fmt.Fprintln(b.out, b.ag.MaxStep)
		case "max_run_duration":
			fmt.Fprintln(b.out, b.ag.MaxRunDuration)
		case "token_budget":
			fmt.Fprintln(b.out, b.ag.TokenBudget)
		default:
			fmt.Fprintf(b.out, "未知配置项: %s\n", args[1])
		}
	case "set":
		if len(args) < 3 {
			fmt.Fprintln(b.out, "用法：/config set <key> <value>")
			return
		}
		switch args[1] {
		case "permission":
			if err := b.ag.SetPermissionMode(args[2]); err != nil {
				fmt.Fprintf(b.out, "设置权限模式失败: %v\n", err)
			} else {
				fmt.Fprintf(b.out, "权限模式已设为：%s\n", args[2])
			}
		case "max_step":
			v, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil {
				fmt.Fprintf(b.out, "解析 max_step 失败: %v\n", err)
				return
			}
			b.ag.MaxStep = v
			fmt.Fprintf(b.out, "max_step 已设为：%d\n", v)
		case "max_run_duration":
			d, err := time.ParseDuration(args[2])
			if err != nil {
				fmt.Fprintf(b.out, "解析 max_run_duration 失败: %v\n", err)
				return
			}
			b.ag.MaxRunDuration = d
			fmt.Fprintf(b.out, "max_run_duration 已设为：%v\n", d)
		case "token_budget":
			v, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil {
				fmt.Fprintf(b.out, "解析 token_budget 失败: %v\n", err)
				return
			}
			b.ag.TokenBudget = v
			fmt.Fprintf(b.out, "token_budget 已设为：%d\n", v)
		default:
			fmt.Fprintf(b.out, "未知配置项: %s\n", args[1])
		}
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

// printMonitor 打印指标与模型健康。
func (b *Bridge) printMonitor() {
	m := b.ag.GetMetrics()
	fmt.Fprintf(b.out, "指标：总请求=%d 失败=%d 提示词=%d 完成=%d 总计=%d 缓存命中率=%.2f%% 最后延迟=%dms 平均延迟=%.1fms\n",
		m.TotalRequests, m.FailedRequests, m.PromptTokens, m.CompletionTokens, m.TotalTokens,
		m.CacheHitRate*100, m.LastLatencyMs, m.AvgLatencyMs)
	if len(m.Tools) > 0 {
		fmt.Fprintln(b.out, "工具统计：")
		for name, st := range m.Tools {
			fmt.Fprintf(b.out, "  %-20s 调用=%d 成功=%d 失败=%d 平均耗时=%.1fms\n", name, st.Calls, st.Success, st.Failures, st.AvgDurationMs)
		}
	}
	health := b.ag.GetModelHealth()
	if len(health) > 0 {
		fmt.Fprintln(b.out, "模型健康：")
		for _, h := range health {
			fmt.Fprintf(b.out, "  %-20s 健康=%v 熔断=%v\n", h.Model, !h.CircuitOpen, h.CircuitOpen)
		}
	}
}

// handleTrace 处理运行轨迹命令。
func (b *Bridge) handleTrace(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(b.out, "用法：/trace <list|read|clear> [参数...]")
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
			fmt.Fprintf(b.out, "列出轨迹失败: %v\n", err)
			return
		}
		for _, t := range traces {
			fmt.Fprintln(b.out, t)
		}
	case "read":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/trace read <runID>")
			return
		}
		events, err := b.ag.ReadTrace(args[1])
		if err != nil {
			fmt.Fprintf(b.out, "读取轨迹失败: %v\n", err)
			return
		}
		for _, e := range events {
			fmt.Fprintf(b.out, "%s [%s] %s\n", e.Timestamp.Format("15:04:05"), e.Type, e.Detail)
		}
	case "clear":
		fmt.Fprintln(b.out, "[trace] 清空轨迹：由 Core 内部管理，CLI 当前不暴露清空接口。")
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

// handlePipeline 运行 DAG 质检流水线。
func (b *Bridge) handlePipeline(ctx context.Context, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(b.out, "用法：/pipeline <json> —— JSON 为 PipelineNode 数组")
		return
	}
	var nodes []agent.PipelineNode
	if err := json.Unmarshal([]byte(strings.Join(args, " ")), &nodes); err != nil {
		fmt.Fprintf(b.out, "解析 pipeline JSON 失败: %v\n", err)
		return
	}
	result, err := b.ag.RunPipeline(ctx, nodes)
	if err != nil {
		fmt.Fprintf(b.out, "流水线执行失败: %v\n", err)
		return
	}
	data, _ := json.MarshalIndent(result, "", "  ")
	fmt.Fprintln(b.out, string(data))
}

// handleWhitelist 处理会话白名单命令。
func (b *Bridge) handleWhitelist(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(b.out, "用法：/whitelist <add|list|clear> [scope]")
		return
	}
	switch args[0] {
	case "add":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/whitelist add <scope>")
			return
		}
		b.ag.AllowScopeForSession(args[1])
		fmt.Fprintf(b.out, "白名单已加入：%s\n", args[1])
	case "list":
		fmt.Fprintf(b.out, "白名单：%v\n", b.ag.GetSessionAllowed())
	case "clear":
		b.ag.ClearSessionAllowed()
		fmt.Fprintln(b.out, "白名单已清空。")
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

// handleMCP 处理 MCP 接入管理命令。
func (b *Bridge) handleMCP(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(b.out, "用法：/mcp <enable|close> [command] [args...]")
		return
	}
	switch args[0] {
	case "enable":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/mcp enable <command> [args...]")
			return
		}
		if err := b.ag.EnableMCP(args[1], args[2:]...); err != nil {
			fmt.Fprintf(b.out, "启用 MCP 失败: %v\n", err)
		} else {
			fmt.Fprintf(b.out, "MCP 已接入：%s\n", args[1])
		}
	case "close":
		if err := b.ag.Close(); err != nil {
			fmt.Fprintf(b.out, "关闭 Agent 失败: %v\n", err)
		} else {
			fmt.Fprintln(b.out, "[mcp] Agent 已关闭，MCP 连接已断开。")
		}
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

// handleMultiAgent 处理多智能体开关命令。
func (b *Bridge) handleMultiAgent(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(b.out, "用法：/multiagent <enable|disable>")
		return
	}
	switch args[0] {
	case "enable":
		if err := b.ag.EnableMultiAgent(); err != nil {
			fmt.Fprintf(b.out, "启用多智能体失败: %v\n", err)
		} else {
			fmt.Fprintln(b.out, "[multiagent] 已启用。")
		}
	case "disable":
		fmt.Fprintln(b.out, "[multiagent] 禁用：Core 当前不暴露禁用接口，重启生效。")
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

// handleTool 处理工具列表命令。
func (b *Bridge) handleTool(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(b.out, "用法：/tool list")
		return
	}
	switch args[0] {
	case "list":
		defs := b.ag.GetAllToolDefinitions()
		for _, d := range defs {
			fmt.Fprintf(b.out, "  %-30s %s\n", d.Function.Name, d.Function.Description)
		}
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

// printEvents 打印最近事件订阅状态。
func (b *Bridge) printEvents() {
	fmt.Fprintln(b.out, "事件订阅：已订阅 Core 事件总线（run_state / queue / tool / reasoning / failover）")
}

// handleModel 处理模型管理与故障转移命令。
func (b *Bridge) handleModel(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(b.out, "用法：/model <list|use|add|remove|sync|health> [参数...]")
		return
	}
	switch args[0] {
	case "list":
		for _, m := range b.ag.GetModels() {
			mark := " "
			if m == b.ag.Model {
				mark = "*"
			}
			fmt.Fprintf(b.out, "%s %s\n", mark, m)
		}
	case "use":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/model use <name>")
			return
		}
		if err := b.ag.SetModel(args[1]); err != nil {
			fmt.Fprintf(b.out, "切换模型失败: %v\n", err)
		} else {
			fmt.Fprintf(b.out, "当前模型已切换为：%s\n", b.ag.Model)
		}
	case "add":
		if len(args) < 3 {
			fmt.Fprintln(b.out, "用法：/model add <name> <base_url> [api_key]")
			return
		}
		ep := agent.ModelEndpoint{Model: args[1], BaseURL: args[2]}
		if len(args) > 3 {
			ep.APIKey = args[3]
		}
		if err := b.ag.AddModel(ep); err != nil {
			fmt.Fprintf(b.out, "添加模型失败: %v\n", err)
		} else {
			fmt.Fprintf(b.out, "模型已添加：%s -> %s\n", args[1], args[2])
		}
	case "remove":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/model remove <name>")
			return
		}
		if b.ag.RemoveModel(args[1]) {
			fmt.Fprintf(b.out, "模型已移除：%s\n", args[1])
		} else {
			fmt.Fprintf(b.out, "模型不存在或为当前使用模型：%s\n", args[1])
		}
	case "remote":
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		models, err := b.ag.FetchRemoteModels(ctx)
		if err != nil {
			fmt.Fprintf(b.out, "拉取远端模型失败: %v\n", err)
			return
		}
		fmt.Fprintf(b.out, "远端可用模型 (%d):\n", len(models))
		for _, m := range models {
			fmt.Fprintf(b.out, "  %s\n", m)
		}
	case "fetch":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/model fetch <base_url> [api_key]")
			return
		}
		apiKey := ""
		if len(args) > 2 {
			apiKey = args[2]
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		models, err := b.ag.FetchRemoteModelsFrom(ctx, args[1], apiKey)
		if err != nil {
			fmt.Fprintf(b.out, "拉取指定端点模型失败: %v\n", err)
			return
		}
		fmt.Fprintf(b.out, "端点 %s 可用模型 (%d):\n", args[1], len(models))
		for _, m := range models {
			fmt.Fprintf(b.out, "  %s\n", m)
		}
	case "store":
		if err := b.ag.EnableModelStore(""); err != nil {
			fmt.Fprintf(b.out, "启用模型持久化失败: %v\n", err)
			return
		}
		fmt.Fprintln(b.out, "模型持久化已启用（~/.goagent/models.json）。")
	case "sync":
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		models, err := b.ag.SyncRemoteModels(ctx)
		if err != nil {
			fmt.Fprintf(b.out, "同步远端模型失败: %v\n", err)
			return
		}
		fmt.Fprintf(b.out, "远端模型已同步，共 %d 个可用模型。\n", len(models))
	case "health":
		for _, h := range b.ag.GetModelHealth() {
			fmt.Fprintf(b.out, "  %-20s 健康=%v 熔断=%v\n", h.Model, !h.CircuitOpen, h.CircuitOpen)
		}
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

// handleCD 处理工作区切换命令。
func (b *Bridge) handleCD(args []string) {
	if len(args) < 1 {
		fmt.Fprintln(b.out, "用法：/cd <path>")
		return
	}
	abs, err := b.ag.ChangeWorkDir(args[0])
	if err != nil {
		fmt.Fprintf(b.out, "切换工作区失败: %v\n", err)
		return
	}
	fmt.Fprintf(b.out, "工作区已切换：%s\n", abs)
}

// handleDiff 查看当前工作区 Git 变更。
func (b *Bridge) handleDiff(ctx context.Context, args []string) {
	gitArgs := []string{"diff", "--stat"}
	if len(args) > 0 {
		gitArgs = append([]string{"diff", "--"}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", gitArgs...)
	cmd.Dir = b.ag.WorkDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		fmt.Fprintf(b.out, "[diff] 执行失败: %v\n%s\n", err, strings.TrimSpace(string(out)))
		return
	}
	text := strings.TrimSpace(string(out))
	if text == "" {
		fmt.Fprintln(b.out, "[diff] 工作区无变更。")
		return
	}
	fmt.Fprintln(b.out, text)
}

// handleCheckpoint 处理检查点命令。
func (b *Bridge) handleCheckpoint(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(b.out, "用法：/ckpt <save|restore|list|fork> [参数...]")
		return
	}
	switch args[0] {
	case "save":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/ckpt save <label>")
			return
		}
		cp := b.ag.SaveCheckpoint(args[1])
		fmt.Fprintf(b.out, "检查点已保存：id=%s label=%s turn=%d tokens=%d\n", cp.ID, cp.Label, cp.TurnCount, cp.TokensUsed)
	case "restore":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/ckpt restore <id>")
			return
		}
		cp, err := b.ag.RestoreCheckpoint(args[1])
		if err != nil {
			fmt.Fprintf(b.out, "恢复检查点失败: %v\n", err)
			return
		}
		fmt.Fprintf(b.out, "检查点已恢复：id=%s label=%s\n", cp.ID, cp.Label)
	case "list":
		cps := b.ag.ListCheckpoints()
		for _, c := range cps {
			fmt.Fprintf(b.out, "  %s %s (turn=%d tokens=%d)\n", c.ID, c.Label, c.TurnCount, c.TokensUsed)
		}
	case "fork":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/ckpt fork <from_id> [new_title]")
			return
		}
		fromID := args[1]
		title := ""
		if len(args) > 2 {
			title = strings.Join(args[2:], " ")
		}
		newID, err := b.ag.ForkFromCheckpoint(fromID, title)
		if err != nil {
			fmt.Fprintf(b.out, "分叉检查点失败: %v\n", err)
			return
		}
		fmt.Fprintf(b.out, "检查点已分叉：new_id=%s\n", newID)
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

// handleDryRun 处理预演模式命令（直连 Core DryRun 管理器）。
func (b *Bridge) handleDryRun(ctx context.Context, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(b.out, "用法：/dryrun <get|set|list|commit|discard> [参数...]")
		return
	}
	switch args[0] {
	case "get":
		fmt.Fprintf(b.out, "预演模式：%v\n", b.ag.IsDryRun())
	case "set":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/dryrun set <on|off>")
			return
		}
		on := args[1] == "on"
		b.ag.SetDryRun(on)
		fmt.Fprintf(b.out, "预演模式已设为：%v\n", on)
	case "list":
		staged := b.ag.ListStaged()
		if len(staged) == 0 {
			fmt.Fprintln(b.out, "[dryrun] 暂存队列为空。")
			return
		}
		for _, a := range staged {
			fmt.Fprintf(b.out, "  %s %-30s %s\n", a.ID, a.Tool, a.Summary)
		}
	case "commit":
		results, err := b.ag.CommitStaged(ctx)
		if err != nil {
			fmt.Fprintf(b.out, "[dryrun] 提交失败: %v\n", err)
			return
		}
		fmt.Fprintf(b.out, "[dryrun] 已提交 %d 个暂存操作。\n", len(results))
		for _, r := range results {
			if r.Error != "" {
				fmt.Fprintf(b.out, "  %s %s err=%s\n", r.ID, r.Tool, r.Error)
			} else {
				fmt.Fprintf(b.out, "  %s %s ok\n", r.ID, r.Tool)
			}
		}
	case "discard":
		n := b.ag.DiscardStaged()
		fmt.Fprintf(b.out, "[dryrun] 丢弃 %d 个暂存操作。\n", n)
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

// handlePlan 处理规划模式控制命令（直连 Core RunMode / ExitPlanMode）。
func (b *Bridge) handlePlan(ctx context.Context, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(b.out, "用法：/plan <on|off|status|submit> [计划内容]")
		return
	}
	switch args[0] {
	case "on", "enter":
		b.ag.EnterPlanMode()
		fmt.Fprintln(b.out, "[plan] 已进入只读规划模式（Plan Mode）。")
	case "off", "exit":
		if err := b.ag.SetRunMode(agent.ModeExecute); err != nil {
			fmt.Fprintf(b.out, "[plan] 退出失败: %v\n", err)
			return
		}
		fmt.Fprintln(b.out, "[plan] 已切换为执行模式（Execute Mode）。")
	case "status":
		fmt.Fprintf(b.out, "[plan] 当前运行模式：%s\n", b.ag.GetRunMode())
		if b.ag.LastPlan != "" {
			fmt.Fprintf(b.out, "最近计划：\n%s\n", b.ag.LastPlan)
		}
	case "submit":
		plan := strings.TrimSpace(strings.Join(args[1:], " "))
		if plan == "" {
			plan = b.ag.LastPlan
		}
		if plan == "" {
			fmt.Fprintln(b.out, "用法：/plan submit <计划内容>")
			return
		}
		approved, msg := b.ag.ExitPlanMode(ctx, plan)
		fmt.Fprintf(b.out, "[plan] approved=%v msg=%s\n", approved, msg)
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

// handleAsk 处理问答测试命令。
func (b *Bridge) handleAsk(ctx context.Context, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(b.out, "用法：/ask submit <问题>")
		return
	}
	switch args[0] {
	case "submit":
		question := strings.Join(args[1:], " ")
		if question == "" {
			fmt.Fprintln(b.out, "用法：/ask submit <问题>")
			return
		}
		if b.ag.OnAskUserWithContext != nil {
			req := agent.AskUserRequest{
				Questions: []agent.UserQuestion{{Question: question}},
			}
			resp, err := b.ag.OnAskUserWithContext(ctx, req)
			if err != nil {
				fmt.Fprintf(b.out, "问答提交失败: %v\n", err)
				return
			}
			data, _ := json.Marshal(resp)
			fmt.Fprintf(b.out, "[ask] 回答：%s\n", string(data))
		} else {
			fmt.Fprintln(b.out, "[ask] 问答回调未设置（非交互模式已禁用）。")
		}
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

// handleSkills 处理技能注册表状态命令。
func (b *Bridge) handleSkills(args []string) {
	if len(args) == 0 {
		n := b.ag.EnableSkills()
		fmt.Fprintf(b.out, "技能注册表：已启用 %d 个技能\n", n)
		return
	}
	fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
}

func (b *Bridge) handleMode(args []string) {
	if len(args) == 0 {
		fmt.Fprintf(b.out, "当前权限模式：%s (runMode=%s)\n", b.ag.GetPermissionMode(), b.ag.GetRunMode())
		return
	}
	if err := b.ag.SetPermissionMode(args[0]); err != nil {
		fmt.Fprintf(b.out, "[mode] 切换失败: %v\n", err)
		return
	}
	fmt.Fprintf(b.out, "[mode] 权限模式已切换为：%s\n", b.ag.GetPermissionMode())
}

func (b *Bridge) handleLessons(args []string) {
	if b.ag.ExperienceStore == nil {
		fmt.Fprintln(b.out, "[lessons] 经验记忆功能未启用。")
		return
	}
	if len(args) == 0 {
		items := b.ag.ExperienceStore.List("")
		if len(items) == 0 {
			fmt.Fprintln(b.out, "[lessons] 暂无历史经验记忆。")
			return
		}
		fmt.Fprintf(b.out, "=== 跨会话经验记忆 (%d) ===\n", len(items))
		for _, it := range items {
			fmt.Fprintf(b.out, "- [%s] (%s/%s hits=%d) %s\n", it.ID, it.Scope, it.Category, it.Hits, it.Lesson)
		}
		return
	}
	switch args[0] {
	case "add":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/lessons add <经验内容>")
			return
		}
		saved, err := b.ag.ExperienceStore.Remember(agent.Experience{
			Lesson:   strings.Join(args[1:], " "),
			Category: "fact",
		})
		if err != nil {
			fmt.Fprintf(b.out, "[lessons] 保存失败: %v\n", err)
			return
		}
		fmt.Fprintf(b.out, "[lessons] 已记住经验 [%s]: %s\n", saved.ID, saved.Lesson)
	case "del", "rm":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/lessons del <id>")
			return
		}
		if !b.ag.ExperienceStore.Forget(args[1]) {
			fmt.Fprintf(b.out, "[lessons] 未找到经验 ID: %s\n", args[1])
			return
		}
		fmt.Fprintf(b.out, "[lessons] 已删除经验: %s\n", args[1])
	default:
		matched := b.ag.ExperienceStore.Recall(strings.Join(args, " "), 5)
		if len(matched) == 0 {
			fmt.Fprintln(b.out, "[lessons] 未找到匹配的历史经验。")
			return
		}
		for _, it := range matched {
			fmt.Fprintf(b.out, "- [%s] (%s/%s) %s\n", it.ID, it.Scope, it.Category, it.Lesson)
		}
	}
}

func (b *Bridge) handleRAG(ctx context.Context, args []string) {
	if len(args) > 0 {
		ragCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		if err := b.ag.EnableRAGSupport(ragCtx, strings.Join(args, " ")); err != nil {
			fmt.Fprintf(b.out, "[rag] 加载知识库失败: %v\n", err)
			return
		}
	}
	st := b.ag.RAGStatus()
	fmt.Fprintf(b.out, "RAG 状态: enable=%v dir=%v chunks=%v\n", st["enable"], st["dir"], st["chunks"])
}

func (b *Bridge) handleCache(args []string) {
	if b.ag.ToolCache == nil {
		fmt.Fprintln(b.out, "[cache] 工具缓存未启用。")
		return
	}
	if len(args) > 0 && args[0] == "clear" {
		b.ag.ToolCache.InvalidateAll("cli")
		fmt.Fprintln(b.out, "[cache] 已清空只读工具缓存。")
		return
	}
	st := b.ag.ToolCache.Stats()
	fmt.Fprintf(b.out, "工具缓存: entries=%d hits=%d misses=%d invalidations=%d\n", st.Entries, st.Hits, st.Misses, st.Invalidations)
}

func (b *Bridge) handleUndo() {
	if b.ag.UndoLastFileChange == nil {
		fmt.Fprintln(b.out, "[undo] 未启用文件快照功能。")
		return
	}
	msg, err := b.ag.UndoLastFileChange()
	if err != nil {
		fmt.Fprintf(b.out, "[undo] 撤销失败: %v\n", err)
		return
	}
	fmt.Fprintf(b.out, "[undo] %s\n", msg)
}

func (b *Bridge) handleRewind(args []string) {
	idx := 0
	if len(args) > 0 {
		n, err := strconv.Atoi(args[0])
		if err != nil {
			fmt.Fprintln(b.out, "用法：/rewind <turn_index(0-based)>")
			return
		}
		idx = n
	}
	rolled, err := b.ag.RollbackToUserTurn(idx)
	if err != nil {
		fmt.Fprintf(b.out, "[rewind] 回退失败: %v\n", err)
		return
	}
	fmt.Fprintf(b.out, "[rewind] 已回退到第 %d 轮之前，被撤回内容：%s\n", idx, rolled)
}

func (b *Bridge) handleAudit(args []string) {
	limit := 10
	if len(args) > 0 {
		if n, err := strconv.Atoi(args[0]); err == nil && n > 0 {
			limit = n
		}
	}
	entries, err := b.ag.ReadRecentAudits(limit)
	if err != nil {
		fmt.Fprintf(b.out, "[audit] 读取失败: %v\n", err)
		return
	}
	if len(entries) == 0 {
		fmt.Fprintln(b.out, "[audit] 暂无安全审计记录。")
		return
	}
	fmt.Fprintf(b.out, "=== 最近 %d 条安全审计 ===\n", len(entries))
	for _, e := range entries {
		fmt.Fprintf(b.out, "[%s] %-11s %-10s %-14s %s\n",
			e.Timestamp.Format("15:04:05"), e.Tier, e.Decision, e.Tool, e.Reason)
	}
}

func (b *Bridge) handleSteps() {
	steps := b.ag.GetSteps()
	if len(steps) == 0 {
		fmt.Fprintln(b.out, "[steps] 当前暂无任务步骤清单。")
		return
	}
	for i, s := range steps {
		fmt.Fprintf(b.out, "%d. [%s] %s\n", i+1, s.Status, s.Title)
	}
}

func (b *Bridge) handleTasks(args []string) {
	if b.ag.Tasks == nil {
		fmt.Fprintln(b.out, "[tasks] 后台任务管理器未启用。")
		return
	}
	if len(args) == 0 || args[0] == "list" {
		tasks := b.ag.Tasks.List()
		if len(tasks) == 0 {
			fmt.Fprintln(b.out, "[tasks] 暂无后台任务。")
			return
		}
		for _, tk := range tasks {
			fmt.Fprintf(b.out, "  %-16s %-10s daemon=%v cmd=%s\n", tk.ID, tk.State, tk.IsDaemon, tk.Command)
		}
		return
	}
	switch args[0] {
	case "status":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/tasks status <id>")
			return
		}
		info, logText, err := b.ag.Tasks.Status(args[1], 4096)
		if err != nil {
			fmt.Fprintf(b.out, "[tasks] 查询失败: %v\n", err)
			return
		}
		fmt.Fprintf(b.out, "任务 %s: state=%s exit=%d cmd=%s\n", info.ID, info.State, info.ExitCode, info.Command)
		if strings.TrimSpace(logText) != "" {
			fmt.Fprintln(b.out, logText)
		}
	case "kill":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/tasks kill <id>")
			return
		}
		if err := b.ag.Tasks.Kill(args[1]); err != nil {
			fmt.Fprintf(b.out, "[tasks] 终止失败: %v\n", err)
			return
		}
		fmt.Fprintf(b.out, "[tasks] 已终止任务：%s\n", args[1])
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

func (b *Bridge) handlePrompt(args []string) {
	if len(args) == 0 || args[0] == "get" {
		fmt.Fprintln(b.out, b.ag.SystemPrompt)
		return
	}
	if args[0] == "set" {
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/prompt set <系统提示词>")
			return
		}
		if err := b.ag.SetSystemPrompt(strings.Join(args[1:], " ")); err != nil {
			fmt.Fprintf(b.out, "[prompt] 设置失败: %v\n", err)
			return
		}
		fmt.Fprintln(b.out, "[prompt] System Prompt 已更新。")
		return
	}
	fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
}

func (b *Bridge) handleAttach(args []string) {
	if len(args) == 0 || args[0] == "list" {
		b.mu.RLock()
		atts := b.pendingAttachments
		b.mu.RUnlock()
		if len(atts) == 0 {
			fmt.Fprintln(b.out, "[attach] 当前无待发送附件。")
			return
		}
		for i, a := range atts {
			fmt.Fprintf(b.out, "  %d. %s (%s)\n", i+1, a.Name, a.Mime)
		}
		return
	}
	if args[0] == "clear" {
		b.mu.Lock()
		b.pendingAttachments = nil
		b.mu.Unlock()
		fmt.Fprintln(b.out, "[attach] 已清空待发送附件。")
		return
	}
	target := strings.Join(args, " ")
	if !filepath.IsAbs(target) && b.ag.WorkDir != "" {
		target = filepath.Join(b.ag.WorkDir, target)
	}
	info, err := os.Stat(target)
	if err != nil || info.IsDir() {
		fmt.Fprintf(b.out, "[attach] 无法读取文件 %s: %v\n", target, err)
		return
	}
	const maxAttachBytes = 10 << 20
	if info.Size() > maxAttachBytes {
		fmt.Fprintf(b.out, "[attach] 文件过大（最大 10MB）：%d bytes\n", info.Size())
		return
	}
	data, err := os.ReadFile(target)
	if err != nil {
		fmt.Fprintf(b.out, "[attach] 读取失败: %v\n", err)
		return
	}
	mimeType := mime.TypeByExtension(filepath.Ext(target))
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	att := agent.Attachment{
		Name:   filepath.Base(target),
		Mime:   mimeType,
		Path:   target,
		Base64: "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data),
	}
	b.mu.Lock()
	b.pendingAttachments = append(b.pendingAttachments, att)
	cnt := len(b.pendingAttachments)
	b.mu.Unlock()
	fmt.Fprintf(b.out, "[attach] 已添加附件 %s (%s)，待发送共 %d 项。\n", att.Name, att.Mime, cnt)
}

func (b *Bridge) handleQueue(args []string) {
	if len(args) == 0 || args[0] == "list" {
		q := b.ag.ListQueuedInputs()
		if len(q) == 0 {
			fmt.Fprintln(b.out, "[queue] 当前无排队消息。")
			return
		}
		for i, item := range q {
			fmt.Fprintf(b.out, "  %d. [%s] %s\n", i+1, item.ID, item.Message)
		}
		return
	}
	switch args[0] {
	case "add":
		if len(args) < 2 {
			fmt.Fprintln(b.out, "用法：/queue add <插队消息>")
			return
		}
		n := b.ag.EnqueueInput(strings.Join(args[1:], " "), nil)
		fmt.Fprintf(b.out, "[queue] 已加入队列，当前排队数：%d\n", n)
	case "clear":
		b.ag.ClearQueuedInputs()
		fmt.Fprintln(b.out, "[queue] 已清空插队队列。")
	default:
		fmt.Fprintf(b.out, "未知子命令: %s\n", args[0])
	}
}

// StartHTTPServer 启动统一 HTTP+SSE 服务（复用 server 包，与 Web/Desktop 共享前端与全部 REST/SSE 协议）。
func (b *Bridge) StartHTTPServer(ctx context.Context, port int) (string, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return "", fmt.Errorf("监听端口失败: %w", err)
	}
	addr := ln.Addr().String()
	fmt.Fprintf(b.out, "[http] 统一 HTTP+SSE 服务监听：http://%s\n", addr)

	srv := server.New(b.ag, "cli")
	httpSrv := &http.Server{Handler: srv.WithHost(server.NoopHost{})}
	go func() {
		<-ctx.Done()
		ctxShutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctxShutdown)
	}()
	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("HTTP 服务异常退出: %v", err)
		}
	}()
	return addr, nil
}

// Compile-time interface check.
var _ = tool.Tool(nil)
