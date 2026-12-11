package plugins

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSplitCommandArgsQuotes(t *testing.T) {
	args, err := splitCommandArgs(`commit -m "fix: handle \"quotes\"" -run 'TestA|TestB' ./...`)
	if err != nil {
		t.Fatalf("splitCommandArgs failed: %v", err)
	}
	want := []string{"commit", "-m", `fix: handle "quotes"`, "-run", "TestA|TestB", "./..."}
	if len(args) != len(want) {
		t.Fatalf("got %v, want %v", args, want)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("arg[%d]=%q, want %q", i, args[i], want[i])
		}
	}
	if _, err := splitCommandArgs(`"unclosed`); err == nil {
		t.Fatal("expected error for unclosed quote")
	}
}

func TestEditFileAtomicMultiEditAndUndo(t *testing.T) {
	root := t.TempDir()
	sb := NewFileSandbox(root)
	p := filepath.Join(root, "app.go")
	orig := "package main\nvar a = 1\nvar b = 2\n"
	_ = os.WriteFile(p, []byte(orig), 0644)

	ef := &EditFile{FileSandbox: sb}
	// 第二处失败时，第一处也不能落盘（原子性）
	_, err := ef.Execute(context.Background(), `{"path":"app.go","edits":[{"old_str":"var a = 1","new_str":"var a = 10"},{"old_str":"missing","new_str":"x"}]}`)
	if err == nil {
		t.Fatal("expected error when second edit fails")
	}
	afterFail, _ := os.ReadFile(p)
	if string(afterFail) != orig {
		t.Fatalf("file was partially modified on failed multi-edit: %q", string(afterFail))
	}

	// 全部匹配时一次性写入并可通过 History.UndoLast() 回滚
	out, err := ef.Execute(context.Background(), `{"path":"app.go","edits":[{"old_str":"var a = 1","new_str":"var a = 10"},{"old_str":"var b = 2","new_str":"var b = 20"}]}`)
	if err != nil {
		t.Fatalf("multi-edit failed: %v", err)
	}
	if !strings.Contains(out, "+var a = 10") || !strings.Contains(out, "+var b = 20") {
		t.Fatalf("expected unified diff for multi-edit, got: %s", out)
	}

	undoMsg, err := sb.History.UndoLast()
	if err != nil || !strings.Contains(undoMsg, "已恢复文件") {
		t.Fatalf("UndoLast failed: msg=%q err=%v", undoMsg, err)
	}
	restored, _ := os.ReadFile(p)
	if string(restored) != orig {
		t.Fatalf("restored content mismatch: %q", string(restored))
	}
}

func TestCalculatorExpression(t *testing.T) {
	calc := &Calculator{}
	out, err := calc.Execute(context.Background(), `{"expression":"(10 + 5) * 2 - 3^2"}`)
	if err != nil {
		t.Fatalf("Calculator expression failed: %v", err)
	}
	if out != "21" {
		t.Fatalf("expected 21, got %s", out)
	}
}
