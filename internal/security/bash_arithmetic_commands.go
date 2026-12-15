package security

import (
	"slices"
	"strings"
)

// neutralizeNonForArithmCmds replaces outermost non-for `(( ... ))` arithmetic commands
// and `$(( ... ))` arithmetic expansions (closing at `))` with no top-level `;`) with
// `( true <preserved substs> )` or `$( true <preserved substs> )` so LangBash can parse
// trailing commands even when an invalid arithmetic expression fails strict AST parsing.
func neutralizeNonForArithmCmds(cmd string) (string, bool) {
	if !strings.Contains(cmd, "((") {
		return cmd, false
	}

	type span struct {
		start       int
		end         int
		isExpansion bool
		inDblQuote  bool
	}
	var spans []span

	type nFrameKind int
	const (
		nTop nFrameKind = iota
		nDblQuote
		nCmdSubst
		nBacktick
		nParen
		nParamExp
		nCase
	)
	type nFrame struct {
		kind            nFrameKind
		openIdx         int
		isInnerOf2      bool
		isArithCand     bool
		hasSemi         bool
		inDblQuote      bool
		caseInBody      bool
		caseInPat       bool
		caseSawPatToken bool
		atCmdPos        bool
		afterFuncKw     bool
	}

	stack := []nFrame{{kind: nTop, atCmdPos: true}}
	top := func() *nFrame { return &stack[len(stack)-1] }

	for i := 0; i < len(cmd); {
		cur := top()
		ch := cmd[i]

		switch cur.kind {
		case nDblQuote:
			if ch == '\\' && i+1 < len(cmd) {
				i += 2
				continue
			}
			if ch == '"' {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			if ch == '`' {
				stack = append(stack, nFrame{kind: nBacktick, atCmdPos: true})
				i++
				continue
			}
			if ch == '$' && i+1 < len(cmd) {
				if cmd[i+1] == '(' {
					if i+2 < len(cmd) && cmd[i+2] == '(' {
						stack = append(stack,
							nFrame{kind: nCmdSubst, openIdx: i + 1, inDblQuote: true, atCmdPos: true},
							nFrame{kind: nParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
						)
						i += 3
						continue
					}
					stack = append(stack, nFrame{kind: nCmdSubst, openIdx: i + 1, atCmdPos: true})
					i += 2
					continue
				}
				if cmd[i+1] == '{' {
					stack = append(stack, nFrame{kind: nParamExp, inDblQuote: true})
					i += 2
					continue
				}
			}
			i++
			continue

		case nParamExp:
			if ch == '\\' && i+1 < len(cmd) {
				i += 2
				continue
			}
			if !cur.inDblQuote && ch == '\'' {
				i++
				for i < len(cmd) && cmd[i] != '\'' {
					i++
				}
				if i < len(cmd) {
					i++
				}
				continue
			}
			if !cur.inDblQuote && ch == '$' && i+1 < len(cmd) && cmd[i+1] == '\'' {
				_, i = decodeAnsiCSpan(cmd, i+2)
				continue
			}
			if ch == '"' {
				stack = append(stack, nFrame{kind: nDblQuote})
				i++
				continue
			}
			if ch == '`' {
				stack = append(stack, nFrame{kind: nBacktick, atCmdPos: true})
				i++
				continue
			}
			if ch == '$' && i+1 < len(cmd) {
				if cmd[i+1] == '{' {
					stack = append(stack, nFrame{kind: nParamExp, inDblQuote: cur.inDblQuote})
					i += 2
					continue
				}
				if cmd[i+1] == '(' {
					if i+2 < len(cmd) && cmd[i+2] == '(' {
						stack = append(stack,
							nFrame{kind: nCmdSubst, openIdx: i + 1, inDblQuote: cur.inDblQuote, atCmdPos: true},
							nFrame{kind: nParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
						)
						i += 3
						continue
					}
					stack = append(stack, nFrame{kind: nCmdSubst, openIdx: i + 1, atCmdPos: true})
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

		// Command context: nTop, nCmdSubst, nBacktick, nParen, nCase.
		if ch == '\\' && i+1 < len(cmd) {
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			i += 2
			continue
		}
		if ch == '\'' {
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			i++
			for i < len(cmd) && cmd[i] != '\'' {
				i++
			}
			if i < len(cmd) {
				i++
			}
			continue
		}
		if ch == '$' && i+1 < len(cmd) && cmd[i+1] == '\'' {
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			_, i = decodeAnsiCSpan(cmd, i+2)
			continue
		}
		if ch == '"' {
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			stack = append(stack, nFrame{kind: nDblQuote})
			i++
			continue
		}
		if ch == '`' {
			if cur.kind == nBacktick {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			stack = append(stack, nFrame{kind: nBacktick, atCmdPos: true})
			i++
			continue
		}
		if ch == '#' && (i == 0 || isWinCommentBoundary(cmd[i-1])) {
			for i < len(cmd) && cmd[i] != '\n' {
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
		if ch == '$' && i+1 < len(cmd) {
			if cmd[i+1] == '{' {
				if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				stack = append(stack, nFrame{kind: nParamExp})
				i += 2
				continue
			}
			if cmd[i+1] == '(' {
				if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				if i+2 < len(cmd) && cmd[i+2] == '(' {
					stack = append(stack,
						nFrame{kind: nCmdSubst, openIdx: i + 1, atCmdPos: true},
						nFrame{kind: nParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
					)
					i += 3
					continue
				}
				stack = append(stack, nFrame{kind: nCmdSubst, openIdx: i + 1, atCmdPos: true})
				i += 2
				continue
			}
		}
		if ch == ';' {
			if cur.kind == nCase && cur.caseInBody && !cur.caseInPat && i+1 < len(cmd) && (cmd[i+1] == ';' || cmd[i+1] == '&') {
				if cmd[i+1] == ';' && i+2 < len(cmd) && cmd[i+2] == '&' {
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
			if cur.kind == nParen {
				cur.hasSemi = true
			}
			cur.atCmdPos = true
			cur.afterFuncKw = false
			i++
			continue
		}
		if ch == '&' || ch == '|' || ch == '{' {
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat && ch == '|' {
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
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat && !cur.caseSawPatToken {
				i++
				continue
			}
			isInner := i > 0 && cmd[i-1] == '(' &&
				cur.kind == nParen && cur.openIdx == i-1 &&
				canStartSubshellAt(cmd, i-1) && !isPrecededByForKeyword(cmd, i-1)
			stack = append(stack, nFrame{kind: nParen, openIdx: i, isInnerOf2: isInner, atCmdPos: true})
			i++
			continue
		}
		if ch == ')' {
			if cur.kind == nCase {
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
			if cur.kind == nParen {
				popped := *cur
				stack = stack[:len(stack)-1]
				if popped.isInnerOf2 && !popped.hasSemi && i+1 < len(cmd) && cmd[i+1] == ')' {
					if !popped.isArithCand {
						// Pop the outer `(` of `((` as well.
						if top().kind == nParen && top().openIdx == popped.openIdx-1 {
							stack = stack[:len(stack)-1]
							spans = append(spans, span{start: popped.openIdx - 1, end: i + 2})
							top().atCmdPos = false
							i += 2
							continue
						}
					} else if top().kind == nCmdSubst && top().openIdx == popped.openIdx-1 &&
						popped.openIdx >= 2 && cmd[popped.openIdx-2] == '$' {
						inDbl := top().inDblQuote
						stack = stack[:len(stack)-1]
						spans = append(spans, span{
							start:       popped.openIdx - 2,
							end:         i + 2,
							isExpansion: true,
							inDblQuote:  inDbl,
						})
						top().atCmdPos = false
						i += 2
						continue
					}
				}
				if popped.openIdx == i-1 {
					top().atCmdPos = true
				}
				i++
				continue
			}
			if cur.kind == nCmdSubst {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			i++
			continue
		}

		wordStart := i
		for i < len(cmd) && !isRewriteWordBreak(cmd[i]) {
			i++
		}
		if i == wordStart {
			i++
			continue
		}
		word := cmd[wordStart:i]

		if cur.kind == nCase {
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
			stack = append(stack, nFrame{kind: nCase, atCmdPos: false})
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

	if len(spans) == 0 {
		return cmd, false
	}
	slices.SortFunc(spans, func(a, b span) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return b.end - a.end
	})

	var out strings.Builder
	out.Grow(len(cmd))
	cursor := 0
	for _, sp := range spans {
		if sp.start < cursor {
			continue
		}
		out.WriteString(cmd[cursor:sp.start])
		bodyStart := sp.start + 2
		if sp.isExpansion {
			bodyStart = sp.start + 3
		}
		body := cmd[bodyStart : sp.end-2]
		substs := extractTopLevelSubstSnippets(body, sp.inDblQuote)
		if sp.isExpansion {
			out.WriteString("$( true")
		} else {
			out.WriteString("( true")
		}
		for _, sub := range substs {
			out.WriteByte(' ')
			out.WriteString(sub)
		}
		out.WriteString(" )")
		cursor = sp.end
	}
	out.WriteString(cmd[cursor:])
	res := out.String()
	return res, res != cmd
}
