package bootstrap

import (
	"context"
	"os"
	"testing"
)

func hasTool(names []string, target string) bool {
	for _, n := range names {
		if n == target {
			return true
		}
	}
	return false
}

func TestWebVsHostProfileToolsAndChangeWorkDir(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()

	webOpts := WebOptions()
	webOpts.WorkDir = dir1
	webOpts.EnableMemory = false
	webOpts.EnableRAG = false
	webOpts.EnableMCP = false
	webAg, err := NewAgent(context.Background(), webOpts)
	if err != nil {
		t.Fatal(err)
	}
	var webTools []string
	for _, d := range webAg.GetToolDefinitions() {
		webTools = append(webTools, d.Function.Name)
	}
	if hasTool(webTools, "sys_inspect") || hasTool(webTools, "clipboard") || hasTool(webTools, "open_target") {
		t.Fatalf("web profile must not expose host OS tools, got %v", webTools)
	}

	hostOpts := CLIOptions()
	hostOpts.WorkDir = dir1
	hostOpts.EnableMemory = false
	hostOpts.EnableRAG = false
	hostOpts.EnableMCP = false
	hostAg, err := NewAgent(context.Background(), hostOpts)
	if err != nil {
		t.Fatal(err)
	}
	if hostAg.Profile != ProfileCLI {
		t.Fatalf("expected ProfileCLI, got %s", hostAg.Profile)
	}
	var hostTools []string
	for _, d := range hostAg.GetToolDefinitions() {
		hostTools = append(hostTools, d.Function.Name)
	}
	for _, req := range []string{"sys_inspect", "clipboard", "open_target", "git_inspect", "grep_search", "find_files"} {
		if !hasTool(hostTools, req) {
			t.Fatalf("host profile missing tool %q in %v", req, hostTools)
		}
	}

	if hostAg.ChangeWorkDir == nil {
		t.Fatal("expected ChangeWorkDir hook")
	}
	newWd, err := hostAg.ChangeWorkDir(dir2)
	if err != nil {
		t.Fatalf("ChangeWorkDir failed: %v", err)
	}
	if _, err := os.Stat(newWd); err != nil || hostAg.WorkDir != newWd {
		t.Fatalf("WorkDir mismatch after ChangeWorkDir: %q", hostAg.WorkDir)
	}
}
