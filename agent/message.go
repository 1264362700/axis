package agent

// Attachment 多模态附件（图片/文件）。
type Attachment struct {
	Name    string `json:"name"`    // 原始文件名
	Mime    string `json:"mime"`    // MIME 类型，如 image/png
	Path    string `json:"-"`       // 本地保存路径，不序列化
	Base64  string `json:"base64"`  // data URI，如 data:image/png;base64,xxxx
}

type Message struct {
	Role        string       `json:"role"`
	Message     string       `json:"content,omitempty"`
	Reasoning   string       `json:"reasoning,omitempty"`
	Attachments []Attachment `json:"attachments,omitempty"`
	ToolCalls   []ToolCall   `json:"tool_calls,omitempty"`
	ToolCallID  string       `json:"tool_call_id,omitempty"`
}
