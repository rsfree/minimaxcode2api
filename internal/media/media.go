// Package media 调用 MiniMax Code 的媒体网关。
//
// 文本走 /mavis/api/v1/llm/v1/messages（Anthropic Messages 协议），媒体走
// /mavis/api/v1/mcp/<tool> —— 是两条独立通道，鉴权相同（Bearer，无需签名）。
//
// 一个必须记住的差异：**业务错误放在 body 的 code 字段里，HTTP 状态不可靠**。
// 同一批工具并不统一：image_synthesize / remove_image_background 缺必填字段回 400，
// upload_to_cdn 回 200 + code=400（2026-11-17 空载荷实测）。所以调用方不能只看
// 状态码，必须解析 code：
//
//	0    成功
//	400  参数问题（换号也一样失败，直接透出）
//	402  计费拦截（余额/套餐不够，重试无意义）
//	401  账号失效（该换号）
//
// 忽略这一点的后果是：余额不足被当成"成功"，客户端拿到一个没有 output_url
// 的空响应。
package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// 工具名（对应上游 /mavis/api/v1/mcp/<tool>）。
const (
	ToolImageSynthesize = "image_synthesize"
	ToolVideoSubmit     = "submit_video_generation"
	ToolVideoQuery      = "query_video_generation"
	ToolSpeech          = "synthesize_speech"
	ToolTranscribe      = "listen_audio"
	ToolVoiceList       = "get_voice_list"
	ToolMusic           = "batch_text_to_music"
	// batch_text_to_audio 与 images_understand 以前只声明没路由，现在分别由
	// ToolTextToAudio（批量 TTS，尚未对外）与 ToolDescribeImages 使用。
	ToolTextToAudio = "batch_text_to_audio"

	// 以下常量值是**HTTP 路径用的短名**，不是 /mcp/tools 目录里带 matrix_ 前缀的名字
	// —— 实测（2026-11-17，{} 空载荷探活）：`/mcp/matrix_*` 一律 404，短名才受理。
	// 而且有两个不是简单去前缀，照目录名拼会直接 404：
	//   matrix_describe_images      → images_understand
	//   matrix_reverse_image_search → image_reverse_search
	// 换工具名前请先空载荷探一次，别硬拼。
	ToolGenVideos          = "gen_videos" // 同步出片：自带轮询，直回 output_url
	ToolRemoveBackground   = "remove_image_background"
	ToolEnhanceImage       = "enhance_image" // 2× 超分
	ToolReverseImageSearch = "image_reverse_search"
	ToolDescribeImages     = "images_understand"
	ToolVideosUnderstand   = "videos_understand"
	ToolAudiosUnderstand   = "audios_understand"
	ToolUploadToCDN        = "upload_to_cdn"
)

// maxBody 限制单次响应体大小。媒体接口只回 URL 与元数据，8MB 足够宽裕；
// 真有大 body 说明上游变了，宁可报错也不要吃满内存。
const maxBody = 8 << 20

// ErrEmptyResponse 上游回了 200 但响应体为空。
//
// 这不是"JSON 写坏了"，而是一个**独立的故障类别**：body 一个字节都没有，
// 既没有 code 也没有产物。实测（2026-12-11 线上）出图跑到 116~143s 后
// 收到这种响应，同期直连同一账号的 1K/4K/三并发请求都正常 —— 属于上游
// 网关层超时/内部错误后只回了响应头，与请求参数和账号健康都无关。
//
// 单独分类的意义：
//   - 对外不能再回 "unexpected end of JSON input"（Go 内部错误，运维看不出是什么）
//   - 不能当成"参数错"（400）让客户端去改请求
//   - 重试策略要能按耗时区分：短耗时可能是链路抖动，长耗时重打只会再烧一次配额
var ErrEmptyResponse = errors.New("媒体上游返回空响应（200 无 body）")

// EmptyResponse 带诊断字段的空响应错误。
type EmptyResponse struct {
	Tool       string
	HTTPStatus int
	// Elapsed 从请求发出到响应体读完的总耗时。上游"跑到超时才吐空 body"
	// 与"立刻回空"是两种成因，调用方据此决定要不要补打。
	Elapsed time.Duration
	// ContentLength / ContentType / RequestID 上游 header 原样记录，
	// 便于把问题甩回上游时带上可对账的 trace。
	ContentLength string
	ContentType   string
	RequestID     string
}

func (e *EmptyResponse) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "media upstream %s 返回空响应（http=%d，0 字节，耗时 %.1fs",
		e.Tool, e.HTTPStatus, e.Elapsed.Seconds())
	if e.RequestID != "" {
		b.WriteString("，trace=" + e.RequestID)
	}
	b.WriteString("）")
	return b.String()
}

// Unwrap 让 errors.Is(err, ErrEmptyResponse) 成立。
func (e *EmptyResponse) Unwrap() error { return ErrEmptyResponse }

// upstreamTraceID 从响应头里取上游的请求 id（不同网关字段名不一）。
func upstreamTraceID(h http.Header) string {
	for _, k := range []string{"X-Request-Id", "X-Trace-Id", "Trace-Id", "X-Tt-Logid"} {
		if v := strings.TrimSpace(h.Get(k)); v != "" {
			return v
		}
	}
	return ""
}

// bodyHead 截取响应体前缀用于报错，避免把整个 body 塞进日志。
func bodyHead(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	return string(b)
}

// Client 媒体网关客户端。
type Client struct {
	HTTP      *http.Client
	UserAgent string
}

// New 构造客户端。timeout 覆盖生成类工具（服务端可能跑数分钟）。
func New(timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	return &Client{
		HTTP:      &http.Client{Timeout: timeout},
		UserAgent: "MiniMaxAgent",
	}
}

// Error 上游业务错误。
type Error struct {
	// HTTPStatus 传输层状态码；业务错误时为 200。
	HTTPStatus int
	// Code 上游 body 里的业务码（400/401/402/...）。
	Code int
	// Message 上游原话。402 的原文很长但信息量足，原样透给调用方更有用。
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("media upstream: http=%d code=%d %s", e.HTTPStatus, e.Code, e.Message)
}

// IsBilling 是否是计费拦截（不该重试）。
func (e *Error) IsBilling() bool { return e.Code == http.StatusPaymentRequired }

// IsRequest 是否是请求本身的错（不该换号）。
func (e *Error) IsRequest() bool {
	return e.Code == http.StatusBadRequest || e.Code == http.StatusUnprocessableEntity
}

// IsContent 是否是内容/法务拦截（HTTP 451，或业务码 451）。
//
// 这类拒绝与账号健康无关：不该换号重试（同一 prompt 打到哪个号都一样），
// 更不该计入账号失败 —— 否则一条敏感 prompt 就能把整个池打冷。
func (e *Error) IsContent() bool {
	return e.HTTPStatus == http.StatusUnavailableForLegalReasons || e.Code == http.StatusUnavailableForLegalReasons
}

// IsAuth 是否是凭据问题（该刷新/换号）。
func (e *Error) IsAuth() bool {
	return e.HTTPStatus == http.StatusUnauthorized || e.HTTPStatus == http.StatusForbidden ||
		e.Code == http.StatusUnauthorized || e.Code == http.StatusForbidden
}

// IsPoll 是否是"稍后再查"（视频转码/下发准备中）。
//
// 这类错误必须原样传给客户端并保留轮询状态：换号或重新提交都会打乱
// 已经计费的任务。
func (e *Error) IsPoll() bool { return e.Code == http.StatusServiceUnavailable }

// Envelope 所有 mcp 响应的公共外壳。
type Envelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Call 调一个媒体工具，返回原始 JSON（已确认 code==0）。
func (c *Client) Call(ctx context.Context, baseURL, token, tool string, payload any) (json.RawMessage, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal media payload: %w", err)
	}
	url := strings.TrimRight(baseURL, "/") + "/" + tool
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}

	start := time.Now()
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("media request %s: %w", tool, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("read media response %s: %w", tool, err)
	}
	if resp.StatusCode != http.StatusOK {
		return raw, &Error{
			HTTPStatus: resp.StatusCode,
			Code:       resp.StatusCode,
			Message:    truncate(string(raw), 400),
		}
	}

	// 200 + 空 body：先分类，再谈解析。这里曾直接丢给 json.Unmarshal，
	// 结果对外暴露的是 "unexpected end of JSON input" —— 一句 Go 内部错误，
	// 既指不出是上游的问题，也会被误当成网关 bug 去查 JSON 库。
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, &EmptyResponse{
			Tool:          tool,
			HTTPStatus:    resp.StatusCode,
			Elapsed:       time.Since(start),
			ContentLength: resp.Header.Get("Content-Length"),
			ContentType:   resp.Header.Get("Content-Type"),
			RequestID:     upstreamTraceID(resp.Header),
		}
	}

	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		// 带上前缀与 trace：上游改协议时，没有这两样只能靠猜。
		return nil, fmt.Errorf("media response %s 不是合法 JSON（http=%d，%d 字节，trace=%s）: %w；body 前缀=%q",
			tool, resp.StatusCode, len(raw), upstreamTraceID(resp.Header), err, bodyHead(raw, 200))
	}
	if env.Code != 0 {
		// 注意：即使 code != 0 也把 raw 带回去。视频轮询会出现
		// code=503 + status=succeeded（"已就绪但还没准备好下发"），
		// 调用方必须能看到 status 才知道该继续轮询而不是判失败。
		return raw, &Error{HTTPStatus: resp.StatusCode, Code: env.Code, Message: env.Message}
	}
	return raw, nil
}

// StatusOf 把 media.Error 映射成对外 HTTP 状态码。
func StatusOf(err error) int {
	var me *Error
	if errors.As(err, &me) {
		switch {
		case me.IsBilling():
			return http.StatusPaymentRequired
		case me.IsAuth():
			// 上游凭据失效是**网关自己的**故障：回 401 会让客户端以为自己
			// 的 key 错了（重配/换 key 都无救），必须报 502 + upstream_auth。
			// 文本链路（server.upstreamStatus）早就是这个口径，这里对齐。
			return http.StatusBadGateway
		case me.IsRequest():
			return http.StatusBadRequest
		case me.HTTPStatus == http.StatusTooManyRequests:
			return http.StatusTooManyRequests
		}
	}
	return http.StatusBadGateway
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
