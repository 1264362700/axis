package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitWorktreeLifecycle(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	repoDir, err := os.MkdirTemp("", "goagent_wt_repo_*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(repoDir)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")

	wt, err := CreateWorktree(context.Background(), repoDir, "coder")
	if err != nil {
		t.Fatalf("CreateWorktree failed: %v", err)
	}
	defer func() {
		_ = RemoveWorktree(context.Background(), repoDir, wt.Path, wt.Branch)
	}()

	if _, err := os.Stat(wt.Path); err != nil {
		t.Fatalf("worktree path does not exist: %v", err)
	}

	// 在隔离 worktree 内修改文件
	if err := os.WriteFile(filepath.Join(wt.Path, "new_file.txt"), []byte("isolated"), 0644); err != nil {
		t.Fatal(err)
	}
	diff, err := WorktreeDiff(context.Background(), wt.Path)
	if err != nil {
		t.Fatalf("WorktreeDiff failed: %v", err)
	}
	if !strings.Contains(diff, "new_file.txt") {
		t.Fatalf("expected new_file.txt in WorktreeDiff, got: %q", diff)
	}

	if err := RemoveWorktree(context.Background(), repoDir, wt.Path, wt.Branch); err != nil {
		t.Fatalf("RemoveWorktree failed: %v", err)
	}
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) {
		t.Fatalf("expected worktree directory removed")
	}
}
