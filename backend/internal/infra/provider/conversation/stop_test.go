package conversation

import "testing"

func BenchmarkStopFilter(b *testing.B) {
	for _, tc := range []struct {
		name  string
		stops []string
	}{
		{"none", nil},
		{"multiple", []string{"<|endoftext|>", "### End", "停止生成"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				filter := NewStopFilter(tc.stops)
				for range 100 {
					filter.Push("streaming text ")
				}
				filter.Flush()
			}
		})
	}
}

func TestStopFilterChunkBoundaries(t *testing.T) {
	for _, tc := range []struct {
		text          string
		stops         []string
		want, matched string
	}{
		{"无停止词", nil, "无停止词", ""},
		{"abc", []string{""}, "abc", ""},
		{"输出停止生成正文", []string{"", "停止生成", "END"}, "输出", "停止生成"},
		{"aaababa!", []string{"aba", "ba!"}, "aa", "aba"},
		{"pre-END", []string{"-END-", "END!"}, "pre-END", ""},
		{"ok!", []string{"!"}, "ok", "!"},
	} {
		for i := 0; i <= len(tc.text); i++ {
			f := NewStopFilter(tc.stops)
			a, _ := f.Push(tc.text[:i])
			b, matched := f.Push(tc.text[i:])
			if got := a + b + f.Flush(); got != tc.want || matched != tc.matched {
				t.Fatalf("%q split at %d: got %q stop %q", tc.text, i, got, matched)
			}
			if matched != "" {
				if more, stop := f.Push("ignored"); more != "" || stop != matched {
					t.Fatalf("text escaped after stop %q", matched)
				}
			}
		}
	}
}
