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
	"unicode/utf8"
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

func TestParseAvailableModelsKeepsAllConfiguredModels(t *testing.T) {
	selected, models := parseAvailableModels(
		"gpt-4o",
		"gpt-4o,deepseek/deepseek-r1:free,claude-3-5-sonnet-latest,qwen/qwen3-coder:FREE",
	)
	if selected != "gpt-4o" {
		t.Fatalf("expected primary model selected, got %q", selected)
	}
	want := []string{"gpt-4o", "deepseek/deepseek-r1:free", "claude-3-5-sonnet-latest", "qwen/qwen3-coder:FREE"}
	if len(models) != len(want) {
		t.Fatalf("expected %d models, got %v", len(want), models)
	}
	for i, w := range want {
		if models[i] != w {
			t.Fatalf("models[%d] = %q, want %q", i, models[i], w)
		}
	}

	// primary 为空时，选中 MODELS 列表第一个模型
	selected2, models2 := parseAvailableModels("", "deepseek-chat, gpt-4o, deepseek-chat")
	if selected2 != "deepseek-chat" || len(models2) != 2 || models2[0] != "deepseek-chat" || models2[1] != "gpt-4o" {
		t.Fatalf("unexpected selection without primary: selected=%q models=%v", selected2, models2)
	}

	// 仅指定 primary 时保留 primary
	selected3, models3 := parseAvailableModels("my-local-model", "")
	if selected3 != "my-local-model" || len(models3) != 1 || models3[0] != "my-local-model" {
		t.Fatalf("unexpected single primary result: selected=%q models=%v", selected3, models3)
	}

	// 全空返回空
	selected4, models4 := parseAvailableModels("", "")
	if selected4 != "" || len(models4) != 0 {
		t.Fatalf("expected empty result, got selected=%q models=%v", selected4, models4)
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

func TestFetchAndSyncRemoteModels(t *testing.T) {
	var hitPath string
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if r.Header.Get("X-Fail") == "1" {
			http.Error(w, "upstream down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"},{"id":"claude-3-7-sonnet"},{"id":"gpt-4o"}],"models":[{"name":"ollama-llama3"}]}`))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.Model = "local-model"
	a.AvailableModels = []string{"local-model"}

	// 空 BASE_URL 报错
	a.BaseUrl = ""
	a.defaultBaseURL = ""
	if _, err := a.FetchRemoteModels(context.Background()); err == nil {
		t.Fatal("expected error when BASE_URL is empty")
	}

	// BaseUrl 含 /v1 时不重复拼接 /v1/v1
	a.BaseUrl = srv.URL + "/v1"
	a.defaultBaseURL = srv.URL + "/v1"
	a.ApiKey = "sk-remote-test"
	a.defaultAPIKey = "sk-remote-test"

	fetched, err := a.FetchRemoteModels(context.Background())
	if err != nil {
		t.Fatalf("FetchRemoteModels failed: %v", err)
	}
	if hitPath != "/v1/models" {
		t.Fatalf("expected /v1/models, got %q", hitPath)
	}
	if gotAuth != "Bearer sk-remote-test" {
		t.Fatalf("expected Bearer auth header, got %q", gotAuth)
	}
	if len(fetched) != 3 || fetched[0] != "claude-3-7-sonnet" || fetched[1] != "gpt-4o" || fetched[2] != "ollama-llama3" {
		t.Fatalf("unexpected fetched models: %v", fetched)
	}

	// SyncRemoteModels 增量合并并保留原有模型
	merged, err := a.SyncRemoteModels(context.Background())
	if err != nil {
		t.Fatalf("SyncRemoteModels failed: %v", err)
	}
	if len(merged) != 4 || merged[0] != "local-model" {
		t.Fatalf("unexpected merged models: %v", merged)
	}

	// 上游 500 返回错误（含 API Key 脱敏与多字节 UTF-8 截断校验）
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream error: invalid key sk-remote-test "+strings.Repeat("错", 220), http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	a.BaseUrl = errSrv.URL
	a.defaultBaseURL = errSrv.URL
	_, err = a.FetchRemoteModels(context.Background())
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("expected HTTP 500 error, got %v", err)
	}
	if strings.Contains(err.Error(), "sk-remote-test") {
		t.Fatalf("expected API key to be redacted from error, got %v", err)
	}
	if !strings.Contains(err.Error(), "***MASKED***") {
		t.Fatalf("expected masked placeholder in error, got %v", err)
	}
	if !utf8.ValidString(err.Error()) {
		t.Fatalf("expected valid UTF-8 in truncated error, got %q", err.Error())
	}
}

func TestModelStorePersistence(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "models.json")

	remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"remote-model-1"},{"id":"remote-model-2"}]}`))
	}))
	defer remoteSrv.Close()

	a := newTestAgent(t)
	a.Model = "base-model"
	a.AvailableModels = []string{"base-model"}
	a.BaseUrl = remoteSrv.URL
	a.defaultBaseURL = remoteSrv.URL
	a.ApiKey = "sk-base"
	a.defaultAPIKey = "sk-base"

	// 初始文件不存在时不报错
	if err := a.EnableModelStore(storePath); err != nil {
		t.Fatalf("EnableModelStore on missing file failed: %v", err)
	}

	// 1. AddModel 自动落盘
	if err := a.AddModel(ModelEndpoint{
		Model:   "custom-deepseek",
		BaseURL: "https://custom.example.com/v1",
		APIKey:  "sk-custom-secret",
	}); err != nil {
		t.Fatalf("AddModel failed: %v", err)
	}

	// 同名更新且 HasAPIKey=true, APIKey="" 时应保留原有 APIKey
	if err := a.AddModel(ModelEndpoint{
		Model:     "custom-deepseek",
		BaseURL:   "https://custom2.example.com/v1",
		HasAPIKey: true,
	}); err != nil {
		t.Fatalf("AddModel update failed: %v", err)
	}

	// 2. SyncRemoteModels 自动合并并落盘
	if _, err := a.SyncRemoteModels(context.Background()); err != nil {
		t.Fatalf("SyncRemoteModels failed: %v", err)
	}

	// 3. SetModel / RemoveModel 自动落盘
	if err := a.SetModel("custom-deepseek"); err != nil {
		t.Fatalf("SetModel failed: %v", err)
	}
	if !a.RemoveModel("remote-model-2") {
		t.Fatalf("expected RemoveModel to succeed")
	}

	// 验证磁盘文件存在
	raw, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("expected persisted file to exist: %v", err)
	}
	if !strings.Contains(string(raw), `"custom-deepseek"`) || strings.Contains(string(raw), `"remote-model-2"`) {
		t.Fatalf("unexpected persisted file content: %s", raw)
	}

	// 4. FetchRemoteModelsFrom 支持对任意自定义端点拉取
	customList, err := a.FetchRemoteModelsFrom(context.Background(), remoteSrv.URL, "sk-other")
	if err != nil || len(customList) != 2 {
		t.Fatalf("FetchRemoteModelsFrom failed: list=%v err=%v", customList, err)
	}

	// 5. 新建 Agent 启用同一 storePath，验证完整恢复
	a2 := newTestAgent(t)
	a2.Model = "env-new-model"
	a2.AvailableModels = []string{"env-new-model"}
	a2.BaseUrl = "https://env-default.example.com"
	a2.defaultBaseURL = "https://env-default.example.com"
	a2.ApiKey = "sk-env"
	a2.defaultAPIKey = "sk-env"

	if err := a2.EnableModelStore(storePath); err != nil {
		t.Fatalf("second EnableModelStore failed: %v", err)
	}
	if a2.Model != "custom-deepseek" {
		t.Fatalf("expected restored current model custom-deepseek, got %q", a2.Model)
	}
	if a2.BaseUrl != "https://custom2.example.com/v1" || a2.ApiKey != "sk-custom-secret" {
		t.Fatalf("expected restored custom endpoint & preserved api key, got url=%q key=%q", a2.BaseUrl, a2.ApiKey)
	}
	// 既保留持久化模型，也合并进环境变量新模型
	models2 := a2.GetModels()
	joined := strings.Join(models2, ",")
	for _, want := range []string{"base-model", "custom-deepseek", "remote-model-1", "env-new-model"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in restored models %v", want, models2)
		}
	}
	if strings.Contains(joined, "remote-model-2") {
		t.Fatalf("removed model remote-model-2 should not reappear: %v", models2)
	}
}
