package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkillsL2MetadataAndScriptExecution(t *testing.T) {
	ws := t.TempDir()
	skillDir := filepath.Join(ws, ".goagent", "skills", "pipe-demo")
	for _, sub := range []string{"references", "assets", "scripts"} {
		if err := os.MkdirAll(filepath.Join(skillDir, sub), 0755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: pipe-demo\ndescription: Pipeline demo.\n---\n# Pipe Demo\nFollow steps.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "references", "gates.md"), []byte("gate 1"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "assets", "tpl.md"), []byte("template"), 0644); err != nil {
		t.Fatal(err)
	}
	// 非 scripts/ 目录下的脚本，用于验证隔离拦截
	if err := os.WriteFile(filepath.Join(skillDir, "outside.go"), []byte("package main\nfunc main(){}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// 合法 scripts/ 下的 Go 脚本
	goScript := `package main
import (
	"fmt"
	"os"
)
func main() {
	fmt.Printf("ok args=%v", os.Args[1:])
}
`
	if err := os.WriteFile(filepath.Join(skillDir, "scripts", "check.go"), []byte(goScript), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "scripts", "bad.txt"), []byte("nope"), 0644); err != nil {
		t.Fatal(err)
	}

	a := newTestAgent(t)
	a.WorkDir = ws
	a.TraceDir = t.TempDir()
	if n := a.EnableSkills(); n < 1 {
		t.Fatalf("expected >=1 skill, got %d", n)
	}

	lsTool, err := a.registry.GetTool("load_skill")
	if err != nil {
		t.Fatalf("load_skill missing: %v", err)
	}
	l2, err := lsTool.Execute(context.Background(), `{"name":"pipe-demo"}`)
	if err != nil {
		t.Fatalf("load_skill L2 failed: %v", err)
	}
	for _, want := range []string{"skill_dir:", "references/gates.md", "assets/tpl.md", "scripts/check.go"} {
		if !strings.Contains(l2, want) {
			t.Fatalf("L2 output missing %q:\n%s", want, l2)
		}
	}
	if _, err := lsTool.Execute(context.Background(), `{"name":"pipe-demo","file":"../../secret.txt"}`); err == nil {
		t.Fatal("expected load_skill traversal error")
	}

	rsTool, err := a.registry.GetTool("run_skill_script")
	if err != nil {
		t.Fatalf("run_skill_script missing: %v", err)
	}
	out, err := rsTool.Execute(context.Background(), `{"name":"pipe-demo","script":"scripts/check.go","args":["--strict","v1"]}`)
	if err != nil {
		t.Fatalf("run_skill_script failed: %v", err)
	}
	if !strings.Contains(out, "ok args=[--strict v1]") {
		t.Fatalf("unexpected script output: %q", out)
	}

	// 支持省略 scripts/ 前缀的相对路径
	out2, err := rsTool.Execute(context.Background(), `{"name":"pipe-demo","script":"check.go"}`)
	if err != nil || !strings.Contains(out2, "ok args=[]") {
		t.Fatalf("expected short script path to work, err=%v out=%q", err, out2)
	}

	// 安全边界校验：穿越、绝对路径、scripts 外文件、不支持扩展名
	for _, badArgs := range []string{
		`{"name":"pipe-demo","script":"../outside.go"}`,
		`{"name":"pipe-demo","script":"` + strings.ReplaceAll(filepath.Join(skillDir, "scripts", "check.go"), `\`, `\\`) + `"}`,
		`{"name":"pipe-demo","script":"scripts/../outside.go"}`,
		`{"name":"pipe-demo","script":"scripts/bad.txt"}`,
	} {
		if _, err := rsTool.Execute(context.Background(), badArgs); err == nil {
			t.Fatalf("expected error for bad script args %s", badArgs)
		}
	}
}

func TestRunSkillScriptPolicyAndDiscovery(t *testing.T) {
	dec := EvaluateToolPolicy("/repo", ToolCall{
		Function: Function{
			Name:      "run_skill_script",
			Arguments: `{"name":"release-pipeline","script":"scripts/preflight.ps1"}`,
		},
	}, nil)
	if dec.Tier != RiskL1Elevated || !dec.AllowSessionTrust || dec.ScopeKey != "run_skill_script:release-pipeline" {
		t.Fatalf("unexpected policy decision: %+v", dec)
	}

	badDec := EvaluateToolPolicy("/repo", ToolCall{
		Function: Function{
			Name:      "run_skill_script",
			Arguments: `{"name":"release-pipeline","script":"../../evil.ps1"}`,
		},
	}, nil)
	if badDec.Tier != RiskL3Forbidden {
		t.Fatalf("expected L3_FORBIDDEN on traversal, got %+v", badDec)
	}

	td := NewToolDiscovery(14)
	if !td.coreTools["run_skill_script"] {
		t.Fatal("expected run_skill_script in defaultDiscoveryCoreTools")
	}
}

func TestSubAgentsInheritSkillsByRole(t *testing.T) {
	ws := t.TempDir()
	skillDir := filepath.Join(ws, ".goagent", "skills", "review-guide")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: review-guide\ndescription: Review checklist.\n---\nCheck security.\n"), 0644); err != nil {
		t.Fatal(err)
	}

	a := newTestAgent(t)
	a.WorkDir = ws
	a.TraceDir = t.TempDir()
	if err := a.EnableMultiAgent(); err != nil {
		t.Fatalf("EnableMultiAgent failed: %v", err)
	}
	if n := a.EnableSkills(); n < 1 {
		t.Fatalf("expected >=1 skill, got %d", n)
	}

	for _, role := range defaultTeamRoles {
		child, err := a.newChildAgentWithConfig(role.SystemPrompt, role.AllowedTools)
		if err != nil {
			t.Fatalf("newChildAgentWithConfig(%s) failed: %v", role.Name, err)
		}
		if _, err := child.registry.GetTool("load_skill"); err != nil {
			t.Fatalf("role %s missing load_skill: %v", role.Name, err)
		}
		if !strings.Contains(child.SystemPrompt, "review-guide") {
			t.Fatalf("role %s SystemPrompt missing L1 skill index", role.Name)
		}
		_, hasScript := child.registry.GetTool("run_skill_script")
		if role.Name == "coder" && hasScript != nil {
			t.Fatalf("coder should have run_skill_script: %v", hasScript)
		}
		if (role.Name == "reviewer" || role.Name == "researcher") && hasScript == nil {
			t.Fatalf("read-only role %s should NOT have run_skill_script", role.Name)
		}
	}
}

func TestWorkspaceFiveDesignPatternSkillsDiscovered(t *testing.T) {
	// go test ./agent/... 的工作目录为 <repo>/agent，工作区根目录为 ..
	reg := DiscoverSkills("..")
	expected := []struct {
		name string
		file string
	}{
		{"go-agent-conventions", "references/architecture-rules.md"},
		{"release-note-generator", "assets/release-note-template.md"},
		{"go-code-reviewer", "references/review-checklist.md"},
		{"feature-spec-interview", ""},
		{"release-pipeline", "references/release-gates.md"},
	}

	for _, item := range expected {
		l2, err := reg.LoadSkill(item.name, "")
		if err != nil {
			t.Fatalf("workspace skill %q load L2 failed: %v", item.name, err)
		}
		if !strings.Contains(l2, "skill_dir:") {
			t.Fatalf("workspace skill %q L2 missing skill_dir", item.name)
		}
		if item.file != "" {
			l3, err := reg.LoadSkill(item.name, item.file)
			if err != nil || strings.TrimSpace(l3) == "" {
				t.Fatalf("workspace skill %q L3 %q failed: err=%v", item.name, item.file, err)
			}
		}
	}

	if _, err := reg.ResolveSkillScript("release-pipeline", "scripts/preflight.ps1"); err != nil {
		t.Fatalf("ResolveSkillScript for release-pipeline failed: %v", err)
	}

	// 验证 JSON 参数序列化兼容性
	raw, _ := json.Marshal(map[string]any{"name": "release-pipeline", "script": "scripts/preflight.ps1"})
	if len(raw) == 0 {
		t.Fatal("unexpected empty json")
	}
}
