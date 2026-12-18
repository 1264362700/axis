package bootstrap

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	agent2 "agent/agent"
	"agent/tool/builtin"
	"agent/tool"

	"github.com/charmbracelet/log"
	"github.com/joho/godotenv"
)

const (
	// ProfileWeb 受控沙箱模式：锁死工作区目录、禁用通用 Shell 与 OS 工具。
	ProfileWeb = "web"
	// ProfileCLI 开发者终端宿主模式：全机路径、系统 Shell、OS 工具与管道自动化。
	ProfileCLI = "cli"
	// ProfileDesktop 桌面工作站宿主模式：全机路径、系统 Shell 与 OS 工具。
	ProfileDesktop = "desktop"
	// ProfileHost 通用宿主模式别名（兼容既有调用与测试）。
	ProfileHost = "host"
)

func isHostProfile(profile string) bool {
	return profile == ProfileHost || profile == ProfileCLI || profile == ProfileDesktop
}

// Options 控制 Agent 统一装配的可选开关。
type Options struct {
	Profile          string
	WorkDir          string
	EnableMemory     bool
	EnableRAG        bool
	EnableMultiAgent bool
	EnableMCP        bool
	AllowShell       bool
	UnrestrictedFS   bool
}

// WebOptions 返回 Web 服务使用的安全沙箱配置。
func WebOptions() Options {
	return Options{
		Profile:          ProfileWeb,
		EnableMemory:     true,
		EnableRAG:        true,
		EnableMultiAgent: true,
		EnableMCP:        true,
		AllowShell:       false,
		UnrestrictedFS:   false,
	}
}

// HostOptions 返回通用宿主配置（兼容别名）。
func HostOptions() Options {
	return Options{
		Profile:          ProfileHost,
		EnableMemory:     true,
		EnableRAG:        true,
		EnableMultiAgent: true,
		EnableMCP:        true,
		AllowShell:       true,
		UnrestrictedFS:   true,
	}
}

// CLIOptions 返回 CLI 终端宿主配置。
func CLIOptions() Options {
	o := HostOptions()
	o.Profile = ProfileCLI
	return o
}

// DesktopOptions 返回桌面端宿主配置。
func DesktopOptions() Options {
	o := HostOptions()
	o.Profile = ProfileDesktop
	return o
}

// DefaultOptions 保持兼容，默认返回 Web 安全配置。
func DefaultOptions() Options {
	return WebOptions()
}

// NewAgent 按 Profile 装配 Agent、记忆、RAG、多智能体、MCP 与对应工具集。
func NewAgent(ctx context.Context, opts Options) (*agent2.Agent, error) {
	_ = godotenv.Load()

	profile := opts.Profile
	if profile == "" {
		profile = ProfileWeb
	}

	ag := agent2.NewAgent()
	ag.Profile = profile
	if err := ag.EnableModelStore(""); err != nil {
		log.Warn("模型持久化配置加载失败，将仅使用环境变量模型配置", "err", err)
	}
	if opts.WorkDir != "" {
		ag.WorkDir = opts.WorkDir
	}
	if os.Getenv("SYSTEM_PROMPT") == "" {
		_ = ag.SetSystemPrompt(agent2.ComposeSystemPrompt(ag.WorkDir))
	}

	toolsCfg := LoadToolsConfig(ag.WorkDir, os.Getenv("TOOLS_CONFIG"))

	if opts.EnableMemory {
		if err := ag.EnableMemorySupport(""); err != nil {
			log.Warn("记忆功能初始化失败，将以无记忆模式运行", "err", err)
		}
	}

	if opts.EnableRAG {
		ragCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		if err := ag.EnableRAGSupport(ragCtx, ""); err != nil {
			log.Warn("RAG 初始化失败，将以无知识库模式运行", "err", err)
		}
		cancel()
	}

	if opts.EnableMCP {
		if cmd := os.Getenv("MCP_COMMAND"); cmd != "" {
			args := strings.Fields(os.Getenv("MCP_ARGS"))
			if err := ag.EnableMCP(cmd, args...); err != nil {
				log.Warn("MCP 接入失败，将以无 MCP 工具模式运行", "err", err)
			} else {
				log.Info("MCP 工具已接入")
			}
		}
		if cfgs := agent2.LoadMCPConfigs(ag.WorkDir); len(cfgs) > 0 {
			n := ag.EnableMCPServers(cfgs)
			log.Info("已从 mcp.json 加载 MCP 服务", "connected", n, "configured", len(cfgs))
		}
	}

	sandbox := builtin.NewFileSandbox(ag.WorkDir)
	sandbox.Unrestricted = opts.UnrestrictedFS || isHostProfile(profile)
	ag.UndoLastFileChange = sandbox.History.UndoLast

	runCmd := builtin.NewRunCommand(ag.WorkDir)
	runCmd.AllowShell = opts.AllowShell || isHostProfile(profile)
	runCmd.Unrestricted = sandbox.Unrestricted

	gitInspect := &builtin.GitInspect{WorkDir: ag.WorkDir}
	sysInspect := &builtin.SysInspect{WorkDir: ag.WorkDir}

	ag.ChangeWorkDir = func(dir string) (string, error) {
		target := strings.TrimSpace(dir)
		if target == "" {
			return "", fmt.Errorf("目录不能为空")
		}
		if target == "~" || strings.HasPrefix(target, "~/") || strings.HasPrefix(target, `~\`) {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				if target == "~" {
					target = home
				} else {
					target = filepath.Join(home, target[2:])
				}
			}
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(ag.WorkDir, target)
		}
		abs, err := filepath.Abs(target)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(abs)
		if err != nil || !info.IsDir() {
			return "", fmt.Errorf("目标不是有效目录: %s", abs)
		}
		ag.WorkDir = abs
		sandbox.WorkDir = abs
		runCmd.WorkDir = abs
		gitInspect.WorkDir = abs
		sysInspect.WorkDir = abs
		if os.Getenv("SYSTEM_PROMPT") == "" {
			_ = ag.SetSystemPrompt(agent2.ComposeSystemPrompt(abs))
		}
		ag.EnableExperiences("", abs)
		ag.EnableSkills()
		if ag.ToolCache != nil {
			ag.ToolCache.InvalidateAll("chdir")
		}
		return abs, nil
	}

	standardTools := []tool.Tool{
		&builtin.Time{},
		&builtin.ListDir{FileSandbox: sandbox},
		&builtin.ReadFile{FileSandbox: sandbox},
		&builtin.WriteFile{FileSandbox: sandbox},
		&builtin.EditFile{FileSandbox: sandbox},
		&builtin.MultiEdit{FileSandbox: sandbox},
		&builtin.MoveFile{FileSandbox: sandbox},
		&builtin.CopyFile{FileSandbox: sandbox},
		&builtin.DeleteFile{FileSandbox: sandbox},
		&builtin.Mkdir{FileSandbox: sandbox},
		&builtin.FileInfo{FileSandbox: sandbox},
		&builtin.GrepSearch{FileSandbox: sandbox},
		&builtin.FindFiles{FileSandbox: sandbox},
		gitInspect,
		agent2.NewUpdateStepsTool(ag),
		agent2.NewExitPlanModeTool(ag),
		agent2.NewAskUserTool(ag),
		&builtin.HttpClient{},
		&builtin.HttpRequest{},
		&builtin.Search{},
		runCmd,
	}

	if runCmd.AllowShell {
		standardTools = append(standardTools,
			agent2.NewRunBackgroundTaskTool(ag),
			agent2.NewManageTaskTool(ag),
		)
	}

	if isHostProfile(profile) {
		standardTools = append(standardTools,
			sysInspect,
			&builtin.Clipboard{},
			&builtin.OpenTarget{},
		)
	}

	for _, t := range standardTools {
		if toolsCfg.IsDisabled(t.Definition().Name) {
			log.Info("工具已被配置禁用，跳过注册", "tool", t.Definition().Name)
			continue
		}
		if err := ag.Register(t); err != nil {
			log.Warn("注册插件失败", "tool", t.Definition().Name, "err", err)
		}
	}

	if toolsCfg.Risky != nil {
		ag.SetRiskyTools(*toolsCfg.Risky)
		log.Info("高风险工具名单已按配置覆盖", "count", len(*toolsCfg.Risky))
	}

	if opts.EnableMultiAgent {
		if err := ag.EnableMultiAgent(); err != nil {
			log.Warn("多智能体初始化失败", "err", err)
		}
	}

	ag.EnableSkills()
	ag.EnableExperiences("", ag.WorkDir)
	ag.EnableModelFailover(60 * time.Second)
	if isHostProfile(profile) {
		ag.Hooks = agent2.NewHookEngine(ag.WorkDir, agent2.LoadHooksConfig(ag.WorkDir))
	}

	log.Info("[SECURITY] Agent 权限边界已装配",
		"profile", profile,
		"work_dir", ag.WorkDir,
		"unrestricted_fs", sandbox.Unrestricted,
		"allow_shell", runCmd.AllowShell,
		"permission_mode", ag.GetPermissionMode(),
	)

	return ag, nil
}
