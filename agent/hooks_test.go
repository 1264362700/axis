package agent

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadHooksConfigAndRun(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, ".goagent")
	if err := os.MkdirAll(cfgDir, 0755); err != nil {
		t.Fatal(err)
	}

	blockCmd := "echo blocked by policy >&2 && exit 1"
	postCmd := "echo post-ok"
	if runtime.GOOS == "windows" {
		blockCmd = "echo blocked by policy 1>&2 & exit /b 1"
		postCmd = "echo post-ok"
	}

	raw := `{
  "hooks": {
    "PreToolUse": [
      {"matcher": "^write_file$", "command": "` + strings.ReplaceAll(blockCmd, `"`, `\"`) + `"}
    ],
    "PostToolUse": [
      {"matcher": "^edit_file$", "command": "` + strings.ReplaceAll(postCmd, `"`, `\"`) + `"}
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(cfgDir, "hooks.json"), []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := LoadHooksConfig(dir)
	engine := NewHookEngine(dir, cfg)

	// 1. PreToolUse 命中 write_file 并返回非零 -> Blocked
	res, err := engine.Run(context.Background(), HookPreToolUse, "write_file", `{"path":"a.go"}`)
	if err != nil {
		t.Fatalf("Run PreToolUse failed: %v", err)
	}
	if !res.Blocked || !strings.Contains(res.Reason, "blocked by policy") {
		t.Fatalf("expected PreToolUse blocked with reason, got: %+v", res)
	}

	// 2. PreToolUse 未命中 read_file -> 不拦截
	res2, err := engine.Run(context.Background(), HookPreToolUse, "read_file", `{"path":"a.go"}`)
	if err != nil || res2.Blocked {
		t.Fatalf("read_file should not be blocked, got: %+v err=%v", res2, err)
	}

	// 3. PostToolUse 命中 edit_file -> 捕获 stdout
	res3, err := engine.Run(context.Background(), HookPostToolUse, "edit_file", `{}`)
	if err != nil {
		t.Fatalf("Run PostToolUse failed: %v", err)
	}
	if !strings.Contains(res3.Output, "post-ok") {
		t.Fatalf("expected post-ok in output, got: %q", res3.Output)
	}
}
