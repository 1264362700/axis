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

const (
	summaryMessagePrefix = "以下是之前对话的摘要：\n"
	maxSummaryMsgBytes   = 2000
	summaryMsgHeadBytes  = 1200
	summaryMsgTailBytes  = 600
	maxSummaryInputBytes = 24 * 1024
	minSummaryInputBytes = 4 * 1024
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

// truncHeadTail 按 UTF-8 边界安全截取头部 headBytes 与尾部 tailBytes，中间附省略字节提示。
func truncHeadTail(s string, headBytes, tailBytes int) string {
	if headBytes < 0 {
		headBytes = 0
	}
	if tailBytes < 0 {
		tailBytes = 0
	}
	if len(s) <= headBytes+tailBytes {
		return s
	}
	headEnd := headBytes
	if headEnd > len(s) {
		headEnd = len(s)
	}
	for headEnd > 0 && s[headEnd]&0xC0 == 0x80 {
		headEnd--
	}

	tailStart := len(s) - tailBytes
	if tailStart < headEnd {
		tailStart = headEnd
	}
	for tailStart < len(s) && s[tailStart]&0xC0 == 0x80 {
		tailStart++
	}
	if tailStart <= headEnd {
		return s
	}
	omitted := tailStart - headEnd
	return fmt.Sprintf("%s\n... [省略 %d 字节] ...\n%s", s[:headEnd], omitted, s[tailStart:])
}

// formatMessageForSummary 将单条消息格式化为摘要输入文本，并识别旧摘要以便滚动合并。
func formatMessageForSummary(msg Message) (text string, isPrevSummary bool) {
	if msg.Role == "system" {
		if strings.HasPrefix(msg.Message, summaryMessagePrefix) {
			return strings.TrimSpace(strings.TrimPrefix(msg.Message, summaryMessagePrefix)), true
		}
		return "", false
	}

	var prefix string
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
		var names []string
		for _, tc := range msg.ToolCalls {
			names = append(names, tc.Function.Name)
		}
		content = fmt.Sprintf("调用了工具: %s", strings.Join(names, ", "))
	}
	if len(content) > maxSummaryMsgBytes {
		content = truncHeadTail(content, summaryMsgHeadBytes, summaryMsgTailBytes)
	}
	return fmt.Sprintf("%s: %s", prefix, content), false
}

// chunkSummaryEntries 将格式化后的消息条目按总字节上限切分为若干 chunk。
func chunkSummaryEntries(entries []string, maxBytes int) []string {
	if len(entries) == 0 {
		return nil
	}
	if maxBytes <= 0 {
		return []string{strings.Join(entries, "\n")}
	}
	var chunks []string
	var cur strings.Builder
	for _, entry := range entries {
		item := entry
		if len(item) > maxBytes {
			item = truncLong(item, maxBytes)
		}
		addLen := len(item)
		if cur.Len() > 0 {
			addLen++ // "\n"
		}
		if cur.Len() > 0 && cur.Len()+addLen > maxBytes {
			chunks = append(chunks, cur.String())
			cur.Reset()
		}
		if cur.Len() > 0 {
			cur.WriteByte('\n')
		}
		cur.WriteString(item)
	}
	if cur.Len() > 0 {
		chunks = append(chunks, cur.String())
	}
	return chunks
}

func isSummaryContextLengthErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "http 400") ||
		strings.Contains(msg, "context_length") ||
		strings.Contains(msg, "maximum context") ||
		strings.Contains(msg, "too long") ||
		strings.Contains(msg, "token")
}

// Summarize 总结一组消息（支持单条截断、旧摘要保留与预算分块滚动摘要）
func (s *Summarizer) Summarize(ctx context.Context, messages []Message) (string, error) {
	if len(messages) == 0 {
		return "", nil
	}

	var prevParts []string
	var entries []string
	for _, msg := range messages {
		text, isPrev := formatMessageForSummary(msg)
		if text == "" {
			continue
		}
		if isPrev {
			prevParts = append(prevParts, text)
		} else {
			entries = append(entries, text)
		}
	}

	prevSummary := strings.TrimSpace(strings.Join(prevParts, "\n"))
	if len(prevSummary) > maxSummaryMsgBytes {
		prevSummary = truncHeadTail(prevSummary, summaryMsgHeadBytes, summaryMsgTailBytes)
	}
	if len(entries) == 0 {
		return prevSummary, nil
	}

	chunks := chunkSummaryEntries(entries, maxSummaryInputBytes)
	rolling := prevSummary
	for _, chunk := range chunks {
		summary, err := s.callSummarizeOnce(ctx, rolling, chunk)
		if err != nil && isSummaryContextLengthErr(err) && len(chunk) > minSummaryInputBytes {
			halfChunk := truncHeadTail(chunk, len(chunk)/4, len(chunk)/4)
			summary, err = s.callSummarizeOnce(ctx, rolling, halfChunk)
		}
		if err != nil {
			return "", err
		}
		rolling = summary
	}
	return rolling, nil
}

func (s *Summarizer) callSummarizeOnce(ctx context.Context, prevSummary, historyChunk string) (string, error) {
	var summaryPrompt string
	if prevSummary != "" {
		summaryPrompt = fmt.Sprintf(`请将已有历史摘要与新增对话历史合并压缩为简洁的滚动摘要，保留关键信息（用户需求、已解决的问题、重要结论、偏好等），去除寒暄和重复内容，用第三人称叙述。摘要应控制在200字以内。

已有历史摘要：
%s

新增对话历史：
%s

合并摘要：`, prevSummary, historyChunk)
	} else {
		summaryPrompt = fmt.Sprintf(`请将以下对话历史压缩为简洁摘要，保留关键信息（用户需求、已解决的问题、重要结论、偏好等），去除寒暄和重复内容，用第三人称叙述。摘要应控制在200字以内。

对话历史：
%s

摘要：`, historyChunk)
	}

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
		Message: summaryMessagePrefix + summary,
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
