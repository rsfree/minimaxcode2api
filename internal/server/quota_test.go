package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linguo2625469/minimaxcode2api/internal/quota"
)

// 额度是旁路信息：60 秒内重复查询必须命中缓存，不能每次都打上游
// （面板每进一次概览就会问一次，不缓存会把上游打成筛子）。
func TestImageQuotaCached(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/minimax-cloud/api/v1/image/free-quota") {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"total":10,"used":1,"remaining":9,"active":true}`)
	}, "tok1")

	acct := f.srv.Store.List()[0]
	q, err := f.srv.ImageQuotaForAccount(context.Background(), acct)
	if err != nil {
		t.Fatalf("首次取额度: %v", err)
	}
	if q.Total != 10 || q.Used != 1 || q.Remaining != 9 {
		t.Fatalf("额度 = %+v", q)
	}
	if _, err := f.srv.ImageQuotaForAccount(context.Background(), acct); err != nil {
		t.Fatalf("第二次: %v", err)
	}
	mu.Lock()
	n := calls
	mu.Unlock()
	if n != 1 {
		t.Fatalf("60s 内应只打一次上游，实际 %d 次", n)
	}
}

// 上游报错时也要缓存（30s），否则面板刷新会把抖动放大成风暴；
// 同时错误必须原样返回，不能伪装成"0 额度"。
func TestImageQuotaErrorCached(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}, "tok1")

	acct := f.srv.Store.List()[0]
	for i := 0; i < 3; i++ {
		if _, err := f.srv.ImageQuotaForAccount(context.Background(), acct); err == nil {
			t.Fatalf("第 %d 次应返回错误", i+1)
		}
	}
	mu.Lock()
	n := calls
	mu.Unlock()
	if n != 1 {
		t.Fatalf("错误也应缓存，实际打了 %d 次", n)
	}
}

// fresh=1（quota.WithFresh）要穿透 60s 缓存，立刻重打上游。
func TestImageQuotaFreshBypassesCache(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		io.WriteString(w, `{"total":10,"used":1,"remaining":9,"active":true}`)
	}, "tok1")
	acct := f.srv.Store.List()[0]
	count := func() int { mu.Lock(); defer mu.Unlock(); return calls }

	if _, err := f.srv.ImageQuotaForAccount(context.Background(), acct); err != nil {
		t.Fatalf("首次: %v", err)
	}
	if _, err := f.srv.ImageQuotaForAccount(context.Background(), acct); err != nil {
		t.Fatalf("缓存命中: %v", err)
	}
	if got := count(); got != 1 {
		t.Fatalf("缓存期内调用 = %d，期望 1", got)
	}
	if _, err := f.srv.ImageQuotaForAccount(quota.WithFresh(context.Background()), acct); err != nil {
		t.Fatalf("fresh: %v", err)
	}
	if got := count(); got != 2 {
		t.Fatalf("fresh 应绕缓存，调用 = %d，期望 2", got)
	}
}

// 面板缓存的窗口快照一旦跨过重置点就必须失效：否则窗口已经重置，
// 概览还会继续显示旧快照的 100% 与「已过期」倒计时。
func TestPlanCacheStaleAtWindowReset(t *testing.T) {
	now := time.Now()
	fetched := now.Add(-10 * time.Second)
	passed := &quota.Window{
		IntervalEndMs: now.Add(-5 * time.Second).UnixMilli(),
		WeeklyEndMs:   now.Add(48 * time.Hour).UnixMilli(),
		FetchedAt:     fetched,
	}
	if !windowResetPassed(fetched, passed, now) {
		t.Fatal("取快照时 end 在未来、现在已经过点，应判为过期")
	}
	if windowResetPassed(fetched, &quota.Window{IntervalEndMs: now.Add(time.Hour).UnixMilli()}, now) {
		t.Fatal("未来窗口不应被判过期")
	}
	if windowResetPassed(fetched, &quota.Window{IntervalEndMs: fetched.Add(-time.Minute).UnixMilli()}, now) {
		t.Fatal("上游返回的过去时间戳不应让缓存永不命中")
	}

	s := &Server{planCache: map[string]planEntry{
		"a1": {at: fetched, data: &quota.Plan{Window: passed}},
	}}
	if _, ok := s.planCached("a1"); ok {
		t.Fatal("窗口已过重置点，planCache 必须穿透")
	}
	freshWindow := &quota.Window{IntervalEndMs: now.Add(time.Hour).UnixMilli(), WeeklyEndMs: now.Add(48 * time.Hour).UnixMilli()}
	s2 := &Server{planCache: map[string]planEntry{
		"a1": {at: now.Add(-5 * time.Second), data: &quota.Plan{Window: freshWindow}},
	}}
	if _, ok := s2.planCached("a1"); !ok {
		t.Fatal("窗口未重置且 ttl 内应命中缓存")
	}
}

// rewriteTransport 把任意 host 的请求改写到测试服务器：
// planOrigin 会把 127.0.0.1 改写成 www.127.0.0.1，httptest 本身解析不了。
type rewriteTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (t rewriteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r2 := r.Clone(r.Context())
	u := *r.URL
	u.Scheme = t.target.Scheme
	u.Host = t.target.Host
	r2.URL = &u
	r2.Host = ""
	return t.base.RoundTrip(r2)
}

// 面板取套餐/窗口时：
//   - 窗口触顶（>=100%）要把账号挂到 end_time + grace；
//   - 普通调用命中缓存不重复打上游，fresh 调用穿透缓存；
//   - fresh 看到窗口已恢复（0%）要自动解除挂起。
func TestPlanForAccountSyncsPoolAndFresh(t *testing.T) {
	var mu sync.Mutex
	windowCalls := 0
	intervalPct := "100%"
	now := time.Now()
	intEnd := now.Add(2 * time.Hour).UnixMilli()
	weekEnd := now.Add(48 * time.Hour).UnixMilli()

	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/matrix/api/v1/commerce/get_membership_info":
			io.WriteString(w, `{"plan_type":3,"has_token_plan":true,"token_plan_tier":"Go","base_resp":{"status_code":0}}`)
		case "/backend/account/token_plan/remains_percent":
			mu.Lock()
			windowCalls++
			pct := intervalPct
			mu.Unlock()
			fmt.Fprintf(w, `{"model_remains":[{"model_name":"general","current_interval_used_percent":%q,"current_weekly_used_percent":"10%%","end_time":%d,"weekly_end_time":%d}],"base_resp":{"status_code":0}}`,
				pct, intEnd, weekEnd)
		default:
			http.NotFound(w, r)
		}
	}, "tok1")
	target, _ := url.Parse(f.srv.Cfg.Load().Upstream.BaseURL)
	f.srv.Quota.HTTP = &http.Client{Transport: rewriteTransport{target: target, base: http.DefaultTransport}}
	acct := f.srv.Store.List()[0]

	plan, err := f.srv.PlanForAccount(context.Background(), acct)
	if err != nil {
		t.Fatalf("PlanForAccount: %v", err)
	}
	if plan.Window == nil || plan.Window.IntervalUsedPercent != "100%" {
		t.Fatalf("窗口未解析: %+v", plan.Window)
	}
	st := f.srv.Pool.Snapshot()[acct.ID]
	if st.Available {
		t.Fatal("窗口 100% 后账号应被挂起")
	}
	wantUntil := time.UnixMilli(intEnd).Add(quotaResetGrace)
	if d := st.QuotaUntil.Sub(wantUntil); d < -2*time.Second || d > 2*time.Second {
		t.Fatalf("QuotaUntil = %v，期望约 %v", st.QuotaUntil, wantUntil)
	}

	// 普通二次调用：命中缓存，不再打窗口接口。
	if _, err := f.srv.PlanForAccount(context.Background(), acct); err != nil {
		t.Fatalf("缓存调用: %v", err)
	}
	mu.Lock()
	before := windowCalls
	mu.Unlock()
	if before != 1 {
		t.Fatalf("缓存期内窗口调用 = %d，期望 1", before)
	}

	// 上游窗口恢复：fresh 穿透缓存 → 解除挂起。
	mu.Lock()
	intervalPct = "0%"
	mu.Unlock()
	plan2, err := f.srv.PlanForAccount(quota.WithFresh(context.Background()), acct)
	if err != nil {
		t.Fatalf("fresh: %v", err)
	}
	if plan2.Window == nil || plan2.Window.IntervalUsedPercent != "0%" {
		t.Fatalf("fresh 未拿到新窗口: %+v", plan2.Window)
	}
	mu.Lock()
	after := windowCalls
	mu.Unlock()
	if after != before+1 {
		t.Fatalf("fresh 应重新打上游，窗口调用 = %d，期望 %d", after, before+1)
	}
	if st2 := f.srv.Pool.Snapshot()[acct.ID]; !st2.Available || !st2.QuotaUntil.IsZero() {
		t.Fatalf("窗口恢复后应解除挂起: %+v", st2)
	}
}

// 对话 429「Token Plan 用量上限」：失败后后台查窗口并挂到重置时刻，
// 不依赖面板被人打开。
func TestChatQuotaWindowSyncsPool(t *testing.T) {
	var mu sync.Mutex
	windowHits := 0
	now := time.Now()
	intEnd := now.Add(2 * time.Hour).UnixMilli()
	weekEnd := now.Add(48 * time.Hour).UnixMilli()

	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/messages":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"已达到 Token Plan 用量上限 (2056)"}}`)
		case "/backend/account/token_plan/remains_percent":
			mu.Lock()
			windowHits++
			mu.Unlock()
			fmt.Fprintf(w, `{"model_remains":[{"model_name":"general","current_interval_used_percent":"100%%","current_weekly_used_percent":"10%%","end_time":%d,"weekly_end_time":%d}],"base_resp":{"status_code":0}}`,
				intEnd, weekEnd)
		default:
			http.NotFound(w, r)
		}
	}, "tok1")
	target, _ := url.Parse(f.srv.Cfg.Load().Upstream.BaseURL)
	f.srv.Quota.HTTP = &http.Client{Transport: rewriteTransport{target: target, base: http.DefaultTransport}}
	acct := f.srv.Store.List()[0]

	resp, raw := f.post(t, "/v1/chat/completions", `{"model":"minimax-m3.1-flash","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("状态码 = %d，期望 429，body=%s", resp.StatusCode, raw)
	}

	wantUntil := time.UnixMilli(intEnd).Add(quotaResetGrace)
	deadline := time.Now().Add(3 * time.Second)
	for {
		st := f.srv.Pool.Snapshot()[acct.ID]
		if !st.QuotaUntil.IsZero() {
			if d := st.QuotaUntil.Sub(wantUntil); d < -2*time.Second || d > 2*time.Second {
				t.Fatalf("QuotaUntil = %v，期望约 %v", st.QuotaUntil, wantUntil)
			}
			if st.Available {
				t.Fatalf("挂起中应不可用: %+v", st)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("后台窗口同步未生效: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	hits := windowHits
	mu.Unlock()
	if hits != 1 {
		t.Fatalf("窗口同步调用 = %d，期望 1（应按账号去重）", hits)
	}
}
