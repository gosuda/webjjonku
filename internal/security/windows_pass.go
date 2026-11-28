package security

import (
	"fmt"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

var (
	// Fallback fork-bomb detectors for malformed shell lines that fail Bash AST parsing
	// (e.g. `echo "C:\Windows\" && :(){ :|:& };:` or `:(){ :& :; };:`).
	fallbackForkBombPipeRE = regexp.MustCompile(`(?:^|[\s;|&(` + "`" + `])(?:function\s+)?([a-zA-Z_][a-zA-Z0-9_-]*|:)\s*(?:\(\s*\))?\s*[\{\(]\s*([a-zA-Z_][a-zA-Z0-9_-]*|:)\s*\|&?\s*([a-zA-Z_][a-zA-Z0-9_-]*|:)\s*(?:&|;)?\s*;?\s*[\}\)]`)
	fallbackForkBombBgRE   = regexp.MustCompile(`(?:^|[\s;|&(` + "`" + `])(?:function\s+)?([a-zA-Z_][a-zA-Z0-9_-]*|:)\s*(?:\(\s*\))?\s*[\{\(]\s*([a-zA-Z_][a-zA-Z0-9_-]*|:)\s*&\s*([a-zA-Z_][a-zA-Z0-9_-]*|:)\s*(?:&|;)?\s*;?\s*[\}\)]`)
)

var winLeadingKeywords = map[string]bool{
	"!":      true,
	"if":     true,
	"then":   true,
	"else":   true,
	"elif":   true,
	"do":     true,
	"while":  true,
	"until":  true,
	"time":   true,
	"coproc": true,
	"{":      true,
	"}":      true,
	"fi":     true,
	"done":   true,
	"esac":   true,
	"[[":     true,
	"]]":     true,
}

var winCoprocStarters = map[string]bool{
	"{": true, "if": true, "while": true, "until": true,
	"for": true, "select": true, "[[": true, "case": true,
}

func containsFoldASCII(s, needle string) bool {
	if len(needle) == 0 || len(s) < len(needle) {
		return false
	}
	for i := 0; i <= len(s)-len(needle); i++ {
		if strings.EqualFold(s[i:i+len(needle)], needle) {
			return true
		}
	}
	return false
}

func (st *checkState) checkWindowsPass(cmd string, depth int, bashParseFailed bool, mode checkMode) error {
	var candidates []string
	if mode != modeFull {
		// Parent already expanded PowerShell backtick-newline continuations across the full command.
		candidates = []string{cmd}
	} else {
		candidates = expandPSLineContinuations(cmd)
	}
	for _, candidate := range candidates {
		// Windows-pass segments keep recursive cmd/pwsh checks in Windows mode so nested
		// backtick-newline or escaped-quote chains do not fan out into repeated 5-dialect Bash parses.
		// Any inner POSIX shell (sh/bash/eval/env -S) still re-enters modeFull.
		candMode := mode
		if candMode == modeFull {
			candMode = modeWin
		}
		if err := st.checkOuterCmdNestedQuotes(candidate, depth, bashParseFailed, candMode); err != nil {
			return err
		}
		var noEscModes []bool
		switch mode {
		case modeWinNoEscape:
			noEscModes = []bool{true}
		case modeWin:
			noEscModes = []bool{false}
			if strings.Contains(candidate, `\"`) {
				noEscModes = append(noEscModes, true)
			}
		default:
			noEscModes = []bool{false}
			if bashParseFailed && strings.Contains(candidate, `\"`) {
				noEscModes = append(noEscModes, true)
			}
		}
		for _, winNoEscape := range noEscModes {
			if err := checkFallbackForkBomb(candidate, winNoEscape); err != nil {
				return err
			}
			segMode := candMode
			if winNoEscape {
				segMode = modeWinNoEscape
			}
			subMode := segMode
			if mode == modeFull {
				subMode = modeFull
			}
			if err := st.checkDblQuotedSubsts(candidate, depth, winNoEscape, subMode); err != nil {
				return err
			}
			segments := splitWindowsSegments(candidate, bashParseFailed, winNoEscape)
			for _, seg := range segments {
				if err := st.checkWindowsSegment(seg, depth, winNoEscape, segMode); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

const (
	maxDblQuoteSubsts     = 16
	maxOuterCmdCandidates = 16
)

func (st *checkState) checkDblQuotedSubsts(cmd string, depth int, winNoEscape bool, subMode checkMode) error {
	substs, overflow := extractDblQuotedSubsts(cmd, winNoEscape)
	for _, inner := range substs {
		if err := st.checkDepth(inner, depth+1, subMode); err != nil {
			return err
		}
	}
	if overflow {
		return fmt.Errorf("%w: embedded command substitution count exceeded limit (%d)", ErrBlockedCommand, maxDblQuoteSubsts)
	}
	return nil
}

// extractDblQuotedSubsts linearly scans double-quoted spans and unquoted backticks
// (skipping single quotes, ANSI-C quotes, and comments) in a single O(n) pass and extracts
// unescaped `$(...)` (ignoring genuine `$((...))` except nested `$(...)` and backtracking
// `$((...); (...))`) and backtick command substitution bodies for recursive inspection in
// fallback passes. It returns overflow=true when more than maxDblQuoteSubsts substitutions
// are present so callers fail closed.
func extractDblQuotedSubsts(s string, winNoEscape bool) ([]string, bool) {
	if !strings.Contains(s, "$(") && !strings.ContainsRune(s, '`') {
		return nil, false
	}

	type dqKind int
	const (
		dqTop dqKind = iota
		dqDblQuote
		dqCmdSubst
		dqParen
		dqCase
	)
	type dqFrame struct {
		kind            dqKind
		bodyStart       int
		isArithOuter    bool
		isArithInner    bool
		hasSemi         bool
		caseInBody      bool
		caseInPat       bool
		caseSawPatToken bool
		atCmdPos        bool
		afterFuncKw     bool
	}

	stack := []dqFrame{{kind: dqTop, atCmdPos: true}}
	top := func() *dqFrame { return &stack[len(stack)-1] }

	var out []string
	overflow := false
	appendSubst := func(raw string) {
		if strings.TrimSpace(raw) == "" {
			return
		}
		if len(out) >= maxDblQuoteSubsts {
			overflow = true
			return
		}
		out = append(out, raw)
	}

	for i := 0; i < len(s) && !overflow; {
		cur := top()
		ch := s[i]

		switch cur.kind {
		case dqTop:
			if ch == '\'' || (ch == '$' && i+1 < len(s) && s[i+1] == '\'') {
				i = scanQuotedSpan(s, i, winNoEscape)
				continue
			}
			if ch == '#' && (i == 0 || isWinCommentBoundary(s[i-1])) {
				for i < len(s) && s[i] != '\n' {
					i++
				}
				continue
			}
			if !winNoEscape && ch == '\\' && i+1 < len(s) {
				i += 2
				continue
			}
			if ch == '`' {
				if i+1 < len(s) && (s[i+1] == '\n' || s[i+1] == '\r') {
					i++
					continue
				}
				end := scanBacktickSpan(s, i+1, winNoEscape)
				if end > i+1 {
					rawInner := s[i+1 : end-1]
					if !winNoEscape && strings.ContainsRune(rawInner, '\\') {
						rawInner = unescapeUnquotedBacktick(rawInner)
					}
					appendSubst(rawInner)
					i = end
					continue
				}
				i++
				continue
			}
			if ch == '"' {
				stack = append(stack, dqFrame{kind: dqDblQuote, bodyStart: i + 1})
				i++
				continue
			}
			i++
			continue

		case dqDblQuote:
			if !winNoEscape && ch == '\\' && i+1 < len(s) {
				if s[i+1] == '"' && isQuotedWindowsPath(s[cur.bodyStart:i]) {
					stack = stack[:len(stack)-1]
					i += 2
					continue
				}
				i += 2
				continue
			}
			if winNoEscape && ch == '`' && i+1 < len(s) && s[i+1] == '"' {
				i += 2
				continue
			}
			if ch == '"' {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			if ch == '$' && i+1 < len(s) && s[i+1] == '(' {
				if i+2 < len(s) && s[i+2] == '(' {
					stack = append(stack,
						dqFrame{kind: dqCmdSubst, bodyStart: i + 2, isArithOuter: true, atCmdPos: true},
						dqFrame{kind: dqParen, bodyStart: i + 3, isArithInner: true, atCmdPos: true},
					)
					i += 3
					continue
				}
				stack = append(stack, dqFrame{kind: dqCmdSubst, bodyStart: i + 2, atCmdPos: true})
				i += 2
				continue
			}
			if ch == '`' {
				if i+1 < len(s) && (s[i+1] == '\n' || s[i+1] == '\r') {
					i++
					continue
				}
				end := scanBacktickSpan(s, i+1, winNoEscape)
				if end > i+1 {
					rawInner := s[i+1 : end-1]
					if !winNoEscape && strings.ContainsRune(rawInner, '\\') {
						rawInner = unescapeDblQuoteLit(rawInner)
					}
					appendSubst(rawInner)
					i = end
					continue
				}
				i++
				continue
			}
			i++
			continue

		default: // dqCmdSubst, dqParen, dqCase
			if !winNoEscape && ch == '\\' && i+1 < len(s) {
				if cur.kind == dqCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				i += 2
				continue
			}
			if winNoEscape && ch == '`' && i+1 < len(s) && s[i+1] == '"' {
				if cur.kind == dqCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				i += 2
				continue
			}
			if ch == '\'' || (ch == '$' && i+1 < len(s) && s[i+1] == '\'') {
				if cur.kind == dqCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				i = scanQuotedSpan(s, i, winNoEscape)
				continue
			}
			if ch == '#' && (i == 0 || isWinCommentBoundary(s[i-1])) {
				for i < len(s) && s[i] != '\n' {
					i++
				}
				continue
			}
			if isWinSpace(ch) {
				if ch == '\n' || ch == '\r' {
					cur.atCmdPos = true
					cur.afterFuncKw = false
				}
				i++
				continue
			}
			if ch == '"' {
				if cur.kind == dqCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				stack = append(stack, dqFrame{kind: dqDblQuote, bodyStart: i + 1})
				i++
				continue
			}
			if ch == '`' {
				if i+1 < len(s) && (s[i+1] == '\n' || s[i+1] == '\r') {
					i++
					continue
				}
				if cur.kind == dqCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				end := scanBacktickSpan(s, i+1, winNoEscape)
				if end > i+1 {
					rawInner := s[i+1 : end-1]
					if !winNoEscape && strings.ContainsRune(rawInner, '\\') {
						rawInner = unescapeUnquotedBacktick(rawInner)
					}
					appendSubst(rawInner)
					i = end
					continue
				}
				i++
				continue
			}
			if ch == '$' && i+1 < len(s) && s[i+1] == '(' {
				if cur.kind == dqCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				if i+2 < len(s) && s[i+2] == '(' {
					stack = append(stack,
						dqFrame{kind: dqCmdSubst, bodyStart: i + 2, isArithOuter: true, atCmdPos: true},
						dqFrame{kind: dqParen, bodyStart: i + 3, isArithInner: true, atCmdPos: true},
					)
					i += 3
					continue
				}
				stack = append(stack, dqFrame{kind: dqCmdSubst, bodyStart: i + 2, atCmdPos: true})
				i += 2
				continue
			}
			if ch == ';' {
				if cur.kind == dqCase && cur.caseInBody && !cur.caseInPat && i+1 < len(s) && (s[i+1] == ';' || s[i+1] == '&') {
					if s[i+1] == ';' && i+2 < len(s) && s[i+2] == '&' {
						i += 3
					} else {
						i += 2
					}
					cur.caseInPat = true
					cur.caseSawPatToken = false
					cur.atCmdPos = true
					cur.afterFuncKw = false
					continue
				}
				if cur.kind == dqParen {
					cur.hasSemi = true
				}
				cur.atCmdPos = true
				cur.afterFuncKw = false
				i++
				continue
			}
			if ch == '&' || ch == '|' || ch == '{' {
				if cur.kind == dqCase && cur.caseInBody && cur.caseInPat && ch == '|' {
					i++
					continue
				}
				cur.atCmdPos = true
				cur.afterFuncKw = false
				i++
				continue
			}
			if ch == '}' {
				cur.atCmdPos = true
				cur.afterFuncKw = false
				i++
				continue
			}
			if ch == '(' {
				if cur.kind == dqCase && cur.caseInBody && cur.caseInPat && !cur.caseSawPatToken {
					i++
					continue
				}
				stack = append(stack, dqFrame{kind: dqParen, bodyStart: i + 1, atCmdPos: true})
				i++
				continue
			}
			if ch == ')' {
				if cur.kind == dqCase {
					if cur.caseInBody && cur.caseInPat && cur.caseSawPatToken {
						cur.caseInPat = false
						cur.caseSawPatToken = false
						cur.atCmdPos = true
						i++
						continue
					}
					stack = stack[:len(stack)-1]
					continue
				}
				popped := *cur
				stack = stack[:len(stack)-1]
				if popped.kind == dqParen {
					if popped.isArithInner && (i+1 >= len(s) || s[i+1] != ')' || popped.hasSemi) {
						if parent := top(); parent.kind == dqCmdSubst && parent.isArithOuter {
							parent.isArithOuter = false
						}
					}
					if popped.bodyStart == i {
						top().atCmdPos = true
					}
					i++
					continue
				}
				if popped.kind == dqCmdSubst && !popped.isArithOuter {
					appendSubst(s[popped.bodyStart:i])
				}
				i++
				continue
			}

			wordStart := i
			for i < len(s) && !isRewriteWordBreak(s[i]) {
				i++
			}
			if i == wordStart {
				i++
				continue
			}
			word := s[wordStart:i]

			if cur.kind == dqCase {
				if word == "]]" {
					stack = stack[:len(stack)-1]
					top().atCmdPos = true
					continue
				}
				if !cur.caseInBody {
					if word == "in" {
						cur.caseInBody = true
						cur.caseInPat = true
						cur.caseSawPatToken = false
					}
					continue
				}
				if cur.caseInPat {
					if word == "esac" && !cur.caseSawPatToken {
						stack = stack[:len(stack)-1]
						top().atCmdPos = true
						continue
					}
					cur.caseSawPatToken = true
					continue
				}
				if word == "esac" {
					stack = stack[:len(stack)-1]
					top().atCmdPos = true
					continue
				}
			}

			if cur.afterFuncKw {
				cur.afterFuncKw = false
				cur.atCmdPos = true
				continue
			}
			if cur.atCmdPos && word == "case" {
				cur.atCmdPos = false
				stack = append(stack, dqFrame{kind: dqCase, atCmdPos: false})
				continue
			}
			if cur.atCmdPos && word == "function" {
				cur.afterFuncKw = true
				cur.atCmdPos = false
				continue
			}
			switch word {
			case "if", "then", "elif", "else", "do", "while", "until", "!", "time", "coproc", "]]":
				cur.atCmdPos = true
			default:
				cur.atCmdPos = false
			}
		}
	}
	return out, overflow
}

// scanBacktickSpan scans from start (immediately after "`") to the next unescaped "`",
// returning the index immediately after the closing "`", or start if unclosed.
func scanBacktickSpan(s string, start int, winNoEscape bool) int {
	for i := start; i < len(s); {
		if !winNoEscape && s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == '`' {
			return i + 1
		}
		i++
	}
	return start
}

// unescapeUnquotedBacktick unescapes POSIX escapes inside an unquoted backtick span
// (\\, \`, \$, and line continuations), preserving \" verbatim.
func unescapeUnquotedBacktick(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			next := s[i+1]
			if next == '\n' {
				i += 2
				continue
			}
			if next == '\r' && i+2 < len(s) && s[i+2] == '\n' {
				i += 3
				continue
			}
			if next == '$' || next == '`' || next == '\\' {
				out.WriteByte(next)
				i += 2
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func expandPSLineContinuations(cmd string) []string {
	out := []string{cmd}
	if !strings.Contains(cmd, "`\n") && !strings.Contains(cmd, "`\r\n") {
		return out
	}
	joined := strings.ReplaceAll(strings.ReplaceAll(cmd, "`\r\n", ""), "`\n", "")
	if joined != cmd {
		out = append(out, joined)
	}
	spaced := strings.ReplaceAll(strings.ReplaceAll(cmd, "`\r\n", " "), "`\n", " ")
	if spaced != cmd && spaced != joined {
		out = append(out, spaced)
	}
	return out
}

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

func (st *checkState) checkWindowsSegment(seg string, depth int, bashParseFailed bool, mode checkMode) error {
	rawTokens := splitWindowsTokens(seg, bashParseFailed)
	if len(rawTokens) == 0 {
		return nil
	}

	startIdx := findWindowsExecutableStart(rawTokens)
	if startIdx < 0 || startIdx >= len(rawTokens) {
		return nil
	}

	cleaned := stripWinRedirections(rawTokens[startIdx:])
	if len(cleaned) == 0 {
		return nil
	}

	args := make([]decodedArg, len(cleaned))
	for i, raw := range cleaned {
		args[i] = decodeWindowsToken(raw, bashParseFailed)
	}
	return st.checkCallArgs(args, depth, skipLeadingRawTokens(seg, startIdx), mode)
}

func splitWindowsTokens(seg string, winNoEscape bool) []string {
	var tokens []string
	var cur strings.Builder

	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}

	for i := 0; i < len(seg); {
		ch := seg[i]
		if isWinSpace(ch) {
			flush()
			i++
			continue
		}
		if ch == '\'' || ch == '"' || (ch == '$' && i+1 < len(seg) && seg[i+1] == '\'') {
			next := scanQuotedSpan(seg, i, winNoEscape)
			cur.WriteString(seg[i:next])
			i = next
			continue
		}
		// Split glued redirections such as `reboot>/dev/null` or `rm -rf />/dev/null`.
		if (ch == '>' || ch == '<') && cur.Len() > 0 && !isAllDigits(cur.String()) {
			flush()
			cur.WriteByte(ch)
			i++
			continue
		}
		cur.WriteByte(ch)
		i++
	}
	flush()
	return tokens
}

func findWindowsExecutableStart(tokens []string) int {
	i := 0
	for i < len(tokens) {
		raw := tokens[i]
		if isWinStandaloneRedir(raw) {
			i += 2
			continue
		}
		if isWinCombinedRedir(raw) {
			i++
			continue
		}
		if raw == "function" {
			i++
			if i < len(tokens) && tokens[i] != "{" {
				i++
			}
			if i < len(tokens) && tokens[i] == "{" {
				i++
			}
			continue
		}
		if raw == "coproc" {
			i++
			if i+1 < len(tokens) && winCoprocStarters[tokens[i+1]] && !winLeadingKeywords[tokens[i]] {
				i++
			}
			continue
		}
		if raw == "time" {
			if i+1 < len(tokens) && strings.HasPrefix(tokens[i+1], "-") {
				return i
			}
			i++
			continue
		}
		if (raw == "for" || raw == "select") && i+2 < len(tokens) && (tokens[i+2] == "do" || tokens[i+2] == "{") {
			i += 3
			continue
		}
		if winLeadingKeywords[raw] {
			i++
			continue
		}
		if isEnvAssignment(raw) {
			i++
			continue
		}
		return i
	}
	return -1
}

func decodeWindowsToken(raw string, winNoEscape bool) decodedArg {
	arg := decodedArg{
		posix: unquoteWinPosixWord(raw, winNoEscape),
		win:   unquoteWinPreservingWord(raw, winNoEscape),
		raw:   raw,
	}
	if strings.Contains(raw, "${") {
		arg.rmTargets = expandWinRawRMTargets(raw)
	}
	return arg
}

func expandWinRawRMTargets(raw string) []string {
	src := "x " + raw
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(src), "")
	if err != nil || file == nil || len(file.Stmts) != 1 {
		return nil
	}
	call, ok := file.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) != 2 {
		return nil
	}
	return expandRMWordCandidates(call.Args[1], src, 0)
}

func unquoteWinPosixWord(word string, winNoEscape bool) string {
	var out strings.Builder
	out.Grow(len(word))
	for i := 0; i < len(word); {
		ch := word[i]
		if ch == '\'' {
			end := scanQuotedSpan(word, i, winNoEscape)
			innerEnd := end
			if end > i+1 && word[end-1] == '\'' {
				innerEnd = end - 1
			}
			out.WriteString(word[i+1 : innerEnd])
			i = end
			continue
		}
		if ch == '$' && i+1 < len(word) && word[i+1] == '\'' {
			dec, end := decodeAnsiCSpan(word, i+2)
			out.WriteString(dec)
			i = end
			continue
		}
		if ch == '"' {
			bodyStart := i + 1
			end := scanQuotedSpan(word, i, winNoEscape)
			innerEnd := end
			if end > bodyStart && word[end-1] == '"' {
				innerEnd = end - 1
			}
			body := word[bodyStart:innerEnd]
			if winNoEscape || (len(body) > 0 && body[len(body)-1] == '\\' && isQuotedWindowsPath(body[:len(body)-1])) {
				out.WriteString(body)
			} else {
				out.WriteString(unescapeDblQuoteLit(body))
			}
			i = end
			continue
		}
		if ch == '\\' && i+1 < len(word) {
			out.WriteByte(word[i+1])
			i += 2
			continue
		}
		out.WriteByte(ch)
		i++
	}
	return out.String()
}

func unquoteWinPreservingWord(word string, winNoEscape bool) string {
	if !strings.ContainsAny(word, `"'`) {
		return word
	}
	var out strings.Builder
	out.Grow(len(word))
	for i := 0; i < len(word); {
		ch := word[i]
		if ch == '\'' {
			end := scanQuotedSpan(word, i, winNoEscape)
			innerEnd := end
			if end > i+1 && word[end-1] == '\'' {
				innerEnd = end - 1
			}
			out.WriteString(word[i+1 : innerEnd])
			i = end
			continue
		}
		if ch == '$' && i+1 < len(word) && word[i+1] == '\'' {
			dec, end := decodeAnsiCSpan(word, i+2)
			out.WriteString(dec)
			i = end
			continue
		}
		if ch == '"' {
			bodyStart := i + 1
			end := scanQuotedSpan(word, i, winNoEscape)
			innerEnd := end
			if end > bodyStart && word[end-1] == '"' {
				innerEnd = end - 1
			}
			out.WriteString(word[bodyStart:innerEnd])
			i = end
			continue
		}
		out.WriteByte(ch)
		i++
	}
	return out.String()
}

func unquoteWindowsArg(raw string) string {
	if len(raw) >= 2 && ((raw[0] == '"' && raw[len(raw)-1] == '"') || (raw[0] == '\'' && raw[len(raw)-1] == '\'')) {
		return raw[1 : len(raw)-1]
	}
	return raw
}

// checkOuterCmdNestedQuotes detects Windows `cmd /c "..."` or `cmd /k "..."` invocations
// containing nested inner double quotes (e.g. `cmd /c "echo "a&b" & rd /s /q C:\Windows"`).
// Under cmd.exe /c rules, the first `"` and last `"` are stripped verbatim before evaluating
// inner quotes and metacharacters; left-to-right shell quote pairing would otherwise split
// on metacharacters inside inner quotes and hide trailing chained commands.
func (st *checkState) checkOuterCmdNestedQuotes(cmd string, depth int, bashParseFailed bool, recurseMode checkMode) error {
	if !containsFoldASCII(cmd, "cmd") || strings.Count(cmd, `"`) < 4 {
		return nil
	}

	atCmdStart := true
	for i := 0; i < len(cmd); {
		ch := cmd[i]
		if isWinSpace(ch) {
			i++
			continue
		}
		if ch == '#' && (i == 0 || isWinCommentBoundary(cmd[i-1])) {
			for i < len(cmd) && cmd[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '\n' || ch == '\r' || ch == ';' || ch == '&' || ch == '|' || ch == '(' || ch == ')' || ch == '{' || ch == '}' || ch == '`' {
			atCmdStart = true
			i++
			continue
		}
		if atCmdStart {
			if payloads, consumed, ok, overflow := extractOuterCmdNestedQuotePayloads(cmd[i:], bashParseFailed); ok || overflow {
				for _, payload := range payloads {
					if err := st.checkDepth(payload, depth+1, recurseMode); err != nil {
						return err
					}
				}
				if overflow {
					return fmt.Errorf("%w: nested cmd quote candidate count exceeded limit (%d)", ErrBlockedCommand, maxOuterCmdCandidates)
				}
				i += consumed
				atCmdStart = false
				continue
			}
			atCmdStart = false
		}
		if ch == '\'' || (ch == '$' && i+1 < len(cmd) && cmd[i+1] == '\'') {
			i = scanQuotedSpan(cmd, i, bashParseFailed)
			continue
		}
		if ch == '"' {
			end := scanQuotedSpan(cmd, i, bashParseFailed)
			if substPos, ok := findEmbeddedSubstInDblQuote(cmd[i+1:end], bashParseFailed); ok {
				i = i + 1 + substPos
				atCmdStart = true
				continue
			}
			i = end
			continue
		}
		if ch == '\\' && i+1 < len(cmd) && !bashParseFailed {
			i += 2
			continue
		}
		wordStart := i
		for i < len(cmd) && !isOuterCmdWordBreak(cmd[i]) {
			i++
		}
		if i == wordStart {
			i++
			continue
		}
		switch cmd[wordStart:i] {
		case "then", "do", "else", "elif", "if", "while", "until", "]]", "}", "!", "time", "coproc":
			atCmdStart = true
		}
	}
	return nil
}

func isOuterCmdWordBreak(b byte) bool {
	return isWinSpace(b) || b == ';' || b == '&' || b == '|' || b == '(' || b == ')' ||
		b == '{' || b == '}' || b == '`' || b == '"' || b == '\'' || b == '\\' || b == '#'
}

// findEmbeddedSubstInDblQuote locates the first unescaped `$(` (not `$((`) or “ ` “
// inside a double-quoted slice and returns the byte offset immediately after the opener.
func findEmbeddedSubstInDblQuote(body string, winNoEscape bool) (int, bool) {
	for i := 0; i < len(body); {
		if !winNoEscape && body[i] == '\\' && i+1 < len(body) {
			i += 2
			continue
		}
		if body[i] == '$' && i+1 < len(body) && body[i+1] == '(' {
			if i+2 < len(body) && body[i+2] == '(' {
				i += 3
				continue
			}
			return i + 2, true
		}
		if body[i] == '`' {
			return i + 1, true
		}
		i++
	}
	return 0, false
}

func extractOuterCmdNestedQuotePayloads(s string, bashParseFailed bool) (payloads []string, consumed int, ok bool, overflow bool) {
	pos := 0
	// Unwrap leading redirections, env assignments, keywords, and transparent wrappers.
	for pos < len(s) {
		for pos < len(s) && isWinSpace(s[pos]) {
			pos++
		}
		if pos >= len(s) {
			return nil, 0, false, false
		}
		tok, nextPos := readRawToken(s, pos, bashParseFailed)
		if tok == "" {
			return nil, 0, false, false
		}
		if isWinStandaloneRedir(tok) {
			remAfter := skipLeadingRawTokens(s[nextPos:], 1)
			pos = len(s) - len(remAfter)
			continue
		}
		if isWinCombinedRedir(tok) || isEnvAssignment(tok) || (winLeadingKeywords[tok] && tok != "time") {
			pos = nextPos
			continue
		}
		base := argExecutableBasename(decodeWindowsToken(tok, bashParseFailed))
		switch base {
		case "sudo", "doas", "env", "exec", "command", "nohup", "builtin", "time":
			pos = skipWrapperRawPrefix(s, pos, base, bashParseFailed)
			continue
		case "cmd":
			pos = nextPos
			goto foundCmd
		default:
			return nil, 0, false, false
		}
	}
	return nil, 0, false, false

foundCmd:
	for pos < len(s) {
		for pos < len(s) && isWinSpace(s[pos]) {
			pos++
		}
		if pos >= len(s) {
			return nil, 0, false, false
		}
		tokStart := pos
		tok, nextPos := readRawToken(s, pos, bashParseFailed)
		if isWinStandaloneRedir(tok) {
			remAfter := skipLeadingRawTokens(s[nextPos:], 1)
			pos = len(s) - len(remAfter)
			continue
		}
		if isWinCombinedRedir(tok) {
			pos = nextPos
			continue
		}
		if remStart, matched := matchCmdSwitchOffset(tok, tokStart, nextPos); matched {
			rem := s[remStart:]
			leadTrim := len(rem) - len(strings.TrimLeft(rem, " \t"))
			remStart += leadTrim
			rem = rem[leadTrim:]
			cands, innerEnd, ok, overflow := extractBalancedOuterCmdQuotes(rem, bashParseFailed)
			if !ok && !overflow {
				return nil, 0, false, false
			}
			return cands, remStart + innerEnd, ok, overflow
		}
		unq := strings.ToLower(unquoteWindowsArg(tok))
		if strings.HasPrefix(unq, "/") {
			pos = nextPos
			continue
		}
		return nil, 0, false, false
	}
	return nil, 0, false, false
}

func skipWrapperRawPrefix(s string, start int, base string, winNoEscape bool) int {
	_, pos := readRawToken(s, start, winNoEscape)
	var valFlags map[string]bool
	skipAssign := false
	switch base {
	case "sudo":
		valFlags = sudoValueFlags
		skipAssign = true
	case "doas":
		valFlags = doasValueFlags
	case "env":
		valFlags = envValueFlags
		skipAssign = true
	case "exec":
		valFlags = execValueFlags
	case "time":
		valFlags = timeValueFlags
	}
	for pos < len(s) {
		for pos < len(s) && isWinSpace(s[pos]) {
			pos++
		}
		if pos >= len(s) {
			return pos
		}
		tok, nextPos := readRawToken(s, pos, winNoEscape)
		if isWinStandaloneRedir(tok) {
			remAfter := skipLeadingRawTokens(s[nextPos:], 1)
			pos = len(s) - len(remAfter)
			continue
		}
		if isWinCombinedRedir(tok) {
			pos = nextPos
			continue
		}
		dec := unquoteWinPosixWord(tok, winNoEscape)
		if dec == "--" {
			return nextPos
		}
		if dec == "-" {
			pos = nextPos
			continue
		}
		if strings.HasPrefix(dec, "--") {
			pos = nextPos
			if valFlags[dec] {
				remAfter := skipLeadingRawTokens(s[pos:], 1)
				pos = len(s) - len(remAfter)
			}
			continue
		}
		if strings.HasPrefix(dec, "-") && len(dec) > 1 {
			pos = nextPos
			for k := 1; k < len(dec); k++ {
				if valFlags["-"+string(dec[k])] {
					if k == len(dec)-1 {
						remAfter := skipLeadingRawTokens(s[pos:], 1)
						pos = len(s) - len(remAfter)
					}
					break
				}
			}
			continue
		}
		if skipAssign && (isEnvAssignment(tok) || isEnvAssignment(dec)) {
			pos = nextPos
			continue
		}
		return pos
	}
	return pos
}

func matchCmdSwitchOffset(tok string, tokStart, nextPos int) (remStart int, matched bool) {
	if endIdx, ok := findCmdExecSwitchEnd(tok); ok {
		if endIdx == len(tok) {
			return nextPos, true
		}
		return tokStart + endIdx, true
	}
	if len(tok) >= 4 && (tok[0] == '"' || tok[0] == '\'') {
		q := tok[0]
		if closeQ := strings.IndexByte(tok[1:], q); closeQ > 0 {
			inner := tok[1 : 1+closeQ]
			if endIdx, ok := findCmdExecSwitchEnd(inner); ok && endIdx == len(inner) {
				if 1+closeQ+1 == len(tok) {
					return nextPos, true
				}
				return tokStart + 1 + closeQ + 1, true
			}
		}
	}
	return 0, false
}

// extractBalancedOuterCmdQuotes extracts the inner command(s) of a `cmd /c "..."` payload
// containing nested double quotes (>2 quotes), stripping the first `"` and matching closing `"`
// while rejecting cleanly balanced 2-quote outer chains like `cmd /c "echo ok" && echo " && reboot "`.
// It returns overflow=true when more than maxOuterCmdCandidates distinct closing candidates exist
// so callers fail closed.
func extractBalancedOuterCmdQuotes(rem string, bashParseFailed bool) (candidates []string, consumed int, ok bool, overflow bool) {
	if len(rem) < 4 || rem[0] != '"' {
		return nil, 0, false, false
	}

	q2Rel := strings.IndexByte(rem[1:], '"')
	if q2Rel < 0 {
		return nil, 0, false, false
	}
	q2 := q2Rel + 1
	// Reject normal 2-quote `cmd /c "echo ok" && echo " ... "` followed by a cleanly balanced outer chain.
	if q2 > 1 && !isWinSpace(rem[q2-1]) && startsChainedCommandAfterQuote(rem[q2+1:], false) && hasCleanBalancedTailQuotes(rem[q2+1:]) {
		return nil, 0, false, false
	}

	var out []string
	firstConsumed := 0
	quoteCount := 1
	for i := 1; i < len(rem); i++ {
		if rem[i] != '"' {
			continue
		}
		quoteCount++
		if quoteCount < 4 || quoteCount%2 != 0 {
			continue
		}
		// Never terminate an outer cmd payload at a quote preceded by whitespace (inner opener).
		if isWinSpace(rem[i-1]) {
			continue
		}
		tail := rem[i+1:]
		if !isOuterCmdPayloadEnd(tail) {
			continue
		}
		candidate := rem[1:i]
		if !hasUnescapedOrWinPathInnerQuote(candidate) {
			continue
		}
		if firstConsumed == 0 {
			firstConsumed = i + 1
		}
		if len(out) == 0 || out[len(out)-1] != candidate {
			if len(out) >= maxOuterCmdCandidates {
				overflow = true
				break
			}
			out = append(out, candidate)
		}
	}
	if firstConsumed == 0 {
		return nil, 0, false, false
	}
	return out, firstConsumed, true, overflow
}

// hasCleanBalancedTailQuotes reports whether every double-quoted span in tail opens
// on a clean token boundary and closes on a clean token boundary (rejecting mid-word
// attached inner quotes such as `&x" & rd /s /q C:\Windows"` or `&& echo ok" & ...`).
func hasCleanBalancedTailQuotes(tail string) bool {
	for i := 0; i < len(tail); {
		ch := tail[i]
		if ch == '\'' || (ch == '$' && i+1 < len(tail) && tail[i+1] == '\'') {
			i = scanQuotedSpan(tail, i, false)
			continue
		}
		if ch == '"' {
			if i > 0 && !isCleanQuoteOpenBefore(tail[i-1]) {
				return false
			}
			end := scanQuotedSpan(tail, i, false)
			if end <= i+1 || tail[end-1] != '"' {
				return false
			}
			if end < len(tail) && !isCleanQuoteCloseAfter(tail[end]) {
				return false
			}
			i = end
			continue
		}
		i++
	}
	return true
}

func isCleanQuoteOpenBefore(b byte) bool {
	return isWinSpace(b) || b == '=' || b == ':' || b == ',' || b == '(' || b == '{' ||
		b == ';' || b == '&' || b == '|' || b == '>' || b == '<'
}

func isCleanQuoteCloseAfter(b byte) bool {
	return isWinSpace(b) || b == ';' || b == '&' || b == '|' || b == ')' || b == '}' ||
		b == '`' || b == '>' || b == '<' || b == ','
}

func isOuterCmdPayloadEnd(tail string) bool {
	i := skipSpacesAndWinRedirs(tail)
	if i >= len(tail) {
		return true
	}
	if tail[i] == ')' || tail[i] == '}' || tail[i] == '`' {
		return true
	}
	return startsChainedCommandAfterQuote(tail, true)
}

func skipSpacesAndWinRedirs(tail string) int {
	i := 0
	for i < len(tail) && (tail[i] == ' ' || tail[i] == '\t') {
		i++
	}
	for i < len(tail) {
		c := tail[i]
		if c == '\n' || c == '\r' || c == ';' || c == '&' || c == '|' || c == ')' || c == '}' || c == '`' {
			break
		}
		tok, next := readRawToken(tail, i, true)
		if isWinStandaloneRedir(tok) {
			rem := skipLeadingRawTokens(tail[next:], 1)
			i = len(tail) - len(rem)
			continue
		}
		if isWinCombinedRedir(tok) {
			i = next
			for i < len(tail) && (tail[i] == ' ' || tail[i] == '\t') {
				i++
			}
			continue
		}
		break
	}
	return i
}

// startsChainedCommandAfterQuote reports whether tail (immediately following a `"`)
// begins with optional whitespace/redirections, a top-level shell separator
// (&&, ||, ;, |, &, newline), and a following command token. When allowQuotedExec is
// false (used for the 2-quote early-rejection guard), a quoted token after the separator
// is rejected to avoid mistaking inner quotes for a chained command.
func startsChainedCommandAfterQuote(tail string, allowQuotedExec bool) bool {
	i := skipSpacesAndWinRedirs(tail)
	if i >= len(tail) {
		return false
	}
	// Consume separator token.
	switch tail[i] {
	case '\n', '\r', ';':
		i++
	case '&':
		if i+1 < len(tail) && tail[i+1] == '&' {
			i += 2
		} else {
			i++
		}
	case '|':
		if i+1 < len(tail) && (tail[i+1] == '|' || tail[i+1] == '&') {
			i += 2
		} else {
			i++
		}
	default:
		return false
	}
	for i < len(tail) && (tail[i] == ' ' || tail[i] == '\t') {
		i++
	}
	return i < len(tail) && (allowQuotedExec || tail[i] != '"')
}

func hasUnescapedOrWinPathInnerQuote(inner string) bool {
	for i := 0; i < len(inner); i++ {
		if inner[i] != '"' {
			continue
		}
		if i == 0 || inner[i-1] != '\\' {
			return true
		}
		if isQuotedWindowsPath(inner[:i-1]) {
			return true
		}
	}
	return false
}

// extractRawCmdPayload extracts the verbatim command payload passed after `cmd ... /c` or `/k`,
// stripping a single matching outermost `"` pair when present (matching Windows cmd.exe quote
// rules for nested inner-quoted paths such as `cmd /c "rd "C:\Windows\" /s /q"` and
// `cmd /c "rd /s /q "C:\Windows\""`).
func extractRawCmdPayload(rawLine string) (string, bool) {
	s := strings.TrimSpace(rawLine)
	if s == "" {
		return "", false
	}

	tok, pos := readRawToken(s, 0, false)
	if argExecutableBasename(decodeWindowsToken(tok, false)) != "cmd" {
		return "", false
	}

	for pos < len(s) {
		for pos < len(s) && isWinSpace(s[pos]) {
			pos++
		}
		if pos >= len(s) {
			return "", false
		}
		tokStart := pos
		tok, nextPos := readRawToken(s, pos, false)
		if remStart, matched := matchCmdSwitchOffset(tok, tokStart, nextPos); matched {
			rem := strings.TrimSpace(s[remStart:])
			return stripCmdOuterQuotes(rem)
		}
		unq := strings.ToLower(unquoteWindowsArg(tok))
		if strings.HasPrefix(unq, "/") {
			pos = nextPos
			continue
		}
		return "", false
	}
	return "", false
}

func stripCmdOuterQuotes(rem string) (string, bool) {
	if rem == "" {
		return "", false
	}
	if len(rem) >= 2 && rem[0] == '"' && rem[len(rem)-1] == '"' {
		return rem[1 : len(rem)-1], true
	}
	if strings.HasPrefix(rem, "'") || strings.HasPrefix(rem, "$'") {
		return "", false
	}
	return rem, true
}

func readRawToken(s string, start int, winNoEscape bool) (string, int) {
	i := start
	for i < len(s) && !isWinSpace(s[i]) {
		if s[i] == '\'' || s[i] == '"' || (s[i] == '$' && i+1 < len(s) && s[i+1] == '\'') {
			i = scanQuotedSpan(s, i, winNoEscape)
			continue
		}
		i++
	}
	return s[start:i], i
}

func skipLeadingRawTokens(s string, count int) string {
	pos := 0
	for n := 0; n < count && pos < len(s); n++ {
		for pos < len(s) && isWinSpace(s[pos]) {
			pos++
		}
		if pos >= len(s) {
			return ""
		}
		_, pos = readRawToken(s, pos, false)
	}
	for pos < len(s) && isWinSpace(s[pos]) {
		pos++
	}
	return s[pos:]
}

func stripWinRedirections(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); {
		if isWinStandaloneRedir(args[i]) {
			i += 2
			continue
		}
		if isWinCombinedRedir(args[i]) {
			i++
			continue
		}
		out = append(out, args[i])
		i++
	}
	return out
}

func isWinStandaloneRedir(tok string) bool {
	if tok == "" {
		return false
	}
	i := 0
	for i < len(tok) && tok[i] >= '0' && tok[i] <= '9' {
		i++
	}
	switch tok[i:] {
	case ">", ">>", "<", "<<", "<<-", "<<<", "<>", "&>", "&>>", ">|", ">&", "<&":
		return true
	default:
		return false
	}
}

func isWinCombinedRedir(tok string) bool {
	if tok == "" || tok[0] == '\'' || tok[0] == '"' {
		return false
	}
	i := 0
	for i < len(tok) && tok[i] >= '0' && tok[i] <= '9' {
		i++
	}
	if i >= len(tok) {
		return false
	}
	rest := tok[i:]
	return (strings.HasPrefix(rest, ">") || strings.HasPrefix(rest, "<") || strings.HasPrefix(rest, "&>")) && len(rest) > 1
}

func isWinSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func isWinCommentBoundary(b byte) bool {
	return isWinSpace(b) || b == ';' || b == '|' || b == '&' || b == '(' || b == ')' || b == '{' || b == '}'
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}
