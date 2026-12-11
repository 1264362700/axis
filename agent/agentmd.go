package agent

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// maxAgentMDRunes 单个 AGENT.md 文件的最大载入字符数（对齐主流 Agent 的规则文件上限）。
const maxAgentMDRunes = 12000

// LoadAgentMD 分层加载用户指令文件：
//  1. 全局层：~/.goagent/AGENT.md（跨项目偏好）
//  2. 项目层：<workDir>/AGENT.md（当前项目规则，冲突时更具体，故排在后面）
//
// 单文件超过 12000 字符时截断并标注。两层均不存在时返回空串。
func LoadAgentMD(workDir string) string {
	var sections []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if s := readAgentMDFile(filepath.Join(home, ".goagent", "AGENT.md")); s != "" {
			sections = append(sections, "### 全局指令（~/.goagent/AGENT.md）\n"+s)
		}
	}
	if workDir == "" {
		if cwd, err := os.Getwd(); err == nil {
			workDir = cwd
		}
	}
	if s := readAgentMDFile(filepath.Join(workDir, "AGENT.md")); s != "" {
		sections = append(sections, "### 项目指令（AGENT.md）\n"+s)
	}
	if len(sections) == 0 {
		return ""
	}
	return "用户分层指令（与默认准则冲突时优先遵守）：\n\n" + strings.Join(sections, "\n\n")
}

// ComposeSystemPrompt 组装最终系统提示词：默认提示词 + 分层 AGENT.md 指令。
// SYSTEM_PROMPT 环境变量非空时由调用方整体覆盖，不走本函数。
func ComposeSystemPrompt(workDir string) string {
	base := BuildDefaultSystemPrompt(workDir)
	if extra := LoadAgentMD(workDir); extra != "" {
		return base + "\n\n" + extra
	}
	return base
}

// readAgentMDFile 读取单个规则文件，空文件返回空串，超长按字符截断。
func readAgentMDFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return ""
	}
	if r := []rune(s); len(r) > maxAgentMDRunes {
		s = string(r[:maxAgentMDRunes]) + "\n…(AGENT.md 已截断，原文共 " + strconv.Itoa(len(r)) + " 字符)"
	}
	return s
}
