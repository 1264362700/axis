package agent

import (
	"encoding/json"
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

func TestMetricsConcurrentSnapshot(t *testing.T) {
	m := NewMetrics()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var err error
			if i%4 == 0 {
				err = errors.New("boom")
			}
			m.RecordLLM(Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}, 10*time.Millisecond, err)
			m.RecordTool("read_file", 5*time.Millisecond, err)
		}(i)
	}
	wg.Wait()

	snap := m.Snapshot()
	if snap.TotalRequests != 20 || snap.FailedRequests != 5 {
		t.Fatalf("unexpected request counts: %+v", snap)
	}
	if snap.TotalTokens != 300 {
		t.Fatalf("expected 300 total tokens, got %d", snap.TotalTokens)
	}
	ts, ok := snap.Tools["read_file"]
	if !ok || ts.Calls != 20 || ts.Success != 15 || ts.Failures != 5 {
		t.Fatalf("unexpected tool stat: %+v", ts)
	}
}

func TestMetricsPromptCacheParsingAndHitRate(t *testing.T) {
	// 1. OpenAI / DeepSeek 格式：usage.prompt_tokens_details.cached_tokens
	var openaiUsage Usage
	if err := json.Unmarshal([]byte(`{
		"prompt_tokens": 1000,
		"completion_tokens": 100,
		"total_tokens": 1100,
		"prompt_tokens_details": {"cached_tokens": 800}
	}`), &openaiUsage); err != nil {
		t.Fatalf("unmarshal openai usage: %v", err)
	}
	if openaiUsage.CachedPromptTokens() != 800 {
		t.Fatalf("expected 800 cached tokens, got %d", openaiUsage.CachedPromptTokens())
	}

	// 2. Anthropic 兼容格式：cache_read_input_tokens / cache_creation_input_tokens
	var anthropicUsage Usage
	if err := json.Unmarshal([]byte(`{
		"prompt_tokens": 1000,
		"completion_tokens": 50,
		"total_tokens": 1050,
		"cache_read_input_tokens": 600,
		"cache_creation_input_tokens": 200
	}`), &anthropicUsage); err != nil {
		t.Fatalf("unmarshal anthropic usage: %v", err)
	}
	if anthropicUsage.CachedPromptTokens() != 600 {
		t.Fatalf("expected 600 cache read tokens, got %d", anthropicUsage.CachedPromptTokens())
	}

	m := NewMetrics()
	m.RecordLLM(openaiUsage, 20*time.Millisecond, nil)
	m.RecordLLM(anthropicUsage, 30*time.Millisecond, nil)

	snap := m.Snapshot()
	if snap.CachedPromptTokens != 1400 {
		t.Fatalf("expected 1400 cached prompt tokens, got %d", snap.CachedPromptTokens)
	}
	if snap.CacheCreationTokens != 200 {
		t.Fatalf("expected 200 cache creation tokens, got %d", snap.CacheCreationTokens)
	}
	if math.Abs(snap.CacheHitRate-0.7) > 1e-6 {
		t.Fatalf("expected cache hit rate 0.7, got %f", snap.CacheHitRate)
	}
}
