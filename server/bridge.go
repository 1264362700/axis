package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// Host 是宿主能力的统一抽象。三端各自注入实现：
//   - Desktop：cmd/desktop 的 desktopHost，调 Wails 窗口与原生目录对话框；
//   - Web：NoopHost，Available=false，Call 返回明确错误（而非 404）；
//   - CLI：无前端，不注入。
//
// 统一后三端共用同一套 /api/native/* 端点语义，前端不再靠 HTTP 404 猜能力。
type Host interface {
	Available() bool
	Call(action string, args map[string]any) (map[string]any, error)
}

// WorkspaceChangeListener 是 Host 的可选扩展：宿主可监听工作区切换
// （桌面端用来记住上次工作区，Web 端 NoopHost 不实现）。
type WorkspaceChangeListener interface {
	OnWorkspaceChange(path string)
}

// ErrNativeUnavailable 是 NoopHost.Call 返回的标准错误。
var ErrNativeUnavailable = errors.New("native host unavailable: 当前为 Web 沙箱端")

// NoopHost 用于 Web 端：声明原生能力不可用，并给出明确 JSON 响应。
type NoopHost struct{}

func (NoopHost) Available() bool { return false }

func (NoopHost) Call(string, map[string]any) (map[string]any, error) {
	return nil, ErrNativeUnavailable
}

// WithHost 在统一 HTTP 服务前包装一层宿主桥：
//
//	GET  /api/native/ping      -> {"native": bool}，恒 200（Web 端也有端点，只是 false）
//	POST /api/native/call      -> action 分发给注入的 Host
//	GET  /api/workspace/browse -> 服务工作端目录列表（Web 端自绘目录选择器用）
//	POST /api/workspace/change -> 切换工作区目录并同步 server 视图
//	其余请求原样透传给 s.Handler()
//
// 注意：本方法不修改 s.Handler() 的任何路由，因此与 server.go 的并行开发完全解耦。
func (s *Server) WithHost(h Host) http.Handler {
	if h == nil {
		h = NoopHost{}
	}
	// server.New 默认把工作区记为进程 cwd；若 bootstrap 选项已指定其他目录，先对齐。
	s.syncWorkDirFromAgent()
	s.initWorkspaceProjects()
	next := s.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/native/ping":
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				writeNativeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET required"})
				return
			}
			writeNativeJSON(w, http.StatusOK, map[string]any{"native": h.Available()})
			return
		case "/api/native/call":
			serveNativeCall(w, r, h)
			return
		case "/api/workspace/browse":
			s.serveWorkspaceBrowse(w, r)
			return
		case "/api/workspace/projects":
			s.serveWorkspaceProjects(w, r)
			return
		case "/api/workspace/change":
			s.serveWorkspaceChange(w, r, h)
			return
		case "/api/workspace/remove":
			s.serveWorkspaceRemove(w, r)
			return
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func writeNativeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func serveNativeCall(w http.ResponseWriter, r *http.Request, h Host) {
	if r.Method != http.MethodPost {
		writeNativeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Action string         `json:"action"`
		Args   map[string]any `json:"args"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || req.Action == "" {
		writeNativeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid action"})
		return
	}
	res, err := h.Call(req.Action, req.Args)
	if err != nil {
		// 业务失败用 200 + ok:false，前端 apiJSON 不抛错、能拿到 error 文案
		writeNativeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if res == nil {
		res = map[string]any{}
	}
	if _, ok := res["ok"]; !ok {
		res["ok"] = true
	}
	writeNativeJSON(w, http.StatusOK, res)
}

// ---------------------------------------------------------------------------
// 工作区目录选择（Web / Desktop 共用）
//
// 桌面端 workspace.pick 由 Wails 弹原生目录对话框拿到路径；Web 端浏览器无法打开
// 系统对话框，因此改由服务端列目录、前端自绘选择器。两边最终都调用同一个
// /api/workspace/change，把目录交给 core 的 ChangeWorkDir 钩子并同步本层视图
// （s.workDir 供 /api/meta，s.sandbox.WorkDir 供 /api/fs/*）。
// ---------------------------------------------------------------------------

type wsDirEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type wsShortcut struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// resolveUserPath 展开 ~ 并转成绝对路径。
func resolveUserPath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("目录不能为空")
	}
	if raw == "~" || strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if raw == "~" {
				raw = home
			} else {
				raw = filepath.Join(home, raw[2:])
			}
		}
	}
	return filepath.Abs(raw)
}

// workspaceRoots 返回快捷位置：主目录、当前工作区、各盘符（Windows）或根目录。
func (s *Server) workspaceRoots() []wsShortcut {
	roots := make([]wsShortcut, 0, 8)
	seen := make(map[string]bool, 8)
	add := func(name, p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		key := strings.ToLower(clean)
		if seen[key] {
			return
		}
		seen[key] = true
		roots = append(roots, wsShortcut{Name: name, Path: clean})
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		add("主目录", home)
	}
	if s != nil && s.workDir != "" {
		add("当前工作区", s.workDir)
	}
	if runtime.GOOS == "windows" {
		for c := 'A'; c <= 'Z'; c++ {
			drive := string(c) + ":\\"
			if info, err := os.Stat(drive); err == nil && info.IsDir() {
				add(string(c)+":", drive)
			}
		}
	} else {
		add("/", "/")
	}
	return roots
}

// serveWorkspaceBrowse 列出目标目录下的子目录，供 Web 端目录选择器使用。
// 业务失败沿用桥接口径：200 + {"ok":false,"error":...}。
func (s *Server) serveWorkspaceBrowse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeNativeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET required"})
		return
	}
	raw := strings.TrimSpace(r.URL.Query().Get("path"))
	if raw == "" {
		if s.workDir != "" {
			raw = s.workDir
		} else {
			raw = "."
		}
	}
	abs, err := resolveUserPath(raw)
	if err != nil {
		writeNativeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		writeNativeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "无法读取目录: " + abs})
		return
	}
	dirs := make([]wsDirEntry, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		// 跳过隐藏目录（.git/.idea…）与 Windows 系统目录（$RECYCLE.BIN 等）
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "$") {
			continue
		}
		dirs = append(dirs, wsDirEntry{Name: name, Path: filepath.Join(abs, name)})
	}
	sort.Slice(dirs, func(i, j int) bool {
		return strings.ToLower(dirs[i].Name) < strings.ToLower(dirs[j].Name)
	})
	parent := filepath.Dir(abs)
	if parent == abs {
		parent = ""
	}
	writeNativeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"path":   abs,
		"parent": parent,
		"dirs":   dirs,
		"roots":  s.workspaceRoots(),
	})
}

// serveWorkspaceChange 把前端选中的目录应用到运行时工作区。
func (s *Server) syncWorkDirFromAgent() {
	if s.agent == nil || s.agent.WorkDir == "" {
		return
	}
	s.workDir = s.agent.WorkDir
	s.sandbox.WorkDir = s.agent.WorkDir
}

func (s *Server) serveWorkspaceChange(w http.ResponseWriter, r *http.Request, h Host) {
	if r.Method != http.MethodPost {
		writeNativeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil || strings.TrimSpace(req.Path) == "" {
		writeNativeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少 path"})
		return
	}
	if s.agent == nil || s.agent.ChangeWorkDir == nil {
		writeNativeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "当前核心未提供工作区切换能力"})
		return
	}
	abs, err := s.agent.ChangeWorkDir(req.Path)
	if err != nil {
		writeNativeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// 同步本层视图：/api/meta 的 workdir 与 /api/fs/* 的沙箱根目录
	s.workDir = abs
	s.sandbox.WorkDir = abs
	s.rememberWorkspace(abs)
	if l, ok := h.(WorkspaceChangeListener); ok {
		l.OnWorkspaceChange(abs)
	}
	writeNativeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": abs})
}

// ---------------------------------------------------------------------------
// 最近项目（工作区）列表：侧栏「项目」分区用，Web / Desktop 共用。
// 持久化到用户配置目录 axis/projects.json；当前工作区始终排在首位。
// ---------------------------------------------------------------------------

type wsProject struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

func workspaceProjectsFile() string {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "axis", "projects.json")
}

func (s *Server) initWorkspaceProjects() {
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	if s.wsLoaded {
		return
	}
	s.wsLoaded = true
	var stored []string
	if file := workspaceProjectsFile(); file != "" {
		if raw, err := os.ReadFile(file); err == nil {
			var f struct {
				Projects []string `json:"projects"`
			}
			if json.Unmarshal(raw, &f) == nil {
				stored = f.Projects
			}
		}
	}
	clean := make([]string, 0, len(stored)+1)
	seen := make(map[string]bool, len(stored)+1)
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		p = filepath.Clean(p)
		key := strings.ToLower(p)
		if seen[key] {
			return
		}
		if info, err := os.Stat(p); err != nil || !info.IsDir() {
			return
		}
		seen[key] = true
		clean = append(clean, p)
	}
	add(s.workDir)
	for _, p := range stored {
		add(p)
	}
	s.wsProjects = clean
	if len(clean) != len(stored) {
		s.saveWorkspaceProjectsLocked()
	}
}

func (s *Server) saveWorkspaceProjectsLocked() {
	file := workspaceProjectsFile()
	if file == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return
	}
	raw, err := json.MarshalIndent(map[string]any{"projects": s.wsProjects}, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(file, raw, 0o644)
}

// rememberWorkspace 把刚切换到的目录置顶到最近项目列表（最多保留 15 个）。
func (s *Server) rememberWorkspace(abs string) {
	abs = filepath.Clean(strings.TrimSpace(abs))
	if abs == "" {
		return
	}
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	if !s.wsLoaded {
		s.wsLoaded = true
	}
	next := []string{abs}
	seen := map[string]bool{strings.ToLower(abs): true}
	for _, p := range s.wsProjects {
		key := strings.ToLower(p)
		if seen[key] {
			continue
		}
		seen[key] = true
		next = append(next, p)
	}
	if len(next) > 15 {
		next = next[:15]
	}
	s.wsProjects = next
	s.saveWorkspaceProjectsLocked()
}

func (s *Server) workspaceProjectList() []wsProject {
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	out := make([]wsProject, 0, len(s.wsProjects))
	for _, p := range s.wsProjects {
		name := filepath.Base(p)
		if name == "." || name == string(filepath.Separator) || name == "" {
			name = p
		}
		out = append(out, wsProject{Name: name, Path: p})
	}
	return out
}

func (s *Server) serveWorkspaceProjects(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeNativeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET required"})
		return
	}
	writeNativeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"current":  s.workDir,
		"projects": s.workspaceProjectList(),
	})
}

func (s *Server) serveWorkspaceRemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeNativeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil || strings.TrimSpace(req.Path) == "" {
		writeNativeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少 path"})
		return
	}
	abs, err := resolveUserPath(req.Path)
	if err != nil {
		writeNativeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.wsMu.Lock()
	if s.workDir != "" && strings.EqualFold(filepath.Clean(s.workDir), abs) {
		s.wsMu.Unlock()
		writeNativeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "当前工作区不能从列表移除"})
		return
	}
	next := make([]string, 0, len(s.wsProjects))
	for _, p := range s.wsProjects {
		if strings.EqualFold(p, abs) {
			continue
		}
		next = append(next, p)
	}
	s.wsProjects = next
	s.saveWorkspaceProjectsLocked()
	s.wsMu.Unlock()
	writeNativeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"current":  s.workDir,
		"projects": s.workspaceProjectList(),
	})
}
