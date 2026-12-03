package prices

import "testing"

func TestNormalize(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Anthropic/Claude-Opus-4.5-20251101", "claude-opus-4-5"},
		{"~anthropic/claude-x-latest", "claude-x"},
		{"openai/gpt-5.4:free", "gpt-5-4"},
		{"deepseek-v4-flash-0731", "deepseek-v4-flash-0731"},
		{"qwen3.7-plus", "qwen3-7-plus"},
		{"google/gemini_2.5_pro-2026-01-15:thinking", "gemini-2-5-pro"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := Normalize(tc.in); got != tc.want {
			t.Errorf("Normalize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
