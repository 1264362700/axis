package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPermissionModesAndSessionAllowlist(t *testing.T) {
	// 1. ReadOnly 硬拦截高风险工具
	wt := &confirmTool{name: "write_file"}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, wt)
	if err := a.SetPermissionMode(PermissionReadOnly); err != nil {
		t.Fatal(err)
	}
	llm.rounds = []string{toolRound(ToolCall{ID: "c1", Function: Function{Name: "write_file", Arguments: "{}"}})}
	if _, err := a.Run(context.Background(), "write"); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if wt.executed.Load() {
		t.Fatal("ReadOnly mode should block write_file")
	}
	if !strings.Contains(a.Messages[len(a.Messages)-2].Message, "只读模式") {
		t.Fatalf("expected readonly denial message, got %q", a.Messages[len(a.Messages)-2].Message)
	}

	// 2. Auto 模式跳过 OnToolConfirm 直接放行
	wt2 := &confirmTool{name: "write_file"}
	llm2 := &scriptedLLM{}
	a2 := newScriptedAgent(t, llm2, wt2)
	var confirmHits atomic.Int32
	a2.OnToolConfirm = func(c ToolCall) (bool, string) {
		confirmHits.Add(1)
		return false, "should not be called"
	}
	_ = a2.SetPermissionMode(PermissionAuto)
	llm2.rounds = []string{toolRound(ToolCall{ID: "c2", Function: Function{Name: "write_file", Arguments: "{}"}})}
	if _, err := a2.Run(context.Background(), "write"); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !wt2.executed.Load() || confirmHits.Load() != 0 {
		t.Fatalf("Auto mode should execute without confirmation, executed=%v hits=%d", wt2.executed.Load(), confirmHits.Load())
	}

	// 3. Ask 模式 + 会话级白名单放行
	wt3 := &confirmTool{name: "write_file"}
	llm3 := &scriptedLLM{}
	a3 := newScriptedAgent(t, llm3, wt3)
	var hits3 atomic.Int32
	a3.OnToolConfirm = func(c ToolCall) (bool, string) {
		hits3.Add(1)
		return false, "no"
	}
	a3.AllowToolForSession("write_file")
	llm3.rounds = []string{toolRound(ToolCall{ID: "c3", Function: Function{Name: "write_file", Arguments: "{}"}})}
	if _, err := a3.Run(context.Background(), "write"); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !wt3.executed.Load() || hits3.Load() != 0 {
		t.Fatalf("Session allowlist should bypass confirm, executed=%v hits=%d", wt3.executed.Load(), hits3.Load())
	}
}

func TestRollbackToUserTurn(t *testing.T) {
	a := newTestAgent(t)
	a.Messages = []Message{
		{Role: "system", Message: "sys"},
		{Role: "user", Message: "first"},
		{Role: "assistant", Message: "ans1"},
		{Role: "user", Message: "second"},
		{Role: "assistant", Message: "ans2"},
	}

	rolled, err := a.RollbackToUserTurn(1)
	if err != nil {
		t.Fatalf("RollbackToUserTurn failed: %v", err)
	}
	if rolled != "second" {
		t.Fatalf("expected 'second', got %q", rolled)
	}
	if len(a.Messages) != 3 || a.Messages[2].Message != "ans1" {
		t.Fatalf("unexpected messages after rollback: %+v", a.Messages)
	}
}

func TestMidTurnQueueInjection(t *testing.T) {
	st := &confirmTool{name: "list_dir"}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, st)

	var injectedCount atomic.Int32
	a.OnInputInjected = func(in QueuedInput) {
		injectedCount.Add(1)
	}
	a.OnToolEvent = func(c ToolCall, phase, detail string) {
		if phase == "start" {
			a.EnqueueInput("顺便检查一下 README", nil)
		}
	}

	llm.rounds = []string{
		toolRound(ToolCall{ID: "c1", Function: Function{Name: "list_dir", Arguments: "{}"}}),
	}
	if _, err := a.Run(context.Background(), "列出目录"); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if injectedCount.Load() != 1 {
		t.Fatalf("expected 1 injected input, got %d", injectedCount.Load())
	}
	found := false
	for _, m := range a.Messages {
		if m.Role == "user" && m.Message == "顺便检查一下 README" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("queued message was not injected into conversation history")
	}
}

func TestSetModelUpdatesList(t *testing.T) {
	a := newTestAgent(t)
	if err := a.SetModel("custom-model-v1"); err != nil {
		t.Fatalf("SetModel failed: %v", err)
	}
	if a.Model != "custom-model-v1" {
		t.Fatalf("expected custom-model-v1, got %s", a.Model)
	}
	models := a.GetModels()
	if len(models) == 0 || models[0] != "custom-model-v1" {
		t.Fatalf("expected custom-model-v1 at head of models, got %v", models)
	}
}
