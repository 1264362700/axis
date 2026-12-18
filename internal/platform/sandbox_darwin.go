//go:build darwin

package platform

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// SandboxCapability 返回当前平台 OS 沙箱能力描述。
func SandboxCapability() string {
	if _, err := exec.LookPath("sandbox-exec"); err == nil {
		return "darwin-seatbelt"
	}
	return "darwin-basic"
}

// WrapSandboxCommand 在 macOS 上优先使用 sandbox-exec 限制写路径与网络访问。
func WrapSandboxCommand(ctx context.Context, opts SandboxOptions, name string, args ...string) *exec.Cmd {
	if !opts.Bypass {
		if sePath, err := exec.LookPath("sandbox-exec"); err == nil && strings.TrimSpace(opts.WorkDir) != "" {
			netRule := "(deny network*)"
			if opts.AllowNetwork {
				netRule = "(allow network*)"
			}
			profile := fmt.Sprintf(`(version 1)
(allow default)
(deny file-write*)
(allow file-write* (subpath %q) (subpath "/tmp") (subpath "/private/tmp"))
%s`, opts.WorkDir, netRule)
			seArgs := append([]string{"-p", profile, name}, args...)
			cmd := exec.CommandContext(ctx, sePath, seArgs...)
			applySandboxBase(cmd, opts)
			return cmd
		}
	}
	cmd := exec.CommandContext(ctx, name, args...)
	applySandboxBase(cmd, opts)
	return cmd
}
