package agent

import (
	"agent/internal/platform"
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// AuditEntry 记录每次受控工具调用的安全审计日志。
type AuditEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Profile   string    `json:"profile,omitempty"`
	SessionID string    `json:"session_id,omitempty"`
	Tool      string    `json:"tool"`
	Tier      string    `json:"tier"`
	Decision  string    `json:"decision"` // allowed | denied | forbidden
	Reason    string    `json:"reason,omitempty"`
	Arguments string    `json:"arguments,omitempty"`
}

const maxAuditFileBytes = 5 * 1024 * 1024

var auditFileMu sync.Mutex

func (a *Agent) auditPath() string {
	if a.AuditLogPath != "" {
		return a.AuditLogPath
	}
	return filepath.Join(platform.ConfigDir(), "audit.jsonl")
}

// RecordAudit 将一条安全决策写入 JSONL 审计日志（自动脱敏密钥并支持超限轮转，失败不阻断主流程）。
func (a *Agent) RecordAudit(toolName, tier, decision, reason, args string) {
	args = sanitizeTraceDetail(args)
	reason = sanitizeTraceDetail(reason)
	entry := AuditEntry{
		Timestamp: time.Now(),
		Profile:   a.Profile,
		SessionID: a.CurrentSessionID(),
		Tool:      toolName,
		Tier:      tier,
		Decision:  decision,
		Reason:    reason,
		Arguments: args,
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}

	p := a.auditPath()
	auditFileMu.Lock()
	defer auditFileMu.Unlock()
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if info, statErr := os.Stat(p); statErr == nil && info.Size() >= maxAuditFileBytes {
		backup := p + ".1"
		_ = os.Remove(backup)
		_ = os.Rename(p, backup)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(append(line, '\n'))
	_ = f.Close()
}

// ReadRecentAudits 读取最近 limit 条审计日志（按从新到旧返回）。
func (a *Agent) ReadRecentAudits(limit int) ([]AuditEntry, error) {
	if limit <= 0 {
		limit = 20
	}
	p := a.auditPath()
	auditFileMu.Lock()
	defer auditFileMu.Unlock()

	f, err := os.Open(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var all []AuditEntry
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 16*1024), 512*1024)
	for scanner.Scan() {
		var e AuditEntry
		if err := json.Unmarshal(scanner.Bytes(), &e); err == nil {
			all = append(all, e)
		}
	}
	if len(all) > limit {
		all = all[len(all)-limit:]
	}
	// 倒序返回，最新在前
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
		all[i], all[j] = all[j], all[i]
	}
	return all, nil
}
