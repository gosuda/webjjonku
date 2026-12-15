package snapcompact

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const (
	// DimOn switches ink rendering to dim gray without consuming a grid cell.
	DimOn rune = '\u000e'
	// DimOff restores normal black ink without consuming a grid cell.
	DimOff rune = '\u000f'
	// NewlineMarker represents collapsed newline runs as a solid 8x22 black cell.
	NewlineMarker rune = '\u2588'

	// MaxUnrenderableRatio is the fail-closed threshold for graphic runes falling back to '?'.
	MaxUnrenderableRatio = 0.05

	indentTabGlyph   = '\u00bb'
	indentSpaceGlyph = '\u00b7'
)

var (
	ansiCSIRE = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	ansiOSCRE = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
)

// Segment represents a text span with an optional trusted dim-gray ink attribute.
type Segment struct {
	Text string
	Dim  bool
}

// NormalizeStats reports renderability counters from text normalization.
type NormalizeStats struct {
	TotalGraphic      int
	FallbackQuestion  int
	UnrenderableRatio float64
}

type glyphChecker interface {
	HasGlyph(r rune) bool
}

// Normalize cleans untrusted text (stripping stray dim controls, ANSI codes,
// encoding leading indentation, collapsing newlines to NewlineMarker, folding
// typographic punctuation/box-drawing/status emoji, and checking renderability).
func (e *Engine) Normalize(text string) (string, NormalizeStats, error) {
	return e.NormalizeSegments([]Segment{{Text: text}})
}

// NormalizeSegments normalizes multiple trusted segments, emitting internal
// DimOn/DimOff toggles only for segments with Dim == true.
func (e *Engine) NormalizeSegments(segments []Segment) (string, NormalizeStats, error) {
	return normalizeSegments(segments, e.bdf, e.fallback)
}

type segmentWriter struct {
	out         strings.Builder
	stats       NormalizeStats
	dimActive   bool
	haveContent bool
	pendingNL   bool
	bdf         *BDFFont
	fallback    glyphChecker
}

func (w *segmentWriter) syncDim(dim bool) {
	if dim && !w.dimActive {
		w.out.WriteRune(DimOn)
		w.dimActive = true
		return
	}
	if !dim && w.dimActive {
		w.out.WriteRune(DimOff)
		w.dimActive = false
	}
}

func (w *segmentWriter) flushPendingNewline() {
	if w.pendingNL && w.haveContent {
		w.out.WriteRune(NewlineMarker)
		w.stats.TotalGraphic++
		w.pendingNL = false
	}
}

func (w *segmentWriter) writeLine(rawLine string, dim bool, intermediate bool) {
	formattedLine, hasBody := formatIndentAndSpaces(rawLine)
	if !hasBody {
		if w.haveContent {
			w.pendingNL = true
		}
		return
	}
	w.flushPendingNewline()
	w.syncDim(dim)
	w.foldLineRunes(formattedLine)
	w.haveContent = true
	if intermediate {
		w.pendingNL = true
	}
}

func (w *segmentWriter) writeSegment(seg Segment) {
	cleaned := stripControlAndANSI(seg.Text)
	lines := splitNormalizedLines(cleaned)
	for i, rawLine := range lines {
		w.writeLine(rawLine, seg.Dim, i != len(lines)-1)
	}
	// Preserve newline boundary across adjacent segments when a segment ended with a newline.
	if len(cleaned) > 0 && hasTrailingNewline(cleaned) && w.haveContent {
		w.pendingNL = true
	}
}

func (w *segmentWriter) result() (string, NormalizeStats, error) {
	if w.dimActive {
		w.out.WriteRune(DimOff)
	}
	if w.stats.TotalGraphic > 0 {
		w.stats.UnrenderableRatio = float64(w.stats.FallbackQuestion) / float64(w.stats.TotalGraphic)
		if w.stats.UnrenderableRatio > MaxUnrenderableRatio {
			return "", w.stats, fmt.Errorf(
				"%w: %d of %d graphic runes (%.1f%%) unrenderable (limit %.0f%%)",
				ErrTooManyUnrenderable,
				w.stats.FallbackQuestion,
				w.stats.TotalGraphic,
				w.stats.UnrenderableRatio*100,
				MaxUnrenderableRatio*100,
			)
		}
	}
	return w.out.String(), w.stats, nil
}

func normalizeSegments(segments []Segment, bdf *BDFFont, fallback glyphChecker) (string, NormalizeStats, error) {
	w := &segmentWriter{bdf: bdf, fallback: fallback}
	for _, seg := range segments {
		w.writeSegment(seg)
	}
	return w.result()
}

func stripControlAndANSI(s string) string {
	// Strip untrusted DimOn / DimOff controls first so raw text cannot spoof dim mode.
	if strings.ContainsRune(s, DimOn) || strings.ContainsRune(s, DimOff) {
		var b strings.Builder
		b.Grow(len(s))
		for _, r := range s {
			if r == DimOn || r == DimOff {
				continue
			}
			b.WriteRune(r)
		}
		s = b.String()
	}
	if strings.ContainsRune(s, '\x1b') {
		s = ansiOSCRE.ReplaceAllString(s, "")
		s = ansiCSIRE.ReplaceAllString(s, "")
	}
	return s
}

func splitNormalizedLines(s string) []string {
	// Normalize CRLF, CR, U+2028 (Line Separator), and U+2029 (Paragraph Separator) to LF.
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\u2028", "\n")
	s = strings.ReplaceAll(s, "\u2029", "\n")
	return strings.Split(s, "\n")
}

func hasTrailingNewline(s string) bool {
	if s == "" {
		return false
	}
	last := s[len(s)-1]
	if last == '\n' || last == '\r' {
		return true
	}
	return strings.HasSuffix(s, "\u2028") || strings.HasSuffix(s, "\u2029")
}

func countIndent(line string) (tabs int, spaces int, idx int) {
	for idx < len(line) {
		switch line[idx] {
		case '\t':
			tabs++
			idx++
		case ' ':
			spaces++
			idx++
		default:
			return tabs, spaces, idx
		}
	}
	return tabs, spaces, idx
}

func writeIndentMarker(b *strings.Builder, tabs int, spaces int) {
	if tabs == 0 && spaces == 0 {
		return
	}
	b.WriteByte('[')
	if tabs > 0 {
		b.WriteRune(indentTabGlyph)
		b.WriteString(strconv.Itoa(tabs))
	}
	if spaces > 0 {
		b.WriteRune(indentSpaceGlyph)
		b.WriteString(strconv.Itoa(spaces))
	}
	b.WriteByte(']')
}

func isCollapsibleSpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\u00a0' || (r >= 0x2000 && r <= 0x200a)
}

func collapseSpaces(b *strings.Builder, rest string) {
	inSpace := false
	for _, r := range rest {
		if isCollapsibleSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		b.WriteRune(r)
	}
}

// formatIndentAndSpaces preserves leading tabs/spaces as [»T·S] markers before
// collapsing remaining horizontal whitespace runs into single ASCII spaces.
func formatIndentAndSpaces(line string) (string, bool) {
	tabs, spaces, idx := countIndent(line)
	rest := strings.TrimSpace(line[idx:])
	if rest == "" {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(rest) + 12)
	writeIndentMarker(&b, tabs, spaces)
	collapseSpaces(&b, rest)
	return b.String(), true
}

func (w *segmentWriter) foldLineRunes(line string) {
	for _, r := range line {
		w.foldRune(r)
	}
}

func (w *segmentWriter) writeFoldedRunes(folded string) {
	for _, fr := range folded {
		w.out.WriteRune(fr)
		if fr != ' ' {
			w.stats.TotalGraphic++
		}
	}
}

func (w *segmentWriter) writeRenderableRune(r rune) {
	w.stats.TotalGraphic++
	if canRenderRune(r, w.bdf, w.fallback) {
		w.out.WriteRune(r)
		return
	}
	// NFKD fallback for accented Latin, ligatures, superscripts, etc.
	if decomposed, ok := nfkdRenderable(r, w.bdf, w.fallback); ok {
		w.out.WriteString(decomposed)
		return
	}
	// Unrenderable graphic character falls back to '?' and increments guard counter.
	w.out.WriteByte('?')
	w.stats.FallbackQuestion++
}

func (w *segmentWriter) foldRune(r rune) {
	// Drop invisible formatting/variation selectors/BOM cleanly.
	if isIgnoredZeroWidth(r) {
		return
	}
	if r == ' ' {
		w.out.WriteByte(' ')
		return
	}
	if r == NewlineMarker {
		w.out.WriteRune(NewlineMarker)
		w.stats.TotalGraphic++
		return
	}
	// Fold typographic punctuation, arrows, bullets, dashes, and meaningful status emoji.
	if folded, ok := foldSpecialRune(r); ok {
		w.writeFoldedRunes(folded)
		return
	}
	// Fold box-drawing characters (U+2500..U+257F) to ASCII | / - / +.
	if r >= 0x2500 && r <= 0x257f {
		w.out.WriteByte(foldBoxDrawing(r))
		w.stats.TotalGraphic++
		return
	}
	// Drop decorative emoji silently without penalizing renderability ratio.
	if isDecorativeEmoji(r) {
		return
	}
	// Drop non-printable C0/C1 control characters.
	if unicode.IsControl(r) {
		return
	}
	w.writeRenderableRune(r)
}

func canRenderRune(r rune, bdf *BDFFont, fallback glyphChecker) bool {
	if bdf != nil && bdf.HasGlyph(r) {
		return true
	}
	if fallback != nil && fallback.HasGlyph(r) {
		return true
	}
	return false
}

func nfkdRenderable(r rune, bdf *BDFFont, fallback glyphChecker) (string, bool) {
	decomposed := norm.NFKD.String(string(r))
	if decomposed == string(r) {
		return "", false
	}
	var b strings.Builder
	hasGraphic := false
	for _, dr := range decomposed {
		if unicode.Is(unicode.Mn, dr) || isIgnoredZeroWidth(dr) {
			continue
		}
		if dr == ' ' {
			b.WriteByte(' ')
			continue
		}
		if folded, ok := foldSpecialRune(dr); ok {
			b.WriteString(folded)
			hasGraphic = true
			continue
		}
		if canRenderRune(dr, bdf, fallback) {
			b.WriteRune(dr)
			hasGraphic = true
		}
	}
	if !hasGraphic {
		return "", false
	}
	return b.String(), true
}

func isIgnoredZeroWidth(r rune) bool {
	switch r {
	case '\ufe0e', '\ufe0f', '\u200b', '\u200c', '\u200d', '\ufeff', '\u2060':
		return true
	}
	return false
}

func foldPunctRune(r rune) (string, bool) {
	switch r {
	// Curly quotes and primes.
	case '\u2018', '\u2019', '\u201a', '\u201b', '\u2032':
		return "'", true
	case '\u201c', '\u201d', '\u201e', '\u201f', '\u2033':
		return "\"", true
	// Typographic dashes (escaped code points; never literal em-dash).
	case '\u2014':
		return "--", true
	case '\u2013', '\u2012', '\u2010', '\u2011', '\u2212':
		return "-", true
	// Ellipsis and bullets.
	case '\u2026':
		return "...", true
	case '\u2022', '\u2023', '\u25e6', '\u2043', '\u25aa', '\u25ab', '\u25cf', '\u25cb':
		return "*", true
	}
	return "", false
}

func foldSymbolRune(r rune) (string, bool) {
	switch r {
	// Arrows and comparisons.
	case '\u2192', '\u2794', '\u279c', '\u27a1':
		return "->", true
	case '\u2190', '\u2b05':
		return "<-", true
	case '\u2194':
		return "<->", true
	case '\u21d2':
		return "=>", true
	case '\u21d0':
		return "<=", true
	case '\u2191':
		return "^", true
	case '\u2193':
		return "v", true
	case '\u2264':
		return "<=", true
	case '\u2265':
		return ">=", true
	case '\u2260':
		return "!=", true
	}
	return "", false
}

func foldStatusRune(r rune) (string, bool) {
	switch r {
	// Meaningful status emoji.
	case '\u2705', '\u2714':
		return "[OK]", true
	case '\u274c', '\u2716', '\u274e':
		return "[FAIL]", true
	case '\u26a0':
		return "[WARN]", true
	case '\u2139':
		return "[INFO]", true
	case '\u2757', '\u2755':
		return "[!]", true
	case '\u2753', '\u2754':
		return "[?]", true
	case '\u23f3', '\u231b':
		return "[WAIT]", true
	case '\U0001f6d1':
		return "[STOP]", true
	case '\U0001f504':
		return "[SYNC]", true
	}
	return "", false
}

func foldSpecialRune(r rune) (string, bool) {
	if folded, ok := foldPunctRune(r); ok {
		return folded, true
	}
	if folded, ok := foldSymbolRune(r); ok {
		return folded, true
	}
	return foldStatusRune(r)
}

func foldBoxDrawing(r rune) byte {
	switch r {
	case 0x2500, 0x2501, 0x2504, 0x2505, 0x2508, 0x2509, 0x254c, 0x254d,
		0x2550, 0x2574, 0x2576, 0x2578, 0x257a, 0x257c, 0x257e:
		return '-'
	case 0x2502, 0x2503, 0x250a, 0x250b, 0x254e, 0x254f, 0x2551,
		0x2575, 0x2577, 0x2579, 0x257b, 0x257d, 0x257f:
		return '|'
	default:
		return '+'
	}
}

func isDecorativeEmoji(r rune) bool {
	return (r >= 0x1F300 && r <= 0x1FAFF) ||
		(r >= 0x1F1E6 && r <= 0x1F1FF) ||
		(r >= 0x2600 && r <= 0x27BF)
}
