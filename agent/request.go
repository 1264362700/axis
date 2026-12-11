package agent

import (
	"agent/tool"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/log"
)

// StreamOptions 请求 SSE 流式返回时附加的选项（OpenAI 兼容）。
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// CatRequest API 请求结构。
type CatRequest struct {
	Model         string         `json:"model"`
	Messages      []interface{}  `json:"messages,omitempty"`
	Tools         []ModelTool    `json:"tools,omitempty"`
	ToolChoice    string         `json:"tool_choice,omitempty"`
	Stream        bool           `json:"stream,omitempty"`
	StreamOptions *StreamOptions `json:"stream_options,omitempty"`
}

type ModelTool struct {
	Type     string              `json:"type"`
	Function tool.ToolDefinition `json:"function"`
}

// CatResponse 非流式 API 响应结构（用于摘要等场景）。
type CatResponse struct {
	Choices []struct {
		Message      Message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage,omitempty"`
}

type StreamChunk struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content          string           `json:"content,omitempty"`
			ReasoningContent string           `json:"reasoning_content,omitempty"`
			Reasoning        string           `json:"reasoning,omitempty"`
			Role             string           `json:"role"`
			ToolCalls        []StreamToolCall `json:"tool_calls,omitempty"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *Usage `json:"usage,omitempty"`
}

type StreamToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// contentPart OpenAI 多模态 content 的一部分（text 或 image_url）。
type contentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL *struct {
		URL    string `json:"url"`
		Detail string `json:"detail,omitempty"`
	} `json:"image_url,omitempty"`
}

// toOpenAIContent 将 Message 转成 OpenAI 接受的 content：无附件时返回字符串，有附件时返回数组。
func (m *Message) toOpenAIContent() interface{} {
	if len(m.Attachments) == 0 {
		return m.Message
	}
	parts := []contentPart{{Type: "text", Text: m.Message}}
	for _, att := range m.Attachments {
		if att.Base64 == "" {
			continue
		}
		parts = append(parts, contentPart{
			Type: "image_url",
			ImageURL: &struct {
				URL    string `json:"url"`
				Detail string `json:"detail,omitempty"`
			}{URL: att.Base64, Detail: "auto"},
		})
	}
	return parts
}

// openAIMessage 将 agent Message 转成可序列化给 OpenAI 的消息映射。
func (m *Message) openAIMessage() map[string]interface{} {
	msg := map[string]interface{}{
		"role":    m.Role,
		"content": m.toOpenAIContent(),
	}
	if m.ToolCallID != "" {
		msg["tool_call_id"] = m.ToolCallID
	}
	if len(m.ToolCalls) > 0 {
		msg["tool_calls"] = m.ToolCalls
	}
	return msg
}

// buildOpenAIMessages 把 Agent 的消息列表转成 OpenAI 请求格式。
func (a *Agent) buildOpenAIMessages() []interface{} {
	out := make([]interface{}, 0, len(a.Messages))
	for i := range a.Messages {
		out = append(out, a.Messages[i].openAIMessage())
	}
	return out
}

func (a *Agent) httpClient() *http.Client {
	if a.Client != nil {
		return a.Client
	}
	return &http.Client{Timeout: 120 * time.Second}
}

// sendMessage 向大模型发送请求（非流式回调，内部复用统一流式实现）。
func (a *Agent) sendMessage(ctx context.Context) (*Message, error) {
	return a.sendMessageStream(ctx, nil)
}

// apiError 带 HTTP 状态码的 API 错误，供重试策略判断。
type apiError struct {
	StatusCode int
	Msg        string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("LLM API 错误 (HTTP %d): %s", e.StatusCode, e.Msg)
}

// isRetryable 判断错误是否值得重试：网络类错误或 429/5xx 服务端错误；上下文取消/超时不重试。
func isRetryable(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.StatusCode == 429 || ae.StatusCode >= 500
	}
	// 非 API 错误视为网络/传输类错误（Do 阶段失败），可重试
	return true
}

const (
	llmMaxAttempts = 3              // 总尝试次数 = 1 次原始 + 2 次重试
	llmRetryBase   = 500 * time.Millisecond // 首次重试退避基数（线性递增）
)

// sendMessageStream 向大模型发送流式请求，并将文本增量实时回调给 onChunk。
// 对可重试错误（网络/429/5xx）做指数退避重试；一旦已开始输出内容则不再重试，避免重复。
func (a *Agent) sendMessageStream(ctx context.Context, onChunk func(string)) (*Message, error) {
	start := time.Now()
	var usage Usage
	var reqErr error
	defer func() {
		a.Metrics.RecordLLM(usage, time.Since(start), reqErr)
		// 会话级 token 预算累计（TotalTokens 缺失时用 prompt+completion 兜底）
		if usage.TotalTokens > 0 {
			a.tokensUsed += int64(usage.TotalTokens)
		} else {
			a.tokensUsed += int64(usage.PromptTokens + usage.CompletionTokens)
		}
	}()

	var lastErr error
	for attempt := 0; attempt < llmMaxAttempts; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * llmRetryBase
			log.Warn("LLM 请求失败，准备重试", "attempt", attempt+1, "backoff", backoff, "err", lastErr)
			select {
			case <-ctx.Done():
				reqErr = ctx.Err()
				return nil, reqErr
			case <-time.After(backoff):
			}
		}
		msg, u, emitted, err := a.sendMessageOnce(ctx, onChunk)
		usage = u
		if err == nil {
			return msg, nil
		}
		lastErr = err
		// 已输出部分内容或不可重试的错误：立即失败，不再重试，并保留已输出的部分消息
		if emitted || !isRetryable(err) {
			reqErr = err
			return msg, err
		}
	}
	reqErr = fmt.Errorf("重试 %d 次后仍失败: %w", llmMaxAttempts-1, lastErr)
	return nil, reqErr
}

// sendMessageOnce 单次请求尝试。返回 emitted 表示是否已向 onChunk 输出过内容。
func (a *Agent) sendMessageOnce(ctx context.Context, onChunk func(string)) (*Message, Usage, bool, error) {
	var usage Usage
	emitted := false

	requestData := CatRequest{
		Model:         a.Model,
		Messages:      a.buildOpenAIMessages(),
		Tools:         a.GetToolDefinitions(),
		ToolChoice:    "auto",
		Stream:        true,
		StreamOptions: &StreamOptions{IncludeUsage: true},
	}
	if len(requestData.Tools) == 0 {
		requestData.ToolChoice = ""
	}
	jsonData, err := json.Marshal(requestData)
	if err != nil {
		return nil, usage, false, fmt.Errorf("序列化请求失败: %w", err)
	}

	url := strings.TrimRight(a.BaseUrl, "/") + "/v1/chat/completions"
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, usage, false, fmt.Errorf("创建 HTTP 请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.ApiKey)

	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, usage, false, err
	}
	defer resp.Body.Close()

	// 严格检查 HTTP 状态码，避免 4xx/5xx 时静默返回空消息
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		msg := strings.TrimSpace(string(errBody))
		if msg == "" {
			msg = resp.Status
		}
		return nil, usage, false, &apiError{StatusCode: resp.StatusCode, Msg: msg}
	}

	reader := bufio.NewReader(resp.Body)
	var sb strings.Builder
	var reasoningSB strings.Builder
	toolMap := make(map[int]*ToolCall)

	for {
		line, err := reader.ReadString('\n')
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if data == "[DONE]" {
				break
			}
			var chunk StreamChunk
			if jsonErr := json.Unmarshal([]byte(data), &chunk); jsonErr == nil {
				if chunk.Usage != nil {
					usage = *chunk.Usage
				}
				if len(chunk.Choices) > 0 {
					delta := chunk.Choices[0].Delta
					rDelta := delta.ReasoningContent
					if rDelta == "" {
						rDelta = delta.Reasoning
					}
					if rDelta != "" {
						reasoningSB.WriteString(rDelta)
						emitted = true
						if a.OnReasoningChunk != nil {
							a.OnReasoningChunk(rDelta)
						}
					}
					if delta.Content != "" {
						sb.WriteString(delta.Content)
						emitted = true
						if onChunk != nil {
							onChunk(delta.Content)
						}
					}
					for _, call := range delta.ToolCalls {
						tc := toolMap[call.Index]
						if tc == nil {
							tc = &ToolCall{
								ID:   call.ID,
								Type: call.Type,
							}
							if tc.Type == "" {
								tc.Type = "function"
							}
							toolMap[call.Index] = tc
						}
						if call.ID != "" {
							tc.ID = call.ID
						}
						if call.Function.Name != "" {
							tc.Function.Name += call.Function.Name
						}
						tc.Function.Arguments += call.Function.Arguments
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			// 读流出错或被中断：若已输出文本/思考内容则保留部分 assistant 消息（不含未完成的 tool_calls）
			var partial *Message
			if sb.Len() > 0 || reasoningSB.Len() > 0 {
				partial = &Message{
					Message:   sb.String(),
					Reasoning: reasoningSB.String(),
					Role:      "assistant",
				}
			}
			return partial, usage, emitted, fmt.Errorf("读取流式响应失败: %w", err)
		}
	}

	indices := make([]int, 0, len(toolMap))
	for idx := range toolMap {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	finalTools := make([]ToolCall, 0, len(indices))
	for _, idx := range indices {
		finalTools = append(finalTools, *toolMap[idx])
	}

	return &Message{
		Message:   sb.String(),
		Reasoning: reasoningSB.String(),
		Role:      "assistant",
		ToolCalls: finalTools,
	}, usage, emitted, nil
}
