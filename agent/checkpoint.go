package agent

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

const defaultMaxCheckpoints = 30

// Checkpoint 保存某时刻完整的会话消息、步骤清单与 Token 状态快照。
type Checkpoint struct {
	ID           string     `json:"id"`
	Label        string     `json:"label"`
	Auto         bool       `json:"auto"`
	CreatedAt    time.Time  `json:"created_at"`
	Model        string     `json:"model"`
	TurnCount    int        `json:"turn_count"`
	MessageCount int        `json:"message_count"`
	TokensUsed   int64      `json:"tokens_used"`
	Messages     []Message  `json:"messages"`
	Steps        []TaskStep `json:"steps,omitempty"`
}

// CheckpointSummary 为不含消息体的轻量检查点元数据（供列表展示）。
type CheckpointSummary struct {
	ID           string    `json:"id"`
	Label        string    `json:"label"`
	Auto         bool      `json:"auto"`
	CreatedAt    time.Time `json:"created_at"`
	Model        string    `json:"model"`
	TurnCount    int       `json:"turn_count"`
	MessageCount int       `json:"message_count"`
	TokensUsed   int64     `json:"tokens_used"`
}

// CheckpointDiff 描述两个检查点之间的消息、轮次、工具调用与 Token 变化。
type CheckpointDiff struct {
	FromID          string   `json:"from_id"`
	ToID            string   `json:"to_id"`
	MessagesAdded   int      `json:"messages_added"`
	MessagesRemoved int      `json:"messages_removed"`
	UserTurnsDelta  int      `json:"user_turns_delta"`
	ToolCallsAdded  []string `json:"tool_calls_added,omitempty"`
	TokensDelta     int64    `json:"tokens_delta"`
}

// CheckpointManager 管理会话内的执行时间旅行检查点（环形淘汰，线程安全）。
type CheckpointManager struct {
	mu       sync.Mutex
	maxItems int
	seq      int64
	items    []Checkpoint
}

// NewCheckpointManager 创建检查点管理器（默认最多保留 30 个快照）。
func NewCheckpointManager(maxItems int) *CheckpointManager {
	if maxItems <= 0 {
		maxItems = defaultMaxCheckpoints
	}
	return &CheckpointManager{
		maxItems: maxItems,
	}
}

func cloneMessages(msgs []Message) []Message {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		cp := m
		if len(m.ToolCalls) > 0 {
			cp.ToolCalls = make([]ToolCall, len(m.ToolCalls))
			copy(cp.ToolCalls, m.ToolCalls)
		}
		if len(m.Attachments) > 0 {
			cp.Attachments = make([]Attachment, len(m.Attachments))
			copy(cp.Attachments, m.Attachments)
		}
		out[i] = cp
	}
	return out
}

func cloneSteps(steps []TaskStep) []TaskStep {
	if len(steps) == 0 {
		return nil
	}
	out := make([]TaskStep, len(steps))
	copy(out, steps)
	return out
}

func toCheckpointSummary(cp Checkpoint) CheckpointSummary {
	return CheckpointSummary{
		ID:           cp.ID,
		Label:        cp.Label,
		Auto:         cp.Auto,
		CreatedAt:    cp.CreatedAt,
		Model:        cp.Model,
		TurnCount:    cp.TurnCount,
		MessageCount: cp.MessageCount,
		TokensUsed:   cp.TokensUsed,
	}
}

// Save 保存一个深拷贝检查点，超出容量时优先淘汰最早的自动检查点。
func (m *CheckpointManager) Save(cp Checkpoint) CheckpointSummary {
	if m == nil {
		return CheckpointSummary{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	m.seq++
	if strings.TrimSpace(cp.ID) == "" {
		cp.ID = fmt.Sprintf("cp-%d-%d", time.Now().UnixMilli(), m.seq)
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now()
	}
	cp.Messages = cloneMessages(cp.Messages)
	cp.Steps = cloneSteps(cp.Steps)
	cp.MessageCount = len(cp.Messages)

	m.items = append(m.items, cp)
	for len(m.items) > m.maxItems {
		evictIdx := -1
		for i, it := range m.items {
			if it.Auto {
				evictIdx = i
				break
			}
		}
		if evictIdx == -1 {
			evictIdx = 0
		}
		m.items = append(m.items[:evictIdx], m.items[evictIdx+1:]...)
	}
	return toCheckpointSummary(cp)
}

// Get 按 ID 获取检查点深拷贝。
func (m *CheckpointManager) Get(id string) (Checkpoint, bool) {
	if m == nil || strings.TrimSpace(id) == "" {
		return Checkpoint{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, it := range m.items {
		if it.ID == id {
			cp := it
			cp.Messages = cloneMessages(it.Messages)
			cp.Steps = cloneSteps(it.Steps)
			return cp, true
		}
	}
	return Checkpoint{}, false
}

// List 按时间倒序返回全部检查点摘要。
func (m *CheckpointManager) List() []CheckpointSummary {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]CheckpointSummary, 0, len(m.items))
	for i := len(m.items) - 1; i >= 0; i-- {
		out = append(out, toCheckpointSummary(m.items[i]))
	}
	return out
}

// Clear 清空全部检查点（如切换会话时）。
func (m *CheckpointManager) Clear() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.items = nil
	m.mu.Unlock()
}

func countUserTurns(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == "user" {
			n++
		}
	}
	return n
}

func (a *Agent) saveCheckpointLocked(label string, auto bool) CheckpointSummary {
	if a.Checkpoints == nil {
		a.Checkpoints = NewCheckpointManager(defaultMaxCheckpoints)
	}
	return a.Checkpoints.Save(Checkpoint{
		Label:      label,
		Auto:       auto,
		Model:      a.Model,
		TurnCount:  countUserTurns(a.Messages),
		TokensUsed: a.tokensUsed,
		Messages:   a.Messages,
		Steps:      a.GetSteps(),
	})
}

// SaveCheckpoint 手动保存当前执行状态的检查点。
func (a *Agent) SaveCheckpoint(label string) CheckpointSummary {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if strings.TrimSpace(label) == "" {
		label = fmt.Sprintf("manual:turn-%d", countUserTurns(a.Messages))
	}
	return a.saveCheckpointLocked(label, false)
}

// ListCheckpoints 返回当前会话的检查点列表（最新在前）。
func (a *Agent) ListCheckpoints() []CheckpointSummary {
	if a.Checkpoints == nil {
		return nil
	}
	return a.Checkpoints.List()
}

// RestoreCheckpoint 时间旅行回退到指定检查点（回退前自动保存 "auto:before-restore" 以便撤销回退）。
func (a *Agent) RestoreCheckpoint(id string) (CheckpointSummary, error) {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if a.Checkpoints == nil {
		return CheckpointSummary{}, fmt.Errorf("检查点管理器未初始化")
	}
	cp, ok := a.Checkpoints.Get(id)
	if !ok {
		return CheckpointSummary{}, fmt.Errorf("检查点不存在: %s", id)
	}

	a.saveCheckpointLocked("auto:before-restore", true)
	a.Messages = cloneMessages(cp.Messages)
	a.setSteps(cp.Steps)
	a.tokensUsed = cp.TokensUsed
	_ = a.saveMessages()
	if a.ToolCache != nil {
		a.ToolCache.InvalidateAll("checkpoint_restored")
	}
	a.RecordTrace(TraceEvent{
		Type:   "checkpoint_restored",
		Status: "ok",
		Detail: cp.ID + " " + cp.Label,
	})
	return toCheckpointSummary(cp), nil
}

// ForkFromCheckpoint 从指定检查点分叉出一条全新独立会话并切换过去（不影响原会话历史）。
func (a *Agent) ForkFromCheckpoint(id, newTitle string) (string, error) {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if !a.EnableMemory || a.MemoryStore == nil {
		return "", fmt.Errorf("记忆功能未启用，无法分叉持久化会话")
	}
	if a.Checkpoints == nil {
		return "", fmt.Errorf("检查点管理器未初始化")
	}
	cp, ok := a.Checkpoints.Get(id)
	if !ok {
		return "", fmt.Errorf("检查点不存在: %s", id)
	}

	title := strings.TrimSpace(newTitle)
	if title == "" {
		title = "Fork: " + cp.Label
	}
	forked := a.MemoryStore.Create(title)
	if err := a.MemoryStore.ReplaceMessages(forked.ID, cloneMessages(cp.Messages)); err != nil {
		return "", err
	}
	a.CurrentSession = forked
	a.Messages = cloneMessages(cp.Messages)
	a.tokensUsed = cp.TokensUsed
	a.setSteps(cp.Steps)
	a.Checkpoints.Clear()
	a.saveCheckpointLocked("fork:"+cp.Label, false)
	if a.ToolCache != nil {
		a.ToolCache.InvalidateAll("checkpoint_forked")
	}
	return forked.ID, nil
}

// DiffCheckpoints 对比两个检查点之间的消息增减、用户轮次变化、新增工具调用与 Token 差值。
func (a *Agent) DiffCheckpoints(fromID, toID string) (CheckpointDiff, error) {
	if a.Checkpoints == nil {
		return CheckpointDiff{}, fmt.Errorf("检查点管理器未初始化")
	}
	fromCP, ok := a.Checkpoints.Get(fromID)
	if !ok {
		return CheckpointDiff{}, fmt.Errorf("起始检查点不存在: %s", fromID)
	}
	toCP, ok := a.Checkpoints.Get(toID)
	if !ok {
		return CheckpointDiff{}, fmt.Errorf("目标检查点不存在: %s", toID)
	}

	common := 0
	limit := len(fromCP.Messages)
	if len(toCP.Messages) < limit {
		limit = len(toCP.Messages)
	}
	for common < limit {
		fm := fromCP.Messages[common]
		tm := toCP.Messages[common]
		if fm.Role != tm.Role || fm.Message != tm.Message || fm.ToolCallID != tm.ToolCallID {
			break
		}
		common++
	}

	var addedTools []string
	for _, m := range toCP.Messages[common:] {
		for _, tc := range m.ToolCalls {
			if tc.Function.Name != "" {
				addedTools = append(addedTools, tc.Function.Name)
			}
		}
	}

	return CheckpointDiff{
		FromID:          fromID,
		ToID:            toID,
		MessagesAdded:   len(toCP.Messages) - common,
		MessagesRemoved: len(fromCP.Messages) - common,
		UserTurnsDelta:  toCP.TurnCount - fromCP.TurnCount,
		ToolCallsAdded:  addedTools,
		TokensDelta:     toCP.TokensUsed - fromCP.TokensUsed,
	}, nil
}
