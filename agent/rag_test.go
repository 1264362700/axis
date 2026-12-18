package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChunkText(t *testing.T) {
	chunks := chunkText("第一段。\n\n第二段内容比较长。\n\n第三段。", "test.md")
	if len(chunks) != 3 {
		t.Fatalf("expected 3 chunks, got %d", len(chunks))
	}
	long := strings.Repeat("字", 1000)
	chunks = chunkText(long, "long.md")
	if len(chunks) < 2 {
		t.Fatalf("long text should split into multiple chunks, got %d", len(chunks))
	}
	for _, c := range chunks {
		if len(c.Text) == 0 {
			t.Fatalf("empty chunk text")
		}
		// UTF-8 安全：不应出现替换字符
		if strings.ContainsRune(c.Text, '�') {
			t.Fatalf("chunk contains invalid UTF-8 cut")
		}
	}
}

func TestRAGTFIDFSearch(t *testing.T) {
	dir := t.TempDir()
	weather := "# 天气\n\n今天晴天，适合外出散步，气温二十度。\n\n明天下雨，记得带伞。"
	code := "# 编程\n\nGo 语言适合构建高并发服务，goroutine 轻量高效。\n\nPython 适合快速原型开发。"
	if err := os.WriteFile(filepath.Join(dir, "weather.md"), []byte(weather), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "code.md"), []byte(code), 0644); err != nil {
		t.Fatal(err)
	}

	store := NewRAGStore(nil)
	store.UseTFIDF = true
	n, err := store.LoadDirectory(context.Background(), dir)
	if err != nil {
		t.Fatalf("LoadDirectory failed: %v", err)
	}
	if n == 0 {
		t.Fatalf("expected chunks > 0")
	}

	// 英文关键词检索（TF-IDF tokenize 对英文更稳）
	chunks, scores, err := store.Search(context.Background(), "goroutine 并发", 2)
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(chunks) == 0 {
		t.Fatalf("expected hits for goroutine query")
	}
	if !strings.Contains(chunks[0].Text, "goroutine") {
		t.Errorf("top hit should mention goroutine, got: %s (score %v)", chunks[0].Text, scores[0])
	}

	chunks2, _, err := store.Search(context.Background(), "下雨 带伞", 2)
	if err != nil {
		t.Fatalf("Search2 failed: %v", err)
	}
	if len(chunks2) == 0 {
		t.Fatalf("expected hits for weather query")
	}
	if !strings.Contains(chunks2[0].Text, "伞") && !strings.Contains(chunks2[0].Text, "雨") {
		t.Errorf("top hit should be weather related, got: %s", chunks2[0].Text)
	}
	t.Logf("chunks=%d topGoroutine=%q topWeather=%q", n, chunks[0].Source, chunks2[0].Source)
}

func TestRetrieveAndInject(t *testing.T) {
	dir := t.TempDir()
	doc := "# 项目说明\n\nGoAgent 支持 Function Calling 工具调用与流式输出。\n\n记忆功能支持多会话管理。"
	if err := os.WriteFile(filepath.Join(dir, "guide.md"), []byte(doc), 0644); err != nil {
		t.Fatal(err)
	}
	store := NewRAGStore(nil)
	store.UseTFIDF = true
	if _, err := store.LoadDirectory(context.Background(), dir); err != nil {
		t.Fatalf("LoadDirectory failed: %v", err)
	}

	a := &Agent{
		Messages:  []Message{{Role: "system", Message: "你是一个助手"}},
		RAGStore:  store,
		EnableRAG: true,
	}
	got := a.RetrieveAndInject(context.Background(), "Function Calling 工具调用")
	if got == 0 {
		t.Fatalf("expected injected chunks > 0")
	}
	found := false
	for _, m := range a.Messages {
		if strings.HasPrefix(m.Message, "【本地知识库检索结果") {
			found = true
			if !strings.Contains(m.Message, "guide.md") {
				t.Errorf("RAG message should cite source, got: %s", m.Message)
			}
		}
	}
	if !found {
		t.Fatalf("RAG system message not injected, messages=%+v", a.Messages)
	}

	// 第二次注入应替换而非新增
	before := len(a.Messages)
	a.RetrieveAndInject(context.Background(), "多会话管理")
	if len(a.Messages) != before {
		t.Errorf("second injection should replace, len before=%d after=%d", before, len(a.Messages))
	}
}

func TestNewOpenAIEmbeddingServiceEnvOverride(t *testing.T) {
	t.Run("default fallback", func(t *testing.T) {
		t.Setenv("EMBEDDING_BASE_URL", "")
		t.Setenv("EMBEDDING_API_KEY", "")
		t.Setenv("EMBEDDING_MODEL", "")

		svc := NewOpenAIEmbeddingService("https://main.example.com/v1/", "main-key")
		if svc.BaseURL != "https://main.example.com/v1" {
			t.Fatalf("expected trimmed main BaseURL, got %q", svc.BaseURL)
		}
		if svc.APIKey != "main-key" {
			t.Fatalf("expected main APIKey, got %q", svc.APIKey)
		}
		if svc.Model != "text-embedding-3-small" {
			t.Fatalf("expected default model text-embedding-3-small, got %q", svc.Model)
		}
	})

	t.Run("override base URL without embedding key isolates main key", func(t *testing.T) {
		t.Setenv("EMBEDDING_BASE_URL", " http://127.0.0.1:11434/v1/ ")
		t.Setenv("EMBEDDING_API_KEY", "")
		t.Setenv("EMBEDDING_MODEL", "")

		svc := NewOpenAIEmbeddingService("https://main.example.com", "main-secret-key")
		if svc.BaseURL != "http://127.0.0.1:11434/v1" {
			t.Fatalf("expected override BaseURL, got %q", svc.BaseURL)
		}
		if svc.APIKey != "" {
			t.Fatalf("expected empty APIKey to avoid main key leakage, got %q", svc.APIKey)
		}
	})

	t.Run("override all embedding env vars", func(t *testing.T) {
		t.Setenv("EMBEDDING_BASE_URL", "https://emb.example.com/v1/")
		t.Setenv("EMBEDDING_API_KEY", "emb-key")
		t.Setenv("EMBEDDING_MODEL", "bge-m3")

		svc := NewOpenAIEmbeddingService("https://main.example.com", "main-key")
		if svc.BaseURL != "https://emb.example.com/v1" {
			t.Fatalf("expected override BaseURL, got %q", svc.BaseURL)
		}
		if svc.APIKey != "emb-key" {
			t.Fatalf("expected override APIKey, got %q", svc.APIKey)
		}
		if svc.Model != "bge-m3" {
			t.Fatalf("expected override Model bge-m3, got %q", svc.Model)
		}
	})

	t.Run("override API key only", func(t *testing.T) {
		t.Setenv("EMBEDDING_BASE_URL", "")
		t.Setenv("EMBEDDING_API_KEY", "emb-only-key")
		t.Setenv("EMBEDDING_MODEL", "")

		svc := NewOpenAIEmbeddingService("https://main.example.com/v1", "main-key")
		if svc.BaseURL != "https://main.example.com/v1" {
			t.Fatalf("expected main BaseURL, got %q", svc.BaseURL)
		}
		if svc.APIKey != "emb-only-key" {
			t.Fatalf("expected override APIKey, got %q", svc.APIKey)
		}
	})
}

func TestOpenAIEmbeddingServiceEmbed(t *testing.T) {
	runCase := func(t *testing.T, apiKey string, wantAuthHeader string) {
		t.Helper()
		var gotPath string
		var gotAuth string
		var gotReq embeddingRequest

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
				t.Fatalf("decode request failed: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"index":1,"embedding":[0.3,0.4]},{"index":0,"embedding":[0.1,0.2]}]}`))
		}))
		defer srv.Close()

		svc := &OpenAIEmbeddingService{
			BaseURL: srv.URL,
			APIKey:  apiKey,
			Model:   "bge-m3",
			Client:  srv.Client(),
		}
		vecs, err := svc.Embed(context.Background(), []string{"hello", "world"})
		if err != nil {
			t.Fatalf("Embed failed: %v", err)
		}
		if gotPath != "/v1/embeddings" {
			t.Fatalf("expected path /v1/embeddings, got %q", gotPath)
		}
		if gotAuth != wantAuthHeader {
			t.Fatalf("expected Authorization %q, got %q", wantAuthHeader, gotAuth)
		}
		if gotReq.Model != "bge-m3" || len(gotReq.Input) != 2 || gotReq.Input[0] != "hello" || gotReq.Input[1] != "world" {
			t.Fatalf("unexpected request payload: %+v", gotReq)
		}
		if len(vecs) != 2 || len(vecs[0]) != 2 || vecs[0][0] != 0.1 || vecs[1][0] != 0.3 {
			t.Fatalf("unexpected vectors: %+v", vecs)
		}
	}

	t.Run("with API key", func(t *testing.T) {
		runCase(t, "emb-secret", "Bearer emb-secret")
	})

	t.Run("without API key", func(t *testing.T) {
		runCase(t, "", "")
	})
}
