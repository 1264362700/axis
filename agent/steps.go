package agent

import (
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// TaskStep 表示任务执行清单中的单个步骤。
type TaskStep struct {
	Title  string `json:"title"`
	Status string `json:"status"` // pending | in_progress | done | failed
}

// UpdateStepsTool 允许模型在复杂任务中实时发布并更新结构化进度清单。
type UpdateStepsTool struct {
	agent *Agent
}

var _ tool.Tool = (*UpdateStepsTool)(nil)

func (u *UpdateStepsTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "update_steps",
		Description: "发布或更新当前任务的执行步骤清单（3-8 步）。在多步骤复杂任务开始时调用以规划步骤，每完成一步后更新状态（pending / in_progress / done / failed），让用户实时看到任务进度。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"steps": map[string]any{
					"type":        "array",
					"description": "完整有序的步骤列表",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"title": map[string]any{
								"type":        "string",
								"description": "简短步骤标题（2-8个字）",
							},
							"status": map[string]any{
								"type": "string",
								"enum": []string{"pending", "in_progress", "done", "failed"},
							},
						},
						"required": []string{"title", "status"},
					},
				},
			},
			"required": []string{"steps"},
		},
	}
}

func (u *UpdateStepsTool) Execute(ctx context.Context, argument string) (string, error) {
	var args struct {
		Steps []TaskStep `json:"steps"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	cleaned := make([]TaskStep, 0, len(args.Steps))
	for _, st := range args.Steps {
		title := strings.TrimSpace(st.Title)
		if title == "" {
			continue
		}
		status := st.Status
		switch status {
		case "pending", "in_progress", "done", "failed":
		default:
			status = "pending"
		}
		cleaned = append(cleaned, TaskStep{Title: title, Status: status})
	}
	if u.agent != nil {
		u.agent.setSteps(cleaned)
	}
	return fmt.Sprintf("已更新任务清单（共 %d 步）", len(cleaned)), nil
}

// NewUpdateStepsTool 构造任务进度更新工具。
func NewUpdateStepsTool(ag *Agent) *UpdateStepsTool {
	return &UpdateStepsTool{agent: ag}
}
