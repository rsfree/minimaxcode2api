// Package server HTTP 前门：OpenAI 兼容接口 + Anthropic 直通 + 面板挂载。
//
// 分层：handler 只负责「选号 → 取新鲜 token → 打上游 → 转协议 → 记账」，
// 协议细节都在 convert，账号状态都在 pool，重试只发生在拿到非 200 时
// （流式一旦开始写响应头就不能换号了，这是 HTTP 的硬约束）。
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/linguo2625469/minimaxcode2api/internal/config"
	"github.com/linguo2625469/minimaxcode2api/internal/media"
	"github.com/linguo2625469/minimaxcode2api/internal/modelcat"
	"github.com/linguo2625469/minimaxcode2api/internal/negcache"
	"github.com/linguo2625469/minimaxcode2api/internal/oauth"
	"github.com/linguo2625469/minimaxcode2api/internal/pool"
	"github.com/linguo2625469/minimaxcode2api/internal/quota"
	"github.com/linguo2625469/minimaxcode2api/internal/reqlog"
	"github.com/linguo2625469/minimaxcode2api/internal/store"
	"github.com/linguo2625469/minimaxcode2api/internal/upstream"
	"github.com/linguo2625469/minimaxcode2api/internal/usage"
	"github.com/linguo2625469/minimaxcode2api/internal/videotask"
)

// Version 网关版本。发布流水线会把它写回成与 tag 一致的值（见 release.yml 的 bump 步骤），
// 所以这里必须保持 `const Version = "x.y.z"` 的单一写法，别改成 var 或加构建期注入。
const Version = "0.6.21"

// Server 网关主对象。
type Server struct {
	Cfg   *config.Holder
	Store *store.Store
	Pool  *pool.Pool
	OAuth *oauth.Client
	Up    *upstream.Client
	Usage *usage.Tracker
	Logs  *reqlog.Log
	Start time.Time
	Mux   *http.ServeMux

	// refreshLocks 按账号串行化刷新，避免并发请求同时用同一个 refresh_token
	// 触发轮换，把彼此刷成 invalid_grant。
	refreshLocks sync.Map
	usageDirty   chan struct{}
	// VideoTasks 视频任务快照（id -> model/参数/状态）。上游查询要求传 model，
	// 而协议客户端轮询只带 id，所以必须在提交时记下来；落盘以便重启后仍可查。
	VideoTasks *videotask.Store

	// 自动签到的"这一次跑过了"标记（分钟级去重，见 signin_sched.go）。
	signinMu     sync.Mutex
	signinRunKey string
	// ImgNeg 图片审核拒绝的负缓存：同一内容在 cache.negative_ttl 内直接回 451，
	// 不再打上游（省槽位与积分）。
	ImgNeg *negcache.Cache

	// Quota 读账号的图片免费额度（/minimax-cloud 前缀，与 /mavis 不同根路径）。
	Quota      *quota.Client
	quotaMu    sync.Mutex
	quotaCache map[string]quotaEntry
	// 套餐 / 积分 / 窗口：另一组池子，独立缓存（见 quota.go 的 PlanForAccount）。
	planMu    sync.Mutex
	planCache map[string]planEntry
	// 额度窗口同步：失败时异步查一次 remains_percent，把重置时间写进账号池。
	// 按账号去重 + 15s 限频，避免 429/402 风暴把额度接口打成筛子。
	quotaSyncMu   sync.Mutex
	quotaSyncBusy map[string]bool
	quotaSyncAt   map[string]time.Time

	// catalogMu 串行化模型目录同步：后台定时循环与面板手动刷新共用。
	catalogMu sync.Mutex

	// 面板「音色」页的列表缓存：上游 get_voice_list 有 327 条，没必要每次刷新都打。
	voiceMu      sync.Mutex
	voiceCache   []media.Voice
	voiceCacheAt time.Time

	// fetchAllowPrivate 关掉对外出站下载的 SSRF 内网拦截。
	// 只给测试用（httptest 起在 127.0.0.1），生产永远为零值。
	fetchAllowPrivate bool
}

// New 组装服务。
func New(
	cfg *config.Holder,
	st *store.Store,
	pl *pool.Pool,
	oc *oauth.Client,
	up *upstream.Client,
	tr *usage.Tracker,
	lg *reqlog.Log,
) *Server {
	s := &Server{
		Cfg:        cfg,
		Store:      st,
		Pool:       pl,
		OAuth:      oc,
		Up:         up,
		Usage:      tr,
		Logs:       lg,
		Start:      time.Now(),
		Mux:        http.NewServeMux(),
		usageDirty: make(chan struct{}, 1),
		Quota:      quota.New(nil),
		ImgNeg: negcache.New(func() (time.Duration, int) {
			c := cfg.Load().Cache
			return c.NegativeTTL.Std(), c.NegativeMax
		}),
		quotaCache: map[string]quotaEntry{},
		planCache:  map[string]planEntry{},
	}
	// 视频任务快照落盘；打不开就退化成内存库（视频不是关键路径，不该阻塞启动）。
	videoPath := filepath.Join(cfg.Load().DataDir, "videotasks.json")
	if vs, err := videotask.Open(videoPath); err == nil {
		s.VideoTasks = vs
	} else {
		log.Printf("视频任务库打开失败（降级为内存）: %v", err)
		s.VideoTasks = videotask.NewMemory()
	}
	s.routes()
	go s.usageFlusher()
	s.startSigninScheduler()
	return s
}

func (s *Server) routes() {
	s.Mux.HandleFunc("POST /v1/chat/completions", s.auth(s.handleChatCompletions))
	s.Mux.HandleFunc("POST /v1/messages", s.auth(s.handleMessages))
	s.Mux.HandleFunc("POST /v1/messages/count_tokens", s.auth(s.handleCountTokens))
	s.Mux.HandleFunc("GET /v1/models", s.auth(s.handleModels))
	// 媒体接口：上游是 /mavis/api/v1/mcp/*，鉴权与文本一致。
	s.Mux.HandleFunc("POST /v1/images/generations", s.auth(s.handleImages))
	// 图像工具：抠图 / 2× 超分 / 以图搜图。上游是三个独立的 mcp 工具，
	// 归到 /v1/images 下比平铺到 /v1 根上更容易让人找到。
	s.Mux.HandleFunc("POST /v1/images/remove-background", s.auth(s.handleRemoveBackground))
	s.Mux.HandleFunc("POST /v1/images/upscale", s.auth(s.handleUpscale))
	s.Mux.HandleFunc("POST /v1/images/reverse-search", s.auth(s.handleReverseImageSearch))
	s.Mux.HandleFunc("POST /v1/images/describe", s.auth(s.handleDescribeImages))
	// 理解类：视频 / 音频问答（图片的在上面 /v1/images/describe）。
	s.Mux.HandleFunc("POST /v1/videos/understand", s.auth(s.handleVideosUnderstand))
	s.Mux.HandleFunc("POST /v1/audio/understand", s.auth(s.handleAudioUnderstand))
	// 视频走「异步视频生成协议」的 canonical 路径。同时挂 /v1 与 /api/v3：
	// 前者是本网关的惯例，后者让 Ark SDK 只需改 base_url 就能直接用。
	for _, prefix := range []string{"/v1", "/api/v3"} {
		base := prefix + "/contents/generations/tasks"
		s.Mux.HandleFunc("POST "+base, s.auth(s.createVideoTask))
		s.Mux.HandleFunc("GET "+base, s.auth(s.listVideoTasks))
		s.Mux.HandleFunc("GET "+base+"/{id}", s.auth(s.getVideoTask))
		s.Mux.HandleFunc("DELETE "+base+"/{id}", s.auth(s.deleteVideoTask))
	}
	// 同步视频：与异步任务同一套 canonical 请求体，但没有 task_id，
	// 一次调用直达 output_url（上游自带轮询）。
	s.Mux.HandleFunc("POST /v1/contents/generations", s.auth(s.syncVideoGeneration))
	s.Mux.HandleFunc("GET /v1/voices", s.auth(s.handleVoices))
	// 语音能力声明（本部署实际接受的取值面；docs/audio-capabilities.md 的机器可读版）。
	s.Mux.HandleFunc("GET /v1/audio/capabilities", s.auth(s.handleAudioCapabilities))
	s.Mux.HandleFunc("POST /v1/audio/speech", s.auth(s.handleSpeech))
	s.Mux.HandleFunc("POST /v1/audio/transcriptions", s.auth(s.handleTranscriptions))
	s.Mux.HandleFunc("POST /v1/audio/music", s.auth(s.handleMusic))
	s.Mux.HandleFunc("GET /v1/models/{id}", s.auth(s.handleModel))
	s.Mux.HandleFunc("GET /healthz", s.handleHealth)
	s.Mux.HandleFunc("GET /status", s.auth(s.handleStatus))
	s.Mux.HandleFunc("POST /signin", s.auth(s.handleSignin))
	s.Mux.HandleFunc("OPTIONS /", s.handleOptions)
	// 兜底：没有匹配到任何路由时自己回 JSON 404。
	// 不注册它的话，Go 的 ServeMux 会因为 "OPTIONS /" 是唯一能匹配的 pattern
	// 而回纯文本 405，客户端会以为"路径存在但方法错了"，实际是路径根本不存在。
	s.Mux.HandleFunc("/", s.handleNotFound)
}

// Handler 返回带通用中间件的入口。
func (s *Server) Handler() http.Handler {
	return s.recoverer(s.cors(s.Mux))
}

// ---------- 中间件 ----------

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				log.Printf("[panic] %s %s: %v", r.Method, r.URL.Path, v)
				writeOpenAIError(w, http.StatusInternalServerError, "internal_error", fmt.Sprintf("%v", v))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, x-api-key, anthropic-version, anthropic-beta")
		h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		h.Set("Access-Control-Max-Age", "86400")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleOptions(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

// handleNotFound 是未匹配路由的兜底，回 JSON 而不是 Go 的纯文本。
func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeOpenAIError(w, http.StatusNotFound, "unknown_route",
		"没有这个接口："+r.Method+" "+r.URL.Path+"（见 GET /v1/models 与 README 的路由清单）")
}

// auth 校验对外 API Key（Bearer 或 x-api-key 均可，方便各种 SDK 直连）。
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := s.Cfg.Load().APIKey
		if key == "" {
			next(w, r)
			return
		}
		got := bearerToken(r)
		if got == "" {
			got = strings.TrimSpace(r.Header.Get("x-api-key"))
		}
		if !constantEq(got, key) {
			writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "无效的 API Key")
			return
		}
		next(w, r)
	}
}

func bearerToken(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if h == "" {
		return ""
	}
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func constantEq(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := 0; i < len(a); i++ {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}

// ---------- 基础端点 ----------

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"service": "minimaxcode2api",
		"version": Version,
		"uptime":  int64(time.Since(s.Start).Seconds()),
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	accounts := s.Store.List()
	enabled := 0
	for _, a := range accounts {
		if !a.Disabled {
			enabled++
		}
	}
	snap := s.Pool.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"service":  "minimaxcode2api",
		"version":  Version,
		"uptime":   int64(time.Since(s.Start).Seconds()),
		"accounts": len(accounts),
		"enabled":  enabled,
		"today":    s.Usage.Today(),
		"all_time": s.Usage.AllTime(),
		"pool":     snap,
	})
}

// resolveModel 把别名解析成上游真实模型名。
//
// 三处来源的优先级：配置别名（运维显式指定）> 内置清单（含图片/视频的 id 与别名）
// > models.expose 里用户自加的模型（只做大小写归一）。内置清单必须在这里也能命中，
// 否则 /v1/models 里列出的 id 拿回来反而解析不了。
func (s *Server) resolveModel(name string) string {
	cfg := s.Cfg.Load()
	name = strings.TrimSpace(name)
	if name == "" {
		return cfg.Defaults.Model
	}
	// 配置里的别名值可能是历史写法（MiniMax-M3），统一归一到清单的对外 ID。
	canon := func(v string) string {
		if info, ok := modelcat.Lookup(v); ok {
			return info.ID
		}
		return v
	}
	if v, ok := cfg.Models.Aliases[name]; ok {
		return canon(v)
	}
	// 大小写不敏感再试一次（客户端经常把模型名转小写）。
	for k, v := range cfg.Models.Aliases {
		if strings.EqualFold(k, name) {
			return canon(v)
		}
	}
	if info, ok := modelcat.Lookup(name); ok {
		return info.ID
	}
	for _, m := range cfg.Models.Expose {
		if strings.EqualFold(m, name) {
			return canon(m)
		}
	}
	return name
}

// upstreamName 把对外 ID 映射成上游型号名。
//
// 对外 ID 全小写（客户端友好，见 0.6.13），上游目录里是 MiniMax-M4 这种官方写法。
// 两者分开存，避免把"上游大小写不敏感"这种未承诺的行为当成协议的一部分。
func (s *Server) upstreamName(external string) string {
	if info, ok := modelcat.ByID(external); ok && info.Upstream != "" {
		return info.Upstream
	}
	return external
}

// kindOf 返回模型类别。清单外的模型（运维在 models.expose 里自加的）按 chat 处理 ——
// 这是历史语义：expose 一直是"往对话清单里加模型"的开关。
func (s *Server) kindOf(model string) string {
	if kind, ok := modelcat.KindOf(model); ok {
		return kind
	}
	return modelcat.Chat
}

// endpointFor 给出某类模型的正确入口，用于错路由时指路。
func endpointFor(kind string) string {
	switch kind {
	case modelcat.Image:
		return "POST /v1/images/generations"
	case modelcat.Video:
		return "POST /v1/contents/generations/tasks"
	default:
		return "POST /v1/chat/completions"
	}
}

// misrouteMessage 是「模型发错端点」的统一话术。
//
// 为什么值得单独一句话：/v1/models 现在同时列对话/图片/视频，客户端把一个视频
// 模型发给 /v1/chat/completions 是配置问题的常见形态；上游只会回"参数不合法"，
// 而真正的答案是"换入口"。错路由一律 400 而不是透传上游。
func misrouteMessage(model, kind string) string {
	label := "对话"
	switch kind {
	case modelcat.Image:
		label = "图片"
	case modelcat.Video:
		label = "视频"
	}
	return "模型 " + model + " 是" + label + "模型，请改用 " + endpointFor(kind)
}

func (s *Server) isHidden(model string) bool {
	for _, h := range s.Cfg.Load().Models.Hidden {
		if h == model {
			return true
		}
	}
	return false
}

type modelObject struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
	// Type 是能力类别（chat / image / video）：客户端据此决定发往哪个端点。
	// 不带它的时候，客户端只能假设"全都是对话模型"，图片/视频模型就被发错入口。
	Type string `json:"type"`
	// 以下为对话模型的扩展字段，媒体模型不带。
	ContextWindow int      `json:"context_window,omitempty"`
	MaxOutput     int      `json:"max_output,omitempty"`
	Reasoning     bool     `json:"reasoning,omitempty"`
	Aliases       []string `json:"aliases,omitempty"`
}

// modelList 组装对外清单：运维自加的 expose（默认按 chat）+ 内置清单（含图片/视频）。
//
// 顺序上 expose 在前：运维把这些模型写进配置，往往就是希望它们排在选择器前面。
func (s *Server) modelList() []modelObject {
	cfg := s.Cfg.Load()
	seen := map[string]bool{}
	var out []modelObject

	add := func(id string, info modelcat.Info, known bool) {
		if id == "" || seen[id] || s.isHidden(id) {
			return
		}
		seen[id] = true
		m := modelObject{ID: id, Object: "model", Created: 1735689600, OwnedBy: "minimax",
			Type: modelcat.Chat}
		if known {
			m.Type = info.Kind
			m.Aliases = info.Aliases
			if info.Kind == modelcat.Chat {
				m.ContextWindow = info.ContextWindow
				m.MaxOutput = info.MaxOutput
				m.Reasoning = true
			}
		}
		out = append(out, m)
	}

	for _, id := range cfg.Models.Expose {
		info, known := modelcat.Lookup(id)
		if known {
			// expose 里写了别名（如 M3）时列 id，否则清单里会出现
			// 一个"看起来是模型、实际只是别名"的条目。
			id = info.ID
		}
		add(id, info, known)
	}
	for _, info := range modelcat.All() {
		add(info.ID, info, true)
	}
	return out
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	list := s.modelList()
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": list})
}

func (s *Server) handleModel(w http.ResponseWriter, r *http.Request) {
	// 别名也要能查：/v1/models/M3 与 /v1/models/MiniMax-M3 必须等价，
	// 否则客户端拿 /v1/models 里的 id 之外的名字探测就会 404。
	id := s.resolveModel(r.PathValue("id"))
	for _, m := range s.modelList() {
		if m.ID == id {
			writeJSON(w, http.StatusOK, m)
			return
		}
	}
	writeOpenAIError(w, http.StatusNotFound, "model_not_found", "模型不存在: "+id)
}

// handleCountTokens 本地粗估：真正的 count_tokens 上游不提供（405），
// 用字符数/2.2 近似——够客户端做上下文裁剪，不承诺精确。
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	var body struct {
		System   json.RawMessage   `json:"system"`
		Messages []json.RawMessage `json:"messages"`
		Tools    []json.RawMessage `json:"tools"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	var chars int
	for _, raw := range append([][]byte{body.System}, toRawSlice(body.Messages)...) {
		chars += len(raw)
	}
	for _, raw := range body.Tools {
		chars += len(raw)
	}
	// JSON 结构本身占字符，按经验折半再除 2.2。
	est := int(float64(chars/2) / 2.2)
	if est < 1 {
		est = 1
	}
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": est})
}

func toRawSlice(in []json.RawMessage) [][]byte {
	out := make([][]byte, 0, len(in))
	for _, v := range in {
		out = append(out, v)
	}
	return out
}

// ---------- 响应工具 ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// writeOpenAIError 输出 OpenAI 形态错误。
func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errorType(status),
			// param 是 OpenAI 错误对象的固定成员，缺失会让严格的 SDK 反序列化报警。
			// 网关层拿不到字段级的形参名，固定 null 比编一个更诚实。
			"param": nil,
			"code":  code,
		},
	})
}

// writeFourKeyError 输出协议的四键错误信封（message / type / param / code）。
//
// 图像与视频原本各写一份几乎相同的实现，只差 type 的兜底规则 —— 这种重复
// 已经让 param 写歪过一次，所以统一到这里，兜底规则仍由调用方给。
func writeFourKeyError(w http.ResponseWriter, status int, typ, param, code, msg string) {
	if status == 0 {
		status = http.StatusBadRequest
	}
	if typ == "" {
		typ = errorType(status)
	}
	var p any
	if param != "" {
		p = param
	}
	var c any
	if code != "" {
		c = code
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    typ,
			"param":   p,
			"code":    c,
		},
	})
}

// writeAnthropicError 输出 Anthropic 形态错误（/v1/messages 直通使用）。
func writeAnthropicError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": code, "message": msg},
	})
}

func errorType(status int) string {
	switch {
	case status == 400:
		return "invalid_request_error"
	case status == 401:
		return "authentication_error"
	case status == 403:
		return "permission_error"
	case status == 404:
		return "not_found_error"
	case status == 429:
		return "rate_limit_error"
	case status == http.StatusPaymentRequired:
		// 额度触顶：请求本身没写错，重试也不会好 —— 归 api_error 而不是
		// invalid_request_error，否则客户端会去翻自己的参数。
		return "api_error"
	case status >= 500:
		return "api_error"
	default:
		return "invalid_request_error"
	}
}

// upstreamStatus 把上游错误映射成对下游更语义化的状态码。
func upstreamStatus(err error) (int, string) {
	var apiErr *upstream.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.AuthError():
			// 下游的 sk-mmx 已经过了鉴权，失效的是**网关自己的**上游账号。
			// 回 401 会让客户端以为自己 key 错了（重配、换 key 都无救），
			// 这是典型的网关侧故障 —— 502 + upstream_auth 才排得动障。
			return http.StatusBadGateway, "upstream_auth"
		case apiErr.Status == http.StatusTooManyRequests:
			return http.StatusTooManyRequests, "upstream_rate_limited"
		case apiErr.Status == http.StatusPaymentRequired:
			// 额度/余额拒绝：与图片/视频/音频同口径，别让运维把它看成"请求写错了"。
			return http.StatusPaymentRequired, "insufficient_quota"
		case apiErr.Status == http.StatusUnavailableForLegalReasons:
			// 内容/法务拦截：给客户端一个明确信号（改内容，不是改 key）。
			return http.StatusUnavailableForLegalReasons, "content_filter"
		case apiErr.Status >= 400 && apiErr.Status < 500:
			// 上游认为请求非法，原样透出状态更利于客户端修正。
			return apiErr.Status, "upstream_bad_request"
		default:
			return http.StatusBadGateway, "upstream_error"
		}
	}
	if errors.Is(err, pool.ErrAllBilling) {
		// 所有账号都拒绝过这个模型（无权限/无额度）：重试没有意义，
		// 如实回 402，别让客户端按 429 节奏反复退避。
		return http.StatusPaymentRequired, "insufficient_quota"
	}
	if errors.Is(err, pool.ErrNoAccount) {
		return http.StatusServiceUnavailable, "no_account"
	}
	if errors.Is(err, pool.ErrAllBusy) {
		return http.StatusTooManyRequests, "all_accounts_busy"
	}
	if errors.Is(err, errNoRefreshToken) {
		return http.StatusUnauthorized, "token_expired"
	}
	return http.StatusBadGateway, "upstream_error"
}

// usageFlusher 每 5 秒把用量落盘一次，避免每条请求都写文件。
func (s *Server) usageFlusher() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for range t.C {
		select {
		case <-s.usageDirty:
			if err := s.Usage.Save(); err != nil {
				log.Printf("[usage] save: %v", err)
			}
			if err := s.Store.Save(); err != nil {
				log.Printf("[accounts] save: %v", err)
			}
		default:
		}
	}
}

func (s *Server) markUsageDirty() {
	select {
	case s.usageDirty <- struct{}{}:
	default:
	}
}
