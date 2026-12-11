package plugins

import (
	"agent/tool"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var ignoredSearchDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	".idea":        true,
	".vscode":      true,
	"dist":         true,
	"build":        true,
}

func isIgnoredDir(name string) bool {
	return ignoredSearchDirs[strings.ToLower(name)]
}

func isBinarySample(data []byte) bool {
	limit := len(data)
	if limit > 512 {
		limit = 512
	}
	return bytes.IndexByte(data[:limit], 0) >= 0
}

// GrepSearch 在工作区文件内递归检索文本或正则表达式，返回 `path:line: content`。
type GrepSearch struct {
	*FileSandbox
}

type GrepSearchArgs struct {
	Pattern       string `json:"pattern"`
	Path          string `json:"path,omitempty"`
	Include       string `json:"include,omitempty"`
	CaseSensitive bool   `json:"case_sensitive,omitempty"`
	IsRegex       bool   `json:"is_regex,omitempty"`
}

func (g *GrepSearch) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "grep_search",
		Description: "在工作区代码中递归检索关键词或正则表达式（自动跳过 .git/node_modules/二进制文件）。返回 `文件路径:行号: 内容`，最多 100 条。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{
					"type":        "string",
					"description": "要搜索的文本或正则表达式",
				},
				"path": map[string]any{
					"type":        "string",
					"description": "限定搜索的子目录或文件路径，默认 '.'",
				},
				"include": map[string]any{
					"type":        "string",
					"description": "文件名 glob 过滤，如 '*.go' 或 '*.ts'",
				},
				"case_sensitive": map[string]any{
					"type":        "boolean",
					"description": "是否区分大小写，默认 false",
				},
				"is_regex": map[string]any{
					"type":        "boolean",
					"description": "是否按正则表达式解析 pattern，默认 false（纯文本）",
				},
			},
			"required": []string{"pattern"},
		},
	}
}

func (g *GrepSearch) Execute(ctx context.Context, argument string) (string, error) {
	var args GrepSearchArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Pattern == "" {
		return "", fmt.Errorf("pattern 不能为空")
	}

	rootPath := args.Path
	if rootPath == "" {
		rootPath = "."
	}
	absRoot, err := g.ValidatePath(rootPath)
	if err != nil {
		return "", err
	}
	baseDir, err := g.BaseDir()
	if err != nil {
		return "", err
	}

	var re *regexp.Regexp
	if args.IsRegex {
		pat := args.Pattern
		if !args.CaseSensitive {
			pat = "(?i)" + pat
		}
		re, err = regexp.Compile(pat)
		if err != nil {
			return "", fmt.Errorf("无效正则表达式: %w", err)
		}
	}
	needle := args.Pattern
	if !args.CaseSensitive {
		needle = strings.ToLower(needle)
	}

	const maxMatches = 100
	var matches []string
	truncated := false

	walkErr := filepath.WalkDir(absRoot, func(p string, d os.DirEntry, wErr error) error {
		if wErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if p != absRoot && isIgnoredDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if args.Include != "" {
			if ok, _ := filepath.Match(args.Include, d.Name()); !ok {
				return nil
			}
		}
		info, iErr := d.Info()
		if iErr != nil || info.Size() > 1024*1024 {
			return nil
		}
		data, rErr := os.ReadFile(p)
		if rErr != nil || isBinarySample(data) {
			return nil
		}

		rel, relErr := filepath.Rel(baseDir, p)
		if relErr != nil {
			rel = p
		}
		rel = filepath.ToSlash(rel)

		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := scanner.Text()
			hit := false
			if re != nil {
				hit = re.MatchString(line)
			} else if args.CaseSensitive {
				hit = strings.Contains(line, needle)
			} else {
				hit = strings.Contains(strings.ToLower(line), needle)
			}
			if hit {
				trimmed := strings.TrimSpace(line)
				if len(trimmed) > 220 {
					trimmed = trimmed[:220] + "..."
				}
				matches = append(matches, fmt.Sprintf("%s:%d: %s", rel, lineNo, trimmed))
				if len(matches) >= maxMatches {
					truncated = true
					return filepath.SkipAll
				}
			}
		}
		return nil
	})
	if walkErr != nil && walkErr != filepath.SkipAll {
		return "", walkErr
	}

	if len(matches) == 0 {
		return fmt.Sprintf("未在 %s 中找到匹配 %q 的内容。", rootPath, args.Pattern), nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "共找到 %d 条匹配：\n", len(matches))
	for _, m := range matches {
		sb.WriteString(m)
		sb.WriteByte('\n')
	}
	if truncated {
		sb.WriteString("... [结果已达上限 100 条，请缩小 path 或 include 范围]")
	}
	return sb.String(), nil
}

// FindFiles 按文件名或 glob 模式在工作区内快速查找文件。
type FindFiles struct {
	*FileSandbox
}

type FindFilesArgs struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path,omitempty"`
}

func (f *FindFiles) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "find_files",
		Description: "按文件名关键词或 glob 模式（如 '*.go'、'server'）在工作区递归查找文件路径，自动跳过 .git/node_modules。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{
					"type":        "string",
					"description": "文件名关键词或 glob 模式（如 '*.go' 或 'agent'）",
				},
				"path": map[string]any{
					"type":        "string",
					"description": "起始目录，默认 '.'",
				},
			},
			"required": []string{"pattern"},
		},
	}
}

func (f *FindFiles) Execute(ctx context.Context, argument string) (string, error) {
	var args FindFilesArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	pat := strings.TrimSpace(args.Pattern)
	if pat == "" {
		pat = "*"
	}
	rootPath := args.Path
	if rootPath == "" {
		rootPath = "."
	}
	absRoot, err := f.ValidatePath(rootPath)
	if err != nil {
		return "", err
	}
	baseDir, err := f.BaseDir()
	if err != nil {
		return "", err
	}

	hasGlob := strings.ContainsAny(pat, "*?[")
	lowerPat := strings.ToLower(pat)
	const maxResults = 200
	var files []string
	truncated := false

	walkErr := filepath.WalkDir(absRoot, func(p string, d os.DirEntry, wErr error) error {
		if wErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if p != absRoot && isIgnoredDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(baseDir, p)
		if relErr != nil {
			rel = p
		}
		rel = filepath.ToSlash(rel)

		matched := false
		if hasGlob {
			if ok, _ := filepath.Match(lowerPat, strings.ToLower(d.Name())); ok {
				matched = true
			} else if ok, _ := filepath.Match(lowerPat, strings.ToLower(rel)); ok {
				matched = true
			}
		} else {
			matched = strings.Contains(strings.ToLower(rel), lowerPat)
		}
		if matched {
			sizeStr := ""
			if info, iErr := d.Info(); iErr == nil {
				sizeStr = fmt.Sprintf(" (%d bytes)", info.Size())
			}
			files = append(files, rel+sizeStr)
			if len(files) >= maxResults {
				truncated = true
				return filepath.SkipAll
			}
		}
		return nil
	})
	if walkErr != nil && walkErr != filepath.SkipAll {
		return "", walkErr
	}

	if len(files) == 0 {
		return fmt.Sprintf("未在 %s 中找到匹配 %q 的文件。", rootPath, pat), nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "找到 %d 个文件：\n", len(files))
	for _, item := range files {
		sb.WriteString(item)
		sb.WriteByte('\n')
	}
	if truncated {
		sb.WriteString("... [结果已达上限 200 个文件]")
	}
	return sb.String(), nil
}
