package agent

import (
	"agent/platform"
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	skillL1Marker        = "【可用技能目录（L1 渐进披露）】"
	maxSkillHeaderBytes  = 4096
	maxSkillContentBytes = 24 * 1024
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
	sb.WriteString("\n遇到匹配任务时，请先调用 `load_skill`（传 `name`）按需加载对应技能正文；如需查看附带脚本或参考文档再传 `file` 参数：\n")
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
	return truncLong(text, maxSkillContentBytes), nil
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

// EnableSkills 扫描并启用渐进式技能目录（注册 load_skill 工具并向 SystemPrompt 注入精简 L1 目录）。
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
	}
	indexBlock := reg.FormatL1Index()
	if indexBlock != "" && !strings.Contains(a.SystemPrompt, skillL1Marker) {
		newPrompt := strings.TrimRight(a.SystemPrompt, "\n") + "\n\n" + indexBlock
		_ = a.SetSystemPrompt(newPrompt)
	}
	return reg.Count()
}
