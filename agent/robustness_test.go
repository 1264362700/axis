package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAttachmentNonImageJSONSentAsTextNotImageURL(t *testing.T) {
	var capturedBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		capturedBody = string(b)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"已解析JSON附件"}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL

	jsonPayload := `{"hello":"world","count":42}`
	dataURI := "data:application/json;base64," + base64.StdEncoding.EncodeToString([]byte(jsonPayload))
	out, err := a.RunWithAttachments(context.Background(), "帮我看看这个配置", []Attachment{
		{Name: "config.json", Mime: "application/json", Base64: dataURI},
	})
	if err != nil {
		t.Fatalf("RunWithAttachments failed: %v", err)
	}
	if out != "已解析JSON附件" {
		t.Fatalf("unexpected output: %q", out)
	}
	if strings.Contains(capturedBody, "image_url") {
		t.Fatalf("non-image application/json must NOT be sent as image_url, body=%s", capturedBody)
	}
	if !strings.Contains(capturedBody, "config.json") || !strings.Contains(capturedBody, "hello") || !strings.Contains(capturedBody, "42") {
		t.Fatalf("expected decoded JSON content in request body, got %s", capturedBody)
	}
}

func TestAttachmentImageSentAsImageURLAndAutoDowngradesOn400(t *testing.T) {
	var attempts atomic.Int32
	var sawImageURLOnAttempt1 atomic.Bool
	var sawFallbackTextOnAttempt2 atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodyStr := string(b)
		cur := attempts.Add(1)
		if cur == 1 {
			if strings.Contains(bodyStr, "image_url") {
				sawImageURLOnAttempt1.Store(true)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Provider returned error","code":400,"metadata":{"raw":"{\"error\":{\"message\":\"unsupported media type: image_url not supported\"}}"}},"user_id":"org_secret_user_123"}`))
			return
		}
		if !strings.Contains(bodyStr, "image_url") && strings.Contains(bodyStr, "不支持直接解析该二进制/图片内容") {
			sawFallbackTextOnAttempt2.Store(true)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"已降级继续回答"}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL

	pngURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("fakepngbytes"))
	out, err := a.RunWithAttachments(context.Background(), "分析图片", []Attachment{
		{Name: "shot.png", Mime: "image/png", Base64: pngURI},
	})
	if err != nil {
		t.Fatalf("expected auto-downgrade retry to succeed, got err=%v", err)
	}
	if out != "已降级继续回答" {
		t.Fatalf("unexpected output: %q", out)
	}
	if attempts.Load() != 2 || !sawImageURLOnAttempt1.Load() || !sawFallbackTextOnAttempt2.Load() {
		t.Fatalf("unexpected retry behavior: attempts=%d img1=%v fallback2=%v", attempts.Load(), sawImageURLOnAttempt1.Load(), sawFallbackTextOnAttempt2.Load())
	}
}

func TestFriendlyAPIErrorHidesUserIDAndRawJSON(t *testing.T) {
	raw := `{"error":{"message":"Provider returned error","code":400,"metadata":{"raw":"{\"error\":{\"code\":null,\"message\":\"unsupported media type at input[1].content[1]: application/json. Supported: JPEG, PNG, GIF, WebP, ICO.\",\"type\":\"invalid_request_error\"}}","provider_name":"Meta","is_byok":false}},"user_id":"org_2uwFc1szZKyZweUX7pX97kXQf2O"}`
	friendly := formatFriendlyAPIError(400, raw)
	if strings.Contains(friendly, "org_2uwFc1szZKyZweUX7pX97kXQf2O") || strings.Contains(friendly, "user_id") || strings.Contains(friendly, `\"error\"`) {
		t.Fatalf("friendly error leaked sensitive/raw JSON fields: %q", friendly)
	}
	if !strings.Contains(friendly, "unsupported media type") {
		t.Fatalf("expected extracted clean reason, got %q", friendly)
	}
}

func TestBuildOpenAIEndpointNoDoubleV1(t *testing.T) {
	cases := []struct {
		base string
		path string
		want string
	}{
		{"https://api.openai.com", "/v1/chat/completions", "https://api.openai.com/v1/chat/completions"},
		{"https://api.openai.com/", "/v1/chat/completions", "https://api.openai.com/v1/chat/completions"},
		{"https://openrouter.ai/api/v1", "/v1/chat/completions", "https://openrouter.ai/api/v1/chat/completions"},
		{"https://openrouter.ai/api/v1/", "/v1/embeddings", "https://openrouter.ai/api/v1/embeddings"},
	}
	for _, tc := range cases {
		if got := buildOpenAIEndpoint(tc.base, tc.path); got != tc.want {
			t.Fatalf("buildOpenAIEndpoint(%q, %q) = %q, want %q", tc.base, tc.path, got, tc.want)
		}
	}
}

func TestOpenAIMessageNormalizesEmptyToolCallArguments(t *testing.T) {
	m := Message{
		Role: "assistant",
		ToolCalls: []ToolCall{
			{ID: "c1", Type: "function", Function: Function{Name: "list_dir", Arguments: "  "}},
		},
	}
	encoded, err := json.Marshal(m.openAIMessage(false))
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	if !strings.Contains(string(encoded), `"arguments":"{}"`) {
		t.Fatalf("expected empty arguments normalized to {}, got %s", string(encoded))
	}
	// 原对象不被原地篡改
	if m.ToolCalls[0].Function.Arguments != "  " {
		t.Fatalf("expected original slice not mutated")
	}
}

func TestMaxStepGracefulWrapUpSummarizesInsteadOfError(t *testing.T) {
	st := &confirmTool{name: "list_dir"}
	var round atomic.Int32
	var wrapUpHadNoTools atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		cur := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if cur <= 2 {
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c` + string(rune('0'+cur)) + `","type":"function","function":{"name":"list_dir","arguments":"{}"}}]}}]}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		// 第 3 次请求应是软着陆总结请求（禁用工具且包含软着陆提示）
		bodyStr := string(b)
		if !strings.Contains(bodyStr, `"tools"`) && strings.Contains(bodyStr, "步数上限软着陆") {
			wrapUpHadNoTools.Store(true)
		}
		_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"已汇总前两步探索结果。"}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	a.MaxStep = 2
	_ = a.Register(st)

	out, err := a.Run(context.Background(), "持续探索")
	if err != nil {
		t.Fatalf("expected graceful wrap-up without error, got %v", err)
	}
	if !wrapUpHadNoTools.Load() {
		t.Fatal("expected final wrap-up request to disable tools and include wrap-up system prompt")
	}
	if out != "已汇总前两步探索结果。" {
		t.Fatalf("unexpected wrap-up output: %q", out)
	}
}

func TestDoomLoopDetectsABABAlternatingCycle(t *testing.T) {
	stA := &confirmTool{name: "list_dir"}
	stB := &confirmTool{name: "read_file"}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, stA, stB)
	a.MaxStep = 6

	callA := toolRound(ToolCall{ID: "ca", Function: Function{Name: "list_dir", Arguments: "{}"}})
	callB := toolRound(ToolCall{ID: "cb", Function: Function{Name: "read_file", Arguments: `{"path":"a.go"}`}})
	llm.rounds = []string{
		callA, callB, callA, callB,
		`data: {"choices":[{"index":0,"delta":{"content":"已收敛"}}]}`,
	}

	if _, err := a.Run(context.Background(), "go"); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	found := false
	for _, m := range a.Messages {
		if m.Role == "system" && strings.Contains(m.Message, "交替循环") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected A-B-A-B alternating cycle correction message")
	}
}

func TestConsecutiveToolErrorRoundsInjectCorrection(t *testing.T) {
	ft := &flakyTool{name: "list_dir", failMax: 10, failErr: errors.New("permission denied")}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, ft)
	a.MaxStep = 6
	a.ToolMaxRetries = 0

	call1 := toolRound(ToolCall{ID: "c1", Function: Function{Name: "list_dir", Arguments: `{"path":"a"}`}})
	call2 := toolRound(ToolCall{ID: "c2", Function: Function{Name: "list_dir", Arguments: `{"path":"b"}`}})
	call3 := toolRound(ToolCall{ID: "c3", Function: Function{Name: "list_dir", Arguments: `{"path":"c"}`}})
	llm.rounds = []string{
		call1, call2, call3,
		`data: {"choices":[{"index":0,"delta":{"content":"说明阻塞原因"}}]}`,
	}

	if _, err := a.Run(context.Background(), "go"); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	found := false
	for _, m := range a.Messages {
		if m.Role == "system" && strings.Contains(m.Message, "连续多轮执行失败") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected consecutive tool error brake message")
	}
}
