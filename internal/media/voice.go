package media

import (
	"encoding/json"
	"fmt"
	"sort"
)

// Voice 上游预置音色。
type Voice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ParseVoices 解析 get_voice_list 的响应。
func ParseVoices(raw []byte) ([]Voice, error) {
	var resp struct {
		AvailableVoices []struct {
			VoiceID   string `json:"voice_id"`
			VoiceName string `json:"voice_name"`
		} `json:"available_voices"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("解析音色列表失败: %w", err)
	}
	out := make([]Voice, 0, len(resp.AvailableVoices))
	for _, v := range resp.AvailableVoices {
		if v.VoiceID == "" {
			continue
		}
		out = append(out, Voice{ID: v.VoiceID, Name: v.VoiceName})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
