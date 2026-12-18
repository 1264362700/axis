package builtin

import (
	"agent/internal/platform"
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// FileSandbox 提供受限的文件系统访问。
// 支持多个允许根目录（AllowedRoots），所有操作必须落在任一根目录内。
type FileSandbox struct {
	WorkDir      string       // 相对路径解析基准（空则用 cwd）
	AllowedRoots []string     // 权限边界；为空时从 WorkDir/cwd 派生单根
	Unrestricted bool         // true 时允许访问工作区以外的全机路径（Host Profile 专用）
	History      *FileHistory // 文件写入快照历史，支持一键 /undo 回滚
}

const maxFileSize = 100 * 1024 // 默认单次读取上限 100KB

// roots 返回用于权限校验的绝对根目录列表
func (fs *FileSandbox) roots() ([]string, error) {
	if len(fs.AllowedRoots) > 0 {
		roots := make([]string, 0, len(fs.AllowedRoots))
		for _, r := range fs.AllowedRoots {
			abs, err := filepath.Abs(r)
			if err != nil {
				return nil, err
			}
			roots = append(roots, abs)
		}
		return roots, nil
	}
	base := fs.WorkDir
	if base == "" {
		var err error
		base, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	abs, err := filepath.Abs(base)
	if err != nil {
		return nil, err
	}
	return []string{abs}, nil
}

// BaseDir 返回相对路径的解析基准目录（取首个允许根）
func (fs *FileSandbox) BaseDir() (string, error) {
	return fs.baseDir()
}

// ValidatePath 校验路径安全性，防止目录穿越与符号链接逃逸；返回目标绝对路径
func (fs *FileSandbox) ValidatePath(p string) (string, error) {
	return fs.validatePath(p)
}

// baseDir 返回相对路径的解析基准目录（取首个允许根）
func (fs *FileSandbox) baseDir() (string, error) {
	roots, err := fs.roots()
	if err != nil {
		return "", err
	}
	if len(roots) > 0 {
		return roots[0], nil
	}
	return "", fmt.Errorf("没有可用的工作目录")
}

// validatePath 校验路径安全性，防止目录穿越与符号链接逃逸；Unrestricted 模式下允许全机路径。
func (fs *FileSandbox) validatePath(p string) (string, error) {
	p = platform.ExpandHome(p)

	var targetAbs string
	var err error
	if filepath.IsAbs(p) {
		targetAbs, err = filepath.Abs(p)
		if err != nil {
			return "", err
		}
	} else {
		base, err := fs.baseDir()
		if err != nil {
			return "", err
		}
		targetAbs, err = filepath.Abs(filepath.Join(base, p))
		if err != nil {
			return "", err
		}
	}

	if fs.Unrestricted {
		return targetAbs, nil
	}

	roots, err := fs.roots()
	if err != nil {
		return "", err
	}

	// 安全检查：目标及其解析后的真实路径必须在任一允许根目录内
	for _, root := range roots {
		if platform.IsSubPath(root, targetAbs) {
			return targetAbs, nil
		}
	}
	return "", fmt.Errorf("访问被拒绝：路径超出工作区范围")
}

// ListDir 列出目录内容
type ListDir struct {
	*FileSandbox
}

const listDirPageSize = 200 // list_dir 单页最多条目数，避免大目录撑爆上下文

type ListDirArgs struct {
	Path  string `json:"path"`
	Offset int   `json:"offset,omitempty"` // 跳过前 offset 个条目（按 ReadDir 已排序的顺序）
	Limit  int   `json:"limit,omitempty"`  // 本页最多返回条目数，默认/上限 listDirPageSize
}

func (l *ListDir) Execute(ctx context.Context, argument string) (string, error) {
	var args ListDirArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Path == "" {
		args.Path = "."
	}
	if args.Offset < 0 {
		args.Offset = 0
	}
	if args.Limit <= 0 || args.Limit > listDirPageSize {
		args.Limit = listDirPageSize
	}

	path, err := l.validatePath(args.Path)
	if err != nil {
		return "", err
	}

	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("路径不存在: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("路径不是目录")
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		return "", fmt.Errorf("读取目录失败: %w", err)
	}

	total := len(entries)
	if args.Offset > total {
		args.Offset = total
	}
	end := args.Offset + args.Limit
	if end > total {
		end = total
	}
	page := entries[args.Offset:end]

	var sb strings.Builder
	fmt.Fprintf(&sb, "目录 %s 的内容（共 %d 项，显示第 %d-%d 项）：\n", args.Path, total, args.Offset+1, end)
	for _, e := range page {
		typeIcon := "  "
		if e.IsDir() {
			typeIcon = "[D]"
		}
		size := ""
		if !e.IsDir() {
			if fi, err := e.Info(); err == nil {
				size = fmt.Sprintf(" (%d bytes)", fi.Size())
			}
		}
		fmt.Fprintf(&sb, "%s %s%s\n", typeIcon, e.Name(), size)
	}
	if end < total {
		fmt.Fprintf(&sb, "... [还有 %d 项未显示，继续请指定 offset=%d]\n", total-end, end)
	}
	return sb.String(), nil
}

func (l *ListDir) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "list_dir",
		Description: "列出工作区内指定目录的文件和文件夹。只能访问当前工作目录范围内的路径。大目录自动分页，每页最多 200 项。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "要列出的目录路径，相对于工作目录，如 '.' 或 'src'，默认为 '.'",
				},
				"offset": map[string]any{
					"type":        "integer",
					"description": "跳过前多少个条目，用于翻页，默认 0",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "本页最多返回多少项（上限 200）",
				},
			},
		},
	}
}

// ReadFile 读取文件内容（支持按行号范围或字节分段读取）
type ReadFile struct {
	*FileSandbox
}

type ReadFileArgs struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	Offset    int64  `json:"offset,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

func (r *ReadFile) Execute(ctx context.Context, argument string) (string, error) {
	var args ReadFileArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Path == "" {
		return "", fmt.Errorf("path 不能为空")
	}

	path, err := r.validatePath(args.Path)
	if err != nil {
		return "", err
	}

	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("文件不存在: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("路径是目录，请使用 list_dir")
	}

	totalSize := info.Size()

	// 如果显式传了字节偏移或 limit，走兼容字节分段模式
	if args.Offset > 0 || args.Limit > 0 {
		limit := args.Limit
		if limit == 0 {
			limit = int(totalSize)
		}
		if int64(limit) > maxFileSize {
			limit = maxFileSize
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("读取文件失败: %w", err)
		}
		start := args.Offset
		if start < 0 {
			start = 0
		}
		if start > totalSize {
			start = totalSize
		}
		end := start + int64(limit)
		if end > totalSize {
			end = totalSize
		}
		segment := content[start:end]
		truncated := ""
		if end < totalSize {
			truncated = fmt.Sprintf("\n... [文件共 %d 字节，已读 %d-%d，余下未读，如需继续请指定 offset=%d]", totalSize, start+1, end, end)
		}
		return fmt.Sprintf("文件 %s 的内容（共 %d 字节，已读 %d 字节）%s:\n\n%s", args.Path, totalSize, len(segment), truncated, string(segment)), nil
	}

	if totalSize > 2*1024*1024 {
		return "", fmt.Errorf("文件过大 (%d bytes)，超过 2MB，请使用 offset/limit 分段读取", totalSize)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("读取文件失败: %w", err)
	}
	norm := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	totalLines := len(lines)

	startLine := args.StartLine
	if startLine <= 0 {
		startLine = 1
	}
	endLine := args.EndLine
	if endLine <= 0 {
		endLine = startLine + 299
	}
	if endLine-startLine > 499 {
		endLine = startLine + 499
	}
	if startLine > totalLines {
		return fmt.Sprintf("文件 %s 共 %d 行，请求的起始行 %d 超出范围。", args.Path, totalLines, startLine), nil
	}
	if endLine > totalLines {
		endLine = totalLines
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "文件 %s（第 %d-%d 行，共 %d 行）：\n", args.Path, startLine, endLine, totalLines)
	for i := startLine; i <= endLine; i++ {
		fmt.Fprintf(&sb, "%4d | %s\n", i, lines[i-1])
	}
	if endLine < totalLines {
		fmt.Fprintf(&sb, "... [余下 %d 行未显示，继续请指定 start_line=%d]", totalLines-endLine, endLine+1)
	}
	return sb.String(), nil
}

func (r *ReadFile) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "read_file",
		Description: "读取工作区内指定文件内容并附带行号。支持 start_line/end_line 按行号精确读取（默认 1-300 行），也支持 offset/limit 字节分段。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "文件路径，相对于工作目录，如 'main.go' 或 'agent/agent.go'",
				},
				"start_line": map[string]any{
					"type":        "integer",
					"description": "起始行号（1-based），默认 1",
				},
				"end_line": map[string]any{
					"type":        "integer",
					"description": "结束行号（1-based，包含），默认 start_line + 299",
				},
				"offset": map[string]any{
					"type":        "integer",
					"description": "可选：起始字节偏移（兼容大文件字节分段）",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "可选：最多读取字节数",
				},
			},
			"required": []string{"path"},
		},
	}
}

// WriteFile 写入文件内容
type WriteFile struct {
	*FileSandbox
}

type WriteFileArgs struct {
	Path   string `json:"path"`
	Content string `json:"content"`
	Append bool   `json:"append,omitempty"`
}

func (w *WriteFile) Execute(ctx context.Context, argument string) (string, error) {
	var args WriteFileArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Path == "" {
		return "", fmt.Errorf("path 不能为空")
	}

	path, err := w.validatePath(args.Path)
	if err != nil {
		return "", err
	}

	// 确保父目录存在
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("创建目录失败: %w", err)
	}

	w.History.RecordBeforeWrite(path)

	flag := os.O_CREATE | os.O_TRUNC | os.O_WRONLY
	if args.Append {
		flag = os.O_CREATE | os.O_APPEND | os.O_WRONLY
	}
	f, err := os.OpenFile(path, flag, 0o644)
	if err != nil {
		return "", fmt.Errorf("打开文件失败: %w", err)
	}
	defer f.Close()

	if _, err := f.WriteString(args.Content); err != nil {
		return "", fmt.Errorf("写入文件失败: %w", err)
	}

	action := "写入"
	if args.Append {
		action = "追加"
	}
	return fmt.Sprintf("%s文件 %s 成功（%d 字节）", action, args.Path, len(args.Content)), nil
}

func (w *WriteFile) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "write_file",
		Description: "在工作区内创建或覆盖写入文件（支持追加）。自动创建父目录。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "文件路径，相对于工作目录",
				},
				"content": map[string]any{
					"type":        "string",
					"description": "要写入的文件内容",
				},
				"append": map[string]any{
					"type":        "boolean",
					"description": "是否追加到文件末尾而非覆盖，默认 false",
				},
			},
			"required": []string{"path", "content"},
		},
	}
}

// EditFile 按字符串替换编辑文件
type EditFile struct {
	*FileSandbox
}

// EditOp 描述单次字符串替换操作。
type EditOp struct {
	OldStr     string `json:"old_str"`
	NewStr     string `json:"new_str"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

type EditFileArgs struct {
	Path       string   `json:"path"`
	OldStr     string   `json:"old_str,omitempty"`
	NewStr     string   `json:"new_str,omitempty"`
	ReplaceAll bool     `json:"replace_all,omitempty"`
	Edits      []EditOp `json:"edits,omitempty"`
}

func (e *EditFile) Execute(ctx context.Context, argument string) (string, error) {
	var args EditFileArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Path == "" {
		return "", fmt.Errorf("path 不能为空")
	}

	ops := args.Edits
	if len(ops) == 0 {
		ops = []EditOp{{OldStr: args.OldStr, NewStr: args.NewStr, ReplaceAll: args.ReplaceAll}}
	}
	for i, op := range ops {
		if op.OldStr == "" {
			return "", fmt.Errorf("第 %d 处编辑的 old_str 不能为空", i+1)
		}
	}

	path, err := e.validatePath(args.Path)
	if err != nil {
		return "", err
	}

	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("文件不存在: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("路径是目录，无法编辑")
	}
	if info.Size() > maxFileSize {
		return "", fmt.Errorf("文件过大 (%d bytes)，无法编辑，最大允许 %d bytes", info.Size(), maxFileSize)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("读取文件失败: %w", err)
	}

	origText := string(content)
	curText, totalReplaced, err := applyEditOps(origText, ops)
	if err != nil {
		return "", err
	}

	e.History.RecordBeforeWrite(path)
	if err := os.WriteFile(path, []byte(curText), 0o644); err != nil {
		return "", fmt.Errorf("写入文件失败: %w", err)
	}

	diffText := buildUnifiedDiff(args.Path, origText, curText)
	return fmt.Sprintf("编辑文件 %s 成功（共 %d 处变更）\n```diff\n%s```", args.Path, totalReplaced, diffText), nil
}

// buildUnifiedDiff 生成精简的 Unified Diff 片段（含上下 2 行上下文）。
func buildUnifiedDiff(relPath, before, after string) string {
	oldLines := strings.Split(strings.ReplaceAll(before, "\r\n", "\n"), "\n")
	newLines := strings.Split(strings.ReplaceAll(after, "\r\n", "\n"), "\n")

	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(oldLines)-prefix && suffix < len(newLines)-prefix &&
		oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
		suffix++
	}

	ctxStart := prefix - 2
	if ctxStart < 0 {
		ctxStart = 0
	}
	oldEnd := len(oldLines) - suffix
	newEnd := len(newLines) - suffix
	ctxOldEnd := oldEnd + 2
	if ctxOldEnd > len(oldLines) {
		ctxOldEnd = len(oldLines)
	}
	ctxNewEnd := newEnd + 2
	if ctxNewEnd > len(newLines) {
		ctxNewEnd = len(newLines)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "--- a/%s\n+++ b/%s\n@@ -%d,%d +%d,%d @@\n",
		relPath, relPath, ctxStart+1, ctxOldEnd-ctxStart, ctxStart+1, ctxNewEnd-ctxStart)
	for i := ctxStart; i < prefix; i++ {
		fmt.Fprintf(&sb, " %s\n", oldLines[i])
	}
	for i := prefix; i < oldEnd; i++ {
		fmt.Fprintf(&sb, "-%s\n", oldLines[i])
	}
	for i := prefix; i < newEnd; i++ {
		fmt.Fprintf(&sb, "+%s\n", newLines[i])
	}
	for i := oldEnd; i < ctxOldEnd; i++ {
		fmt.Fprintf(&sb, " %s\n", oldLines[i])
	}
	return sb.String()
}

func (e *EditFile) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "edit_file",
		Description: "在工作区内按字符串替换编辑文件（支持单处 old_str/new_str 或批量原子 edits 数组）。多处匹配且未设 replace_all 时会报错并提示行号，修改后返回 Unified Diff。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "文件路径，相对于工作目录",
				},
				"old_str": map[string]any{
					"type":        "string",
					"description": "单处编辑：要替换的旧字符串（需唯一匹配）",
				},
				"new_str": map[string]any{
					"type":        "string",
					"description": "单处编辑：新字符串",
				},
				"replace_all": map[string]any{
					"type":        "boolean",
					"description": "单处编辑：是否替换全部匹配，默认 false",
				},
				"edits": map[string]any{
					"type":        "array",
					"description": "可选：批量原子编辑列表，全部校验通过后一次性写入",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"old_str":     map[string]any{"type": "string"},
							"new_str":     map[string]any{"type": "string"},
							"replace_all": map[string]any{"type": "boolean"},
						},
						"required": []string{"old_str", "new_str"},
					},
				},
			},
			"required": []string{"path"},
		},
	}
}

// DeleteFile 删除文件
type DeleteFile struct {
	*FileSandbox
}

type DeleteFileArgs struct {
	Path string `json:"path"`
}

func (d *DeleteFile) Execute(ctx context.Context, argument string) (string, error) {
	var args DeleteFileArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Path == "" {
		return "", fmt.Errorf("path 不能为空")
	}

	path, err := d.validatePath(args.Path)
	if err != nil {
		return "", err
	}

	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("路径不存在: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("路径是目录，请使用 rm_dir 或先清空目录")
	}

	d.History.RecordBeforeWrite(path)
	if err := os.Remove(path); err != nil {
		return "", fmt.Errorf("删除文件失败: %w", err)
	}

	return fmt.Sprintf("删除文件 %s 成功", args.Path), nil
}

func (d *DeleteFile) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "delete_file",
		Description: "在工作区内删除指定文件（不支持删除非空目录）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "要删除的文件路径，相对于工作目录",
				},
			},
			"required": []string{"path"},
		},
	}
}

// Mkdir 创建目录
type Mkdir struct {
	*FileSandbox
}

type MkdirArgs struct {
	Path      string `json:"path"`
	Recursive bool   `json:"recursive,omitempty"`
}

func (m *Mkdir) Execute(ctx context.Context, argument string) (string, error) {
	var args MkdirArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Path == "" {
		return "", fmt.Errorf("path 不能为空")
	}

	path, err := m.validatePath(args.Path)
	if err != nil {
		return "", err
	}

	if args.Recursive {
		if err := os.MkdirAll(path, 0o755); err != nil {
			return "", fmt.Errorf("创建目录失败: %w", err)
		}
	} else {
		if err := os.Mkdir(path, 0o755); err != nil {
			return "", fmt.Errorf("创建目录失败: %w", err)
		}
	}

	return fmt.Sprintf("创建目录 %s 成功", args.Path), nil
}

func (m *Mkdir) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "mkdir",
		Description: "在工作区内创建目录（支持递归创建）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "要创建的目录路径，相对于工作目录",
				},
				"recursive": map[string]any{
					"type":        "boolean",
					"description": "是否递归创建父目录，默认 false",
				},
			},
			"required": []string{"path"},
		},
	}
}

// applyEditOps 在内存中依次校验并应用编辑操作，任一失败返回错误且不修改磁盘。
func applyEditOps(origText string, ops []EditOp) (string, int, error) {
	curText := origText
	totalReplaced := 0
	for i, op := range ops {
		if op.OldStr == "" {
			return "", 0, fmt.Errorf("第 %d 处编辑的 old_str 不能为空", i+1)
		}
		count := strings.Count(curText, op.OldStr)
		if count == 0 {
			return "", 0, fmt.Errorf("第 %d 处编辑未找到匹配内容，请先用 read_file 核对精确行内容", i+1)
		}
		if !op.ReplaceAll && count > 1 {
			var lineNums []string
			pos := 0
			for {
				idx := strings.Index(curText[pos:], op.OldStr)
				if idx < 0 {
					break
				}
				lineNo := strings.Count(curText[:pos+idx], "\n") + 1
				lineNums = append(lineNums, fmt.Sprintf("%d", lineNo))
				pos += idx + len(op.OldStr)
			}
			return "", 0, fmt.Errorf("第 %d 处编辑找到 %d 处匹配（行号: %s），请补充更多上下文使 old_str 唯一，或设置 replace_all=true", i+1, count, strings.Join(lineNums, ", "))
		}
		if op.ReplaceAll {
			curText = strings.ReplaceAll(curText, op.OldStr, op.NewStr)
			totalReplaced += count
		} else {
			curText = strings.Replace(curText, op.OldStr, op.NewStr, 1)
			totalReplaced++
		}
	}
	return curText, totalReplaced, nil
}

// MoveFile 移动或重命名工作区内的文件或目录。
type MoveFile struct {
	*FileSandbox
}

type MoveFileArgs struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Overwrite   bool   `json:"overwrite,omitempty"`
}

func (m *MoveFile) Execute(ctx context.Context, argument string) (string, error) {
	var args MoveFileArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if strings.TrimSpace(args.Source) == "" || strings.TrimSpace(args.Destination) == "" {
		return "", fmt.Errorf("source 和 destination 不能为空")
	}

	src, err := m.validatePath(args.Source)
	if err != nil {
		return "", err
	}
	dst, err := m.validatePath(args.Destination)
	if err != nil {
		return "", err
	}
	if src == dst {
		return fmt.Sprintf("源路径与目标路径相同，无需移动: %s", args.Source), nil
	}

	srcInfo, err := os.Stat(src)
	if err != nil {
		return "", fmt.Errorf("源路径不存在: %w", err)
	}
	if dstInfo, err := os.Stat(dst); err == nil {
		if !args.Overwrite {
			return "", fmt.Errorf("目标路径已存在: %s（如需覆盖请设置 overwrite=true）", args.Destination)
		}
		if dstInfo.IsDir() != srcInfo.IsDir() {
			return "", fmt.Errorf("目标路径类型与源路径不一致，无法覆盖")
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("检查目标路径失败: %w", err)
	}

	if srcInfo.IsDir() {
		srcPrefix := strings.TrimRight(src, string(os.PathSeparator)) + string(os.PathSeparator)
		if strings.HasPrefix(dst, srcPrefix) {
			return "", fmt.Errorf("不能将目录移动到自身子目录内")
		}
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", fmt.Errorf("创建目标父目录失败: %w", err)
	}

	if !srcInfo.IsDir() {
		m.History.RecordBeforeWrite(src)
		m.History.RecordBeforeWrite(dst)
	}

	if err := os.Rename(src, dst); err != nil {
		// 跨卷或覆盖非空目录时尝试复制+删除回退
		if srcInfo.IsDir() {
			if cpErr := copyDirRecursive(src, dst, args.Overwrite, m.History); cpErr != nil {
				return "", fmt.Errorf("移动目录失败: %w", cpErr)
			}
			if rmErr := os.RemoveAll(src); rmErr != nil {
				return "", fmt.Errorf("目录已复制到目标，但清理源目录失败: %w", rmErr)
			}
		} else {
			if cpErr := copySingleFile(src, dst, srcInfo.Mode()); cpErr != nil {
				return "", fmt.Errorf("移动文件失败: %w", cpErr)
			}
			if rmErr := os.Remove(src); rmErr != nil {
				return "", fmt.Errorf("文件已复制到目标，但删除源文件失败: %w", rmErr)
			}
		}
	}

	return fmt.Sprintf("移动成功: %s -> %s", args.Source, args.Destination), nil
}

func (m *MoveFile) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "move_file",
		Description: "在工作区内移动或重命名文件与目录。默认禁止覆盖已存在目标，支持 overwrite=true。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"source": map[string]any{
					"type":        "string",
					"description": "源路径，相对于工作目录",
				},
				"destination": map[string]any{
					"type":        "string",
					"description": "目标路径，相对于工作目录",
				},
				"overwrite": map[string]any{
					"type":        "boolean",
					"description": "目标已存在时是否覆盖，默认 false",
				},
			},
			"required": []string{"source", "destination"},
		},
	}
}

// CopyFile 复制工作区内的文件或目录。
type CopyFile struct {
	*FileSandbox
}

type CopyFileArgs struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Overwrite   bool   `json:"overwrite,omitempty"`
}

func (c *CopyFile) Execute(ctx context.Context, argument string) (string, error) {
	var args CopyFileArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if strings.TrimSpace(args.Source) == "" || strings.TrimSpace(args.Destination) == "" {
		return "", fmt.Errorf("source 和 destination 不能为空")
	}

	src, err := c.validatePath(args.Source)
	if err != nil {
		return "", err
	}
	dst, err := c.validatePath(args.Destination)
	if err != nil {
		return "", err
	}
	if src == dst {
		return "", fmt.Errorf("源路径与目标路径不能相同")
	}

	srcInfo, err := os.Stat(src)
	if err != nil {
		return "", fmt.Errorf("源路径不存在: %w", err)
	}

	if srcInfo.IsDir() {
		srcPrefix := strings.TrimRight(src, string(os.PathSeparator)) + string(os.PathSeparator)
		if strings.HasPrefix(dst, srcPrefix) {
			return "", fmt.Errorf("不能将目录复制到自身子目录内")
		}
		if err := copyDirRecursive(src, dst, args.Overwrite, c.History); err != nil {
			return "", fmt.Errorf("复制目录失败: %w", err)
		}
		return fmt.Sprintf("复制目录成功: %s -> %s", args.Source, args.Destination), nil
	}

	if _, err := os.Stat(dst); err == nil && !args.Overwrite {
		return "", fmt.Errorf("目标文件已存在: %s（如需覆盖请设置 overwrite=true）", args.Destination)
	}
	c.History.RecordBeforeWrite(dst)
	if err := copySingleFile(src, dst, srcInfo.Mode()); err != nil {
		return "", fmt.Errorf("复制文件失败: %w", err)
	}
	return fmt.Sprintf("复制文件成功: %s -> %s", args.Source, args.Destination), nil
}

func copySingleFile(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func copyDirRecursive(src, dst string, overwrite bool, history *FileHistory) error {
	if dstInfo, err := os.Stat(dst); err == nil {
		if !dstInfo.IsDir() {
			return fmt.Errorf("目标已存在且不是目录: %s", dst)
		}
		if !overwrite {
			return fmt.Errorf("目标目录已存在: %s（如需合并覆盖请设置 overwrite=true）", dst)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	return filepath.WalkDir(src, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if _, err := os.Stat(target); err == nil && !overwrite {
			return fmt.Errorf("目标文件已存在: %s", target)
		}
		if history != nil {
			history.RecordBeforeWrite(target)
		}
		return copySingleFile(p, target, info.Mode())
	})
}

func (c *CopyFile) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "copy_file",
		Description: "在工作区内复制文件或递归复制目录。默认禁止覆盖已存在目标，支持 overwrite=true。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"source": map[string]any{
					"type":        "string",
					"description": "源路径，相对于工作目录",
				},
				"destination": map[string]any{
					"type":        "string",
					"description": "目标路径，相对于工作目录",
				},
				"overwrite": map[string]any{
					"type":        "boolean",
					"description": "目标已存在时是否覆盖，默认 false",
				},
			},
			"required": []string{"source", "destination"},
		},
	}
}

// MultiEdit 跨多个文件执行原子批量字符串替换：全部校验通过才统一写入磁盘。
type MultiEdit struct {
	*FileSandbox
}

type MultiEditFileItem struct {
	Path  string   `json:"path"`
	Edits []EditOp `json:"edits"`
}

type MultiEditArgs struct {
	Files []MultiEditFileItem `json:"files"`
}

func (m *MultiEdit) Execute(ctx context.Context, argument string) (string, error) {
	var args MultiEditArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if len(args.Files) == 0 {
		return "", fmt.Errorf("files 不能为空")
	}

	type preparedFile struct {
		displayPath string
		absPath     string
		mode        os.FileMode
		newText     string
		diff        string
		replaced    int
	}

	prepared := make([]preparedFile, 0, len(args.Files))
	seen := make(map[string]bool, len(args.Files))

	// 第一阶段：全部校验与内存替换，任一失败绝不落盘
	for idx, f := range args.Files {
		if strings.TrimSpace(f.Path) == "" {
			return "", fmt.Errorf("第 %d 个文件的 path 不能为空", idx+1)
		}
		if len(f.Edits) == 0 {
			return "", fmt.Errorf("文件 %s 的 edits 不能为空", f.Path)
		}
		absPath, err := m.validatePath(f.Path)
		if err != nil {
			return "", fmt.Errorf("文件 %s 校验失败: %w", f.Path, err)
		}
		if seen[absPath] {
			return "", fmt.Errorf("files 中包含重复路径 %s，请合并到同一个条目的 edits 数组中", f.Path)
		}
		seen[absPath] = true

		info, err := os.Stat(absPath)
		if err != nil {
			return "", fmt.Errorf("文件 %s 不存在: %w", f.Path, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("路径 %s 是目录，无法编辑", f.Path)
		}
		if info.Size() > maxFileSize {
			return "", fmt.Errorf("文件 %s 过大 (%d bytes)，最大允许 %d bytes", f.Path, info.Size(), maxFileSize)
		}

		raw, err := os.ReadFile(absPath)
		if err != nil {
			return "", fmt.Errorf("读取文件 %s 失败: %w", f.Path, err)
		}
		origText := string(raw)
		curText, count, err := applyEditOps(origText, f.Edits)
		if err != nil {
			return "", fmt.Errorf("文件 %s: %w", f.Path, err)
		}

		prepared = append(prepared, preparedFile{
			displayPath: f.Path,
			absPath:     absPath,
			mode:        info.Mode(),
			newText:     curText,
			diff:        buildUnifiedDiff(f.Path, origText, curText),
			replaced:    count,
		})
	}

	// 第二阶段：统一写入磁盘
	var sb strings.Builder
	totalEdits := 0
	for _, p := range prepared {
		m.History.RecordBeforeWrite(p.absPath)
		if err := os.WriteFile(p.absPath, []byte(p.newText), p.mode.Perm()); err != nil {
			return "", fmt.Errorf("写入文件 %s 失败: %w", p.displayPath, err)
		}
		totalEdits += p.replaced
		fmt.Fprintf(&sb, "文件 %s（%d 处替换）:\n%s\n", p.displayPath, p.replaced, p.diff)
	}

	return fmt.Sprintf("跨文件原子编辑成功（共 %d 个文件，%d 处替换）：\n\n%s", len(prepared), totalEdits, strings.TrimSpace(sb.String())), nil
}

func (m *MultiEdit) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "multi_edit",
		Description: "跨多个文件执行原子批量字符串替换：所有文件的 edits 均校验通过后才统一落盘，任一失败则全部不修改，返回各文件 Unified Diff。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"files": map[string]any{
					"type":        "array",
					"description": "要编辑的文件列表",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"path": map[string]any{"type": "string", "description": "文件路径，相对于工作目录"},
							"edits": map[string]any{
								"type": "array",
								"items": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"old_str":     map[string]any{"type": "string"},
										"new_str":     map[string]any{"type": "string"},
										"replace_all": map[string]any{"type": "boolean"},
									},
									"required": []string{"old_str", "new_str"},
								},
							},
						},
						"required": []string{"path", "edits"},
					},
				},
			},
			"required": []string{"files"},
		},
	}
}

// NewFileSandbox 创建带工作目录与快照历史的沙箱（保留向后兼容）
func NewFileSandbox(workDir string) *FileSandbox {
	return &FileSandbox{WorkDir: workDir, History: NewFileHistory()}
}

// NewFileSandboxWithRoots 创建指定多个允许根目录的沙箱
func NewFileSandboxWithRoots(roots ...string) *FileSandbox {
	return &FileSandbox{AllowedRoots: roots, History: NewFileHistory()}
}
