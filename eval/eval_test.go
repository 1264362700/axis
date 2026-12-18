package eval

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	agent2 "agent/agent"
	"agent/tool"
)

type mockEchoTool struct{}

func (m *mockEchoTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: "echo_tool", Description: "echo"}
}
func (m *mockEchoTool) Execute(_ context.Context, arg string) (string, error) {
	return "echo:" + arg, nil
}

func TestRunSuiteDeterministicMock(t *testing.T) {
	var callNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		idx := callNum.Add(1)
		switch idx {
		case 1:
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"direct-answer\"}}],\"usage\":{\"total_tokens\":10}}\n\n"))
		case 2:
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"echo_tool\",\"arguments\":\"{\\\"x\\\":1}\"}}]}}]}\n\n"))
		default:
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"tool-verified\"}}],\"usage\":{\"total_tokens\":20}}\n\n"))
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	cases := []EvalCase{
		{Name: "basic-reply", Prompt: "hi", ExpectSubstring: "direct-answer"},
		{Name: "tool-call-reply", Prompt: "run echo", ExpectSubstring: "tool-verified"},
	}

	report := RunSuite(context.Background(), cases, func(_ EvalCase) *agent2.Agent {
		ag := agent2.NewAgent()
		ag.Model = "mock"
		ag.ApiKey = "test"
		ag.BaseUrl = srv.URL
		_ = ag.Register(&mockEchoTool{})
		return ag
	})

	if report.Total != 2 || report.Passed != 2 || report.PassRate != 1.0 {
		t.Fatalf("expected 2/2 passed, got: %+v", report)
	}
}
