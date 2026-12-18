package agent

import (
	"agent/internal/platform"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// RiskL0Safe 安全只读操作，自动放行。
	RiskL0Safe = "L0_SAFE"
	// RiskL1Elevated 可控高风险：Ask 需审批（可记住）、Auto 自动放行、ReadOnly 拦截。
	RiskL1Elevated = "L1_ELEVATED"
	// RiskL2Critical 极高危操作：即使 Auto 模式也强制逐次审批，禁止记住。
	RiskL2Critical = "L2_CRITICAL"
	// RiskL3Forbidden 绝对禁区：任何模式均硬拦截。
	RiskL3Forbidden = "L3_FORBIDDEN"
)

// PolicyDecision 描述单次工具调用的风控判定结果。
type PolicyDecision struct {
	Tier              string `json:"tier"`
	Reason            string `json:"reason"`
	AllowSessionTrust bool   `json:"allow_session_trust"`
	ScopeKey          string `json:"scope_key,omitempty"`
}

// EvaluateToolPolicy 按“工具 + 参数作用域（路径/命令）”判定四级风险。
func EvaluateToolPolicy(workDir string, call ToolCall, customRisky map[string]bool) PolicyDecision {
	name := call.Function.Name
	args := parseArgsMap(call.Function.Arguments)

	switch name {
	case "read_file", "list_dir", "grep_search", "find_files", "file_info":
		p := strArg(args, "path")
		if isForbiddenCredentialPath(p) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "禁止读取私钥或核心系统凭据路径",
			}
		}
		if name == "read_file" && isSensitiveEnvOrSecretFile(p) {
			return PolicyDecision{
				Tier:   RiskL2Critical,
				Reason: "读取敏感环境变量/密钥文件，需强制逐次审批",
			}
		}
		if p != "" && !isInsideWorkDir(workDir, p) {
			return PolicyDecision{
				Tier:              RiskL1Elevated,
				Reason:            "访问工作区以外的本机路径",
				AllowSessionTrust: true,
				ScopeKey:          name + ":outside",
			}
		}
		return PolicyDecision{Tier: RiskL0Safe, Reason: "工作区内只读操作"}

	case "write_file", "edit_file", "mkdir":
		p := strArg(args, "path")
		if isForbiddenCredentialPath(p) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "禁止修改私钥或核心系统凭据路径",
			}
		}
		if p != "" && !isInsideWorkDir(workDir, p) {
			return PolicyDecision{
				Tier:   RiskL2Critical,
				Reason: "在工作区以外写入或修改文件，需强制逐次审批",
			}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "工作区内文件写入/修改",
			AllowSessionTrust: true,
			ScopeKey:          name + ":workspace",
		}

	case "move_file":
		src := strArg(args, "source")
		dst := strArg(args, "destination")
		if isForbiddenCredentialPath(src) || isForbiddenCredentialPath(dst) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "禁止移动或覆盖私钥及核心系统凭据路径",
			}
		}
		if (src != "" && !isInsideWorkDir(workDir, src)) || (dst != "" && !isInsideWorkDir(workDir, dst)) {
			return PolicyDecision{
				Tier:   RiskL2Critical,
				Reason: "跨出工作区边界移动或重命名文件，需强制逐次审批",
			}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "工作区内文件移动/重命名",
			AllowSessionTrust: true,
			ScopeKey:          "move_file:workspace",
		}

	case "copy_file":
		src := strArg(args, "source")
		dst := strArg(args, "destination")
		if isForbiddenCredentialPath(src) || isForbiddenCredentialPath(dst) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "禁止复制私钥或核心系统凭据路径",
			}
		}
		if isSensitiveEnvOrSecretFile(src) || (dst != "" && !isInsideWorkDir(workDir, dst)) {
			return PolicyDecision{
				Tier:   RiskL2Critical,
				Reason: "复制敏感环境变量文件或向工作区外复制，需强制逐次审批",
			}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "工作区内文件复制",
			AllowSessionTrust: true,
			ScopeKey:          "copy_file:workspace",
		}

	case "multi_edit":
		paths := multiEditPaths(args)
		for _, p := range paths {
			if isForbiddenCredentialPath(p) {
				return PolicyDecision{
					Tier:   RiskL3Forbidden,
					Reason: "禁止批量修改私钥或核心系统凭据路径",
				}
			}
		}
		for _, p := range paths {
			if p != "" && !isInsideWorkDir(workDir, p) {
				return PolicyDecision{
					Tier:   RiskL2Critical,
					Reason: "批量编辑包含工作区以外的文件，需强制逐次审批",
				}
			}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "工作区内跨文件批量编辑",
			AllowSessionTrust: true,
			ScopeKey:          "multi_edit:workspace",
		}

	case "http_request":
		method := strings.ToUpper(strings.TrimSpace(strArg(args, "method")))
		if method == "" || method == "GET" || method == "HEAD" || method == "OPTIONS" {
			return PolicyDecision{Tier: RiskL0Safe, Reason: "只读 HTTP 请求"}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "发起带副作用的 HTTP 请求: " + method,
			AllowSessionTrust: true,
			ScopeKey:          "http_request:write",
		}

	case "delete_file":
		p := strArg(args, "path")
		if isForbiddenCredentialPath(p) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "禁止删除系统或凭据关键文件",
			}
		}
		return PolicyDecision{
			Tier:   RiskL2Critical,
			Reason: "删除文件属于不可逆操作，需强制逐次审批",
		}

	case "run_command", "run_background_task":
		cmd := strings.TrimSpace(strArg(args, "command"))
		cmdArgs := strings.TrimSpace(strArg(args, "args"))
		dec := evaluateCommandPolicy(cmd, cmdArgs)
		if bypass, ok := args["bypass_sandbox"].(bool); ok && bypass && dec.Tier != RiskL3Forbidden {
			if dec.Tier == RiskL0Safe {
				dec.Tier = RiskL1Elevated
				dec.AllowSessionTrust = true
				dec.ScopeKey = name + ":bypass_sandbox"
			}
			dec.Reason += "（申请绕过沙箱执行）"
		}
		return dec

	case "manage_task":
		act := strings.ToLower(strings.TrimSpace(strArg(args, "action")))
		if act == "list" || act == "status" || act == "" {
			return PolicyDecision{Tier: RiskL0Safe, Reason: "查询后台任务状态与日志"}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "向后台任务发送输入或终止任务",
			AllowSessionTrust: true,
			ScopeKey:          "manage_task:" + act,
		}

	case "exit_plan_mode", "ask_user_question":
		return PolicyDecision{Tier: RiskL0Safe, Reason: "交互式规划审批或结构化澄清"}

	case "open_target":
		return PolicyDecision{
			Tier:   RiskL2Critical,
			Reason: "调用系统默认程序打开外部文件或 URL",
		}

	case "clipboard":
		if strings.EqualFold(strArg(args, "action"), "write") {
			return PolicyDecision{
				Tier:   RiskL2Critical,
				Reason: "写入系统剪贴板需逐次审批",
			}
		}
		return PolicyDecision{Tier: RiskL0Safe, Reason: "读取系统剪贴板"}

	case "run_skill_script":
		skillName := strings.TrimSpace(strArg(args, "name"))
		script := strings.TrimSpace(strArg(args, "script"))
		if strings.Contains(script, "..") || filepath.IsAbs(script) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "禁止通过路径穿越或绝对路径执行技能脚本",
			}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            fmt.Sprintf("执行技能脚本 %s/%s", skillName, script),
			AllowSessionTrust: true,
			ScopeKey:          "run_skill_script:" + skillName,
		}
	}

	if customRisky != nil && customRisky[name] {
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "工具在自定义高风险名单中",
			AllowSessionTrust: true,
			ScopeKey:          name,
		}
	}
	return PolicyDecision{Tier: RiskL0Safe, Reason: "常规低风险工具"}
}

func evaluateCommandPolicy(cmd, cmdArgs string) PolicyDecision {
	bin := strings.TrimSpace(cmd)
	if fields := strings.Fields(bin); len(fields) > 0 {
		bin = fields[0]
	}
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(bin), ".exe"))
	full := strings.ToLower(strings.TrimSpace(cmd + " " + cmdArgs))

	// L3 绝对禁区
	switch base {
	case "format", "mkfs", "fdisk", "diskpart", "shutdown", "reboot", "halt", "poweroff", "sudo", "runas", "su":
		return PolicyDecision{
			Tier:   RiskL3Forbidden,
			Reason: "高危系统管理或提权命令已被硬拦截: " + base,
		}
	}
	forbiddenPatterns := []string{
		"rm -rf /", "rm -rf /*", "rm -fr /", "dd if=", ":(){:|:&};:",
		"remove-item c:\\", "del /f /s /q c:\\", "rd /s /q c:\\",
		"| sh", "| bash", "| zsh", "| iex", "invoke-expression",
	}
	for _, pat := range forbiddenPatterns {
		if strings.Contains(full, pat) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "检测到危险破坏或远程执行模式: " + pat,
			}
		}
	}

	// L2 极高危（Shell 解释器与破坏性 Git 操作）
	switch base {
	case "powershell", "pwsh", "cmd", "sh", "bash", "zsh", "python", "python3", "node":
		return PolicyDecision{
			Tier:   RiskL2Critical,
			Reason: "调用通用 Shell/脚本解释器，需强制逐次审批",
		}
	}
	if base == "git" && (strings.Contains(full, " push") || strings.Contains(full, "reset --hard") || strings.Contains(full, "clean -fd")) {
		return PolicyDecision{
			Tier:   RiskL2Critical,
			Reason: "执行远程推送或强力重置 Git 操作，需强制逐次审批",
		}
	}

	// L1 可控开发命令（按命令名作用域支持记住）
	scope := "run_command:" + base
	return PolicyDecision{
		Tier:              RiskL1Elevated,
		Reason:            "执行终端命令: " + base,
		AllowSessionTrust: true,
		ScopeKey:          scope,
	}
}

func parseArgsMap(raw string) map[string]interface{} {
	var m map[string]interface{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &m)
	}
	return m
}

func strArg(m map[string]interface{}, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

func multiEditPaths(args map[string]interface{}) []string {
	if args == nil {
		return nil
	}
	rawFiles, ok := args["files"].([]interface{})
	if !ok || len(rawFiles) == 0 {
		if p := strArg(args, "path"); p != "" {
			return []string{p}
		}
		return nil
	}
	out := make([]string, 0, len(rawFiles))
	for _, item := range rawFiles {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if p := strArg(m, "path"); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func isInsideWorkDir(workDir, p string) bool {
	if strings.TrimSpace(p) == "" {
		return true
	}
	p = platform.ExpandHome(p)
	if workDir == "" {
		var err error
		workDir, err = os.Getwd()
		if err != nil {
			return false
		}
	}
	absRoot, err := filepath.Abs(workDir)
	if err != nil {
		return false
	}
	var targetAbs string
	if filepath.IsAbs(p) {
		targetAbs, err = filepath.Abs(p)
	} else {
		targetAbs, err = filepath.Abs(filepath.Join(absRoot, p))
	}
	if err != nil {
		return false
	}
	return platform.IsSubPath(absRoot, targetAbs)
}

func isForbiddenCredentialPath(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	norm := strings.ToLower(filepath.ToSlash(platform.ExpandHome(p)))
	forbiddenMarkers := []string{
		"/.ssh/id_",
		"/.ssh/pem",
		"/.aws/credentials",
		"/.gnupg/",
		"/etc/shadow",
		"/etc/sudoers",
		"/windows/system32/config/sam",
	}
	for _, m := range forbiddenMarkers {
		if strings.Contains(norm, m) {
			return true
		}
	}
	return false
}

func isSensitiveEnvOrSecretFile(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	base := strings.ToLower(filepath.Base(p))
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return true
	}
	for _, kw := range []string{"secret", "credential", "private_key", "id_rsa", "id_ed25519"} {
		if strings.Contains(base, kw) {
			return true
		}
	}
	return false
}
