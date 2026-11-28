package budget

import (
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

const (
	DefaultMaxLineBytes = 768
	ApproxBytesPerToken = 4

	lineTruncSuffix = "...[truncated]"
)

// WindowStats summarizes a Layer-2 line and byte windowing operation.
type WindowStats struct {
	TotalLines   int
	KeptLines    int
	DroppedLines int
	TotalBytes   int
	KeptBytes    int
	Truncated    bool
}

// ApproxTokens estimates token count using ApproxBytesPerToken (4 bytes/token).
func ApproxTokens(text string) int {
	if len(text) == 0 {
		return 0
	}
	return (len(text) + ApproxBytesPerToken - 1) / ApproxBytesPerToken
}

// TruncateLine caps a single line to at most maxBytes strictly on UTF-8 rune boundaries.
func TruncateLine(line string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", len(line) > 0
	}
	if len(line) <= maxBytes {
		return line, false
	}
	if maxBytes <= len(lineTruncSuffix) {
		cut := floorUTF8(line, maxBytes)
		return line[:cut], true
	}
	prefixLimit := maxBytes - len(lineTruncSuffix)
	cut := floorUTF8(line, prefixLimit)
	return line[:cut] + lineTruncSuffix, true
}

// TruncateLines applies Layer-1 per-line truncation across text while preserving
// existing LF / CRLF line endings. Returns the truncated text and the number of
// lines that were truncated. If maxLineBytes <= 0, DefaultMaxLineBytes is used.
func TruncateLines(text string, maxLineBytes int) (string, int) {
	if maxLineBytes <= 0 {
		maxLineBytes = DefaultMaxLineBytes
	}
	if text == "" {
		return "", 0
	}

	var b strings.Builder
	b.Grow(len(text))
	truncatedCount := 0
	offset := 0
	for offset < len(text) {
		nlIdx := strings.IndexByte(text[offset:], '\n')
		var lineEnd int
		var sep string
		var nextOffset int
		if nlIdx < 0 {
			lineEnd = len(text)
			nextOffset = len(text)
		} else {
			lineEnd = offset + nlIdx
			sep = "\n"
			nextOffset = lineEnd + 1
		}
		line := text[offset:lineEnd]
		if strings.HasSuffix(line, "\r") {
			line = line[:len(line)-1]
			sep = "\r" + sep
		}

		outLine, truncated := TruncateLine(line, maxLineBytes)
		if truncated {
			truncatedCount++
		}
		b.WriteString(outLine)
		b.WriteString(sep)
		offset = nextOffset
	}
	return b.String(), truncatedCount
}

// WindowLines applies Layer-2 dual line-count and byte-count windowing to text
// strictly on UTF-8 rune boundaries. Non-positive maxLines or maxBytes disables
// that specific limit.
func WindowLines(text string, maxLines, maxBytes int) (string, WindowStats) {
	stats := WindowStats{TotalBytes: len(text)}
	if text == "" {
		return "", stats
	}

	lines := splitLinesPreserveEnding(text)
	stats.TotalLines = len(lines)

	var b strings.Builder
	for _, rawLine := range lines {
		if maxLines > 0 && stats.KeptLines >= maxLines {
			stats.Truncated = true
			break
		}
		if maxBytes > 0 && b.Len()+len(rawLine) > maxBytes {
			remaining := maxBytes - b.Len()
			if stats.KeptLines == 0 && remaining > 0 {
				cut := floorUTF8(rawLine, remaining)
				if cut > 0 {
					b.WriteString(rawLine[:cut])
					stats.KeptLines = 1
				}
			}
			stats.Truncated = true
			break
		}
		b.WriteString(rawLine)
		stats.KeptLines++
	}

	out := b.String()
	stats.KeptBytes = len(out)
	stats.DroppedLines = stats.TotalLines - stats.KeptLines
	return out, stats
}

// LimitList applies Layer-2 truncation to a typed slice, returning the prefix of
// at most max items together with the number of dropped items.
func LimitList[T any](items []T, max int) ([]T, int) {
	if max < 0 {
		max = 0
	}
	if len(items) <= max {
		return items, 0
	}
	return items[:max], len(items) - max
}

// TruncateTokens applies Layer-3 connector-wide token budget truncation via
// middle-elision strictly on UTF-8 rune boundaries.
func TruncateTokens(text string, maxTokens int) (string, bool) {
	if maxTokens <= 0 {
		return "", len(text) > 0
	}
	if maxTokens > math.MaxInt/ApproxBytesPerToken {
		return text, false
	}
	maxBytes := maxTokens * ApproxBytesPerToken
	if len(text) <= maxBytes {
		return text, false
	}

	origTokens := ApproxTokens(text)
	marker := fmt.Sprintf("\n\n[... output truncated; original approximate token count: %d ...]\n\n", origTokens)
	if maxBytes <= len(marker) {
		cut := floorUTF8(text, maxBytes)
		return text[:cut], true
	}

	remaining := maxBytes - len(marker)
	headBudget := remaining / 2
	tailBudget := remaining - headBudget

	headEnd := floorUTF8(text, headBudget)
	tailStart := ceilUTF8(text, len(text)-tailBudget)
	if tailStart < headEnd {
		tailStart = headEnd
	}
	return text[:headEnd] + marker + text[tailStart:], true
}

func splitLinesPreserveEnding(text string) []string {
	var out []string
	offset := 0
	for offset < len(text) {
		nlIdx := strings.IndexByte(text[offset:], '\n')
		if nlIdx < 0 {
			out = append(out, text[offset:])
			break
		}
		end := offset + nlIdx + 1
		out = append(out, text[offset:end])
		offset = end
	}
	return out
}

func floorUTF8(s string, maxBytes int) int {
	if maxBytes <= 0 {
		return 0
	}
	if maxBytes >= len(s) {
		return len(s)
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

func ceilUTF8(s string, minStart int) int {
	if minStart <= 0 {
		return 0
	}
	if minStart >= len(s) {
		return len(s)
	}
	i := minStart
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}
