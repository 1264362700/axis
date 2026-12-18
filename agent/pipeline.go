package agent

import (
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	maxPipelineNodeOutputBytes = 6000
	maxPipelineReworkCap       = 2
)

// PipelineNode 定义 DAG 质检流水线中的单个专家节点。
type PipelineNode struct {
	ID        string   `json:"id"`
	Role      string   `json:"role"`                 // researcher | coder | reviewer（需为已注册的 SubAgentTool）
	Task      string   `json:"task"`                 // 支持 {{dep_id}} 占位符引用上游节点输出
	DependsOn []string `json:"depends_on,omitempty"` // 上游节点 ID 列表
	ReviewBy  string   `json:"review_by,omitempty"`  // 可选审稿专家角色（如 "reviewer"），不通过则自动带意见返工
	MaxRework int      `json:"max_rework,omitempty"` // 最大返工轮次（上限 2）
}

// PipelineNodeResult 记录流水线单个节点的执行、审稿与返工结果。
type PipelineNodeResult struct {
	ID           string `json:"id"`
	Role         string `json:"role"`
	Output       string `json:"output,omitempty"`
	ReviewOutput string `json:"review_output,omitempty"`
	ReworkRounds int    `json:"rework_rounds"`
	Status       string `json:"status"` // ok | failed
	DurationMs   int64  `json:"duration_ms"`
	Error        string `json:"error,omitempty"`
}

// PipelineResult 汇总整条 DAG 流水线的执行结果。
type PipelineResult struct {
	Nodes           []PipelineNodeResult `json:"nodes"`
	TotalDurationMs int64                `json:"total_duration_ms"`
	AllPassed       bool                 `json:"all_passed"`
}

func validatePipelineDAG(nodes []PipelineNode) error {
	if len(nodes) == 0 {
		return fmt.Errorf("流水线 nodes 不能为空")
	}
	byID := make(map[string]PipelineNode, len(nodes))
	inDegree := make(map[string]int, len(nodes))
	adj := make(map[string][]string, len(nodes))

	for _, n := range nodes {
		id := strings.TrimSpace(n.ID)
		if id == "" {
			return fmt.Errorf("节点 id 不能为空")
		}
		if _, dup := byID[id]; dup {
			return fmt.Errorf("存在重复节点 id: %s", id)
		}
		if strings.TrimSpace(n.Role) == "" {
			return fmt.Errorf("节点 %s 的 role 不能为空", id)
		}
		if strings.TrimSpace(n.Task) == "" {
			return fmt.Errorf("节点 %s 的 task 不能为空", id)
		}
		byID[id] = n
		inDegree[id] = 0
	}

	for _, n := range nodes {
		for _, dep := range n.DependsOn {
			if _, ok := byID[dep]; !ok {
				return fmt.Errorf("节点 %s 依赖了不存在的节点 %s", n.ID, dep)
			}
			if dep == n.ID {
				return fmt.Errorf("检测到循环依赖: 节点 %s 自依赖", n.ID)
			}
			adj[dep] = append(adj[dep], n.ID)
			inDegree[n.ID]++
		}
	}

	var queue []string
	for _, n := range nodes {
		if inDegree[n.ID] == 0 {
			queue = append(queue, n.ID)
		}
	}
	visited := 0
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		visited++
		for _, next := range adj[cur] {
			inDegree[next]--
			if inDegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	if visited != len(nodes) {
		return fmt.Errorf("检测到循环依赖：请确保流水线为有向无环图 (DAG)")
	}
	return nil
}

func renderPipelineTask(tpl string, outputs map[string]string) string {
	out := tpl
	for id, val := range outputs {
		placeholder := "{{" + id + "}}"
		if strings.Contains(out, placeholder) {
			out = strings.ReplaceAll(out, placeholder, truncLong(val, maxPipelineNodeOutputBytes))
		}
	}
	return out
}

func reviewPassed(text string) bool {
	up := strings.ToUpper(text)
	if strings.Contains(up, "[REJECT]") || strings.Contains(up, "[FAIL]") {
		return false
	}
	if strings.Contains(up, "[PASS]") {
		return true
	}
	if strings.Contains(text, "不通过") || strings.Contains(text, "打回") {
		return false
	}
	return true
}

func (a *Agent) getSubAgentTool(role string) (*SubAgentTool, error) {
	t, err := a.registry.GetTool(strings.TrimSpace(role))
	if err != nil {
		return nil, fmt.Errorf("未找到专家角色 %q: %w", role, err)
	}
	sub, ok := t.(*SubAgentTool)
	if !ok {
		return nil, fmt.Errorf("工具 %q 不是 SubAgentTool，不能作为流水线节点角色", role)
	}
	return sub, nil
}

func (a *Agent) runSubAgentTask(ctx context.Context, sub *SubAgentTool, task string) (string, error) {
	payload, _ := json.Marshal(map[string]string{"task": task})
	return sub.Execute(ctx, string(payload))
}

// RunPipeline 按有向无环图（DAG）分层并发编排多个子智能体，并支持可选的“审稿不通过自动带意见返工”有界闭环。
func (a *Agent) RunPipeline(ctx context.Context, nodes []PipelineNode) (*PipelineResult, error) {
	if err := validatePipelineDAG(nodes); err != nil {
		return nil, err
	}
	for _, n := range nodes {
		if _, err := a.getSubAgentTool(n.Role); err != nil {
			return nil, err
		}
		if strings.TrimSpace(n.ReviewBy) != "" {
			if _, err := a.getSubAgentTool(n.ReviewBy); err != nil {
				return nil, err
			}
		}
	}

	pipelineStart := time.Now()
	results := make(map[string]PipelineNodeResult, len(nodes))
	outputs := make(map[string]string, len(nodes))
	var resMu sync.Mutex

	for len(results) < len(nodes) {
		if ctx.Err() != nil {
			return nil, a.wrapInterruptError(ctx.Err())
		}

		var ready []PipelineNode
		resMu.Lock()
		for _, n := range nodes {
			if _, done := results[n.ID]; done {
				continue
			}
			allDepsDone := true
			for _, dep := range n.DependsOn {
				if _, ok := results[dep]; !ok {
					allDepsDone = false
					break
				}
			}
			if allDepsDone {
				ready = append(ready, n)
			}
		}
		resMu.Unlock()

		if len(ready) == 0 {
			return nil, fmt.Errorf("流水线调度异常：无可执行节点")
		}

		var wg sync.WaitGroup
		for _, node := range ready {
			wg.Add(1)
			go func(n PipelineNode) {
				defer wg.Done()
				nodeStart := time.Now()

				// 检查上游依赖是否全部成功
				var failedDeps []string
				resMu.Lock()
				depOutputs := make(map[string]string, len(n.DependsOn))
				for _, dep := range n.DependsOn {
					dr := results[dep]
					if dr.Status != "ok" {
						failedDeps = append(failedDeps, dep)
					} else {
						depOutputs[dep] = outputs[dep]
					}
				}
				resMu.Unlock()

				if len(failedDeps) > 0 {
					nr := PipelineNodeResult{
						ID:         n.ID,
						Role:       n.Role,
						Status:     "failed",
						DurationMs: time.Since(nodeStart).Milliseconds(),
						Error:      fmt.Sprintf("上游依赖失败: %s", strings.Join(failedDeps, ", ")),
					}
					resMu.Lock()
					results[n.ID] = nr
					resMu.Unlock()
					a.RecordTrace(TraceEvent{Type: "pipeline_node_completed", Tool: n.Role, Status: "skipped", Detail: n.ID + ": " + nr.Error})
					return
				}

				worker, _ := a.getSubAgentTool(n.Role)
				baseTask := renderPipelineTask(n.Task, depOutputs)
				out, err := a.runSubAgentTask(ctx, worker, baseTask)
				if err != nil {
					nr := PipelineNodeResult{
						ID:         n.ID,
						Role:       n.Role,
						Status:     "failed",
						DurationMs: time.Since(nodeStart).Milliseconds(),
						Error:      err.Error(),
					}
					resMu.Lock()
					results[n.ID] = nr
					resMu.Unlock()
					a.RecordTrace(TraceEvent{Type: "pipeline_node_completed", Tool: n.Role, DurationMs: nr.DurationMs, Status: "error", Detail: n.ID + ": " + err.Error()})
					return
				}

				var reviewOut string
				reworkRounds := 0
				finalStatus := "ok"
				var finalErr string

				if strings.TrimSpace(n.ReviewBy) != "" {
					reviewer, _ := a.getSubAgentTool(n.ReviewBy)
					maxRework := n.MaxRework
					if maxRework < 0 {
						maxRework = 0
					}
					if maxRework > maxPipelineReworkCap {
						maxRework = maxPipelineReworkCap
					}

					for round := 0; ; round++ {
						reviewPrompt := fmt.Sprintf(
							"请严格验收以下任务产出。\n【原始任务】\n%s\n\n【当前产出】\n%s\n\n请在回复第一行明确标注 `[PASS]`（通过）或 `[REJECT]`（不通过并列出具体修改意见）。",
							truncLong(baseTask, 2000),
							truncLong(out, maxPipelineNodeOutputBytes),
						)
						rOut, rErr := a.runSubAgentTask(ctx, reviewer, reviewPrompt)
						if rErr != nil {
							finalStatus = "failed"
							finalErr = fmt.Sprintf("审稿节点 %s 执行失败: %v", n.ReviewBy, rErr)
							break
						}
						reviewOut = rOut
						if reviewPassed(rOut) {
							break
						}
						if round >= maxRework {
							finalStatus = "failed"
							finalErr = fmt.Sprintf("审稿未通过（已达最大返工次数 %d）", maxRework)
							break
						}
						reworkRounds++
						reworkPrompt := fmt.Sprintf(
							"%s\n\n【上一版产出】\n%s\n\n【审稿打回意见（第 %d 轮返工）】\n%s\n\n请严格根据审稿意见修正并输出完整结果。",
							baseTask,
							truncLong(out, 3000),
							reworkRounds,
							truncLong(rOut, 3000),
						)
						newOut, wErr := a.runSubAgentTask(ctx, worker, reworkPrompt)
						if wErr != nil {
							finalStatus = "failed"
							finalErr = fmt.Sprintf("第 %d 轮返工执行失败: %v", reworkRounds, wErr)
							break
						}
						out = newOut
					}
				}

				nr := PipelineNodeResult{
					ID:           n.ID,
					Role:         n.Role,
					Output:       out,
					ReviewOutput: reviewOut,
					ReworkRounds: reworkRounds,
					Status:       finalStatus,
					DurationMs:   time.Since(nodeStart).Milliseconds(),
					Error:        finalErr,
				}
				resMu.Lock()
				results[n.ID] = nr
				if finalStatus == "ok" {
					outputs[n.ID] = out
				}
				resMu.Unlock()
				a.RecordTrace(TraceEvent{
					Type:       "pipeline_node_completed",
					Tool:       n.Role,
					DurationMs: nr.DurationMs,
					Status:     finalStatus,
					Detail:     fmt.Sprintf("node=%s rework=%d", n.ID, reworkRounds),
				})
			}(node)
		}
		wg.Wait()
	}

	ordered := make([]PipelineNodeResult, 0, len(nodes))
	allPassed := true
	for _, n := range nodes {
		r := results[n.ID]
		if r.Status != "ok" {
			allPassed = false
		}
		ordered = append(ordered, r)
	}

	return &PipelineResult{
		Nodes:           ordered,
		TotalDurationMs: time.Since(pipelineStart).Milliseconds(),
		AllPassed:       allPassed,
	}, nil
}

// RunPipelineTool 将结构化 DAG 质检流水线暴露给主模型按需编排复杂任务。
type RunPipelineTool struct {
	parent *Agent
}

var _ tool.Tool = (*RunPipelineTool)(nil)

func (p *RunPipelineTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "run_pipeline",
		Description: "按有向无环图（DAG）并行编排多个专家子智能体（researcher/coder/reviewer），支持依赖传递（{{node_id}}）与审稿打回自动返工闭环。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"nodes": map[string]any{
					"type":        "array",
					"description": "流水线节点列表（DAG）",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id":         map[string]any{"type": "string", "description": "节点唯一标识"},
							"role":       map[string]any{"type": "string", "description": "执行角色（如 researcher / coder / reviewer）"},
							"task":       map[string]any{"type": "string", "description": "任务描述，可用 {{上游id}} 引用前置节点输出"},
							"depends_on": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "前置依赖节点 ID 列表"},
							"review_by":  map[string]any{"type": "string", "description": "可选，审稿角色（如 reviewer），不通过则自动带意见返工"},
							"max_rework": map[string]any{"type": "integer", "description": "可选，最大返工次数（上限 2）"},
						},
						"required": []string{"id", "role", "task"},
					},
				},
			},
			"required": []string{"nodes"},
		},
	}
}

func (p *RunPipelineTool) Execute(ctx context.Context, argument string) (string, error) {
	var args struct {
		Nodes []PipelineNode `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	res, err := p.parent.RunPipeline(ctx, args.Nodes)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "## 流水线执行完成（all_passed=%v，总耗时=%dms）\n", res.AllPassed, res.TotalDurationMs)
	for _, nr := range res.Nodes {
		fmt.Fprintf(&sb, "\n### 节点 `%s` (%s) [%s, 返工=%d, %dms]\n", nr.ID, nr.Role, nr.Status, nr.ReworkRounds, nr.DurationMs)
		if nr.Error != "" {
			fmt.Fprintf(&sb, "- 错误: %s\n", nr.Error)
		}
		if nr.Output != "" {
			sb.WriteString(truncLong(nr.Output, 3000))
			sb.WriteByte('\n')
		}
		if nr.ReviewOutput != "" {
			fmt.Fprintf(&sb, "\n**审稿意见**: %s\n", truncLong(nr.ReviewOutput, 1000))
		}
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}
