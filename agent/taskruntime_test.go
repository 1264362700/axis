package agent

import (
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestTaskManagerLifecycle(t *testing.T) {
	tm := NewTaskManager(nil)
	defer tm.KillAll()

	var cmd, args string
	if runtime.GOOS == "windows" {
		cmd = "powershell"
		args = `-NoProfile -Command "Start-Sleep -Seconds 5"`
	} else {
		cmd = "sh"
		args = `-c "echo ready; sleep 5"`
	}

	info, _, err := tm.Start(context.Background(), TaskSpec{
		Command:  cmd,
		Args:     args,
		IsDaemon: true,
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if info.State != TaskRunning {
		t.Fatalf("expected TaskRunning, got %s", info.State)
	}
	if len(tm.List()) != 1 {
		t.Fatalf("expected 1 listed task, got %d", len(tm.List()))
	}

	time.Sleep(150 * time.Millisecond)
	if err := tm.Kill(info.ID); err != nil {
		t.Fatalf("Kill failed: %v", err)
	}
	snap, _, err := tm.Status(info.ID, 1024)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if snap.State != TaskKilled {
		t.Fatalf("expected TaskKilled, got %s", snap.State)
	}
}

func TestManageTaskToolAndPolicy(t *testing.T) {
	a := NewAgent()
	a.Tasks = a.initTaskManager()
	defer a.Close()

	// list/status 是 L0_SAFE，kill/send_input 是 L1_ELEVATED
	decList := EvaluateToolPolicy(a.WorkDir, ToolCall{Function: Function{Name: "manage_task", Arguments: `{"action":"list"}`}}, nil)
	if decList.Tier != RiskL0Safe {
		t.Fatalf("manage_task list should be L0_SAFE, got %s", decList.Tier)
	}
	decKill := EvaluateToolPolicy(a.WorkDir, ToolCall{Function: Function{Name: "manage_task", Arguments: `{"action":"kill","task_id":"task-1"}`}}, nil)
	if decKill.Tier != RiskL1Elevated {
		t.Fatalf("manage_task kill should be L1_ELEVATED, got %s", decKill.Tier)
	}

	toolImpl := NewManageTaskTool(a)
	out, err := toolImpl.Execute(context.Background(), `{"action":"list"}`)
	if err != nil {
		t.Fatalf("manage_task list failed: %v", err)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || !strings.Contains(out, "tasks") {
		t.Fatalf("unexpected manage_task output: %s", out)
	}
}
