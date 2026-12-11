package media

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 200 + 空 body 必须分类成 ErrEmptyResponse，而不是 JSON 解析错误。
//
// 线上原症状是客户端收到 "media response image_synthesize 不是合法 JSON:
// unexpected end of JSON input" —— 一句 Go 内部错误，既指不出是上游的问题，
// 也会把运维带向"查 JSON 库"。
func TestCallEmptyBodyIsClassified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", "trace-abc123")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK) // 不写 body
	}))
	defer srv.Close()

	c := New(5 * time.Second)
	_, err := c.Call(context.Background(), srv.URL, "tok", ToolImageSynthesize, map[string]any{})
	if err == nil {
		t.Fatal("空 body 应该报错")
	}
	if !errors.Is(err, ErrEmptyResponse) {
		t.Fatalf("错误未归类为 ErrEmptyResponse: %v", err)
	}
	var er *EmptyResponse
	if !errors.As(err, &er) {
		t.Fatalf("错误类型 = %T，期望 *EmptyResponse", err)
	}
	if er.Tool != ToolImageSynthesize {
		t.Fatalf("Tool = %q", er.Tool)
	}
	if er.RequestID != "trace-abc123" {
		t.Fatalf("RequestID = %q，期望 trace-abc123", er.RequestID)
	}
	if er.Elapsed <= 0 {
		t.Fatalf("Elapsed 应覆盖完整请求耗时，得到 %v", er.Elapsed)
	}
	if strings.Contains(err.Error(), "unexpected end of JSON") {
		t.Fatalf("不应把 Go 的 JSON 解析错误透出: %v", err)
	}
}

// 非 JSON 的脏响应要带上 body 前缀，方便判断是不是上游换了协议/被 WAF 拦了。
func TestCallNonJSONIncludesBodyHead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html><body>502 Bad Gateway</body></html>"))
	}))
	defer srv.Close()

	c := New(5 * time.Second)
	_, err := c.Call(context.Background(), srv.URL, "tok", ToolImageSynthesize, map[string]any{})
	if err == nil {
		t.Fatal("脏响应应该报错")
	}
	if errors.Is(err, ErrEmptyResponse) {
		t.Fatal("非空的脏响应不该被当成空响应")
	}
	if !strings.Contains(err.Error(), "502 Bad Gateway") {
		t.Fatalf("错误里应带 body 前缀，得到: %v", err)
	}
}

// 业务错误仍然走 media.Error，不能被空响应分类抢走。
func TestCallBusinessCodeStillMediaError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":402,"message":"plan balance has run out"}`))
	}))
	defer srv.Close()

	c := New(5 * time.Second)
	_, err := c.Call(context.Background(), srv.URL, "tok", ToolImageSynthesize, map[string]any{})
	var me *Error
	if !errors.As(err, &me) {
		t.Fatalf("错误类型 = %T，期望 *Error: %v", err, err)
	}
	if !me.IsBilling() {
		t.Fatalf("code = %d，期望 402", me.Code)
	}
}

// 响应超过上限时必须报 BodyTooLarge，而不是截断后当成 JSON 解析失败。
//
// 线上原始症状：image_synthesize 的响应把参考图 data URI 原样回显，
// 4K 图生图的响应 >8MB，被 io.LimitReader 截断在 8,388,608 字节，
// json.Unmarshal 报 "unexpected end of JSON input"，看起来像上游 JSON 坏了。
func TestCallBodyTooLargeIsClassified(t *testing.T) {
	old := maxBody
	maxBody = 1024
	t.Cleanup(func() { maxBody = old })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		// 合法 JSON 的开头 + 2KB 的"参考图回显"，总长度超过上限。
		_, _ = w.Write([]byte(`{"code":0,"success_items":[{"input_source":"data:image/png;base64,`))
		_, _ = w.Write([]byte(strings.Repeat("A", 2048)))
		_, _ = w.Write([]byte(`"}]}`))
	}))
	defer srv.Close()

	c := New(5 * time.Second)
	_, err := c.Call(context.Background(), srv.URL, "tok", ToolImageSynthesize, map[string]any{})
	if !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("错误未归类为 ErrBodyTooLarge: %v", err)
	}
	var bl *BodyTooLarge
	if !errors.As(err, &bl) || bl.Limit != 1024 {
		t.Fatalf("错误类型/上限不对: %#v", bl)
	}
	if strings.Contains(err.Error(), "unexpected end of JSON") {
		t.Fatalf("不应把截断报成 JSON 解析错误: %v", err)
	}
}

// 恰好等于上限的响应仍然要按正常 JSON 解析（边界不能误判）。
func TestCallBodyAtLimitStillParses(t *testing.T) {
	old := maxBody
	maxBody = 64
	t.Cleanup(func() { maxBody = old })

	body := []byte(`{"code":0}`)
	pad := 64 - len(body) // 用空格把 body 垫到恰好 64 字节，JSON 仍合法
	payload := append(append([]byte{}, body...), []byte(strings.Repeat(" ", pad))...)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	c := New(5 * time.Second)
	if _, err := c.Call(context.Background(), srv.URL, "tok", ToolImageSynthesize, map[string]any{}); err != nil {
		t.Fatalf("恰好等于上限应正常解析，得到: %v", err)
	}
}
