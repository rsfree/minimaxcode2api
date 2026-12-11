package server

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linguo2625469/minimaxcode2api/internal/media"
	"github.com/linguo2625469/minimaxcode2api/internal/pool"
)

// get 发一个带鉴权的 GET（fixture 只提供了 POST 助手）。
func (f *fixture) get(t *testing.T, path string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, f.front.URL+path, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

// 图片生成：请求要按槽位编号，响应要把 output_url 映射成 OpenAI 的 data[].url。
func TestImagesGeneration(t *testing.T) {
	var mu sync.Mutex
	var got map[string]any

	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp/image_synthesize" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		got = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"code":0,"total_success":2,
			"success_items":[
				{"output_file":"slot_0.png","output_url":"https://cdn.test/a.png","has_image_output":true},
				{"output_file":"slot_1.png","output_url":"https://cdn.test/b.png","has_image_output":true}]}`)
	}, "tok1")

	resp, raw := f.post(t, "/v1/images/generations",
		`{"prompt":"一只橘猫","n":2,"size":"1792x1024","quality":"hd"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，body=%s", resp.StatusCode, raw)
	}

	mu.Lock()
	reqs, _ := got["requests"].([]any)
	mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("上游收到 %d 个槽位，期望 2，body=%v", len(reqs), got)
	}
	first, _ := reqs[0].(map[string]any)
	if first["output_file"] != "slot_0.png" {
		t.Fatalf("槽位名 = %v，期望 slot_0.png", first["output_file"])
	}
	if first["aspect_ratio"] != "16:9" {
		t.Fatalf("aspect_ratio = %v，1792x1024 应映射成 16:9", first["aspect_ratio"])
	}
	if first["resolution"] != "2K" {
		t.Fatalf("resolution = %v，quality=hd 应映射成 2K", first["resolution"])
	}

	var out struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解析响应: %v，body=%s", err, raw)
	}
	if len(out.Data) != 2 || out.Data[0].URL != "https://cdn.test/a.png" {
		t.Fatalf("data = %+v，期望两条 url", out.Data)
	}
}

// b64_json：必须按 magic bytes 判类型，而不是信上游的 Content-Type。
// 实测上游把 JPEG 标成 image/png，客户端按 header 解会坏。
func TestImagesB64SniffsRealType(t *testing.T) {
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F'}
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png") // 故意撒谎：内容是 JPEG
		_, _ = w.Write(jpeg)
	}))
	defer cdn.Close()

	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp/image_synthesize" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"code":0,"success_items":[{"output_file":"slot_0.png",
			"output_url":"`+cdn.URL+`/x.png","has_image_output":true}]}`)
	}, "tok1")

	resp, raw := f.post(t, "/v1/images/generations",
		`{"prompt":"x","response_format":"b64_json"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", resp.StatusCode, raw)
	}
	var out struct {
		Data []struct {
			B64 string `json:"b64_json"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Data) == 0 {
		t.Fatalf("解析响应: %v，body=%s", err, raw)
	}
	decoded, err := base64.StdEncoding.DecodeString(out.Data[0].B64)
	if err != nil {
		t.Fatalf("b64 解码失败: %v", err)
	}
	if len(decoded) < 3 || decoded[0] != 0xFF || decoded[1] != 0xD8 || decoded[2] != 0xFF {
		t.Fatalf("解码后不是 JPEG 原始字节: % x", decoded[:min(6, len(decoded))])
	}
}

// 402 是计费拦截：必须原样映射成 402，且不能换号重试（换号也一样扣不到）。
func TestImagesBillingNotRetried(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"code":402,"message":"plan balance has run out"}`)
	}, "tok1")

	resp, raw := f.post(t, "/v1/images/generations", `{"prompt":"x"}`)
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("状态码 = %d，期望 402，body=%s", resp.StatusCode, raw)
	}
	if n := f.upCalls(); n != 1 {
		t.Fatalf("上游被调用 %d 次，计费错误不应重试", n)
	}
	if !strings.Contains(string(raw), "insufficient_quota") {
		t.Fatalf("错误码未映射成 insufficient_quota: %s", raw)
	}
}

// 全部失败时不能装作成功，要把上游的第一条错误透出去。
func TestImagesAllFailedIs502(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"code":0,"total_success":0,"total_failed":1,
			"success_items":[],"failed_items":[{"output_file":"slot_0.png","error_msg":"upstream internal error"}]}`)
	}, "tok1")

	resp, raw := f.post(t, "/v1/images/generations", `{"prompt":"x"}`)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("状态码 = %d，期望 502，body=%s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "upstream internal error") {
		t.Fatalf("上游错误信息没透出: %s", raw)
	}
}

// 审核拒答要归因成 451 content_filter —— 重试无用，客户端应改内容。
func TestImagesContentFilterIs451(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"code":0,"total_success":0,"total_failed":1,
			"success_items":[],"failed_items":[{"output_file":"slot_0.png","error_msg":"prompt 违规"}]}`)
	}, "tok1")

	resp, raw := f.post(t, "/v1/images/generations", `{"prompt":"x"}`)
	if resp.StatusCode != http.StatusUnavailableForLegalReasons {
		t.Fatalf("状态码 = %d，期望 451，body=%s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "content_filter") {
		t.Fatalf("应归因成 content_filter: %s", raw)
	}
	// 审核拒答里也可能出现 "retry" 字样，绝不能被软失败重试逻辑捞走：
	// 重打一次既解决不了问题，还可能重复计费。
	if n := f.upCalls(); n != 1 {
		t.Fatalf("上游被调用 %d 次，审核拒答应只打 1 次", n)
	}
	// 账号不能被这条拒答打冷：冷却了后续正常请求也会被挡。
	if st, ok := f.srv.Pool.Snapshot()["acct-0"]; ok {
		if st.Failures != 0 {
			t.Fatalf("审核拒答不该计入账号失败，failures=%d", st.Failures)
		}
		if !st.Available {
			t.Fatal("审核拒答不该让账号进入冷却")
		}
	}
}

const contentRejectBody = `{"code":0,"total_success":0,"total_failed":1,
	"success_items":[],"failed_items":[{"output_file":"slot_0.png","error_msg":"prompt 违规，涉及敏感内容"}]}`

// 同一内容被拒后要进负缓存：第二次不再打上游，直接回同一条 451。
func TestImagesContentFilterNegativeCache(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, contentRejectBody)
	}, "tok1")

	body := `{"prompt":"违规内容","size":"1K"}`
	resp1, raw1 := f.post(t, "/v1/images/generations", body)
	if resp1.StatusCode != http.StatusUnavailableForLegalReasons {
		t.Fatalf("首次状态码 = %d，期望 451，body=%s", resp1.StatusCode, raw1)
	}
	if n := f.upCalls(); n != 1 {
		t.Fatalf("首次应只打 1 次上游，实际 %d", n)
	}

	resp2, raw2 := f.post(t, "/v1/images/generations", body)
	if resp2.StatusCode != http.StatusUnavailableForLegalReasons {
		t.Fatalf("命中缓存状态码 = %d，期望 451，body=%s", resp2.StatusCode, raw2)
	}
	if got := resp2.Header.Get("X-Content-Cache"); got != "hit" {
		t.Fatalf("缓存命中应带 X-Content-Cache: hit，实际 %q", got)
	}
	if n := f.upCalls(); n != 1 {
		t.Fatalf("缓存命中后不该再打上游，实际共 %d 次", n)
	}
	if !strings.Contains(string(raw2), "content_filter") {
		t.Fatalf("回放的错误码应保持 content_filter: %s", raw2)
	}

	// 换一个 prompt 就是另一条内容，必须重新问上游（否则缓存会误杀）。
	resp3, _ := f.post(t, "/v1/images/generations", `{"prompt":"另一段内容","size":"1K"}`)
	if resp3.StatusCode != http.StatusUnavailableForLegalReasons {
		t.Fatalf("新内容状态码 = %d，期望 451", resp3.StatusCode)
	}
	if n := f.upCalls(); n != 2 {
		t.Fatalf("不同 prompt 应重新打上游，实际共 %d 次", n)
	}
}

// 上游直接回 451（业务码）时同样要透出 451、不换号、不记账、进负缓存。
func TestImagesUpstream451(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnavailableForLegalReasons)
		io.WriteString(w, `{"code":451,"message":"content blocked by policy"}`)
	}, "tok1")

	resp, raw := f.post(t, "/v1/images/generations", `{"prompt":"blocked"}`)
	if resp.StatusCode != http.StatusUnavailableForLegalReasons {
		t.Fatalf("状态码 = %d，期望 451，body=%s", resp.StatusCode, raw)
	}
	if n := f.upCalls(); n != 1 {
		t.Fatalf("451 不该换号重试，上游被调用 %d 次", n)
	}
	if st, ok := f.srv.Pool.Snapshot()["acct-0"]; ok && st.Failures != 0 {
		t.Fatalf("451 不该计入账号失败，failures=%d", st.Failures)
	}
}

// 池的两种容量错误在媒体链路上必须与文本链路同口径：
// 没账号 → 503 no_account；全冷却/在途满 → 429 all_accounts_busy。
// 两者都要带 Retry-After，否则客户端会把冷却当 5xx 重试风暴。
func TestMediaCapacityErrors(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"无账号", pool.ErrNoAccount, http.StatusServiceUnavailable, "no_account"},
		{"全冷却", pool.ErrAllBusy, http.StatusTooManyRequests, "all_accounts_busy"},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		writeMediaError(w, c.err)
		raw := w.Body.String()
		if w.Code != c.status {
			t.Fatalf("%s: 状态码 = %d，期望 %d，body=%s", c.name, w.Code, c.status, raw)
		}
		if !strings.Contains(raw, c.code) {
			t.Fatalf("%s: 错误码应为 %s，body=%s", c.name, c.code, raw)
		}
		if w.Header().Get("Retry-After") == "" {
			t.Fatalf("%s: 缺 Retry-After", c.name)
		}
	}
}

// 402 的提示必须跟着上游措辞走：视频是"缺积分"，图片是"窗口限额"。
// 曾经一律加"不是余额不足"，把视频用户往反方向带。
func TestBillingHintMatchesUpstream(t *testing.T) {
	imgMsg := "the user's plan balance has run out; this is a billing limit on the user's own subscription plan"
	got := billingHint(imgMsg)
	if !strings.Contains(got, "限额触顶") || !strings.Contains(got, "无需充值") {
		t.Fatalf("图片口径不对: %s", got)
	}

	vidMsg := "the configured payment sources have insufficient allowance or credits for this video; this task costs 280 credits"
	got = billingHint(vidMsg)
	if !strings.Contains(got, "积分不足") || strings.Contains(got, "不是余额不足") {
		t.Fatalf("视频口径不对: %s", got)
	}

	// 认不出来的措辞就别乱加提示。
	other := "something unexpected"
	if billingHint(other) != other {
		t.Fatalf("未知措辞不该被加提示: %s", billingHint(other))
	}
}

// 402 之后：同一次请求内换号重试；且该账号在**该工具**上进入冷却，
// 后续请求不会再撞它。（其他模型/工具不受影响，见 pool 的 scope 单测。）
func TestImagesBillingRetriesAndCoolsScope(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			io.WriteString(w, `{"code":402,"message":"plan balance has run out"}`)
			return
		}
		io.WriteString(w, `{"code":0,"success_items":[{"output_file":"slot_0.png",
			"output_url":"https://cdn.hailuoai.com/x.png","has_image_output":true}]}`)
	}, "tok1", "tok2")

	resp1, raw1 := f.post(t, "/v1/images/generations", `{"prompt":"x"}`)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("首个请求状态码 = %d，期望 200（402 应换号重试），body=%s", resp1.StatusCode, raw1)
	}

	hits := f.upHits()
	if len(hits) != 2 {
		t.Fatalf("上游应收到 2 次调用（欠费账号 + 健康账号），实际 %d: %v", len(hits), hits)
	}
	if hits[0] == hits[1] {
		t.Fatalf("402 后仍打到同一账号(%s)：换号没生效", hits[0])
	}

	// 第三个请求应直接落到健康账号：欠费账号在该工具 scope 上已冷却。
	resp2, raw2 := f.post(t, "/v1/images/generations", `{"prompt":"x"}`)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("第二个请求状态码 = %d，期望 200，body=%s", resp2.StatusCode, raw2)
	}
	hits = f.upHits()
	if len(hits) != 3 || hits[2] != hits[1] {
		t.Fatalf("冷却未生效：调用序列 %v，期望第 3 次仍是健康账号 %s", hits, hits[1])
	}
}

// shrinkImageRetryDelay 把补打间隔压到毫秒级，避免单测真的睡 1.2s。
func shrinkImageRetryDelay(t *testing.T) {
	t.Helper()
	old := imageSoftRetryDelay
	imageSoftRetryDelay = time.Millisecond
	t.Cleanup(func() { imageSoftRetryDelay = old })
}

const softSlotFailBody = `{"code":0,"total_success":0,"total_failed":1,
	"success_items":[],"failed_items":[{"output_file":"slot_0.png",
	"error_msg":"image generation failed: request failed; please retry the same request shortly, or try again later if the issue persists"}]}`

// 上游槽位软失败（HTTP 200 + success=false + "please retry"）必须换号补打，
// 而不是把 502 透给客户端 —— 实测同一条 payload 二打就能出图。
func TestImagesSoftFailureRetried(t *testing.T) {
	shrinkImageRetryDelay(t)
	var mu sync.Mutex
	calls := 0
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			io.WriteString(w, softSlotFailBody)
			return
		}
		io.WriteString(w, `{"code":0,"total_success":1,
			"success_items":[{"output_file":"slot_0.png","output_url":"https://cdn.test/a.png","has_image_output":true}]}`)
	}, "tok1")

	resp, raw := f.post(t, "/v1/images/generations", `{"prompt":"x"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（软失败应补打成功），body=%s", resp.StatusCode, raw)
	}
	if n := f.upCalls(); n != 2 {
		t.Fatalf("上游被调用 %d 次，期望 2（1 次软失败 + 1 次补打）", n)
	}
	if !strings.Contains(string(raw), "https://cdn.test/a.png") {
		t.Fatalf("补打成功后应回图片 URL: %s", raw)
	}
}

// 补打次数有上限：连续软失败仍然收口成 502，且不能无限重打。
func TestImagesSoftFailureGivesUp(t *testing.T) {
	shrinkImageRetryDelay(t)
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, softSlotFailBody)
	}, "tok1")

	resp, raw := f.post(t, "/v1/images/generations", `{"prompt":"x"}`)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("状态码 = %d，期望 502，body=%s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "generation_failed") {
		t.Fatalf("错误码应为 generation_failed: %s", raw)
	}
	if n := f.upCalls(); n != maxImageSoftRetries+1 {
		t.Fatalf("上游被调用 %d 次，期望 %d", n, maxImageSoftRetries+1)
	}
}

// 池满时排队等槽位，不能立刻 429；但「全在冷却」是账号级故障，必须快速失败，
// 否则客户端会被白等到 pool.max_wait（默认 60s）。
func TestImagesAllCoolingFailsFast(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("全冷却时不该打到上游")
	}, "tok1")

	f.srv.Pool.Failure("acct-0", http.StatusTooManyRequests, "")

	begin := time.Now()
	resp, raw := f.post(t, "/v1/images/generations", `{"prompt":"x"}`)
	elapsed := time.Since(begin)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("状态码 = %d，期望 429，body=%s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "all_accounts_busy") {
		t.Fatalf("错误码应为 all_accounts_busy: %s", raw)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("全冷却时耗时 %v，应立即失败而不是排队", elapsed)
	}
}

// 短耗时的空响应（200 无 body）按链路抖动处理：补打一次就能救回。
// 关键是不能把 Go 的 "unexpected end of JSON input" 透给客户端。
func TestImagesEmptyResponseRetried(t *testing.T) {
	shrinkImageRetryDelay(t)
	var mu sync.Mutex
	calls := 0
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			// 模拟上游只回响应头、没有 body。
			w.Header().Set("X-Request-Id", "trace-empty-1")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"code":0,"total_success":1,
			"success_items":[{"output_file":"slot_0.png","output_url":"https://cdn.test/a.png","has_image_output":true}]}`)
	}, "tok1")

	resp, raw := f.post(t, "/v1/images/generations", `{"prompt":"x"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（空响应应补打成功），body=%s", resp.StatusCode, raw)
	}
	if n := f.upCalls(); n != 2 {
		t.Fatalf("上游被调用 %d 次，期望 2（1 次空响应 + 1 次补打）", n)
	}
}

// 长耗时的空响应不再补打：上游是跑到超时才吐空 body，重打只会再烧一次配额。
// 对外必须是 502 + upstream_empty + 可执行建议，而不是 JSON 解析错误。
func TestImagesEmptyResponseSlowGivesUp(t *testing.T) {
	old := emptyResponseRetryWindow
	emptyResponseRetryWindow = time.Millisecond
	t.Cleanup(func() { emptyResponseRetryWindow = old })

	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		// 让耗时超过 retry window，模拟"跑到超时才断开"。
		time.Sleep(5 * time.Millisecond)
		w.Header().Set("X-Request-Id", "trace-empty-slow")
		w.WriteHeader(http.StatusOK)
	}, "tok1")

	resp, raw := f.post(t, "/v1/images/generations", `{"prompt":"x"}`)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("状态码 = %d，期望 502，body=%s", resp.StatusCode, raw)
	}
	if n := f.upCalls(); n != 1 {
		t.Fatalf("上游被调用 %d 次，期望 1（长耗时不应补打）", n)
	}
	if got := resp.Header.Get("Retry-After"); got != "10" {
		t.Fatalf("Retry-After = %q，期望 10", got)
	}
	body := string(raw)
	if strings.Contains(body, "unexpected end of JSON") {
		t.Fatalf("不应透出 Go 的 JSON 解析错误: %s", body)
	}
	for _, want := range []string{"upstream_empty", "空响应", "trace-empty-slow"} {
		if !strings.Contains(body, want) {
			t.Fatalf("错误体缺少 %q: %s", want, body)
		}
	}
}

// 所有账号都在 402 冷却时，必须回 402 insufficient_quota，而不是 502：
// 502 会让运维去查上游网络，而真实处置是补号/等额度窗口重置。
func TestImagesAllBillingIs402(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"code":402,"message":"plan balance has run out"}`)
	}, "tok1", "tok2")

	resp, raw := f.post(t, "/v1/images/generations", `{"prompt":"x"}`)
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("状态码 = %d，期望 402，body=%s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "insufficient_quota") {
		t.Fatalf("错误码应为 insufficient_quota: %s", raw)
	}

	// 第二次：两个账号都在该工具 scope 上冷却，Pick 直接返回 ErrAllBilling。
	resp2, raw2 := f.post(t, "/v1/images/generations", `{"prompt":"x"}`)
	if resp2.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("冷却后状态码 = %d，期望 402（不能退化成 502），body=%s", resp2.StatusCode, raw2)
	}
	if !strings.Contains(string(raw2), "insufficient_quota") {
		t.Fatalf("冷却后错误码应为 insufficient_quota: %s", raw2)
	}
}

// 响应超限（上游回显参考图导致）必须映射成明确的 502，而不是 upstream_error 兜底：
// 客户端要知道是"图太大"，才会去压图。
func TestImageBodyTooLargeMapping(t *testing.T) {
	perr := imageErrorFromMedia(&media.BodyTooLarge{
		Tool: "image_synthesize", HTTPStatus: http.StatusOK, Limit: 96 << 20,
	})
	if perr.Status != http.StatusBadGateway {
		t.Fatalf("状态码 = %d，期望 502", perr.Status)
	}
	if perr.Code != "upstream_response_too_large" {
		t.Fatalf("错误码 = %q，期望 upstream_response_too_large", perr.Code)
	}
	if !strings.Contains(perr.Message, "参考图") || !strings.Contains(perr.Message, "96MB") {
		t.Fatalf("消息应指出参考图与上限: %s", perr.Message)
	}
}
