package plugins

import (
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// GitInspect 提供只读、免审批的 Git 状态、Diff 与提交历史巡检能力。
type GitInspect struct {
	WorkDir string
}

type GitInspectArgs struct {
	Action string `json:"action"` // status | diff | log
	Path   string `json:"path,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

func (g *GitInspect) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "git_inspect",
		Description: "只读 Git 仓库巡检（免审批）。支持 action='status' 查看变更文件、'diff' 查看当前修改差异、'log' 查看最近提交历史。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type": "string",
					"enum": []string{"status", "diff", "log"},
				},
				"path": map[string]any{
					"type":        "string",
					"description": "可选：限定查看的文件或子目录路径",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "仅 action='log' 时生效，默认 10，最大 50",
				},
			},
			"required": []string{"action"},
		},
	}
}

func (g *GitInspect) Execute(ctx context.Context, argument string) (string, error) {
	var args GitInspectArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	workDir := g.WorkDir
	if workDir == "" {
		workDir, _ = os.Getwd()
	}

	var gitArgs []string
	switch args.Action {
	case "status":
		gitArgs = []string{"status", "--short", "--branch"}
	case "diff":
		gitArgs = []string{"diff"}
	case "log":
		limit := args.Limit
		if limit <= 0 || limit > 50 {
			limit = 10
		}
		gitArgs = []string{"log", fmt.Sprintf("-n%d", limit), "--oneline", "--decorate"}
	default:
		return "", fmt.Errorf("不支持的 action: %s（可选 status / diff / log）", args.Action)
	}

	if strings.TrimSpace(args.Path) != "" {
		sb := NewFileSandbox(workDir)
		if _, err := sb.ValidatePath(args.Path); err != nil {
			return "", err
		}
		gitArgs = append(gitArgs, "--", args.Path)
	}

	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", gitArgs...)
	cmd.Dir = workDir
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("git %s 失败: %v (%s)", args.Action, err, text)
	}
	if text == "" {
		return fmt.Sprintf("git %s 无输出（工作区干净或无差异）", args.Action), nil
	}
	const maxLen = 12000
	if len(text) > maxLen {
		text = text[:maxLen] + fmt.Sprintf("\n... [输出已截断至 %d 字节]", maxLen)
	}
	return text, nil
}
