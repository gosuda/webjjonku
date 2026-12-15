package security

import (
	"strings"
)

func extractTopLevelSubstSnippets(body string, initInDbl bool) []string {
	if !strings.Contains(body, "$(") && !strings.ContainsRune(body, '`') {
		return nil
	}
	type sKind int
	const (
		sTop sKind = iota
		sDblQuote
		sParamExp
		sCmdSubst
		sParen
		sCase
	)
	type sFrame struct {
		kind            sKind
		start           int
		inDbl           bool
		caseInBody      bool
		caseInPat       bool
		caseSawPatToken bool
		atCmdPos        bool
	}
	stack := []sFrame{{kind: sTop}}
	top := func() *sFrame { return &stack[len(stack)-1] }
	cmdSubstDepth := 0
	dblQuoteDepth := 0
	if initInDbl {
		dblQuoteDepth = 1
	}

	var out []string
	emitBacktick := func(raw string) {
		if cmdSubstDepth != 0 {
			return
		}
		if dblQuoteDepth > 0 {
			out = append(out, `"`+raw+`"`)
		} else {
			out = append(out, raw)
		}
	}

	for i := 0; i < len(body); {
		cur := top()
		ch := body[i]

		switch cur.kind {
		case sDblQuote:
			if ch == '\\' && i+1 < len(body) {
				i += 2
				continue
			}
			if ch == '"' {
				stack = stack[:len(stack)-1]
				dblQuoteDepth--
				i++
				continue
			}
			if ch == '$' && i+1 < len(body) {
				if body[i+1] == '{' {
					stack = append(stack, sFrame{kind: sParamExp, start: i, inDbl: true})
					i += 2
					continue
				}
				if body[i+1] == '(' {
					if i+2 < len(body) && body[i+2] == '(' {
						stack = append(stack, sFrame{kind: sParen, start: i + 1}, sFrame{kind: sParen, start: i + 2})
						i += 3
						continue
					}
					stack = append(stack, sFrame{kind: sCmdSubst, start: i, atCmdPos: true})
					cmdSubstDepth++
					i += 2
					continue
				}
			}
			if ch == '`' {
				end := scanBacktickSpan(body, i+1, false)
				if end > i+1 {
					emitBacktick(body[i:end])
					i = end
					continue
				}
				i++
				continue
			}
			i++
			continue

		case sParamExp:
			if ch == '\\' && i+1 < len(body) {
				i += 2
				continue
			}
			if !cur.inDbl && (ch == '\'' || (ch == '$' && i+1 < len(body) && body[i+1] == '\'')) {
				i = scanQuotedSpan(body, i, false)
				continue
			}
			if ch == '"' {
				stack = append(stack, sFrame{kind: sDblQuote, start: i})
				dblQuoteDepth++
				i++
				continue
			}
			if ch == '`' {
				end := scanBacktickSpan(body, i+1, false)
				if end > i+1 {
					emitBacktick(body[i:end])
					i = end
					continue
				}
				i++
				continue
			}
			if ch == '$' && i+1 < len(body) {
				if body[i+1] == '{' {
					stack = append(stack, sFrame{kind: sParamExp, start: i, inDbl: cur.inDbl})
					i += 2
					continue
				}
				if body[i+1] == '(' {
					if i+2 < len(body) && body[i+2] == '(' {
						stack = append(stack, sFrame{kind: sParen, start: i + 1}, sFrame{kind: sParen, start: i + 2})
						i += 3
						continue
					}
					stack = append(stack, sFrame{kind: sCmdSubst, start: i, atCmdPos: true})
					cmdSubstDepth++
					i += 2
					continue
				}
			}
			if ch == '}' {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			i++
			continue
		}

		// sTop, sCmdSubst, sParen, sCase.
		if ch == '\\' && i+1 < len(body) {
			if cur.kind == sCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			i += 2
			continue
		}
		if ch == '\'' || (ch == '$' && i+1 < len(body) && body[i+1] == '\'') {
			if cur.kind == sCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			i = scanQuotedSpan(body, i, false)
			continue
		}
		if ch == '"' {
			if cur.kind == sCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			stack = append(stack, sFrame{kind: sDblQuote, start: i})
			dblQuoteDepth++
			i++
			continue
		}
		if ch == '`' {
			if cur.kind == sCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			end := scanBacktickSpan(body, i+1, false)
			if end > i+1 {
				emitBacktick(body[i:end])
				i = end
				continue
			}
			i++
			continue
		}
		if ch == '#' && cmdSubstDepth > 0 && (i == 0 || isWinCommentBoundary(body[i-1])) {
			for i < len(body) && body[i] != '\n' {
				i++
			}
			continue
		}
		if isWinSpace(ch) {
			if ch == '\n' || ch == '\r' {
				cur.atCmdPos = true
			}
			i++
			continue
		}
		if ch == '$' && i+1 < len(body) {
			if body[i+1] == '{' {
				if cur.kind == sCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				stack = append(stack, sFrame{kind: sParamExp, start: i})
				i += 2
				continue
			}
			if body[i+1] == '(' {
				if cur.kind == sCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				if i+2 < len(body) && body[i+2] == '(' {
					stack = append(stack, sFrame{kind: sParen, start: i + 1}, sFrame{kind: sParen, start: i + 2})
					i += 3
					continue
				}
				stack = append(stack, sFrame{kind: sCmdSubst, start: i, atCmdPos: true})
				cmdSubstDepth++
				i += 2
				continue
			}
		}
		if ch == ';' {
			if cur.kind == sCase && cur.caseInBody && !cur.caseInPat && i+1 < len(body) && (body[i+1] == ';' || body[i+1] == '&') {
				if body[i+1] == ';' && i+2 < len(body) && body[i+2] == '&' {
					i += 3
				} else {
					i += 2
				}
				cur.caseInPat = true
				cur.caseSawPatToken = false
				cur.atCmdPos = true
				continue
			}
			cur.atCmdPos = true
			i++
			continue
		}
		if ch == '&' || ch == '|' || ch == '{' || ch == '}' {
			if cur.kind == sCase && cur.caseInBody && cur.caseInPat && ch == '|' {
				i++
				continue
			}
			cur.atCmdPos = true
			i++
			continue
		}
		if ch == '(' {
			if cur.kind == sCase && cur.caseInBody && cur.caseInPat && !cur.caseSawPatToken {
				i++
				continue
			}
			if cur.kind != sTop {
				stack = append(stack, sFrame{kind: sParen, start: i, atCmdPos: true})
			}
			i++
			continue
		}
		if ch == ')' {
			if cur.kind == sCase {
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
			if cur.kind == sParen {
				popped := *cur
				stack = stack[:len(stack)-1]
				if popped.start == i-1 {
					top().atCmdPos = true
				}
			} else if cur.kind == sCmdSubst {
				popped := *cur
				stack = stack[:len(stack)-1]
				cmdSubstDepth--
				if cmdSubstDepth == 0 {
					out = append(out, body[popped.start:i+1])
				}
			}
			i++
			continue
		}

		if cmdSubstDepth == 0 {
			i++
			continue
		}

		wordStart := i
		for i < len(body) && !isRewriteWordBreak(body[i]) {
			i++
		}
		if i == wordStart {
			i++
			continue
		}
		word := body[wordStart:i]

		if cur.kind == sCase {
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

		if cur.atCmdPos && word == "case" {
			cur.atCmdPos = false
			stack = append(stack, sFrame{kind: sCase, atCmdPos: false})
			continue
		}
		switch word {
		case "if", "then", "elif", "else", "do", "while", "until", "!", "time", "coproc", "]]":
			cur.atCmdPos = true
		default:
			cur.atCmdPos = false
		}
	}
	return out
}

func isRewriteWordBreak(b byte) bool {
	return isWinSpace(b) || b == ';' || b == '&' || b == '|' || b == '(' || b == ')' ||
		b == '{' || b == '}' || b == '"' || b == '\'' || b == '\\' || b == '$' || b == '#' || b == '`'
}

func canStartSubshellAt(s string, pos int) bool {
	if pos == 0 {
		return true
	}
	prev := s[pos-1]
	return isWinSpace(prev) || prev == ';' || prev == '|' || prev == '&' || prev == '(' || prev == ')' || prev == '{' || prev == '!' || prev == '`'
}

func isPrecededByForKeyword(s string, pos int) bool {
	j := pos - 1
	for j >= 0 && isWinSpace(s[j]) {
		j--
	}
	if j < 2 || s[j-2:j+1] != "for" {
		return false
	}
	if j-3 < 0 {
		return true
	}
	prev := s[j-3]
	return isWinSpace(prev) || prev == ';' || prev == '|' || prev == '&' || prev == '(' || prev == '{' || prev == '!' || prev == '`'
}
