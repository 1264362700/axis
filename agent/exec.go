package agent

import (
	"agent/tool"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/log"
)

const (
	// toolTimeout 单个工具调用轮次的最长执行时间。
	toolTimeout = 5 * time.Minute
	// defaultSingleToolTimeout 单个非子智能体工具的默认独立超时。
	defaultSingleToolTimeout = 60 * time.Second
	// maxToolResultBytes 写入上下文的工具返回值最大字节数，避免单次输出撑爆窗口。
	maxToolResultBytes = 16000
)

// defaultRiskyTools 默认需要人工确认的工具。
var defaultRiskyTools = map[string]bool{
	"run_command": true,
	"write_file":  true,
	"edit_file":   true,
	"delete_file": true,
	"mkdir":       true,
	"open_target": true,
}

// risky 返回工具是否被标记为高风险（需要人工确认）。
func (a *Agent) risky(name string) bool {
	if a.riskyTools == nil {
		return defaultRiskyTools[name]
	}
	return a.riskyTools[name]
}

// SetRiskyTools 设置需要人工确认的工具集合（nil 恢复默认）。
func (a *Agent) SetRiskyTools(names []string) {
	if names == nil {
		a.riskyTools = nil
		return
	}
	a.riskyTools = make(map[string]bool, len(names))
	for _, n := range names {
		a.riskyTools[n] = true
	}
}

// executeTools 并发执行一轮 tool_calls，返回与调用顺序一致的 tool 结果消息。
func (a *Agent) executeTools(ctx context.Context, calls []ToolCall) []Message {
	results := make([]Message, len(calls))
	if len(calls) == 0 {
		return results
	}
	// 单轮整体超时：避免某个工具卡死拖住整轮。
	ctx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for idx, call := range calls {
		wg.Add(1)
		go func(idx int, c ToolCall) {
			defer wg.Done()
			results[idx] = a.executeOne(ctx, idx, c)
		}(idx, call)
	}
	wg.Wait()
	return results
}

// executeOne 处理单个 tool_call：查表 → 风险判定 → 人工确认 → 带 ctx 执行 → 指标与事件回调。
func (a *Agent) executeOne(ctx context.Context, _ int, c ToolCall) Message {
	name := c.Function.Name
	args := c.Function.Arguments

	emit := func(phase, detail string) {
		if a.OnToolEvent != nil {
			a.OnToolEvent(c, phase, detail)
		}
	}

	if ctx.Err() != nil {
		emit("denied", "工具调用已中断")
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    "工具调用已中断：运行被取消或收到新的插话指令",
		}
	}

	// 1. 查表
	t, err := a.registry.GetTool(name)
	if err != nil {
		log.Error("获取插件失败", "plugin", name, "err", err)
		a.Metrics.RecordTool(name, 0, err)
		emit("error", err.Error())
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    fmt.Sprintf("未找到插件, plugin: %s, reason: %s", name, err),
		}
	}

	// 2. 四级确定性风控门禁（L3 硬拦截 / ReadOnly 拦截 L1+L2 / L2 强制逐次审批 / L1 按模式与作用域白名单管控）
	dec := a.EvaluateToolRisk(c)
	if dec.Tier == RiskL3Forbidden {
		log.Warn("风控硬拦截高危操作", "plugin", name, "tier", dec.Tier, "reason", dec.Reason)
		a.Metrics.RecordTool(name, 0, fmt.Errorf("%s", dec.Reason))
		a.RecordAudit(name, dec.Tier, "forbidden", dec.Reason, args)
		emit("denied", dec.Reason)
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    "安全策略硬拦截（禁止执行）：" + dec.Reason,
		}
	}

	if dec.Tier == RiskL1Elevated || dec.Tier == RiskL2Critical {
		mode := a.GetPermissionMode()
		if mode == PermissionReadOnly {
			log.Warn("只读模式拦截操作", "plugin", name, "tier", dec.Tier)
			a.Metrics.RecordTool(name, 0, fmt.Errorf("只读模式拦截: %s", dec.Reason))
			a.RecordAudit(name, dec.Tier, "denied", "只读模式拦截: "+dec.Reason, args)
			emit("denied", "只读模式已拦截: "+dec.Reason)
			return Message{
				Role:       "tool",
				ToolCallID: c.ID,
				Message:    "当前处于只读模式（Read-Only），禁止执行该操作（" + dec.Reason + "）。请仅使用只读工具分析或给出方案。",
			}
		}

		needConfirm := false
		if dec.Tier == RiskL2Critical {
			// L2 极高危操作：无论 Auto 还是 Ask 模式、无论是否加入过白名单，都必须强制逐次人工确认
			needConfirm = true
		} else if mode != PermissionAuto {
			// L1 可控风险：非 Auto 模式下，未命中工具名或作用域白名单时需人工确认
			if !a.isSessionAllowed(name) && (dec.ScopeKey == "" || !a.isSessionAllowed(dec.ScopeKey)) {
				needConfirm = true
			}
		}

		if needConfirm {
			if a.OnToolConfirmWithContext == nil && a.OnToolConfirm == nil {
				if dec.Tier == RiskL2Critical {
					a.Metrics.RecordTool(name, 0, fmt.Errorf("未配置审批钩子，拒绝 L2 极高危操作"))
					a.RecordAudit(name, dec.Tier, "denied", "无审批钩子默认拒绝 L2 操作", args)
					emit("denied", "L2 极高危操作需要人工审批")
					return Message{
						Role:       "tool",
						ToolCallID: c.ID,
						Message:    "安全策略拦截：该操作属于 L2 极高危操作（" + dec.Reason + "），当前无人工审批通道，已默认拒绝。",
					}
				}
			} else {
				emit("confirm", dec.Tier+":"+dec.Reason)
				a.setRunPhase(RunPhaseWaitingConfirm, 0, 0, []string{name})
				var approved bool
				var reason string
				if a.OnToolConfirmWithContext != nil {
					approved, reason = a.OnToolConfirmWithContext(ctx, c)
				} else {
					approved, reason = a.OnToolConfirm(c)
				}
				a.setRunPhase(RunPhaseTooling, 0, 0, []string{name})
				if ctx.Err() != nil {
					a.RecordAudit(name, dec.Tier, "denied", "等待审批期间运行已中断", args)
					emit("denied", "等待审批期间运行已中断")
					return Message{
						Role:       "tool",
						ToolCallID: c.ID,
						Message:    "工具调用已中断：运行被取消或收到新的插话指令",
					}
				}
				if !approved {
					log.Warn("工具调用被拒绝", "plugin", name, "tier", dec.Tier, "reason", reason)
					a.Metrics.RecordTool(name, 0, fmt.Errorf("工具调用被人工拒绝: %s", reason))
					a.RecordAudit(name, dec.Tier, "denied", reason, args)
					emit("denied", reason)
					return Message{
						Role:       "tool",
						ToolCallID: c.ID,
						Message:    "工具调用被人工拒绝：" + reason,
					}
				}
			}
		}
		a.RecordAudit(name, dec.Tier, "allowed", dec.Reason, args)
	}

	if ctx.Err() != nil {
		emit("denied", "工具调用已中断")
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    "工具调用已中断：运行被取消或收到新的插话指令",
		}
	}

	// 3. 带独立超时与安全重试执行（仅 L0 只读工具在瞬态错误时重试；SubAgentTool 保留自身 180s 超时）
	_, isSubAgent := t.(*SubAgentTool)
	singleTimeout := a.ToolTimeout
	if singleTimeout <= 0 {
		singleTimeout = defaultSingleToolTimeout
	}
	maxAttempts := 1
	if dec.Tier == RiskL0Safe && a.ToolMaxRetries > 0 {
		maxAttempts += a.ToolMaxRetries
	}

	start := time.Now()
	emit("start", "")

	var result string
	var execErr error
	var panicked bool
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * 200 * time.Millisecond
			log.Warn("只读工具瞬态失败，准备重试", "plugin", name, "attempt", attempt+1, "err", execErr)
			select {
			case <-ctx.Done():
				execErr = ctx.Err()
				break
			case <-time.After(backoff):
			}
			if ctx.Err() != nil {
				execErr = ctx.Err()
				break
			}
		}

		execCtx := ctx
		var perCancel context.CancelFunc
		if !isSubAgent {
			execCtx, perCancel = context.WithTimeout(ctx, singleTimeout)
		}
		result, execErr, panicked = safeExecuteTool(t, execCtx, args)
		if perCancel != nil {
			perCancel()
		}
		if panicked || execErr == nil {
			break
		}
		if attempt+1 >= maxAttempts || ctx.Err() != nil || !isTransientToolError(execErr) {
			break
		}
	}
	elapsed := time.Since(start)
	a.Metrics.RecordTool(name, elapsed, execErr)

	if panicked {
		emit("error", "工具内部异常（已拦截并交由模型分析）")
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    fmt.Sprintf("工具执行发生内部异常（已安全拦截，未向用户输出 panic）：plugin=%s, detail=%v。请分析原因：若可通过调整参数、拆分步骤或换用其他工具解决，请立即纠错重试；若当前环境或能力确实无法完成，请停止重试并如实向用户说明原因与限制。", name, execErr),
		}
	}

	if execErr != nil {
		log.Error("插件执行失败", "plugin", name, "err", execErr)
		emit("error", execErr.Error())
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    fmt.Sprintf("插件执行失败, plugin: %s, reason: %s。请分析原因并尝试纠错；若确实无法完成，请如实向用户说明原因。", name, execErr),
		}
	}

	log.Debug("插件执行成功", "plugin", name, "elapsed", elapsed)
	emit("done", truncLong(result, 2000))
	return Message{
		Role:       "tool",
		ToolCallID: c.ID,
		Message:    fitToolResult(name, result),
	}
}

// safeExecuteTool 在独立 panic 隔离边界内执行工具，防止 panic 直接暴露给用户或击穿主进程。
func safeExecuteTool(t tool.Tool, ctx context.Context, args string) (result string, err error, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			stack := string(debug.Stack())
			if len(stack) > 1000 {
				stack = stack[:1000]
			}
			log.Error("工具执行触发 panic，已安全拦截", "tool", t.Definition().Name, "recover", r, "stack", stack)
			err = fmt.Errorf("内部运行异常: %v", r)
		}
	}()
	result, err = t.Execute(ctx, args)
	return result, err, false
}

// isTransientToolError 判断工具错误是否属于可安全重试的瞬态网络/IO 故障（取消或超时不重试）。
func isTransientToolError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	low := strings.ToLower(err.Error())
	transientMarkers := []string{
		"timeout", "temporary", "connection reset", "broken pipe",
		"eof", "502", "503", "504", "429", "too many requests",
	}
	for _, m := range transientMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

// fitToolResult 工具结果超长时自动落盘临时文件，上下文只保留摘要与文件路径，
// 模型可按需用 read_file 等工具查看完整内容。落盘失败退回截断策略。
func fitToolResult(toolName, result string) string {
	if len(result) <= maxToolResultBytes {
		return result
	}
	path := filepath.Join(os.TempDir(), fmt.Sprintf("goagent_tool_%s_%d.txt", toolName, time.Now().UnixNano()))
	if err := os.WriteFile(path, []byte(result), 0644); err != nil {
		return truncLong(result, maxToolResultBytes)
	}
	return fmt.Sprintf("%s\n…(输出过长已截断显示。完整结果共 %d 字节已落盘: %s)",
		truncLong(result, maxToolResultBytes), len(result), path)
}

// truncLong 按 UTF-8 边界安全截断过长的文本。
func truncLong(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n…(已截断，原输出共 %d 字节)", len(s))
}
