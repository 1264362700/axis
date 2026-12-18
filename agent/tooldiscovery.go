package agent

import (
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

const defaultToolDiscoveryThreshold = 14

var defaultDiscoveryCoreTools = []string{
	"read_file",
	"list_dir",
	"edit_file",
	"write_file",
	"grep_search",
	"find_files",
	"run_command",
	"update_steps",
	"load_skill",
	"run_skill_script",
	"search_tools",
	"remember_lesson",
	"recall_lessons",
}

// ToolDiscovery 管理工具的按需延迟加载：当注册工具数超过阈值时，仅暴露核心工具 + 已按需解锁的工具，
// 降低长工具列表对上下文 Token 的占用与中小模型的工具选择幻觉。
type ToolDiscovery struct {
	mu            sync.RWMutex
	enabled       bool
	threshold     int
	forceDeferred bool
	coreTools     map[string]bool
	activated     map[string]bool
}

// NewToolDiscovery 创建动态工具发现控制器。
func NewToolDiscovery(threshold int) *ToolDiscovery {
	if threshold <= 0 {
		threshold = defaultToolDiscoveryThreshold
	}
	core := make(map[string]bool, len(defaultDiscoveryCoreTools))
	for _, n := range defaultDiscoveryCoreTools {
		core[n] = true
	}
	return &ToolDiscovery{
		enabled:   true,
		threshold: threshold,
		coreTools: core,
		activated: make(map[string]bool),
	}
}

func (d *ToolDiscovery) SetEnabled(v bool) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.enabled = v
	d.mu.Unlock()
}

func (d *ToolDiscovery) SetForceDeferred(v bool) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.forceDeferred = v
	d.mu.Unlock()
}

func (d *ToolDiscovery) MarkCore(names ...string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	if d.coreTools == nil {
		d.coreTools = make(map[string]bool)
	}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n != "" {
			d.coreTools[n] = true
		}
	}
	d.mu.Unlock()
}

func (d *ToolDiscovery) ResetActivated() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.activated = make(map[string]bool)
	d.mu.Unlock()
}

func (d *ToolDiscovery) Activate(names ...string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	if d.activated == nil {
		d.activated = make(map[string]bool)
	}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n != "" {
			d.activated[n] = true
		}
	}
	d.mu.Unlock()
}

func (d *ToolDiscovery) IsActive(totalTools int) bool {
	if d == nil {
		return false
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if !d.enabled {
		return false
	}
	return d.forceDeferred || totalTools > d.threshold
}

// FilterDefinitions 在延迟加载激活时过滤出核心工具与已解锁工具。
func (d *ToolDiscovery) FilterDefinitions(all []ModelTool) []ModelTool {
	if !d.IsActive(len(all)) {
		return all
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]ModelTool, 0, len(all))
	for _, mt := range all {
		name := mt.Function.Name
		if d.coreTools[name] || d.activated[name] {
			out = append(out, mt)
		}
	}
	return out
}

// SearchToolsTool 允许模型按需检索并动态解锁延迟加载的工具。
type SearchToolsTool struct {
	agent *Agent
}

var _ tool.Tool = (*SearchToolsTool)(nil)

func (s *SearchToolsTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "search_tools",
		Description: "按关键词搜索并动态解锁未在默认列表中的扩展工具（如 git、HTTP、MCP 或子智能体工具），解锁后即可在下一步直接调用。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "需要查找的工具能力关键词（如 git、http、search、move、pipeline 等）",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "最多返回并解锁的工具数量，默认 6",
				},
			},
			"required": []string{"query"},
		},
	}
}

func (s *SearchToolsTool) Execute(_ context.Context, argument string) (string, error) {
	var args struct {
		Query string `json:"query"`
		Limit int    `json:"limit,omitempty"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return "", fmt.Errorf("query 不能为空")
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 6
	}

	toolsMap := s.agent.registry.GetAllTools()
	qLow := strings.ToLower(query)
	qTokens := tokenize(query)
	qSet := make(map[string]bool, len(qTokens))
	for _, tk := range qTokens {
		qSet[tk] = true
	}

	type scored struct {
		name  string
		desc  string
		score float64
	}
	var matches []scored
	for name, t := range toolsMap {
		if name == "search_tools" {
			continue
		}
		def := t.Definition()
		doc := name + " " + def.Description
		dTokens := tokenize(doc)
		dSet := make(map[string]bool, len(dTokens))
		for _, tk := range dTokens {
			dSet[tk] = true
		}

		score := 0.0
		if strings.Contains(strings.ToLower(name), qLow) {
			score += 2.0
		}
		if strings.Contains(strings.ToLower(def.Description), qLow) {
			score += 1.0
		}
		for qt := range qSet {
			if dSet[qt] {
				score += 0.5
			}
		}
		if score > 0 {
			matches = append(matches, scored{
				name:  name,
				desc:  def.Description,
				score: score,
			})
		}
	}

	if len(matches) == 0 {
		return "未找到与关键词匹配的扩展工具。", nil
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].name < matches[j].name
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}

	names := make([]string, len(matches))
	var sb strings.Builder
	sb.WriteString("已匹配并解锁以下工具（下一步可直接调用）：\n")
	for i, m := range matches {
		names[i] = m.name
		fmt.Fprintf(&sb, "- `%s`: %s\n", m.name, m.desc)
	}
	if s.agent.ToolDiscovery != nil {
		s.agent.ToolDiscovery.Activate(names...)
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// EnableToolDiscovery 启用动态工具发现并注册 search_tools 元工具。
func (a *Agent) EnableToolDiscovery(threshold int) {
	if a.ToolDiscovery == nil {
		a.ToolDiscovery = NewToolDiscovery(threshold)
	} else {
		a.ToolDiscovery.SetEnabled(true)
	}
	if a.registry != nil {
		if _, err := a.registry.GetTool("search_tools"); err != nil {
			_ = a.Register(&SearchToolsTool{agent: a})
		}
	}
}
