package server

import (
	"encoding/json"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
)

// 402 是**账号维度**的拒绝：池里第一个账号欠费时，必须换号重试，
// 而不是把 402 直接甩给客户端。
//
// 背景（2026-12-04 生产实测）：3 个账号里有 2 个余额耗尽，M4 四条请求
// 挂了 2 条 402，而另外 2 条在同型号上成功 —— 说明"换号无意义"的旧假设
// 只在单账号池成立。
func TestChatRetriesBillingErrorOnOtherAccount(t *testing.T) {
	var hits int32
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) == 1 {
			w.WriteHeader(http.StatusPaymentRequired)
			io.WriteString(w, `{"type":"error","error":{"type":"insufficient_balance","message":"insufficient balance (1008)"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, anthropicMessageOK)
	}, "tok1", "tok2")

	resp, raw := f.post(t, "/v1/chat/completions",
		`{"model":"minimax-m3.1-flash","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（402 应换号），body=%s", resp.StatusCode, raw)
	}
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Fatalf("上游命中 %d 次，期望 2（欠费账号 + 健康账号）", got)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if out["model"] != "minimax-m3.1-flash" {
		t.Fatalf("model = %v，期望 minimax-m3.1-flash", out["model"])
	}
}

// 全部账号都欠费：重试完全部账号后如实回 402，且 code 要能区分"余额"与"请求错"。
func TestChatBillingErrorAllAccounts(t *testing.T) {
	var hits int32
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusPaymentRequired)
		io.WriteString(w, `{"type":"error","error":{"type":"insufficient_balance","message":"insufficient balance (1008)"}}`)
	}, "tok1", "tok2")

	resp, raw := f.post(t, "/v1/chat/completions",
		`{"model":"minimax-m3.1-flash","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("状态码 = %d，期望 402，body=%s", resp.StatusCode, raw)
	}
	var out struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if out.Error.Code != "insufficient_quota" {
		t.Fatalf("code = %q，期望 insufficient_quota（body=%s）", out.Error.Code, raw)
	}
	// 两个账号各打一次；第三个 attempt 会因 Pick 不到账号而结束。
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Fatalf("上游命中 %d 次，期望 2（每个账号一次）", got)
	}
}
