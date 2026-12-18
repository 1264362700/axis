package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// desktopConfig 是桌面端在多个启动周期之间保留的轻量配置，
// 保存在用户配置目录（如 %AppData%\axis\config.json）。
type desktopConfig struct {
	LastWorkspace string `json:"last_workspace,omitempty"`
	Width         int    `json:"width,omitempty"`
	Height        int    `json:"height,omitempty"`
}

type configStore struct {
	mu   sync.Mutex
	path string
	data desktopConfig
}

func newConfigStore() *configStore {
	c := &configStore{}
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		return c
	}
	c.path = filepath.Join(dir, "axis", "config.json")
	if raw, err := os.ReadFile(c.path); err == nil {
		_ = json.Unmarshal(raw, &c.data)
	}
	return c
}

func (c *configStore) Snapshot() desktopConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data
}

func (c *configStore) Update(fn func(*desktopConfig)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(&c.data)
	if c.path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return
	}
	raw, err := json.MarshalIndent(c.data, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(c.path, raw, 0o644)
}
