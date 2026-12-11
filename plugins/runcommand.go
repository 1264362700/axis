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
	Args    string `json:"args,omitempty"` // 可选参数，空格分隔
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
	// 只认命令名本身：带路径分隔符的（../../fake/git.exe、C:\bin\git、/usr/bin/go）一律拒绝，
	// 否则 filepath.Base 会把路径剥掉，让任意路径上的程序冒充白名单成员。
	// 命令名里也不允许空白，避免按名字比对被绕过。
	raw := strings.TrimSpace(cmd)
	if raw == "" || strings.ContainsAny(raw, `/\`) || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	base := strings.TrimSuffix(filepath.Base(raw), ".exe")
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

func (r *RunCommand) Execute(ctx context.Context, argument string) (string, error) {
	var args RunCommandArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Command == "" {
		return "", fmt.Errorf("command 不能为空")
	}
	// 规范化命令名：白名单校验与实际执行使用同一个字符串，避免首尾空白造成不一致。
	args.Command = strings.TrimSpace(args.Command)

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

	// 构建完整命令
	var cmdArgs []string
	if args.Args != "" {
		// 简单按空格分割，不处理引号（够用）
		cmdArgs = strings.Fields(args.Args)
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(r.TimeoutSec)*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, args.Command, cmdArgs...)
	cmd.Dir = workDir

	output, err := cmd.CombinedOutput()
	if err != nil {
		// 即使有错误也返回输出
		return fmt.Sprintf("命令执行失败 (退出码非0): %v\n输出:\n%s", err, string(output)), nil
	}

	outStr := string(output)
	if len(outStr) > r.MaxOutput {
		outStr = outStr[:r.MaxOutput] + fmt.Sprintf("\n... [输出过长，已截断至 %d 字符]", r.MaxOutput)
	}

	return fmt.Sprintf("命令: %s %s\n工作目录: %s\n输出:\n%s", args.Command, args.Args, workDir, outStr), nil
}

func (r *RunCommand) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "run_command",
		Description: "在受控环境中执行白名单内的终端命令。支持 git、go、npm、docker、grep 等常用开发工具。不允许执行 rm、sudo、chmod 等危险命令。工作目录限制在项目根目录。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{
					"type":        "string",
					"description": "要执行的命令（必须在白名单内），如 git、go、grep、ls",
				},
				"args": map[string]any{
					"type":        "string",
					"description": "命令参数，空格分隔，如 'status' 或 'test ./...'",
				},
			},
			"required": []string{"command"},
		},
	}
}
