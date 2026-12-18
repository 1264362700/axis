//go:build linux

package platform

import (
	"context"
	"os/exec"
	"strings"
)

// SandboxCapability 返回当前平台 OS 沙箱能力描述。
func SandboxCapability() string {
	if _, err := exec.LookPath("bwrap"); err == nil {
		return "linux-bubblewrap"
	}
	return "linux-basic"
}

// WrapSandboxCommand 在 Linux 上优先使用 bubblewrap (bwrap) 挂载只读系统路径并隔离网络。
func WrapSandboxCommand(ctx context.Context, opts SandboxOptions, name string, args ...string) *exec.Cmd {
	if !opts.Bypass {
		if bwrapPath, err := exec.LookPath("bwrap"); err == nil && strings.TrimSpace(opts.WorkDir) != "" {
			bwrapArgs := []string{
				"--ro-bind", "/usr", "/usr",
				"--ro-bind", "/bin", "/bin",
				"--ro-bind", "/lib", "/lib",
				"--proc", "/proc",
				"--dev", "/dev",
				"--bind", opts.WorkDir, opts.WorkDir,
				"--bind", "/tmp", "/tmp",
				"--chdir", opts.WorkDir,
			}
			if !opts.AllowNetwork {
				bwrapArgs = append(bwrapArgs, "--unshare-net")
			}
			bwrapArgs = append(bwrapArgs, "--", name)
			bwrapArgs = append(bwrapArgs, args...)
			cmd := exec.CommandContext(ctx, bwrapPath, bwrapArgs...)
			PrepareCommand(cmd)
			return cmd
		}
	}
	cmd := exec.CommandContext(ctx, name, args...)
	applySandboxBase(cmd, opts)
	return cmd
}
