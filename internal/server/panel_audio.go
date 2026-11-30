package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/linguo2625469/minimaxcode2api/internal/audioproto"
	"github.com/linguo2625469/minimaxcode2api/internal/media"
)

// 面板的音频辅助能力：音色列表与试听。
//
// 面板本身不碰凭据生命周期，也不直接调媒体网关 —— 与 Quota/Plan 一样由
// server 注入（见 cmd/server/main.go），否则会和主链路抢 refresh_token。

const (
	voiceCacheTTL      = 10 * time.Minute
	voicePreviewMaxLen = 200 // 试听文本上限（字符），控制单次扣费
)

// PanelVoices 返回上游音色列表（10 分钟缓存）。
func (s *Server) PanelVoices(ctx context.Context) ([]media.Voice, error) {
	s.voiceMu.Lock()
	defer s.voiceMu.Unlock()
	if s.voiceCache != nil && time.Since(s.voiceCacheAt) < voiceCacheTTL {
		out := make([]media.Voice, len(s.voiceCache))
		copy(out, s.voiceCache)
		return out, nil
	}
	raw, err := s.callMedia(ctx, media.ToolVoiceList, map[string]any{})
	if err != nil {
		return nil, err
	}
	voices, err := media.ParseVoices(raw)
	if err != nil {
		return nil, err
	}
	s.voiceCache, s.voiceCacheAt = voices, time.Now()
	out := make([]media.Voice, len(voices))
	copy(out, voices)
	return out, nil
}

// PanelVoicePreview 合成一段试听音频，返回 MP3 字节与 MIME。
func (s *Server) PanelVoicePreview(ctx context.Context, voice, text string) ([]byte, string, error) {
	voice = audioproto.CanonicalVoice(voice)
	text = strings.TrimSpace(text)
	if voice == "" {
		return nil, "", errors.New("voice 不能为空")
	}
	if text == "" {
		text = "你好，这是音色试听。"
	}
	if len([]rune(text)) > voicePreviewMaxLen {
		return nil, "", fmt.Errorf("试听文本最多 %d 字", voicePreviewMaxLen)
	}
	raw, err := s.callMedia(ctx, media.ToolSpeech, map[string]any{
		"text":     text,
		"voice_id": voice,
	})
	if err != nil {
		return nil, "", err
	}
	var resp struct {
		OutputURL string `json:"output_url"`
		Error     string `json:"error"`
		Message   string `json:"message"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, "", err
	}
	if resp.OutputURL == "" {
		return nil, "", errors.New(firstNonEmptyStr(resp.Error, resp.Message, "上游没有返回 output_url"))
	}
	body, mime, err := s.fetchBytes(ctx, resp.OutputURL)
	if err != nil {
		return nil, "", err
	}
	if !strings.HasPrefix(mime, "audio/") {
		mime = "audio/mpeg"
	}
	return body, mime, nil
}
