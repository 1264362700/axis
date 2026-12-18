package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// InputMode 定义中途输入消息的调度策略。
type InputMode string

const (
	// InputModeSteer 实时插话（Steering）：立即软打断当前 step（如流式输出或当前步骤）并转向处理新指示。
	InputModeSteer InputMode = "steer"
	// InputModeInject 步间注入：等待当前 step 完成后注入上下文（兼容旧 EnqueueInput 语义）。
	InputModeInject InputMode = "inject"
	// InputModeFollowUp 队列续跑：等待当前完整回复结束后按 FIFO 顺序逐条自动续跑。
	InputModeFollowUp InputMode = "followup"
)

// RunPhase 表示 Agent 当前的运行时阶段。
type RunPhase string

const (
	RunPhaseIdle           RunPhase = "idle"
	RunPhaseThinking       RunPhase = "thinking"
	RunPhaseTooling        RunPhase = "tooling"
	RunPhaseWaitingConfirm RunPhase = "waiting_confirm"
	RunPhaseSteering       RunPhase = "steering"
	RunPhaseInterrupting   RunPhase = "interrupting"
)

// QueuedInput 表示运行中途插入或排队的用户引导消息。
type QueuedInput struct {
	ID          string       `json:"id,omitempty"`
	Mode        InputMode    `json:"mode,omitempty"`
	Message     string       `json:"message"`
	Attachments []Attachment `json:"attachments,omitempty"`
	CreatedAt   time.Time    `json:"created_at,omitempty"`
}

// EnqueueRequest 描述一次入队请求。
type EnqueueRequest struct {
	Message     string       `json:"message"`
	Attachments []Attachment `json:"attachments,omitempty"`
	Mode        InputMode    `json:"mode,omitempty"`
}

// RunStatus 描述当前 Agent 运行态快照，供 CLI/Desktop/Web 实时观测。
type RunStatus struct {
	RunID               string    `json:"run_id,omitempty"`
	Phase               RunPhase  `json:"phase"`
	Step                int       `json:"step"`
	MaxStep             int       `json:"max_step"`
	ActiveTools         []string  `json:"active_tools,omitempty"`
	QueueLen            int       `json:"queue_len"`
	StartedAt           time.Time `json:"started_at,omitempty"`
	LastInterruptReason string    `json:"last_interrupt_reason,omitempty"`
}

// ErrInterrupted 表示运行被用户主动中断。
var ErrInterrupted = errors.New("运行已中断")

// IsInterrupted 判断错误是否由主动中断或上下文取消导致。
func IsInterrupted(err error) bool {
	return errors.Is(err, ErrInterrupted) || errors.Is(err, context.Canceled)
}

type runControl struct {
	runID           string
	startedAt       time.Time
	runCancel       context.CancelFunc
	stepCancel      context.CancelFunc
	steerPending    bool
	interruptReason string
	phase           RunPhase
	step            int
	maxStep         int
	activeTools     []string
}

func normalizeInputMode(mode InputMode) InputMode {
	switch mode {
	case InputModeSteer, InputModeInject, InputModeFollowUp:
		return mode
	default:
		return InputModeInject
	}
}

func (a *Agent) cloneQueueLocked() []QueuedInput {
	if len(a.queuedInputs) == 0 {
		return nil
	}
	out := make([]QueuedInput, len(a.queuedInputs))
	copy(out, a.queuedInputs)
	return out
}

func (a *Agent) notifyQueueChange(snapshot []QueuedInput) {
	if a.OnQueueChange != nil {
		a.OnQueueChange(snapshot)
	}
	a.emitEvent(EventQueue, snapshot)
}

func (a *Agent) notifyRunState(status RunStatus) {
	if a.OnRunStateChange != nil {
		a.OnRunStateChange(status)
	}
	a.emitEvent(EventRunState, status)
}

// EnqueueInput 将中途引导消息加入待注入队列，返回当前队列长度（不阻塞在 runMu 上）。
func (a *Agent) EnqueueInput(msg string, atts []Attachment) int {
	_, n := a.Enqueue(EnqueueRequest{
		Message:     msg,
		Attachments: atts,
		Mode:        InputModeInject,
	})
	return n
}

// Enqueue 按指定调度模式（steer / inject / followup）将消息加入队列，返回入队项与队列总长度。
func (a *Agent) Enqueue(req EnqueueRequest) (QueuedInput, int) {
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		return QueuedInput{}, a.QueuedCount()
	}
	mode := normalizeInputMode(req.Mode)
	seq := a.queueSeq.Add(1)
	item := QueuedInput{
		ID:          fmt.Sprintf("q-%d", seq),
		Mode:        mode,
		Message:     msg,
		Attachments: req.Attachments,
		CreatedAt:   time.Now(),
	}

	a.queueMu.Lock()
	a.queuedInputs = append(a.queuedInputs, item)
	n := len(a.queuedInputs)
	snap := a.cloneQueueLocked()
	a.queueMu.Unlock()

	a.notifyQueueChange(snap)
	return item, n
}

// Steer 发送实时插话指令：以 InputModeSteer 入队，并在运行中立即软打断当前 step 以转向。
// 返回入队项以及是否触发了运行中的软打断。
func (a *Agent) Steer(msg string, atts []Attachment) (QueuedInput, bool) {
	item, _ := a.Enqueue(EnqueueRequest{
		Message:     msg,
		Attachments: atts,
		Mode:        InputModeSteer,
	})
	if item.ID == "" {
		return QueuedInput{}, false
	}
	steered := a.triggerSteerCancel()
	return item, steered
}

// ListQueuedInputs 返回当前排队消息快照（不阻塞在 runMu 上）。
func (a *Agent) ListQueuedInputs() []QueuedInput {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return a.cloneQueueLocked()
}

// RemoveQueuedInput 按 ID 删除一条排队消息。
func (a *Agent) RemoveQueuedInput(id string) bool {
	if id == "" {
		return false
	}
	a.queueMu.Lock()
	idx := -1
	for i, q := range a.queuedInputs {
		if q.ID == id {
			idx = i
			break
		}
	}
	if idx == -1 {
		a.queueMu.Unlock()
		return false
	}
	a.queuedInputs = append(a.queuedInputs[:idx], a.queuedInputs[idx+1:]...)
	snap := a.cloneQueueLocked()
	a.queueMu.Unlock()

	a.notifyQueueChange(snap)
	return true
}

// UpdateQueuedInput 按 ID 修改排队消息文本。
func (a *Agent) UpdateQueuedInput(id, msg string) bool {
	msg = strings.TrimSpace(msg)
	if id == "" || msg == "" {
		return false
	}
	a.queueMu.Lock()
	updated := false
	for i := range a.queuedInputs {
		if a.queuedInputs[i].ID == id {
			a.queuedInputs[i].Message = msg
			updated = true
			break
		}
	}
	if !updated {
		a.queueMu.Unlock()
		return false
	}
	snap := a.cloneQueueLocked()
	a.queueMu.Unlock()

	a.notifyQueueChange(snap)
	return true
}

// PromoteQueuedInput 将指定排队项提升为 InputModeSteer 并移至队首；若正在运行则立即触发软打断。
func (a *Agent) PromoteQueuedInput(id string) bool {
	if id == "" {
		return false
	}
	a.queueMu.Lock()
	idx := -1
	for i, q := range a.queuedInputs {
		if q.ID == id {
			idx = i
			break
		}
	}
	if idx == -1 {
		a.queueMu.Unlock()
		return false
	}
	item := a.queuedInputs[idx]
	item.Mode = InputModeSteer
	rest := append([]QueuedInput{}, a.queuedInputs[:idx]...)
	rest = append(rest, a.queuedInputs[idx+1:]...)
	a.queuedInputs = append([]QueuedInput{item}, rest...)
	snap := a.cloneQueueLocked()
	a.queueMu.Unlock()

	a.notifyQueueChange(snap)
	a.triggerSteerCancel()
	return true
}

// DrainQueuedInputs 取出并清空所有待注入消息。
func (a *Agent) DrainQueuedInputs() []QueuedInput {
	a.queueMu.Lock()
	if len(a.queuedInputs) == 0 {
		a.queueMu.Unlock()
		return nil
	}
	out := a.cloneQueueLocked()
	a.queuedInputs = nil
	a.queueMu.Unlock()

	a.notifyQueueChange(nil)
	return out
}

// ClearQueuedInputs 清空待注入队列。
func (a *Agent) ClearQueuedInputs() {
	a.queueMu.Lock()
	had := len(a.queuedInputs) > 0
	a.queuedInputs = nil
	a.queueMu.Unlock()
	if had {
		a.notifyQueueChange(nil)
	}
}

// QueuedCount 返回当前排队等待注入的消息数。
func (a *Agent) QueuedCount() int {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return len(a.queuedInputs)
}

func (a *Agent) drainQueuedByModes(modes ...InputMode) []QueuedInput {
	if len(modes) == 0 {
		return nil
	}
	want := make(map[InputMode]bool, len(modes))
	for _, m := range modes {
		want[m] = true
	}

	a.queueMu.Lock()
	if len(a.queuedInputs) == 0 {
		a.queueMu.Unlock()
		return nil
	}
	var matched []QueuedInput
	var remaining []QueuedInput
	for _, q := range a.queuedInputs {
		if want[normalizeInputMode(q.Mode)] {
			matched = append(matched, q)
		} else {
			remaining = append(remaining, q)
		}
	}
	if len(matched) == 0 {
		a.queueMu.Unlock()
		return nil
	}
	a.queuedInputs = remaining
	snap := a.cloneQueueLocked()
	a.queueMu.Unlock()

	a.notifyQueueChange(snap)
	return matched
}

func (a *Agent) popNextFollowUp() (QueuedInput, bool) {
	a.queueMu.Lock()
	if len(a.queuedInputs) == 0 {
		a.queueMu.Unlock()
		return QueuedInput{}, false
	}
	idx := -1
	for i, q := range a.queuedInputs {
		if normalizeInputMode(q.Mode) == InputModeFollowUp {
			idx = i
			break
		}
	}
	if idx == -1 {
		a.queueMu.Unlock()
		return QueuedInput{}, false
	}
	item := a.queuedInputs[idx]
	a.queuedInputs = append(a.queuedInputs[:idx], a.queuedInputs[idx+1:]...)
	snap := a.cloneQueueLocked()
	a.queueMu.Unlock()

	a.notifyQueueChange(snap)
	return item, true
}

// Interrupt 主动硬中断当前正在进行的运行，不阻塞在 runMu 上。
// 返回 true 表示确实有运行中的任务被触发取消。
func (a *Agent) Interrupt(reason string) bool {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "用户主动中断"
	}

	a.ctrlMu.Lock()
	if a.runCtrl == nil || a.runCtrl.runCancel == nil {
		a.ctrlMu.Unlock()
		return false
	}
	a.runCtrl.interruptReason = reason
	a.runCtrl.phase = RunPhaseInterrupting
	cancel := a.runCtrl.runCancel
	a.ctrlMu.Unlock()

	cancel()
	a.RecordTrace(TraceEvent{Type: "interrupt_requested", Detail: reason})
	a.notifyRunState(a.GetRunStatus())
	return true
}

// IsRunning 返回当前是否有 Run/RunStream 正在执行。
func (a *Agent) IsRunning() bool {
	a.ctrlMu.Lock()
	defer a.ctrlMu.Unlock()
	return a.runCtrl != nil
}

// GetRunStatus 返回当前运行状态与排队长度快照。
func (a *Agent) GetRunStatus() RunStatus {
	a.queueMu.Lock()
	qLen := len(a.queuedInputs)
	a.queueMu.Unlock()

	a.ctrlMu.Lock()
	defer a.ctrlMu.Unlock()
	if a.runCtrl == nil {
		return RunStatus{
			Phase:    RunPhaseIdle,
			QueueLen: qLen,
		}
	}
	toolsCopy := append([]string(nil), a.runCtrl.activeTools...)
	return RunStatus{
		RunID:               a.runCtrl.runID,
		Phase:               a.runCtrl.phase,
		Step:                a.runCtrl.step,
		MaxStep:             a.runCtrl.maxStep,
		ActiveTools:         toolsCopy,
		QueueLen:            qLen,
		StartedAt:           a.runCtrl.startedAt,
		LastInterruptReason: a.runCtrl.interruptReason,
	}
}

func (a *Agent) beginRun(parentCtx context.Context) (context.Context, func()) {
	runCtx, runCancel := context.WithCancel(parentCtx)
	seq := a.queueSeq.Add(1)
	ctrl := &runControl{
		runID:     fmt.Sprintf("run-%d", seq),
		startedAt: time.Now(),
		runCancel: runCancel,
		phase:     RunPhaseThinking,
	}

	a.ctrlMu.Lock()
	a.runCtrl = ctrl
	a.ctrlMu.Unlock()
	if !a.DisableTrace {
		pruneOldTraces(a.traceDir(), defaultMaxTraceFiles)
	}
	a.RecordTrace(TraceEvent{Type: "run_started", RunID: ctrl.runID, Model: a.Model})
	a.notifyRunState(a.GetRunStatus())

	finish := func() {
		runCancel()
		a.ctrlMu.Lock()
		if a.runCtrl == ctrl {
			a.runCtrl = nil
		}
		a.ctrlMu.Unlock()
		a.notifyRunState(a.GetRunStatus())
	}
	return runCtx, finish
}

func (a *Agent) beginStep(runCtx context.Context) (context.Context, func()) {
	stepCtx, stepCancel := context.WithCancel(runCtx)
	var shouldCancel bool
	a.ctrlMu.Lock()
	if a.runCtrl != nil {
		a.runCtrl.stepCancel = stepCancel
		shouldCancel = a.runCtrl.steerPending
	}
	a.ctrlMu.Unlock()
	if shouldCancel {
		stepCancel()
	}

	finish := func() {
		stepCancel()
		a.ctrlMu.Lock()
		if a.runCtrl != nil {
			a.runCtrl.stepCancel = nil
		}
		a.ctrlMu.Unlock()
	}
	return stepCtx, finish
}

func (a *Agent) triggerSteerCancel() bool {
	a.ctrlMu.Lock()
	if a.runCtrl == nil {
		a.ctrlMu.Unlock()
		return false
	}
	a.runCtrl.steerPending = true
	a.runCtrl.phase = RunPhaseSteering
	cancel := a.runCtrl.stepCancel
	a.ctrlMu.Unlock()

	if cancel != nil {
		cancel()
	}
	a.RecordTrace(TraceEvent{Type: "steer_received"})
	a.notifyRunState(a.GetRunStatus())
	return true
}

func (a *Agent) consumeSteerPending() bool {
	a.ctrlMu.Lock()
	defer a.ctrlMu.Unlock()
	if a.runCtrl == nil || !a.runCtrl.steerPending {
		return false
	}
	a.runCtrl.steerPending = false
	return true
}

func (a *Agent) setRunPhase(phase RunPhase, step, maxStep int, activeTools []string) {
	a.ctrlMu.Lock()
	if a.runCtrl == nil {
		a.ctrlMu.Unlock()
		return
	}
	a.runCtrl.phase = phase
	if step > 0 {
		a.runCtrl.step = step
	}
	if maxStep > 0 {
		a.runCtrl.maxStep = maxStep
	}
	a.runCtrl.activeTools = append([]string(nil), activeTools...)
	a.ctrlMu.Unlock()

	a.notifyRunState(a.GetRunStatus())
}

func (a *Agent) wrapInterruptError(err error) error {
	a.ctrlMu.Lock()
	var reason string
	if a.runCtrl != nil {
		reason = a.runCtrl.interruptReason
	}
	a.ctrlMu.Unlock()

	base := err
	if base == nil {
		base = context.Canceled
	}
	if reason != "" {
		return fmt.Errorf("%w: %s (%w)", ErrInterrupted, reason, base)
	}
	return fmt.Errorf("%w (%w)", ErrInterrupted, base)
}
