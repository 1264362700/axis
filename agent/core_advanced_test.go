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
