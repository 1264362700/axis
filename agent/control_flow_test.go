package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestInterruptDuringStreamingPreservesPartialMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"第一段内容\"}}]}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL

	gotChunk := make(chan struct{})
	var once sync.Once
	errCh := make(chan error, 1)
	go func() {
		_, err := a.RunStream(context.Background(), "请生成长文本", func(chunk string) {
			if strings.Contains(chunk, "第一段内容") {
				once.Do(func() { close(gotChunk) })
			}
		})
		errCh <- err
	}()

	select {
	case <-gotChunk:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for stream chunk")
	}

	if ok := a.Interrupt("用户手动停止"); !ok {
		t.Fatal("expected Interrupt to return true while running")
	}

	var runErr error
	select {
	case runErr = <-errCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for interrupted RunStream")
	}

	if !IsInterrupted(runErr) || !errors.Is(runErr, ErrInterrupted) || !errors.Is(runErr, context.Canceled) {
		t.Fatalf("expected ErrInterrupted + context.Canceled, got %v", runErr)
	}
	if a.IsRunning() {
		t.Fatal("expected IsRunning() to be false after interrupt")
	}
	if st := a.GetRunStatus(); st.Phase != RunPhaseIdle {
		t.Fatalf("expected idle phase after interrupt, got %s", st.Phase)
	}

	foundPartial := false
	for _, m := range a.Messages {
		if m.Role == "assistant" && strings.Contains(m.Message, "第一段内容") && strings.Contains(m.Message, "[已中断]") {
			foundPartial = true
			break
		}
	}
	if !foundPartial {
		t.Fatalf("expected partial assistant message to be preserved, got %+v", a.Messages)
	}
}

func TestSteerInterruptsCurrentStepAndRedirects(t *testing.T) {
	var round atomic.Int32
	firstStarted := make(chan struct{})
	var sawSteeredMsg atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cur := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if cur == 1 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"旧思路分析中\"}}]}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			close(firstStarted)
			<-r.Context().Done()
			return
		}

		if strings.Contains(string(body), "改用方案B") {
			sawSteeredMsg.Store(true)
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"已切换为方案B\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL

	type res struct {
		out string
		err error
	}
	resCh := make(chan res, 1)
	go func() {
		out, err := a.RunStream(context.Background(), "按方案A处理", nil)
		resCh <- res{out: out, err: err}
	}()

	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for round 1")
	}

	item, steered := a.Steer("改用方案B", nil)
	if !steered || item.Mode != InputModeSteer {
		t.Fatalf("expected Steer to trigger soft cancel, item=%+v steered=%v", item, steered)
	}

	var got res
	select {
	case got = <-resCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for steered RunStream")
	}

	if got.err != nil {
		t.Fatalf("expected steered run to succeed, got %v", got.err)
	}
	if !sawSteeredMsg.Load() {
		t.Fatal("expected second LLM request to include steered user message")
	}
	if !strings.Contains(got.out, "已切换为方案B") {
		t.Fatalf("expected final output to contain steered reply, got %q", got.out)
	}
}

func TestFollowUpQueueRunsAfterTurnCompletesFIFO(t *testing.T) {
	var round atomic.Int32
	var seenPrompts []string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		if len(req.Messages) > 0 {
			last := req.Messages[len(req.Messages)-1]
			mu.Lock()
			seenPrompts = append(seenPrompts, last.Content)
			mu.Unlock()
		}

		cur := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch cur {
		case 1:
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"主任务完成\"}}]}\n\n"))
		case 2:
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"续跑1完成\"}}]}\n\n"))
		default:
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"续跑2完成\"}}]}\n\n"))
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL

	a.Enqueue(EnqueueRequest{Message: "后续任务一", Mode: InputModeFollowUp})
	a.Enqueue(EnqueueRequest{Message: "后续任务二", Mode: InputModeFollowUp})

	out, err := a.RunStream(context.Background(), "先做主任务", func(string) {})
	if err != nil {
		t.Fatalf("RunStream failed: %v", err)
	}
	if !strings.Contains(out, "主任务完成") || !strings.Contains(out, "续跑1完成") || !strings.Contains(out, "续跑2完成") {
		t.Fatalf("unexpected combined output: %q", out)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenPrompts) != 3 || seenPrompts[0] != "先做主任务" || seenPrompts[1] != "后续任务一" || seenPrompts[2] != "后续任务二" {
		t.Fatalf("expected FIFO followup order, got %v", seenPrompts)
	}
}

func TestQueueManagementAPIsAndPromote(t *testing.T) {
	a := newTestAgent(t)
	var changes atomic.Int32
	a.OnQueueChange = func(q []QueuedInput) {
		changes.Add(1)
	}

	q1, n1 := a.Enqueue(EnqueueRequest{Message: "第一条", Mode: InputModeFollowUp})
	q2, n2 := a.Enqueue(EnqueueRequest{Message: "第二条", Mode: InputModeInject})
	if n1 != 1 || n2 != 2 {
		t.Fatalf("unexpected queue lengths %d, %d", n1, n2)
	}

	if !a.UpdateQueuedInput(q2.ID, "第二条-已修改") {
		t.Fatal("expected UpdateQueuedInput to succeed")
	}
	if !a.PromoteQueuedInput(q2.ID) {
		t.Fatal("expected PromoteQueuedInput to succeed")
	}

	list := a.ListQueuedInputs()
	if len(list) != 2 || list[0].ID != q2.ID || list[0].Mode != InputModeSteer || list[0].Message != "第二条-已修改" {
		t.Fatalf("unexpected queue after promote: %+v", list)
	}

	if !a.RemoveQueuedInput(q1.ID) {
		t.Fatal("expected RemoveQueuedInput to succeed")
	}
	if a.QueuedCount() != 1 {
		t.Fatalf("expected 1 queued item left, got %d", a.QueuedCount())
	}
	if changes.Load() < 4 {
		t.Fatalf("expected OnQueueChange callbacks, got %d", changes.Load())
	}
}

func TestToolConfirmWithContextUnblocksOnInterrupt(t *testing.T) {
	wt := &confirmTool{name: "write_file"}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, wt)
	llm.rounds = []string{
		toolRound(ToolCall{ID: "c1", Function: Function{Name: "write_file", Arguments: "{}"}}),
		"done",
	}

	waiting := make(chan struct{})
	a.OnToolConfirmWithContext = func(ctx context.Context, call ToolCall) (bool, string) {
		close(waiting)
		<-ctx.Done()
		return false, "context cancelled"
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := a.Run(context.Background(), "写文件")
		errCh <- err
	}()

	select {
	case <-waiting:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for OnToolConfirmWithContext")
	}

	if st := a.GetRunStatus(); st.Phase != RunPhaseWaitingConfirm {
		t.Fatalf("expected waiting_confirm phase, got %s", st.Phase)
	}
	if !a.Interrupt("审批期间取消") {
		t.Fatal("expected Interrupt to return true")
	}

	var err error
	select {
	case err = <-errCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for interrupted tool confirm")
	}
	if !IsInterrupted(err) {
		t.Fatalf("expected IsInterrupted(err) to be true, got %v", err)
	}
	if wt.executed.Load() {
		t.Fatal("tool should not execute after interrupt during confirm")
	}
}

func TestRunStateTransitions(t *testing.T) {
	stTool := &confirmTool{name: "list_dir"}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, stTool)

	var phases []RunPhase
	var mu sync.Mutex
	a.OnRunStateChange = func(st RunStatus) {
		mu.Lock()
		phases = append(phases, st.Phase)
		mu.Unlock()
	}

	llm.rounds = []string{
		toolRound(ToolCall{ID: "c1", Function: Function{Name: "list_dir", Arguments: "{}"}}),
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"完成\"}}]}\n\ndata: [DONE]\n\n",
	}

	out, err := a.Run(context.Background(), "列出目录")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out != "完成" {
		t.Fatalf("unexpected output: %q", out)
	}

	mu.Lock()
	defer mu.Unlock()
	hasThinking := false
	hasTooling := false
	for _, p := range phases {
		if p == RunPhaseThinking {
			hasThinking = true
		}
		if p == RunPhaseTooling {
			hasTooling = true
		}
	}
	if !hasThinking || !hasTooling || phases[len(phases)-1] != RunPhaseIdle {
		t.Fatalf("unexpected phase transitions: %v", phases)
	}
}

func TestBeginStepCancelsImmediatelyWhenSteerPending(t *testing.T) {
	ag := NewAgent()
	runCtx, finishRun := ag.beginRun(context.Background())
	defer finishRun()

	if !ag.triggerSteerCancel() {
		t.Fatal("expected triggerSteerCancel to return true during active run")
	}

	stepCtx, finishStep := ag.beginStep(runCtx)
	defer finishStep()

	if !errors.Is(stepCtx.Err(), context.Canceled) {
		t.Fatalf("expected stepCtx to be canceled immediately when steerPending=true, got %v", stepCtx.Err())
	}
}
