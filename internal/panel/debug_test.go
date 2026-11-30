package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linguo2625469/minimaxcode2api/internal/config"
	"github.com/linguo2625469/minimaxcode2api/internal/media"
)

func testPanel(t *testing.T, deps Deps) *http.ServeMux {
	t.Helper()
	cfg := config.Default()
	cfg.APIKey = "test-key"
	cfg.AdminPassword = ""
	holder := config.NewHolder(cfg)
	deps.Cfg = holder
	p := New(deps)
	mux := http.NewServeMux()
	p.Mount(mux)
	return mux
}

func authedGET(t *testing.T, mux *http.ServeMux, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

// 文档是前端渲染的唯一事实源：id/路径重复或字段缺失会让面板出现"空白项"。
func TestAPIDocsIntegrity(t *testing.T) {
	ids := map[string]bool{}
	paths := map[string]bool{}
	for _, e := range apiDocs {
		if e.ID == "" || e.Group == "" || e.Summary == "" {
			t.Fatalf("端点字段缺失: %+v", e)
		}
		if e.Method != http.MethodGet && e.Method != http.MethodPost && e.Method != http.MethodDelete {
			t.Fatalf("%s: 未知方法 %q", e.ID, e.Method)
		}
		if !strings.HasPrefix(e.Path, "/v1/") && e.Path != "/healthz" && e.Path != "/status" && e.Path != "/signin" {
			t.Fatalf("%s: 路径不像对外 API: %s", e.ID, e.Path)
		}
		if ids[e.ID] {
			t.Fatalf("id 重复: %s", e.ID)
		}
		ids[e.ID] = true
		key := e.Method + " " + e.Path
		if paths[key] {
			t.Fatalf("端点重复: %s", key)
		}
		paths[key] = true
		for _, p := range e.Params {
			if p.Name == "" || p.Type == "" || p.Desc == "" {
				t.Fatalf("%s: 参数说明不完整: %+v", e.ID, p)
			}
		}
	}

	want := []string{
		"POST /v1/chat/completions",
		"POST /v1/audio/speech",
		"POST /v1/audio/transcriptions",
		"GET /v1/audio/capabilities",
		"GET /v1/voices",
		"POST /v1/images/generations",
		"POST /v1/contents/generations/tasks",
	}
	for _, k := range want {
		if !paths[k] {
			t.Fatalf("文档缺少关键端点 %s", k)
		}
	}
}

func TestPanelEndpoints(t *testing.T) {
	mux := testPanel(t, Deps{})
	rr := authedGET(t, mux, "/panel/api/endpoints")
	if rr.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rr.Code, rr.Body.String())
	}
	var out struct {
		Endpoints []struct {
			ID   string `json:"id"`
			Path string `json:"path"`
		} `json:"endpoints"`
		Auth map[string]any `json:"auth"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if len(out.Endpoints) != len(apiDocs) {
		t.Fatalf("端点数量 = %d，期望 %d", len(out.Endpoints), len(apiDocs))
	}
	if out.Auth["scheme"] != "Bearer" {
		t.Fatalf("auth.scheme = %v", out.Auth["scheme"])
	}
}

func TestPanelVoices(t *testing.T) {
	mux := testPanel(t, Deps{
		Voices: func(context.Context) ([]media.Voice, error) {
			return []media.Voice{
				{ID: "female-shaonv", Name: "少女音色"},
				{ID: "English_Graceful_Lady", Name: "Graceful Lady"},
				{ID: "clever_boy", Name: "聪明男童"},
			}, nil
		},
	})
	rr := authedGET(t, mux, "/panel/api/voices")
	if rr.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rr.Code, rr.Body.String())
	}
	var out struct {
		Count      int            `json:"count"`
		Categories map[string]int `json:"categories"`
		Voices     []struct {
			ID       string `json:"id"`
			Category string `json:"category"`
		} `json:"voices"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if out.Count != 3 || len(out.Voices) != 3 {
		t.Fatalf("count=%d len=%d", out.Count, len(out.Voices))
	}
	if out.Voices[0].Category != "核心预置" {
		t.Fatalf("排序/分类错误: %+v", out.Voices[0])
	}
	if out.Categories["英语"] != 1 || out.Categories["角色/其他"] != 1 {
		t.Fatalf("categories = %v", out.Categories)
	}
}

func TestPanelVoicePreview(t *testing.T) {
	var gotVoice, gotText string
	mux := testPanel(t, Deps{
		VoicePreview: func(_ context.Context, voice, text string) ([]byte, string, error) {
			gotVoice, gotText = voice, text
			return []byte("ID3fake"), "audio/mpeg", nil
		},
	})

	body := `{"voice":"female-shaonv","text":"试听"}`
	req := httptest.NewRequest(http.MethodPost, "/panel/api/voices/preview", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Content-Type") != "audio/mpeg" || rr.Body.String() != "ID3fake" {
		t.Fatalf("响应不对: ct=%q body=%q", rr.Header().Get("Content-Type"), rr.Body.String())
	}
	if gotVoice != "female-shaonv" || gotText != "试听" {
		t.Fatalf("注入参数 = %q,%q", gotVoice, gotText)
	}

	req = httptest.NewRequest(http.MethodPost, "/panel/api/voices/preview", strings.NewReader(`{"text":"x"}`))
	req.Header.Set("Authorization", "Bearer test-key")
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("缺 voice 应 400，得到 %d", rr.Code)
	}
}

// CSP 必须显式放行 blob: 媒体：试听是把音频字节 createObjectURL 后
// 交给 <audio>，否则 default-src 'none' 会把 blob: 拦掉，
// 表现为接口 200 但页面无声（2026-11-30 线上故障）。
func TestCSPAllowsBlobMedia(t *testing.T) {
	if !strings.Contains(csp, "media-src") {
		t.Fatal("CSP 缺少 media-src")
	}
	if !strings.Contains(csp, "blob:") {
		t.Fatal("CSP 的 media-src 未放行 blob:")
	}
	if !strings.Contains(csp, "default-src 'none'") {
		t.Fatal("CSP 的 default-src 兜底被改宽了")
	}
}
