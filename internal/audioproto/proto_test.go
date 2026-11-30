package audioproto

import "testing"

func TestSupportedSpeechFormat(t *testing.T) {
	cases := []struct {
		in  string
		out string
		ok  bool
	}{
		{"", "mp3", true},
		{"mp3", "mp3", true},
		{"MP3", "mp3", true},
		// OpenAI 合法但本部署未声明：必须 400，不能降级成 mp3。
		{"wav", "wav", false},
		{"pcm", "pcm", false},
		{"opus", "opus", false},
		{"aac", "aac", false},
		{"flac", "flac", false},
		{"ogg", "ogg", false},
	}
	for _, c := range cases {
		out, ok := SupportedSpeechFormat(c.in)
		if out != c.out || ok != c.ok {
			t.Fatalf("SupportedSpeechFormat(%q) = %q,%v，期望 %q,%v", c.in, out, ok, c.out, c.ok)
		}
	}
}

func TestValidateSpeed(t *testing.T) {
	cases := []struct {
		in float64
		v  float64
		ok bool
	}{
		{0, 0, true},
		{1, 1, true},
		{0.5, 0.5, true},
		{2, 2, true},
		// 超出声明区间：不接受、不钳位。
		{0.25, 0, false},
		{0.4, 0, false},
		{2.1, 0, false},
		{3, 0, false},
		{4, 0, false},
		{-1, 0, false},
	}
	for _, c := range cases {
		v, ok := ValidateSpeed(c.in)
		if v != c.v || ok != c.ok {
			t.Fatalf("ValidateSpeed(%v) = %v,%v，期望 %v,%v", c.in, v, ok, c.v, c.ok)
		}
	}
}

func TestValidateExtensions(t *testing.T) {
	if !ValidateVolume(0) || !ValidateVolume(10) || ValidateVolume(-0.1) || ValidateVolume(10.1) {
		t.Fatal("volume 边界校验错误")
	}
	if !ValidatePitch(-12) || !ValidatePitch(12) || ValidatePitch(-13) || ValidatePitch(13) {
		t.Fatal("pitch 边界校验错误")
	}
	for _, s := range []string{"", "happy", "SAD", "neutral"} {
		if !ValidateEmotion(s) {
			t.Fatalf("emotion %q 应合法", s)
		}
	}
	for _, s := range []string{"excited", "calm"} {
		if ValidateEmotion(s) {
			t.Fatalf("emotion %q 应拒绝", s)
		}
	}
}

func TestTranscriptionFormats(t *testing.T) {
	known := map[string]bool{
		"":              true,
		"json":          true,
		"TEXT":          true,
		"verbose_json":  true,
		"srt":           true,
		"vtt":           true,
		"diarized_json": true,
		"yaml":          false,
	}
	for in, wantKnown := range known {
		format, ok := NormalizeTranscriptionFormat(in)
		if ok != wantKnown {
			t.Fatalf("NormalizeTranscriptionFormat(%q) known = %v，期望 %v", in, ok, wantKnown)
		}
		if wantKnown && !SupportedTranscriptionFormat(format) {
			switch format {
			case TranscribeSRT, TranscribeVTT, TranscribeDiarizedJSON:
				// 合法但本部署不支持，符合预期。
			default:
				t.Fatalf("%q 应被声明为支持", format)
			}
		}
	}
}
