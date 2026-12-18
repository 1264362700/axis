package agent

import (
	"agent/platform"
	"agent/tool"
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	experienceMarker           = "【历史经验与避坑记忆】"
	maxExperienceLessonRunes   = 500
	defaultExperiencePromptCap = 2000
)

// Experience 描述一条跨会话持久化的工作区或全局经验教训。
type Experience struct {
	ID        string    `json:"id"`
	Scope     string    `json:"scope"`    // workspace | global
	Category  string    `json:"category"` // pitfall | preference | fact | workflow
	Tags      []string  `json:"tags,omitempty"`
	Lesson    string    `json:"lesson"`
	Hits      int       `json:"hits"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ExperienceStore 管理跨会话的 JSONL 经验记忆（支持工作区与全局双作用域、去重与相关性召回）。
type ExperienceStore struct {
	mu            sync.RWMutex
	globalPath    string
	workspacePath string
	items         []Experience
}

// NewExperienceStore 初始化经验存储并加载全局与工作区历史经验（缺失或损坏行静默跳过）。
func NewExperienceStore(globalPath, workspaceDir string) *ExperienceStore {
	gPath := strings.TrimSpace(globalPath)
	if gPath == "" {
		gPath = filepath.Join(platform.ConfigDir(), "experiences.jsonl")
	} else {
		gPath = platform.ExpandHome(gPath)
	}

	var wPath string
	if strings.TrimSpace(workspaceDir) != "" {
		wPath = filepath.Join(platform.ExpandHome(workspaceDir), ".goagent", "experiences.jsonl")
	}

	store := &ExperienceStore{
		globalPath:    gPath,
		workspacePath: wPath,
	}
	store.loadFile(gPath, "global")
	if wPath != "" && wPath != gPath {
		store.loadFile(wPath, "workspace")
	}
	return store
}

func (s *ExperienceStore) loadFile(path, defaultScope string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 16*1024), 512*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var exp Experience
		if err := json.Unmarshal([]byte(line), &exp); err != nil {
			continue
		}
		if strings.TrimSpace(exp.Lesson) == "" {
			continue
		}
		if exp.Scope == "" {
			exp.Scope = defaultScope
		}
		if exp.Category == "" {
			exp.Category = "fact"
		}
		if exp.ID == "" {
			exp.ID = makeExperienceID(exp.Scope, exp.Lesson)
		}
		s.items = append(s.items, exp)
	}
}

func makeExperienceID(scope, lesson string) string {
	sum := sha1.Sum([]byte(scope + "|" + strings.ToLower(strings.TrimSpace(lesson))))
	return "exp-" + hex.EncodeToString(sum[:6])
}

func normalizeExperienceCategory(cat string) string {
	switch strings.ToLower(strings.TrimSpace(cat)) {
	case "pitfall", "preference", "fact", "workflow":
		return strings.ToLower(strings.TrimSpace(cat))
	default:
		return "fact"
	}
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func mergeTags(existing, incoming []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, t := range append(existing, incoming...) {
		t = strings.TrimSpace(t)
		low := strings.ToLower(t)
		if t != "" && !seen[low] {
			seen[low] = true
			out = append(out, t)
		}
	}
	return out
}

func (s *ExperienceStore) persistScopeLocked(scope string) error {
	path := s.globalPath
	if scope == "workspace" && s.workspacePath != "" {
		path = s.workspacePath
	}
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}

	var buf strings.Builder
	for _, it := range s.items {
		if it.Scope != scope {
			continue
		}
		data, err := json.Marshal(it)
		if err != nil {
			continue
		}
		buf.Write(data)
		buf.WriteByte('\n')
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(buf.String()), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Remember 记录或更新一条经验教训，按作用域与内容自动去重并原子持久化到 JSONL。
func (s *ExperienceStore) Remember(exp Experience) (Experience, error) {
	if s == nil {
		return Experience{}, fmt.Errorf("经验存储未初始化")
	}
	lesson := strings.TrimSpace(exp.Lesson)
	if lesson == "" {
		return Experience{}, fmt.Errorf("lesson 不能为空")
	}
	lesson = truncateRunes(lesson, maxExperienceLessonRunes)

	scope := strings.ToLower(strings.TrimSpace(exp.Scope))
	if scope != "global" && scope != "workspace" {
		if s.workspacePath != "" {
			scope = "workspace"
		} else {
			scope = "global"
		}
	}
	if scope == "workspace" && s.workspacePath == "" {
		scope = "global"
	}

	cat := normalizeExperienceCategory(exp.Category)
	now := time.Now()
	normLesson := strings.ToLower(lesson)

	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.items {
		cur := &s.items[i]
		if cur.Scope == scope && ((exp.ID != "" && cur.ID == exp.ID) || strings.ToLower(strings.TrimSpace(cur.Lesson)) == normLesson) {
			cur.Category = cat
			cur.Lesson = lesson
			cur.Tags = mergeTags(cur.Tags, exp.Tags)
			cur.UpdatedAt = now
			if err := s.persistScopeLocked(scope); err != nil {
				return *cur, err
			}
			return *cur, nil
		}
	}

	id := strings.TrimSpace(exp.ID)
	if id == "" {
		id = makeExperienceID(scope, lesson)
	}
	created := Experience{
		ID:        id,
		Scope:     scope,
		Category:  cat,
		Tags:      mergeTags(nil, exp.Tags),
		Lesson:    lesson,
		Hits:      exp.Hits,
		UpdatedAt: now,
	}
	s.items = append(s.items, created)
	if err := s.persistScopeLocked(scope); err != nil {
		return created, err
	}
	return created, nil
}

// Forget 删除指定 ID 的经验并持久化对应作用域文件。
func (s *ExperienceStore) Forget(id string) bool {
	if s == nil || strings.TrimSpace(id) == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, it := range s.items {
		if it.ID == id {
			scope := it.Scope
			s.items = append(s.items[:i], s.items[i+1:]...)
			_ = s.persistScopeLocked(scope)
			return true
		}
	}
	return false
}

// List 返回指定作用域（或全部）的经验列表，按更新时间倒序排列。
func (s *ExperienceStore) List(scope string) []Experience {
	if s == nil {
		return nil
	}
	scope = strings.ToLower(strings.TrimSpace(scope))
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []Experience
	for _, it := range s.items {
		if scope != "" && it.Scope != scope {
			continue
		}
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}

// Recall 根据查询语义检索最相关的 topK 条经验；空查询时按命中次数与更新时间返回。
func (s *ExperienceStore) Recall(query string, topK int) []Experience {
	if s == nil {
		return nil
	}
	if topK <= 0 {
		topK = 5
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.items) == 0 {
		return nil
	}

	q := strings.TrimSpace(query)
	if q == "" {
		cp := make([]Experience, len(s.items))
		copy(cp, s.items)
		sort.Slice(cp, func(i, j int) bool {
			if cp[i].Hits != cp[j].Hits {
				return cp[i].Hits > cp[j].Hits
			}
			return cp[i].UpdatedAt.After(cp[j].UpdatedAt)
		})
		if len(cp) > topK {
			cp = cp[:topK]
		}
		return cp
	}

	qTokens := tokenize(q)
	if len(qTokens) == 0 {
		return nil
	}
	qSet := make(map[string]bool, len(qTokens))
	for _, tk := range qTokens {
		qSet[tk] = true
	}

	type scored struct {
		exp   Experience
		score float64
	}
	var matches []scored
	for _, it := range s.items {
		doc := it.Lesson + " " + strings.Join(it.Tags, " ")
		dTokens := tokenize(doc)
		if len(dTokens) == 0 {
			continue
		}
		dSet := make(map[string]bool, len(dTokens))
		for _, tk := range dTokens {
			dSet[tk] = true
		}
		overlap := 0
		for qt := range qSet {
			if dSet[qt] {
				overlap++
			}
		}
		if overlap == 0 {
			continue
		}
		score := float64(overlap) / float64(len(qSet))
		if it.Scope == "workspace" {
			score += 0.25
		}
		hits := it.Hits
		if hits > 10 {
			hits = 10
		}
		score += 0.05 * float64(hits)
		matches = append(matches, scored{exp: it, score: score})
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].exp.UpdatedAt.After(matches[j].exp.UpdatedAt)
	})
	if len(matches) > topK {
		matches = matches[:topK]
	}
	out := make([]Experience, len(matches))
	for i, m := range matches {
		out[i] = m.exp
	}
	return out
}

// FormatPromptBlock 召回相关经验并格式化为可注入 System 消息的精简块，同时累计命中计数。
func (s *ExperienceStore) FormatPromptBlock(query string, topK, maxBytes int) string {
	matched := s.Recall(query, topK)
	if len(matched) == 0 {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = defaultExperiencePromptCap
	}

	matchedIDs := make(map[string]bool, len(matched))
	for _, m := range matched {
		matchedIDs[m.ID] = true
	}
	s.mu.Lock()
	for i := range s.items {
		if matchedIDs[s.items[i].ID] {
			s.items[i].Hits++
		}
	}
	s.mu.Unlock()

	var sb strings.Builder
	sb.WriteString(experienceMarker)
	sb.WriteString("\n以下是与当前任务相关的历史经验与偏好（优先遵守，避免重蹈覆辙）：\n")
	for _, m := range matched {
		line := fmt.Sprintf("- [%s/%s] %s\n", m.Scope, m.Category, m.Lesson)
		if sb.Len()+len(line) > maxBytes {
			break
		}
		sb.WriteString(line)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// RememberLessonTool 允许模型主动沉淀踩坑经验、项目规范与用户偏好。
type RememberLessonTool struct {
	store *ExperienceStore
}

var _ tool.Tool = (*RememberLessonTool)(nil)

func (t *RememberLessonTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "remember_lesson",
		Description: "将重要的踩坑经验（pitfall）、用户偏好（preference）、项目事实（fact）或工作流约定（workflow）持久化到跨会话记忆中，供后续对话自动召回。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"lesson": map[string]any{
					"type":        "string",
					"description": "简洁明确的一条经验或结论（建议 1~2 句话）",
				},
				"category": map[string]any{
					"type":        "string",
					"enum":        []string{"pitfall", "preference", "fact", "workflow"},
					"description": "经验类别，默认 fact",
				},
				"scope": map[string]any{
					"type":        "string",
					"enum":        []string{"workspace", "global"},
					"description": "作用域：workspace（仅当前项目）或 global（跨项目全局），默认 workspace",
				},
				"tags": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "可选关键词标签，提升后续召回准确度",
				},
			},
			"required": []string{"lesson"},
		},
	}
}

func (t *RememberLessonTool) Execute(_ context.Context, argument string) (string, error) {
	var args struct {
		Lesson   string   `json:"lesson"`
		Category string   `json:"category,omitempty"`
		Scope    string   `json:"scope,omitempty"`
		Tags     []string `json:"tags,omitempty"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	saved, err := t.store.Remember(Experience{
		Lesson:   args.Lesson,
		Category: args.Category,
		Scope:    args.Scope,
		Tags:     args.Tags,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("已记住经验 [%s] (%s/%s): %s", saved.ID, saved.Scope, saved.Category, saved.Lesson), nil
}

// RecallLessonsTool 允许模型按关键词主动检索历史经验记忆。
type RecallLessonsTool struct {
	store *ExperienceStore
}

var _ tool.Tool = (*RecallLessonsTool)(nil)

func (t *RecallLessonsTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "recall_lessons",
		Description: "按关键词检索跨会话沉淀的历史经验、踩坑记录与项目约定。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "检索关键词（留空则返回最常用的经验）",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "返回条数上限，默认 5",
				},
			},
		},
	}
}

func (t *RecallLessonsTool) Execute(_ context.Context, argument string) (string, error) {
	var args struct {
		Query string `json:"query,omitempty"`
		Limit int    `json:"limit,omitempty"`
	}
	if strings.TrimSpace(argument) != "" {
		if err := json.Unmarshal([]byte(argument), &args); err != nil {
			return "", fmt.Errorf("参数解析失败: %w", err)
		}
	}
	items := t.store.Recall(args.Query, args.Limit)
	if len(items) == 0 {
		return "未找到匹配的历史经验。", nil
	}
	var sb strings.Builder
	for i, it := range items {
		fmt.Fprintf(&sb, "%d. [%s] (%s/%s) %s\n", i+1, it.ID, it.Scope, it.Category, it.Lesson)
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// EnableExperiences 初始化跨会话经验记忆并注册 remember_lesson / recall_lessons 工具，返回已加载经验条数。
func (a *Agent) EnableExperiences(globalPath, workspaceDir string) int {
	if workspaceDir == "" {
		workspaceDir = a.WorkDir
	}
	store := NewExperienceStore(globalPath, workspaceDir)
	a.ExperienceStore = store
	a.EnableExperience = true

	if a.registry != nil {
		if _, err := a.registry.GetTool("remember_lesson"); err != nil {
			_ = a.Register(&RememberLessonTool{store: store})
		}
		if _, err := a.registry.GetTool("recall_lessons"); err != nil {
			_ = a.Register(&RecallLessonsTool{store: store})
		}
	}
	return len(store.List(""))
}

// InjectExperiences 检索与当前输入相关的历史经验并注入上下文（替换旧经验块避免重复累积）。
func (a *Agent) InjectExperiences(query string) {
	if a == nil || !a.EnableExperience || a.ExperienceStore == nil {
		return
	}
	cleaned := make([]Message, 0, len(a.Messages))
	for _, m := range a.Messages {
		if m.Role == "system" && strings.Contains(m.Message, experienceMarker) {
			continue
		}
		cleaned = append(cleaned, m)
	}
	a.Messages = cleaned

	block := a.ExperienceStore.FormatPromptBlock(query, 5, defaultExperiencePromptCap)
	if block == "" {
		return
	}
	expMsg := Message{
		Role:    "system",
		Message: block,
	}
	if len(a.Messages) > 0 {
		a.Messages = append(a.Messages[:1], append([]Message{expMsg}, a.Messages[1:]...)...)
	} else {
		a.Messages = []Message{expMsg}
	}
}
