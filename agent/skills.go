package agent

import (
	"agent/internal/platform"
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	skillL1Marker          = "【可用技能目录（L1 渐进披露）】"
	maxSkillHeaderBytes    = 4096
	maxSkillContentBytes   = 24 * 1024
	maxSkillAttachments    = 50
	maxSkillAttachmentDepth = 3
	defaultSkillScriptSec  = 30
	maxSkillScriptSec      = 120
)

// SkillMeta 描述单个技能的 L1 元数据（常驻低开销索引）。
type SkillMeta struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Dir         string `json:"dir"`
	SkillFile   string `json:"skill_file"`
	Scope       string `json:"scope"` // global | workspace
}

// SkillRegistry 管理按需三级披露的技能目录。
type SkillRegistry struct {
	mu     sync.RWMutex
	skills map[string]SkillMeta
	order  []string
}

// DiscoverSkills 扫描全局 (~/.goagent/skills) 与工作区 (<workDir>/.goagent/skills) 下的 SKILL.md，
// 仅解析前 4KB 元数据构建 L1 索引，工作区同名技能覆盖全局技能。
func DiscoverSkills(workDir string) *SkillRegistry {
	reg := &SkillRegistry{
		skills: make(map[string]SkillMeta),
	}

	var roots []struct {
		dir   string
		scope string
	}
	roots = append(roots, struct {
		dir   string
		scope string
	}{dir: filepath.Join(platform.ConfigDir(), "skills"), scope: "global"})

	if strings.TrimSpace(workDir) != "" {
		roots = append(roots, struct {
			dir   string
			scope string
		}{dir: filepath.Join(platform.ExpandHome(workDir), ".goagent", "skills"), scope: "workspace"})
	}

	for _, r := range roots {
		entries, err := os.ReadDir(r.dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			skillDir := filepath.Join(r.dir, e.Name())
			skillFile := filepath.Join(skillDir, "SKILL.md")
			if info, err := os.Stat(skillFile); err != nil || info.IsDir() {
				continue
			}
			name, desc := parseSkillFrontmatter(skillFile, e.Name())
			reg.addOrReplace(SkillMeta{
				Name:        name,
				Description: desc,
				Dir:         skillDir,
				SkillFile:   skillFile,
				Scope:       r.scope,
			})
		}
	}
	return reg
}

func (r *SkillRegistry) addOrReplace(meta SkillMeta) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.skills[meta.Name]; !exists {
		r.order = append(r.order, meta.Name)
		sort.Strings(r.order)
	}
	r.skills[meta.Name] = meta
}

// Count 返回已发现的技能数量。
func (r *SkillRegistry) Count() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.skills)
}

// FormatL1Index 生成精简的 L1 技能目录，仅包含名称、简短描述与 load_skill 调用提示。
func (r *SkillRegistry) FormatL1Index() string {
	if r == nil {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.order) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(skillL1Marker)
	sb.WriteString("\n遇到匹配任务时，请先调用 `load_skill`（传 `name`）按需加载对应技能正文；如需查看附带参考文档或模板再传 `file` 参数；如需执行技能附带的校验脚本请调用 `run_skill_script`：\n")
	for _, name := range r.order {
		m := r.skills[name]
		desc := strings.TrimSpace(m.Description)
		if len(desc) > 160 {
			desc = truncLong(desc, 160)
		}
		fmt.Fprintf(&sb, "- `%s`: %s\n", m.Name, desc)
	}
	return strings.TrimRight(sb.String(), "\n")
}

func listSkillAttachments(skillDir string) []string {
	var files []string
	_ = filepath.WalkDir(skillDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path == skillDir {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(skillDir, path)
		if err != nil {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		depth := strings.Count(slashRel, "/") + 1
		if d.IsDir() {
			if depth >= maxSkillAttachmentDepth {
				return filepath.SkipDir
			}
			return nil
		}
		if slashRel == "SKILL.md" {
			return nil
		}
		files = append(files, slashRel)
		if len(files) >= maxSkillAttachments {
			return fs.SkipAll
		}
		return nil
	})
	sort.Strings(files)
	return files
}

// LoadSkill 按需读取 L2（SKILL.md 正文）或 L3（技能目录内参考文件），并严格防止路径穿越。
func (r *SkillRegistry) LoadSkill(name, relFile string) (string, error) {
	if r == nil {
		return "", fmt.Errorf("技能系统未启用")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("skill name 不能为空")
	}

	r.mu.RLock()
	meta, ok := r.skills[name]
	r.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("未找到技能: %s", name)
	}

	target := meta.SkillFile
	relFile = strings.TrimSpace(relFile)
	if relFile != "" {
		clean := filepath.Clean(relFile)
		if filepath.IsAbs(clean) {
			return "", fmt.Errorf("禁止使用绝对路径访问技能附件: %s", relFile)
		}
		candidate := filepath.Join(meta.Dir, clean)
		if !platform.IsSubPath(meta.Dir, candidate) {
			return "", fmt.Errorf("访问被拒绝：路径超出技能目录范围")
		}
		target = candidate
	}

	data, err := os.ReadFile(target)
	if err != nil {
		return "", fmt.Errorf("读取技能文件失败: %w", err)
	}
	text := platform.NormalizeNewlines(string(data))
	if relFile != "" {
		return truncLong(text, maxSkillContentBytes), nil
	}

	var footer strings.Builder
	footer.WriteString("\n\n---\n[技能元信息]\nskill_dir: ")
	footer.WriteString(meta.Dir)
	if attachments := listSkillAttachments(meta.Dir); len(attachments) > 0 {
		footer.WriteString("\nattachments:\n")
		for _, f := range attachments {
			footer.WriteString("- ")
			footer.WriteString(f)
			footer.WriteByte('\n')
		}
	}
	footerStr := strings.TrimRight(footer.String(), "\n")
	bodyBudget := maxSkillContentBytes - len(footerStr)
	if bodyBudget < 512 {
		bodyBudget = maxSkillContentBytes
	}
	return truncLong(text, bodyBudget) + footerStr, nil
}

// ResolveSkillScript 解析并校验技能 scripts/ 目录内的脚本路径，严格防止路径穿越。
func (r *SkillRegistry) ResolveSkillScript(name, scriptRel string) (string, error) {
	if r == nil {
		return "", fmt.Errorf("技能系统未启用")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("skill name 不能为空")
	}
	scriptRel = strings.TrimSpace(scriptRel)
	if scriptRel == "" {
		return "", fmt.Errorf("script 不能为空")
	}

	r.mu.RLock()
	meta, ok := r.skills[name]
	r.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("未找到技能: %s", name)
	}

	clean := filepath.Clean(scriptRel)
	if filepath.IsAbs(clean) {
		return "", fmt.Errorf("禁止使用绝对路径执行技能脚本: %s", scriptRel)
	}

	scriptsRoot := filepath.Join(meta.Dir, "scripts")
	var candidate string
	if clean == "scripts" || strings.HasPrefix(clean, "scripts"+string(filepath.Separator)) {
		candidate = filepath.Join(meta.Dir, clean)
	} else {
		candidate = filepath.Join(scriptsRoot, clean)
	}

	if !platform.IsSubPath(scriptsRoot, candidate) || filepath.Clean(candidate) == filepath.Clean(scriptsRoot) {
		return "", fmt.Errorf("访问被拒绝：脚本路径必须位于技能 scripts/ 目录内")
	}
	info, err := os.Stat(candidate)
	if err != nil {
		return "", fmt.Errorf("技能脚本不存在: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("目标路径是目录而非脚本文件: %s", scriptRel)
	}
	return candidate, nil
}

func parseSkillFrontmatter(path, fallbackName string) (string, string) {
	f, err := os.Open(path)
	if err != nil {
		return fallbackName, ""
	}
	defer f.Close()

	buf := make([]byte, maxSkillHeaderBytes)
	n, _ := f.Read(buf)
	text := platform.NormalizeNewlines(string(buf[:n]))
	lines := strings.Split(text, "\n")

	name := fallbackName
	var desc string

	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		inFoldedDesc := false
		var descParts []string
		for i := 1; i < len(lines); i++ {
			line := lines[i]
			trimmed := strings.TrimSpace(line)
			if trimmed == "---" {
				break
			}
			if inFoldedDesc {
				if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
					if trimmed != "" {
						descParts = append(descParts, trimmed)
					}
					continue
				}
				inFoldedDesc = false
			}
			if strings.HasPrefix(trimmed, "name:") {
				v := strings.TrimSpace(strings.TrimPrefix(trimmed, "name:"))
				v = strings.Trim(v, `"'`)
				if v != "" {
					name = v
				}
			} else if strings.HasPrefix(trimmed, "description:") {
				v := strings.TrimSpace(strings.TrimPrefix(trimmed, "description:"))
				if v == ">" || v == ">-" || v == "|" || v == "|-" {
					inFoldedDesc = true
					continue
				}
				v = strings.Trim(v, `"'`)
				if v != "" {
					descParts = append(descParts, v)
				}
			}
		}
		desc = strings.Join(descParts, " ")
	}

	if desc == "" {
		for _, line := range lines {
			t := strings.TrimSpace(strings.TrimLeft(line, "#"))
			if t != "" && t != "---" {
				desc = t
				break
			}
		}
	}
	return name, desc
}

// LoadSkillTool 提供按需读取 L2/L3 技能内容的内置只读工具。
type LoadSkillTool struct {
	registry *SkillRegistry
}

var _ tool.Tool = (*LoadSkillTool)(nil)

func (t *LoadSkillTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "load_skill",
		Description: "按需读取指定技能的完整指令（SKILL.md）或技能目录内的参考文件，避免系统提示词膨胀。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{
					"type":        "string",
					"description": "技能名称（见可用技能目录）",
				},
				"file": map[string]any{
					"type":        "string",
					"description": "可选，技能目录内的相对参考文件路径（如 references/guide.md）",
				},
			},
			"required": []string{"name"},
		},
	}
}

func (t *LoadSkillTool) Execute(_ context.Context, argument string) (string, error) {
	var args struct {
		Name string `json:"name"`
		File string `json:"file,omitempty"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	return t.registry.LoadSkill(args.Name, args.File)
}

// RunSkillScriptTool 提供受控执行技能 scripts/ 目录内脚本的工具。
type RunSkillScriptTool struct {
	registry *SkillRegistry
	workDir  string
}

var _ tool.Tool = (*RunSkillScriptTool)(nil)

func (t *RunSkillScriptTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "run_skill_script",
		Description: "安全执行指定技能 scripts/ 目录内的校验或辅助脚本（仅限技能 scripts 目录，防止路径穿越，工作目录为当前项目根目录）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{
					"type":        "string",
					"description": "技能名称（见可用技能目录）",
				},
				"script": map[string]any{
					"type":        "string",
					"description": "技能 scripts/ 目录内的脚本路径（如 scripts/preflight.ps1 或 preflight.ps1）",
				},
				"args": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "可选，传递给脚本的命令行参数列表",
				},
				"timeout_sec": map[string]any{
					"type":        "integer",
					"description": "可选，超时秒数（默认 30，上限 120）",
				},
			},
			"required": []string{"name", "script"},
		},
	}
}

func (t *RunSkillScriptTool) Execute(ctx context.Context, argument string) (string, error) {
	var args struct {
		Name       string   `json:"name"`
		Script     string   `json:"script"`
		Args       []string `json:"args,omitempty"`
		TimeoutSec int      `json:"timeout_sec,omitempty"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}

	absScript, err := t.registry.ResolveSkillScript(args.Name, args.Script)
	if err != nil {
		return "", err
	}

	timeout := args.TimeoutSec
	if timeout <= 0 {
		timeout = defaultSkillScriptSec
	}
	if timeout > maxSkillScriptSec {
		timeout = maxSkillScriptSec
	}

	ext := strings.ToLower(filepath.Ext(absScript))
	var bin string
	var cmdArgs []string
	switch ext {
	case ".ps1":
		if runtime.GOOS == "windows" {
			bin = "powershell"
		} else {
			bin = "pwsh"
		}
		cmdArgs = append([]string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", absScript}, args.Args...)
	case ".sh":
		bin = "sh"
		cmdArgs = append([]string{absScript}, args.Args...)
	case ".py":
		if _, lookErr := exec.LookPath("python3"); lookErr == nil {
			bin = "python3"
		} else {
			bin = "python"
		}
		cmdArgs = append([]string{absScript}, args.Args...)
	case ".js", ".mjs":
		bin = "node"
		cmdArgs = append([]string{absScript}, args.Args...)
	case ".go":
		bin = "go"
		cmdArgs = append([]string{"run", absScript}, args.Args...)
	default:
		return "", fmt.Errorf("不支持的脚本类型: %s（仅支持 .ps1/.sh/.py/.js/.mjs/.go）", ext)
	}

	execCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	cmd := exec.CommandContext(execCtx, bin, cmdArgs...)
	if strings.TrimSpace(t.workDir) != "" {
		cmd.Dir = platform.ExpandHome(t.workDir)
	}

	out, runErr := cmd.CombinedOutput()
	text := strings.TrimSpace(platform.NormalizeNewlines(string(out)))
	if len(text) > maxSkillContentBytes {
		text = truncLong(text, maxSkillContentBytes)
	}
	if runErr != nil {
		if text != "" {
			return "", fmt.Errorf("脚本执行失败 (%v):\n%s", runErr, text)
		}
		return "", fmt.Errorf("脚本执行失败: %w", runErr)
	}
	if text == "" {
		return "(脚本执行成功，无输出)", nil
	}
	return text, nil
}

// EnableSkills 扫描并启用渐进式技能目录（注册 load_skill 与 run_skill_script 工具并向 SystemPrompt 注入精简 L1 目录）。
func (a *Agent) EnableSkills() int {
	reg := DiscoverSkills(a.WorkDir)
	a.Skills = reg
	if reg.Count() == 0 {
		return 0
	}
	if a.registry != nil {
		if _, err := a.registry.GetTool("load_skill"); err != nil {
			_ = a.Register(&LoadSkillTool{registry: reg})
		}
		if _, err := a.registry.GetTool("run_skill_script"); err != nil {
			_ = a.Register(&RunSkillScriptTool{registry: reg, workDir: a.WorkDir})
		}
	}
	indexBlock := reg.FormatL1Index()
	if indexBlock != "" && !strings.Contains(a.SystemPrompt, skillL1Marker) {
		newPrompt := strings.TrimRight(a.SystemPrompt, "\n") + "\n\n" + indexBlock
		_ = a.SetSystemPrompt(newPrompt)
	}
	return reg.Count()
}
