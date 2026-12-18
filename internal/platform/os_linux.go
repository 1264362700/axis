//go:build linux

package platform

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
)

// ListPorts 列出当前系统监听端口。
func ListPorts(ctx context.Context, filter string, maxLines int) (string, error) {
	var cmd *exec.Cmd
	if _, err := exec.LookPath("ss"); err == nil {
		cmd = exec.CommandContext(ctx, "ss", "-tulpn")
	} else if _, err := exec.LookPath("netstat"); err == nil {
		cmd = exec.CommandContext(ctx, "netstat", "-tulpn")
	} else {
		return "", fmt.Errorf("查询端口失败: 系统未安装 ss 或 netstat")
	}
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return "", fmt.Errorf("查询端口失败: %w", err)
	}
	f := strings.ToLower(strings.TrimSpace(filter))
	return filterLines(string(out), func(line string) bool {
		return f == "" || strings.Contains(strings.ToLower(line), f)
	}, maxLines), nil
}

// ListProcesses 列出当前系统运行中的进程。
func ListProcesses(ctx context.Context, filter string, maxLines int) (string, error) {
	cmd := exec.CommandContext(ctx, "ps", "aux")
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return "", fmt.Errorf("查询进程失败: %w", err)
	}
	f := strings.ToLower(strings.TrimSpace(filter))
	return filterLines(string(out), func(line string) bool {
		return f == "" || strings.Contains(strings.ToLower(line), f)
	}, maxLines), nil
}

// ReadClipboard 读取系统剪贴板文本（优先 wl-paste，其次 xclip / xsel）。
func ReadClipboard(ctx context.Context) (string, error) {
	var cmd *exec.Cmd
	switch {
	case hasCmd("wl-paste"):
		cmd = exec.CommandContext(ctx, "wl-paste")
	case hasCmd("xclip"):
		cmd = exec.CommandContext(ctx, "xclip", "-o", "-selection", "clipboard")
	case hasCmd("xsel"):
		cmd = exec.CommandContext(ctx, "xsel", "-ob")
	default:
		return "", fmt.Errorf("读取剪贴板失败: 系统未安装 wl-paste、xclip 或 xsel")
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("读取剪贴板失败: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimRight(NormalizeNewlines(string(out)), "\n"), nil
}

// WriteClipboard 将文本写入系统剪贴板（优先 wl-copy，其次 xclip / xsel）。
func WriteClipboard(ctx context.Context, text string) error {
	var cmd *exec.Cmd
	switch {
	case hasCmd("wl-copy"):
		cmd = exec.CommandContext(ctx, "wl-copy")
	case hasCmd("xclip"):
		cmd = exec.CommandContext(ctx, "xclip", "-i", "-selection", "clipboard")
	case hasCmd("xsel"):
		cmd = exec.CommandContext(ctx, "xsel", "-ib")
	default:
		return fmt.Errorf("写入剪贴板失败: 系统未安装 wl-copy、xclip 或 xsel")
	}
	cmd.Stdin = strings.NewReader(text)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("写入剪贴板失败: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// OpenTarget 使用系统默认程序打开文件或 URL。
func OpenTarget(ctx context.Context, target string) error {
	if !hasCmd("xdg-open") {
		return fmt.Errorf("打开目标失败: 系统未安装 xdg-open")
	}
	cmd := exec.CommandContext(ctx, "xdg-open", target)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("打开目标失败: %w", err)
	}
	return nil
}

// DefaultSafeCommands 返回当前操作系统默认允许的安全只读命令白名单。
func DefaultSafeCommands() []string {
	return []string{
		"git", "go", "npm", "pnpm", "yarn",
		"ls", "cat", "head", "tail", "grep", "find", "rg",
		"pwd", "echo", "date", "whoami", "which",
		"make", "tsc", "cargo", "rustc",
	}
}

// PrepareCommand 为 Unix 子进程配置独立进程组，超时或取消时可清理整棵进程树。
func PrepareCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
}

func hasCmd(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}
