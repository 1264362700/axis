//go:build windows

package platform

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// ListPorts 列出当前系统监听端口。
func ListPorts(ctx context.Context, filter string, maxLines int) (string, error) {
	cmd := exec.CommandContext(ctx, "netstat", "-ano")
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return "", fmt.Errorf("查询端口失败: %w", err)
	}
	f := strings.ToLower(strings.TrimSpace(filter))
	return filterLines(string(out), func(line string) bool {
		low := strings.ToLower(line)
		if !strings.Contains(low, "listening") && !strings.Contains(low, "proto") {
			return false
		}
		return f == "" || strings.Contains(low, f)
	}, maxLines), nil
}

// ListProcesses 列出当前系统运行中的进程。
func ListProcesses(ctx context.Context, filter string, maxLines int) (string, error) {
	cmd := exec.CommandContext(ctx, "tasklist")
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return "", fmt.Errorf("查询进程失败: %w", err)
	}
	f := strings.ToLower(strings.TrimSpace(filter))
	return filterLines(string(out), func(line string) bool {
		return f == "" || strings.Contains(strings.ToLower(line), f)
	}, maxLines), nil
}

// ReadClipboard 读取系统剪贴板文本（UTF-8）。
func ReadClipboard(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command",
		"[Console]::OutputEncoding = [System.Text.Encoding]::UTF8; Get-Clipboard")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("读取剪贴板失败: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimRight(NormalizeNewlines(string(out)), "\n"), nil
}

// WriteClipboard 将文本写入系统剪贴板（UTF-8）。
func WriteClipboard(ctx context.Context, text string) error {
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command",
		"[Console]::InputEncoding = [System.Text.Encoding]::UTF8; [Console]::In.ReadToEnd() | Set-Clipboard")
	cmd.Stdin = strings.NewReader(text)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("写入剪贴板失败: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// OpenTarget 使用系统默认程序打开文件或 URL。
func OpenTarget(ctx context.Context, target string) error {
	cmd := exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", target)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("打开目标失败: %w", err)
	}
	return nil
}

// DefaultSafeCommands 返回当前操作系统默认允许的安全只读命令白名单。
func DefaultSafeCommands() []string {
	return []string{
		"git", "go", "npm", "pnpm", "yarn",
		"ls", "dir", "cat", "type", "head", "tail", "grep", "find", "rg",
		"pwd", "echo", "date", "whoami", "where",
		"make", "tsc", "cargo", "rustc",
	}
}

// PrepareCommand 为跨平台子进程执行配置平台属性。
func PrepareCommand(_ *exec.Cmd) {}
