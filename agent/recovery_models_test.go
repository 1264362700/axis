package agent

import (
	"agent/tool"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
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

// newFetchTestAgent 构造指向 mock 上游的 Agent，避免依赖真实环境变量。
func newFetchTestAgent(baseURL, apiKey string) *Agent {
	a := NewAgent()
	a.BaseUrl, a.defaultBaseURL = baseURL, baseURL
	a.ApiKey, a.defaultAPIKey = apiKey, apiKey
	return a
}

func TestFetchRemoteModelsStandardEnvelope(t *testing.T) {
	var gotPath, gotAuth, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotAccept = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Accept")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"model-a","owned_by":"vendor-a"},{"id":"model-b","name":"Model B"},{"id":"model-a"},{"id":"  "}]}`)
	}))
	defer srv.Close()

	a := newFetchTestAgent(srv.URL, "sk-secret-key")
	models, err := a.FetchRemoteModels(context.Background())
	if err != nil {
		t.Fatalf("FetchRemoteModels failed: %v", err)
	}
	if gotPath != "/v1/models" || gotAuth != "Bearer sk-secret-key" || gotAccept != "application/json" {
		t.Fatalf("unexpected request: path=%s auth=%s accept=%s", gotPath, gotAuth, gotAccept)
	}
	if len(models) != 2 || models[0].ID != "model-a" || models[1].ID != "model-b" {
		t.Fatalf("expected deduped ids [model-a model-b], got %+v", models)
	}
	if models[0].OwnedBy != "vendor-a" || models[1].Name != "Model B" {
		t.Fatalf("missing metadata: %+v", models)
	}
}

// BASE_URL 已包含 /v1 时不得重复拼接 /v1/v1/models。
func TestFetchRemoteModelsBaseURLWithV1(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = io.WriteString(w, `{"data":[{"id":"m1"}]}`)
	}))
	defer srv.Close()

	a := newFetchTestAgent(srv.URL+"/v1", "")
	if _, err := a.FetchRemoteModels(context.Background()); err != nil {
		t.Fatalf("FetchRemoteModels failed: %v", err)
	}
	if gotPath != "/v1/models" {
		t.Fatalf("expected /v1/models, got %s", gotPath)
	}
}

func TestFetchRemoteModelsCompatShapes(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"models field", `{"models":[{"id":"x"}]}`, "x"},
		{"top level array", `[{"id":"y"}]`, "y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			a := newFetchTestAgent(srv.URL, "")
			models, err := a.FetchRemoteModels(context.Background())
			if err != nil || len(models) != 1 || models[0].ID != tc.want {
				t.Fatalf("unexpected result: %+v err=%v", models, err)
			}
		})
	}
}

func TestFetchRemoteModelsErrorRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid key sk-secret-key"}`)
	}))
	defer srv.Close()

	a := newFetchTestAgent(srv.URL, "sk-secret-key")
	_, err := a.FetchRemoteModels(context.Background())
	if err == nil {
		t.Fatal("expected error for 401")
	}
	var apiErr *apiError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected apiError 401, got %v", err)
	}
	if strings.Contains(err.Error(), "sk-secret-key") || strings.Contains(apiErr.RawMsg, "sk-secret-key") {
		t.Fatalf("api key leaked: err=%s raw=%s", err.Error(), apiErr.RawMsg)
	}
	if !strings.Contains(apiErr.RawMsg, "***MASKED***") {
		t.Fatalf("expected masked marker, got %s", apiErr.RawMsg)
	}
}

func TestFetchRemoteModelsBadResponses(t *testing.T) {
	for _, body := range []string{"", "not-json"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, body)
		}))
		a := newFetchTestAgent(srv.URL, "")
		if _, err := a.FetchRemoteModels(context.Background()); err == nil {
			t.Fatalf("expected error for body %q", body)
		}
		srv.Close()
	}
	a := NewAgent()
	a.BaseUrl, a.defaultBaseURL = "", ""
	if _, err := a.FetchRemoteModels(context.Background()); err == nil || !strings.Contains(err.Error(), "BASE_URL") {
		t.Fatalf("expected BASE_URL error, got %v", err)
	}
}

func TestFetchRemoteModelsCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var sb strings.Builder
		sb.WriteString(`{"data":[`)
		for i := 0; i < maxRemoteModels+50; i++ {
			if i > 0 {
				sb.WriteString(",")
			}
			sb.WriteString(`{"id":"m`)
			sb.WriteString(strconv.Itoa(i))
			sb.WriteString(`"}`)
		}
		sb.WriteString(`]}`)
		_, _ = io.WriteString(w, sb.String())
	}))
	defer srv.Close()
	a := newFetchTestAgent(srv.URL, "")
	models, err := a.FetchRemoteModels(context.Background())
	if err != nil || len(models) != maxRemoteModels {
		t.Fatalf("expected cap %d, got len=%d err=%v", maxRemoteModels, len(models), err)
	}
}
