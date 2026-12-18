package agent

import (
	"encoding/json"
	"strings"
	"sync"
	"time"
)

const (
	defaultToolCacheTTL        = 30 * time.Second
	defaultToolCacheMaxEntries = 128
)

// ToolCacheStats 记录只读工具缓存的命中与失效统计。
type ToolCacheStats struct {
	Hits          int64 `json:"hits"`
	Misses        int64 `json:"misses"`
	Invalidations int64 `json:"invalidations"`
	Entries       int   `json:"entries"`
}

type toolCacheEntry struct {
	value     string
	createdAt time.Time
	expiresAt time.Time
}

// ToolCache 为确定性只读（L0_SAFE）工具提供带写失效的短时缓存，避免重复读盘/搜索浪费 Token 与时间。
type ToolCache struct {
	mu            sync.RWMutex
	enabled       bool
	ttl           time.Duration
	maxEntries    int
	entries       map[string]toolCacheEntry
	nonCacheable  map[string]bool
	hits          int64
	misses        int64
	invalidations int64
}

var defaultNonCacheableTools = []string{
	"Time",
	"http_get",
	"http_request",
	"search",
	"update_steps",
	"remember_lesson",
	"recall_lessons",
	"ask_user_question",
	"exit_plan_mode",
	"researcher",
	"coder",
	"reviewer",
}

// NewToolCache 创建只读工具缓存实例。
func NewToolCache(ttl time.Duration, maxEntries int) *ToolCache {
	if ttl <= 0 {
		ttl = defaultToolCacheTTL
	}
	if maxEntries <= 0 {
		maxEntries = defaultToolCacheMaxEntries
	}
	nc := make(map[string]bool, len(defaultNonCacheableTools))
	for _, n := range defaultNonCacheableTools {
		nc[n] = true
	}
	return &ToolCache{
		enabled:      true,
		ttl:          ttl,
		maxEntries:   maxEntries,
		entries:      make(map[string]toolCacheEntry),
		nonCacheable: nc,
	}
}

func (c *ToolCache) SetEnabled(v bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.enabled = v
	c.mu.Unlock()
}

func (c *ToolCache) MarkNonCacheable(toolName string) {
	if c == nil || strings.TrimSpace(toolName) == "" {
		return
	}
	c.mu.Lock()
	if c.nonCacheable == nil {
		c.nonCacheable = make(map[string]bool)
	}
	c.nonCacheable[toolName] = true
	c.mu.Unlock()
}

func (c *ToolCache) IsCacheable(toolName string) bool {
	if c == nil || strings.TrimSpace(toolName) == "" {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.enabled {
		return false
	}
	return !c.nonCacheable[toolName]
}

func canonicalToolKey(toolName, rawArgs string) string {
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" {
		trimmed = "{}"
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
		if norm, err := json.Marshal(parsed); err == nil {
			return toolName + "|" + string(norm)
		}
	}
	return toolName + "|" + trimmed
}

// Get 查询缓存；若过期则惰性清理并视为未命中。
func (c *ToolCache) Get(toolName, rawArgs string) (string, bool) {
	if c == nil {
		return "", false
	}
	key := canonicalToolKey(toolName, rawArgs)
	now := time.Now()

	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.enabled {
		return "", false
	}
	ent, ok := c.entries[key]
	if !ok {
		c.misses++
		return "", false
	}
	if !ent.expiresAt.IsZero() && now.After(ent.expiresAt) {
		delete(c.entries, key)
		c.misses++
		return "", false
	}
	c.hits++
	return ent.value, true
}

// Set 写入缓存，超出容量时先清理过期项再淘汰最早项。
func (c *ToolCache) Set(toolName, rawArgs, result string) {
	if c == nil {
		return
	}
	key := canonicalToolKey(toolName, rawArgs)
	now := time.Now()

	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.enabled {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]toolCacheEntry)
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxEntries {
		for k, v := range c.entries {
			if now.After(v.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.maxEntries {
			var oldestKey string
			var oldestTime time.Time
			for k, v := range c.entries {
				if oldestKey == "" || v.createdAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.createdAt
				}
			}
			if oldestKey != "" {
				delete(c.entries, oldestKey)
			}
		}
	}
	c.entries[key] = toolCacheEntry{
		value:     result,
		createdAt: now,
		expiresAt: now.Add(c.ttl),
	}
}

// InvalidateAll 清空所有缓存条目（通常在写文件或执行变更命令后触发）。
func (c *ToolCache) InvalidateAll(_ string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if len(c.entries) > 0 {
		c.entries = make(map[string]toolCacheEntry)
		c.invalidations++
	}
	c.mu.Unlock()
}

// Stats 返回缓存命中与失效统计快照。
func (c *ToolCache) Stats() ToolCacheStats {
	if c == nil {
		return ToolCacheStats{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return ToolCacheStats{
		Hits:          c.hits,
		Misses:        c.misses,
		Invalidations: c.invalidations,
		Entries:       len(c.entries),
	}
}

// ToolCacheStats 返回 Agent 只读工具缓存的统计信息。
func (a *Agent) ToolCacheStats() ToolCacheStats {
	if a.ToolCache == nil {
		return ToolCacheStats{}
	}
	return a.ToolCache.Stats()
}
