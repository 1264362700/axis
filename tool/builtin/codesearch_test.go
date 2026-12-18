package builtin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGrepSearchAndFindFiles(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "sub"), 0755)
	_ = os.MkdirAll(filepath.Join(root, ".git"), 0755)
	_ = os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc HelloWorld() {}\n"), 0644)
	_ = os.WriteFile(filepath.Join(root, "sub", "helper.go"), []byte("package sub\n// HelloWorld helper\n"), 0644)
	_ = os.WriteFile(filepath.Join(root, ".git", "config"), []byte("HelloWorld\n"), 0644)

	sb := NewFileSandbox(root)
	grep := &GrepSearch{FileSandbox: sb}
	out, err := grep.Execute(context.Background(), `{"pattern":"HelloWorld","include":"*.go"}`)
	if err != nil {
		t.Fatalf("GrepSearch failed: %v", err)
	}
	if !strings.Contains(out, "main.go:2:") || !strings.Contains(out, "sub/helper.go:2:") {
		t.Fatalf("unexpected grep output: %s", out)
	}
	if strings.Contains(out, ".git") {
		t.Fatalf("grep should ignore .git: %s", out)
	}

	finder := &FindFiles{FileSandbox: sb}
	fout, err := finder.Execute(context.Background(), `{"pattern":"*.go"}`)
	if err != nil {
		t.Fatalf("FindFiles failed: %v", err)
	}
	if !strings.Contains(fout, "main.go") || !strings.Contains(fout, "sub/helper.go") {
		t.Fatalf("unexpected find_files output: %s", fout)
	}
}

func TestReadFileLineNumbersAndEditFileDiff(t *testing.T) {
	root := t.TempDir()
	sb := NewFileSandbox(root)
	p := filepath.Join(root, "demo.txt")
	_ = os.WriteFile(p, []byte("line1\ndup\nline3\ndup\nline5\n"), 0644)

	rf := &ReadFile{FileSandbox: sb}
	rout, err := rf.Execute(context.Background(), `{"path":"demo.txt","start_line":2,"end_line":4}`)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if !strings.Contains(rout, "   2 | dup") || !strings.Contains(rout, "   4 | dup") {
		t.Fatalf("expected numbered lines, got: %s", rout)
	}

	ef := &EditFile{FileSandbox: sb}
	// 多处匹配且未设 replace_all 时应报错并提示行号
	_, err = ef.Execute(context.Background(), `{"path":"demo.txt","old_str":"dup","new_str":"x"}`)
	if err == nil || !strings.Contains(err.Error(), "2, 4") {
		t.Fatalf("expected ambiguity error with line numbers 2, 4, got: %v", err)
	}

	// 唯一匹配应输出 Unified Diff
	eout, err := ef.Execute(context.Background(), `{"path":"demo.txt","old_str":"line3","new_str":"line3_updated"}`)
	if err != nil {
		t.Fatalf("EditFile failed: %v", err)
	}
	if !strings.Contains(eout, "-line3") || !strings.Contains(eout, "+line3_updated") {
		t.Fatalf("expected unified diff output, got: %s", eout)
	}
}
