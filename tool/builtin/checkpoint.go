package builtin

import (
	"fmt"
	"os"
	"sync"
	"time"
)

const (
	maxSnapshots       = 50
	maxSnapshotBytes   = 2 * 1024 * 1024
)

// FileSnapshot 记录单次文件写入/编辑/删除前的磁盘状态，用于 /undo 事务回滚。
type FileSnapshot struct {
	Path       string
	Existed    bool
	Content    []byte
	Mode       os.FileMode
	RecordedAt time.Time
}

// FileSnapshotSummary 是给前端或 CLI 展示的轻量快照摘要。
type FileSnapshotSummary struct {
	Path       string    `json:"path"`
	Existed    bool      `json:"existed"`
	Size       int       `json:"size"`
	RecordedAt time.Time `json:"recorded_at"`
}

// FileHistory 线程安全地维护最近的文件写入快照栈。
type FileHistory struct {
	mu    sync.Mutex
	stack []FileSnapshot
}

// NewFileHistory 创建文件历史快照栈。
func NewFileHistory() *FileHistory {
	return &FileHistory{}
}

// RecordBeforeWrite 在写/改/删前拍摄文件快照；超过 2MB 的文件不缓存以控制内存。
func (h *FileHistory) RecordBeforeWrite(absPath string) {
	if h == nil || absPath == "" {
		return
	}
	snap := FileSnapshot{
		Path:       absPath,
		Mode:       0o644,
		RecordedAt: time.Now(),
	}
	info, err := os.Stat(absPath)
	if err == nil && !info.IsDir() {
		if info.Size() > maxSnapshotBytes {
			return
		}
		data, rErr := os.ReadFile(absPath)
		if rErr != nil {
			return
		}
		snap.Existed = true
		snap.Content = data
		snap.Mode = info.Mode()
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	h.stack = append(h.stack, snap)
	if len(h.stack) > maxSnapshots {
		h.stack = h.stack[len(h.stack)-maxSnapshots:]
	}
}

// UndoLast 恢复最近一次文件写入/编辑/删除前的状态。
func (h *FileHistory) UndoLast() (string, error) {
	if h == nil {
		return "", fmt.Errorf("未启用文件快照历史")
	}
	h.mu.Lock()
	if len(h.stack) == 0 {
		h.mu.Unlock()
		return "", fmt.Errorf("没有可撤销的文件改动")
	}
	snap := h.stack[len(h.stack)-1]
	h.stack = h.stack[:len(h.stack)-1]
	h.mu.Unlock()

	if !snap.Existed {
		if err := os.Remove(snap.Path); err != nil && !os.IsNotExist(err) {
			return "", fmt.Errorf("撤销新建文件失败: %w", err)
		}
		return fmt.Sprintf("已撤销新建并删除文件: %s", snap.Path), nil
	}

	mode := snap.Mode
	if mode == 0 {
		mode = 0o644
	}
	if err := os.WriteFile(snap.Path, snap.Content, mode); err != nil {
		return "", fmt.Errorf("恢复文件失败: %w", err)
	}
	return fmt.Sprintf("已恢复文件至修改前状态: %s（%d 字节）", snap.Path, len(snap.Content)), nil
}

// ListSnapshots 返回最近的文件快照摘要（从新到旧）。
func (h *FileHistory) ListSnapshots() []FileSnapshotSummary {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]FileSnapshotSummary, 0, len(h.stack))
	for i := len(h.stack) - 1; i >= 0; i-- {
		s := h.stack[i]
		out = append(out, FileSnapshotSummary{
			Path:       s.Path,
			Existed:    s.Existed,
			Size:       len(s.Content),
			RecordedAt: s.RecordedAt,
		})
	}
	return out
}
