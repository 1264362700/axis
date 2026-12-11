package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/charmbracelet/log"
)

const (
	// toolTimeout 单个工具调用轮次的最长执行时间。
	toolTimeout = 5 * time.Minute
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

	// 2. 分级权限门禁（readonly 硬拦截 / auto 自动放行 / ask 会话白名单或人工确认）
	if a.risky(name) {
		mode := a.GetPermissionMode()
		switch mode {
		case PermissionReadOnly:
			log.Warn("只读模式拦截高风险工具", "plugin", name)
			denyErr := fmt.Errorf("只读模式禁止执行高风险工具: %s", name)
			a.Metrics.RecordTool(name, 0, denyErr)
			emit("denied", "只读模式已拦截写/执行操作")
			return Message{
				Role:       "tool",
				ToolCallID: c.ID,
				Message:    "当前处于只读模式（Read-Only），禁止执行高风险或写入工具，请仅使用只读工具分析或直接给出方案。",
			}
		case PermissionAuto:
			// 自动放行，跳过确认
		default: // PermissionAsk
			if !a.isSessionAllowed(name) && a.OnToolConfirm != nil {
				emit("confirm", "")
				approved, reason := a.OnToolConfirm(c)
				if !approved {
					log.Warn("工具调用被拒绝", "plugin", name, "reason", reason)
					denyErr := fmt.Errorf("工具调用被人工拒绝: %s", reason)
					a.Metrics.RecordTool(name, 0, denyErr)
					emit("denied", reason)
					return Message{
						Role:       "tool",
						ToolCallID: c.ID,
						Message:    "工具调用被人工拒绝：" + reason,
					}
				}
			}
		}
	}

	// 3. 带 ctx 执行，确保超时或取消能真正向下传播
	start := time.Now()
	emit("start", "")
	result, execErr := t.Execute(ctx, args)
	elapsed := time.Since(start)
	a.Metrics.RecordTool(name, elapsed, execErr)

	if execErr != nil {
		log.Error("插件执行失败", "plugin", name, "err", execErr)
		emit("error", execErr.Error())
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    fmt.Sprintf("插件执行失败, plugin: %s, reason: %s", name, execErr),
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
