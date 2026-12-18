//go:build windows

package platform

import (
	"context"
	"os/exec"
)

// SandboxCapability 返回当前平台 OS 沙箱能力描述。
func SandboxCapability() string {
	return "windows-restricted-workdir"
}

// WrapSandboxCommand 在 Windows 上构造受控工作目录的子进程命令。
func WrapSandboxCommand(ctx context.Context, opts SandboxOptions, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	applySandboxBase(cmd, opts)
	return cmd
}
