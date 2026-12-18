package agent

import (
	"agent/tool"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type schemaCheckedTool struct {
	executed atomic.Bool
}

func (s *schemaCheckedTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "schema_tool",
		Description: "requires path, mode enum, count integer",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":  map[string]any{"type": "string"},
				"mode":  map[string]any{"type": "string", "enum": []string{"fast", "safe"}},
				"count": map[string]any{"type": "integer"},
			},
			"required": []string{"path"},
		},
	}
}

func (s *schemaCheckedTool) Execute(_ context.Context, _ string) (string, error) {
	s.executed.Store(true)
	return "schema ok", nil
}

func TestToolArgumentSchemaValidation(t *testing.T) {
	st := &schemaCheckedTool{}
	def := st.Definition()

	if err := validateToolArguments(def, `{bad json`); err == nil {
		t.Fatal("expected invalid JSON error")
	}
	if err := validateToolArguments(def, `{}`); err == nil || !strings.Contains(err.Error(), "path") {
		t.Fatalf("expected missing required path error, got %v", err)
	}
	if err := validateToolArguments(def, `{"path":"a.txt","mode":"turbo"}`); err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("expected enum error for mode, got %v", err)
	}
	if err := validateToolArguments(def, `{"path":"a.txt","count":1.5}`); err == nil || !strings.Contains(err.Error(), "integer") {
		t.Fatalf("expected integer type error for count, got %v", err)
	}
	if err := validateToolArguments(def, `{"path":"a.txt","mode":"safe","count":2}`); err != nil {
		t.Fatalf("expected valid args to pass, got %v", err)
	}

	// 验证执行层在参数非法时不触发审批也不执行工具
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, st)
	a.TraceDir = t.TempDir()
	var confirmCalled atomic.Bool
	a.OnToolConfirm = func(_ ToolCall) (bool, string) {
		confirmCalled.Store(true)
		return true, ""
	}
	llm.rounds = []string{
		toolRound(ToolCall{ID: "c1", Function: Function{Name: "schema_tool", Arguments: `{"mode":"invalid"}`}}),
		`data: {"choices":[{"index":0,"delta":{"content":"done"}}]}`,
	}
	if _, err := a.Run(context.Background(), "test"); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if st.executed.Load() || confirmCalled.Load() {
		t.Fatalf("invalid schema should block before confirm & execute")
	}
	foundValidationMsg := false
	for _, m := range a.Messages {
		if m.Role == "tool" && strings.Contains(m.Message, "工具参数校验失败") {
			foundValidationMsg = true
			break
		}
	}
	if !foundValidationMsg {
		t.Fatalf("expected validation error tool message, got %+v", a.Messages)
	}
}

func TestMaxRunDurationGracefulWrapUp(t *testing.T) {
	slow := &slowOrFastTool{name: "list_dir", sleep: 90 * time.Millisecond}
	var round atomic.Int32
	var sawDurationWrapUp atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		cur := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if cur == 1 {
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"list_dir","arguments":"{}"}}]}}]}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		if strings.Contains(string(b), "运行超时软着陆") && !strings.Contains(string(b), `"tools"`) {
			sawDurationWrapUp.Store(true)
		}
		_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"时间预算已到，汇总当前结果。"}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	a.TraceDir = t.TempDir()
	a.MaxRunDuration = 70 * time.Millisecond
	_ = a.Register(slow)

	out, err := a.Run(context.Background(), "慢慢查")
	if err != nil {
		t.Fatalf("expected graceful duration wrap-up, got %v", err)
	}
	if !sawDurationWrapUp.Load() || out != "时间预算已到，汇总当前结果。" {
		t.Fatalf("unexpected wrap-up state: saw=%v out=%q", sawDurationWrapUp.Load(), out)
	}

	traces, err := a.ListRecentTraces(5)
	if err != nil || len(traces) == 0 {
		t.Fatalf("expected trace file created, err=%v", err)
	}
	evs, err := a.ReadTrace(traces[0])
	if err != nil {
		t.Fatalf("ReadTrace failed: %v", err)
	}
	foundReason := false
	for _, ev := range evs {
		if ev.Type == "run_finished" && ev.StopReason == "max_duration_wrapup" {
			foundReason = true
			break
		}
	}
	if !foundReason {
		t.Fatalf("expected stop_reason=max_duration_wrapup in trace, got %+v", evs)
	}
}

func TestSkillsProgressiveDisclosureAndTraversalGuard(t *testing.T) {
	ws := t.TempDir()
	skillDir := filepath.Join(ws, ".goagent", "skills", "deploy-check")
	refDir := filepath.Join(skillDir, "references")
	if err := os.MkdirAll(refDir, 0755); err != nil {
		t.Fatal(err)
	}
	skillContent := "---\nname: deploy-check\ndescription: Pre-release deployment checklist.\n---\n# Deploy Check\n1. Run tests.\n2. Verify env.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillContent), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refDir, "ports.md"), []byte("Port 8080 must be open."), 0644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(ws, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0644); err != nil {
		t.Fatal(err)
	}

	a := newTestAgent(t)
	a.WorkDir = ws
	a.TraceDir = t.TempDir()
	n := a.EnableSkills()
	if n < 1 {
		t.Fatalf("expected at least 1 discovered skill, got %d", n)
	}
	if !strings.Contains(a.SystemPrompt, "deploy-check") || strings.Contains(a.SystemPrompt, "Verify env.") {
		t.Fatalf("SystemPrompt should contain L1 metadata only, got:\n%s", a.SystemPrompt)
	}

	lsTool, err := a.registry.GetTool("load_skill")
	if err != nil {
		t.Fatalf("load_skill tool not registered: %v", err)
	}
	l2, err := lsTool.Execute(context.Background(), `{"name":"deploy-check"}`)
	if err != nil || !strings.Contains(l2, "Verify env.") {
		t.Fatalf("expected L2 skill content, err=%v out=%q", err, l2)
	}
	l3, err := lsTool.Execute(context.Background(), `{"name":"deploy-check","file":"references/ports.md"}`)
	if err != nil || !strings.Contains(l3, "Port 8080") {
		t.Fatalf("expected L3 reference content, err=%v out=%q", err, l3)
	}
	if _, err := lsTool.Execute(context.Background(), `{"name":"deploy-check","file":"../../../secret.txt"}`); err == nil {
		t.Fatal("expected path traversal in load_skill to be blocked")
	}
}

func TestRunTraceLifecycleEventsAndReadBack(t *testing.T) {
	st := &confirmTool{name: "list_dir"}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, st)
	a.TraceDir = t.TempDir()
	llm.rounds = []string{
		toolRound(ToolCall{ID: "c1", Function: Function{Name: "list_dir", Arguments: `{"token":"sk-supersecretvalue123456"}`}}),
		`data: {"choices":[{"index":0,"delta":{"content":"完成"}}]}`,
	}

	out, err := a.Run(context.Background(), "列出目录")
	if err != nil || out != "完成" {
		t.Fatalf("Run failed: out=%q err=%v", out, err)
	}

	ids, err := a.ListRecentTraces(10)
	if err != nil || len(ids) != 1 {
		t.Fatalf("expected 1 trace id, got ids=%v err=%v", ids, err)
	}
	evs, err := a.ReadTrace(ids[0])
	if err != nil {
		t.Fatalf("ReadTrace failed: %v", err)
	}
	seen := make(map[string]bool)
	for _, ev := range evs {
		seen[ev.Type] = true
		if strings.Contains(ev.Detail, "sk-supersecretvalue123456") {
			t.Fatalf("secret sk-... leaked into trace detail: %+v", ev)
		}
	}
	for _, req := range []string{"run_started", "model_called", "tool_validated", "tool_completed", "run_finished"} {
		if !seen[req] {
			t.Fatalf("missing expected trace event %q in %+v", req, evs)
		}
	}
}
