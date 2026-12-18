package platform

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("UserHomeDir unavailable")
	}

	if got := ExpandHome("~"); got != home {
		t.Fatalf("ExpandHome(\"~\") = %q, want %q", got, home)
	}
	wantSub := filepath.Join(home, "docs", "test.txt")
	if got := ExpandHome("~/docs/test.txt"); got != wantSub {
		t.Fatalf("ExpandHome(\"~/docs/test.txt\") = %q, want %q", got, wantSub)
	}
	if got := ExpandHome(`~\docs\test.txt`); got != wantSub {
		t.Fatalf("ExpandHome(`~\\docs\\test.txt`) = %q, want %q", got, wantSub)
	}
	if got := ExpandHome("/tmp/abc"); got != "/tmp/abc" {
		t.Fatalf("ExpandHome(\"/tmp/abc\") = %q, want \"/tmp/abc\"", got)
	}
}

func TestIsSubPath(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "a", "b.txt")
	outside := filepath.Join(filepath.Dir(root), "outside.txt")

	if !IsSubPath(root, root) {
		t.Fatalf("expected root to be subpath of itself")
	}
	if !IsSubPath(root, sub) {
		t.Fatalf("expected %q to be subpath of %q", sub, root)
	}
	if IsSubPath(root, outside) {
		t.Fatalf("expected %q NOT to be subpath of %q", outside, root)
	}

	if runtime.GOOS == "windows" {
		upperRoot := strings.ToUpper(root)
		lowerSub := strings.ToLower(sub)
		if !IsSubPath(upperRoot, lowerSub) {
			t.Fatalf("expected case-insensitive Windows subpath match for %q in %q", lowerSub, upperRoot)
		}
	}
}

func TestNormalizeNewlines(t *testing.T) {
	in := "line1\r\nline2\nline3\r\n"
	want := "line1\nline2\nline3\n"
	if got := NormalizeNewlines(in); got != want {
		t.Fatalf("NormalizeNewlines(%q) = %q, want %q", in, got, want)
	}
}

func TestDefaultSafeCommands(t *testing.T) {
	cmds := DefaultSafeCommands()
	if len(cmds) == 0 {
		t.Fatalf("DefaultSafeCommands returned empty slice")
	}
	has := func(name string) bool {
		for _, c := range cmds {
			if c == name {
				return true
			}
		}
		return false
	}
	if !has("git") || !has("go") {
		t.Fatalf("expected git and go in DefaultSafeCommands: %v", cmds)
	}
	if runtime.GOOS == "windows" && !has("where") {
		t.Fatalf("expected where on windows: %v", cmds)
	}
	if runtime.GOOS != "windows" && !has("which") {
		t.Fatalf("expected which on non-windows: %v", cmds)
	}
}

func TestListProcesses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	out, err := ListProcesses(ctx, "", 5)
	if err != nil {
		t.Fatalf("ListProcesses failed: %v", err)
	}
	if strings.TrimSpace(out) == "" {
		t.Fatalf("ListProcesses returned empty output")
	}
}

func TestWrapSandboxCommand(t *testing.T) {
	if SandboxCapability() == "" {
		t.Fatal("SandboxCapability should not be empty")
	}
	cmd := WrapSandboxCommand(context.Background(), SandboxOptions{WorkDir: t.TempDir()}, "go", "version")
	if cmd == nil {
		t.Fatal("WrapSandboxCommand returned nil")
	}
}
