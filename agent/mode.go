package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"agent/tool"
)

const (
	// ModeExecute 正常执行模式。
	ModeExecute = "execute"
	// ModePlan 只读规划模式：仅允许只读调研工具，完成后通过 exit_plan_mode 提交审批。
	ModePlan = "plan"
)

// PlanApprovalFunc 规划审批回调，返回 approved=true 时切回执行模式。
type PlanApprovalFunc func(ctx context.Context, plan string) (approved bool, feedback string)

// GetRunMode 返回当前运行模式（execute / plan）。
func (a *Agent) GetRunMode() string {
	a.runModeMu.RLock()
	defer a.runModeMu.RUnlock()
	if a.runMode == "" {
		return ModeExecute
	}
	return a.runMode
}

// SetRunMode 切换运行模式并发布事件通知。
func (a *Agent) SetRunMode(mode string) error {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m != ModeExecute && m != ModePlan {
		return fmt.Errorf("不支持的运行模式: %s（可选: execute, plan）", mode)
	}
	a.runModeMu.Lock()
	a.runMode = m
	a.runModeMu.Unlock()
	a.emitEvent(EventPlan, map[string]interface{}{"mode": m, "phase": "mode_changed"})
	return nil
}

// EnterPlanMode 切入只读规划模式。
func (a *Agent) EnterPlanMode() {
	_ = a.SetRunMode(ModePlan)
}

// ExitPlanMode 提交规划方案，若挂载了审批钩子则阻塞等待用户确认，批准后切回 execute 模式。
func (a *Agent) ExitPlanMode(ctx context.Context, plan string) (bool, string) {
	a.runModeMu.Lock()
	a.LastPlan = plan
	a.runModeMu.Unlock()

	a.emitEvent(EventPlan, map[string]interface{}{"mode": ModePlan, "phase": "plan_ready", "plan": plan})

	if a.OnPlanApprovalWithContext != nil {
		approved, feedback := a.OnPlanApprovalWithContext(ctx, plan)
		if !approved {
			a.emitEvent(EventPlan, map[string]interface{}{"mode": ModePlan, "phase": "rejected", "feedback": feedback})
			return false, feedback
		}
	}

	_ = a.SetRunMode(ModeExecute)
	return true, "计划已批准，已切换为执行模式"
}

// ExitPlanModeTool 供模型在 Plan Mode 完成方案后提交计划并申请切回执行模式。
type ExitPlanModeTool struct {
	agent *Agent
}

func NewExitPlanModeTool(a *Agent) *ExitPlanModeTool {
	return &ExitPlanModeTool{agent: a}
}

func (t *ExitPlanModeTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "exit_plan_mode",
		Description: "在规划模式（Plan Mode）下完成调研并产出完整实施计划后调用，提交方案等待用户审批并切换为执行模式。",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"plan": map[string]interface{}{"type": "string", "description": "结构化实施计划（目标、改动文件、验证方式与风险）"},
			},
			"required": []string{"plan"},
		},
	}
}

func (t *ExitPlanModeTool) Execute(ctx context.Context, argument string) (string, error) {
	var args struct {
		Plan string `json:"plan"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if strings.TrimSpace(args.Plan) == "" {
		return "", fmt.Errorf("plan 不能为空")
	}
	approved, msg := t.agent.ExitPlanMode(ctx, args.Plan)
	b, _ := json.Marshal(map[string]interface{}{
		"approved": approved,
		"mode":     t.agent.GetRunMode(),
		"message":  msg,
	})
	return string(b), nil
}
