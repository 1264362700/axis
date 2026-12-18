package builtin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMoveFilePlugin(t *testing.T) {
	dir := t.TempDir()
	sb := NewFileSandbox(dir)
	mv := &MoveFile{FileSandbox: sb}

	src := filepath.Join(dir, "a.txt")
	dst := filepath.Join(dir, "sub", "b.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := mv.Execute(context.Background(), `{"source":"a.txt","destination":"sub/b.txt"}`); err != nil {
		t.Fatalf("MoveFile failed: %v", err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("expected source to be removed")
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "hello" {
		t.Fatalf("unexpected destination content: %q err=%v", got, err)
	}

	// 防误覆盖
	if err := os.WriteFile(src, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mv.Execute(context.Background(), `{"source":"a.txt","destination":"sub/b.txt"}`); err == nil {
		t.Fatal("expected error when destination exists and overwrite=false")
	}
	if _, err := mv.Execute(context.Background(), `{"source":"a.txt","destination":"sub/b.txt","overwrite":true}`); err != nil {
		t.Fatalf("MoveFile overwrite failed: %v", err)
	}
	got2, _ := os.ReadFile(dst)
	if string(got2) != "new" {
		t.Fatalf("expected overwritten content 'new', got %q", got2)
	}

	// 越界拦截
	if _, err := mv.Execute(context.Background(), `{"source":"sub/b.txt","destination":"../escape.txt"}`); err == nil {
		t.Fatal("expected sandbox error for path traversal")
	}
}

func TestCopyFilePlugin(t *testing.T) {
	dir := t.TempDir()
	sb := NewFileSandbox(dir)
	cp := &CopyFile{FileSandbox: sb}

	if err := os.MkdirAll(filepath.Join(dir, "src", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "nested", "f.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 目录递归复制
	if _, err := cp.Execute(context.Background(), `{"source":"src","destination":"dst"}`); err != nil {
		t.Fatalf("CopyFile dir failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "dst", "nested", "f.txt"))
	if err != nil || string(got) != "data" {
		t.Fatalf("unexpected copied content: %q err=%v", got, err)
	}

	// 禁止复制到自身子目录
	if _, err := cp.Execute(context.Background(), `{"source":"src","destination":"src/sub"}`); err == nil {
		t.Fatal("expected error copying directory into itself")
	}
}

func TestMultiEditPluginAtomicity(t *testing.T) {
	dir := t.TempDir()
	sb := NewFileSandbox(dir)
	me := &MultiEdit{FileSandbox: sb}

	p1 := filepath.Join(dir, "f1.go")
	p2 := filepath.Join(dir, "f2.go")
	_ = os.WriteFile(p1, []byte("package a\nconst V = 1\n"), 0o644)
	_ = os.WriteFile(p2, []byte("package b\nconst V = 2\n"), 0o644)

	// 第二个文件匹配失败时，第一个文件也不能被修改
	failArgs := `{"files":[{"path":"f1.go","edits":[{"old_str":"const V = 1","new_str":"const V = 10"}]},{"path":"f2.go","edits":[{"old_str":"NOT_FOUND","new_str":"X"}]}]}`
	if _, err := me.Execute(context.Background(), failArgs); err == nil {
		t.Fatal("expected MultiEdit to fail when second file fails")
	}
	b1, _ := os.ReadFile(p1)
	if string(b1) != "package a\nconst V = 1\n" {
		t.Fatalf("f1.go should remain untouched on atomic failure, got %q", b1)
	}

	// 全部匹配成功时统一落盘
	okArgs := `{"files":[{"path":"f1.go","edits":[{"old_str":"const V = 1","new_str":"const V = 10"}]},{"path":"f2.go","edits":[{"old_str":"const V = 2","new_str":"const V = 20"}]}]}`
	out, err := me.Execute(context.Background(), okArgs)
	if err != nil {
		t.Fatalf("MultiEdit failed: %v", err)
	}
	if !strings.Contains(out, "2 个文件") {
		t.Fatalf("unexpected output: %s", out)
	}
	b1After, _ := os.ReadFile(p1)
	b2After, _ := os.ReadFile(p2)
	if !strings.Contains(string(b1After), "const V = 10") || !strings.Contains(string(b2After), "const V = 20") {
		t.Fatalf("unexpected file contents: f1=%q f2=%q", b1After, b2After)
	}
}

func TestHttpRequestPlugin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"auth":"` + r.Header.Get("X-Token") + `","body":` + string(raw) + `}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("not found"))
	}))
	defer srv.Close()

	hr := &HttpRequest{}
	out, err := hr.Execute(context.Background(), `{"method":"POST","url":"`+srv.URL+`","headers":{"X-Token":"abc"},"body":"{\"ok\":true}"}`)
	if err != nil {
		t.Fatalf("HttpRequest POST failed: %v", err)
	}
	if !strings.Contains(out, "201") || !strings.Contains(out, `"auth":"abc"`) {
		t.Fatalf("unexpected POST output: %s", out)
	}

	// 非 2xx 也应正常返回状态码与内容
	out404, err := hr.Execute(context.Background(), `{"method":"GET","url":"`+srv.URL+`/missing"}`)
	if err != nil || !strings.Contains(out404, "404") {
		t.Fatalf("expected 404 output without error, got out=%q err=%v", out404, err)
	}

	// 非法协议拦截
	if _, err := hr.Execute(context.Background(), `{"url":"file:///etc/passwd"}`); err == nil {
		t.Fatal("expected error for file:// scheme")
	}
}
