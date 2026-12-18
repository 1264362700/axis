package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---------- Mock MCP server (stdio JSON-RPC) ----------

// startMockMCPServer 启动一个 stdio JSON-RPC mock MCP 服务器。
// toolsResp / callResp 为直接透传给客户端的 JSON 字符串。
// 返回的 *exec.Cmd 已经 Start；调用方需自行清理进程。
func startMockMCPServer(t *testing.T, toolsResp, callResp string) (*exec.Cmd, *bufio.Writer, *bufio.Reader) {
	t.Helper()
	cmd := exec.Command("go", "run", "testdata/mock_mcp_server/main.go", toolsResp, callResp)
	cmd.Env = append(os.Environ(), "MOCK_MODE=1")
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start mock mcp server: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	return cmd, bufio.NewWriter(stdinPipe), bufio.NewReader(stdoutPipe)
}

// sendJSONRPC 向 stdio 服务器发一条 JSON-RPC 消息并读取一行响应
func sendJSONRPC(stdin *bufio.Writer, stdout *bufio.Reader, method string, params map[string]interface{}, id int) ([]byte, error) {
	req := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		req["params"] = params
	}
	b, _ := json.Marshal(req)
	if _, err := stdin.WriteString(string(b) + "\n"); err != nil {
		return nil, err
	}
	if err := stdin.Flush(); err != nil {
		return nil, err
	}
	line, err := stdout.ReadString('\n')
	if err != nil {
		return nil, err
	}
	return []byte(strings.TrimSpace(line)), nil
}

func tryHandshake(stdin *bufio.Writer, stdout *bufio.Reader) ([]map[string]interface{}, string, error) {
	resp, err := sendJSONRPC(stdin, stdout, "initialize", map[string]interface{}{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]interface{}{},
		"clientInfo":      map[string]interface{}{"name": "test", "version": "0.1"},
	}, 1)
	if err != nil {
		return nil, string(resp), err
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(resp, &parsed); err != nil {
		return nil, string(resp), err
	}
	if parsed["result"] == nil {
		return nil, string(resp), fmt.Errorf("initialize result missing, resp: %s", string(resp))
	}

	resp, err = sendJSONRPC(stdin, stdout, "tools/list", nil, 2)
	if err != nil {
		return nil, string(resp), err
	}
	var listResp struct {
		Result struct {
			Tools []map[string]interface{} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(resp, &listResp); err != nil {
		return nil, string(resp), err
	}
	return listResp.Result.Tools, string(resp), nil
}

// handshakeMCP 完成 initialize + tools/list，返回 tools 列表。带重试，等待 mock 服务器就绪。
func handshakeMCP(t *testing.T, stdin *bufio.Writer, stdout *bufio.Reader) []map[string]interface{} {
	t.Helper()
	var tools []map[string]interface{}
	var lastErr error
	var lastRaw string
	for i := 0; i < 30; i++ {
		tools, lastRaw, lastErr = tryHandshake(stdin, stdout)
		if lastErr == nil && len(tools) > 0 {
			return tools
		}
		t.Logf("handshake attempt %d: tools=%v raw=%s err=%v", i, tools, lastRaw, lastErr)
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("handshake failed after retries, last err: %v, tools: %v, lastRaw: %s", lastErr, tools, lastRaw)
	return nil
}

// ---------- Tests ----------

func TestMCPClientInitAndListTools(t *testing.T) {
	toolsResp := `{"tools":[{"name":"echo","description":"回显文本","inputSchema":{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}}]}`
	callResp := `{"content":[{"type":"text","text":"hello world"}]}`
	_, stdin, stdout := startMockMCPServer(t, toolsResp, callResp)
	time.Sleep(500 * time.Millisecond)

	tools := handshakeMCP(t, stdin, stdout)
	if len(tools) != 1 || tools[0]["name"] != "echo" {
		t.Fatalf("expected echo tool, got %d tools", len(tools))
	}

	resp, err := sendJSONRPC(stdin, stdout, "tools/call", map[string]interface{}{
		"name":      "echo",
		"arguments": map[string]interface{}{"text": "hi"},
	}, 3)
	if err != nil {
		t.Fatalf("tools/call: %v", err)
	}
	if !strings.Contains(string(resp), "hello world") {
		t.Fatalf("expected hello world, got: %s", string(resp))
	}
}

func TestMCPToolWrapperExecute(t *testing.T) {
	toolsResp := `{"tools":[{"name":"add","description":"求和","inputSchema":{"type":"object","properties":{"a":{"type":"number"},"b":{"type":"number"}}}}]}`
	callResp := `{"content":[{"type":"text","text":"42"}]}`
	_, stdin, stdout := startMockMCPServer(t, toolsResp, callResp)
	time.Sleep(500 * time.Millisecond)

	handshakeMCP(t, stdin, stdout)

	w := &MCPToolWrapper{client: &mockMCPCaller{resp: "42"}, name: "add", desc: "求和"}
	if got := w.Definition().Name; got != "add" {
		t.Fatalf("expected name add, got %s", got)
	}
	out, err := w.Execute(context.Background(), `{"a": 1, "b": 2}`)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if out != "42" {
		t.Fatalf("expected 42, got %s", out)
	}
}

func TestMCPToolWrapperEmptyArgs(t *testing.T) {
	w := &MCPToolWrapper{client: &mockMCPCaller{resp: "pong"}, name: "ping"}
	out, err := w.Execute(context.Background(), "")
	if err != nil {
		t.Fatalf("execute empty args: %v", err)
	}
	if out != "pong" {
		t.Fatalf("expected pong, got %s", out)
	}
}

func TestMCPClientCallTimeout(t *testing.T) {
	// 服务器不响应，验证 MCPToolWrapper 的超时控制
	t.Setenv("MCP_CLIENT_TIMEOUT", "200ms")
	w := &MCPToolWrapper{
		client: &blockingMCPCaller{},
		name:   "slow",
	}
	start := time.Now()
	_, err := w.Execute(context.Background(), `{"x": 1}`)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("expected context deadline exceeded, got: %v", err)
	}
	if elapsed < 150*time.Millisecond {
		t.Fatalf("expected timeout to fire, elapsed %v", elapsed)
	}
}

// blockingMCPCaller 一个永远不响应的 MCPCaller，用于验证超时
type blockingMCPCaller struct{}

func (b *blockingMCPCaller) Call(ctx context.Context, name string, arguments map[string]interface{}) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

// mockMCPCaller 测试用的 MCPCaller 伪实现
type mockMCPCaller struct {
	resp string
	err  error
}

func (m *mockMCPCaller) Call(ctx context.Context, name string, arguments map[string]interface{}) (string, error) {
	if m.err != nil {
		return "", m.err
	}
	return m.resp, nil
}

func TestLoadMCPConfigs(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, ".goagent")
	if err := os.MkdirAll(cfgDir, 0755); err != nil {
		t.Fatal(err)
	}
	raw := `{
  "servers": [
    {"name": "gopls", "command": "gopls", "args": ["mcp"]},
    {"name": "disabled-srv", "command": "echo", "disabled": true}
  ]
}`
	if err := os.WriteFile(filepath.Join(cfgDir, "mcp.json"), []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	cfgs := LoadMCPConfigs(dir)
	if len(cfgs) != 1 || cfgs[0].Name != "gopls" {
		t.Fatalf("expected only enabled gopls server, got: %+v", cfgs)
	}
}
