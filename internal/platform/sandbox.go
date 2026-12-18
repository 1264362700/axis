package platform

import (
	"os/exec"
)

// SandboxOptions 描述子进程 OS 级沙箱约束选项。
type SandboxOptions struct {
	WorkDir      string
	AllowNetwork bool
	Bypass       bool
}

// WrapCommandSandboxEnv 清洗基础子进程执行环境并设置工作目录。
func applySandboxBase(cmd *exec.Cmd, opts SandboxOptions) {
	if opts.WorkDir != "" {
		cmd.Dir = opts.WorkDir
	}
	PrepareCommand(cmd)
}
