package plugins

import (
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"
)

type RunCommand struct {
	WorkDir     string
	AllowedCmds []string
	AllowShell  bool
	MaxOutput   int
	TimeoutSec  int
}

type RunCommandArgs struct {
	Command string `json:"command"`
	Args    string `json:"args,omitempty"` // 可选参数，支持单双引号与转义
	Cwd     string `json:"cwd,omitempty"`  // 可选子目录（相对于工作区根目录）
}

func NewRunCommand(workDir string) *RunCommand {
	// 白名单：只允许受控开发工具，默认不包含通用 shell 或任意脚本解释器（防绕过）
	allowed := []string{
		"git", "go", "npm", "pnpm", "yarn",
		"ls", "dir", "cat", "type", "head", "tail", "grep", "find",
		"pwd", "echo", "date", "whoami",
		"make", "tsc", "cargo", "rustc",
	}
	if runtime.GOOS == "windows" {
		allowed = append(allowed, "where")
	} else {
		allowed = append(allowed, "which")
	}
	return &RunCommand{
		WorkDir:     workDir,
		AllowedCmds: allowed,
		AllowShell:  false,
		MaxOutput:   10000, // 10KB
		TimeoutSec:  30,
	}
}

var shellCommands = map[string]bool{
	"cmd": true, "powershell": true, "pwsh": true,
	"sh": true, "bash": true, "zsh": true,
	"python": true, "python3": true, "node": true,
}

func (r *RunCommand) isAllowed(cmd string) bool {
	base := filepath.Base(cmd)
	base = strings.TrimSuffix(base, ".exe")
	if !r.AllowShell && shellCommands[strings.ToLower(base)] {
		return false
	}
	for _, a := range r.AllowedCmds {
		if strings.EqualFold(a, base) {
			return true
		}
	}
	if r.AllowShell && shellCommands[strings.ToLower(base)] {
		return true
	}
	return false
}

// splitCommandArgs 解析命令行参数字符串，正确处理单引号、双引号与反斜杠转义。
func splitCommandArgs(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inToken := false
	var quote rune

	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		ch := runes[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < len(runes) {
				next := runes[i+1]
				if next == '"' || next == '\\' {
					cur.WriteRune(next)
					i++
					continue
				}
			}
			if ch == quote {
				quote = 0
			} else {
				cur.WriteRune(ch)
			}
			continue
		}

		switch {
		case unicode.IsSpace(ch):
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		case ch == '\'' || ch == '"':
			quote = ch
			inToken = true
		case ch == '\\' && i+1 < len(runes):
			inToken = true
			i++
			cur.WriteRune(runes[i])
		default:
			inToken = true
			cur.WriteRune(ch)
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("命令参数存在未闭合的引号 %c", quote)
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, nil
}

func (r *RunCommand) Execute(ctx context.Context, argument string) (string, error) {
	var args RunCommandArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Command == "" {
		return "", fmt.Errorf("command 不能为空")
	}

	if !r.isAllowed(args.Command) {
		return "", fmt.Errorf("命令 '%s' 不在允许白名单内。允许的命令: %s", args.Command, strings.Join(r.AllowedCmds, ", "))
	}

	workDir := r.WorkDir
	if workDir == "" {
		var err error
		workDir, err = os.Getwd()
		if err != nil {
			workDir = "."
		}
	}
	if strings.TrimSpace(args.Cwd) != "" {
		sb := NewFileSandbox(workDir)
		subDir, err := sb.ValidatePath(args.Cwd)
		if err != nil {
			return "", fmt.Errorf("cwd 非法: %w", err)
		}
		info, err := os.Stat(subDir)
		if err != nil || !info.IsDir() {
			return "", fmt.Errorf("cwd 不是有效目录: %s", args.Cwd)
		}
		workDir = subDir
	}

	var cmdArgs []string
	if strings.TrimSpace(args.Args) != "" {
		var err error
		cmdArgs, err = splitCommandArgs(args.Args)
		if err != nil {
			return "", err
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(r.TimeoutSec)*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, args.Command, cmdArgs...)
	cmd.Dir = workDir

	output, err := cmd.CombinedOutput()
	outStr := string(output)
	if r.MaxOutput > 0 && len(outStr) > r.MaxOutput {
		outStr = outStr[:r.MaxOutput] + fmt.Sprintf("\n... [输出过长，已截断至 %d 字符]", r.MaxOutput)
	}

	if err != nil {
		return fmt.Sprintf("命令执行失败 (退出码非0): %v\n工作目录: %s\n输出:\n%s", err, workDir, outStr), nil
	}
	return fmt.Sprintf("命令: %s %s\n工作目录: %s\n输出:\n%s", args.Command, args.Args, workDir, outStr), nil
}

func (r *RunCommand) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "run_command",
		Description: "在受控工作区中执行白名单开发命令（支持 git、go、npm、grep 等）。args 支持单双引号与空格参数，可选 cwd 指定工作子目录。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{
					"type":        "string",
					"description": "要执行的命令（必须在白名单内），如 git、go、npm",
				},
				"args": map[string]any{
					"type":        "string",
					"description": "命令参数（支持引号），如 'test -run \"TestFoo\" ./...' 或 'commit -m \"fix\"'",
				},
				"cwd": map[string]any{
					"type":        "string",
					"description": "可选：相对于工作区根目录的子目录，如 'agent' 或 'cmd/web'",
				},
			},
			"required": []string{"command"},
		},
	}
}
