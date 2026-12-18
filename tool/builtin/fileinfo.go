package builtin

import (
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FileInfo 查看文件或目录的元信息（大小、权限、修改时间），不读取内容。
type FileInfo struct {
	*FileSandbox
}

type FileInfoArgs struct {
	Path string `json:"path"`
}

func (f *FileInfo) Execute(ctx context.Context, argument string) (string, error) {
	var args FileInfoArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Path == "" {
		return "", fmt.Errorf("path 不能为空")
	}

	path, err := f.validatePath(args.Path)
	if err != nil {
		return "", err
	}

	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("路径不存在: %w", err)
	}

	kind := "文件"
	if info.IsDir() {
		kind = "目录"
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "路径: %s\n", path)
	fmt.Fprintf(&sb, "类型: %s\n", kind)
	fmt.Fprintf(&sb, "大小: %d 字节\n", info.Size())
	fmt.Fprintf(&sb, "权限: %s\n", info.Mode().String())
	fmt.Fprintf(&sb, "修改时间: %s\n", info.ModTime().Format(time.RFC3339))

	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err == nil {
			dirs, files := 0, 0
			for _, e := range entries {
				if e.IsDir() {
					dirs++
				} else {
					files++
				}
			}
			fmt.Fprintf(&sb, "子项: %d 个目录, %d 个文件\n", dirs, files)
		}
	}

	// 符号链接 / 目录联接时给出真实路径，方便确认实际落点
	if resolved, err := filepath.EvalSymlinks(path); err == nil && !strings.EqualFold(resolved, path) {
		fmt.Fprintf(&sb, "真实路径: %s\n", resolved)
	}

	return sb.String(), nil
}

func (f *FileInfo) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "file_info",
		Description: "查看工作区内文件或目录的元信息：类型、大小、权限、修改时间；目录还会统计子项数量。不读取内容。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "文件或目录路径，相对于工作目录",
				},
			},
			"required": []string{"path"},
		},
	}
}
