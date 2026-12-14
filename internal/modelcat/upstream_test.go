package modelcat

import (
	"strings"
	"testing"
	"time"
)

// 真实响应的裁剪版（保留本网关关心的字段形态）：三个对话模型 + 一个非文本模型。
// 特意让 DeepSeek-Flash 只出现在 models / model_order、不在 whitelist 里 ——
// 与 2026-12-14 线上目录一致。
const sampleCatalog = `{
  "version": "1.0",
  "ttlSeconds": 300,
  "providers": [{
    "providerId": "minimax",
    "config": {
      "models": {
        "MiniMax-M4": {
          "name": "M4",
          "limit": {"context": 400000, "output": 128000},
          "modalities": {"input": ["text", "image", "video"], "output": ["text"]},
          "thinking_config": {"mode": "forced_on"}
        },
        "DeepSeek-Flash": {
          "name": "DeepSeek-Flash",
          "limit": {"context": 400000, "output": 128000},
          "modalities": {"input": ["text", "image"], "output": ["text"]},
          "thinking_config": {"mode": "forced_on"}
        },
        "MiniMax-M3": {
          "name": "M3",
          "limit": {"context": 512000, "output": 128000},
          "modalities": {"input": ["text"], "output": ["text"]},
          "thinking_config": {"mode": "switchable"}
        },
        "embedding-1": {
          "name": "Embedding",
          "limit": {"context": 8000, "output": 0},
          "modalities": {"input": ["text"], "output": ["embedding"]}
        }
      },
      "model_order": ["MiniMax-M4", "DeepSeek-Flash", "MiniMax-M3", "embedding-1"],
      "whitelist": ["MiniMax-M4", "MiniMax-M3", "embedding-1"]
    }
  }]
}`

func TestParseUpstream(t *testing.T) {
	models, ttl, err := ParseUpstream([]byte(sampleCatalog))
	if err != nil {
		t.Fatalf("ParseUpstream: %v", err)
	}
	if ttl != 5*time.Minute {
		t.Fatalf("ttl = %s，期望 5m", ttl)
	}
	if len(models) != 3 {
		t.Fatalf("模型数 = %d，期望 3（embedding 不是对话能力）: %+v", len(models), models)
	}
	if models[0].ID != "minimax-m4" || models[0].Upstream != "MiniMax-M4" {
		t.Fatalf("首位 = %+v，期望 minimax-m4 / MiniMax-M4（按 model_order）", models[0])
	}
	if models[0].ContextWindow != 400000 || models[0].MaxOutput != 128000 {
		t.Fatalf("M4 限额 = %d/%d，期望 400000/128000", models[0].ContextWindow, models[0].MaxOutput)
	}
	if models[0].Thinking != "forced_adaptive" {
		t.Fatalf("M4 thinking = %q，期望 forced_adaptive（forced_on 的收敛）", models[0].Thinking)
	}
	if models[1].ID != "deepseek-flash" || models[1].Upstream != "DeepSeek-Flash" {
		t.Fatalf("第二位 = %+v，期望 deepseek-flash / DeepSeek-Flash", models[1])
	}
	if models[1].ContextWindow != 400000 || models[1].MaxOutput != 128000 || models[1].Thinking != "forced_adaptive" {
		t.Fatalf("DeepSeek-Flash 能力 = %+v", models[1])
	}
	if models[2].Thinking != "switchable" {
		t.Fatalf("M3 thinking = %q，期望 switchable", models[2].Thinking)
	}
}

// whitelist 是上游给官方客户端控发布节奏的开关，不是可用性授权，也不该拿来过滤：
// DeepSeek-Flash 已写进 models 与 model_order，但 whitelist 仍是旧的三个型号。
func TestParseUpstreamIgnoresWhitelist(t *testing.T) {
	raw := strings.Replace(sampleCatalog,
		`"whitelist": ["MiniMax-M4", "MiniMax-M3", "embedding-1"]`,
		`"whitelist": ["MiniMax-M4"]`, 1)
	models, _, err := ParseUpstream([]byte(raw))
	if err != nil {
		t.Fatalf("ParseUpstream: %v", err)
	}
	want := []string{"minimax-m4", "deepseek-flash", "minimax-m3"}
	if len(models) != len(want) {
		t.Fatalf("模型数 = %d，期望 %d（whitelist 不应过滤）: %+v", len(models), len(want), models)
	}
	for i, id := range want {
		if models[i].ID != id {
			t.Fatalf("models[%d].ID = %q，期望 %q", i, models[i].ID, id)
		}
	}
}

func TestParseUpstreamRefreshBounds(t *testing.T) {
	cases := map[int]time.Duration{
		0:     DefaultRefresh,
		30:    MinRefresh,
		300:   5 * time.Minute,
		86400: MaxRefresh,
	}
	for sec, want := range cases {
		if got := normalizeRefresh(sec); got != want {
			t.Fatalf("normalizeRefresh(%d) = %s，期望 %s", sec, got, want)
		}
	}
}

func TestParseUpstreamRejectsGarbage(t *testing.T) {
	if _, _, err := ParseUpstream([]byte(`not json`)); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
	if _, _, err := ParseUpstream([]byte(`{"providers":[]}`)); err == nil {
		t.Fatal("没有 provider 应报错")
	}
}

// 上游目录替换的是对话部分：媒体能力条目是网关自己的标签，必须保留；
// 上游删掉的对话模型要跟着消失，否则客户端会看到一个"选了就报错"的模型。
func TestReplaceUpstreamMergesMedia(t *testing.T) {
	defer resetForTest()

	// 模拟上游只保留 M4、并新增 M5。
	models := []Info{
		{ID: "minimax-m4", Upstream: "MiniMax-M4", Kind: Chat,
			ContextWindow: 400000, MaxOutput: 128000, Thinking: "forced_adaptive"},
		{ID: "minimax-m5", Upstream: "MiniMax-M5", Kind: Chat,
			ContextWindow: 1000000, MaxOutput: 128000, Thinking: "switchable"},
	}
	count, changed := ReplaceUpstream(models)
	if !changed {
		t.Fatal("清单变化时 changed 应为 true")
	}
	// 对话 2 + 媒体 4（image / h3 / h3-max / hailuo-2.3）
	if count != 6 {
		t.Fatalf("条目数 = %d，期望 6", count)
	}

	ids := map[string]Info{}
	for _, m := range All() {
		ids[m.ID] = m
	}
	if _, ok := ids["minimax-m3"]; ok {
		t.Fatal("上游已移除 M3，清单里不该还留着")
	}
	if ids["minimax-m4"].Upstream != "MiniMax-M4" {
		t.Fatalf("M4 上游名 = %q", ids["minimax-m4"].Upstream)
	}
	for _, want := range []string{"minimax-image", "minimax-h3", "minimax-h3-max", "minimax-hailuo-2.3"} {
		if _, ok := ids[want]; !ok {
			t.Fatalf("媒体条目 %s 被同步误删", want)
		}
	}
	if m, ok := Lookup("M4"); !ok || m.ID != "minimax-m4" {
		t.Fatalf("同步后 M4 别名解析失败: %+v %v", m, ok)
	}

	_, src, at := Snapshot()
	if src != SourceUpstream || at.IsZero() {
		t.Fatalf("来源 = %q / 时间 = %v", src, at)
	}

	// 空输入是无效响应：保留当前清单，不清空能力面。
	before := len(All())
	if _, changed := ReplaceUpstream(nil); changed {
		t.Fatal("空目录不该改动清单")
	}
	if len(All()) != before {
		t.Fatal("空目录把清单清掉了")
	}
}

// 内置别名在同步后必须继续有效（客户端可能已经写死 minimax-m3 / M3）。
func TestReplaceUpstreamKeepsBuiltinAliases(t *testing.T) {
	defer resetForTest()

	models, _, err := ParseUpstream([]byte(sampleCatalog))
	if err != nil {
		t.Fatalf("ParseUpstream: %v", err)
	}
	ReplaceUpstream(models)

	for alias, want := range map[string]string{
		"m3": "minimax-m3",
		"M3": "minimax-m3",
		"m4": "minimax-m4",
		"M4": "minimax-m4",
	} {
		m, ok := Lookup(alias)
		if !ok || m.ID != want {
			t.Fatalf("Lookup(%q) = %+v,%v，期望 %s", alias, m, ok, want)
		}
	}
}
