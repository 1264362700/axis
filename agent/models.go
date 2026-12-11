package agent

import (
	"fmt"
	"strings"
)

// ModelEndpoint 描述一个可用模型及其可选自定义端点配置。
type ModelEndpoint struct {
	Model     string `json:"model"`
	BaseURL   string `json:"base_url,omitempty"`
	APIKey    string `json:"api_key,omitempty"`
	HasAPIKey bool   `json:"has_api_key,omitempty"`
	Custom    bool   `json:"custom,omitempty"`
}

func isFreeModelName(name string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(name)), "free")
}

// parseAvailableModels 从环境变量解析默认可用模型列表：
// 默认仅保留名称包含 "free" 的模型（不再注入付费模型预设）；
// 若配置中完全没有含 "free" 的模型但指定了 primary，则保留 primary 作为兜底。
func parseAvailableModels(primary, envList string) (string, []string) {
	primary = strings.TrimSpace(primary)
	seen := make(map[string]bool)
	var all []string
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && !seen[m] {
			seen[m] = true
			all = append(all, m)
		}
	}
	add(primary)
	for _, item := range strings.Split(envList, ",") {
		add(item)
	}

	var freeModels []string
	for _, m := range all {
		if isFreeModelName(m) {
			freeModels = append(freeModels, m)
		}
	}

	if len(freeModels) > 0 {
		selected := freeModels[0]
		if isFreeModelName(primary) {
			selected = primary
		}
		return selected, freeModels
	}
	if primary != "" {
		return primary, []string{primary}
	}
	return "", nil
}

// AddModel 手动添加一个模型及其自定义端点 URL / APIKey（不受 free 过滤限制）。
func (a *Agent) AddModel(ep ModelEndpoint) error {
	model := strings.TrimSpace(ep.Model)
	if model == "" {
		return fmt.Errorf("模型名称不能为空")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/")
	if baseURL != "" {
		low := strings.ToLower(baseURL)
		if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
			return fmt.Errorf("模型 URL 必须以 http:// 或 https:// 开头")
		}
	}
	apiKey := strings.TrimSpace(ep.APIKey)

	a.runMu.Lock()
	defer a.runMu.Unlock()

	if a.modelEndpoints == nil {
		a.modelEndpoints = make(map[string]ModelEndpoint)
	}
	stored := ModelEndpoint{
		Model:     model,
		BaseURL:   baseURL,
		APIKey:    apiKey,
		HasAPIKey: apiKey != "",
		Custom:    true,
	}
	a.modelEndpoints[model] = stored

	found := false
	for _, m := range a.AvailableModels {
		if m == model {
			found = true
			break
		}
	}
	if !found {
		a.AvailableModels = append(a.AvailableModels, model)
	}

	if a.Model == "" {
		a.Model = model
	}
	if a.Model == model {
		a.applyModelEndpointLocked(model)
	}
	return nil
}

// SetModel 运行时切换推理模型（自动加入可选列表，并切换对应自定义端点或还原默认端点）。
func (a *Agent) SetModel(model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return fmt.Errorf("模型名称不能为空")
	}
	a.runMu.Lock()
	defer a.runMu.Unlock()

	a.Model = model
	found := false
	for _, m := range a.AvailableModels {
		if m == model {
			found = true
			break
		}
	}
	if !found {
		a.AvailableModels = append([]string{model}, a.AvailableModels...)
	}

	a.applyModelEndpointLocked(model)
	return nil
}

func (a *Agent) applyModelEndpointLocked(model string) {
	if ep, ok := a.modelEndpoints[model]; ok && (ep.BaseURL != "" || ep.APIKey != "") {
		if !a.usingCustomEndpoint {
			a.defaultBaseURL = a.BaseUrl
			a.defaultAPIKey = a.ApiKey
		}
		if ep.BaseURL != "" {
			a.BaseUrl = ep.BaseURL
		} else {
			a.BaseUrl = a.defaultBaseURL
		}
		if ep.APIKey != "" {
			a.ApiKey = ep.APIKey
		} else {
			a.ApiKey = a.defaultAPIKey
		}
		a.usingCustomEndpoint = true
		return
	}

	if a.usingCustomEndpoint {
		a.BaseUrl = a.defaultBaseURL
		a.ApiKey = a.defaultAPIKey
		a.usingCustomEndpoint = false
	}
}

// RemoveModel 从可用列表与自定义端点中移除非当前使用的模型。
func (a *Agent) RemoveModel(model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	a.runMu.Lock()
	defer a.runMu.Unlock()

	if a.Model == model {
		return false
	}
	removed := false
	next := make([]string, 0, len(a.AvailableModels))
	for _, m := range a.AvailableModels {
		if m == model {
			removed = true
			continue
		}
		next = append(next, m)
	}
	a.AvailableModels = next
	if a.modelEndpoints != nil {
		if _, ok := a.modelEndpoints[model]; ok {
			delete(a.modelEndpoints, model)
			removed = true
		}
	}
	return removed
}

// GetModels 返回可用模型列表副本。
func (a *Agent) GetModels() []string {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	out := make([]string, len(a.AvailableModels))
	copy(out, a.AvailableModels)
	return out
}

// GetModelEndpoints 返回所有模型及脱敏后的端点配置（绝不返回 APIKey 明文）。
func (a *Agent) GetModelEndpoints() []ModelEndpoint {
	a.runMu.Lock()
	defer a.runMu.Unlock()

	out := make([]ModelEndpoint, 0, len(a.AvailableModels))
	for _, m := range a.AvailableModels {
		if ep, ok := a.modelEndpoints[m]; ok {
			out = append(out, ModelEndpoint{
				Model:     ep.Model,
				BaseURL:   ep.BaseURL,
				HasAPIKey: ep.HasAPIKey || ep.APIKey != "",
				Custom:    ep.Custom,
			})
			continue
		}
		out = append(out, ModelEndpoint{
			Model:   m,
			BaseURL: a.defaultBaseURL,
		})
	}
	return out
}
