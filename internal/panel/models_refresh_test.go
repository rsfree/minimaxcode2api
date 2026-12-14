package panel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/linguo2625469/minimaxcode2api/internal/config"
)

// 面板「刷新」按钮必须触发一次真实的上游目录同步，而不是只重读内存快照。
func TestPanelModelsRefreshEndpoint(t *testing.T) {
	cfg := config.Default()
	cfg.APIKey = "test-key"
	holder := config.NewHolder(cfg)

	calls := 0
	p := New(Deps{
		Cfg: holder,
		RefreshCatalog: func(ctx context.Context) (int, bool, error) {
			calls++
			return 8, true, nil
		},
	})
	mux := http.NewServeMux()
	p.Mount(mux)

	req := httptest.NewRequest(http.MethodPost, "/panel/api/models/refresh", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rr.Code, rr.Body.String())
	}
	if calls != 1 {
		t.Fatalf("RefreshCatalog 调用次数 = %d，期望 1", calls)
	}
	var out struct {
		OK      bool `json:"ok"`
		Count   int  `json:"count"`
		Changed bool `json:"changed"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析: %v，body=%s", err, rr.Body.String())
	}
	if !out.OK || out.Count != 8 || !out.Changed {
		t.Fatalf("响应 = %+v，期望 ok=true count=8 changed=true", out)
	}
}

// 上游不可达时如实报错（502 + refresh_failed），不能假装刷新成功。
func TestPanelModelsRefreshFailure(t *testing.T) {
	cfg := config.Default()
	cfg.APIKey = "test-key"
	holder := config.NewHolder(cfg)

	p := New(Deps{
		Cfg: holder,
		RefreshCatalog: func(ctx context.Context) (int, bool, error) {
			return 0, false, errors.New("上游 502")
		},
	})
	mux := http.NewServeMux()
	p.Mount(mux)

	req := httptest.NewRequest(http.MethodPost, "/panel/api/models/refresh", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadGateway {
		t.Fatalf("状态码 = %d，期望 502，body=%s", rr.Code, rr.Body.String())
	}
	var out struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析: %v，body=%s", err, rr.Body.String())
	}
	if out.Error.Code != "refresh_failed" {
		t.Fatalf("错误码 = %q，期望 refresh_failed", out.Error.Code)
	}
}
