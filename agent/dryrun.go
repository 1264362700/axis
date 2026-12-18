package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// StagedAction 描述预演模式下被暂存的写/执行操作。
type StagedAction struct {
	ID        string    `json:"id"`
	Tool      string    `json:"tool"`
	Arguments string    `json:"arguments"`
	Tier      string    `json:"tier"`
	Reason    string    `json:"reason"`
	Summary   string    `json:"summary"`
	CreatedAt time.Time `json:"created_at"`
}

// CommitResult 描述提交暂存操作后的单条执行结果。
type CommitResult struct {
	ID      string `json:"id"`
	Tool    string `json:"tool"`
	Summary string `json:"summary"`
	Output  string `json:"output,omitempty"`
	Error   string `json:"error,omitempty"`
}

// DryRunManager 管理预演沙箱开关与待提交变更队列（线程安全）。
type DryRunManager struct {
	mu      sync.Mutex
	enabled bool
	seq     int64
	staged  []StagedAction
}

// NewDryRunManager 创建预演模式管理器（默认关闭）。
func NewDryRunManager() *DryRunManager {
	return &DryRunManager{}
}

func (m *DryRunManager) IsEnabled() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enabled
}

func (m *DryRunManager) SetEnabled(v bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.enabled = v
	m.mu.Unlock()
}

func summarizeStagedCall(name, rawArgs string) string {
	args := parseArgsMap(rawArgs)
	var target string
	for _, k := range []string{"path", "file", "target", "command", "cmd", "dir"} {
		if v := strArg(args, k); v != "" {
			target = v
			break
		}
	}
	if target != "" {
		return fmt.Sprintf("%s(%s)", name, truncLong(target, 120))
	}
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" || trimmed == "{}" {
		return name + "()"
	}
	return fmt.Sprintf("%s(%s)", name, truncLong(trimmed, 120))
}

// Stage 将一次高风险工具调用暂存到队列，返回生成的 StagedAction。
func (m *DryRunManager) Stage(call ToolCall, dec PolicyDecision) StagedAction {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	act := StagedAction{
		ID:        fmt.Sprintf("stg-%d", m.seq),
		Tool:      call.Function.Name,
		Arguments: call.Function.Arguments,
		Tier:      dec.Tier,
		Reason:    dec.Reason,
		Summary:   summarizeStagedCall(call.Function.Name, call.Function.Arguments),
		CreatedAt: time.Now(),
	}
	m.staged = append(m.staged, act)
	return act
}

// List 返回当前暂存队列的副本。
func (m *DryRunManager) List() []StagedAction {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.staged) == 0 {
		return nil
	}
	out := make([]StagedAction, len(m.staged))
	copy(out, m.staged)
	return out
}

// TakeAll 原子取出并清空当前全部暂存操作。
func (m *DryRunManager) TakeAll() []StagedAction {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.staged) == 0 {
		return nil
	}
	out := make([]StagedAction, len(m.staged))
	copy(out, m.staged)
	m.staged = nil
	return out
}

// Discard 清空暂存队列并返回丢弃条数。
func (m *DryRunManager) Discard() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.staged)
	m.staged = nil
	return n
}

// SetDryRun 开启或关闭预演沙箱模式。
func (a *Agent) SetDryRun(v bool) {
	if a.DryRun == nil {
		a.DryRun = NewDryRunManager()
	}
	a.DryRun.SetEnabled(v)
}

// IsDryRun 返回当前是否处于预演沙箱模式。
func (a *Agent) IsDryRun() bool {
	return a.DryRun != nil && a.DryRun.IsEnabled()
}

// ListStaged 返回当前暂存待提交的变更列表。
func (a *Agent) ListStaged() []StagedAction {
	if a.DryRun == nil {
		return nil
	}
	return a.DryRun.List()
}

// DiscardStaged 丢弃所有暂存的变更。
func (a *Agent) DiscardStaged() int {
	if a.DryRun == nil {
		return 0
	}
	return a.DryRun.Discard()
}

// CommitStaged 按 FIFO 顺序原子取出并执行所有暂存变更，返回每条的执行结果。
func (a *Agent) CommitStaged(ctx context.Context) ([]CommitResult, error) {
	a.runMu.Lock()
	defer a.runMu.Unlock()

	if a.DryRun == nil {
		return nil, nil
	}
	if a.GetPermissionMode() == PermissionReadOnly {
		return nil, fmt.Errorf("当前处于只读模式（Read-Only），禁止提交暂存变更；请先切换至 ask 或 auto 模式")
	}
	actions := a.DryRun.TakeAll()
	if len(actions) == 0 {
		return nil, nil
	}

	timeout := a.ToolTimeout
	if timeout <= 0 {
		timeout = defaultSingleToolTimeout
	}

	results := make([]CommitResult, 0, len(actions))
	for _, act := range actions {
		cr := CommitResult{
			ID:      act.ID,
			Tool:    act.Tool,
			Summary: act.Summary,
		}
		call := ToolCall{
			ID:   act.ID,
			Type: "function",
			Function: Function{
				Name:      act.Tool,
				Arguments: act.Arguments,
			},
		}
		dec := a.EvaluateToolRisk(call)
		if dec.Tier == RiskL3Forbidden {
			cr.Error = "安全策略硬拦截（禁止执行）：" + dec.Reason
			a.RecordAudit(act.Tool, dec.Tier, "forbidden", dec.Reason, act.Arguments)
			a.RecordTrace(TraceEvent{Type: "dryrun_committed", Tool: act.Tool, Status: "forbidden", Detail: dec.Reason})
			results = append(results, cr)
			continue
		}

		t, err := a.registry.GetTool(act.Tool)
		if err != nil {
			cr.Error = err.Error()
			a.RecordTrace(TraceEvent{Type: "dryrun_committed", Tool: act.Tool, Status: "error", Detail: err.Error()})
			results = append(results, cr)
			continue
		}

		execCtx, cancel := context.WithTimeout(ctx, timeout)
		out, execErr, panicked := safeExecuteTool(t, execCtx, act.Arguments)
		cancel()

		if panicked {
			cr.Error = fmt.Sprintf("panic: %v", execErr)
			a.RecordAudit(act.Tool, dec.Tier, "error", cr.Error, act.Arguments)
			a.RecordTrace(TraceEvent{Type: "dryrun_committed", Tool: act.Tool, Status: "panic", Detail: cr.Error})
		} else if execErr != nil {
			cr.Error = execErr.Error()
			a.RecordAudit(act.Tool, dec.Tier, "error", cr.Error, act.Arguments)
			a.RecordTrace(TraceEvent{Type: "dryrun_committed", Tool: act.Tool, Status: "error", Detail: cr.Error})
		} else {
			cr.Output = truncLong(out, 2000)
			a.RecordAudit(act.Tool, dec.Tier, "committed", act.Summary, act.Arguments)
			a.RecordTrace(TraceEvent{Type: "dryrun_committed", Tool: act.Tool, Status: "ok", Detail: act.Summary})
		}
		results = append(results, cr)
	}

	if a.ToolCache != nil {
		a.ToolCache.InvalidateAll("dryrun_commit")
	}
	return results, nil
}
