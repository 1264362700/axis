package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"agent/tool"
)

// UserQuestion 定义结构化澄清问题。
type UserQuestion struct {
	Question    string   `json:"question"`
	Options     []string `json:"options"`
	MultiSelect bool     `json:"multi_select,omitempty"`
}

// AskUserRequest 为结构化提问请求体。
type AskUserRequest struct {
	Questions []UserQuestion `json:"questions"`
}

// AskUserResponse 为用户提交的结构化回答。
type AskUserResponse struct {
	Answers map[string]string `json:"answers"`
}

// AskUserTool 供模型在需求不明确时向用户发起结构化选择题，避免盲猜。
type AskUserTool struct {
	agent *Agent
}

func NewAskUserTool(a *Agent) *AskUserTool {
	return &AskUserTool{agent: a}
}

func (t *AskUserTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "ask_user_question",
		Description: "当关键需求、偏好或架构分支不明确时，向用户发起结构化单选/多选题以对齐决策，避免盲目猜测。",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"questions": map[string]interface{}{
					"type": "array",
					"items": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"question":     map[string]interface{}{"type": "string"},
							"options":      map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
							"multi_select": map[string]interface{}{"type": "boolean"},
						},
						"required": []string{"question", "options"},
					},
				},
			},
			"required": []string{"questions"},
		},
	}
}

func (t *AskUserTool) Execute(ctx context.Context, argument string) (string, error) {
	var req AskUserRequest
	if err := json.Unmarshal([]byte(argument), &req); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if len(req.Questions) == 0 {
		return "", fmt.Errorf("questions 不能为空")
	}

	t.agent.emitEvent(EventAskUser, req)

	if t.agent.OnAskUserWithContext == nil {
		return `{"status":"unavailable","message":"当前端未挂载交互式提问通道，请在正文中使用简洁问题向用户确认。"}`, nil
	}

	resp, err := t.agent.OnAskUserWithContext(ctx, req)
	if err != nil {
		return "", fmt.Errorf("等待用户回答失败: %w", err)
	}
	b, _ := json.Marshal(resp)
	return string(b), nil
}
