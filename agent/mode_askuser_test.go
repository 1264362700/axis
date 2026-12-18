package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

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

func TestInteractiveToolsExemptFromSingleTimeoutAndCache(t *testing.T) {
	a := NewAgent()
	a.ToolTimeout = 50 * time.Millisecond
	a.ToolCache = NewToolCache(time.Minute, 16)
	_ = a.Register(NewAskUserTool(a))
	_ = a.Register(NewExitPlanModeTool(a))

	askCalls := 0
	a.OnAskUserWithContext = func(_ context.Context, req AskUserRequest) (AskUserResponse, error) {
		askCalls++
		time.Sleep(120 * time.Millisecond)
		return AskUserResponse{
			Answers: map[string]string{
				req.Questions[0].Question: "面条",
			},
		}, nil
	}

	call := ToolCall{
		ID: "ask_1",
		Function: Function{
			Name:      "ask_user_question",
			Arguments: `{"questions":[{"question":"吃什么","options":["面条","米饭"]}]}`,
		},
	}
	res1 := a.executeTools(context.Background(), []ToolCall{call})
	if len(res1) != 1 || !strings.Contains(res1[0].Message, "面条") {
		t.Fatalf("expected ask_user_question to succeed past ToolTimeout, got: %+v", res1)
	}
	res2 := a.executeTools(context.Background(), []ToolCall{call})
	if len(res2) != 1 || !strings.Contains(res2[0].Message, "面条") {
		t.Fatalf("expected second ask_user_question to succeed, got: %+v", res2)
	}
	if askCalls != 2 {
		t.Fatalf("expected ask_user_question to bypass ToolCache, calls=%d", askCalls)
	}

	a.EnterPlanMode()
	planCalls := 0
	a.OnPlanApprovalWithContext = func(_ context.Context, _ string) (bool, string) {
		planCalls++
		time.Sleep(120 * time.Millisecond)
		return true, "ok"
	}
	planRes := a.executeTools(context.Background(), []ToolCall{{
		ID: "plan_1",
		Function: Function{
			Name:      "exit_plan_mode",
			Arguments: `{"plan":"第一步：验证超时豁免"}`,
		},
	}})
	if len(planRes) != 1 || !strings.Contains(planRes[0].Message, `"approved":true`) {
		t.Fatalf("expected exit_plan_mode to succeed past ToolTimeout, got: %+v", planRes)
	}
	if planCalls != 1 {
		t.Fatalf("expected 1 plan approval call, got %d", planCalls)
	}
}
