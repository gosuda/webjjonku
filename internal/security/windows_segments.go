package security

import (
	"fmt"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

func checkFallbackForkBomb(s string, winNoEscape bool) error {
	if (!strings.Contains(s, "(") && !strings.Contains(s, "function")) || !strings.ContainsAny(s, "&|") {
		return nil
	}
	stripped := stripWindowsQuotedLiterals(s, winNoEscape)
	for _, re := range []*regexp.Regexp{fallbackForkBombPipeRE, fallbackForkBombBgRE} {
		for _, m := range re.FindAllStringSubmatch(stripped, -1) {
			if m[1] == m[2] && m[2] == m[3] {
				return fmt.Errorf("%w: fork bomb pattern detected", ErrBlockedCommand)
			}
		}
	}
	if (!strings.Contains(stripped, "()") && !strings.Contains(stripped, "function")) || !strings.ContainsAny(stripped, "&|") {
		return nil
	}
	if err := checkASTForkBombsInSnippet(stripped); err != nil {
		return err
	}
	// If stripped still contains an earlier syntax error (e.g. unbalanced `(`), also
	// inspect top-level chunks containing `()` or `function` using the exact AST detector.
	checked := 0
	for _, chunk := range splitTopLevelFallbackChunks(stripped) {
		if (!strings.Contains(chunk, "()") && !strings.Contains(chunk, "function")) || !strings.ContainsAny(chunk, "&|") {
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

func splitTopLevelFallbackChunks(s string) []string {
	var chunks []string
	start := 0
	braceDepth := 0
	parenDepth := 0
	flush := func(end int) {
		if seg := strings.TrimSpace(s[start:end]); seg != "" {
			chunks = append(chunks, seg)
		}
	}
	for i := 0; i < len(s); {
		ch := s[i]
		switch ch {
		case '{':
			braceDepth++
			i++
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
			i++
		case '(':
			parenDepth++
			i++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
			i++
		case '\n', '\r', ';':
			if braceDepth == 0 && parenDepth == 0 {
				flush(i)
				start = i + 1
			}
			i++
		case '&':
			if braceDepth == 0 && parenDepth == 0 && i+1 < len(s) && s[i+1] == '&' {
				flush(i)
				i += 2
				start = i
				continue
			}
			i++
		case '|':
			if braceDepth == 0 && parenDepth == 0 && i+1 < len(s) && s[i+1] == '|' {
				flush(i)
				i += 2
				start = i
				continue
			}
			i++
		default:
			i++
		}
	}
	flush(len(s))
	return chunks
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
		for i := start + 1; i < len(s); i++ {
			if s[i] == '\'' {
				return i + 1
			}
		}
		return len(s)
	}
	if s[start] == '$' && start+1 < len(s) && s[start+1] == '\'' {
		_, next := decodeAnsiCSpan(s, start+2)
		return next
	}
	if s[start] == '"' {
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
	return start + 1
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

func splitWindowsSegments(s string, splitBraces bool, winNoEscape bool) []string {
	var segments []string
	var cur strings.Builder
	inDoubleBracket := false

	flush := func() {
		if trimmed := strings.TrimSpace(cur.String()); trimmed != "" {
			segments = append(segments, trimmed)
		}
		cur.Reset()
	}

	for i := 0; i < len(s); {
		ch := s[i]
		if ch == '\'' || ch == '"' || (ch == '$' && i+1 < len(s) && s[i+1] == '\'') {
			next := scanQuotedSpan(s, i, winNoEscape)
			cur.WriteString(s[i:next])
			i = next
			continue
		}
		if ch == '#' && (i == 0 || isWinCommentBoundary(s[i-1])) {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '[' && i+1 < len(s) && s[i+1] == '[' && isWinTokenBoundaryBefore(s, i) && isWinTokenBoundaryAfter(s, i+2) {
			if isOnlyLeadingKeywords(cur.String()) {
				inDoubleBracket = true
			}
			cur.WriteString("[[")
			i += 2
			continue
		}
		if inDoubleBracket && ch == ']' && i+1 < len(s) && s[i+1] == ']' && isWinTokenBoundaryBefore(s, i) && isWinTokenBoundaryAfter(s, i+2) {
			flush()
			inDoubleBracket = false
			i += 2
			continue
		}
		if ch == '\n' || ch == '\r' || ch == ';' || ch == '(' || ch == ')' {
			flush()
			i++
			continue
		}
		if ch == '&' {
			// Preserve fd redirections (>&1, <&0, &>, &>>).
			if (i > 0 && (s[i-1] == '>' || s[i-1] == '<')) || (i+1 < len(s) && s[i+1] == '>') {
				cur.WriteByte(ch)
				i++
				continue
			}
			flush()
			if i+1 < len(s) && s[i+1] == '&' {
				i += 2
			} else {
				i++
			}
			continue
		}
		if ch == '|' {
			// Preserve clobber redirection (>|).
			if i > 0 && s[i-1] == '>' {
				cur.WriteByte(ch)
				i++
				continue
			}
			flush()
			if i+1 < len(s) && (s[i+1] == '|' || s[i+1] == '&') {
				i += 2
			} else {
				i++
			}
			continue
		}
		if splitBraces && (ch == '{' || ch == '}') {
			prevOK := i == 0 || isWinSpace(s[i-1]) || strings.ContainsRune(";|&()", rune(s[i-1]))
			nextOK := i+1 >= len(s) || isWinSpace(s[i+1]) || strings.ContainsRune(";|&()", rune(s[i+1]))
			if prevOK && nextOK {
				flush()
				i++
				continue
			}
		}
		cur.WriteByte(ch)
		i++
	}
	flush()
	return segments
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
