package server

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

var uiIgnoredDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	".idea":        true,
	".vscode":      true,
	"dist":         true,
	"build":        true,
}

type fsNode struct {
	Name     string   `json:"name"`
	Path     string   `json:"path"`
	IsDir    bool     `json:"is_dir"`
	Size     int64    `json:"size,omitempty"`
	Children []fsNode `json:"children,omitempty"`
}

func (s *Server) handleFSTree(w http.ResponseWriter, r *http.Request) {
	relPath := r.URL.Query().Get("path")
	if relPath == "" {
		relPath = "."
	}
	depth := 2
	if dStr := r.URL.Query().Get("depth"); dStr != "" {
		if parsed, err := strconv.Atoi(dStr); err == nil && parsed >= 1 && parsed <= 4 {
			depth = parsed
		}
	}
	absPath, err := s.sandbox.ValidatePath(relPath)
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]interface{}{"error": err.Error()})
		return
	}
	baseDir, err := s.sandbox.BaseDir()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
		return
	}
	nodes, err := readTreeNodes(baseDir, absPath, depth)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"path": relPath, "nodes": nodes})
}

func readTreeNodes(baseDir, dirAbs string, depth int) ([]fsNode, error) {
	entries, err := os.ReadDir(dirAbs)
	if err != nil {
		return nil, err
	}
	nodes := make([]fsNode, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if uiIgnoredDirs[strings.ToLower(name)] {
			continue
		}
		full := filepath.Join(dirAbs, name)
		rel, rErr := filepath.Rel(baseDir, full)
		if rErr != nil {
			rel = name
		}
		rel = filepath.ToSlash(rel)

		node := fsNode{
			Name:  name,
			Path:  rel,
			IsDir: e.IsDir(),
		}
		if e.IsDir() {
			if depth > 1 {
				children, _ := readTreeNodes(baseDir, full, depth-1)
				node.Children = children
			}
		} else if info, iErr := e.Info(); iErr == nil {
			node.Size = info.Size()
		}
		nodes = append(nodes, node)
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].IsDir != nodes[j].IsDir {
			return nodes[i].IsDir
		}
		return strings.ToLower(nodes[i].Name) < strings.ToLower(nodes[j].Name)
	})
	return nodes, nil
}

func (s *Server) handleFSFiles(w http.ResponseWriter, r *http.Request) {
	baseDir, err := s.sandbox.BaseDir()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
		return
	}
	const maxFiles = 500
	var files []string
	_ = filepath.WalkDir(baseDir, func(p string, d os.DirEntry, wErr error) error {
		if wErr != nil {
			return nil
		}
		if d.IsDir() {
			if p != baseDir && uiIgnoredDirs[strings.ToLower(d.Name())] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rErr := filepath.Rel(baseDir, p)
		if rErr != nil {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		if len(files) >= maxFiles {
			return filepath.SkipAll
		}
		return nil
	})
	sort.Strings(files)
	writeJSON(w, http.StatusOK, map[string]interface{}{"files": files})
}

func (s *Server) handleFSRead(w http.ResponseWriter, r *http.Request) {
	relPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if relPath == "" {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "path 不能为空"})
		return
	}
	absPath, err := s.sandbox.ValidatePath(relPath)
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]interface{}{"error": err.Error()})
		return
	}
	info, err := os.Stat(absPath)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": err.Error()})
		return
	}
	if info.IsDir() {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "目标路径是目录"})
		return
	}
	const maxPreviewBytes = 256 * 1024
	if info.Size() > maxPreviewBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]interface{}{"error": "文件超过 256KB 预览上限"})
		return
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
		return
	}
	content := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Count(content, "\n") + 1
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"path":    filepath.ToSlash(relPath),
		"ext":     strings.TrimPrefix(strings.ToLower(filepath.Ext(relPath)), "."),
		"content": content,
		"lines":   lines,
		"size":    info.Size(),
	})
}

func (s *Server) handleFSDiff(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	statusCmd := exec.CommandContext(ctx, "git", "status", "--porcelain")
	statusCmd.Dir = s.workDir
	statusOut, err := statusCmd.Output()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"is_git": false,
			"files":  []interface{}{},
			"diff":   "",
		})
		return
	}

	type changedFile struct {
		Status string `json:"status"`
		Path   string `json:"path"`
	}
	var files []changedFile
	for _, line := range strings.Split(strings.ReplaceAll(string(statusOut), "\r\n", "\n"), "\n") {
		if len(line) < 4 {
			continue
		}
		st := strings.TrimSpace(line[:2])
		p := strings.TrimSpace(line[3:])
		files = append(files, changedFile{Status: st, Path: p})
	}

	diffCmd := exec.CommandContext(ctx, "git", "diff")
	diffCmd.Dir = s.workDir
	diffOut, _ := diffCmd.Output()
	diffText := string(diffOut)
	if len(diffText) > 128*1024 {
		diffText = diffText[:128*1024] + "\n... [diff 过长已截断]"
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"is_git": true,
		"files":  files,
		"diff":   diffText,
	})
}
