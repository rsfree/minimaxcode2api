package modelcat

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// 上游模型目录的刷新间隔边界。
//
// 上游自己在响应里声明 ttlSeconds（当前 300），我们照它刷新；但要把值钳在
// [1m, 1h]，避免上游误发 0 / 86400 时变成"每请求打一次"或"一天不更新"。
const (
	DefaultRefresh = 5 * time.Minute
	MinRefresh     = time.Minute
	MaxRefresh     = time.Hour
)

// upstreamCatalog 是 GET {mavis}/api/v1/models 的响应。
//
// 这是官方客户端用来渲染模型选择器的目录，字段名与语义以它为准：
// 只有 limits / modalities / thinking_config 是网关关心的，其余（variants、
// capabilities、options 里的 apiKey）一概不用 —— 尤其不要把 apiKey 带出去。
type upstreamCatalog struct {
	Version    string             `json:"version"`
	TTLSeconds int                `json:"ttlSeconds"`
	Providers  []upstreamProvider `json:"providers"`
}

type upstreamProvider struct {
	ProviderID string                 `json:"providerId"`
	Config     upstreamProviderConfig `json:"config"`
}

type upstreamProviderConfig struct {
	Models     map[string]upstreamModel `json:"models"`
	ModelOrder []string                 `json:"model_order"`
	// 上游还有 whitelist 字段，这里故意不解析也不拿它过滤（见 ParseUpstream）。
}

type upstreamModel struct {
	Name string `json:"name"`
	// Attachment/Reasoning 目前不用：README 已统一按 reasoning=true 暴露。
	Limit struct {
		Context int `json:"context"`
		Output  int `json:"output"`
	} `json:"limit"`
	Modalities struct {
		Input  []string `json:"input"`
		Output []string `json:"output"`
	} `json:"modalities"`
	ThinkingConfig struct {
		Mode string `json:"mode"`
	} `json:"thinking_config"`
}

// ParseUpstream 解析上游模型目录，返回对话模型与刷新间隔。
//
// 只收「输出模态包含 text」的模型：目录里将来若出现 embedding / rerank
// 之类条目，网关的 /v1/chat/completions 并不受理，列出来就是假能力。
//
// 不用 provider.config.whitelist 过滤：它是上游给官方客户端控发布节奏的开关，
// 既不等于账号授权（授权由上游按请求实时判，普号打 M4 是 402），也常年滞后于
// models / model_order。2026-12-13 M Plan 全档位上线的 DeepSeek-Flash 就是这样：
// 已写进 models 且排在 model_order 第 2 位，whitelist 里仍是旧的三个 MiniMax
// 型号；按 whitelist 过滤，/v1/models 会一直看不到它。上游真下线的模型会从
// models 消失，同步照样删；运维不想露出的型号用 models.hidden。
func ParseUpstream(raw []byte) ([]Info, time.Duration, error) {
	var p upstreamCatalog
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, DefaultRefresh, fmt.Errorf("模型目录不是合法 JSON: %w", err)
	}
	ttl := normalizeRefresh(p.TTLSeconds)

	prov := pickProvider(p)
	if prov == nil {
		return nil, ttl, fmt.Errorf("模型目录里没有可用 provider")
	}
	models := prov.Config.Models
	if len(models) == 0 {
		return nil, ttl, fmt.Errorf("模型目录为空")
	}

	var out []Info
	for _, key := range orderedKeys(models, prov.Config.ModelOrder) {
		m := models[key]
		if !outputsText(m) {
			continue
		}
		out = append(out, Info{
			ID:            strings.ToLower(key),
			Upstream:      key,
			Kind:          Chat,
			Aliases:       mergeAliases(nil, []string{key, m.Name}),
			ContextWindow: m.Limit.Context,
			MaxOutput:     m.Limit.Output,
			Thinking:      mapThinking(m.ThinkingConfig.Mode),
		})
	}
	if len(out) == 0 {
		return nil, ttl, fmt.Errorf("模型目录里没有对话模型")
	}
	return out, ttl, nil
}

// pickProvider 优先 minimax；没有时退回第一个带模型的 provider。
func pickProvider(p upstreamCatalog) *upstreamProvider {
	var fallback *upstreamProvider
	for i := range p.Providers {
		prov := &p.Providers[i]
		if strings.EqualFold(prov.ProviderID, "minimax") {
			return prov
		}
		if fallback == nil && len(prov.Config.Models) > 0 {
			fallback = prov
		}
	}
	return fallback
}

// orderedKeys 按 model_order 排前面，其余按名称排序保证输出稳定。
func orderedKeys(models map[string]upstreamModel, order []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(models))
	for _, key := range order {
		if _, ok := models[key]; ok && !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	var rest []string
	for key := range models {
		if !seen[key] {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

func outputsText(m upstreamModel) bool {
	// 目录里每个对话模型都显式声明输出模态；缺字段时不猜，宁可不列。
	for _, modality := range m.Modalities.Output {
		if strings.EqualFold(modality, "text") {
			return true
		}
	}
	return false
}

// mapThinking 把上游枚举收敛成网关的两种能力。
// 未知值按最保守处理（不发 thinking），避免把 forced_on 模型当成可关思考。
func mapThinking(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "switchable":
		return "switchable"
	case "forced_on", "forced_adaptive":
		return "forced_adaptive"
	default:
		return "forced_adaptive"
	}
}

func normalizeRefresh(seconds int) time.Duration {
	ttl := time.Duration(seconds) * time.Second
	if ttl <= 0 {
		return DefaultRefresh
	}
	if ttl < MinRefresh {
		return MinRefresh
	}
	if ttl > MaxRefresh {
		return MaxRefresh
	}
	return ttl
}
