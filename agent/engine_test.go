package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGetToolDefinitionsSorted(t *testing.T) {
	a := newTestAgent(t)
	_ = a.Register(&stubTool{name: "zebra"})
	_ = a.Register(&stubTool{name: "alpha"})
	_ = a.Register(&stubTool{name: "middle"})

	defs := a.GetToolDefinitions()
	if len(defs) != 3 {
		t.Fatalf("expected 3 tools, got %d", len(defs))
	}
	if defs[0].Function.Name != "alpha" || defs[1].Function.Name != "middle" || defs[2].Function.Name != "zebra" {
		t.Fatalf("tools not sorted deterministically: %+v", defs)
	}
}

func TestExpandFileMentions(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "hello.go"), []byte("package main\nfunc Hi() {}\n"), 0644)

	expanded := ExpandFileMentions(root, "请帮我看看 @hello.go 里的函数")
	if !strings.Contains(expanded, "引用文件: hello.go") || !strings.Contains(expanded, "   2 | func Hi() {}") {
		t.Fatalf("expected expanded file content, got:\n%s", expanded)
	}

	// 越权路径不得展开
	unsafe := ExpandFileMentions(root, "看看 @../../etc/passwd")
	if strings.Contains(unsafe, "引用文件") {
		t.Fatalf("should not expand traversal path: %s", unsafe)
	}
}

func TestDoomLoopInjectsCorrection(t *testing.T) {
	st := &confirmTool{name: "list_dir"}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, st)
	a.MaxStep = 6
	call := toolRound(ToolCall{ID: "c1", Function: Function{Name: "list_dir", Arguments: `{"path":"."}`}})
	llm.rounds = []string{call, call, call}

	if _, err := a.Run(context.Background(), "go"); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	found := false
	for _, m := range a.Messages {
		if m.Role == "system" && strings.Contains(m.Message, "系统纠偏") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected doom loop system correction message to be injected")
	}
}
