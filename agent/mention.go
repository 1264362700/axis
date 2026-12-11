package agent

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var fileMentionRe = regexp.MustCompile(`(?:^|\s)@([A-Za-z0-9_.\-/\\]+)`)

const (
	maxMentionFiles = 3
	maxMentionBytes = 12 * 1024
)

// ExpandFileMentions 解析用户输入中的 `@relative/path` 引用，
// 安全读取工作区内的非二进制文本文件（带行号），作为上下文附在消息末尾，减少模型盲目探索轮次。
func ExpandFileMentions(workDir, input string) string {
	if workDir == "" {
		var err error
		workDir, err = os.Getwd()
		if err != nil {
			return input
		}
	}
	absRoot, err := filepath.Abs(workDir)
	if err != nil {
		return input
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}

	matches := fileMentionRe.FindAllStringSubmatch(input, -1)
	if len(matches) == 0 {
		return input
	}

	seen := make(map[string]bool)
	var blocks []string

	for _, m := range matches {
		if len(blocks) >= maxMentionFiles {
			break
		}
		rawRef := strings.TrimRight(m[1], ".,;:!?)]}")
		if rawRef == "" || seen[rawRef] {
			continue
		}
		seen[rawRef] = true

		cleanRel := filepath.Clean(rawRef)
		if filepath.IsAbs(cleanRel) || strings.HasPrefix(cleanRel, "..") {
			continue
		}
		target := filepath.Join(absRoot, cleanRel)
		resolvedTarget, err := filepath.EvalSymlinks(target)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(absRoot, resolvedTarget)
		if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			continue
		}
		info, err := os.Stat(resolvedTarget)
		if err != nil || info.IsDir() || info.Size() > 512*1024 {
			continue
		}
		data, err := os.ReadFile(resolvedTarget)
		if err != nil {
			continue
		}
		sampleLen := len(data)
		if sampleLen > 512 {
			sampleLen = 512
		}
		if bytes.IndexByte(data[:sampleLen], 0) >= 0 {
			continue // 跳过二进制文件
		}

		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		truncated := false
		if len(text) > maxMentionBytes {
			cut := maxMentionBytes
			for cut > 0 && text[cut]&0xC0 == 0x80 {
				cut--
			}
			text = text[:cut]
			truncated = true
		}

		lines := strings.Split(text, "\n")
		var numbered strings.Builder
		for i, line := range lines {
			fmt.Fprintf(&numbered, "%4d | %s\n", i+1, line)
		}
		if truncated {
			numbered.WriteString("... [文件已截断，完整内容请用 read_file 查看]\n")
		}
		blocks = append(blocks, fmt.Sprintf("--- 引用文件: %s ---\n%s", filepath.ToSlash(rel), numbered.String()))
	}

	if len(blocks) == 0 {
		return input
	}
	return input + "\n\n【工作区引用文件内容】\n" + strings.Join(blocks, "\n")
}
