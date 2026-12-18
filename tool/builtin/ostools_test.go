package builtin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileSandboxUnrestrictedMode(t *testing.T) {
	workDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "note.txt")
	_ = os.WriteFile(outsideFile, []byte("outside content"), 0644)

	// 1. 沙箱模式必须拦截工作区外文件
	strict := NewFileSandbox(workDir)
	rfStrict := &ReadFile{FileSandbox: strict}
	if _, err := rfStrict.Execute(context.Background(), `{"path":`+jsonQuote(outsideFile)+`}`); err == nil {
		t.Fatal("strict sandbox should reject outside file")
	}

	// 2. Host Unrestricted 模式允许读取工作区外文件
	host := NewFileSandbox(workDir)
	host.Unrestricted = true
	rfHost := &ReadFile{FileSandbox: host}
	out, err := rfHost.Execute(context.Background(), `{"path":`+jsonQuote(outsideFile)+`}`)
	if err != nil || !strings.Contains(out, "outside content") {
		t.Fatalf("unrestricted host sandbox should allow outside file, got out=%q err=%v", out, err)
	}
}

func jsonQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func TestDangerousCommandHardBlocked(t *testing.T) {
	rc := NewRunCommand(t.TempDir())
	rc.AllowShell = true
	rc.Unrestricted = true

	for _, payload := range []string{
		`{"command":"format","args":"C:"}`,
		`{"command":"shutdown","args":"/s"}`,
		`{"command":"bash","args":"-c 'rm -rf /'"}`,
	} {
		if _, err := rc.Execute(context.Background(), payload); err == nil {
			t.Fatalf("dangerous command %s should be hard blocked even in host mode", payload)
		}
	}
}

func TestSysInspectOverviewAndMaskedEnv(t *testing.T) {
	t.Setenv("MY_SECRET_API_KEY", "super-secret-123")
	si := &SysInspect{WorkDir: t.TempDir()}

	ov, err := si.Execute(context.Background(), `{"action":"overview"}`)
	if err != nil || !strings.Contains(ov, "操作系统:") {
		t.Fatalf("overview failed: out=%q err=%v", ov, err)
	}

	envOut, err := si.Execute(context.Background(), `{"action":"env","filter":"MY_SECRET_API_KEY"}`)
	if err != nil {
		t.Fatalf("env failed: %v", err)
	}
	if !strings.Contains(envOut, "MY_SECRET_API_KEY=***MASKED***") || strings.Contains(envOut, "super-secret-123") {
		t.Fatalf("expected masked secret env, got: %s", envOut)
	}
}
