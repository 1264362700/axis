package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSendMessageReturnsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded"}}`))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	_, err := a.Run(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected HTTP 429 error, got nil")
	}
	if !strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("unexpected error message: %v", err)
	}
	snap := a.GetMetrics()
	if snap.TotalRequests != 1 || snap.FailedRequests != 1 {
		t.Fatalf("metrics mismatch: %+v", snap)
	}
}

func TestSendMessageCollectsUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	out, err := a.Run(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out != "hi" {
		t.Fatalf("expected hi, got %q", out)
	}
	snap := a.GetMetrics()
	if snap.PromptTokens != 10 || snap.CompletionTokens != 5 || snap.TotalTokens != 15 {
		t.Fatalf("expected 10/5/15 tokens, got %+v", snap)
	}
}

func TestSendMessageSanitizesTransportEOF(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("ResponseWriter does not implement http.Hijacker")
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Fatalf("Hijack failed: %v", err)
		}
		_ = conn.Close()
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	_, err := a.Run(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected transport error, got nil")
	}
	if attempts.Load() != llmMaxAttempts {
		t.Fatalf("expected %d attempts, got %d", llmMaxAttempts, attempts.Load())
	}
	msg := err.Error()
	for _, forbidden := range []string{"http://", "https://", "Post \"", "EOF"} {
		if strings.Contains(msg, forbidden) {
			t.Fatalf("error leaked raw transport detail %q: %s", forbidden, msg)
		}
	}
	if !strings.Contains(msg, "重试") || !strings.Contains(msg, "上游模型服务") {
		t.Fatalf("expected friendly retry message, got: %s", msg)
	}
}

func TestTransportErrorUnwrapPreservesCanceled(t *testing.T) {
	err := &transportError{Msg: "请求已取消", Raw: context.Canceled}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected errors.Is(err, context.Canceled) to be true")
	}
}

func TestSendMessageEmitsRetryEvents(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n <= 2 {
			time.Sleep(15 * time.Millisecond)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream bad gateway"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL

	var mu sync.Mutex
	var retries []RetryEventData
	unsub := a.Subscribe(func(ev Event) {
		if ev.Type != EventRetry {
			return
		}
		data, ok := ev.Data.(RetryEventData)
		if !ok {
			t.Fatalf("unexpected retry payload type: %T", ev.Data)
		}
		mu.Lock()
		retries = append(retries, data)
		mu.Unlock()
	})
	defer unsub()

	out, err := a.Run(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out != "ok" {
		t.Fatalf("expected ok, got %q", out)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(retries) != 2 {
		t.Fatalf("expected 2 retry events, got %d (%+v)", len(retries), retries)
	}
	for i, r := range retries {
		wantAttempt := i + 1
		wantDelay := int64(wantAttempt) * llmRetryBase.Milliseconds()
		if r.Model != a.Model || r.Attempt != wantAttempt || r.MaxAttempts != llmMaxAttempts-1 {
			t.Fatalf("retry[%d] mismatch: %+v", i, r)
		}
		if r.DelayMs != wantDelay {
			t.Fatalf("retry[%d] DelayMs=%d, want %d", i, r.DelayMs, wantDelay)
		}
		if r.ElapsedMs < 10 {
			t.Fatalf("retry[%d] ElapsedMs=%d, want >= 10ms", i, r.ElapsedMs)
		}
		if !strings.Contains(r.Reason, "502") {
			t.Fatalf("retry[%d] Reason=%q, want 502", i, r.Reason)
		}
	}
}

func TestSendMessageRouterEmitsRetryOnlyOnLastCandidate(t *testing.T) {
	var m2Attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model == "m1" {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"message":"m1 down"}}`))
			return
		}
		if m2Attempts.Add(1) == 1 {
			time.Sleep(15 * time.Millisecond)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"message":"m2 transient"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"from-m2\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	a.Model = "m1"
	a.AvailableModels = []string{"m1", "m2"}
	a.EnableModelFailover(time.Second)

	var mu sync.Mutex
	var retries []RetryEventData
	var failovers []FailoverEvent
	unsub := a.Subscribe(func(ev Event) {
		mu.Lock()
		defer mu.Unlock()
		switch ev.Type {
		case EventRetry:
			if data, ok := ev.Data.(RetryEventData); ok {
				retries = append(retries, data)
			}
		case EventFailover:
			if data, ok := ev.Data.(FailoverEvent); ok {
				failovers = append(failovers, data)
			}
		}
	})
	defer unsub()

	out, err := a.Run(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out != "from-m2" {
		t.Fatalf("expected from-m2, got %q", out)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(failovers) != 1 || failovers[0].FromModel != "m1" || failovers[0].ToModel != "m2" {
		t.Fatalf("expected 1 failover m1->m2, got %+v", failovers)
	}
	if len(retries) != 1 {
		t.Fatalf("expected 1 retry event on last candidate, got %d (%+v)", len(retries), retries)
	}
	r := retries[0]
	if r.Model != "m2" || r.Attempt != 1 || r.MaxAttempts != llmMaxAttempts-1 || r.ElapsedMs < 10 {
		t.Fatalf("unexpected retry event: %+v", r)
	}
}

func TestSendMessageNonRetryableDoesNotEmitRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid request"}}`))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL

	var retryCount atomic.Int32
	unsub := a.Subscribe(func(ev Event) {
		if ev.Type == EventRetry {
			retryCount.Add(1)
		}
	})
	defer unsub()

	_, err := a.Run(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected HTTP 400 error, got nil")
	}
	if retryCount.Load() != 0 {
		t.Fatalf("expected 0 retry events for 400, got %d", retryCount.Load())
	}
}
