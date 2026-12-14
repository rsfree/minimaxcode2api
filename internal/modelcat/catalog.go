// Package modelcat 是「对外模型清单」的唯一真源。
//
// 为什么要类别（Kind）而不是一张纯字符串清单：
// /v1/models 是客户端的**能力发现面**。只列对话模型，图片/视频模型在客户端选择器里
// 根本不存在；而把它们无差别塞进同一个列表，客户端又会把视频模型发给
// /v1/chat/completions —— 上游只会回一句难懂的参数错误。类别就是"这个 id 该发到
// 哪个端点"的答案，服务端据此在错路由时直接 400 指路。
//
// 对话模型清单**运行时从上游目录同步**（见 upstream.go / server.catalog_sync）：
// 上游新增一个模型，网关不该等一次发版才能被客户端发现。本文件里的 builtin
// 只是"上游不可达时的快照"，不是最终事实。
//
// 纪律：清单里只放**本网关真的受理**的模型。
//   - 视频两个 id 由 videoproto.ResolveModel 实际受理，catalog_test 钉住两边一致；
//   - 图片上游 image_synthesize **没有 model 参数**（见 README），所以
//     minimax-image 是"能力标签"而不是上游型号：列它是为了让客户端能把图片能力
//     配成一个可选的 model id，请求里带不带它都走同一条上游链路。
package modelcat

import (
	"reflect"
	"strings"
	"sync"
	"time"
)

// 类别取值。与端点一一对应，不要新增"混合"类别。
const (
	Chat  = "chat"  // POST /v1/chat/completions、/v1/messages
	Image = "image" // POST /v1/images/generations
	Video = "video" // POST /v1/contents/generations/tasks
)

// 清单来源。面板据此告诉运维"现在看到的是上游目录还是内置快照"。
const (
	SourceBuiltin  = "builtin"
	SourceUpstream = "upstream"
)

// Info 描述一个对外模型。
type Info struct {
	ID string
	// Upstream 是请求上游时使用的型号名，大小写照上游目录原样。
	// 空表示与 ID 相同；内置条目显式写出官方名，避免"小写能通"这种
	// 上游未承诺的隐式行为成为协议的一部分。
	Upstream string
	// Kind 决定客户端该发到哪个端点。
	Kind string
	// Aliases 是同一模型的其他写法（大小写不敏感）。别名只做解析，不出现在列表里。
	Aliases []string
	// 以下三项只对 Chat 有意义；媒体模型为 0 / 空。
	ContextWindow int
	MaxOutput     int
	// Thinking: forced_adaptive（只能自适应，禁不掉）| switchable（可关可开）
	Thinking string
}

// 顺序即上游不可达时 /v1/models 的输出顺序：对话在前，媒体在后。
// 上游目录可用时，对话部分按上游 model_order 重排。
var builtin = []Info{
	{
		// 2026-12 上游新增；400K 上下文、思考强制开启（上游 thinking_config.mode=forced_on）。
		ID: "minimax-m4", Upstream: "MiniMax-M4", Kind: Chat,
		Aliases:       []string{"MiniMax-M4", "M4", "m4"},
		ContextWindow: 400000, MaxOutput: 128000, Thinking: "forced_adaptive",
	},
	{
		// 2026-12-13 M Plan 全档位上线（上游自部署的 DeepSeek-V4.1-Flash，
		// 目录型号名 DeepSeek-Flash）。400K 上下文、思考强制开启（forced_on）。
		// 上游 whitelist 没有它，但 models / model_order 都有 —— 以目录为准。
		ID: "deepseek-flash", Upstream: "DeepSeek-Flash", Kind: Chat,
		Aliases:       []string{"DeepSeek-Flash", "DeepSeek"},
		ContextWindow: 400000, MaxOutput: 128000, Thinking: "forced_adaptive",
	},
	{
		ID: "minimax-m3.1-flash", Upstream: "MiniMax-M3.1-Flash", Kind: Chat,
		Aliases:       []string{"M3.1-Flash", "m3.1-flash", "MiniMax-M3.1"},
		ContextWindow: 512000, MaxOutput: 128000, Thinking: "forced_adaptive",
	},
	{
		ID: "minimax-m3", Upstream: "MiniMax-M3", Kind: Chat,
		Aliases:       []string{"M3", "minimax-m3"},
		ContextWindow: 512000, MaxOutput: 128000, Thinking: "switchable",
	},
	{
		// 能力标签，不是上游型号（上游无 model 参数）。别名覆盖三种常见写法：
		// 客户端 UI 的「H3 Image」、官方图片模型名、以及最朴素的 image。
		ID: "minimax-image", Kind: Image,
		Aliases: []string{"image", "h3-image", "image-01"},
	},
	{
		ID: "minimax-h3", Kind: Video,
		Aliases: []string{"h3", "minimax-h3"},
	},
	{
		// 与 H3 是两个不同的上游型号（不是同一模型的档位）：Max 是快出片变体，
		// 只支持 480P/768P、只能文生 + 首尾帧，duration 5-15。别名必须与 H3
		// 彻底分开 —— 早先把 h3-max 挂在 H3 上，等于把"要快"的请求静默换成"要质量"。
		ID: "minimax-h3-max", Kind: Video,
		Aliases: []string{"h3-max", "minimax-h3-max-fast"},
	},
	{
		ID: "minimax-hailuo-2.3", Kind: Video,
		Aliases: []string{"h2.3", "hailuo", "hailuo-2.3", "minimax-hailuo-23"},
	},
}

// 运行时清单：builtin 是初始值，ReplaceUpstream 用上游目录替换其中的对话部分。
var (
	mu        sync.RWMutex
	active    = cloneInfos(builtin)
	src       = SourceBuiltin
	updatedAt time.Time
)

// All 返回当前清单的副本（调用方可随意改）。
func All() []Info {
	mu.RLock()
	defer mu.RUnlock()
	return cloneInfos(active)
}

// Snapshot 返回当前清单与来源/最近同步时间，供面板展示。
func Snapshot() (models []Info, source string, at time.Time) {
	mu.RLock()
	defer mu.RUnlock()
	return cloneInfos(active), src, updatedAt
}

// ByID 精确匹配 id（大小写不敏感）——用于配置里写死的 id 归一。
func ByID(id string) (Info, bool) {
	mu.RLock()
	defer mu.RUnlock()
	return byID(id)
}

func byID(id string) (Info, bool) {
	for _, m := range active {
		if strings.EqualFold(m.ID, id) {
			return m, true
		}
	}
	return Info{}, false
}

// Lookup 按 id 或别名解析（大小写不敏感）。
//
// 必须比 ByID 宽：客户端拿到 /v1/models 的 id 之外的写法（h3、M3）来探测时，
// 只有别名也认，才不会 404 或被当成"未知模型"放行到上游。
func Lookup(name string) (Info, bool) {
	mu.RLock()
	defer mu.RUnlock()
	return lookup(name)
}

func lookup(name string) (Info, bool) {
	s := strings.TrimSpace(name)
	if s == "" {
		return Info{}, false
	}
	if m, ok := byID(s); ok {
		return m, true
	}
	for _, m := range active {
		for _, a := range m.Aliases {
			if strings.EqualFold(a, s) {
				return m, true
			}
		}
	}
	return Info{}, false
}

// KindOf 返回模型类别；不在清单里的返回 false（调用方按自己的默认处置）。
func KindOf(name string) (string, bool) {
	if m, ok := Lookup(name); ok {
		return m.Kind, true
	}
	return "", false
}

// ReplaceUpstream 用上游目录替换对话模型清单。
//
// 合并规则：
//   - 对话模型以上游为准：上游删掉的模型这里也删掉（不要列一个已下线的名字）；
//   - 命中内置条目时沿用其稳定 ID 与别名（客户端可能已经写死了 minimax-m3）；
//   - 图片/视频是网关自己的能力标签，上游目录没有，原样保留在尾部；
//   - 空输入视为无效响应，保留现有清单（同步失败不该清空能力面）。
//
// 返回清单条目数与"内容是否变化"。
func ReplaceUpstream(remote []Info) (int, bool) {
	if len(remote) == 0 {
		return 0, false
	}
	merged := merge(builtin, remote)
	if len(merged) == 0 {
		return 0, false
	}

	mu.Lock()
	defer mu.Unlock()
	changed := !reflect.DeepEqual(active, merged)
	if changed {
		active = merged
	}
	// 即使内容没变，也刷新来源与时间：这表示上游刚确认过一次。
	src = SourceUpstream
	updatedAt = time.Now()
	return len(active), changed
}

// merge 把上游对话目录与内置媒体条目合成一份清单。
func merge(base, remote []Info) []Info {
	var out []Info
	seen := map[string]bool{}
	for _, r := range remote {
		r.ID = strings.TrimSpace(r.ID)
		if r.ID == "" || r.Kind != Chat {
			continue
		}
		if b, ok := findBuiltin(base, r); ok {
			r.ID = b.ID
			r.Aliases = mergeAliases(b.Aliases, r.Aliases)
			if r.ContextWindow <= 0 {
				r.ContextWindow = b.ContextWindow
			}
			if r.MaxOutput <= 0 {
				r.MaxOutput = b.MaxOutput
			}
			if r.Thinking == "" {
				r.Thinking = b.Thinking
			}
		}
		if r.Thinking == "" {
			// 上游没给思考模式时按最保守处理：不发 thinking，让上游用默认值。
			r.Thinking = "forced_adaptive"
		}
		key := strings.ToLower(r.ID)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil
	}
	for _, b := range base {
		if b.Kind == Chat {
			continue
		}
		key := strings.ToLower(b.ID)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, b)
	}
	return out
}

// findBuiltin 按 id / 上游名 / 别名找内置对话条目（大小写不敏感）。
func findBuiltin(base []Info, r Info) (Info, bool) {
	for _, b := range base {
		if b.Kind != Chat {
			continue
		}
		if strings.EqualFold(b.ID, r.ID) ||
			(r.Upstream != "" && strings.EqualFold(b.Upstream, r.Upstream)) {
			return b, true
		}
	}
	for _, b := range base {
		if b.Kind != Chat {
			continue
		}
		for _, a := range b.Aliases {
			if strings.EqualFold(a, r.ID) ||
				(r.Upstream != "" && strings.EqualFold(a, r.Upstream)) {
				return b, true
			}
		}
	}
	return Info{}, false
}

// mergeAliases 保留原有顺序做大小写不敏感去重。
func mergeAliases(base, extra []string) []string {
	out := make([]string, 0, len(base)+len(extra))
	seen := map[string]bool{}
	for _, list := range [][]string{base, extra} {
		for _, a := range list {
			a = strings.TrimSpace(a)
			if a == "" || seen[strings.ToLower(a)] {
				continue
			}
			seen[strings.ToLower(a)] = true
			out = append(out, a)
		}
	}
	return out
}

func cloneInfos(in []Info) []Info {
	out := make([]Info, len(in))
	for i, m := range in {
		m.Aliases = append([]string(nil), m.Aliases...)
		out[i] = m
	}
	return out
}

// resetForTest 把运行时清单恢复成内置快照，避免用例互相污染。
func resetForTest() {
	mu.Lock()
	defer mu.Unlock()
	active = cloneInfos(builtin)
	src = SourceBuiltin
	updatedAt = time.Time{}
}
