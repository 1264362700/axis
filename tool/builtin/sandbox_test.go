package builtin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileSandboxBlocksTraversal(t *testing.T) {
	root := t.TempDir()
	sb := NewFileSandbox(root)
	rf := &ReadFile{FileSandbox: sb}

	_, err := rf.Execute(context.Background(), `{"path":"../outside.txt"}`)
	if err == nil || !strings.Contains(err.Error(), "访问被拒绝") {
		t.Fatalf("expected traversal rejection, got %v", err)
	}

	target := filepath.Join(root, "ok.txt")
	if err := os.WriteFile(target, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := rf.Execute(context.Background(), `{"path":"ok.txt"}`)
	if err != nil || !strings.Contains(out, "hello") {
		t.Fatalf("expected ok.txt read, got out=%q err=%v", out, err)
	}
}

func TestRunCommandBlocksShellInterpreters(t *testing.T) {
	rc := NewRunCommand(t.TempDir())
	for _, cmd := range []string{"powershell", "cmd", "sh", "bash", "python", "rm"} {
		_, err := rc.Execute(context.Background(), `{"command":"`+cmd+`","args":"-c echo hi"}`)
		if err == nil {
			t.Fatalf("expected command %q to be blocked", cmd)
		}
	}
}

// TestRunCommandRejectsPathCommand 防止白名单绕过：
// 旧实现用 filepath.Base 剥掉路径，任意路径上的同名程序都能冒充白名单成员被执行。
func TestRunCommandRejectsPathCommand(t *testing.T) {
	rc := NewRunCommand(t.TempDir())
	bad := []string{
		`C:\Windows\System32\whoami.exe`,
		`../../fake/git`,
		`.\git.exe`,
		`/usr/bin/go`,
		`subdir/go.exe`,
		"g it",
	}
	for _, cmd := range bad {
		payload, _ := json.Marshal(map[string]string{"command": cmd})
		_, err := rc.Execute(context.Background(), string(payload))
		if err == nil || !strings.Contains(err.Error(), "白名单") {
			t.Fatalf("带路径/空白的命令 %q 必须被白名单拒绝，实际: %v", cmd, err)
		}
	}
	for _, cmd := range []string{"go", "git", "npm"} {
		if !rc.isAllowed(cmd) {
			t.Fatalf("正常白名单命令 %q 被误伤", cmd)
		}
	}
}

func TestRunCommandSplitsInlineArgsSafely(t *testing.T) {
	rc := NewRunCommand(t.TempDir())
	out, err := rc.Execute(context.Background(), `{"command":"go version"}`)
	if err != nil || !strings.Contains(out, "go version") {
		t.Fatalf("expected inline 'go version' to succeed, got out=%q err=%v", out, err)
	}

	for _, bad := range []string{
		`{"command":"powershell -c echo hi"}`,
		`{"command":"/usr/bin/go version"}`,
		`{"command":"rm -rf tmp"}`,
	} {
		if _, err := rc.Execute(context.Background(), bad); err == nil {
			t.Fatalf("expected %s to remain blocked", bad)
		}
	}
}
