package agent

import (
	"agent/internal/platform"
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxTraceFiles = 50
	maxTraceDetailBytes  = 512
)

// TraceEvent 记录 Agent 单次运行的生命周期事件（对齐 Google Observability 最小事件集）。
type TraceEvent struct {
	Timestamp  time.Time `json:"timestamp"`
	RunID      string    `json:"run_id,omitempty"`
	SessionID  string    `json:"session_id,omitempty"`
	Step       int       `json:"step,omitempty"`
	Type       string    `json:"type"`
	Model      string    `json:"model,omitempty"`
	Tool       string    `json:"tool,omitempty"`
	DurationMs int64     `json:"duration_ms,omitempty"`
	Tokens     int       `json:"tokens,omitempty"`
	Status     string    `json:"status,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	StopReason string    `json:"stop_reason,omitempty"`
}

var (
	traceFileMu sync.Mutex
	secretSkRe  = regexp.MustCompile(`(?i)\b(sk-[A-Za-z0-9_\-]{8,}|Bearer\s+[A-Za-z0-9._\-]{8,}|(api_?key|token|secret|password)\s*[:=]\s*[^\s,;]+)`)
)

func (a *Agent) traceDir() string {
	if strings.TrimSpace(a.TraceDir) != "" {
		return platform.ExpandHome(a.TraceDir)
	}
	return filepath.Join(platform.ConfigDir(), "traces")
}

func sanitizeTraceDetail(s string) string {
	if s == "" {
		return ""
	}
	masked := secretSkRe.ReplaceAllString(s, "***MASKED***")
	return truncLong(masked, maxTraceDetailBytes)
}

func isSafeTraceID(id string) bool {
	if id == "" || len(id) > 80 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

// RecordTrace 记录一条脱敏后的运行态轨迹事件到 JSONL 文件（失败静默降级，不阻断主循环）。
func (a *Agent) RecordTrace(ev TraceEvent) {
	if a == nil || a.DisableTrace {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}
	if ev.RunID == "" {
		a.ctrlMu.Lock()
		if a.runCtrl != nil {
			ev.RunID = a.runCtrl.runID
		}
		a.ctrlMu.Unlock()
	}
	if ev.SessionID == "" {
		ev.SessionID = a.CurrentSessionID()
	}
	ev.Detail = sanitizeTraceDetail(ev.Detail)

	fileID := ev.RunID
	if !isSafeTraceID(fileID) {
		fileID = "general"
	}

	dir := a.traceDir()
	traceFileMu.Lock()
	if err := os.MkdirAll(dir, 0755); err == nil {
		path := filepath.Join(dir, fileID+".jsonl")
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644); err == nil {
			if data, err := json.Marshal(ev); err == nil {
				_, _ = f.Write(append(data, '\n'))
			}
			_ = f.Close()
		}
	}
	traceFileMu.Unlock()

	if a.OnTraceEvent != nil {
		a.OnTraceEvent(ev)
	}
	a.emitEvent(EventTrace, ev)
}

func pruneOldTraces(dir string, maxFiles int) {
	if maxFiles <= 0 || strings.TrimSpace(dir) == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type fileItem struct {
		name    string
		modTime time.Time
	}
	var items []fileItem
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".jsonl" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, fileItem{name: e.Name(), modTime: info.ModTime()})
	}
	if len(items) <= maxFiles {
		return
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].modTime.After(items[j].modTime)
	})
	for _, old := range items[maxFiles:] {
		_ = os.Remove(filepath.Join(dir, old.name))
	}
}

// ListRecentTraces 返回最近的 run_id 列表（按修改时间倒序）。
func (a *Agent) ListRecentTraces(limit int) ([]string, error) {
	dir := a.traceDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	type fileItem struct {
		id      string
		modTime time.Time
	}
	var items []fileItem
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".jsonl" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, fileItem{
			id:      strings.TrimSuffix(e.Name(), ".jsonl"),
			modTime: info.ModTime(),
		})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].modTime.After(items[j].modTime)
	})
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.id
	}
	return out, nil
}

// ReadTrace 读取指定 runID 的完整轨迹事件序列。
func (a *Agent) ReadTrace(runID string) ([]TraceEvent, error) {
	if !isSafeTraceID(runID) {
		return nil, fmt.Errorf("无效 run_id: %q", runID)
	}
	path := filepath.Join(a.traceDir(), runID+".jsonl")
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var events []TraceEvent
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev TraceEvent
		if err := json.Unmarshal([]byte(line), &ev); err == nil {
			events = append(events, ev)
		}
	}
	return events, scanner.Err()
}
