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
)

// newImageServer 起一个只回固定图片的图源。
func newImageServer(t *testing.T, png []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gull.png" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// captureUpstream 返回一个会记录请求体的假上游。
func captureUpstream(t *testing.T, dst *map[string]any, mu *sync.Mutex) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		*dst = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicMessageOK)
	}
}

// 对话里的公网图片必须由网关先下载再内联：上游会自己出网拉 URL，
// 而它的出网不稳定（线上实测 wikimedia TLS handshake timeout → 400 / 2013）。
func TestChatInlinesImageURL(t *testing.T) {
	png, err := base64.StdEncoding.DecodeString(tinyPNG)
	if err != nil {
		t.Fatalf("测试数据损坏: %v", err)
	}
	imgSrv := newImageServer(t, png)
	var mu sync.Mutex
	var got map[string]any
	f := newFixture(t, captureUpstream(t, &got, &mu), "tok1")
	f.srv.fetchAllowPrivate = true // httptest 监听 127.0.0.1

	resp, raw := f.post(t, "/v1/chat/completions", `{"model":"minimax-m3.1-flash","messages":[
		{"role":"user","content":[
			{"type":"text","text":"what is this"},
			{"type":"image_url","image_url":{"url":"`+imgSrv.URL+`/gull.png"}}
		]}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，body=%s", resp.StatusCode, raw)
	}

	mu.Lock()
	defer mu.Unlock()
	msgs, _ := got["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatalf("上游没收到 messages: %v", got)
	}
	content, _ := msgs[0].(map[string]any)["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("content = %v，期望 text + image 两块", content)
	}
	img, _ := content[1].(map[string]any)
	src, _ := img["source"].(map[string]any)
	if src["type"] != "base64" {
		t.Fatalf("source.type = %v，期望 base64（URL 必须先内联）", src["type"])
	}
	if src["media_type"] != "image/png" {
		t.Fatalf("media_type = %v，期望 image/png", src["media_type"])
	}
	if src["data"] != tinyPNG {
		t.Fatalf("data 与图片原字节不一致")
	}
	if _, ok := src["url"]; ok {
		t.Fatalf("内联后不应再带 url: %v", src)
	}
}

// 图源取不到时必须快速失败并指名是哪张图，不能把 URL 丢给上游换一个 2013。
func TestChatImageFetchFailsFast(t *testing.T) {
	imgSrv := newImageServer(t, []byte("x"))
	var mu sync.Mutex
	var got map[string]any
	f := newFixture(t, captureUpstream(t, &got, &mu), "tok1")
	f.srv.fetchAllowPrivate = true

	resp, raw := f.post(t, "/v1/chat/completions", `{"model":"minimax-m3.1-flash","messages":[
		{"role":"user","content":[{"type":"image_url","image_url":{"url":"`+imgSrv.URL+`/missing.png"}}]}]}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("状态码 = %d，期望 400，body=%s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "fetch_failed") {
		t.Fatalf("错误码应为 fetch_failed: %s", raw)
	}
	if !strings.Contains(string(raw), "messages[0].content[0].image_url.url") {
		t.Fatalf("错误信息应指出是哪张图: %s", raw)
	}
	if n := f.upCalls(); n != 0 {
		t.Fatalf("图片取不到时不该打上游，实际 %d 次", n)
	}
}

// 200 但返回 HTML（登录页/错误页）同样要拦：让上游拿 HTML 去"看图"，
// 报出来的错误更不可读。
func TestChatImageNotImageContentType(t *testing.T) {
	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html>login</html>")
	}))
	defer htmlSrv.Close()

	var mu sync.Mutex
	var got map[string]any
	f := newFixture(t, captureUpstream(t, &got, &mu), "tok1")
	f.srv.fetchAllowPrivate = true

	resp, raw := f.post(t, "/v1/chat/completions", `{"model":"minimax-m3.1-flash","messages":[
		{"role":"user","content":[{"type":"image_url","image_url":{"url":"`+htmlSrv.URL+`/x"}}]}]}`)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), "invalid_image") {
		t.Fatalf("状态码 = %d，期望 400/invalid_image，body=%s", resp.StatusCode, raw)
	}
}

// 上游自己的 CDN 原样透传：它一定取得到，内联只是白搬流量。
func TestChatKeepsUpstreamCDNImage(t *testing.T) {
	var mu sync.Mutex
	var got map[string]any
	f := newFixture(t, captureUpstream(t, &got, &mu), "tok1")

	const cdn = "https://cdn.hailuoai.com/mcp/a.png"
	resp, raw := f.post(t, "/v1/chat/completions", `{"model":"minimax-m3.1-flash","messages":[
		{"role":"user","content":[{"type":"image_url","image_url":{"url":"`+cdn+`"}}]}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，body=%s", resp.StatusCode, raw)
	}
	mu.Lock()
	defer mu.Unlock()
	msgs, _ := got["messages"].([]any)
	content, _ := msgs[0].(map[string]any)["content"].([]any)
	src, _ := content[0].(map[string]any)["source"].(map[string]any)
	if src["type"] != "url" || src["url"] != cdn {
		t.Fatalf("上游 CDN 应原样透传，实际 %v", src)
	}
}

// Anthropic 入口（/v1/messages 直通）同样要内联 source.type=url，
// 否则 Claude Code 这类客户端贴 URL 就会撞上同一个 2013。
func TestMessagesInlinesImageURL(t *testing.T) {
	png, err := base64.StdEncoding.DecodeString(tinyPNG)
	if err != nil {
		t.Fatalf("测试数据损坏: %v", err)
	}
	imgSrv := newImageServer(t, png)
	var mu sync.Mutex
	var got map[string]any
	f := newFixture(t, captureUpstream(t, &got, &mu), "tok1")
	f.srv.fetchAllowPrivate = true

	resp, raw := f.post(t, "/v1/messages", `{"model":"minimax-m3.1-flash","max_tokens":32,"messages":[
		{"role":"user","content":[
			{"type":"text","text":"describe"},
			{"type":"image","source":{"type":"url","url":"`+imgSrv.URL+`/gull.png"}}
		]}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，body=%s", resp.StatusCode, raw)
	}

	mu.Lock()
	defer mu.Unlock()
	msgs, _ := got["messages"].([]any)
	content, _ := msgs[0].(map[string]any)["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("content = %v，期望 text + image 两块", content)
	}
	src, _ := content[1].(map[string]any)["source"].(map[string]any)
	if src["type"] != "base64" || src["media_type"] != "image/png" || src["data"] != tinyPNG {
		t.Fatalf("Anthropic image block 未正确内联: %v", src)
	}
	// 其它字段（text）不能被改写弄丢。
	if content[0].(map[string]any)["text"] != "describe" {
		t.Fatalf("文本块被改坏了: %v", content[0])
	}
}

// image_url 直接写成字符串（部分客户端如此）也要能内联：
// convert 只认对象形态，字符串会被降级成纯文本。
func TestChatInlinesStringImageURL(t *testing.T) {
	png, err := base64.StdEncoding.DecodeString(tinyPNG)
	if err != nil {
		t.Fatalf("测试数据损坏: %v", err)
	}
	imgSrv := newImageServer(t, png)
	var mu sync.Mutex
	var got map[string]any
	f := newFixture(t, captureUpstream(t, &got, &mu), "tok1")
	f.srv.fetchAllowPrivate = true

	resp, raw := f.post(t, "/v1/chat/completions", `{"model":"minimax-m3.1-flash","messages":[
		{"role":"user","content":[{"type":"image_url","image_url":"`+imgSrv.URL+`/gull.png"}]}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，body=%s", resp.StatusCode, raw)
	}
	mu.Lock()
	defer mu.Unlock()
	msgs, _ := got["messages"].([]any)
	content, _ := msgs[0].(map[string]any)["content"].([]any)
	src, _ := content[0].(map[string]any)["source"].(map[string]any)
	if src["type"] != "base64" {
		t.Fatalf("字符串形态的 image_url 也应内联，实际 %v", src)
	}
}
