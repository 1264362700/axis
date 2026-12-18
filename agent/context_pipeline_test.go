package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"
)

func TestFitAndSpillToolResult(t *testing.T) {
	a := NewAgent()
	a.ScratchDir = t.TempDir()

	// 短输出不落盘
	short := "line1\nline2"
	if got := a.fitAndSpillToolResult("call-1", "read_file", short); got != short {
		t.Fatalf("short result should not spill, got %q", got)
	}

	// 超长多行输出自动落盘并返回头尾预览
	var lines []string
	for i := 1; i <= 260; i++ {
		lines = append(lines, strings.Repeat("x", 40))
	}
	longOut := strings.Join(lines, "\n")
	got := a.fitAndSpillToolResult("call-2", "run_command", longOut)
	if !strings.Contains(got, "[完整输出已落盘:") || !strings.Contains(got, "省略中间") {
		t.Fatalf("expected spill notice and head/tail preview, got: %s", got)
	}
	// 提取路径验证磁盘文件完整存在
	start := strings.Index(got, "[完整输出已落盘: ") + len("[完整输出已落盘: ")
	end := strings.Index(got[start:], " |")
	spilledPath := got[start : start+end]
	data, err := os.ReadFile(spilledPath)
	if err != nil {
		t.Fatalf("failed to read spilled file %s: %v", spilledPath, err)
	}
	if string(data) != longOut {
		t.Fatalf("spilled content mismatch: got %d bytes, want %d bytes", len(data), len(longOut))
	}
}

func TestMicroCompactAndTrimSkipSummary(t *testing.T) {
	a := NewAgent()
	a.MaxHistory = 20
	a.MaxContextTokens = 1500
	a.Messages = []Message{
		{Role: "system", Message: "static system prompt"},
		{Role: "user", Message: "read big file"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1"}}},
		{Role: "tool", ToolCallID: "c1", Message: strings.Repeat("A", 8000)},
		{Role: "user", Message: "recent q"},
		{Role: "assistant", Message: "recent a"},
		{Role: "tool", ToolCallID: "c2", Message: strings.Repeat("B", 700)},
	}

	// MicroCompact 应折叠早期 c1 工具输出（索引 3），保留最近 3 条消息（c2 未被折叠）
	n := a.MicroCompact(3)
	if n != 1 {
		t.Fatalf("expected 1 compacted message, got %d", n)
	}
	if !strings.HasPrefix(a.Messages[3].Message, microCompactPrefix) {
		t.Fatalf("expected old tool message compacted, got: %s", a.Messages[3].Message)
	}
	if len(a.Messages[6].Message) != 700 {
		t.Fatalf("recent tool message should remain intact")
	}

	// TrimWithSummary 使用 MicroCompactKeepRecent(6)：再追加 4 条消息确保 c1 位于最近 6 条之外
	a.Messages[3].Message = strings.Repeat("C", 8000)
	a.Messages = append(a.Messages,
		Message{Role: "user", Message: "u2"},
		Message{Role: "assistant", Message: "a2"},
		Message{Role: "user", Message: "u3"},
		Message{Role: "assistant", Message: "a3"},
	)
	if err := a.TrimWithSummary(context.Background()); err != nil {
		t.Fatalf("TrimWithSummary failed: %v", err)
	}
	if !strings.HasPrefix(a.Messages[3].Message, microCompactPrefix) {
		t.Fatalf("TrimWithSummary should have micro-compacted old tool output")
	}
	if len(a.Messages) != 11 {
		t.Fatalf("expected all 11 messages retained via micro-compaction without full summary trim, got %d", len(a.Messages))
	}
}

func TestTruncHeadTailUTF8Safe(t *testing.T) {
	// 构造含大量多字节中文的字符串，确保头尾边界不会产生非法 UTF-8
	s := strings.Repeat("中", 1000)
	got := truncHeadTail(s, 100, 100)
	if !utf8.ValidString(got) {
		t.Fatalf("truncHeadTail produced invalid UTF-8")
	}
	if !strings.Contains(got, "省略") {
		t.Fatalf("expected omission marker in truncated string")
	}
}

func TestSummarizeRollingBudgetAndRetry(t *testing.T) {
	var callCount atomic.Int32
	var sawPrevSummary atomic.Bool
	var sawTruncatedMsg atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(bodyBytes, &req)
		prompt := ""
		if len(req.Messages) > 1 {
			prompt = req.Messages[1].Content
		}
		n := callCount.Add(1)
		if strings.Contains(prompt, "已有历史摘要") && strings.Contains(prompt, "旧阶段结论：使用Go开发") {
			sawPrevSummary.Store(true)
		}
		if strings.Contains(prompt, "省略") {
			sawTruncatedMsg.Store(true)
		}
		// 模拟第 1 次请求遇到上下文超长 HTTP 400，触发折半重试
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"maximum context length exceeded"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"合并后的阶段摘要"}}]}`)
	}))
	defer srv.Close()

	a := NewAgent()
	a.BaseUrl = srv.URL
	a.ApiKey = "test-key"
	a.Model = "test-model"

	msgs := []Message{
		{Role: "system", Message: summaryMessagePrefix + "旧阶段结论：使用Go开发"},
		{Role: "user", Message: "超长消息：" + strings.Repeat("X", 6000)},
	}
	// 追加足够多消息触发 > maxSummaryInputBytes (24KB) 分块滚动
	for i := 0; i < 16; i++ {
		msgs = append(msgs, Message{Role: "assistant", Message: strings.Repeat("Y", 1800)})
	}

	s := &Summarizer{Agent: a}
	out, err := s.Summarize(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Summarize failed: %v", err)
	}
	if out != "合并后的阶段摘要" {
		t.Fatalf("unexpected summary output: %q", out)
	}
	if callCount.Load() < 3 {
		t.Fatalf("expected >= 3 calls (1 retry + multi-chunk rolling), got %d", callCount.Load())
	}
	if !sawPrevSummary.Load() {
		t.Fatalf("expected previous summary to be preserved in rolling prompt")
	}
	if !sawTruncatedMsg.Load() {
		t.Fatalf("expected oversized single message to be head/tail truncated")
	}
}

func TestBuildOpenAIMessagesDualCacheBreakpoints(t *testing.T) {
	a := NewAgent()
	a.EnablePromptCache = true
	a.Messages = []Message{
		{Role: "system", Message: "static system prompt"},
		{Role: "user", Message: "turn 1"},
		{Role: "assistant", Message: "reply 1"},
		{Role: "user", Message: "turn 2"},
	}

	msgs := a.buildOpenAIMessages(false)
	if len(msgs) != 4 {
		t.Fatalf("expected 4 messages, got %d", len(msgs))
	}
	checkHasCache := func(idx int, want bool) {
		m, ok := msgs[idx].(map[string]interface{})
		if !ok {
			t.Fatalf("msg %d is not map", idx)
		}
		parts, isParts := m["content"].([]map[string]interface{})
		if want && (!isParts || parts[len(parts)-1]["cache_control"] == nil) {
			t.Fatalf("expected cache_control on msg %d, got %#v", idx, m["content"])
		}
		if !want && isParts {
			t.Fatalf("did not expect cache_control parts on msg %d", idx)
		}
	}
	checkHasCache(0, true)
	checkHasCache(1, false)
	checkHasCache(2, false)
	checkHasCache(3, true)
}

func TestAppendOnlyDynamicContextAndMicroCompact(t *testing.T) {
	a := NewAgent()
	a.Messages = []Message{
		{Role: "system", Message: "static sys"},
		{Role: "user", Message: "u1"},
		{Role: "assistant", Message: "a1"},
	}

	exp1 := Message{Role: "system", Message: experienceMarker + "\n" + strings.Repeat("E", 600)}
	a.Messages = upsertTailSystemMessage(a.Messages, experienceMarker, &exp1)
	if a.Messages[1].Role != "user" || a.Messages[1].Message != "u1" {
		t.Fatalf("history prefix at index 1 must stay unchanged, got %+v", a.Messages[1])
	}
	if len(a.Messages) != 4 || !strings.Contains(a.Messages[3].Message, experienceMarker) {
		t.Fatalf("expected experience appended at tail, got %+v", a.Messages)
	}

	// 同尾部再次替换不应增加长度
	exp2 := Message{Role: "system", Message: experienceMarker + "\n" + strings.Repeat("F", 650)}
	a.Messages = upsertTailSystemMessage(a.Messages, experienceMarker, &exp2)
	if len(a.Messages) != 4 {
		t.Fatalf("expected tail upsert to replace instead of grow, got len=%d", len(a.Messages))
	}

	// 推进后续多轮消息后，早期动态上下文应可被 MicroCompact 折叠
	a.Messages = append(a.Messages,
		Message{Role: "user", Message: "u2"},
		Message{Role: "assistant", Message: "a2"},
		Message{Role: "user", Message: "u3"},
		Message{Role: "assistant", Message: "a3"},
	)
	compacted := a.MicroCompact(4)
	if compacted != 1 {
		t.Fatalf("expected 1 early dynamic context compacted, got %d", compacted)
	}
	if !strings.HasPrefix(a.Messages[3].Message, microCompactPrefix) {
		t.Fatalf("expected compacted dynamic context prefix, got %q", a.Messages[3].Message)
	}
}
