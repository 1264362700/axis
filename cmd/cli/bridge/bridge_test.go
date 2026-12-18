package bridge

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent/agent"
)

func TestParseAskAnswer(t *testing.T) {
	qSingle := agent.UserQuestion{
		Question: "选择框架",
		Options:  []string{"Gin", "Echo", "Stdlib"},
	}
	if got := ParseAskAnswer("", qSingle); got != "Gin" {
		t.Fatalf("empty input should pick first option, got %q", got)
	}
	if got := ParseAskAnswer("2\n", qSingle); got != "Echo" {
		t.Fatalf("expected Echo, got %q", got)
	}
	if got := ParseAskAnswer("Chi", qSingle); got != "Chi" {
		t.Fatalf("expected custom answer, got %q", got)
	}

	qMulti := agent.UserQuestion{
		Question:    "选择特性",
		Options:     []string{"TLS", "Metrics", "Trace"},
		MultiSelect: true,
	}
	if got := ParseAskAnswer("1, 3，1 Logging", qMulti); got != "TLS、Trace、Logging" {
		t.Fatalf("unexpected multi-select result: %q", got)
	}
}

func TestInteractiveHooksConfirmAskPlan(t *testing.T) {
	ag := agent.NewAgent()
	ag.WorkDir = t.TempDir()
	_ = ag.SetPermissionMode(agent.PermissionAsk)

	var out bytes.Buffer
	in := strings.NewReader("a\ny\n2\ny\n需要补充单元测试\n")
	b := NewWithIO(ag, "test", in, &out)
	b.Plain = true
	b.MountInteractiveHooks()

	// 1. L1 记住此类操作
	ok, reason := ag.OnToolConfirmWithContext(context.Background(), agent.ToolCall{
		Function: agent.Function{Name: "write_file", Arguments: `{"path":"a.go","content":"x"}`},
	})
	if !ok || reason != "" {
		t.Fatalf("expected L1 always-allow to approve, got ok=%v reason=%q", ok, reason)
	}
	if len(ag.GetSessionAllowed()) == 0 {
		t.Fatal("expected session allowlist to record L1 scope")
	}

	// 2. L2 允许一次
	ok2, _ := ag.OnToolConfirmWithContext(context.Background(), agent.ToolCall{
		Function: agent.Function{Name: "delete_file", Arguments: `{"path":"a.go"}`},
	})
	if !ok2 {
		t.Fatal("expected L2 single approval to succeed")
	}

	// 3. AskUser
	resp, err := ag.OnAskUserWithContext(context.Background(), agent.AskUserRequest{
		Questions: []agent.UserQuestion{{Question: "选哪个", Options: []string{"A", "B"}}},
	})
	if err != nil || resp.Answers["选哪个"] != "B" {
		t.Fatalf("unexpected ask response: resp=%+v err=%v", resp, err)
	}

	// 4. PlanApproval 批准与自定义意见打回
	pOK, _ := ag.OnPlanApprovalWithContext(context.Background(), "step 1")
	if !pOK {
		t.Fatal("expected plan approval")
	}
	pReject, fb := ag.OnPlanApprovalWithContext(context.Background(), "step 1")
	if pReject || fb != "需要补充单元测试" {
		t.Fatalf("expected plan rejection with feedback, got ok=%v fb=%q", pReject, fb)
	}
}

func TestSendMessageNoDuplicatePrint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"你好\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"世界\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ag := agent.NewAgent()
	ag.BaseUrl = srv.URL
	ag.ApiKey = "sk-test"
	ag.Model = "test-model"

	var out bytes.Buffer
	b := NewWithIO(ag, "test", strings.NewReader(""), &out)
	b.Plain = true
	if err := b.SendMessage(context.Background(), "hi"); err != nil {
		t.Fatalf("SendMessage failed: %v", err)
	}
	if cnt := strings.Count(out.String(), "你好世界"); cnt != 1 {
		t.Fatalf("expected reply printed exactly once, got %d in %q", cnt, out.String())
	}
}

func TestSessionDryRunModelAndPlanCommands(t *testing.T) {
	ag := agent.NewAgent()
	ag.WorkDir = t.TempDir()
	_ = ag.EnableMemorySupport(t.TempDir())
	_ = ag.AddModel(agent.ModelEndpoint{Model: "m1"})
	_ = ag.AddModel(agent.ModelEndpoint{Model: "m2"})

	var out bytes.Buffer
	b := NewWithIO(ag, "test", strings.NewReader(""), &out)
	b.Plain = true

	// Session
	b.handleCommand(context.Background(), "/session new demo")
	firstID := ag.CurrentSessionID()
	b.handleCommand(context.Background(), "/session new second")
	if ag.CurrentSessionID() == firstID {
		t.Fatal("expected /session new to switch to new session")
	}
	b.handleCommand(context.Background(), "/session switch "+firstID)
	if ag.CurrentSessionID() != firstID {
		t.Fatalf("expected switched back to %s, got %s", firstID, ag.CurrentSessionID())
	}

	// Model
	b.handleCommand(context.Background(), "/model use m2")
	if ag.Model != "m2" {
		t.Fatalf("expected model m2, got %s", ag.Model)
	}

	// DryRun
	b.handleCommand(context.Background(), "/dryrun set on")
	if !ag.IsDryRun() {
		t.Fatal("expected dryrun enabled")
	}
	ag.DryRun.Stage(agent.ToolCall{Function: agent.Function{Name: "write_file", Arguments: `{"path":"x.txt"}`}}, agent.PolicyDecision{Tier: agent.RiskL1Elevated})
	b.handleCommand(context.Background(), "/dryrun list")
	if !strings.Contains(out.String(), "write_file") {
		t.Fatalf("expected staged write_file in output, got %q", out.String())
	}
	b.handleCommand(context.Background(), "/dryrun discard")
	if len(ag.ListStaged()) != 0 {
		t.Fatal("expected staged actions discarded")
	}

	// Plan
	b.handleCommand(context.Background(), "/plan on")
	if ag.GetRunMode() != agent.ModePlan {
		t.Fatalf("expected ModePlan, got %s", ag.GetRunMode())
	}
	b.handleCommand(context.Background(), "/plan off")
	if ag.GetRunMode() != agent.ModeExecute {
		t.Fatalf("expected ModeExecute, got %s", ag.GetRunMode())
	}
}

func TestStartHTTPServerUsesUnifiedServer(t *testing.T) {
	ag := agent.NewAgent()
	ag.Model = "test-model"
	_ = ag.EnableMemorySupport(t.TempDir())

	var out bytes.Buffer
	b := NewWithIO(ag, "test", strings.NewReader(""), &out)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	addr, err := b.StartHTTPServer(ctx, 0)
	if err != nil {
		t.Fatalf("StartHTTPServer failed: %v", err)
	}
	for _, path := range []string{"/api/meta", "/api/tools"} {
		resp, err := http.Get("http://" + addr + path)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s returned %d", path, resp.StatusCode)
		}
	}
}

func TestExtendedCLICommandsParity(t *testing.T) {
	dir := t.TempDir()
	ag := agent.NewAgent()
	ag.WorkDir = dir
	ag.AuditLogPath = filepath.Join(dir, "audit.jsonl")
	_ = ag.EnableMemorySupport(dir)
	ag.EnableExperiences(filepath.Join(dir, "exp.json"), dir)
	ag.ToolCache = agent.NewToolCache(0, 0)
	ag.Tasks = agent.NewTaskManager(nil)
	ag.UndoLastFileChange = func() (string, error) { return "已撤销 last.txt", nil }

	var out bytes.Buffer
	b := NewWithIO(ag, "test", strings.NewReader(""), &out)
	b.Plain = true
	ctx := context.Background()

	// /mode
	b.handleCommand(ctx, "/mode fast")
	if ag.GetPermissionMode() != agent.PermissionFast {
		t.Fatalf("expected fast mode, got %s", ag.GetPermissionMode())
	}

	// /session rename
	curID := ag.CurrentSessionID()
	b.handleCommand(ctx, "/session rename "+curID+" 联调测试会话")
	if se, ok := ag.MemoryStore.Get(curID); !ok || se.Title != "联调测试会话" {
		t.Fatalf("expected renamed session title, got ok=%v se=%+v", ok, se)
	}

	// /lessons add / list / del
	b.handleCommand(ctx, "/lessons add 必须先跑单测")
	items := ag.ExperienceStore.List("")
	if len(items) != 1 {
		t.Fatalf("expected 1 lesson, got %d", len(items))
	}
	b.handleCommand(ctx, "/lessons del "+items[0].ID)
	if len(ag.ExperienceStore.List("")) != 0 {
		t.Fatal("expected lesson deleted")
	}

	// /cache & /cache clear
	ag.ToolCache.Set("read_file", `{"path":"a"}`, "ok")
	b.handleCommand(ctx, "/cache")
	b.handleCommand(ctx, "/cache clear")
	if ag.ToolCache.Stats().Entries != 0 {
		t.Fatal("expected tool cache cleared")
	}

	// /undo
	b.handleCommand(ctx, "/undo")
	if !strings.Contains(out.String(), "已撤销 last.txt") {
		t.Fatalf("expected undo output, got %q", out.String())
	}

	// /steps & /audit & /prompt & /tasks & /rag
	ag.RecordAudit("read_file", agent.RiskL0Safe, "allowed", "ok", `{}`)
	b.handleCommand(ctx, "/steps")
	if !strings.Contains(out.String(), "当前暂无任务步骤清单") {
		t.Fatalf("expected empty steps hint, got %q", out.String())
	}
	b.handleCommand(ctx, "/audit 5")
	b.handleCommand(ctx, "/prompt set 自定义提示")
	if ag.SystemPrompt != "自定义提示" {
		t.Fatalf("expected updated SystemPrompt, got %q", ag.SystemPrompt)
	}
	b.handleCommand(ctx, "/tasks")
	b.handleCommand(ctx, "/rag")

	// /queue add / list / clear
	b.handleCommand(ctx, "/queue add 顺便检查一下")
	if ag.QueuedCount() != 1 {
		t.Fatalf("expected 1 queued input, got %d", ag.QueuedCount())
	}
	b.handleCommand(ctx, "/queue clear")
	if ag.QueuedCount() != 0 {
		t.Fatal("expected queue cleared")
	}

	// /attach + SendMessage 消费附件
	imgPath := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(imgPath, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	b.handleCommand(ctx, "/attach sample.txt")
	if len(b.pendingAttachments) != 1 || b.pendingAttachments[0].Name != "sample.txt" {
		t.Fatalf("expected 1 pending attachment, got %+v", b.pendingAttachments)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"收到附件\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	ag.BaseUrl, ag.ApiKey, ag.Model = srv.URL, "sk-test", "test-model"
	if err := b.SendMessage(ctx, "看下这个文件"); err != nil {
		t.Fatalf("SendMessage with attachment failed: %v", err)
	}
	if len(b.pendingAttachments) != 0 {
		t.Fatalf("expected pendingAttachments cleared after send, got %d", len(b.pendingAttachments))
	}
}
