package tool

import (
	"fmt"
	"sync"
)

// Registry 工具注册中心（并发安全：Register 与 GetTool 可被多 goroutine 同时调用）。
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

func (t *Registry) Register(tool Tool) error {
	name := tool.Definition().Name
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := t.tools[name]; exists {
		return fmt.Errorf("重复注册")
	}
	t.tools[name] = tool
	return nil
}

func (t *Registry) GetTool(name string) (Tool, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	tl := t.tools[name]
	if tl == nil {
		return nil, fmt.Errorf("未注册的插件: %s", name)
	}
	return tl, nil
}

// GetAllTools 返回工具表的快照副本，调用方可安全遍历而不阻塞注册。
func (t *Registry) GetAllTools() map[string]Tool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make(map[string]Tool, len(t.tools))
	for name, tl := range t.tools {
		out[name] = tl
	}
	return out
}

func NewToolRegistry() *Registry {
	return &Registry{
		tools: make(map[string]Tool),
	}
}
