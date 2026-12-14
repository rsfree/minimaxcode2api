package upstream

import (
	"net/http"
	"strings"
	"testing"
)

// 额度不足有三种上游写法，都必须识别成「计费」，
// 否则账号不会进额度冷却，每个请求都要白打一次上游。
func TestBillingError(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"HTTP 402", 402, `{"error":{"type":"billing_error","message":"x"}}`, true},
		{"400 + insufficient_quota 类型", 400, `{"error":{"type":"insufficient_quota","message":"x"}}`, true},
		{"400 + plan balance 文案", 400, `{"error":{"type":"invalid_request_error","message":"the user's plan balance has run out"}}`, true},
		{"400 + insufficient quota 文案", 400, `{"error":{"message":"Insufficient quota for this request"}}`, true},
		// 参数错不能被误判成额度问题，否则会把好账号冷却掉。
		{"400 参数错", 400, `{"error":{"type":"invalid_request_error","message":"max_tokens must be positive"}}`, false},
		{"500", 500, `{"error":{"type":"server_error","message":"boom"}}`, false},
		{"空 body", 500, ``, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := ParseError(c.status, strings.NewReader(c.body))
			if got := e.BillingError(); got != c.want {
				t.Fatalf("BillingError() = %v，期望 %v（status=%d body=%s）", got, c.want, c.status, c.body)
			}
		})
	}
}

// 402 必须可换号：每个账号是独立订阅，一个欠费不代表整池欠费。
//
// 旧口径（"同一个 plan 的同一个池，换号无意义"）只在单账号成立；
// 2026-12-04 生产实测：3 个账号 2 个欠费，不换号会把本可成功的请求
// 直接回 402。账号冷却仍由 pool.Failure(id, 402) 负责。
func TestBillingRetryableAcrossAccounts(t *testing.T) {
	e := ParseError(http.StatusPaymentRequired, strings.NewReader(`{"error":{"message":"insufficient balance (1008)"}}`))
	if !e.Retryable() {
		t.Fatal("402 应允许换号重试（账号维度额度）")
	}
	if !e.BillingError() {
		t.Fatal("402 仍应被识别为计费错误，用于账号冷却")
	}
}

// 窗口限额触顶与通用 429 / 模型权限 402 区分：前者要等窗口重置。
func TestQuotaWindowError(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"429 + Token Plan 用量上限", 429, `{"error":{"type":"rate_limit_error","message":"已达到 Token Plan 用量上限 (2056)"}}`, true},
		{"402 plan balance", 402, `{"error":{"message":"the user's plan balance has run out"}}`, true},
		{"400 insufficient quota", 400, `{"error":{"message":"Insufficient quota for this request"}}`, true},
		{"429 通用频控不算", 429, `{"error":{"type":"rate_limit_error","message":"too many requests"}}`, false},
		{"402 权限 insufficient balance 不算", 402, `{"error":{"message":"insufficient balance (1008)"}}`, false},
		{"400 参数错不算", 400, `{"error":{"message":"max_tokens must be positive"}}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := ParseError(c.status, strings.NewReader(c.body))
			if got := e.QuotaWindowError(); got != c.want {
				t.Fatalf("QuotaWindowError() = %v，期望 %v（body=%s）", got, c.want, c.body)
			}
		})
	}
	if QuotaWindowMessage("") {
		t.Fatal("空文案不应命中")
	}
}
