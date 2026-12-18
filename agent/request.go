package agent

import (
	"agent/tool"
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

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

const maxTextAttachmentBytes = 32 * 1024

var supportedImageMimes = map[string]bool{
	"image/jpeg":               true,
	"image/jpg":                true,
	"image/png":                true,
	"image/gif":                true,
	"image/webp":               true,
	"image/x-icon":             true,
	"image/vnd.microsoft.icon": true,
}

func resolveAttachmentMime(att Attachment) string {
	mime := strings.ToLower(strings.TrimSpace(att.Mime))
	if idx := strings.Index(mime, ";"); idx >= 0 {
		mime = strings.TrimSpace(mime[:idx])
	}
	if mime != "" {
		return mime
	}
	if strings.HasPrefix(strings.ToLower(att.Base64), "data:") {
		rest := att.Base64[5:]
		if semi := strings.IndexAny(rest, ";,"); semi > 0 {
			return strings.ToLower(strings.TrimSpace(rest[:semi]))
		}
	}
	return ""
}

func isTextLikeMime(mime string) bool {
	if strings.HasPrefix(mime, "text/") {
		return true
	}
	switch mime {
	case "application/json", "application/xml", "application/javascript",
		"application/x-javascript", "application/yaml", "application/x-yaml",
		"application/toml", "application/sql", "application/x-sh":
		return true
	}
	return strings.HasSuffix(mime, "+json") || strings.HasSuffix(mime, "+xml")
}

func decodeAttachmentText(att Attachment) (string, bool) {
	raw := strings.TrimSpace(att.Base64)
	if raw == "" {
		return "", false
	}
	b64Part := raw
	if strings.HasPrefix(strings.ToLower(raw), "data:") {
		comma := strings.Index(raw, ",")
		if comma < 0 {
			return "", false
		}
		meta := strings.ToLower(raw[:comma])
		payload := raw[comma+1:]
		if strings.Contains(meta, ";base64") {
			b64Part = payload
		} else {
			if utf8.ValidString(payload) && !strings.ContainsRune(payload, 0) {
				return truncLong(payload, maxTextAttachmentBytes), true
			}
			return "", false
		}
	}
	decoded, err := base64.StdEncoding.DecodeString(b64Part)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(b64Part)
		if err != nil {
			return "", false
		}
	}
	if len(decoded) == 0 || bytes.IndexByte(decoded, 0) >= 0 || !utf8.Valid(decoded) {
		return "", false
	}
	return truncLong(string(decoded), maxTextAttachmentBytes), true
}

// toOpenAIContent 将 Message 转成 OpenAI 接受的 content：无图片附件时返回纯字符串，有图片附件时返回数组。
func (m *Message) toOpenAIContent() interface{} {
	return m.toOpenAIContentWithOptions(false)
}

func (m *Message) toOpenAIContentWithOptions(stripImages bool) interface{} {
	if len(m.Attachments) == 0 {
		return m.Message
	}

	var textSB strings.Builder
	textSB.WriteString(m.Message)
	var imageParts []contentPart

	for _, att := range m.Attachments {
		if att.Base64 == "" {
			continue
		}
		mime := resolveAttachmentMime(att)
		name := att.Name
		if name == "" {
			name = "attachment"
		}
		if !stripImages && supportedImageMimes[mime] {
			imageParts = append(imageParts, contentPart{
				Type: "image_url",
				ImageURL: &struct {
					URL    string `json:"url"`
					Detail string `json:"detail,omitempty"`
				}{URL: att.Base64, Detail: "auto"},
			})
			continue
		}
		if !supportedImageMimes[mime] && (isTextLikeMime(mime) || mime == "" || mime == "application/octet-stream") {
			if textContent, ok := decodeAttachmentText(att); ok {
				fmt.Fprintf(&textSB, "\n\n--- 附件: %s (%s) ---\n%s", name, mime, textContent)
				continue
			}
		}
		if mime == "" {
			mime = "unknown"
		}
		fmt.Fprintf(&textSB, "\n\n[附件: %s (%s)，当前模型不支持直接解析该二进制/图片内容]", name, mime)
	}

	if len(imageParts) == 0 {
		return textSB.String()
	}
	parts := make([]contentPart, 0, 1+len(imageParts))
	parts = append(parts, contentPart{Type: "text", Text: textSB.String()})
	parts = append(parts, imageParts...)
	return parts
}

// openAIMessage 将 agent Message 转成可序列化给 OpenAI 的消息映射。
func (m *Message) openAIMessage(stripImages bool) map[string]interface{} {
	msg := map[string]interface{}{
		"role":    m.Role,
		"content": m.toOpenAIContentWithOptions(stripImages),
	}
	if m.ToolCallID != "" {
		msg["tool_call_id"] = m.ToolCallID
	}
	if len(m.ToolCalls) > 0 {
		normCalls := make([]ToolCall, len(m.ToolCalls))
		for i, tc := range m.ToolCalls {
			normCalls[i] = tc
			if strings.TrimSpace(normCalls[i].Function.Arguments) == "" {
				normCalls[i].Function.Arguments = "{}"
			}
		}
		msg["tool_calls"] = normCalls
	}
	return msg
}

// attachCacheControl 为单条 OpenAI 格式消息的尾部内容附加 cache_control ephemeral 断点。
func attachCacheControl(m map[string]interface{}) bool {
	if m == nil {
		return false
	}
	ephemeral := map[string]string{"type": "ephemeral"}
	switch content := m["content"].(type) {
	case string:
		if content == "" {
			return false
		}
		m["content"] = []map[string]interface{}{
			{
				"type":          "text",
				"text":          content,
				"cache_control": ephemeral,
			},
		}
		return true
	case []contentPart:
		if len(content) == 0 {
			return false
		}
		parts := make([]map[string]interface{}, 0, len(content))
		for i, p := range content {
			pm := map[string]interface{}{"type": p.Type}
			if p.Text != "" {
				pm["text"] = p.Text
			}
			if p.ImageURL != nil {
				pm["image_url"] = p.ImageURL
			}
			if i == len(content)-1 {
				pm["cache_control"] = ephemeral
			}
			parts = append(parts, pm)
		}
		m["content"] = parts
		return true
	case []map[string]interface{}:
		if len(content) == 0 {
			return false
		}
		content[len(content)-1]["cache_control"] = ephemeral
		return true
	default:
		return false
	}
}

// buildOpenAIMessages 把 Agent 的消息列表转成 OpenAI 请求格式。
// 开启 EnablePromptCache 时附加双断点：静态 system（Messages[0]）与滚动历史尾部。
func (a *Agent) buildOpenAIMessages(stripImages bool) []interface{} {
	out := make([]interface{}, 0, len(a.Messages))
	raw := make([]map[string]interface{}, 0, len(a.Messages))
	for i := range a.Messages {
		m := a.Messages[i].openAIMessage(stripImages)
		if i == 0 && a.EnablePromptCache && a.Messages[i].Role == "system" {
			attachCacheControl(m)
		}
		raw = append(raw, m)
	}
	if a.EnablePromptCache && len(raw) > 1 {
		for idx := len(raw) - 1; idx > 0; idx-- {
			if attachCacheControl(raw[idx]) {
				break
			}
		}
	}
	for _, m := range raw {
		out = append(out, m)
	}
	return out
}

// buildOpenAIEndpoint 统一拼接 OpenAI 兼容接口 URL，避免 BaseURL 已含 /v1 时重复拼接 /v1/v1。
func buildOpenAIEndpoint(baseURL, path string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if strings.HasSuffix(strings.ToLower(base), "/v1") && strings.HasPrefix(strings.ToLower(path), "/v1/") {
		path = path[3:]
	}
	return base + path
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

// apiError 带 HTTP 状态码的 API 错误，供重试策略判断与脱敏展示。
type apiError struct {
	StatusCode int
	Msg        string
	RawMsg     string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("LLM API 错误 (HTTP %d): %s", e.StatusCode, e.Msg)
}

// transportError 封装底层网络/流读取异常，对外暴露脱敏后的友好文案，同时保留 Raw 供 errors.Is 与内部日志使用。
type transportError struct {
	Msg string
	Raw error
}

func (e *transportError) Error() string {
	return e.Msg
}

func (e *transportError) Unwrap() error {
	return e.Raw
}

func formatFriendlyTransportError(err error) string {
	if errors.Is(err, context.Canceled) {
		return "请求已取消"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "上游模型服务响应超时，请稍后重试"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "上游模型服务响应超时，请稍后重试"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "上游模型服务连接意外中断，请稍后重试"
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "eof") {
		return "上游模型服务连接意外中断，请稍后重试"
	}
	for _, kw := range []string{"connection refused", "connection reset", "no such host", "dial tcp", "tls:", "x509:"} {
		if strings.Contains(low, kw) {
			return "无法连接到上游模型服务，请检查网络或服务状态后重试"
		}
	}
	return "上游模型服务网络异常，请稍后重试"
}

func formatFriendlyStreamError(err error) string {
	if errors.Is(err, context.Canceled) {
		return "请求已取消"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "上游模型流式响应超时，请稍后重试"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "上游模型流式响应超时，请稍后重试"
	}
	return "上游模型流式响应意外中断，请稍后重试"
}

func formatFriendlyAPIError(statusCode int, rawBody string) string {
	extracted := extractAPIErrorDetail(rawBody)
	switch statusCode {
	case 400:
		if extracted != "" {
			return "请求参数或附件格式不被当前模型支持（" + extracted + "）"
		}
		return "请求参数或附件格式不被当前模型支持"
	case 401:
		return "API 密钥无效或已过期，请检查 .env 中的 API_KEY"
	case 402:
		return "当前模型账户额度不足，请切换免费模型或充值"
	case 403:
		return "无权访问该模型或地区受限"
	case 404:
		return "模型名称或接口地址（BASE_URL）不存在"
	case 429:
		if extracted != "" {
			return "请求过于频繁或触发限流，请稍后再试（" + extracted + "）"
		}
		return "请求过于频繁或触发限流，请稍后再试"
	default:
		if statusCode >= 500 {
			return "上游模型服务暂时不可用，请稍后重试"
		}
		if extracted != "" {
			return extracted
		}
		return fmt.Sprintf("服务返回 HTTP %d", statusCode)
	}
}

func extractAPIErrorDetail(rawBody string) string {
	trimmed := strings.TrimSpace(rawBody)
	if trimmed == "" {
		return ""
	}
	var outer struct {
		Error *struct {
			Message  string `json:"message"`
			Metadata *struct {
				Raw          string `json:"raw"`
				ProviderName string `json:"provider_name"`
			} `json:"metadata"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(trimmed), &outer); err == nil {
		if outer.Error != nil {
			if outer.Error.Metadata != nil && strings.TrimSpace(outer.Error.Metadata.Raw) != "" {
				var inner struct {
					Error *struct {
						Message string `json:"message"`
					} `json:"error"`
					Message string `json:"message"`
				}
				if err2 := json.Unmarshal([]byte(outer.Error.Metadata.Raw), &inner); err2 == nil {
					if inner.Error != nil && strings.TrimSpace(inner.Error.Message) != "" {
						return strings.TrimSpace(inner.Error.Message)
					}
					if strings.TrimSpace(inner.Message) != "" {
						return strings.TrimSpace(inner.Message)
					}
				}
			}
			if strings.TrimSpace(outer.Error.Message) != "" && outer.Error.Message != "Provider returned error" {
				return strings.TrimSpace(outer.Error.Message)
			}
		}
		if strings.TrimSpace(outer.Message) != "" {
			return strings.TrimSpace(outer.Message)
		}
	}
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return ""
	}
	if len(trimmed) > 160 {
		trimmed = trimmed[:160] + "..."
	}
	return trimmed
}

func isMediaUnsupportedError(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != 400 {
		return false
	}
	low := strings.ToLower(ae.RawMsg + " " + ae.Msg)
	for _, kw := range []string{"unsupported media type", "does not support image", "image_url", "vision", "multimodal"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func (a *Agent) hasImageAttachments() bool {
	for _, m := range a.Messages {
		for _, att := range m.Attachments {
			if att.Base64 != "" && supportedImageMimes[resolveAttachmentMime(att)] {
				return true
			}
		}
	}
	return false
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

// isFailoverEligible 判断错误是否适合自动故障转移到备用模型。
// 上下文取消/超时、以及 401/403/400 参数错误等不做盲目转移；429/5xx/402/404 及网络传输错误可转移。
func isFailoverEligible(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.StatusCode == 429 || ae.StatusCode >= 500 || ae.StatusCode == 402 || ae.StatusCode == 404
	}
	return true
}

const (
	llmMaxAttempts = 3              // 总尝试次数 = 1 次原始 + 2 次重试
	llmRetryBase   = 500 * time.Millisecond // 首次重试退避基数（线性递增）
)

// sendMessageStream 向大模型发送流式请求，并将文本增量实时回调给 onChunk。
// 对可重试错误（网络/429/5xx）做指数退避重试；一旦已开始输出内容则不再重试，避免重复。
func (a *Agent) sendMessageStream(ctx context.Context, onChunk func(string)) (*Message, error) {
	return a.sendMessageStreamWithOptions(ctx, onChunk, false)
}

// sendMessageStreamNoTools 向大模型发送禁用工具的纯文本总结请求（用于步数上限软着陆或异常恢复）。
func (a *Agent) sendMessageStreamNoTools(ctx context.Context, onChunk func(string)) (*Message, error) {
	return a.sendMessageStreamWithOptions(ctx, onChunk, true)
}

func (a *Agent) sendMessageStreamWithOptions(ctx context.Context, onChunk func(string), disableTools bool) (*Message, error) {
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

	// 若启用了多模型路由器且配置了多个可用模型，按健康度选路并在 429/5xx/402/404/网络异常时自动故障转移。
	preferredModel := a.Model
	if a.Router != nil {
		role := "executor"
		if a.GetRunMode() == ModePlan {
			role = "planner"
		}
		if rm := strings.TrimSpace(a.Router.ModelForRole(role)); rm != "" {
			preferredModel = rm
		}
	}
	if a.Router != nil && a.Router.IsEnabled() && len(a.AvailableModels) > 1 {
		candidates := a.Router.PickCandidates(preferredModel, a.AvailableModels)
		if len(candidates) > 0 {
			prevModel := a.Model
			var lastErr error
			for idx, candidate := range candidates {
				if idx > 0 {
					reason := ""
					if lastErr != nil {
						reason = lastErr.Error()
					}
					cooldownSec := int(a.Router.cooldown.Seconds())
					a.RecordTrace(TraceEvent{
						Type:   "model_failover",
						Model:  candidate,
						Status: "switched",
						Detail: fmt.Sprintf("%s -> %s: %s", prevModel, candidate, reason),
					})
					if a.OnModelFailover != nil {
						a.OnModelFailover(FailoverEvent{
							FromModel:   prevModel,
							ToModel:     candidate,
							Reason:      reason,
							CooldownSec: cooldownSec,
							Timestamp:   time.Now(),
						})
					}
					a.emitEvent(EventFailover, FailoverEvent{
						FromModel:   prevModel,
						ToModel:     candidate,
						Reason:      reason,
						CooldownSec: cooldownSec,
						Timestamp:   time.Now(),
					})
					a.Model = candidate
					a.applyModelEndpointLocked(candidate)
				} else if candidate != a.Model {
					// 主模型处于熔断冷却期时，直接切换至健康候选模型
					a.Model = candidate
					a.applyModelEndpointLocked(candidate)
				}

				baseURL, apiKey := a.resolveModelEndpoint(candidate)
				attempts := 1
				if idx == len(candidates)-1 {
					attempts = llmMaxAttempts
				}
				candStart := time.Now()
				var lastElapsed time.Duration
				for attempt := 0; attempt < attempts; attempt++ {
					if attempt > 0 {
						backoff := time.Duration(attempt) * llmRetryBase
						reason := ""
						if lastErr != nil {
							reason = truncLong(lastErr.Error(), 160)
						}
						a.emitEvent(EventRetry, RetryEventData{
							Model:       candidate,
							Attempt:     attempt,
							MaxAttempts: attempts - 1,
							DelayMs:     backoff.Milliseconds(),
							ElapsedMs:   lastElapsed.Milliseconds(),
							Reason:      reason,
						})
						log.Warn("LLM 请求失败，准备重试", "model", candidate, "attempt", attempt+1, "backoff", backoff, "err", lastErr)
						select {
						case <-ctx.Done():
							reqErr = ctx.Err()
							return nil, reqErr
						case <-time.After(backoff):
						}
					}
					attemptStart := time.Now()
					msg, u, emitted, err := a.sendMessageOnceForTarget(ctx, candidate, baseURL, apiKey, onChunk, false, disableTools)
					usage = u
					if err == nil {
						a.Router.RecordSuccess(candidate, time.Since(candStart))
						return msg, nil
					}
					if !emitted && isMediaUnsupportedError(err) && a.hasImageAttachments() {
						log.Warn("当前模型不支持图片输入，自动降级为纯文本附件说明重试", "model", candidate, "err", err)
						msg2, u2, emitted2, err2 := a.sendMessageOnceForTarget(ctx, candidate, baseURL, apiKey, onChunk, true, disableTools)
						usage = u2
						if err2 == nil {
							a.Router.RecordSuccess(candidate, time.Since(candStart))
							return msg2, nil
						}
						err = err2
						msg = msg2
						emitted = emitted2
					}
					lastErr = err
					lastElapsed = time.Since(attemptStart)
					if emitted || !isFailoverEligible(err) {
						reqErr = err
						return msg, err
					}
					if attempt+1 >= attempts || !isRetryable(err) {
						break
					}
				}
				a.Router.RecordFailure(candidate, lastErr)
				prevModel = candidate
			}
			reqErr = fmt.Errorf("所有候选模型均失败: %w", lastErr)
			return nil, reqErr
		}
	}

	var lastErr error
	var lastElapsed time.Duration
	for attempt := 0; attempt < llmMaxAttempts; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * llmRetryBase
			reason := ""
			if lastErr != nil {
				reason = truncLong(lastErr.Error(), 160)
			}
			a.emitEvent(EventRetry, RetryEventData{
				Model:       a.Model,
				Attempt:     attempt,
				MaxAttempts: llmMaxAttempts - 1,
				DelayMs:     backoff.Milliseconds(),
				ElapsedMs:   lastElapsed.Milliseconds(),
				Reason:      reason,
			})
			log.Warn("LLM 请求失败，准备重试", "attempt", attempt+1, "backoff", backoff, "err", lastErr)
			select {
			case <-ctx.Done():
				reqErr = ctx.Err()
				return nil, reqErr
			case <-time.After(backoff):
			}
		}
		attemptStart := time.Now()
		msg, u, emitted, err := a.sendMessageOnce(ctx, onChunk, false, disableTools)
		usage = u
		if err == nil {
			return msg, nil
		}
		if !emitted && isMediaUnsupportedError(err) && a.hasImageAttachments() {
			log.Warn("当前模型不支持图片输入，自动降级为纯文本附件说明重试", "err", err)
			msg2, u2, emitted2, err2 := a.sendMessageOnce(ctx, onChunk, true, disableTools)
			usage = u2
			if err2 == nil {
				return msg2, nil
			}
			err = err2
			msg = msg2
			emitted = emitted2
		}
		lastErr = err
		lastElapsed = time.Since(attemptStart)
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
func (a *Agent) sendMessageOnce(ctx context.Context, onChunk func(string), stripImages bool, disableTools bool) (*Message, Usage, bool, error) {
	return a.sendMessageOnceForTarget(ctx, a.Model, a.BaseUrl, a.ApiKey, onChunk, stripImages, disableTools)
}

func (a *Agent) sendMessageOnceForTarget(ctx context.Context, model, baseURL, apiKey string, onChunk func(string), stripImages bool, disableTools bool) (*Message, Usage, bool, error) {
	var usage Usage
	emitted := false

	var tools []ModelTool
	toolChoice := ""
	if !disableTools {
		tools = a.GetToolDefinitions()
		if len(tools) > 0 {
			toolChoice = "auto"
		}
	}

	requestData := CatRequest{
		Model:         model,
		Messages:      a.buildOpenAIMessages(stripImages),
		Tools:         tools,
		ToolChoice:    toolChoice,
		Stream:        true,
		StreamOptions: &StreamOptions{IncludeUsage: true},
	}
	jsonData, err := json.Marshal(requestData)
	if err != nil {
		return nil, usage, false, fmt.Errorf("序列化请求失败: %w", err)
	}

	url := buildOpenAIEndpoint(baseURL, "/v1/chat/completions")
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		log.Error("创建 LLM HTTP 请求失败", "model", model, "err", err)
		return nil, usage, false, &transportError{Msg: "模型请求地址配置异常，请检查服务配置", Raw: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := a.httpClient().Do(req)
	if err != nil {
		log.Warn("LLM 网络请求失败", "model", model, "err", err)
		return nil, usage, false, &transportError{Msg: formatFriendlyTransportError(err), Raw: err}
	}
	defer resp.Body.Close()

	// 严格检查 HTTP 状态码，记录原始响应至内部日志并向上层返回脱敏后的友好错误信息
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		rawMsg := strings.TrimSpace(string(errBody))
		if rawMsg == "" {
			rawMsg = resp.Status
		}
		log.Error("LLM API 返回错误", "status", resp.StatusCode, "body", truncate(rawMsg, 600))
		return nil, usage, false, &apiError{
			StatusCode: resp.StatusCode,
			Msg:        formatFriendlyAPIError(resp.StatusCode, rawMsg),
			RawMsg:     rawMsg,
		}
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
						a.emitEvent(EventReasoning, rDelta)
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
			log.Warn("读取 LLM 流式响应失败", "model", model, "err", err)
			return partial, usage, emitted, &transportError{Msg: formatFriendlyStreamError(err), Raw: err}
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
