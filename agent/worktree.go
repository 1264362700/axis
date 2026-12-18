package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// WorktreeSession 描述一个隔离的 Git Worktree 工作区。
type WorktreeSession struct {
	RepoDir string `json:"repo_dir"`
	Path    string `json:"path"`
	Branch  string `json:"branch"`
}

// CreateWorktree 基于 repoDir 创建隔离的临时 git worktree 分支供写代码子智能体使用。
func CreateWorktree(ctx context.Context, repoDir, name string) (*WorktreeSession, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, fmt.Errorf("repoDir 不能为空")
	}
	rootCmd := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--show-toplevel")
	rootOut, err := rootCmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("当前目录不是 Git 仓库: %w (%s)", err, strings.TrimSpace(string(rootOut)))
	}
	repoRoot := strings.TrimSpace(string(rootOut))

	safeName := sanitizeScratchFilePart(name)
	if safeName == "" {
		safeName = "worker"
	}
	ts := time.Now().UnixNano()
	branch := fmt.Sprintf("agent/%s-%d", safeName, ts)
	wtDir := filepath.Join(os.TempDir(), fmt.Sprintf("goagent_wt_%s_%d", safeName, ts))

	addCmd := exec.CommandContext(ctx, "git", "-C", repoRoot, "worktree", "add", "-b", branch, wtDir)
	if out, err := addCmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("创建 git worktree 失败: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	return &WorktreeSession{
		RepoDir: repoRoot,
		Path:    wtDir,
		Branch:  branch,
	}, nil
}

// WorktreeDiff 获取 worktree 内相对于分支基线的变更摘要（含未暂存与新文件）。
func WorktreeDiff(ctx context.Context, worktreePath string) (string, error) {
	statusCmd := exec.CommandContext(ctx, "git", "-C", worktreePath, "status", "--short")
	statusOut, err := statusCmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("获取 worktree status 失败: %w", err)
	}
	diffCmd := exec.CommandContext(ctx, "git", "-C", worktreePath, "diff", "--stat")
	diffOut, _ := diffCmd.CombinedOutput()

	return strings.TrimSpace(string(statusOut) + "\n" + string(diffOut)), nil
}

// RemoveWorktree 清理 worktree 目录及关联分支。
func RemoveWorktree(ctx context.Context, repoDir, worktreePath, branch string) error {
	if strings.TrimSpace(worktreePath) != "" && strings.TrimSpace(repoDir) != "" {
		rmCmd := exec.CommandContext(ctx, "git", "-C", repoDir, "worktree", "remove", "--force", worktreePath)
		if err := rmCmd.Run(); err != nil {
			_ = os.RemoveAll(worktreePath)
			_ = exec.CommandContext(ctx, "git", "-C", repoDir, "worktree", "prune").Run()
		}
	}
	if strings.TrimSpace(branch) != "" && strings.TrimSpace(repoDir) != "" {
		_ = exec.CommandContext(ctx, "git", "-C", repoDir, "branch", "-D", branch).Run()
	}
	return nil
}
