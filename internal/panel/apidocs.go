package panel

// 对外 API 的说明文档。这里是唯一事实源：面板「接口文档」直接渲染本文件，
// 新增/修改路由时必须同步更新（apidocs_test.go 会比对 mux 里的路由清单）。
//
// 只列对外 API；/panel/api/* 是管理台内部接口，不在这里出现。

type apiParam struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
	Desc     string `json:"desc"`
}

type apiEndpoint struct {
	ID      string     `json:"id"`
	Group   string     `json:"group"`
	Method  string     `json:"method"`
	Path    string     `json:"path"`
	Summary string     `json:"summary"`
	Auth    bool       `json:"auth"`
	Params  []apiParam `json:"params,omitempty"`
	Body    string     `json:"body,omitempty"`
	Resp    string     `json:"resp,omitempty"`
	Notes   []string   `json:"notes,omitempty"`
}

func req(name, typ, desc string) apiParam {
	return apiParam{Name: name, Type: typ, Required: true, Desc: desc}
}

func opt(name, typ, desc string) apiParam {
	return apiParam{Name: name, Type: typ, Desc: desc}
}

var apiDocs = []apiEndpoint{
	// ---------- 对话与模型 ----------
	{
		ID: "chat", Group: "对话与模型", Method: "POST", Path: "/v1/chat/completions", Auth: true,
		Summary: "OpenAI Chat Completions（内部转 Anthropic Messages）",
		Params: []apiParam{
			req("model", "string", "模型 id 或别名，见 GET /v1/models"),
			req("messages", "array", "OpenAI messages；支持 text / image_url / tool_calls / tool 角色"),
			opt("stream", "bool", "true 时返回 SSE"),
			opt("max_tokens / max_completion_tokens", "int", "输出上限；两者取其一"),
			opt("temperature / top_p", "number", "采样参数"),
			opt("stop", "string | string[]", "停止词"),
			opt("tools / tool_choice", "array / object", "OpenAI 工具协议，内部转 tool_use"),
			opt("stream_options.include_usage", "bool", "流式末尾附带 usage"),
			opt("reasoning_effort", "string", "none|minimal|low|medium|high|xhigh|max"),
			opt("parallel_tool_calls / user / n", "—", "按 OpenAI 语义接收"),
		},
		Body: `{"model":"minimax-m3.1-flash","messages":[{"role":"user","content":"你好"}],"stream":false}`,
		Resp: `{"choices":[{"message":{"role":"assistant","content":"你好"},"finish_reason":"stop"}],"usage":{...}}`,
		Notes: []string{
			"minimax-m3.1-flash 是 forced adaptive thinking，不能关；M3 可切换。",
			"连续 tool 消息会合并进同一条 user 消息，符合上游严格交替要求。",
		},
	},
	{
		ID: "messages", Group: "对话与模型", Method: "POST", Path: "/v1/messages", Auth: true,
		Summary: "Anthropic Messages 直通（不转换）",
		Params: []apiParam{
			req("model", "string", "模型 id"),
			req("max_tokens", "int", "输出上限"),
			req("messages", "array", "Anthropic messages（content blocks）"),
			opt("system", "string | array", "系统提示"),
			opt("tools / tool_choice", "array / object", "Anthropic 工具协议"),
			opt("stream", "bool", "SSE 流式"),
			opt("thinking", "object", "type + budget_tokens"),
			opt("temperature / top_p / stop_sequences / metadata", "—", "按 Anthropic 语义"),
		},
		Body: `{"model":"minimax-m3.1-flash","max_tokens":256,"messages":[{"role":"user","content":"你好"}]}`,
		Resp: `{"id":"msg_...","type":"message","content":[{"type":"text","text":"你好"}]}`,
	},
	{
		ID: "count_tokens", Group: "对话与模型", Method: "POST", Path: "/v1/messages/count_tokens", Auth: true,
		Summary: "粗估输入 token（本地字符数/2.2，不精确）",
		Params: []apiParam{
			opt("system", "any", "系统提示"),
			opt("messages", "array", "消息"),
			opt("tools", "array", "工具定义"),
		},
		Body: `{"messages":[{"role":"user","content":"你好"}]}`,
		Resp: `{"input_tokens":2}`,
	},
	{
		ID: "models", Group: "对话与模型", Method: "GET", Path: "/v1/models", Auth: true,
		Summary: "模型清单（含 type：chat / image / video 与别名）",
		Resp:    `{"object":"list","data":[{"id":"minimax-m3.1-flash","type":"chat","aliases":["M3.1-Flash"],...}]}`,
	},
	{
		ID: "model", Group: "对话与模型", Method: "GET", Path: "/v1/models/{id}", Auth: true,
		Summary: "单个模型详情；别名也可查",
		Params:  []apiParam{req("id", "path", "模型 id 或别名，如 M3 / h3 / image")},
	},

	// ---------- 图片 ----------
	{
		ID: "images", Group: "图片", Method: "POST", Path: "/v1/images/generations", Auth: true,
		Summary: "图片生成 / 图生图（OpenAI 图像协议 + MiniMax 档位）",
		Params: []apiParam{
			opt("prompt", "string", "无图时必填；有图时可省"),
			opt("image", "string | string[]", "参考图：URL / data URI / 裸 base64"),
			opt("mask", "string", "有值时必须同时有 image"),
			opt("n", "int", "张数，非法值回落 1（上限受上游槽位限制）"),
			opt("size", "string", "如 1024x1024 / 1792x1024，按长边吸附到 1K/2K/4K"),
			opt("quality", "string", "standard / hd → 1K / 2K"),
			opt("response_format", "string", "url（默认）/ b64_json"),
			opt("model", "string", "能力标签，可省略"),
			opt("aspect_ratio", "string", "MiniMax 原生比例：21:9/16:9/3:2/4:3/5:4/1:1/4:5/3:4/2:3/9:16/auto"),
			opt("resolution", "string", "1K / 2K / 4K / auto"),
			opt("style / user", "string", "按 OpenAI 语义接收"),
		},
		Body: `{"prompt":"一只橘猫","n":1,"size":"1024x1024","response_format":"url"}`,
		Resp: `{"created":1735689600,"data":[{"url":"https://..."}]}`,
		Notes: []string{
			"比例/档位会先吸附成上游合法值，吸附结果放在 warnings。",
			"参考图单张上限 8MiB（网关下载后内联）。",
		},
	},
	{
		ID: "remove_bg", Group: "图片", Method: "POST", Path: "/v1/images/remove-background", Auth: true,
		Summary: "抠图 → 透明 PNG",
		Params: []apiParam{
			req("image", "string", "图片 URL 或 base64（与 image_url 二选一）"),
			opt("image_url", "string", "image 的别名"),
			opt("response_format", "string", "url / b64_json"),
		},
		Body:  `{"image":"https://.../photo.jpg"}`,
		Resp:  `{"created":1735689600,"data":[{"url":"https://..."}]}`,
		Notes: []string{"单图上限约 450KiB 原图（上游 upload_to_cdn 600KiB base64 限制）。"},
	},
	{
		ID: "upscale", Group: "图片", Method: "POST", Path: "/v1/images/upscale", Auth: true,
		Summary: "2× 超分",
		Params: []apiParam{
			req("image", "string", "图片 URL 或 base64"),
			opt("response_format", "string", "url / b64_json"),
		},
		Body: `{"image":"https://.../small.png"}`,
		Resp: `{"created":1735689600,"data":[{"url":"https://..."}]}`,
	},
	{
		ID: "reverse_search", Group: "图片", Method: "POST", Path: "/v1/images/reverse-search", Auth: true,
		Summary: "以图搜图",
		Params: []apiParam{
			req("image", "string", "图片 URL 或 base64"),
			opt("response_format", "string", "url / b64_json（对结果链接生效）"),
		},
		Body: `{"image":"https://.../photo.jpg"}`,
		Resp: `{"results":[{"index":0,"title":"...","link":"...","image_url":"..."}]}`,
	},
	{
		ID: "describe", Group: "图片", Method: "POST", Path: "/v1/images/describe", Auth: true,
		Summary: "图片问答（1–10 张）",
		Params: []apiParam{
			req("items", "array", "每项 {url} 或 {data,mime_type}，可选 prompt 覆盖"),
			opt("prompt", "string", "默认问题，items[].prompt 优先"),
		},
		Body: `{"items":[{"url":"https://.../a.png","prompt":"图里有几只猫？"}]}`,
		Resp: `{"created":1735689600,"data":[{"index":0,"text":"..."}]}`,
	},

	// ---------- 视频 ----------
	{
		ID: "video_create", Group: "视频", Method: "POST", Path: "/v1/contents/generations/tasks", Auth: true,
		Summary: "创建异步视频任务（方舟协议 canonical）",
		Params: []apiParam{
			req("model", "string", "minimax-h3 / minimax-h3-max / minimax-hailuo-2.3"),
			req("content", "array", "content items：text / image_url / video_url / audio_url"),
			opt("duration", "int", "秒；各模型区间不同"),
			opt("resolution", "string", "768P / 1080P / 2K / 480P（按模型）"),
			opt("ratio", "string", "16:9 / 9:16 / 1:1 等"),
			opt("frames / generate_audio / watermark / camera_fixed", "—", "按方舟语义"),
			opt("return_last_frame / seed / output_format / draft", "—", "按方舟语义"),
			opt("callback_url", "string", "接收但只记 warning（上游不支持回调）"),
		},
		Body: `{"model":"minimax-h3","content":[{"type":"text","text":"海边灯塔，黄昏"}],"duration":6,"resolution":"768P"}`,
		Resp: `{"id":"4621...","status":"queued","content":{"video_url":null}}`,
		Notes: []string{
			"也挂在 /api/v3/contents/generations/tasks（Ark SDK 改 base_url 即可用）。",
			"DELETE 只删本地记录，非终态返回 501（上游无取消）。",
		},
	},
	{
		ID: "video_list", Group: "视频", Method: "GET", Path: "/v1/contents/generations/tasks", Auth: true,
		Summary: "列出本地任务快照",
		Resp:    `{"items":[{"id":"...","model":"minimax-h3","status":"running"}]}`,
	},
	{
		ID: "video_get", Group: "视频", Method: "GET", Path: "/v1/contents/generations/tasks/{id}", Auth: true,
		Summary: "查询任务（会回查上游并更新本地快照）",
		Params:  []apiParam{req("id", "path", "任务 id")},
		Resp:    `{"id":"...","status":"succeeded","content":{"video_url":"https://..."}}`,
	},
	{
		ID: "video_delete", Group: "视频", Method: "DELETE", Path: "/v1/contents/generations/tasks/{id}", Auth: true,
		Summary: "删除本地任务记录（非终态 501）",
		Params:  []apiParam{req("id", "path", "任务 id")},
	},
	{
		ID: "video_sync", Group: "视频", Method: "POST", Path: "/v1/contents/generations", Auth: true,
		Summary: "同步出片（仅 Hailuo-2.3，上游自带轮询）",
		Params: []apiParam{
			req("model", "string", "只能是 minimax-hailuo-2.3"),
			req("content", "array", "text + 单张首帧 image_url"),
			opt("duration", "int", "6 / 10 秒"),
			opt("resolution", "string", "768P / 1080P（1080P 仅 6 秒）"),
		},
		Body:  `{"model":"minimax-hailuo-2.3","content":[{"type":"text","text":"海边灯塔"}],"duration":6,"resolution":"768P"}`,
		Resp:  `{"created":1735689600,"model":"minimax-hailuo-2.3","data":[{"url":"https://...mp4"}]}`,
		Notes: []string{"H3 / H3-Max 会本地 400 并指回异步接口，不消耗额度。"},
	},
	{
		ID: "videos_understand", Group: "视频", Method: "POST", Path: "/v1/videos/understand", Auth: true,
		Summary: "视频问答（1–10 条）",
		Params: []apiParam{
			req("items", "array", "每项 {url} 或 {data,mime_type}，可选 prompt"),
			opt("prompt", "string", "默认问题"),
		},
		Body: `{"items":[{"url":"https://.../a.mp4","prompt":"视频里发生了什么？"}]}`,
		Resp: `{"created":1735689600,"data":[{"index":0,"text":"..."}]}`,
	},

	// ---------- 语音 ----------
	{
		ID: "voices", Group: "语音", Method: "GET", Path: "/v1/voices", Auth: true,
		Summary: "音色列表（上游 327 个预置音色）",
		Resp:    `{"object":"list","data":[{"id":"female-shaonv","name":"少女音色","object":"voice"}]}`,
		Notes:   []string{"voice 字段直接传这里的 id；面板「音色」页可搜索与试听。"},
	},
	{
		ID: "audio_caps", Group: "语音", Method: "GET", Path: "/v1/audio/capabilities", Auth: true,
		Summary: "本部署语音能力声明（机器可读）",
		Resp:    `{"object":"audio.capabilities","speech":{"response_formats":["mp3"],"speed":{"min":0.5,"max":2}},"transcription":{...}}`,
	},
	{
		ID: "speech", Group: "语音", Method: "POST", Path: "/v1/audio/speech", Auth: true,
		Summary: "文本转语音（响应体为 MP3 字节）",
		Params: []apiParam{
			req("model", "string", "任意非空；上游固定 speech-2.8-hd"),
			req("input", "string", "1–10000 字符"),
			req("voice", "string | object", `原生 voice_id，或 {"id":"..."}`),
			opt("response_format", "string", "只支持 mp3；其它值 400"),
			opt("speed", "number", "0.5–2.0，默认 1.0；越界 400"),
			opt("stream_format", "string", "audio（默认）/ sse（事件流）"),
			opt("volume", "number", "扩展字段：0–10"),
			opt("pitch", "int", "扩展字段：-12–12"),
			opt("emotion", "string", "happy/sad/angry/fearful/disgusted/surprised/neutral"),
		},
		Body: `{"model":"tts-1","voice":"female-shaonv","input":"你好","speed":1.0}`,
		Resp: "二进制 audio/mpeg（不是 JSON）",
		Notes: []string{
			"不支持 instructions（400）。",
			"stream_format=sse 返回 speech.audio.delta / speech.audio.done。",
		},
	},
	{
		ID: "transcriptions", Group: "语音", Method: "POST", Path: "/v1/audio/transcriptions", Auth: true,
		Summary: "语音转文字（multipart 或 JSON）",
		Params: []apiParam{
			req("file", "file", "multipart 文件，≤25MB，只能一个"),
			req("model", "string", "任意非空；上游固定 asr-1.0"),
			opt("response_format", "string", "json（默认）/ text / verbose_json"),
			opt("stream", "bool", "true 时返回 transcript.text.delta/.done 事件"),
			opt("audio_url / data / mime_type", "JSON", "非 multipart 的 JSON 入参（扩展）"),
		},
		Body: "multipart: file=@a.mp3, model=whisper-1, response_format=text",
		Resp: `{"text":"..."}`,
		Notes: []string{
			"language / prompt / temperature / 时间戳 / logprobs / 分块 / 关键词 / 说话人：全部 400（上游无对应能力）。",
			"srt / vtt / diarized_json：400（上游不返回时间戳/说话人）。",
			"verbose_json 只回 {task,text}。",
		},
	},
	{
		ID: "music", Group: "语音", Method: "POST", Path: "/v1/audio/music", Auth: true,
		Summary: "音乐生成（默认回音频字节）",
		Params: []apiParam{
			req("prompt", "string", "10–300 字"),
			opt("model", "string", "上游固定 music-2.6"),
			opt("lyrics", "string", "10–600 字，可省（纯音乐）"),
			opt("format", "string", "mp3 / wav / pcm"),
			opt("sample_rate", "int", "16000 / 24000 / 32000 / 44100"),
			opt("bitrate", "int", "32000–256000"),
			opt("response_format", "string", "url 时回 JSON 链接；其它回字节"),
		},
		Body: `{"prompt":"轻快的钢琴曲，适合清晨","format":"mp3"}`,
		Resp: "二进制音频；response_format=url 时回 {created,data:[{url}]}",
	},
	{
		ID: "audio_understand", Group: "语音", Method: "POST", Path: "/v1/audio/understand", Auth: true,
		Summary: "音频问答（1–10 条）",
		Params: []apiParam{
			req("items", "array", "每项 {url} 或 {data,mime_type}，可选 prompt"),
			opt("prompt", "string", "默认问题"),
		},
		Body: `{"items":[{"url":"https://.../a.mp3","prompt":"这段音频说了什么？"}]}`,
		Resp: `{"created":1735689600,"data":[{"index":0,"text":"..."}]}`,
	},

	// ---------- 系统 ----------
	{
		ID: "health", Group: "系统", Method: "GET", Path: "/healthz", Auth: false,
		Summary: "健康检查（无需鉴权）",
		Resp:    `{"ok":true,"service":"minimaxcode2api","version":"0.6.11","uptime":123}`,
	},
	{
		ID: "status", Group: "系统", Method: "GET", Path: "/status", Auth: true,
		Summary: "账号池快照与用量",
		Resp:    `{"service":"minimaxcode2api","version":"...","accounts":3,"pool":{...},"today":{...}}`,
	},
	{
		ID: "signin", Group: "系统", Method: "POST", Path: "/signin", Auth: true,
		Summary: "手动触发签到（幂等）",
		Params:  []apiParam{opt("account_id", "string", "只签指定账号；省略则全部")},
		Resp:    `{"results":[{"account_id":"acct-...","ok":true,"points":400}]}`,
	},
}
