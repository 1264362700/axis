// Package agent 提供对外 Model Context Protocol (MCP) 的客户端封装。
// 设计要点：
//  1. 基于 mark3labs/mcp-go SDK（stdio 传输，JSON-RPC），不再手写协议层。
//  2. 握手流程：initialize → SDK 自动发 notifications/initialized → tools/list，
//     拿到服务端工具列表后，每个工具包装成 tool.Tool 注册进主 Agent。
//  3. 超时：初始化 30s；单次工具调用可通过 MCP_CLIENT_TIMEOUT 环境变量覆盖。
//  4. 防递归：MCP 工具只是普通 tool.Tool，不会被当成 SubAgentTool。
//  5. 启动失败只记警告，不阻断 Agent。
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/log"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"

	"agent/tool"
)

const (
	mcpProtocolVersion  = "2024-11-05"
	mcpClientName       = "goagent"
	mcpClientVersion    = "0.1.0"
	mcpInitTimeout      = 30 * time.Second
	mcpDefaultTimeout   = 120 * time.Second
)

// MCPCaller MCP 客户端能力接口，便于测试时注入 mock
type MCPCaller interface {
	Call(ctx context.Context, name string, arguments map[string]interface{}) (string, error)
}

// ---------- MCP client ----------

type MCPTool struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	InputSchema map[string]interface{} `json:"inputSchema"`
}

type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type MCPClient struct {
	conn       *client.Client
	serverInfo *ServerInfo
	tools      []MCPTool

	closeOnce sync.Once
}

var _ MCPCaller = (*MCPClient)(nil)

func newMCPClient(ctx context.Context, command string, args []string) (*MCPClient, error) {
	conn, err := client.NewStdioMCPClient(command, nil, args...)
	if err != nil {
		return nil, fmt.Errorf("start mcp client: %w", err)
	}

	c := &MCPClient{conn: conn}

	// 1. initialize（SDK 内部会自动发 notifications/initialized）
	initResult, err := conn.Initialize(ctx, mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcpProtocolVersion,
			Capabilities:    mcp.ClientCapabilities{},
			ClientInfo: mcp.Implementation{
				Name:    mcpClientName,
				Version: mcpClientVersion,
			},
		},
	})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("initialize: %w", err)
	}
	c.serverInfo = &ServerInfo{
		Name:    initResult.ServerInfo.Name,
		Version: initResult.ServerInfo.Version,
	}
	log.Info("MCP 服务初始化", "server", initResult.ServerInfo.Name, "version", initResult.ServerInfo.Version)

	// 2. tools/list
	listResult, err := conn.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("tools/list: %w", err)
	}
	for _, t := range listResult.Tools {
		params := map[string]interface{}{}
		if schema, err := t.InputSchemaJSON(); err == nil && len(schema) > 0 {
			_ = json.Unmarshal(schema, &params)
		}
		c.tools = append(c.tools, MCPTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: params,
		})
	}
	log.Info("MCP 工具列表", "count", len(listResult.Tools))
	return c, nil
}

// Tools 返回服务端暴露的工具
func (c *MCPClient) Tools() []MCPTool {
	return c.tools
}

// Call 调用服务端工具
func (c *MCPClient) Call(ctx context.Context, name string, arguments map[string]interface{}) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("tool name 不能为空")
	}
	result, err := c.conn.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      name,
			Arguments: arguments,
		},
	})
	if err != nil {
		return "", fmt.Errorf("call tool %s: %w", name, err)
	}
	if result.IsError {
		text := contentText(result.Content)
		return "", fmt.Errorf("mcp tool %s error: %s", name, text)
	}
	return contentText(result.Content), nil
}

// Close 关闭 MCP 连接
func (c *MCPClient) Close() error {
	var err error
	c.closeOnce.Do(func() {
		if c.conn != nil {
			err = c.conn.Close()
		}
	})
	return err
}

// contentText 把 MCP 返回的 content 数组拼成可读文本
func contentText(contents []mcp.Content) string {
	var parts []string
	for _, c := range contents {
		if tc, ok := c.(mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// ---------- Agent integration ----------

// MCPToolWrapper 把一个 MCP 工具包装成本地 tool.Tool，可注册进主 Agent。
type MCPToolWrapper struct {
	client MCPCaller
	name   string
	desc   string
	schema map[string]interface{}
}

var _ tool.Tool = (*MCPToolWrapper)(nil)

func (w *MCPToolWrapper) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        w.name,
		Description: w.desc,
		Parameters:  w.schema,
	}
}

func (w *MCPToolWrapper) Execute(ctx context.Context, argument string) (string, error) {
	var args map[string]interface{}
	if argument != "" {
		if err := json.Unmarshal([]byte(argument), &args); err != nil {
			return "", fmt.Errorf("参数解析失败: %w", err)
		}
	}
	if args == nil {
		args = map[string]interface{}{}
	}
	if to := os.Getenv("MCP_CLIENT_TIMEOUT"); to != "" {
		if d, err := time.ParseDuration(to); err == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, d)
			defer cancel()
		}
	}
	return w.client.Call(ctx, w.name, args)
}

// EnableMCP 启动一个 MCP 服务进程，把它暴露的所有工具注册进主 Agent。
// command 为 MCP 服务的可执行路径（如 npx @modelcontextprotocol/server-filesystem /tmp）。
// 若启动失败，只记警告不阻断 Agent。
func (a *Agent) EnableMCP(command string, args ...string) error {
	if a.registry == nil {
		return fmt.Errorf("Agent 注册中心未初始化")
	}
	ctx, cancel := context.WithTimeout(context.Background(), mcpInitTimeout)
	defer cancel()
	mcpClient, err := newMCPClient(ctx, command, args)
	if err != nil {
		return fmt.Errorf("启动 MCP 客户端: %w", err)
	}
	a.mcpMu.Lock()
	a.mcpClients = append(a.mcpClients, mcpClient)
	a.mcpMu.Unlock()
	for _, t := range mcpClient.Tools() {
		w := &MCPToolWrapper{
			client: mcpClient,
			name:   t.Name,
			desc:   t.Description,
			schema: t.InputSchema,
		}
		if err := a.Register(w); err != nil {
			log.Warn("MCP 工具注册跳过", "tool", t.Name, "err", err)
			continue
		}
		log.Info("MCP 工具已注册", "tool", t.Name)
	}
	log.Info("MCP 接入完成", "server", mcpClient.serverInfo.Name, "tools", len(mcpClient.Tools()))
	return nil
}

// MCPServerConfig 描述 mcp.json 中的单个 MCP Server 条目。
type MCPServerConfig struct {
	Name     string   `json:"name"`
	Command  string   `json:"command"`
	Args     []string `json:"args,omitempty"`
	Disabled bool     `json:"disabled,omitempty"`
}

// LoadMCPConfigs 从 ~/.goagent/mcp.json 与 <workDir>/.goagent/mcp.json 读取多 Server 配置（同名项目级覆盖全局）。
func LoadMCPConfigs(workDir string) []MCPServerConfig {
	byName := make(map[string]MCPServerConfig)
	var order []string
	var paths []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths, filepath.Join(home, ".goagent", "mcp.json"))
	}
	if strings.TrimSpace(workDir) != "" {
		paths = append(paths, filepath.Join(workDir, ".goagent", "mcp.json"))
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var cfg struct {
			Servers []MCPServerConfig `json:"servers"`
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			log.Warn("解析 mcp.json 失败，已跳过", "path", p, "err", err)
			continue
		}
		for _, srv := range cfg.Servers {
			key := strings.TrimSpace(srv.Name)
			if key == "" {
				key = strings.TrimSpace(srv.Command)
			}
			if key == "" {
				continue
			}
			if _, exists := byName[key]; !exists {
				order = append(order, key)
			}
			byName[key] = srv
		}
	}
	out := make([]MCPServerConfig, 0, len(order))
	for _, k := range order {
		if !byName[k].Disabled && strings.TrimSpace(byName[k].Command) != "" {
			out = append(out, byName[k])
		}
	}
	return out
}

// EnableMCPServers 批量接入多个已启用的 MCP Server，返回成功挂载数。
func (a *Agent) EnableMCPServers(configs []MCPServerConfig) int {
	connected := 0
	for _, cfg := range configs {
		if cfg.Disabled || strings.TrimSpace(cfg.Command) == "" {
			continue
		}
		if err := a.EnableMCP(cfg.Command, cfg.Args...); err != nil {
			log.Warn("MCP Server 接入失败，已跳过", "name", cfg.Name, "command", cfg.Command, "err", err)
			continue
		}
		connected++
	}
	return connected
}

// Close 优雅关闭所有已挂载的外部资源（如 MCP 服务子进程与后台任务），可安全重复调用。
func (a *Agent) Close() error {
	if a == nil {
		return nil
	}
	if a.Tasks != nil {
		a.Tasks.KillAll()
	}
	a.mcpMu.Lock()
	clients := a.mcpClients
	a.mcpClients = nil
	a.mcpMu.Unlock()

	var errs []error
	for _, c := range clients {
		if c != nil {
			if err := c.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
