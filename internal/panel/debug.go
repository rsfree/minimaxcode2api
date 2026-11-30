package panel

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/linguo2625469/minimaxcode2api/internal/media"
)

// 接口文档 / 音色 / 试听：面板的调试与接入辅助。
//
// 文档只读自 apidocs.go；音色与试听通过 server 注入的函数走媒体链路，
// 面板不直接持有 token，也不参与账号调度。

type voiceRow struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category"`
}

func voiceCategory(id string) string {
	switch {
	case strings.HasPrefix(id, "English_"):
		return "英语"
	case strings.HasPrefix(id, "Chinese (Mandarin)_"):
		return "普通话"
	case strings.HasPrefix(id, "male-"), strings.HasPrefix(id, "female-"):
		return "核心预置"
	default:
		return "角色/其他"
	}
}

var voiceCategoryRank = map[string]int{
	"核心预置": 0, "英语": 1, "普通话": 2, "角色/其他": 3,
}

func (p *Panel) endpoints(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"endpoints": apiDocs,
		"auth": map[string]any{
			"scheme": "Bearer",
			"header": "Authorization: Bearer <api_key>",
			"note":   "除 /healthz 外都需要；API Key 在设置页配置",
		},
	})
}

func (p *Panel) voices(w http.ResponseWriter, r *http.Request) {
	if p.d.Voices == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "音色接口未注入")
		return
	}
	list, err := p.d.Voices(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "voices_failed", err.Error())
		return
	}
	rows := make([]voiceRow, 0, len(list))
	counts := map[string]int{}
	for _, v := range list {
		c := voiceCategory(v.ID)
		counts[c]++
		rows = append(rows, voiceRow{ID: v.ID, Name: v.Name, Category: c})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		ri, rj := voiceCategoryRank[rows[i].Category], voiceCategoryRank[rows[j].Category]
		if ri != rj {
			return ri < rj
		}
		return rows[i].ID < rows[j].ID
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"count":      len(rows),
		"categories": counts,
		"voices":     rows,
	})
}

func (p *Panel) voicePreview(w http.ResponseWriter, r *http.Request) {
	if p.d.VoicePreview == nil {
		writeErr(w, http.StatusNotImplemented, "not_configured", "试听接口未注入")
		return
	}
	var body struct {
		Voice string `json:"voice"`
		Text  string `json:"text"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if strings.TrimSpace(body.Voice) == "" {
		writeErr(w, http.StatusBadRequest, "missing_voice", "voice 不能为空")
		return
	}
	audio, mime, err := p.d.VoicePreview(r.Context(), body.Voice, body.Text)
	if err != nil {
		status := http.StatusBadGateway
		var me *media.Error
		if errors.As(err, &me) {
			status = media.StatusOf(err)
		}
		writeErr(w, status, "preview_failed", err.Error())
		return
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Content-Length", strconv.Itoa(len(audio)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(audio)
}
