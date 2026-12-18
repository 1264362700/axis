package builtin

import (
	"agent/internal/platform"
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

type RunCommand struct {
	WorkDir      string
	AllowedCmds  []string
	AllowShell   bool
	Unrestricted bool
	MaxOutput    int
	TimeoutSec   int
}

type RunCommandArgs struct {
	Command       string `json:"command"`
	Args          string `json:"args,omitempty"`           // 可选参数，支持单双引号与转义
	Cwd           string `json:"cwd,omitempty"`            // 可选子目录（相对于工作区根目录）
	BypassSandbox bool   `json:"bypass_sandbox,omitempty"` // 申请绕过 OS 沙箱执行（需审批）
}

func NewRunCommand(workDir string) *RunCommand {
	// 白名单：只允许受控开发工具，默认不包含通用 shell 或任意脚本解释器（防绕过）
	return &RunCommand{
		WorkDir:     workDir,
		AllowedCmds: platform.DefaultSafeCommands(),
		AllowShell:  false,
		MaxOutput:   10000, // 10KB
		TimeoutSec:  60,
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

// splitCommandHead 兼容模型把参数拼进 command（如 "go test ./..."）的情况，
// 仅拆分首个空白前的程序名并与 extraArgs 合并，后续仍严格执行白名单与路径校验。
func splitCommandHead(cmd, extraArgs string) (string, string) {
	trimmed := strings.TrimSpace(cmd)
	extra := strings.TrimSpace(extraArgs)
	idx := strings.IndexFunc(trimmed, unicode.IsSpace)
	if idx < 0 {
		return trimmed, extra
	}
	bin := trimmed[:idx]
	inline := strings.TrimSpace(trimmed[idx:])
	if inline == "" {
		return bin, extra
	}
	if extra == "" {
		return bin, inline
	}
	return bin, inline + " " + extra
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

// isDangerousCommand 硬熔断极度危险的破坏性系统指令，即使在 Host 模式也禁止直接执行。
func isDangerousCommand(cmd, args string) (bool, string) {
	full := strings.ToLower(strings.TrimSpace(cmd + " " + args))
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(cmd), ".exe"))
	switch base {
	case "format", "mkfs", "fdisk", "diskpart", "shutdown", "reboot", "halt", "poweroff":
		return true, fmt.Sprintf("危险系统指令 '%s' 已被安全策略拦截", base)
	}
	dangerousPatterns := []string{
		"rm -rf /",
		"rm -rf /*",
		"rm -fr /",
		"dd if=",
		":(){:|:&};:",
		"remove-item c:\\",
		"del /f /s /q c:\\",
		"rd /s /q c:\\",
	}
	for _, pat := range dangerousPatterns {
		if strings.Contains(full, pat) {
			return true, fmt.Sprintf("检测到高危破坏性命令模式 (%s)，已被安全策略拦截", pat)
		}
	}
	return false, ""
}

func (r *RunCommand) Execute(ctx context.Context, argument string) (string, error) {
	var args RunCommandArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Command == "" {
		return "", fmt.Errorf("command 不能为空")
	}
	// 规范化命令名并兼容拆分内联参数：白名单校验与实际执行使用同一个字符串，避免首尾空白或内联参数误伤。
	args.Command, args.Args = splitCommandHead(args.Command, args.Args)

	if bad, reason := isDangerousCommand(args.Command, args.Args); bad {
		return "", fmt.Errorf("%s", reason)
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
		sb.Unrestricted = r.Unrestricted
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

	cmd := platform.WrapSandboxCommand(runCtx, platform.SandboxOptions{
		WorkDir: workDir,
		Bypass:  args.BypassSandbox,
	}, args.Command, cmdArgs...)

	output, err := cmd.CombinedOutput()
	outStr := platform.NormalizeNewlines(string(output))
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
					"description": "要执行的单个程序名（必须在白名单内），如 git、go、npm；参数请放在 args 字段",
				},
				"args": map[string]any{
					"type":        "string",
					"description": "命令参数（支持引号），如 'test -run \"TestFoo\" ./...' 或 'commit -m \"fix\"'",
				},
				"cwd": map[string]any{
					"type":        "string",
					"description": "可选：相对于工作区根目录的子目录，如 'agent' 或 'cmd/web'",
				},
				"bypass_sandbox": map[string]any{
					"type":        "boolean",
					"description": "可选：申请绕过 OS 沙箱限制（仅在需要联网或访问工作区外资源时使用，需人工审批）",
				},
			},
			"required": []string{"command"},
		},
	}
}
