package plugins

import (
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"sort"
	"strings"
	"time"
)

// SysInspect 提供本机系统状态、监听端口、进程列表与脱敏环境变量巡检（Host Profile 专用，只读免审批）。
type SysInspect struct {
	WorkDir string
}

type SysInspectArgs struct {
	Action string `json:"action"` // overview | ports | processes | env
	Filter string `json:"filter,omitempty"`
}

func (s *SysInspect) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "sys_inspect",
		Description: "本机系统巡检（仅 CLI/桌面端可用，只读免审批）。支持 action='overview'（系统/CPU/用户/目录）、'ports'（监听端口）、'processes'（进程列表）、'env'（脱敏环境变量）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type": "string",
					"enum": []string{"overview", "ports", "processes", "env"},
				},
				"filter": map[string]any{
					"type":        "string",
					"description": "可选过滤关键词（如端口号、进程名或环境变量前缀）",
				},
			},
			"required": []string{"action"},
		},
	}
}

func (s *SysInspect) Execute(ctx context.Context, argument string) (string, error) {
	var args SysInspectArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	filter := strings.ToLower(strings.TrimSpace(args.Filter))

	switch args.Action {
	case "overview":
		host, _ := os.Hostname()
		home, _ := os.UserHomeDir()
		wd := s.WorkDir
		if wd == "" {
			wd, _ = os.Getwd()
		}
		uname := ""
		if u, err := user.Current(); err == nil {
			uname = u.Username
		}
		return fmt.Sprintf("操作系统: %s/%s\nCPU 核心: %d\n主机名: %s\n当前用户: %s\n用户主目录: %s\n当前工作区: %s",
			runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), host, uname, home, wd), nil

	case "env":
		return formatMaskedEnv(os.Environ(), filter), nil

	case "ports":
		runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(runCtx, "netstat", "-ano")
		} else {
			cmd = exec.CommandContext(runCtx, "ss", "-tulpn")
		}
		out, err := cmd.CombinedOutput()
		if err != nil && len(out) == 0 {
			return "", fmt.Errorf("查询端口失败: %w", err)
		}
		lines := filterLines(string(out), func(line string) bool {
			low := strings.ToLower(line)
			if runtime.GOOS == "windows" && !strings.Contains(low, "listening") && !strings.Contains(low, "proto") {
				return false
			}
			return filter == "" || strings.Contains(low, filter)
		}, 120)
		if len(lines) == 0 {
			return "未找到匹配的监听端口", nil
		}
		return strings.Join(lines, "\n"), nil

	case "processes":
		runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(runCtx, "tasklist")
		} else {
			cmd = exec.CommandContext(runCtx, "ps", "aux")
		}
		out, err := cmd.CombinedOutput()
		if err != nil && len(out) == 0 {
			return "", fmt.Errorf("查询进程失败: %w", err)
		}
		lines := filterLines(string(out), func(line string) bool {
			return filter == "" || strings.Contains(strings.ToLower(line), filter)
		}, 120)
		if len(lines) == 0 {
			return "未找到匹配的进程", nil
		}
		return strings.Join(lines, "\n"), nil

	default:
		return "", fmt.Errorf("不支持的 action: %s", args.Action)
	}
}

func formatMaskedEnv(environ []string, filter string) string {
	sorted := append([]string(nil), environ...)
	sort.Strings(sorted)
	var out []string
	for _, kv := range sorted {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k := kv[:idx]
		v := kv[idx+1:]
		if filter != "" && !strings.Contains(strings.ToLower(k), filter) {
			continue
		}
		upperK := strings.ToUpper(k)
		if strings.Contains(upperK, "KEY") || strings.Contains(upperK, "SECRET") ||
			strings.Contains(upperK, "TOKEN") || strings.Contains(upperK, "PASS") ||
			strings.Contains(upperK, "CREDENTIAL") || strings.Contains(upperK, "AUTH") {
			v = "***MASKED***"
		}
		out = append(out, k+"="+v)
		if len(out) >= 120 {
			out = append(out, "... [环境变量过多已截断]")
			break
		}
	}
	if len(out) == 0 {
		return "无匹配环境变量"
	}
	return strings.Join(out, "\n")
}

func filterLines(raw string, keep func(string) bool, maxLines int) []string {
	var res []string
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimRight(line, " \t")
		if trimmed == "" {
			continue
		}
		if keep(trimmed) {
			res = append(res, trimmed)
			if len(res) >= maxLines {
				res = append(res, "... [输出已截断]")
				break
			}
		}
	}
	return res
}

// Clipboard 读写本机系统剪贴板（Host Profile 专用）。
type Clipboard struct{}

type ClipboardArgs struct {
	Action string `json:"action"` // read | write
	Text   string `json:"text,omitempty"`
}

func (c *Clipboard) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "clipboard",
		Description: "读取或写入本机系统剪贴板（仅 CLI/桌面端可用）。action='read' 读取剪贴板文本，'write' 将 text 写入剪贴板。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type": "string",
					"enum": []string{"read", "write"},
				},
				"text": map[string]any{
					"type":        "string",
					"description": "仅 action='write' 时需要，要写入剪贴板的文本",
				},
			},
			"required": []string{"action"},
		},
	}
}

func (c *Clipboard) Execute(ctx context.Context, argument string) (string, error) {
	var args ClipboardArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	switch args.Action {
	case "read":
		var cmd *exec.Cmd
		switch runtime.GOOS {
		case "windows":
			cmd = exec.CommandContext(runCtx, "powershell", "-NoProfile", "-Command", "Get-Clipboard")
		case "darwin":
			cmd = exec.CommandContext(runCtx, "pbpaste")
		default:
			cmd = exec.CommandContext(runCtx, "xclip", "-selection", "clipboard", "-o")
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("读取剪贴板失败: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return strings.TrimRight(string(out), "\r\n"), nil

	case "write":
		var cmd *exec.Cmd
		switch runtime.GOOS {
		case "windows":
			cmd = exec.CommandContext(runCtx, "powershell", "-NoProfile", "-Command", "$input | Set-Clipboard")
		case "darwin":
			cmd = exec.CommandContext(runCtx, "pbcopy")
		default:
			cmd = exec.CommandContext(runCtx, "xclip", "-selection", "clipboard")
		}
		cmd.Stdin = strings.NewReader(args.Text)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("写入剪贴板失败: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return fmt.Sprintf("已写入剪贴板（%d 字节）", len(args.Text)), nil

	default:
		return "", fmt.Errorf("不支持的 action: %s（可选 read / write）", args.Action)
	}
}

// OpenTarget 用系统默认应用打开文件、目录或 URL（高风险需审批，Host Profile 专用）。
type OpenTarget struct{}

type OpenTargetArgs struct {
	Target string `json:"target"`
}

func (o *OpenTarget) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "open_target",
		Description: "用系统默认应用程序打开本机文件、目录或浏览器 URL（仅 CLI/桌面端可用）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"target": map[string]any{
					"type":        "string",
					"description": "文件路径、目录路径或 https:// URL",
				},
			},
			"required": []string{"target"},
		},
	}
}

func (o *OpenTarget) Execute(ctx context.Context, argument string) (string, error) {
	var args OpenTargetArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	target := strings.TrimSpace(args.Target)
	if target == "" {
		return "", fmt.Errorf("target 不能为空")
	}
	if !strings.HasPrefix(strings.ToLower(target), "http://") && !strings.HasPrefix(strings.ToLower(target), "https://") {
		target = expandHome(target)
	}

	runCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.CommandContext(runCtx, "rundll32", "url.dll,FileProtocolHandler", target)
	case "darwin":
		cmd = exec.CommandContext(runCtx, "open", target)
	default:
		cmd = exec.CommandContext(runCtx, "xdg-open", target)
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("打开目标失败: %w", err)
	}
	return fmt.Sprintf("已调用系统默认程序打开: %s", target), nil
}
