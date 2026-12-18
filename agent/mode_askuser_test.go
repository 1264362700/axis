package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"agent/tool"
)

type stubWriteTool struct{}

func (s *stubWriteTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: "write_file", Description: "stub"}
}

func (s *stubWriteTool) Execute(_ context.Context, _ string) (string, error) {
	return "ok", nil
}

func TestPlanModeBlocksWritesUntilExitApproved(t *testing.T) {
	a := NewAgent()
	a.SetPermissionMode(PermissionAuto)
	_ = a.Register(&stubWriteTool{})

	a.EnterPlanMode()
	if a.GetRunMode() != ModePlan {
		t.Fatalf("expected ModePlan, got %s", a.GetRunMode())
	}

	// Plan Mode 下即使 PermissionAuto，L1 写操作也必须被拦截
	res := a.executeTools(context.Background(), []ToolCall{
		{ID: "c1", Function: Function{Name: "write_file", Arguments: `{"path":"a.txt","content":"x"}`}},
	})
	if len(res) != 1 || !strings.Contains(res[0].Message, "规划模式（Plan Mode）") {
		t.Fatalf("expected Plan Mode block message, got: %+v", res)
	}

	// 提交 exit_plan_mode 并模拟用户批准
	a.OnPlanApprovalWithContext = func(_ context.Context, plan string) (bool, string) {
		if !strings.Contains(plan, "第一步") {
			t.Fatalf("unexpected plan: %s", plan)
		}
		return true, "ok"
	}
	exitTool := NewExitPlanModeTool(a)
	out, err := exitTool.Execute(context.Background(), `{"plan":"第一步：修改 a.txt"}`)
	if err != nil {
		t.Fatalf("exit_plan_mode failed: %v", err)
	}
	if !strings.Contains(out, `"approved":true`) || a.GetRunMode() != ModeExecute {
		t.Fatalf("expected approved and ModeExecute, got out=%s mode=%s", out, a.GetRunMode())
	}
}

func TestAskUserTool(t *testing.T) {
	a := NewAgent()
	a.OnAskUserWithContext = func(_ context.Context, req AskUserRequest) (AskUserResponse, error) {
		return AskUserResponse{
			Answers: map[string]string{
				req.Questions[0].Question: "PostgreSQL",
			},
		}, nil
	}
	askTool := NewAskUserTool(a)
	out, err := askTool.Execute(context.Background(), `{"questions":[{"question":"选择数据库","options":["SQLite","PostgreSQL"]}]}`)
	if err != nil {
		t.Fatalf("ask_user_question failed: %v", err)
	}
	var resp AskUserResponse
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("invalid json response: %v", err)
	}
	if resp.Answers["选择数据库"] != "PostgreSQL" {
		t.Fatalf("unexpected answer: %+v", resp)
	}
}
