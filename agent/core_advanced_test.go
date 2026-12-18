package agent

import (
	"agent/tool"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type stagedWriteTool struct {
	name  string
	calls atomic.Int32
}

func (s *stagedWriteTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        s.name,
		Description: "mutating test tool",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string"},
				"content": map[string]any{"type": "string"},
			},
			"required": []string{"path"},
		},
	}
}

func (s *stagedWriteTool) Execute(_ context.Context, argument string) (string, error) {
	s.calls.Add(1)
	return "written:" + argument, nil
}

func TestDryRunStageCommitAndDiscard(t *testing.T) {
	a := NewAgent()
	a.TraceDir = t.TempDir()
	a.SetPermissionMode(PermissionAuto)
	wt := &stagedWriteTool{name: "write_file"}
	_ = a.Register(wt)

	a.SetDryRun(true)
	res := a.executeTools(context.Background(), []ToolCall{
		{ID: "c1", Function: Function{Name: "write_file", Arguments: `{"path":"a.txt","content":"hello"}`}},
	})
	if wt.calls.Load() != 0 {
		t.Fatalf("dry-run must not execute write_file, got calls=%d", wt.calls.Load())
	}
	if !strings.Contains(res[0].Message, "预演模式已暂存") {
		t.Fatalf("unexpected staged message: %s", res[0].Message)
	}
	if len(a.ListStaged()) != 1 {
		t.Fatalf("expected 1 staged action, got %d", len(a.ListStaged()))
	}

	// 只读模式下禁止提交且保留暂存队列
	_ = a.SetPermissionMode(PermissionReadOnly)
	if _, err := a.CommitStaged(context.Background()); err == nil {
		t.Fatal("expected CommitStaged to fail in readonly mode")
	}
	if wt.calls.Load() != 0 || len(a.ListStaged()) != 1 {
		t.Fatalf("readonly commit rejection must preserve staged queue, calls=%d staged=%d", wt.calls.Load(), len(a.ListStaged()))
	}
	_ = a.SetPermissionMode(PermissionAuto)

	// 提交暂存变更
	commits, err := a.CommitStaged(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 1 || commits[0].Error != "" || wt.calls.Load() != 1 {
		t.Fatalf("unexpected commit result: %+v, calls=%d", commits, wt.calls.Load())
	}
	if len(a.ListStaged()) != 0 {
		t.Fatalf("expected staged queue empty after commit, got %d", len(a.ListStaged()))
	}

	// 再次暂存并丢弃
	_ = a.executeTools(context.Background(), []ToolCall{
		{ID: "c2", Function: Function{Name: "write_file", Arguments: `{"path":"b.txt"}`}},
	})
	if n := a.DiscardStaged(); n != 1 {
		t.Fatalf("expected 1 discarded action, got %d", n)
	}
	if wt.calls.Load() != 1 {
		t.Fatalf("discarded action must not execute, got calls=%d", wt.calls.Load())
	}
}

func TestToolDiscoveryDefersAndUnlocksOnSearch(t *testing.T) {
	a := NewAgent()
	a.TraceDir = t.TempDir()
	_ = a.Register(&countingTool{name: "read_file"})
	_ = a.Register(&countingTool{name: "weather"})
	_ = a.Register(&countingTool{name: "git_inspect"})

	a.EnableToolDiscovery(1) // 超过 1 个工具即触发延迟加载

	initial := a.GetToolDefinitions()
	hasWeather := false
	hasSearchTools := false
	hasReadFile := false
	for _, d := range initial {
		switch d.Function.Name {
		case "weather":
			hasWeather = true
		case "search_tools":
			hasSearchTools = true
		case "read_file":
			hasReadFile = true
		}
	}
	if hasWeather || !hasSearchTools || !hasReadFile {
		t.Fatalf("unexpected initial filtered tools: weather=%v search_tools=%v read_file=%v", hasWeather, hasSearchTools, hasReadFile)
	}

	// 通过 search_tools 解锁 weather
	res := a.executeTools(context.Background(), []ToolCall{
		{ID: "s1", Function: Function{Name: "search_tools", Arguments: `{"query":"weather"}`}},
	})
	if !strings.Contains(res[0].Message, "weather") {
		t.Fatalf("expected search_tools to return weather, got %s", res[0].Message)
	}

	after := a.GetToolDefinitions()
	unlocked := false
	for _, d := range after {
		if d.Function.Name == "weather" {
			unlocked = true
			break
		}
	}
	if !unlocked {
		t.Fatal("expected weather to be unlocked in GetToolDefinitions after search_tools")
	}
	if len(a.GetAllToolDefinitions()) != 4 {
		t.Fatalf("expected 4 total registered tools, got %d", len(a.GetAllToolDefinitions()))
	}
}

func TestPipelineParallelFanOutFanInAndReviewRework(t *testing.T) {
	var coderRound atomic.Int32
	var reviewRound atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		sysPrompt := ""
		userPrompt := ""
		for _, m := range req.Messages {
			if m.Role == "system" {
				sysPrompt = m.Content
			}
			if m.Role == "user" {
				userPrompt = m.Content
			}
		}

		var out string
		switch {
		case strings.Contains(sysPrompt, "信息调研专家"):
			out = "调研结论:" + userPrompt
		case strings.Contains(sysPrompt, "编程专家"):
			n := coderRound.Add(1)
			if n == 1 {
				out = "初版代码(缺边界检查)"
			} else {
				out = "修订版代码(已补全边界检查)"
			}
		case strings.Contains(sysPrompt, "审稿专家"):
			n := reviewRound.Add(1)
			if n == 1 {
				out = "[REJECT] 缺少边界检查，请补充。"
			} else {
				out = "[PASS] 边界检查完整，验收通过。"
			}
		default:
			out = "ok"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sseTextResponse(out)))
	}))
	defer srv.Close()

	a := NewAgent()
	a.TraceDir = t.TempDir()
	a.BaseUrl = srv.URL
	a.Model = "mock-free"
	if err := a.EnableMultiAgent(); err != nil {
		t.Fatal(err)
	}

	nodes := []PipelineNode{
		{ID: "r1", Role: "researcher", Task: "调研模块A"},
		{ID: "r2", Role: "researcher", Task: "调研模块B"},
		{
			ID:        "impl",
			Role:      "coder",
			Task:      "综合 {{r1}} 与 {{r2}} 实现功能",
			DependsOn: []string{"r1", "r2"},
			ReviewBy:  "reviewer",
			MaxRework: 2,
		},
	}

	res, err := a.RunPipeline(context.Background(), nodes)
	if err != nil {
		t.Fatalf("RunPipeline failed: %v", err)
	}
	if !res.AllPassed {
		t.Fatalf("expected AllPassed=true, got %+v", res)
	}
	impl := res.Nodes[2]
	if impl.ReworkRounds != 1 {
		t.Fatalf("expected 1 rework round, got %d", impl.ReworkRounds)
	}
	if !strings.Contains(impl.Output, "修订版代码") {
		t.Fatalf("expected revised output, got %q", impl.Output)
	}
	if !strings.Contains(impl.ReviewOutput, "[PASS]") {
		t.Fatalf("expected [PASS] review output, got %q", impl.ReviewOutput)
	}
}

func TestPipelineRejectsCyclicDAG(t *testing.T) {
	a := NewAgent()
	a.TraceDir = t.TempDir()
	_ = a.EnableMultiAgent()

	_, err := a.RunPipeline(context.Background(), []PipelineNode{
		{ID: "a", Role: "researcher", Task: "t1", DependsOn: []string{"b"}},
		{ID: "b", Role: "coder", Task: "t2", DependsOn: []string{"a"}},
	})
	if err == nil || !strings.Contains(err.Error(), "循环依赖") {
		t.Fatalf("expected cyclic dependency error, got %v", err)
	}
}

func TestUnlimitedMaxStepRunsPastOldLimit(t *testing.T) {
	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := int(step.Add(1))
		w.Header().Set("Content-Type", "text/event-stream")
		if cur <= 30 {
			argsJSON, _ := json.Marshal(map[string]int{"a": cur})
			callJSON, _ := json.Marshal(string(argsJSON))
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"read_file","arguments":` + string(callJSON) + `}}]}}]}` + "\n\n" + "data: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte(sseTextResponse("30 steps completed")))
	}))
	defer srv.Close()

	a := NewAgent()
	a.TraceDir = t.TempDir()
	a.BaseUrl = srv.URL
	a.Model = "mock-free"
	if a.MaxStep != 0 {
		t.Fatalf("expected default MaxStep=0 (unlimited), got %d", a.MaxStep)
	}
	ro := &countingTool{name: "read_file"}
	_ = a.Register(ro)

	out, err := a.Run(context.Background(), "run 30 steps")
	if err != nil {
		t.Fatalf("expected unlimited run to succeed, got err: %v", err)
	}
	if out != "30 steps completed" || ro.calls.Load() != 30 {
		t.Fatalf("expected 30 tool calls and completion, got out=%q calls=%d", out, ro.calls.Load())
	}
}

func TestAdaptiveStepsAndBudgetHookExtendLimit(t *testing.T) {
	// 1. AdaptiveSteps 自动扩容
	var step1 atomic.Int32
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := int(step1.Add(1))
		w.Header().Set("Content-Type", "text/event-stream")
		if cur <= 4 {
			argsJSON, _ := json.Marshal(map[string]int{"a": cur})
			callJSON, _ := json.Marshal(string(argsJSON))
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"read_file","arguments":` + string(callJSON) + `}}]}}]}` + "\n\n" + "data: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte(sseTextResponse("adaptive ok")))
	}))
	defer srv1.Close()

	a1 := NewAgent()
	a1.TraceDir = t.TempDir()
	a1.BaseUrl = srv1.URL
	a1.Model = "mock-free"
	a1.MaxStep = 2
	a1.AdaptiveSteps = true
	a1.StepExtendSize = 2
	_ = a1.Register(&countingTool{name: "read_file"})

	out1, err := a1.Run(context.Background(), "adaptive test")
	if err != nil || out1 != "adaptive ok" {
		t.Fatalf("expected adaptive extension to complete, got out=%q err=%v", out1, err)
	}

	// 2. OnStepBudgetReached 回调扩容
	var step2 atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := int(step2.Add(1))
		w.Header().Set("Content-Type", "text/event-stream")
		if cur <= 3 {
			argsJSON, _ := json.Marshal(map[string]int{"a": cur})
			callJSON, _ := json.Marshal(string(argsJSON))
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"read_file","arguments":` + string(callJSON) + `}}]}}]}` + "\n\n" + "data: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte(sseTextResponse("hook ok")))
	}))
	defer srv2.Close()

	a2 := NewAgent()
	a2.TraceDir = t.TempDir()
	a2.BaseUrl = srv2.URL
	a2.Model = "mock-free"
	a2.MaxStep = 2
	hookCalled := false
	a2.OnStepBudgetReached = func(currentStep, maxStep int) int {
		hookCalled = true
		return 2
	}
	_ = a2.Register(&countingTool{name: "read_file"})

	out2, err := a2.Run(context.Background(), "hook test")
	if err != nil || out2 != "hook ok" || !hookCalled {
		t.Fatalf("expected hook extension to complete, got out=%q err=%v hook=%v", out2, err, hookCalled)
	}
}

func TestUnlimitedMaxStepDoomLoopHardFuse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Tools []any `json:"tools"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "text/event-stream")
		if len(req.Tools) == 0 {
			_, _ = w.Write([]byte(sseTextResponse("fused wrap-up")))
			return
		}
		_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"read_file","arguments":"{\"a\":1}"}}]}}]}` + "\n\n" + "data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := NewAgent()
	a.TraceDir = t.TempDir()
	a.BaseUrl = srv.URL
	a.Model = "mock-free"
	a.MaxStep = 0
	_ = a.Register(&countingTool{name: "read_file"})

	out, err := a.Run(context.Background(), "stuck loop")
	if err != nil {
		t.Fatalf("expected doom-loop hard fuse soft wrap-up, got err: %v", err)
	}
	if out != "fused wrap-up" {
		t.Fatalf("expected fused wrap-up, got %q", out)
	}
}

func TestEventBusSubscribeUnsubscribeAndPanicIsolation(t *testing.T) {
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if cur == 1 || cur == 3 {
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"a\":1}"}}]}}]}` + "\n\n" + "data: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte(sseTextResponse("done")))
	}))
	defer srv.Close()

	a := NewAgent()
	a.TraceDir = t.TempDir()
	a.BaseUrl = srv.URL
	a.Model = "mock-free"
	_ = a.Register(&countingTool{name: "read_file"})

	// 1. 注册一个会 panic 的监听器，验证不会拖垮主循环
	unsubPanic := a.Subscribe(func(ev Event) {
		panic("bad subscriber")
	})
	defer unsubPanic()

	// 2. 注册正常监听器，验证统一收到 run_state / tool / trace
	seen := make(map[EventType]int)
	unsub := a.Subscribe(func(ev Event) {
		seen[ev.Type]++
	})

	if _, err := a.Run(context.Background(), "turn 1"); err != nil {
		t.Fatalf("Run failed despite panic isolation: %v", err)
	}
	if seen[EventRunState] == 0 || seen[EventTool] == 0 || seen[EventTrace] == 0 {
		t.Fatalf("expected run_state/tool/trace events, got %+v", seen)
	}

	// 3. 取消订阅后不再收到新事件
	unsub()
	beforeTotal := seen[EventRunState] + seen[EventTool] + seen[EventTrace]
	if _, err := a.Run(context.Background(), "turn 2"); err != nil {
		t.Fatalf("Run turn 2 failed: %v", err)
	}
	afterTotal := seen[EventRunState] + seen[EventTool] + seen[EventTrace]
	if afterTotal != beforeTotal {
		t.Fatalf("expected no events after unsubscribe, before=%d after=%d", beforeTotal, afterTotal)
	}
}
