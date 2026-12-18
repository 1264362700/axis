package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// SpillThresholdBytes 超过此字节数的大工具输出自动落盘。
	SpillThresholdBytes = 8 * 1024
	// SpillThresholdLines 超过此行数的大工具输出自动落盘。
	SpillThresholdLines = 200
	// MicroCompactKeepRecent 微压缩保留最近 N 条消息不折叠。
	MicroCompactKeepRecent = 6
	// MicroCompactMinBytes 仅折叠超过此字节数的早期工具输出。
	MicroCompactMinBytes = 500
	// microCompactPrefix 标记消息已被微压缩，避免重复折叠。
	microCompactPrefix = "[微压缩:"
)

// fitAndSpillToolResult 对超长工具输出做 Spill-to-Disk 落盘：
// 完整内容写入会话 scratch 目录，返回给模型头尾预览与文件路径；未超阈值则走 fitToolResult。
func (a *Agent) fitAndSpillToolResult(callID, toolName, result string) string {
	lines := strings.Split(result, "\n")
	if len(result) <= SpillThresholdBytes && len(lines) <= SpillThresholdLines {
		return fitToolResult(toolName, result)
	}

	scratchBase := strings.TrimSpace(a.ScratchDir)
	if scratchBase == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			scratchBase = filepath.Join(home, ".goagent", "scratch")
		} else {
			scratchBase = filepath.Join(os.TempDir(), "goagent_scratch")
		}
	}
	sessDir := "default"
	if sid := sanitizeSessionDirName(a.CurrentSessionID()); sid != "" {
		sessDir = sid
	}
	dir := filepath.Join(scratchBase, sessDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fitToolResult(toolName, result)
	}

	safeID := sanitizeScratchFilePart(callID)
	if safeID == "" {
		safeID = fmt.Sprintf("%d", time.Now().UnixNano())
	}
	safeTool := sanitizeScratchFilePart(toolName)
	if safeTool == "" {
		safeTool = "tool"
	}
	filePath := filepath.Join(dir, fmt.Sprintf("%s_%s.log", safeTool, safeID))
	if err := os.WriteFile(filePath, []byte(result), 0644); err != nil {
		return fitToolResult(toolName, result)
	}

	const headLines = 35
	const tailLines = 25
	var preview string
	if len(lines) <= headLines+tailLines {
		preview = truncLong(result, SpillThresholdBytes)
	} else {
		head := strings.Join(lines[:headLines], "\n")
		tail := strings.Join(lines[len(lines)-tailLines:], "\n")
		preview = fmt.Sprintf("%s\n\n... [省略中间 %d 行] ...\n\n%s",
			truncLong(head, SpillThresholdBytes/2),
			len(lines)-headLines-tailLines,
			truncLong(tail, SpillThresholdBytes/2),
		)
	}

	return fmt.Sprintf("%s\n\n[完整输出已落盘: %s | 共 %d 行 / %d 字节，如需精读细节请用 read_file(start_line, end_line) 或 grep_search]",
		preview, filePath, len(lines), len(result))
}

func sanitizeSessionDirName(s string) string {
	return sanitizeScratchFilePart(s)
}

func sanitizeScratchFilePart(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= 48 {
			break
		}
	}
	return strings.Trim(b.String(), "_")
}

// MicroCompact L1 零成本微压缩：保留 a.Messages[0] 静态系统提示与最近 keepRecent 条消息，
// 将更早期的大型工具输出原地折叠为简短占位符，减少触发全量 LLM 摘要的频率。
func (a *Agent) MicroCompact(keepRecent int) int {
	if keepRecent < 0 {
		keepRecent = 0
	}
	cutoff := len(a.Messages) - keepRecent
	if cutoff <= 1 {
		return 0
	}
	compacted := 0
	for i := 1; i < cutoff; i++ {
		m := &a.Messages[i]
		if m.Role != "tool" {
			continue
		}
		if len(m.Message) <= MicroCompactMinBytes || strings.HasPrefix(m.Message, microCompactPrefix) {
			continue
		}
		origLen := len(m.Message)
		m.Message = fmt.Sprintf("%s 早期工具输出已折叠，原长 %d 字节]", microCompactPrefix, origLen)
		compacted++
	}
	return compacted
}
