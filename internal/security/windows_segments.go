package security

import (
	"fmt"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

func checkFallbackForkBomb(s string, winNoEscape bool) error {
	if !hasFallbackCallSignal(s) {
		return nil
	}
	stripped := stripWindowsQuotedLiterals(s, winNoEscape)
	if err := matchFallbackForkBombREs(stripped); err != nil {
		return err
	}
	if !hasFallbackDeclSignal(stripped) {
		return nil
	}
	if err := checkASTForkBombsInSnippet(stripped); err != nil {
		return err
	}
	// If stripped still contains an earlier syntax error (e.g. unbalanced `(`), also
	// inspect top-level chunks containing `()` or `function` using the exact AST detector.
	return checkFallbackChunks(stripped)
}

func hasFallbackCallSignal(s string) bool {
	return (strings.Contains(s, "(") || strings.Contains(s, "function")) && strings.ContainsAny(s, "&|")
}

func hasFallbackDeclSignal(s string) bool {
	return (strings.Contains(s, "()") || strings.Contains(s, "function")) && strings.ContainsAny(s, "&|")
}

func matchFallbackForkBombREs(stripped string) error {
	for _, re := range []*regexp.Regexp{fallbackForkBombPipeRE, fallbackForkBombBgRE} {
		for _, m := range re.FindAllStringSubmatch(stripped, -1) {
			if m[1] == m[2] && m[2] == m[3] {
				return fmt.Errorf("%w: fork bomb pattern detected", ErrBlockedCommand)
			}
		}
	}
	return nil
}

func checkFallbackChunks(stripped string) error {
	checked := 0
	for _, chunk := range splitTopLevelFallbackChunks(stripped) {
		if !hasFallbackDeclSignal(chunk) {
			continue
		}
		if err := checkASTForkBombsInSnippet(chunk); err != nil {
			return err
		}
		checked++
		if checked >= 8 {
			break
		}
	}
	return nil
}

func checkASTForkBombsInSnippet(snippet string) error {
	file, astSrc, _ := parseBashAST(snippet)
	if file == nil {
		return nil
	}
	var foundErr error
	syntax.Walk(file, func(node syntax.Node) bool {
		if foundErr != nil {
			return false
		}
		if fd, ok := node.(*syntax.FuncDecl); ok {
			if err := checkFuncDeclForkBomb(fd, astSrc); err != nil {
				foundErr = err
				return false
			}
		}
		return true
	})
	return foundErr
}

type fallbackChunkScanner struct {
	s          string
	chunks     []string
	start      int
	braceDepth int
	parenDepth int
	i          int
}

func splitTopLevelFallbackChunks(s string) []string {
	sc := fallbackChunkScanner{s: s}
	for sc.i < len(sc.s) {
		if !sc.adjustFallbackDepth(sc.s[sc.i]) {
			sc.stepFallbackSeparator(sc.s[sc.i])
		}
	}
	sc.flushFallbackChunk(len(sc.s))
	return sc.chunks
}

func (sc *fallbackChunkScanner) flushFallbackChunk(end int) {
	if seg := strings.TrimSpace(sc.s[sc.start:end]); seg != "" {
		sc.chunks = append(sc.chunks, seg)
	}
}

func (sc *fallbackChunkScanner) atFallbackTopLevel() bool {
	return sc.braceDepth == 0 && sc.parenDepth == 0
}

func (sc *fallbackChunkScanner) adjustFallbackDepth(ch byte) bool {
	switch ch {
	case '{':
		sc.braceDepth++
	case '}':
		if sc.braceDepth > 0 {
			sc.braceDepth--
		}
	case '(':
		sc.parenDepth++
	case ')':
		if sc.parenDepth > 0 {
			sc.parenDepth--
		}
	default:
		return false
	}
	sc.i++
	return true
}

func (sc *fallbackChunkScanner) stepFallbackSeparator(ch byte) {
	if ch == '\n' || ch == '\r' || ch == ';' {
		if sc.atFallbackTopLevel() {
			sc.flushFallbackChunk(sc.i)
			sc.start = sc.i + 1
		}
		sc.i++
		return
	}
	if sc.atFallbackTopLevel() && sc.i+1 < len(sc.s) && (ch == '&' || ch == '|') && sc.s[sc.i+1] == ch {
		sc.flushFallbackChunk(sc.i)
		sc.i += 2
		sc.start = sc.i
		return
	}
	sc.i++
}

func stripWindowsQuotedLiterals(s string, winNoEscape bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		ch := s[i]
		if ch == '\'' || ch == '"' || (ch == '$' && i+1 < len(s) && s[i+1] == '\'') {
			i = scanQuotedSpan(s, i, winNoEscape)
			b.WriteByte(' ')
			continue
		}
		if ch == '#' && (i == 0 || isWinCommentBoundary(s[i-1])) {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}
		b.WriteByte(ch)
		i++
	}
	return b.String()
}

// scanQuotedSpan scans a single-quoted ('...'), ANSI-C ($'...'), or double-quoted ("...")
// span starting at start and returns the index immediately after its closing quote.
// When winNoEscape is true (after Bash parsing failed), double quotes follow Windows/PowerShell
// no-backslash-escape rules (closing on any `"` including after `\`). When winNoEscape is false,
// `\"` closes the span ONLY when the interior starts with a Windows drive or root-relative path,
// preventing false positives on POSIX escaped quotes.
func scanQuotedSpan(s string, start int, winNoEscape bool) int {
	if start >= len(s) {
		return len(s)
	}
	if s[start] == '\'' {
		return scanSingleQuotedSpan(s, start)
	}
	if s[start] == '$' && start+1 < len(s) && s[start+1] == '\'' {
		_, next := decodeAnsiCSpan(s, start+2)
		return next
	}
	if s[start] == '"' {
		return scanDoubleQuotedSpan(s, start, winNoEscape)
	}
	return start + 1
}

func scanSingleQuotedSpan(s string, start int) int {
	for i := start + 1; i < len(s); i++ {
		if s[i] == '\'' {
			return i + 1
		}
	}
	return len(s)
}

func scanDoubleQuotedSpan(s string, start int, winNoEscape bool) int {
	bodyStart := start + 1
	for i := bodyStart; i < len(s); {
		if !winNoEscape && s[i] == '\\' && i+1 < len(s) {
			if s[i+1] == '"' && isQuotedWindowsPath(s[bodyStart:i]) {
				return i + 2
			}
			i += 2
			continue
		}
		if s[i] == '"' {
			return i + 1
		}
		i++
	}
	return len(s)
}

// isQuotedWindowsPath reports whether body (the double-quoted content preceding `\"`)
// represents a Windows drive path (`C:`, `C:\Windows`) or root-relative/UNC path
// (`\Windows`, `\\server\share`) whose trailing backslash is a directory separator.
func isQuotedWindowsPath(body string) bool {
	if len(body) >= 2 && isASCIIAlpha(body[0]) && body[1] == ':' {
		return len(body) == 2 || body[2] == '\\' || body[2] == '/'
	}
	if len(body) >= 2 && body[0] == '\\' && isASCIIAlpha(body[1]) {
		return true
	}
	if len(body) >= 3 && body[0] == '\\' && body[1] == '\\' && isASCIIAlpha(body[2]) {
		return true
	}
	return false
}

type windowsSegmentScanner struct {
	s               string
	splitBraces     bool
	winNoEscape     bool
	segments        []string
	cur             strings.Builder
	inDoubleBracket bool
	i               int
}

func splitWindowsSegments(s string, splitBraces bool, winNoEscape bool) []string {
	sc := windowsSegmentScanner{s: s, splitBraces: splitBraces, winNoEscape: winNoEscape}
	for sc.i < len(sc.s) {
		if !sc.stepWindowsSegment() {
			sc.cur.WriteByte(sc.s[sc.i])
			sc.i++
		}
	}
	sc.flushWindowsSegment()
	return sc.segments
}

func (sc *windowsSegmentScanner) flushWindowsSegment() {
	if trimmed := strings.TrimSpace(sc.cur.String()); trimmed != "" {
		sc.segments = append(sc.segments, trimmed)
	}
	sc.cur.Reset()
}

func (sc *windowsSegmentScanner) stepWindowsSegment() bool {
	if sc.scanWindowsQuoted() {
		return true
	}
	if sc.scanWindowsComment() {
		return true
	}
	if sc.scanWindowsBracketOpen() {
		return true
	}
	if sc.scanWindowsBracketClose() {
		return true
	}
	if sc.scanWindowsSeparator() {
		return true
	}
	if sc.scanWindowsAmpersand() {
		return true
	}
	if sc.scanWindowsPipe() {
		return true
	}
	return sc.scanWindowsBrace()
}

func (sc *windowsSegmentScanner) scanWindowsQuoted() bool {
	ch := sc.s[sc.i]
	if ch == '\'' || ch == '"' || (ch == '$' && sc.i+1 < len(sc.s) && sc.s[sc.i+1] == '\'') {
		next := scanQuotedSpan(sc.s, sc.i, sc.winNoEscape)
		sc.cur.WriteString(sc.s[sc.i:next])
		sc.i = next
		return true
	}
	return false
}

func (sc *windowsSegmentScanner) scanWindowsComment() bool {
	ch := sc.s[sc.i]
	if ch == '#' && (sc.i == 0 || isWinCommentBoundary(sc.s[sc.i-1])) {
		for sc.i < len(sc.s) && sc.s[sc.i] != '\n' {
			sc.i++
		}
		return true
	}
	return false
}

func (sc *windowsSegmentScanner) scanWindowsBracketOpen() bool {
	ch := sc.s[sc.i]
	if ch == '[' && sc.i+1 < len(sc.s) && sc.s[sc.i+1] == '[' && isWinTokenBoundaryBefore(sc.s, sc.i) && isWinTokenBoundaryAfter(sc.s, sc.i+2) {
		if isOnlyLeadingKeywords(sc.cur.String()) {
			sc.inDoubleBracket = true
		}
		sc.cur.WriteString("[[")
		sc.i += 2
		return true
	}
	return false
}

func (sc *windowsSegmentScanner) scanWindowsBracketClose() bool {
	ch := sc.s[sc.i]
	if sc.inDoubleBracket && ch == ']' && sc.i+1 < len(sc.s) && sc.s[sc.i+1] == ']' && isWinTokenBoundaryBefore(sc.s, sc.i) && isWinTokenBoundaryAfter(sc.s, sc.i+2) {
		sc.flushWindowsSegment()
		sc.inDoubleBracket = false
		sc.i += 2
		return true
	}
	return false
}

func (sc *windowsSegmentScanner) scanWindowsSeparator() bool {
	ch := sc.s[sc.i]
	if ch == '\n' || ch == '\r' || ch == ';' || ch == '(' || ch == ')' {
		sc.flushWindowsSegment()
		sc.i++
		return true
	}
	return false
}

func (sc *windowsSegmentScanner) scanWindowsAmpersand() bool {
	ch := sc.s[sc.i]
	if ch != '&' {
		return false
	}
	// Preserve fd redirections (>&1, <&0, &>, &>>).
	if (sc.i > 0 && (sc.s[sc.i-1] == '>' || sc.s[sc.i-1] == '<')) || (sc.i+1 < len(sc.s) && sc.s[sc.i+1] == '>') {
		sc.cur.WriteByte(ch)
		sc.i++
		return true
	}
	sc.flushWindowsSegment()
	if sc.i+1 < len(sc.s) && sc.s[sc.i+1] == '&' {
		sc.i += 2
	} else {
		sc.i++
	}
	return true
}

func (sc *windowsSegmentScanner) scanWindowsPipe() bool {
	ch := sc.s[sc.i]
	if ch != '|' {
		return false
	}
	// Preserve clobber redirection (>|).
	if sc.i > 0 && sc.s[sc.i-1] == '>' {
		sc.cur.WriteByte(ch)
		sc.i++
		return true
	}
	sc.flushWindowsSegment()
	if sc.i+1 < len(sc.s) && (sc.s[sc.i+1] == '|' || sc.s[sc.i+1] == '&') {
		sc.i += 2
	} else {
		sc.i++
	}
	return true
}

func (sc *windowsSegmentScanner) scanWindowsBrace() bool {
	ch := sc.s[sc.i]
	if !sc.splitBraces || (ch != '{' && ch != '}') {
		return false
	}
	prevOK := sc.i == 0 || isWinSpace(sc.s[sc.i-1]) || strings.ContainsRune(";|&()", rune(sc.s[sc.i-1]))
	nextOK := sc.i+1 >= len(sc.s) || isWinSpace(sc.s[sc.i+1]) || strings.ContainsRune(";|&()", rune(sc.s[sc.i+1]))
	if prevOK && nextOK {
		sc.flushWindowsSegment()
		sc.i++
		return true
	}
	return false
}

func isWinTokenBoundaryBefore(s string, pos int) bool {
	if pos <= 0 {
		return true
	}
	prev := s[pos-1]
	return isWinSpace(prev) || strings.ContainsRune(";|&(){}", rune(prev))
}

func isWinTokenBoundaryAfter(s string, pos int) bool {
	if pos >= len(s) {
		return true
	}
	next := s[pos]
	return isWinSpace(next) || strings.ContainsRune(";|&(){}", rune(next))
}

func isOnlyLeadingKeywords(prefix string) bool {
	fields := strings.Fields(prefix)
	prevTime := false
	for _, f := range fields {
		if prevTime && (f == "-p" || f == "--") {
			prevTime = false
			continue
		}
		if !winLeadingKeywords[f] {
			return false
		}
		prevTime = f == "time"
	}
	return true
}
