package audioproto

import "testing"

func TestCanonicalVoice(t *testing.T) {
	cases := []struct{ in, want string }{
		{"female-shaonv", "female-shaonv"},
		{"FEMALE-SHAONV", "female-shaonv"},
		{"Female-Shaonv", "female-shaonv"},
		{"  female-shaonv  ", "female-shaonv"},
		{"ENGLISH_GRACEFUL_LADY", "English_Graceful_Lady"},
		{"chinese (mandarin)_news_anchor", "Chinese (Mandarin)_News_Anchor"},
		{"MALE-QN-BADAO", "male-qn-badao"},
		// 清单外（上游新增 / 克隆音色）：原样透传，不做猜测。
		{"my-cloned-voice", "my-cloned-voice"},
		{"My-Cloned-Voice", "My-Cloned-Voice"},
		{"", ""},
	}
	for _, c := range cases {
		if got := CanonicalVoice(c.in); got != c.want {
			t.Errorf("CanonicalVoice(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// 快照至少覆盖当前上游的 327 个音色；用下界而不是等值，
// 避免上游新增音色后只因数量变化就红。
func TestPresetVoiceSnapshotSize(t *testing.T) {
	if n := len(presetVoiceIDs); n < 300 {
		t.Fatalf("预置音色快照只有 %d 条，疑似生成失败", n)
	}
	if len(presetVoiceExact) != len(presetVoiceIDs) {
		t.Fatalf("精确索引 %d 条 != 快照 %d 条（存在重复 id）", len(presetVoiceExact), len(presetVoiceIDs))
	}
}
