package agent

import (
	"agent/tool"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type panicTool struct {
	name       string
	alwaysFail bool
	calls      atomic.Int32
}

func (p *panicTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: p.name, Description: "panics on execute"}
}

func (p *panicTool) Execute(ctx context.Context, argument string) (string, error) {
	n := p.calls.Add(1)
	if p.alwaysFail || n == 1 {
		panic("nil pointer dereference in tool")
	}
	return "fixed ok", nil
}

func TestToolPanicRecoveredAndFedBackToModelForSelfCorrection(t *testing.T) {
	pt := &panicTool{name: "list_dir", alwaysFail: false}
	var round atomic.Int32
	var sawPanicFeedback atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cur := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")

		switch cur {
		case 1:
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"list_dir","arguments":"{\"path\":\"bad\"}"}}]}}]}` + "\n\n"))
		case 2:
			if strings.Contains(string(body), "内部异常") && strings.Contains(string(body), "纠错") {
				sawPanicFeedback.Store(true)
			}
			// 模型分析后换参数重试
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c2","type":"function","function":{"name":"list_dir","arguments":"{\"path\":\".\"}"}}]}}]}` + "\n\n"))
		default:
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"已自动修正参数并完成任务"}}]}` + "\n\n"))
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	_ = a.Register(pt)

	out, err := a.Run(context.Background(), "列出文件")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !sawPanicFeedback.Load() {
		t.Fatal("expected intercepted panic feedback to be sent to model")
	}
	if pt.calls.Load() != 2 {
		t.Fatalf("expected 2 tool calls (1 panic + 1 self-corrected retry), got %d", pt.calls.Load())
	}
	if strings.Contains(strings.ToLower(out), "panic") || !strings.Contains(out, "已自动修正参数并完成任务") {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestToolPanicCannotBeFixedModelExplainsHonestly(t *testing.T) {
	pt := &panicTool{name: "list_dir", alwaysFail: true}
	var round atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cur := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")

		if cur == 1 {
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"list_dir","arguments":"{}"}}]}}]}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		if strings.Contains(string(body), "内部异常") {
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"当前工具运行环境存在内部故障，无法完成目录读取。"}}]}` + "\n\n"))
		} else {
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"missing feedback"}}]}` + "\n\n"))
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	_ = a.Register(pt)

	out, err := a.Run(context.Background(), "读取目录")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if strings.Contains(strings.ToLower(out), "panic") {
		t.Fatalf("output should never leak raw panic: %q", out)
	}
	if !strings.Contains(out, "无法完成") {
		t.Fatalf("expected honest explanation, got %q", out)
	}
}

func TestParseAvailableModelsKeepsOnlyFreeByDefault(t *testing.T) {
	selected, models := parseAvailableModels(
		"gpt-4o",
		"gpt-4o,deepseek/deepseek-r1:free,claude-3-5-sonnet-latest,qwen/qwen3-coder:FREE",
	)
	if selected != "deepseek/deepseek-r1:free" {
		t.Fatalf("expected first free model selected, got %q", selected)
	}
	if len(models) != 2 || models[0] != "deepseek/deepseek-r1:free" || models[1] != "qwen/qwen3-coder:FREE" {
		t.Fatalf("expected only free models, got %v", models)
	}

	// 若 primary 本身就是 free，则优先选中 primary
	selected2, models2 := parseAvailableModels("google/gemini-2.0-flash-exp:free", "deepseek/deepseek-r1:free,gpt-4o")
	if selected2 != "google/gemini-2.0-flash-exp:free" || len(models2) != 2 {
		t.Fatalf("unexpected primary free selection: selected=%q models=%v", selected2, models2)
	}

	// 若配置中完全没有 free 模型，但指定了 primary，则保留 primary 作为兜底（不注入付费预设）
	selected3, models3 := parseAvailableModels("my-local-model", "")
	if selected3 != "my-local-model" || len(models3) != 1 || models3[0] != "my-local-model" {
		t.Fatalf("unexpected fallback when no free model present: selected=%q models=%v", selected3, models3)
	}
}

func TestAddModelCustomURLAndSwitchBack(t *testing.T) {
	var hitDefault atomic.Int32
	var hitCustom atomic.Int32

	defaultSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitDefault.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"from-default"}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer defaultSrv.Close()

	customSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-custom-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		hitCustom.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"from-custom"}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer customSrv.Close()

	a := newTestAgent(t)
	a.Model = "default:free"
	a.AvailableModels = []string{"default:free"}
	a.BaseUrl = defaultSrv.URL
	a.ApiKey = "sk-default"
	a.defaultBaseURL = defaultSrv.URL
	a.defaultAPIKey = "sk-default"

	if err := a.AddModel(ModelEndpoint{
		Model:   "local-llama3",
		BaseURL: customSrv.URL + "/",
		APIKey:  "sk-custom-secret",
	}); err != nil {
		t.Fatalf("AddModel failed: %v", err)
	}

	// 验证无效 URL 被拦截
	if err := a.AddModel(ModelEndpoint{Model: "bad", BaseURL: "ftp://invalid"}); err == nil {
		t.Fatal("expected error for invalid URL scheme")
	}

	// 验证 GetModelEndpoints 不泄漏 APIKey 明文
	eps := a.GetModelEndpoints()
	foundCustom := false
	for _, ep := range eps {
		if ep.Model == "local-llama3" {
			foundCustom = true
			if ep.APIKey != "" || !ep.HasAPIKey || !ep.Custom || ep.BaseURL != customSrv.URL {
				t.Fatalf("unexpected masked endpoint: %+v", ep)
			}
		}
	}
	if !foundCustom {
		t.Fatalf("expected custom model in endpoints, got %+v", eps)
	}

	// 切换到自定义模型端点
	if err := a.SetModel("local-llama3"); err != nil {
		t.Fatalf("SetModel custom failed: %v", err)
	}
	out1, err := a.Run(context.Background(), "hi")
	if err != nil || out1 != "from-custom" || hitCustom.Load() != 1 {
		t.Fatalf("expected request to hit custom URL, out=%q err=%v hits=%d", out1, err, hitCustom.Load())
	}

	// 切回默认模型时应自动还原默认 BaseURL 与 APIKey
	if err := a.SetModel("default:free"); err != nil {
		t.Fatalf("SetModel default failed: %v", err)
	}
	out2, err := a.Run(context.Background(), "hi again")
	if err != nil || out2 != "from-default" || hitDefault.Load() != 1 {
		t.Fatalf("expected request to revert to default URL, out=%q err=%v hits=%d", out2, err, hitDefault.Load())
	}
}
