package security

import (
	"fmt"
	"strings"
)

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
