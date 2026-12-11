package platform

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ExpandHome 将以 ~ 开头的路径展开为当前用户的家目录。
func ExpandHome(p string) string {
	if p == "" || !strings.HasPrefix(p, "~") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(home, p[2:])
	}
	return p
}

// ResolvePathWithAncestors 解析路径中的符号链接；若目标尚不存在，则向上回溯到最近存在的祖先目录。
func ResolvePathWithAncestors(absPath string) string {
	clean := filepath.Clean(absPath)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Join(parts...)
		}
	}
}

// IsSubPath 判断 target 是否位于 root 目录之内（支持符号链接解析与 Windows 盘符大小写归一化）。
func IsSubPath(root, target string) bool {
	absRoot, err := filepath.Abs(ExpandHome(root))
	if err != nil {
		return false
	}
	absTarget, err := filepath.Abs(ExpandHome(target))
	if err != nil {
		return false
	}
	resRoot := ResolvePathWithAncestors(absRoot)
	resTarget := ResolvePathWithAncestors(absTarget)

	if runtime.GOOS == "windows" {
		resRoot = strings.ToLower(resRoot)
		resTarget = strings.ToLower(resTarget)
	}

	rel, err := filepath.Rel(resRoot, resTarget)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// ConfigDir 返回 GoAgent 的跨平台配置与状态目录（默认 ~/.goagent）。
func ConfigDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".goagent"
	}
	return filepath.Join(home, ".goagent")
}

// NormalizeNewlines 将 Windows CRLF 换行统一归一化为 LF。
func NormalizeNewlines(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

func filterLines(text string, keep func(string) bool, maxLines int) string {
	var out []string
	for _, line := range strings.Split(NormalizeNewlines(text), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if keep != nil && !keep(line) {
			continue
		}
		out = append(out, line)
		if maxLines > 0 && len(out) >= maxLines {
			break
		}
	}
	if len(out) == 0 {
		return "（无匹配输出）"
	}
	return strings.Join(out, "\n")
}
