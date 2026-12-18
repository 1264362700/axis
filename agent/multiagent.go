// Package 级说明：本文件实现多智能体协同（Multi-Agent）。
// 设计：主从派发模式（Orchestrator-Workers）。
//  1. 主 Agent（编排者）负责理解任务、拆解、汇总；
//  2. 每个 SubAgent 以"工具"形式注册进主 Agent（SubAgentTool），
//     主模型通过 Function Calling 决定派发给谁、派发什么子任务；
//  3. 主 Agent 的 ReAct 循环天然支持多工具并发（sync.WaitGroup），
//     因此多个 SubAgent 会被并行执行；
//  4. 防递归与权限隔离：子 Agent 绝不继承 SubAgentTool，且按角色分配最小工具集，
//     并继承父 Agent 的人工确认、事件回调与指标收集器。
package agent

import (
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/log"
)

const (
	subAgentTaskTimeout = 180 * time.Second // 单个子任务超时
	subAgentMaxStep     = 0                 // 子 Agent 默认不限步数（由任务超时与 Doom Loop 熔断兜底）
)

// SubAgentTool 把一个子 Agent 包装成工具。
// Execute 时用父 Agent 的配置（模型/密钥/安全钩子）起一个独立子 Agent 跑完整 ReAct 循环。
type SubAgentTool struct {
	Name         string   // 工具名，如 "researcher"
	RoleDesc     string   // 工具描述，告诉主模型什么时候派发
	SystemPrompt string   // 子 Agent 的 system 人设
	AllowedTools []string // 允许使用的工具白名单；为空时继承全部普通工具
	parent       *Agent   // 父 Agent，用于继承配置与插件
}

// 确保实现 tool.Tool 接口
var _ tool.Tool = (*SubAgentTool)(nil)

func (s *SubAgentTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        s.Name,
		Description: s.RoleDesc,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task": map[string]any{
					"type":        "string",
					"description": "派发给该专家的完整子任务描述，要自包含（对方看不到主对话），说清目标、约束和期望输出格式",
				},
				"async": map[string]any{
					"type":        "boolean",
					"description": "是否异步后台执行。为 true 时立即返回 subagent_id，完成后通过事件总线/消息队列唤醒主 Agent",
				},
				"workspace": map[string]any{
					"type":        "string",
					"enum":        []string{"inherit", "worktree"},
					"description": "工作区模式：inherit 共享父工作区（默认），worktree 分配独立 git worktree 隔离分支",
				},
			},
			"required": []string{"task"},
		},
	}
}

func (s *SubAgentTool) Execute(ctx context.Context, argument string) (string, error) {
	var args struct {
		Task      string `json:"task"`
		Async     bool   `json:"async"`
		Workspace string `json:"workspace"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if strings.TrimSpace(args.Task) == "" {
		return "", fmt.Errorf("task 不能为空")
	}

	child, err := s.parent.newChildAgentWithConfig(s.SystemPrompt, s.AllowedTools)
	if err != nil {
		return "", fmt.Errorf("创建子 Agent 失败: %w", err)
	}

	var wt *WorktreeSession
	if strings.EqualFold(strings.TrimSpace(args.Workspace), "worktree") {
		wt, err = CreateWorktree(ctx, s.parent.WorkDir, s.Name)
		if err != nil {
			return "", fmt.Errorf("创建隔离 worktree 失败: %w", err)
		}
		child.WorkDir = wt.Path
	}

	runChild := func(runCtx context.Context) (string, error) {
		answer, runErr := child.Run(runCtx, args.Task)
		if wt != nil {
			diffSummary, _ := WorktreeDiff(context.Background(), wt.Path)
			if runErr == nil && diffSummary != "" {
				answer = fmt.Sprintf("%s\n\n[Worktree 分支: %s | 路径: %s]\n变更摘要:\n%s", answer, wt.Branch, wt.Path, diffSummary)
			}
		}
		return answer, runErr
	}

	if args.Async {
		id := fmt.Sprintf("sub-%s-%d", s.Name, subAgentSeq.Add(1))
		s.parent.setSubAgentResult(id, SubAgentRunResult{
			ID:        id,
			Agent:     s.Name,
			Status:    "running",
			StartedAt: time.Now(),
		})
		s.parent.emitEvent(EventSubAgent, map[string]interface{}{
			"id": id, "agent": s.Name, "status": "running",
		})
		go func() {
			subCtx, cancel := context.WithTimeout(context.Background(), subAgentTaskTimeout)
			defer cancel()
			answer, runErr := runChild(subCtx)
			res := SubAgentRunResult{
				ID:      id,
				Agent:   s.Name,
				EndedAt: time.Now(),
			}
			if runErr != nil {
				res.Status = "failed"
				res.Error = runErr.Error()
			} else {
				res.Status = "completed"
				res.Output = answer
			}
			s.parent.setSubAgentResult(id, res)
			s.parent.emitEvent(EventSubAgent, res)
			if st := s.parent.GetRunStatus(); st.Phase != "" && st.Phase != RunPhaseIdle {
				_, _ = s.parent.Enqueue(EnqueueRequest{
					Message: fmt.Sprintf("[异步子智能体完成] %s (%s) 状态=%s\n%s", s.Name, id, res.Status, truncate(answer+res.Error, 1000)),
					Mode:    InputModeInject,
				})
			}
		}()
		b, _ := json.Marshal(map[string]interface{}{
			"subagent_id": id,
			"agent":       s.Name,
			"status":      "running",
		})
		return string(b), nil
	}

	log.Info("多智能体派发", "agent", s.Name, "task", truncate(args.Task, 80))

	subCtx, cancel := context.WithTimeout(ctx, subAgentTaskTimeout)
	defer cancel()

	answer, err := runChild(subCtx)
	if err != nil {
		if IsInterrupted(err) {
			return "", err
		}
		log.Error("子 Agent 执行失败", "agent", s.Name, "err", err)
		return "", fmt.Errorf("子智能体 %s 执行失败: %w", s.Name, err)
	}
	log.Info("子 Agent 完成", "agent", s.Name, "answer_len", len(answer))
	return fmt.Sprintf("【%s 的回答】\n%s", s.Name, answer), nil
}

var subAgentSeq atomic.Int64

// SubAgentRunResult 记录异步子智能体的执行状态与结果。
type SubAgentRunResult struct {
	ID        string    `json:"id"`
	Agent     string    `json:"agent"`
	Status    string    `json:"status"`
	Output    string    `json:"output,omitempty"`
	Error     string    `json:"error,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
	EndedAt   time.Time `json:"ended_at,omitempty"`
}

func (a *Agent) setSubAgentResult(id string, res SubAgentRunResult) {
	a.subAgentsMu.Lock()
	if a.subAgents == nil {
		a.subAgents = make(map[string]SubAgentRunResult)
	}
	a.subAgents[id] = res
	a.subAgentsMu.Unlock()
}

// GetSubAgentResult 查询异步子智能体结果。
func (a *Agent) GetSubAgentResult(id string) (SubAgentRunResult, bool) {
	a.subAgentsMu.RLock()
	defer a.subAgentsMu.RUnlock()
	if a.subAgents == nil {
		return SubAgentRunResult{}, false
	}
	res, ok := a.subAgents[id]
	return res, ok
}

// newChildAgent 从父 Agent 派生一个默认子 Agent（保留向后兼容）。
func (a *Agent) newChildAgent() (*Agent, error) {
	return a.newChildAgentWithConfig("", nil)
}

// newChildAgentWithConfig 从父 Agent 派生一个带人设与最小权限工具集的子 Agent：
// 继承模型配置、人工确认钩子、事件回调与指标收集器；
// 不继承 SubAgentTool（防递归）、不继承记忆与 RAG（子会话即用即弃）。
func (a *Agent) newChildAgentWithConfig(systemPrompt string, allowedTools []string) (*Agent, error) {
	if systemPrompt == "" {
		systemPrompt = "你是一个专业的任务执行助手，请根据要求完成子任务。"
	}
	var allowSet map[string]bool
	if len(allowedTools) > 0 {
		allowSet = make(map[string]bool, len(allowedTools))
		for _, name := range allowedTools {
			allowSet[name] = true
		}
	}
	if a.Skills != nil && a.Skills.Count() > 0 && (allowSet == nil || allowSet["load_skill"]) {
		if indexBlock := a.Skills.FormatL1Index(); indexBlock != "" && !strings.Contains(systemPrompt, skillL1Marker) {
			systemPrompt = strings.TrimRight(systemPrompt, "\n") + "\n\n" + indexBlock
		}
	}

	allowedCopy := a.GetSessionAllowed()
	sessionAllowMap := make(map[string]bool, len(allowedCopy))
	for _, k := range allowedCopy {
		sessionAllowMap[k] = true
	}

	childMaxStep := a.SubAgentMaxStep
	if childMaxStep <= 0 {
		childMaxStep = subAgentMaxStep
	}

	child := &Agent{
		SystemPrompt:             systemPrompt,
		Model:                    a.Model,
		BaseUrl:                  a.BaseUrl,
		ApiKey:                   a.ApiKey,
		MaxStep:                  childMaxStep,
		AdaptiveSteps:            a.AdaptiveSteps,
		StepExtendSize:           a.StepExtendSize,
		MaxHistory:               a.MaxHistory,
		MaxContextTokens:         a.MaxContextTokens,
		Profile:                  a.Profile,
		WorkDir:                  a.WorkDir,
		AuditLogPath:             a.AuditLogPath,
		EnableFileMentions:       a.EnableFileMentions,
		ToolTimeout:              a.ToolTimeout,
		ToolMaxRetries:           a.ToolMaxRetries,
		PermissionMode:           a.GetPermissionMode(),
		sessionAllowed:           sessionAllowMap,
		Messages: []Message{
			{
				Role:    "system",
				Message: systemPrompt,
			},
		},
		Client:                   a.Client,
		registry:                 tool.NewToolRegistry(),
		Metrics:                  a.Metrics,
		OnToolConfirm:            a.OnToolConfirm,
		OnToolConfirmWithContext: a.OnToolConfirmWithContext,
		OnToolEvent:              a.OnToolEvent,
		Events:                   a.Events,
		riskyTools:               a.riskyTools,
	}

	// 只复制允许的普通插件（绝不复制 SubAgentTool 防递归）
	for name, t := range a.registry.GetAllTools() {
		if _, isSub := t.(*SubAgentTool); isSub {
			continue
		}
		if allowSet != nil && !allowSet[name] {
			continue
		}
		if err := child.registry.Register(t); err != nil {
			return nil, err
		}
	}
	return child, nil
}

// 默认专家团：研究员 + 程序员 + 审稿人（按角色做最小权限工具隔离）
var defaultTeamRoles = []SubAgentTool{
	{
		Name:     "researcher",
		RoleDesc: "信息调研专家。需要查资料、对比方案、收集事实依据时派发给它。它可以调用搜索、网页/接口抓取、文件读取与知识库检索工具。",
		SystemPrompt: "你是一名严谨的信息调研专家。你的任务是收集和整理信息，给出有依据的结论。" +
			"积极使用可用的工具查询资料；区分事实与推测；最后输出结构化的调研结论。",
		AllowedTools: []string{"search", "http_get", "http_request", "Time", "list_dir", "read_file", "file_info", "grep_search", "find_files", "git_inspect", "sys_inspect", "search_knowledge", "load_skill"},
	},
	{
		Name:     "coder",
		RoleDesc: "编程执行专家。需要写代码、修改文件、执行命令、跑测试、验证技术方案时派发给它。它可以读写工作区文件并执行受控开发命令。",
		SystemPrompt: "你是一名务实的编程专家。给出可运行的代码和验证结果，而不是空谈。" +
			"需要时用 run_command 执行命令验证、用 read_file/list_dir/write_file/edit_file 操作文件。输出包含关键代码与验证结论。",
		AllowedTools: []string{"list_dir", "read_file", "file_info", "grep_search", "find_files", "git_inspect", "sys_inspect", "clipboard", "write_file", "edit_file", "multi_edit", "move_file", "copy_file", "mkdir", "run_command", "http_request", "Time", "search_knowledge", "load_skill", "run_skill_script"},
	},
	{
		Name:     "reviewer",
		RoleDesc: "质量审稿专家。需要对方案、代码、结论做只读审查挑错、评估风险时派发给它。它在收到材料后给出审查意见与改进建议。",
		SystemPrompt: "你是一名挑剔但建设性的审稿专家。逐条指出问题：正确性、边界情况、安全性、可维护性。" +
			"每个问题给出严重程度（高/中/低）和具体修改建议；没有问题也要说明验证过哪些方面。",
		AllowedTools: []string{"list_dir", "read_file", "file_info", "grep_search", "find_files", "git_inspect", "search_knowledge", "load_skill"},
	},
}

// EnableMultiAgent 启用多智能体模式：把默认专家团注册进主 Agent。
// 注册后主模型即可通过 Function Calling 派发子任务，多个派发会并行执行。
func (a *Agent) EnableMultiAgent() error {
	if a.registry == nil {
		return fmt.Errorf("Agent 未初始化")
	}
	for i := range defaultTeamRoles {
		role := defaultTeamRoles[i]
		role.parent = a
		if err := a.Register(&role); err != nil {
			// 重复启用时幂等处理
			if strings.Contains(err.Error(), "重复注册") || strings.Contains(err.Error(), "exists") {
				continue
			}
			return fmt.Errorf("注册专家 %s 失败: %w", role.Name, err)
		}
	}
	if _, err := a.registry.GetTool("run_pipeline"); err != nil {
		if err := a.Register(&RunPipelineTool{parent: a}); err != nil {
			return fmt.Errorf("注册流水线工具失败: %w", err)
		}
	}
	log.Info("多智能体模式已启用", "agents", "researcher/coder/reviewer+run_pipeline")
	return nil
}
