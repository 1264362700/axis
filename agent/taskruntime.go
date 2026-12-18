package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent/internal/platform"
	"agent/tool"
)

// TaskState 描述后台进程任务状态。
type TaskState string

const (
	TaskRunning TaskState = "running"
	TaskExited  TaskState = "exited"
	TaskKilled  TaskState = "killed"
	TaskFailed  TaskState = "failed"
)

// TaskSpec 描述启动后台任务的参数。
type TaskSpec struct {
	Command  string
	Args     string
	WorkDir  string
	WaitMs   int
	IsDaemon bool
}

// TaskInfo 对外暴露的后台任务快照。
type TaskInfo struct {
	ID        string    `json:"id"`
	Command   string    `json:"command"`
	WorkDir   string    `json:"work_dir"`
	State     TaskState `json:"state"`
	ExitCode  int       `json:"exit_code"`
	IsDaemon  bool      `json:"is_daemon"`
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at,omitempty"`
	Error     string    `json:"error,omitempty"`
}

const maxTaskLogBytes = 256 * 1024

type managedTask struct {
	mu      sync.Mutex
	info    TaskInfo
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	cancel  context.CancelFunc
	logBuf  bytes.Buffer
	doneCh  chan struct{}
	killed  bool
}

func (t *managedTask) appendLog(p []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.logBuf.Write(p)
	if t.logBuf.Len() > maxTaskLogBytes {
		data := t.logBuf.Bytes()
		trim := data[len(data)-maxTaskLogBytes:]
		t.logBuf.Reset()
		t.logBuf.Write(trim)
	}
}

func (t *managedTask) tailLog(tailBytes int) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	data := t.logBuf.Bytes()
	if tailBytes > 0 && len(data) > tailBytes {
		data = data[len(data)-tailBytes:]
	}
	return string(data)
}

func (t *managedTask) snapshot() TaskInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.info
}

// TaskManager 管理后台命令进程生命周期，支持异步唤醒与退出时统一回收。
type TaskManager struct {
	mu      sync.Mutex
	seq     atomic.Int64
	tasks   map[string]*managedTask
	onEvent func(info TaskInfo)
}

// NewTaskManager 创建后台任务管理器。
func NewTaskManager(onEvent func(info TaskInfo)) *TaskManager {
	return &TaskManager{
		tasks:   make(map[string]*managedTask),
		onEvent: onEvent,
	}
}

// Start 启动命令；若在 waitMs 内结束则直接返回完整输出，否则转后台返回 taskID。
func (m *TaskManager) Start(ctx context.Context, spec TaskSpec) (TaskInfo, string, error) {
	rawCmd := strings.TrimSpace(spec.Command)
	if rawCmd == "" {
		return TaskInfo{}, "", fmt.Errorf("command 不能为空")
	}
	fullLine := rawCmd
	if strings.TrimSpace(spec.Args) != "" {
		fullLine = rawCmd + " " + strings.TrimSpace(spec.Args)
	}

	var procCtx context.Context
	var cancel context.CancelFunc
	procCtx, cancel = context.WithCancel(context.Background())

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(procCtx, "cmd", "/c", fullLine)
	} else {
		cmd = exec.CommandContext(procCtx, "sh", "-c", fullLine)
	}
	if strings.TrimSpace(spec.WorkDir) != "" {
		cmd.Dir = spec.WorkDir
	}
	platform.PrepareCommand(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return TaskInfo{}, "", fmt.Errorf("创建 stdin 管道失败: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return TaskInfo{}, "", fmt.Errorf("创建 stdout 管道失败: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return TaskInfo{}, "", fmt.Errorf("创建 stderr 管道失败: %w", err)
	}

	if err := cmd.Start(); err != nil {
		cancel()
		return TaskInfo{}, "", fmt.Errorf("启动进程失败: %w", err)
	}

	id := fmt.Sprintf("task-%d", m.seq.Add(1))
	mt := &managedTask{
		info: TaskInfo{
			ID:        id,
			Command:   fullLine,
			WorkDir:   spec.WorkDir,
			State:     TaskRunning,
			IsDaemon:  spec.IsDaemon,
			StartedAt: time.Now(),
		},
		cmd:    cmd,
		stdin:  stdin,
		cancel: cancel,
		doneCh: make(chan struct{}),
	}

	m.mu.Lock()
	m.tasks[id] = mt
	m.mu.Unlock()

	if m.onEvent != nil {
		m.onEvent(mt.snapshot())
	}

	var pipeWG sync.WaitGroup
	pipeWG.Add(2)
	readPipe := func(r io.Reader) {
		defer pipeWG.Done()
		buf := make([]byte, 4096)
		for {
			n, rErr := r.Read(buf)
			if n > 0 {
				mt.appendLog(buf[:n])
			}
			if rErr != nil {
				return
			}
		}
	}
	go readPipe(stdout)
	go readPipe(stderr)

	go func() {
		pipeWG.Wait()
		waitErr := cmd.Wait()

		mt.mu.Lock()
		mt.info.EndedAt = time.Now()
		if mt.killed {
			mt.info.State = TaskKilled
		} else if waitErr != nil {
			mt.info.State = TaskFailed
			mt.info.Error = waitErr.Error()
			if exitErr, ok := waitErr.(*exec.ExitError); ok {
				mt.info.ExitCode = exitErr.ExitCode()
			} else {
				mt.info.ExitCode = -1
			}
		} else {
			mt.info.State = TaskExited
			mt.info.ExitCode = 0
		}
		snap := mt.info
		mt.mu.Unlock()

		close(mt.doneCh)
		if m.onEvent != nil {
			m.onEvent(snap)
		}
	}()

	waitDur := time.Duration(spec.WaitMs) * time.Millisecond
	if waitDur > 0 && !spec.IsDaemon {
		select {
		case <-mt.doneCh:
			return mt.snapshot(), mt.tailLog(16384), nil
		case <-time.After(waitDur):
		case <-ctx.Done():
		}
	}
	return mt.snapshot(), mt.tailLog(4096), nil
}

// List 返回按启动时间倒序的后台任务快照。
func (m *TaskManager) List() []TaskInfo {
	m.mu.Lock()
	items := make([]*managedTask, 0, len(m.tasks))
	for _, t := range m.tasks {
		items = append(items, t)
	}
	m.mu.Unlock()

	out := make([]TaskInfo, 0, len(items))
	for _, t := range items {
		out = append(out, t.snapshot())
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].StartedAt.After(out[j].StartedAt)
	})
	return out
}

// Status 查询单个任务状态与最近日志。
func (m *TaskManager) Status(id string, tailBytes int) (TaskInfo, string, error) {
	m.mu.Lock()
	mt, ok := m.tasks[strings.TrimSpace(id)]
	m.mu.Unlock()
	if !ok {
		return TaskInfo{}, "", fmt.Errorf("未找到任务: %s", id)
	}
	if tailBytes <= 0 {
		tailBytes = 8192
	}
	return mt.snapshot(), mt.tailLog(tailBytes), nil
}

// SendInput 向运行中的任务写入标准输入。
func (m *TaskManager) SendInput(id, input string) error {
	m.mu.Lock()
	mt, ok := m.tasks[strings.TrimSpace(id)]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("未找到任务: %s", id)
	}
	mt.mu.Lock()
	defer mt.mu.Unlock()
	if mt.info.State != TaskRunning || mt.stdin == nil {
		return fmt.Errorf("任务 %s 未在运行", id)
	}
	_, err := io.WriteString(mt.stdin, input)
	return err
}

// Kill 终止指定任务。
func (m *TaskManager) Kill(id string) error {
	m.mu.Lock()
	mt, ok := m.tasks[strings.TrimSpace(id)]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("未找到任务: %s", id)
	}
	mt.mu.Lock()
	if mt.info.State != TaskRunning {
		mt.mu.Unlock()
		return nil
	}
	mt.killed = true
	cancel := mt.cancel
	proc := mt.cmd.Process
	mt.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if proc != nil {
		_ = proc.Kill()
	}
	select {
	case <-mt.doneCh:
	case <-time.After(2 * time.Second):
	}
	return nil
}

// KillAll 终止所有仍在运行的后台任务（供 Agent.Close 优雅回收）。
func (m *TaskManager) KillAll() {
	if m == nil {
		return
	}
	for _, info := range m.List() {
		if info.State == TaskRunning {
			_ = m.Kill(info.ID)
		}
	}
}

func (a *Agent) initTaskManager() *TaskManager {
	return NewTaskManager(func(info TaskInfo) {
		a.emitEvent(EventTask, info)
		if info.State != TaskRunning {
			if st := a.GetRunStatus(); st.Phase != "" && st.Phase != RunPhaseIdle {
				_, _ = a.Enqueue(EnqueueRequest{
					Message: fmt.Sprintf("[后台任务通知] 任务 %s (%s) 状态已变更为 %s (exit_code=%d)。如需查看输出可调用 manage_task(action=\"status\", task_id=%q)。",
						info.ID, info.Command, info.State, info.ExitCode, info.ID),
					Mode: InputModeInject,
				})
			}
		}
	})
}

// RunBackgroundTaskTool 允许模型启动后台进程或 daemon 服务。
type RunBackgroundTaskTool struct {
	agent *Agent
}

func NewRunBackgroundTaskTool(a *Agent) *RunBackgroundTaskTool {
	return &RunBackgroundTaskTool{agent: a}
}

func (t *RunBackgroundTaskTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "run_background_task",
		Description: "启动后台命令或守护进程（如 dev server / 长耗时测试）。超过 wait_ms 未退出则转入后台并返回 task_id，后续可通过 manage_task 查看日志或终止。",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"command":   map[string]interface{}{"type": "string", "description": "要执行的命令"},
				"args":      map[string]interface{}{"type": "string", "description": "命令参数"},
				"wait_ms":   map[string]interface{}{"type": "integer", "description": "等待毫秒数（默认 1000；is_daemon=true 时忽略）"},
				"is_daemon": map[string]interface{}{"type": "boolean", "description": "是否为常驻守护进程"},
			},
			"required": []string{"command"},
		},
	}
}

func (t *RunBackgroundTaskTool) Execute(ctx context.Context, argument string) (string, error) {
	var args struct {
		Command  string `json:"command"`
		Args     string `json:"args"`
		WaitMs   int    `json:"wait_ms"`
		IsDaemon bool   `json:"is_daemon"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.WaitMs <= 0 && !args.IsDaemon {
		args.WaitMs = 1000
	}
	if t.agent.Tasks == nil {
		t.agent.Tasks = t.agent.initTaskManager()
	}
	info, tail, err := t.agent.Tasks.Start(ctx, TaskSpec{
		Command:  args.Command,
		Args:     args.Args,
		WorkDir:  t.agent.WorkDir,
		WaitMs:   args.WaitMs,
		IsDaemon: args.IsDaemon,
	})
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(map[string]interface{}{
		"task": info,
		"log":  tail,
	})
	return string(b), nil
}

// ManageTaskTool 管理后台任务：list / status / send_input / kill。
type ManageTaskTool struct {
	agent *Agent
}

func NewManageTaskTool(a *Agent) *ManageTaskTool {
	return &ManageTaskTool{agent: a}
}

func (t *ManageTaskTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "manage_task",
		Description: "管理后台任务：list 列出所有任务，status 查看指定任务状态与日志，send_input 向进程发送输入，kill 终止任务。",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"action":     map[string]interface{}{"type": "string", "enum": []string{"list", "status", "send_input", "kill"}},
				"task_id":    map[string]interface{}{"type": "string", "description": "目标任务 ID（status/send_input/kill 必填）"},
				"input":      map[string]interface{}{"type": "string", "description": "send_input 发送的内容"},
				"tail_bytes": map[string]interface{}{"type": "integer", "description": "status 返回日志尾部字节数，默认 8192"},
			},
			"required": []string{"action"},
		},
	}
}

func (t *ManageTaskTool) Execute(_ context.Context, argument string) (string, error) {
	var args struct {
		Action    string `json:"action"`
		TaskID    string `json:"task_id"`
		Input     string `json:"input"`
		TailBytes int    `json:"tail_bytes"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if t.agent.Tasks == nil {
		t.agent.Tasks = t.agent.initTaskManager()
	}
	switch args.Action {
	case "list":
		b, _ := json.Marshal(map[string]interface{}{"tasks": t.agent.Tasks.List()})
		return string(b), nil
	case "status":
		info, logText, err := t.agent.Tasks.Status(args.TaskID, args.TailBytes)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(map[string]interface{}{"task": info, "log": logText})
		return string(b), nil
	case "send_input":
		if err := t.agent.Tasks.SendInput(args.TaskID, args.Input); err != nil {
			return "", err
		}
		return `{"ok":true}`, nil
	case "kill":
		if err := t.agent.Tasks.Kill(args.TaskID); err != nil {
			return "", err
		}
		return `{"ok":true}`, nil
	default:
		return "", fmt.Errorf("不支持的 action: %s", args.Action)
	}
}
