package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/linguo2625469/minimaxcode2api/internal/config"
	"github.com/linguo2625469/minimaxcode2api/internal/modelcat"
)

// 模型目录地址从 base_url 推导：.../llm/v1 -> .../models。
// 推导不出来时返回空串，宁可不启用同步，也不要打到一个猜出来的域名。
func TestModelsURLDerivation(t *testing.T) {
	cfg := config.Default()
	cfg.Upstream.BaseURL = "https://agent.minimax.cn/mavis/api/v1/llm/v1"
	s := &Server{Cfg: config.NewHolder(cfg)}
	if got, want := s.modelsURL(), "https://agent.minimax.cn/mavis/api/v1/models"; got != want {
		t.Fatalf("modelsURL = %q，期望 %q", got, want)
	}

	cfg.Upstream.ModelsURL = "https://mirror.example.com/catalog"
	s = &Server{Cfg: config.NewHolder(cfg)}
	if got, want := s.modelsURL(), "https://mirror.example.com/catalog"; got != want {
		t.Fatalf("显式配置未生效: %q", got)
	}

	cfg.Upstream.ModelsURL = ""
	cfg.Upstream.BaseURL = "https://example.com/v1"
	s = &Server{Cfg: config.NewHolder(cfg)}
	if got := s.modelsURL(); got != "" {
		t.Fatalf("不可推导时应返回空串，得到 %q", got)
	}
}

const catalogFixture = `{
  "version": "1.0",
  "ttlSeconds": 300,
  "providers": [{
    "providerId": "minimax",
    "config": {
      "models": {
        "MiniMax-M4": {
          "name": "M4",
          "limit": {"context": 400000, "output": 128000},
          "modalities": {"input": ["text"], "output": ["text"]},
          "thinking_config": {"mode": "forced_on"}
        }
      },
      "model_order": ["MiniMax-M4"],
      "whitelist": ["MiniMax-M4"]
    }
  }]
}`

// 同步一次真实形态的目录：新模型要立刻出现在 Lookup 里，刷新间隔按 ttlSeconds。
func TestSyncCatalogOnce(t *testing.T) {
	saved := modelcat.All()
	defer modelcat.ReplaceUpstream(saved) // 恢复清单，避免污染同包其他用例

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mavis/api/v1/models" {
			t.Errorf("打错路径: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, catalogFixture)
	}))
	defer up.Close()

	cfg := config.Default()
	cfg.Upstream.BaseURL = up.URL + "/mavis/api/v1/llm/v1"
	s := &Server{Cfg: config.NewHolder(cfg)}

	next, errMsg := s.syncCatalogOnce()
	if errMsg != "" {
		t.Fatalf("同步失败: %s", errMsg)
	}
	if next != 5*time.Minute {
		t.Fatalf("刷新间隔 = %s，期望 5m（来自 ttlSeconds）", next)
	}
	info, ok := modelcat.Lookup("M4")
	if !ok || info.ID != "minimax-m4" || info.Upstream != "MiniMax-M4" {
		t.Fatalf("同步后 M4 = %+v,%v", info, ok)
	}
	if info.ContextWindow != 400000 || info.Thinking != "forced_adaptive" {
		t.Fatalf("M4 能力 = %+v", info)
	}
}

// 上游目录不可达时只返回错误，不得清空现有清单。
func TestSyncCatalogFailureKeepsCatalog(t *testing.T) {
	before := len(modelcat.All())

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer up.Close()

	cfg := config.Default()
	cfg.Upstream.BaseURL = up.URL + "/mavis/api/v1/llm/v1"
	s := &Server{Cfg: config.NewHolder(cfg)}

	if _, errMsg := s.syncCatalogOnce(); errMsg == "" {
		t.Fatal("上游 500 应返回错误")
	}
	if after := len(modelcat.All()); after != before {
		t.Fatalf("失败后清单条目数 %d -> %d", before, after)
	}
}

// /v1/models 必须让客户端看得见新模型，否则"上游能用"等于"客户端发现不了"。
func TestModelsListIncludesNewUpstreamModel(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("模型清单不该打到上游: %s", r.URL.Path)
	}, "tok1")

	resp, raw := f.get(t, "/v1/models")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", resp.StatusCode, raw)
	}
	var out struct {
		Data []struct {
			ID      string   `json:"id"`
			Type    string   `json:"type"`
			Context int      `json:"context_window"`
			Aliases []string `json:"aliases"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	for _, m := range out.Data {
		if m.ID == "minimax-m4" {
			if m.Type != "chat" || m.Context != 400000 {
				t.Fatalf("minimax-m4 = %+v", m)
			}
			return
		}
	}
	t.Fatalf("清单里没有 minimax-m4: %s", raw)
}

// 对外 ID（小写）与上游型号名（官方写法）是两个字段：请求上游时用后者。
func TestChatSendsUpstreamModelName(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var got map[string]any
		_ = json.Unmarshal(raw, &got)
		if got["model"] != "MiniMax-M4" {
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":"上游 model 不是官方写法"}`)
			return
		}
		if _, ok := got["thinking"]; ok {
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":"M4 强制思考时不该传 thinking"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, anthropicMessageOK)
	}, "tok1")

	resp, raw := f.post(t, "/v1/chat/completions",
		`{"model":"M4","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", resp.StatusCode, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if out["model"] != "minimax-m4" {
		t.Fatalf("对外 model = %v，期望 minimax-m4（不能把上游写法透给客户端）", out["model"])
	}
}
