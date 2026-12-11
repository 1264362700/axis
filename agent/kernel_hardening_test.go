package agent

import (
	"agent/tool"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type slowOrFastTool struct {
	name  string
	sleep time.Duration
}

func (s *slowOrFastTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: s.name, Description: "test tool"}
}

func (s *slowOrFastTool) Execute(ctx context.Context, argument string) (string, error) {
	if s.sleep <= 0 {
		return "fast ok", nil
	}
	select {
	case <-time.After(s.sleep):
		return "slow ok", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

type flakyTool struct {
	name     string
	attempts atomic.Int32
	failErr  error
	failMax  int32
}

func (f *flakyTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: f.name, Description: "flaky test tool"}
}

func (f *flakyTool) Execute(ctx context.Context, argument string) (string, error) {
	n := f.attempts.Add(1)
	if n <= f.failMax {
		return "", f.failErr
	}
	return "recovered ok", nil
}

func TestSingleToolTimeoutIsolation(t *testing.T) {
	slow := &slowOrFastTool{name: "slow_read", sleep: 2 * time.Second}
	fast := &slowOrFastTool{name: "fast_read", sleep: 0}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, slow, fast)
	a.ToolTimeout = 120 * time.Millisecond

	llm.rounds = []string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"slow_read","arguments":"{}"}},{"index":1,"id":"c2","type":"function","function":{"name":"fast_read","arguments":"{}"}}]}}]}` + "\n\ndata: [DONE]\n\n",
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"}}]}\n\ndata: [DONE]\n\n",
	}

	start := time.Now()
	out, err := a.Run(context.Background(), "run both")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out != "done" {
		t.Fatalf("expected done, got %q", out)
	}
	if elapsed > 1200*time.Millisecond {
		t.Fatalf("expected isolated single-tool timeout (<1.2s), took %v", elapsed)
	}

	var sawSlowTimeout, sawFastOK bool
	for _, m := range a.Messages {
		if m.Role == "tool" && m.ToolCallID == "c1" && strings.Contains(m.Message, "context deadline exceeded") {
			sawSlowTimeout = true
		}
		if m.Role == "tool" && m.ToolCallID == "c2" && m.Message == "fast ok" {
			sawFastOK = true
		}
	}
	if !sawSlowTimeout || !sawFastOK {
		t.Fatalf("expected slow timeout + fast ok, got messages=%+v", a.Messages)
	}
}

func TestReadOnlyToolTransientRetry(t *testing.T) {
	// 1. L0 只读工具遇到瞬态错误应自动重试并成功
	ro := &flakyTool{name: "list_dir", failMax: 1, failErr: errors.New("HTTP 503 temporary error")}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, ro)
	a.ToolMaxRetries = 1
	llm.rounds = []string{
		toolRound(ToolCall{ID: "c1", Function: Function{Name: "list_dir", Arguments: "{}"}}),
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n",
	}
	if _, err := a.Run(context.Background(), "list"); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if ro.attempts.Load() != 2 {
		t.Fatalf("expected 2 attempts for transient L0 error, got %d", ro.attempts.Load())
	}

	// 2. 高风险写工具（L1/L2）即使遇到瞬态错误也绝不重试
	wr := &flakyTool{name: "write_file", failMax: 5, failErr: errors.New("HTTP 503 temporary error")}
	llm2 := &scriptedLLM{}
	a2 := newScriptedAgent(t, llm2, wr)
	a2.ToolMaxRetries = 2
	_ = a2.SetPermissionMode(PermissionAuto)
	llm2.rounds = []string{
		toolRound(ToolCall{ID: "c2", Function: Function{Name: "write_file", Arguments: `{"path":"a.txt","content":"hi"}`}}),
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n",
	}
	if _, err := a2.Run(context.Background(), "write"); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if wr.attempts.Load() != 1 {
		t.Fatalf("expected risky tool write_file NOT to retry, got %d attempts", wr.attempts.Load())
	}

	// 3. context.Canceled 绝不重试
	canceled := &flakyTool{name: "list_dir", failMax: 5, failErr: context.Canceled}
	llm3 := &scriptedLLM{}
	a3 := newScriptedAgent(t, llm3, canceled)
	a3.ToolMaxRetries = 2
	llm3.rounds = []string{
		toolRound(ToolCall{ID: "c3", Function: Function{Name: "list_dir", Arguments: "{}"}}),
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n",
	}
	if _, err := a3.Run(context.Background(), "list"); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if canceled.attempts.Load() != 1 {
		t.Fatalf("expected context.Canceled NOT to retry, got %d attempts", canceled.attempts.Load())
	}
}

func TestInLoopDynamicContextTrimNoOrphanTools(t *testing.T) {
	var sawSummary atomic.Bool
	var callNum atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		// 非流式请求来自 Summarizer.Summarize
		if n == 4 {
			// 第 4 次请求可能是 Summarizer（因为第 3 步前触发了压缩）
		}
		w.Header().Set("Content-Type", "application/json")
		// 检查是否非流式摘要请求
		if r.Header.Get("Accept") == "" {
			// 统一根据请求轮次返回：如果是 stream=false 返回 CatResponse，否则 SSE
		}
		// 简单按轮次：我们用 scripted 或直接读 body 判断 stream
		var req map[string]any
		_ = http.MaxBytesReader(w, r.Body, 1<<20)
		buf := new(strings.Builder)
		tmp := make([]byte, 4096)
		for {
			k, err := r.Body.Read(tmp)
			if k > 0 {
				buf.Write(tmp[:k])
			}
			if err != nil {
				break
			}
		}
		bodyStr := buf.String()
		if !strings.Contains(bodyStr, `"stream":true`) {
			sawSummary.Store(true)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"已压缩前序工具探索结果。"}}]}`))
			return
		}
		_ = req
		w.Header().Set("Content-Type", "text/event-stream")
		if n <= 3 {
			id := "call_" + string(rune('0'+n))
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"` + id + `","type":"function","function":{"name":"big_tool","arguments":"{}"}}]}}]}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"最终完成\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	big := &slowOrFastTool{name: "big_tool"}
	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	a.MaxContextTokens = 400
	a.MaxHistory = 4
	_ = a.Register(&bigPayloadTool{name: big.name, payload: strings.Repeat("A", 900)})

	out, err := a.Run(context.Background(), "多步工具任务")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out != "最终完成" {
		t.Fatalf("expected 最终完成, got %q", out)
	}
	if !sawSummary.Load() {
		t.Fatal("expected in-loop TrimWithSummary to trigger when token budget exceeded")
	}
	// 验证系统消息之后没有紧跟孤儿 tool 消息
	for i := 1; i < len(a.Messages); i++ {
		if a.Messages[i].Role == "tool" && a.Messages[i-1].Role != "assistant" && a.Messages[i-1].Role != "tool" {
			t.Fatalf("found orphan tool message at index %d: %+v", i, a.Messages)
		}
	}
}

type bigPayloadTool struct {
	name    string
	payload string
}

func (b *bigPayloadTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: b.name, Description: "returns large payload"}
}

func (b *bigPayloadTool) Execute(ctx context.Context, argument string) (string, error) {
	return b.payload, nil
}

func TestSubAgentInheritsSecurityAndInterruptContext(t *testing.T) {
	a := newTestAgent(t)
	a.WorkDir = filepath.Join(t.TempDir(), "ws")
	a.AuditLogPath = filepath.Join(t.TempDir(), "audit.jsonl")
	a.ToolTimeout = 5 * time.Second
	a.ToolMaxRetries = 2
	_ = a.SetPermissionMode(PermissionReadOnly)
	a.AllowToolForSession("read_file")
	a.OnToolConfirmWithContext = func(ctx context.Context, call ToolCall) (bool, string) {
		return false, "blocked"
	}

	child, err := a.newChildAgentWithConfig("coder prompt", []string{"write_file"})
	if err != nil {
		t.Fatalf("newChildAgentWithConfig failed: %v", err)
	}
	if child.WorkDir != a.WorkDir || child.AuditLogPath != a.AuditLogPath {
		t.Fatalf("expected WorkDir & AuditLogPath inherited, got WorkDir=%q AuditLogPath=%q", child.WorkDir, child.AuditLogPath)
	}
	if child.GetPermissionMode() != PermissionReadOnly {
		t.Fatalf("expected PermissionReadOnly inherited, got %s", child.GetPermissionMode())
	}
	if !child.isSessionAllowed("read_file") {
		t.Fatal("expected sessionAllowed inherited")
	}
	if child.OnToolConfirmWithContext == nil {
		t.Fatal("expected OnToolConfirmWithContext inherited")
	}
	if child.ToolTimeout != 5*time.Second || child.ToolMaxRetries != 2 {
		t.Fatalf("expected ToolTimeout/ToolMaxRetries inherited, got %v / %d", child.ToolTimeout, child.ToolMaxRetries)
	}
}
