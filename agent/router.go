package agent

import (
	"sort"
	"strings"
	"sync"
	"time"
)

const defaultRouterCooldown = 60 * time.Second

// ModelHealth 描述单个模型的实时健康度与熔断状态。
type ModelHealth struct {
	Model               string    `json:"model"`
	Successes           int64     `json:"successes"`
	Failures            int64     `json:"failures"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	AvgLatencyMs        float64   `json:"avg_latency_ms"`
	LastError           string    `json:"last_error,omitempty"`
	CooldownUntil       time.Time `json:"cooldown_until,omitempty"`
	CircuitOpen         bool      `json:"circuit_open"`
}

// FailoverEvent 记录一次自动模型故障转移事件（供 UI / 日志 / Trace 订阅）。
type FailoverEvent struct {
	FromModel   string    `json:"from_model"`
	ToModel     string    `json:"to_model"`
	Reason      string    `json:"reason"`
	CooldownSec int       `json:"cooldown_sec"`
	Timestamp   time.Time `json:"timestamp"`
}

type modelHealthState struct {
	successes           int64
	failures            int64
	consecutiveFailures int
	totalLatencyMs      int64
	lastError           string
	cooldownUntil       time.Time
}

// ModelRouter 管理多模型健康度追踪、熔断冷却与自动故障转移选路。
type ModelRouter struct {
	mu           sync.RWMutex
	enabled      bool
	cooldown     time.Duration
	maxFailovers int
	health       map[string]*modelHealthState
	roleModels   map[string]string
	now          func() time.Time
}

// NewModelRouter 创建模型路由器。
func NewModelRouter(cooldown time.Duration) *ModelRouter {
	if cooldown <= 0 {
		cooldown = defaultRouterCooldown
	}
	return &ModelRouter{
		enabled:      true,
		cooldown:     cooldown,
		maxFailovers: 3,
		health:       make(map[string]*modelHealthState),
		roleModels:   make(map[string]string),
		now:          time.Now,
	}
}

func (r *ModelRouter) IsEnabled() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.enabled
}

func (r *ModelRouter) SetEnabled(v bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.enabled = v
	r.mu.Unlock()
}

func (r *ModelRouter) SetCooldown(d time.Duration) {
	if r == nil || d <= 0 {
		return
	}
	r.mu.Lock()
	r.cooldown = d
	r.mu.Unlock()
}

func (r *ModelRouter) currentTime() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// SetModelRole 为特定子任务角色（如 "summarize"）指定专用模型。
func (r *ModelRouter) SetModelRole(role, model string) {
	if r == nil {
		return
	}
	role = strings.TrimSpace(strings.ToLower(role))
	model = strings.TrimSpace(model)
	if role == "" {
		return
	}
	r.mu.Lock()
	if model == "" {
		delete(r.roleModels, role)
	} else {
		r.roleModels[role] = model
	}
	r.mu.Unlock()
}

// ModelForRole 查询指定角色绑定的专用模型。
func (r *ModelRouter) ModelForRole(role string) string {
	if r == nil {
		return ""
	}
	role = strings.TrimSpace(strings.ToLower(role))
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.roleModels[role]
}

// RecordSuccess 记录一次请求成功，重置连续失败计数并关闭熔断器。
func (r *ModelRouter) RecordSuccess(model string, latency time.Duration) {
	if r == nil || strings.TrimSpace(model) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.health[model]
	if !ok {
		st = &modelHealthState{}
		r.health[model] = st
	}
	st.successes++
	st.consecutiveFailures = 0
	st.cooldownUntil = time.Time{}
	st.lastError = ""
	ms := latency.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	st.totalLatencyMs += ms
}

// RecordFailure 记录一次可故障转移的请求失败，并打开冷却熔断窗口。
func (r *ModelRouter) RecordFailure(model string, err error) {
	if r == nil || strings.TrimSpace(model) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.health[model]
	if !ok {
		st = &modelHealthState{}
		r.health[model] = st
	}
	st.failures++
	st.consecutiveFailures++
	st.cooldownUntil = r.currentTime().Add(r.cooldown)
	if err != nil {
		st.lastError = truncLong(err.Error(), 200)
	}
}

// IsCircuitOpen 返回指定模型当前是否处于熔断冷却期。
func (r *ModelRouter) IsCircuitOpen(model string) bool {
	if r == nil || strings.TrimSpace(model) == "" {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	st, ok := r.health[model]
	if !ok || st.cooldownUntil.IsZero() {
		return false
	}
	return r.currentTime().Before(st.cooldownUntil)
}

// PickCandidates 按健康度排序返回候选模型列表：
// 优先返回未熔断的模型（主模型优先）；若全部熔断，则按冷却到期时间最早排序兜底。
func (r *ModelRouter) PickCandidates(primary string, available []string) []string {
	seen := make(map[string]bool)
	var ordered []string
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && !seen[m] {
			seen[m] = true
			ordered = append(ordered, m)
		}
	}
	add(primary)
	for _, m := range available {
		add(m)
	}
	if len(ordered) == 0 {
		return nil
	}
	if r == nil {
		return ordered
	}

	r.mu.RLock()
	now := r.currentTime()
	maxCand := 1 + r.maxFailovers
	if r.maxFailovers <= 0 {
		maxCand = len(ordered)
	}

	var healthy []string
	type coolingItem struct {
		model string
		until time.Time
	}
	var cooling []coolingItem
	for _, m := range ordered {
		st := r.health[m]
		if st != nil && !st.cooldownUntil.IsZero() && now.Before(st.cooldownUntil) {
			cooling = append(cooling, coolingItem{model: m, until: st.cooldownUntil})
		} else {
			healthy = append(healthy, m)
		}
	}
	r.mu.RUnlock()

	var result []string
	if len(healthy) > 0 {
		result = healthy
	} else {
		sort.SliceStable(cooling, func(i, j int) bool {
			return cooling[i].until.Before(cooling[j].until)
		})
		result = make([]string, len(cooling))
		for i, c := range cooling {
			result[i] = c.model
		}
	}

	if len(result) > maxCand {
		result = result[:maxCand]
	}
	return result
}

// Snapshot 返回给定模型列表的实时健康快照。
func (r *ModelRouter) Snapshot(models []string) []ModelHealth {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := r.currentTime()

	seen := make(map[string]bool)
	var list []string
	for _, m := range models {
		m = strings.TrimSpace(m)
		if m != "" && !seen[m] {
			seen[m] = true
			list = append(list, m)
		}
	}
	for m := range r.health {
		if !seen[m] {
			seen[m] = true
			list = append(list, m)
		}
	}

	out := make([]ModelHealth, 0, len(list))
	for _, m := range list {
		mh := ModelHealth{Model: m}
		if st, ok := r.health[m]; ok {
			mh.Successes = st.successes
			mh.Failures = st.failures
			mh.ConsecutiveFailures = st.consecutiveFailures
			if st.successes > 0 {
				mh.AvgLatencyMs = float64(st.totalLatencyMs) / float64(st.successes)
			}
			mh.LastError = st.lastError
			mh.CooldownUntil = st.cooldownUntil
			mh.CircuitOpen = !st.cooldownUntil.IsZero() && now.Before(st.cooldownUntil)
		}
		out = append(out, mh)
	}
	return out
}

// EnableModelFailover 启用多模型健康路由与自动故障转移。
func (a *Agent) EnableModelFailover(cooldown time.Duration) {
	if a.Router == nil {
		a.Router = NewModelRouter(cooldown)
		return
	}
	a.Router.SetEnabled(true)
	if cooldown > 0 {
		a.Router.SetCooldown(cooldown)
	}
}

// GetModelHealth 返回当前已配置模型的健康度与熔断状态列表。
func (a *Agent) GetModelHealth() []ModelHealth {
	if a.Router == nil {
		return nil
	}
	models := a.GetModels()
	if a.Model != "" {
		models = append([]string{a.Model}, models...)
	}
	return a.Router.Snapshot(models)
}

// resolveModelEndpoint 在已持有 runMu 的情况下解析指定模型的 BaseURL 与 ApiKey。
func (a *Agent) resolveModelEndpoint(model string) (string, string) {
	baseURL := a.defaultBaseURL
	if baseURL == "" {
		baseURL = a.BaseUrl
	}
	apiKey := a.defaultAPIKey
	if apiKey == "" {
		apiKey = a.ApiKey
	}
	if ep, ok := a.modelEndpoints[model]; ok {
		if ep.BaseURL != "" {
			baseURL = ep.BaseURL
		}
		if ep.APIKey != "" {
			apiKey = ep.APIKey
		}
	}
	return baseURL, apiKey
}
