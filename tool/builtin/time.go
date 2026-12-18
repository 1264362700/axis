package builtin

import (
    "agent/tool"
    "context"
    "time"
)

type Time struct {
}

func (t *Time) Definition() tool.ToolDefinition {
    return tool.ToolDefinition{
        Name:        "Time",
        Description: "获取当前的真实北京时间、日期和星期几。当用户询问今天几号、现在几点、今年是哪一年或涉及时间计算时必须调用此工具。",
        Parameters: map[string]any{
            "type":       "object",
            "properties": map[string]any{},
        },
    }

}

func (t *Time) Execute(ctx context.Context, argument string) (string, error) {
    timeStr := time.Now()
    return timeStr.Format("2006-01-02 15:04:05"), nil
}
