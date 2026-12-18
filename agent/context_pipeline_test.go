package agent

import (
	"context"
	"os"
	"strings"
	"testing"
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
