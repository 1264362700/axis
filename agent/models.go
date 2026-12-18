package agent

import (
	"agent/internal/platform"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ModelStoreData 是持久化到 ~/.goagent/models.json 的模型配置结构。
type ModelStoreData struct {
	Current   string          `json:"current,omitempty"`
	Models    []string        `json:"models,omitempty"`
	Endpoints []ModelEndpoint `json:"endpoints,omitempty"`
}

// ModelEndpoint 描述一个可用模型及其可选自定义端点配置。
type ModelEndpoint struct {
	Model     string `json:"model"`
	BaseURL   string `json:"base_url,omitempty"`
	APIKey    string `json:"api_key,omitempty"`
	HasAPIKey bool   `json:"has_api_key,omitempty"`
	Custom    bool   `json:"custom,omitempty"`
}

// parseAvailableModels 从环境变量解析默认可用模型列表：
// 保留 primary 与 envList 中的全部非空模型（去重保序）；
// 优先选中 primary，若 primary 为空则回退列表首个模型。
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

	if len(all) == 0 {
		return "", nil
	}
	if primary != "" {
		return primary, all
	}
	return all[0], all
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

	if a.modelEndpoints == nil {
		a.modelEndpoints = make(map[string]ModelEndpoint)
	}
	if apiKey == "" && ep.HasAPIKey {
		if prev, ok := a.modelEndpoints[model]; ok && prev.APIKey != "" {
			apiKey = prev.APIKey
		}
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
	storePath, storeBytes, snapErr := a.snapshotModelStoreLocked()
	a.runMu.Unlock()

	if snapErr != nil {
		return snapErr
	}
	if storePath != "" {
		if err := writeModelStoreFile(storePath, storeBytes); err != nil {
			return err
		}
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
	storePath, storeBytes, snapErr := a.snapshotModelStoreLocked()
	a.runMu.Unlock()

	if snapErr != nil {
		return snapErr
	}
	if storePath != "" {
		if err := writeModelStoreFile(storePath, storeBytes); err != nil {
			return err
		}
	}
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

	if a.Model == model {
		a.runMu.Unlock()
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
	var storePath string
	var storeBytes []byte
	var snapErr error
	if removed {
		storePath, storeBytes, snapErr = a.snapshotModelStoreLocked()
	}
	a.runMu.Unlock()

	if removed && storePath != "" && snapErr == nil {
		_ = writeModelStoreFile(storePath, storeBytes)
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

// FetchRemoteModels 向默认上游端点 GET /v1/models 拉取远端可用模型列表（去重排序）。
func (a *Agent) FetchRemoteModels(ctx context.Context) ([]string, error) {
	a.runMu.Lock()
	baseURL := a.defaultBaseURL
	if baseURL == "" {
		baseURL = a.BaseUrl
	}
	apiKey := a.defaultAPIKey
	if apiKey == "" {
		apiKey = a.ApiKey
	}
	a.runMu.Unlock()

	return a.FetchRemoteModelsFrom(ctx, baseURL, apiKey)
}

// FetchRemoteModelsFrom 向指定上游端点 GET /v1/models 拉取远端可用模型列表（去重排序）。
// 网络 IO 在不持有 runMu 的情况下执行，避免阻塞并发推理。
func (a *Agent) FetchRemoteModelsFrom(ctx context.Context, baseURL, apiKey string) ([]string, error) {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return nil, fmt.Errorf("未配置 BASE_URL，无法拉取远端模型列表")
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
	}

	endpoint := buildOpenAIEndpoint(baseURL, "/v1/models")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("构造模型列表请求失败: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	}

	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求远端模型列表失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("读取远端模型列表响应失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := redactAPIKey(strings.TrimSpace(string(body)), apiKey)
		if runes := []rune(snippet); len(runes) > 200 {
			snippet = string(runes[:200]) + "..."
		}
		if snippet == "" {
			return nil, fmt.Errorf("远端模型接口返回 HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("远端模型接口返回 HTTP %d: %s", resp.StatusCode, snippet)
	}

	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("解析远端模型列表失败: %w", err)
	}

	seen := make(map[string]bool)
	var models []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			models = append(models, id)
		}
	}
	for _, item := range payload.Data {
		add(item.ID)
	}
	for _, item := range payload.Models {
		if item.ID != "" {
			add(item.ID)
		} else {
			add(item.Name)
		}
	}
	sort.Strings(models)
	return models, nil
}

// SyncRemoteModels 拉取远端模型列表并增量合并到 AvailableModels（保留既有模型与自定义端点），启用持久化时自动落盘。
func (a *Agent) SyncRemoteModels(ctx context.Context) ([]string, error) {
	remote, err := a.FetchRemoteModels(ctx)
	if err != nil {
		return nil, err
	}

	a.runMu.Lock()

	seen := make(map[string]bool, len(a.AvailableModels))
	for _, m := range a.AvailableModels {
		seen[m] = true
	}
	for _, m := range remote {
		if !seen[m] {
			seen[m] = true
			a.AvailableModels = append(a.AvailableModels, m)
		}
	}
	if a.Model == "" && len(a.AvailableModels) > 0 {
		a.Model = a.AvailableModels[0]
	}

	out := make([]string, len(a.AvailableModels))
	copy(out, a.AvailableModels)
	storePath, storeBytes, snapErr := a.snapshotModelStoreLocked()
	a.runMu.Unlock()

	if snapErr != nil {
		return nil, snapErr
	}
	if storePath != "" {
		if err := writeModelStoreFile(storePath, storeBytes); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// EnableModelStore 启用模型列表与自定义端点的持久化存储（path 为空时默认 ~/.goagent/models.json）。
// 若文件已存在则加载并与当前环境变量模型配置合并恢复。
func (a *Agent) EnableModelStore(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		path = filepath.Join(platform.ConfigDir(), "models.json")
	}

	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("读取模型配置文件失败: %w", err)
	}

	var store ModelStoreData
	if err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if uErr := json.Unmarshal(raw, &store); uErr != nil {
			return fmt.Errorf("解析模型配置文件失败: %w", uErr)
		}
	}

	a.runMu.Lock()
	defer a.runMu.Unlock()

	a.modelStorePath = path
	if err != nil {
		// 文件尚不存在，直接启用等待后续变更或显式 SaveModels 落盘
		return nil
	}

	if a.modelEndpoints == nil {
		a.modelEndpoints = make(map[string]ModelEndpoint)
	}
	for _, ep := range store.Endpoints {
		m := strings.TrimSpace(ep.Model)
		if m == "" {
			continue
		}
		a.modelEndpoints[m] = ModelEndpoint{
			Model:     m,
			BaseURL:   strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/"),
			APIKey:    strings.TrimSpace(ep.APIKey),
			HasAPIKey: strings.TrimSpace(ep.APIKey) != "",
			Custom:    true,
		}
	}

	seen := make(map[string]bool)
	merged := make([]string, 0, len(store.Models)+len(a.AvailableModels))
	addModel := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && !seen[m] {
			seen[m] = true
			merged = append(merged, m)
		}
	}
	for _, m := range store.Models {
		addModel(m)
	}
	for _, m := range a.AvailableModels {
		addModel(m)
	}
	a.AvailableModels = merged

	if cur := strings.TrimSpace(store.Current); cur != "" {
		a.Model = cur
		if !seen[cur] {
			a.AvailableModels = append([]string{cur}, a.AvailableModels...)
		}
	}
	if a.Model != "" {
		a.applyModelEndpointLocked(a.Model)
	}
	return nil
}

// SaveModels 将当前模型列表、选中模型及自定义端点显式持久化到磁盘。
func (a *Agent) SaveModels() error {
	a.runMu.Lock()
	storePath, storeBytes, err := a.snapshotModelStoreLocked()
	a.runMu.Unlock()

	if err != nil {
		return err
	}
	if storePath == "" {
		return fmt.Errorf("未启用模型持久化存储")
	}
	return writeModelStoreFile(storePath, storeBytes)
}

func (a *Agent) snapshotModelStoreLocked() (string, []byte, error) {
	if a.modelStorePath == "" {
		return "", nil, nil
	}
	eps := make([]ModelEndpoint, 0, len(a.modelEndpoints))
	for _, ep := range a.modelEndpoints {
		if !ep.Custom {
			continue
		}
		eps = append(eps, ModelEndpoint{
			Model:     ep.Model,
			BaseURL:   ep.BaseURL,
			APIKey:    ep.APIKey,
			HasAPIKey: ep.APIKey != "",
			Custom:    true,
		})
	}
	sort.Slice(eps, func(i, j int) bool {
		return eps[i].Model < eps[j].Model
	})

	modelsCopy := make([]string, len(a.AvailableModels))
	copy(modelsCopy, a.AvailableModels)

	payload := ModelStoreData{
		Current:   a.Model,
		Models:    modelsCopy,
		Endpoints: eps,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", nil, fmt.Errorf("序列化模型配置失败: %w", err)
	}
	return a.modelStorePath, data, nil
}

func writeModelStoreFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建模型配置目录失败: %w", err)
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return fmt.Errorf("写入模型临时文件失败: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("保存模型配置文件失败: %w", err)
	}
	return nil
}

// redactAPIKey 避免上游错误正文把 API Key 明文回显到前端与日志。
func redactAPIKey(s, key string) string {
	key = strings.TrimSpace(key)
	if key == "" || s == "" {
		return s
	}
	return strings.ReplaceAll(s, key, "***MASKED***")
}
