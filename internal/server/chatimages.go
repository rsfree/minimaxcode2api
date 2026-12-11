package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/linguo2625469/minimaxcode2api/internal/convert"
)

// 对话链路的图片 URL 预取。
//
// 上游（MiniMax agent 网关）收到 Anthropic image source 里的 url 后会**自己出网拉取**，
// 而它的出网并不稳定：线上实测（2026-12-11 17:11）
//
//	upstream 400: invalid param: fetch url failed:
//	Get "https://upload.wikimedia.org/...": net/http: TLS handshake timeout (2013)
//
// 整个对话直接 400。同一时刻从 ai-prod 下载同一个域名的原图是 200 / 0.6s ——
// 说明问题在上游的出网，不在客户端给的地址。
//
// 所以网关代劳：先把 image URL 下载成 data URI 再交给上游。收益有三：
//   - 上游能否出网不再决定请求成败；
//   - 失败点从"上游 7 秒后回一个 2013"提前到"网关明确说哪张图取不到、为什么"；
//   - SSRF 防护复用 fetchExternal（内网拦截、重定向逐跳复核、大小与超时）。

const (
	// maxChatImageRefRaw 单张参考图上限（原始字节）。
	// 与图片生成一致取 8MiB：base64 后约 10.7MB，仍在上游请求体可接受范围。
	maxChatImageRefRaw = 8 << 20
	// maxChatImagesTotal 一次对话内所有参考图的合计上限。
	// base64 膨胀后约 32MB，已接近 /v1/messages 的 32MB 读限。
	maxChatImagesTotal = 24 << 20
	// chatImageInlineBudget 是"对话开始前"预取图片的总预算。
	// 单张图 fetchTimeout 是 30s，多张串行会把首字延迟拖到分钟级；
	// 正常图片都在 1s 内，超过这个预算的图源不值得等。
	chatImageInlineBudget = 20 * time.Second
)

// inlinedImage 一次图片引用归一的结果。
type inlinedImage struct {
	DataURI string
	Mime    string
	B64     string
	// Changed=false 表示原样透传（data URI / 上游 CDN / 非 http 引用）。
	Changed bool
}

// mediaFetchError 对话链路预取图片失败时的对外错误。
type mediaFetchError struct {
	Status  int
	Code    string
	Param   string
	Message string
}

func (e *mediaFetchError) Error() string { return e.Message }

// inlineImageURL 把对话消息里的图片引用归一成"上游不需要再出网"的形式。
//
//   - data URI：原样（但把 mime/data 解出来，供 Anthropic block 直接复用）
//   - 上游 CDN：原样 —— 它一定取得到，内联只是白搬一次流量
//   - 其它 http(s)：下载 → data URI；失败即 400，指名哪张图、为什么
func (s *Server) inlineImageURL(ctx context.Context, raw, param string, budget *int64) (inlinedImage, *mediaFetchError) {
	src := strings.TrimSpace(raw)
	switch {
	case src == "":
		return inlinedImage{}, nil

	case strings.HasPrefix(src, "data:"):
		mime, b64, ok := splitDataURI(src)
		if !ok {
			return inlinedImage{}, &mediaFetchError{
				Status: http.StatusBadRequest, Code: "invalid_image", Param: param,
				Message: param + " 的 data URI 不合法（需要 data:<mime>;base64,<data>）",
			}
		}
		return inlinedImage{DataURI: src, Mime: mime, B64: b64}, nil

	case isUpstreamCDN(src):
		return inlinedImage{}, nil

	case strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://"):
		body, mime, err := s.fetchExternal(ctx, src, maxChatImageRefRaw)
		if err != nil {
			return inlinedImage{}, &mediaFetchError{
				Status: http.StatusBadRequest, Code: "fetch_failed", Param: param,
				Message: fmt.Sprintf("%s 下载失败: %v；请改用可公开访问的图片地址，或直接传 base64/data URI", param, err),
			}
		}
		// 200 也可能是登录页/错误页。不拦的话，上游会拿一段 HTML 去"看图"，
		// 报出来的又是不可读的下游错误。
		if !strings.HasPrefix(mime, "image/") {
			return inlinedImage{}, &mediaFetchError{
				Status: http.StatusBadRequest, Code: "invalid_image", Param: param,
				Message: fmt.Sprintf("%s 返回的不是图片（Content-Type: %s），请检查 URL", param, mime),
			}
		}
		*budget += int64(len(body))
		if *budget > maxChatImagesTotal {
			return inlinedImage{}, &mediaFetchError{
				Status: http.StatusBadRequest, Code: "invalid_image", Param: param,
				Message: fmt.Sprintf("参考图合计超过 %dMB 上限，请压缩或减少张数", maxChatImagesTotal>>20),
			}
		}
		b64 := base64.StdEncoding.EncodeToString(body)
		return inlinedImage{
			DataURI: "data:" + mime + ";base64," + b64,
			Mime:    mime, B64: b64, Changed: true,
		}, nil

	default:
		return inlinedImage{}, nil
	}
}

// inlineChatImages 改写 OpenAI messages 里的 image_url（就地改 req）。
//
// 兼容两种写法：image_url 是对象 {url} （规范形态），或直接是字符串
// （部分客户端这么写；convert 只认对象，字符串会被降级成纯文本）。
func (s *Server) inlineChatImages(ctx context.Context, req *convert.ChatRequest) *mediaFetchError {
	ctx, cancel := context.WithTimeout(ctx, chatImageInlineBudget)
	defer cancel()
	var budget int64
	for i := range req.Messages {
		m := &req.Messages[i]
		if len(m.Content) == 0 || m.Content[0] != '[' {
			continue
		}
		var parts []map[string]json.RawMessage
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			continue
		}
		changed := false
		for j := range parts {
			var typ string
			_ = json.Unmarshal(parts[j]["type"], &typ)
			if typ != "image_url" {
				continue
			}
			url := imageURLOf(parts[j]["image_url"])
			if url == "" {
				continue
			}
			param := fmt.Sprintf("messages[%d].content[%d].image_url.url", i, j)
			in, ferr := s.inlineImageURL(ctx, url, param, &budget)
			if ferr != nil {
				return ferr
			}
			if !in.Changed {
				continue
			}
			nb, _ := json.Marshal(map[string]string{"url": in.DataURI})
			parts[j]["image_url"] = nb
			changed = true
		}
		if changed {
			if b, err := json.Marshal(parts); err == nil {
				m.Content = b
			}
		}
	}
	return nil
}

// imageURLOf 取出 image_url 字段里的 URL（对象或裸字符串）。
func imageURLOf(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var obj struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.URL != "" {
		return obj.URL
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return ""
}

// inlineAnthropicImages 就地改写 Anthropic messages 里的 image.source（type=url）。
//
// obj 是已解析的请求体（顶层键 → RawMessage），只动 messages 一个键，
// 其余字段（thinking / cache_control / tool_use）保持零损耗。
func (s *Server) inlineAnthropicImages(ctx context.Context, obj map[string]json.RawMessage) *mediaFetchError {
	ctx, cancel := context.WithTimeout(ctx, chatImageInlineBudget)
	defer cancel()
	msgsRaw, ok := obj["messages"]
	if !ok {
		return nil
	}
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(msgsRaw, &msgs); err != nil {
		return nil
	}
	var budget int64
	changed := false
	for i := range msgs {
		cRaw, ok := msgs[i]["content"]
		if !ok || len(cRaw) == 0 || cRaw[0] != '[' {
			continue
		}
		var blocks []map[string]json.RawMessage
		if err := json.Unmarshal(cRaw, &blocks); err != nil {
			continue
		}
		blockChanged := false
		for j := range blocks {
			var typ string
			_ = json.Unmarshal(blocks[j]["type"], &typ)
			if typ != "image" {
				continue
			}
			var src map[string]json.RawMessage
			if err := json.Unmarshal(blocks[j]["source"], &src); err != nil {
				continue
			}
			var srcType string
			_ = json.Unmarshal(src["type"], &srcType)
			if srcType != "url" {
				continue
			}
			var u string
			_ = json.Unmarshal(src["url"], &u)
			if u == "" {
				continue
			}
			param := fmt.Sprintf("messages[%d].content[%d].source.url", i, j)
			in, ferr := s.inlineImageURL(ctx, u, param, &budget)
			if ferr != nil {
				return ferr
			}
			if !in.Changed {
				continue
			}
			nb, _ := json.Marshal(map[string]string{
				"type": "base64", "media_type": in.Mime, "data": in.B64,
			})
			blocks[j]["source"] = nb
			blockChanged = true
		}
		if blockChanged {
			if b, err := json.Marshal(blocks); err == nil {
				msgs[i]["content"] = b
				changed = true
			}
		}
	}
	if changed {
		if b, err := json.Marshal(msgs); err == nil {
			obj["messages"] = b
		}
	}
	return nil
}

// splitDataURI 拆 data:<mime>;base64,<data>。
func splitDataURI(s string) (mime, b64 string, ok bool) {
	if !strings.HasPrefix(s, "data:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(s, "data:")
	semi := strings.Index(rest, ";base64,")
	if semi <= 0 {
		return "", "", false
	}
	mime = rest[:semi]
	b64 = rest[semi+len(";base64,"):]
	if mime == "" || b64 == "" {
		return "", "", false
	}
	return mime, b64, true
}
