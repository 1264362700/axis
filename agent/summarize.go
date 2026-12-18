package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/charmbracelet/log"
)

// estimateMessagesTokens 估算消息列表的近似 Token 数（不依赖外部 tokenizer）。
func estimateMessagesTokens(msgs []Message) int {
	total := 0
	for _, m := range msgs {
		// 粗略按 3 字节约 1 token（兼顾中英文混排）+ 每条消息开销
		total += len(m.Message)/3 + 16
		for _, tc := range m.ToolCalls {
			total += (len(tc.Function.Name)+len(tc.Function.Arguments))/3 + 12
		}
	}
	return total
}
// Summarizer 上下文摘要压缩器
type Summarizer struct {
	Agent *Agent
}

// Summarize 总结一组消息
func (s *Summarizer) Summarize(ctx context.Context, messages []Message) (string, error) {
	if len(messages) == 0 {
		return "", nil
	}

	// 构建对话历史文本
	var history strings.Builder
	for _, msg := range messages {
		if msg.Role == "system" {
			continue // 跳过 system 消息
		}
		prefix := ""
		switch msg.Role {
		case "user":
			prefix = "用户"
		case "assistant":
			prefix = "助手"
		case "tool":
			prefix = "工具结果"
		default:
			prefix = msg.Role
		}
		content := msg.Message
		if content == "" && len(msg.ToolCalls) > 0 {
			// 如果是工具调用，显示函数名
			var names []string
			for _, tc := range msg.ToolCalls {
				names = append(names, tc.Function.Name)
			}
			content = fmt.Sprintf("调用了工具: %s", strings.Join(names, ", "))
		}
		history.WriteString(fmt.Sprintf("%s: %s\n", prefix, content))
	}

	if history.Len() == 0 {
		return "", nil
	}

	// 构建摘要请求
	summaryPrompt := fmt.Sprintf(`请将以下对话历史压缩为简洁摘要，保留关键信息（用户需求、已解决的问题、重要结论、偏好等），去除寒暄和重复内容，用第三人称叙述。摘要应控制在200字以内。

对话历史：
%s

摘要：`, history.String())

	targetModel := s.Agent.Model
	targetBaseURL := s.Agent.BaseUrl
	targetAPIKey := s.Agent.ApiKey
	if s.Agent.Router != nil {
		if roleModel := s.Agent.Router.ModelForRole("summarize"); roleModel != "" {
			targetModel = roleModel
			targetBaseURL, targetAPIKey = s.Agent.resolveModelEndpoint(roleModel)
		}
	}

	reqBody := CatRequest{
		Model: targetModel,
		Messages: []interface{}{
			map[string]interface{}{
				"role":    "system",
				"content": "你是一个对话摘要助手，负责将长对话压缩为简洁的摘要。",
			},
			map[string]interface{}{
				"role":    "user",
				"content": summaryPrompt,
			},
		},
		Stream: false, // 摘要不需要流式
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("序列化失败: %w", err)
	}

	url := buildOpenAIEndpoint(targetBaseURL, "/v1/chat/completions")
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", fmt.Errorf("创建请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+targetAPIKey)

	client := s.Agent.httpClient()
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("读取响应失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("摘要服务错误 (HTTP %d): %s", resp.StatusCode, formatFriendlyAPIError(resp.StatusCode, string(body)))
	}

	var catResp CatResponse
	if err := json.Unmarshal(body, &catResp); err != nil {
		return "", fmt.Errorf("解析响应失败: %w", err)
	}

	if len(catResp.Choices) == 0 {
		return "", fmt.Errorf("响应中没有 choices")
	}

	return strings.TrimSpace(catResp.Choices[0].Message.Message), nil
}

// TrimWithSummary 修剪消息并生成摘要
// 当消息数超过 MaxHistory 或估算 Token 超过 MaxContextTokens 时，总结将被修剪的旧消息，
// 将摘要作为 system 消息插入开头，然后保留最近的对话。
func (a *Agent) TrimWithSummary(ctx context.Context) error {
	overHistory := len(a.Messages) > a.MaxHistory
	overTokens := a.MaxContextTokens > 0 && estimateMessagesTokens(a.Messages) > a.MaxContextTokens
	if !overHistory && !overTokens {
		return nil
	}

	// L1 零成本微压缩：优先折叠早期大型工具输出，能降回预算内则跳过 LLM 摘要调用
	if a.MicroCompact(MicroCompactKeepRecent) > 0 {
		overHistory = len(a.Messages) > a.MaxHistory
		overTokens = a.MaxContextTokens > 0 && estimateMessagesTokens(a.Messages) > a.MaxContextTokens
		if !overHistory && !overTokens {
			return nil
		}
	}

	difference := len(a.Messages) - a.MaxHistory
	if difference <= 1 {
		difference = len(a.Messages) / 2
	}
	if difference < 2 {
		return nil
	}
	outIdx := findSafeSplitIndex(a.Messages, difference)
	if outIdx <= 1 || outIdx >= len(a.Messages) {
		return nil
	}

	// 需要摘要的消息（system 之后的到切分点之前）
	toSummarize := a.Messages[1:outIdx]
	if len(toSummarize) == 0 {
		a.Messages = append([]Message{a.Messages[0]}, a.Messages[outIdx:]...)
		return nil
	}

	log.Info("正在生成上下文摘要...", "messages", len(toSummarize))

	summarizer := &Summarizer{Agent: a}
	summary, err := summarizer.Summarize(ctx, toSummarize)
	if err != nil {
		log.Warn("摘要生成失败，退化为直接修剪", "err", err)
		a.Messages = append([]Message{a.Messages[0]}, a.Messages[outIdx:]...)
		return nil
	}

	log.Info("摘要生成成功", "summary", summary)

	// 构建新消息列表：system + 摘要 system + 保留的最近消息
	summaryMsg := Message{
		Role:    "system",
		Message: fmt.Sprintf("以下是之前对话的摘要：\n%s", summary),
	}

	newMessages := []Message{a.Messages[0], summaryMsg}
	newMessages = append(newMessages, a.Messages[outIdx:]...)
	a.Messages = newMessages

	// 如果启用了记忆，更新会话摘要
	if a.EnableMemory && a.CurrentSession != nil {
		a.MemoryStore.SetSummary(a.CurrentSession.ID, summary)
	}

	return nil
}

// findSafeSplitIndex 在 target 附近寻找安全的上下文切分点（>=2），
// 优先 user 边界，其次 assistant 边界，最后跳过所有 tool 消息以避免留下孤儿 tool 响应。
func findSafeSplitIndex(msgs []Message, target int) int {
	n := len(msgs)
	if n <= 2 {
		return -1
	}
	if target < 2 {
		target = 2
	}
	if target >= n {
		target = n - 1
	}

	for _, wantRole := range []string{"user", "assistant"} {
		l, r := target, target+1
		for l >= 2 || r < n {
			if l >= 2 {
				if msgs[l].Role == wantRole {
					return l
				}
				l--
			}
			if r < n {
				if msgs[r].Role == wantRole {
					return r
				}
				r++
			}
		}
	}

	idx := target
	for idx < n && msgs[idx].Role == "tool" {
		idx++
	}
	if idx >= n {
		return -1
	}
	return idx
}
