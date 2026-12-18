package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/charmbracelet/log"
)

// HookEvent 定义声明式生命周期钩子触发点。
type HookEvent string

const (
	HookSessionStart HookEvent = "SessionStart"
	HookPreToolUse   HookEvent = "PreToolUse"
	HookPostToolUse  HookEvent = "PostToolUse"
	HookStop         HookEvent = "Stop"
)

// HookRule 描述一条确定性外部脚本钩子规则。
type HookRule struct {
	Matcher    string `json:"matcher,omitempty"`
	Command    string `json:"command"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
}

// HooksConfig 为 .goagent/hooks.json 的配置结构。
type HooksConfig struct {
	Hooks map[HookEvent][]HookRule `json:"hooks"`
}

// HookResult 记录钩子执行结果。
type HookResult struct {
	Blocked bool
	Reason  string
	Output  string
}

// HookEngine 负责加载与执行声明式生命周期钩子（仅限宿主 Profile）。
type HookEngine struct {
	WorkDir string
	Config  *HooksConfig
}

// LoadHooksConfig 按全局 ~/.goagent/hooks.json -> 项目 <workDir>/.goagent/hooks.json 顺序合并加载。
func LoadHooksConfig(workDir string) *HooksConfig {
	merged := &HooksConfig{
		Hooks: make(map[HookEvent][]HookRule),
	}
	var paths []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths, filepath.Join(home, ".goagent", "hooks.json"))
	}
	if strings.TrimSpace(workDir) != "" {
		paths = append(paths, filepath.Join(workDir, ".goagent", "hooks.json"))
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var cfg HooksConfig
		if err := json.Unmarshal(data, &cfg); err != nil {
			log.Warn("解析 hooks.json 失败，已跳过", "path", p, "err", err)
			continue
		}
		for ev, rules := range cfg.Hooks {
			merged.Hooks[ev] = append(merged.Hooks[ev], rules...)
		}
	}
	return merged
}

// NewHookEngine 创建钩子引擎。
func NewHookEngine(workDir string, cfg *HooksConfig) *HookEngine {
	if cfg == nil {
		cfg = &HooksConfig{Hooks: make(map[HookEvent][]HookRule)}
	}
	return &HookEngine{
		WorkDir: workDir,
		Config:  cfg,
	}
}

// Run 按顺序执行匹配指定事件与目标名的钩子规则。
// PreToolUse 下若钩子返回非 0 退出码，则 Blocked=true 并返回 stderr 作为拦截原因。
func (e *HookEngine) Run(ctx context.Context, event HookEvent, targetName, payloadJSON string) (HookResult, error) {
	if e == nil || e.Config == nil || len(e.Config.Hooks) == 0 {
		return HookResult{}, nil
	}
	rules := e.Config.Hooks[event]
	if len(rules) == 0 {
		return HookResult{}, nil
	}

	var outputs []string
	for _, rule := range rules {
		if strings.TrimSpace(rule.Command) == "" {
			continue
		}
		if rule.Matcher != "" {
			matched, err := regexp.MatchString(rule.Matcher, targetName)
			if err != nil || !matched {
				continue
			}
		}

		timeout := time.Duration(rule.TimeoutSec) * time.Second
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
		hCtx, cancel := context.WithTimeout(ctx, timeout)

		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(hCtx, "cmd", "/c", rule.Command)
		} else {
			cmd = exec.CommandContext(hCtx, "sh", "-c", rule.Command)
		}
		if strings.TrimSpace(e.WorkDir) != "" {
			cmd.Dir = e.WorkDir
		}
		if payloadJSON != "" {
			cmd.Stdin = strings.NewReader(payloadJSON)
		}

		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		cancel()

		outStr := truncateHookOutput(strings.TrimSpace(stdout.String()))
		errStr := truncateHookOutput(strings.TrimSpace(stderr.String()))
		if outStr != "" {
			outputs = append(outputs, outStr)
		}

		if err != nil {
			if event == HookPreToolUse {
				reason := errStr
				if reason == "" {
					reason = err.Error()
				}
				return HookResult{
					Blocked: true,
					Reason:  reason,
					Output:  strings.Join(outputs, "\n"),
				}, nil
			}
			log.Warn("生命周期 Hook 执行返回非零状态", "event", event, "tool", targetName, "err", err, "stderr", errStr)
		}
	}

	return HookResult{
		Output: strings.Join(outputs, "\n"),
	}, nil
}

func truncateHookOutput(s string) string {
	const maxBytes = 4096
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "...(truncated)"
}
