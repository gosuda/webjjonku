package budget_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"gosuda.org/webjjonku/internal/budget"
)

func TestTruncateLineUTF8Boundaries(t *testing.T) {
	t.Parallel()

	// Property: TruncateLine never exceeds maxBytes, never splits multi-byte Hangul
	// or 4-byte emoji runes, and preserves lines already within maxBytes unchanged.
	cases := []struct {
		name     string
		input    string
		maxBytes int
		wantCut  bool
	}{
		{"ascii fits", "hello world", 11, false},
		{"ascii truncated", strings.Repeat("a", 100), 30, true},
		{"korean hangul 3-byte runes", strings.Repeat("한", 30), 25, true},
		{"emoji 4-byte runes", strings.Repeat("🚀", 20), 22, true},
		{"small budget below suffix length", "가나다라마바사", 5, true},
		{"zero budget", "abc", 0, true},
		{"zero budget empty", "", 0, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, cut := budget.TruncateLine(tc.input, tc.maxBytes)
			if cut != tc.wantCut {
				t.Fatalf("cut=%v, want %v (out=%q)", cut, tc.wantCut, out)
			}
			if len(out) > tc.maxBytes {
				t.Fatalf("len(out)=%d exceeds maxBytes=%d", len(out), tc.maxBytes)
			}
			if !utf8.ValidString(out) {
				t.Fatalf("TruncateLine produced invalid UTF-8: %x", []byte(out))
			}
			if !tc.wantCut && out != tc.input {
				t.Fatalf("unchanged input modified: got=%q want=%q", out, tc.input)
			}
		})
	}
}

func TestTruncateLinesPreservesEndings(t *testing.T) {
	t.Parallel()

	// Property: TruncateLines truncates only lines exceeding maxLineBytes, counts
	// them accurately, and preserves LF vs CRLF endings.
	long := strings.Repeat("가", 300) // 900 bytes > 768
	input := "short\r\n" + long + "\r\nsecond\n" + long
	out, count := budget.TruncateLines(input, budget.DefaultMaxLineBytes)
	if count != 2 {
		t.Fatalf("expected 2 truncated lines, got %d", count)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("TruncateLines produced invalid UTF-8")
	}
	if !strings.Contains(out, "short\r\n") || !strings.Contains(out, "...[truncated]\r\nsecond\n") {
		t.Fatalf("line endings were not preserved: %q", out)
	}
}

func TestWindowLinesAndLimitList(t *testing.T) {
	t.Parallel()

	// Property: WindowLines enforces both maxLines and maxBytes on UTF-8 boundaries
	// and reports accurate TotalLines/KeptLines/DroppedLines/Truncated stats.
	text := "line1\nline2\nline3\nline4\n"
	out, st := budget.WindowLines(text, 2, 100)
	if out != "line1\nline2\n" || st.TotalLines != 4 || st.KeptLines != 2 || st.DroppedLines != 2 || !st.Truncated {
		t.Fatalf("unexpected line-capped window: out=%q stats=%+v", out, st)
	}

	hangulText := "한글첫줄\n한글둘째줄\n한글셋째줄\n"
	out2, st2 := budget.WindowLines(hangulText, 10, 14)
	if len(out2) > 14 || !utf8.ValidString(out2) || !st2.Truncated {
		t.Fatalf("byte-capped window broke invariant: len=%d valid=%v stats=%+v", len(out2), utf8.ValidString(out2), st2)
	}

	// LimitList generic helper.
	kept, dropped := budget.LimitList([]int{1, 2, 3, 4, 5}, 3)
	if len(kept) != 3 || dropped != 2 || kept[2] != 3 {
		t.Fatalf("LimitList mismatch: kept=%v dropped=%d", kept, dropped)
	}
	keptAll, droppedZero := budget.LimitList([]string{"a", "b"}, 5)
	if len(keptAll) != 2 || droppedZero != 0 {
		t.Fatalf("LimitList under cap mismatch: kept=%v dropped=%d", keptAll, droppedZero)
	}
}

func TestTruncateTokensMiddleElisionAndNoEmDash(t *testing.T) {
	t.Parallel()

	// Property: TruncateTokens keeps head + marker + tail within maxTokens*4 bytes,
	// preserves valid UTF-8 on multi-byte Hangul/emoji inputs, and emits zero U+2014 em-dashes.
	head := "HEAD_BEGIN_한글_" + strings.Repeat("가", 100)
	middle := strings.Repeat("🚀middle_payload_", 300)
	tail := strings.Repeat("나", 100) + "_TAIL_END_한글"
	full := head + middle + tail

	out, truncated := budget.TruncateTokens(full, 120)
	if !truncated {
		t.Fatalf("expected truncation for oversized input")
	}
	if len(out) > 120*budget.ApproxBytesPerToken {
		t.Fatalf("len(out)=%d exceeds budget=%d", len(out), 120*budget.ApproxBytesPerToken)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("TruncateTokens produced invalid UTF-8")
	}
	if strings.ContainsRune(out, '\u2014') {
		t.Fatalf("TruncateTokens emitted forbidden em-dash U+2014: %q", out)
	}
	if !strings.HasPrefix(out, "HEAD_BEGIN_한글_") {
		t.Fatalf("head prefix lost: %q", out[:min(40, len(out))])
	}
	if !strings.HasSuffix(out, "_TAIL_END_한글") {
		t.Fatalf("tail suffix lost: %q", out[max(0, len(out)-40):])
	}
	if !strings.Contains(out, "[... output truncated; original approximate token count:") {
		t.Fatalf("middle elision marker missing: %q", out)
	}

	// Edge budget smaller than marker still strictly obeys byte cap and UTF-8 validity.
	tiny, tinyCut := budget.TruncateTokens(full, 5)
	if !tinyCut || len(tiny) > 20 || !utf8.ValidString(tiny) {
		t.Fatalf("tiny budget broke invariant: cut=%v len=%d valid=%v", tinyCut, len(tiny), utf8.ValidString(tiny))
	}
}

func checkTruncateLineFuzz(t *testing.T, s string, maxLineBytes int, validIn bool) {
	t.Helper()

	if maxLineBytes >= 0 && maxLineBytes <= 1<<20 {
		out, _ := budget.TruncateLine(s, maxLineBytes)
		if len(out) > maxLineBytes {
			t.Fatalf("TruncateLine len=%d > maxBytes=%d", len(out), maxLineBytes)
		}
		if validIn && !utf8.ValidString(out) {
			t.Fatalf("TruncateLine produced invalid UTF-8")
		}
	}
}

func checkWindowLinesFuzz(t *testing.T, s string, maxLines, maxLineBytes int, validIn bool) {
	t.Helper()

	if maxLines >= 0 && maxLines <= 10000 && maxLineBytes >= 0 && maxLineBytes <= 1<<20 {
		win, st := budget.WindowLines(s, maxLines, maxLineBytes)
		if maxLineBytes > 0 && len(win) > maxLineBytes {
			t.Fatalf("WindowLines len=%d > maxBytes=%d", len(win), maxLineBytes)
		}
		if maxLines > 0 && st.KeptLines > maxLines {
			t.Fatalf("WindowLines kept=%d > maxLines=%d", st.KeptLines, maxLines)
		}
		if validIn && !utf8.ValidString(win) {
			t.Fatalf("WindowLines produced invalid UTF-8")
		}
	}
}

func checkTruncateTokensFuzz(t *testing.T, s string, maxTokens int, validIn bool) {
	t.Helper()

	if maxTokens >= 0 && maxTokens <= 1<<18 {
		tokOut, _ := budget.TruncateTokens(s, maxTokens)
		if len(tokOut) > maxTokens*budget.ApproxBytesPerToken {
			t.Fatalf("TruncateTokens len=%d > budget=%d", len(tokOut), maxTokens*budget.ApproxBytesPerToken)
		}
		if validIn && !utf8.ValidString(tokOut) {
			t.Fatalf("TruncateTokens produced invalid UTF-8")
		}
		if !strings.ContainsRune(s, '\u2014') && strings.ContainsRune(tokOut, '\u2014') {
			t.Fatalf("TruncateTokens introduced em-dash U+2014")
		}
	}
}

func FuzzTruncate(f *testing.F) {
	f.Add("hello world", 10, 5, 50)
	f.Add(strings.Repeat("한글🚀", 200), 25, 3, 80)
	f.Add("line1\r\nline2\nline3", 7, 2, 12)
	f.Add("", 0, 0, 0)

	f.Fuzz(func(t *testing.T, s string, maxLineBytes, maxLines, maxTokens int) {
		validIn := utf8.ValidString(s)

		checkTruncateLineFuzz(t, s, maxLineBytes, validIn)
		checkWindowLinesFuzz(t, s, maxLines, maxLineBytes, validIn)
		checkTruncateTokensFuzz(t, s, maxTokens, validIn)
	})
}
