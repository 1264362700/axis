package bootstrap

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/log"
)

// ToolsConfig 工具开关配置（tools_config.json）。
//
//	{
//	  "disabled": ["weather", "search"],
//	  "risky": ["run_command", "write_file"]
//	}
type ToolsConfig struct {
	// Disabled 要禁用的工具名（注册阶段直接跳过，无需重编译）。
	Disabled []string `json:"disabled"`
	// Risky 需人工确认的工具名单；非 nil 时整体覆盖默认高风险名单（空数组 = 全部自动放行）。
	Risky *[]string `json:"risky"`
}

// LoadToolsConfig 按顺序查找并加载工具开关配置：
//  1. 显式路径（explicitPath 非空时）
//  2. <workDir>/tools_config.json
//  3. ~/.goagent/tools_config.json
//
// 都不存在或解析失败时返回空配置（不禁用、不覆盖风险名单）。
func LoadToolsConfig(workDir, explicitPath string) *ToolsConfig {
	for _, p := range toolsConfigCandidates(workDir, explicitPath) {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var cfg ToolsConfig
		if err := json.Unmarshal(data, &cfg); err != nil {
			log.Warn("工具开关配置解析失败，已忽略", "path", p, "err", err)
			continue
		}
		log.Info("已加载工具开关配置", "path", p, "disabled", len(cfg.Disabled), "riskyOverride", cfg.Risky != nil)
		return &cfg
	}
	return &ToolsConfig{}
}

func toolsConfigCandidates(workDir, explicitPath string) []string {
	var out []string
	if explicitPath != "" {
		out = append(out, explicitPath)
	}
	if workDir == "" {
		if cwd, err := os.Getwd(); err == nil {
			workDir = cwd
		}
	}
	if workDir != "" {
		out = append(out, filepath.Join(workDir, "tools_config.json"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		out = append(out, filepath.Join(home, ".goagent", "tools_config.json"))
	}
	return out
}

// IsDisabled 判断工具是否被配置禁用（名字不区分大小写）。
func (c *ToolsConfig) IsDisabled(name string) bool {
	for _, n := range c.Disabled {
		if strings.EqualFold(strings.TrimSpace(n), name) {
			return true
		}
	}
	return false
}
