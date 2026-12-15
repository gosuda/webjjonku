package security

import (
	"slices"
	"strings"
)

// rewriteNonArithNestedSubshells rewrites non-arithmetic nested subshell openers `((`
// and backtracking `$((...); (...))` into `( (` / `$( (` in a single linear O(n) stack pass
// so mvdan.cc/sh/v3 LangBash parses nested subshells combined with Bash `[[ ... ]]` without
// committing to ArithmCmd or exhausting lookahead budgets. When forceAll is true (used only
// after normal parsing fails), all non-for command-position `((...))` without arithmetic-only
// inner parens are also rewritten into `( (...))`.
func rewriteNonArithNestedSubshells(cmd string, forceAll bool) (string, bool) {
	if !strings.Contains(cmd, "((") {
		return cmd, false
	}

	type rwFrameKind int
	const (
		rwTop rwFrameKind = iota
		rwDblQuote
		rwCmdSubst
		rwBacktick
		rwParen
		rwCase
		rwParamExp
	)
	type rwFrame struct {
		kind               rwFrameKind
		openIdx            int
		isInnerOf2         bool
		isArithCand        bool
		hasSemi            bool
		hasArithOnlySyntax bool
		caseInBody         bool
		caseInPat          bool
		caseSawPatToken    bool
		atCmdPos           bool
		afterFuncKw        bool
	}

	stack := []rwFrame{{kind: rwTop, atCmdPos: true}}
	var insertAfter []int

	top := func() *rwFrame {
		return &stack[len(stack)-1]
	}

	for i := 0; i < len(cmd); {
		cur := top()
		ch := cmd[i]

		switch cur.kind {
		case rwDblQuote:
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
				stack = append(stack, rwFrame{kind: rwBacktick, atCmdPos: true})
				i++
				continue
			}
			if ch == '$' && i+1 < len(cmd) {
				if cmd[i+1] == '(' {
					if i+2 < len(cmd) && cmd[i+2] == '(' {
						stack = append(stack,
							rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true},
							rwFrame{kind: rwParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
						)
						i += 3
						continue
					}
					stack = append(stack, rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true})
					i += 2
					continue
				}
				if cmd[i+1] == '{' {
					stack = append(stack, rwFrame{kind: rwParamExp})
					i += 2
					continue
				}
			}
			i++
			continue

		case rwParamExp:
			if ch == '\\' && i+1 < len(cmd) {
				i += 2
				continue
			}
			if ch == '\'' {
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
				_, i = decodeAnsiCSpan(cmd, i+2)
				continue
			}
			if ch == '"' {
				stack = append(stack, rwFrame{kind: rwDblQuote})
				i++
				continue
			}
			if ch == '`' {
				stack = append(stack, rwFrame{kind: rwBacktick, atCmdPos: true})
				i++
				continue
			}
			if ch == '$' && i+1 < len(cmd) {
				if cmd[i+1] == '{' {
					stack = append(stack, rwFrame{kind: rwParamExp})
					i += 2
					continue
				}
				if cmd[i+1] == '(' {
					if i+2 < len(cmd) && cmd[i+2] == '(' {
						stack = append(stack,
							rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true},
							rwFrame{kind: rwParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
						)
						i += 3
						continue
					}
					stack = append(stack, rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true})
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

		// Command context: rwTop, rwCmdSubst, rwBacktick, rwParen, rwCase.
		if ch == '\\' && i+1 < len(cmd) {
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			i += 2
			continue
		}
		if ch == '\'' {
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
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
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			_, i = decodeAnsiCSpan(cmd, i+2)
			continue
		}
		if ch == '"' {
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			stack = append(stack, rwFrame{kind: rwDblQuote})
			i++
			continue
		}
		if ch == '`' {
			if cur.kind == rwBacktick {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			stack = append(stack, rwFrame{kind: rwBacktick, atCmdPos: true})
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
				if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				stack = append(stack, rwFrame{kind: rwParamExp})
				i += 2
				continue
			}
			if cmd[i+1] == '(' {
				if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				if i+2 < len(cmd) && cmd[i+2] == '(' {
					stack = append(stack,
						rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true},
						rwFrame{kind: rwParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
					)
					i += 3
					continue
				}
				stack = append(stack, rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true})
				i += 2
				continue
			}
		}

		if ch == ';' {
			if cur.kind == rwCase && cur.caseInBody && !cur.caseInPat && i+1 < len(cmd) && (cmd[i+1] == ';' || cmd[i+1] == '&') {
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
			if cur.kind == rwParen {
				cur.hasSemi = true
			}
			cur.atCmdPos = true
			cur.afterFuncKw = false
			i++
			continue
		}
		if ch == '&' || ch == '|' || ch == '{' {
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat && ch == '|' {
				// Pattern alternation `a|b)` inside a case clause.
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
		if ch == '<' && i+1 < len(cmd) && cmd[i+1] == '<' {
			if cur.kind == rwParen && cur.isInnerOf2 && !cur.isArithCand {
				cur.hasArithOnlySyntax = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			i += 2
			continue
		}
		if ch == '(' {
			// Optional leading `(` in a Bash case pattern: `case x in (a|b) ...`.
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat && !cur.caseSawPatToken {
				i++
				continue
			}
			if cur.kind == rwParen && !cur.atCmdPos {
				cur.hasArithOnlySyntax = true
			}
			isInner := i > 0 && cmd[i-1] == '(' &&
				cur.kind == rwParen && cur.openIdx == i-1 &&
				canStartSubshellAt(cmd, i-1) && !isPrecededByForKeyword(cmd, i-1)
			stack = append(stack, rwFrame{
				kind:       rwParen,
				openIdx:    i,
				isInnerOf2: isInner,
				atCmdPos:   true,
			})
			i++
			continue
		}
		if ch == ')' {
			if cur.kind == rwCase {
				if cur.caseInBody && cur.caseInPat && cur.caseSawPatToken {
					cur.caseInPat = false
					cur.caseSawPatToken = false
					cur.atCmdPos = true
					i++
					continue
				}
				// Unclosed false-alarm case frame (e.g. `(( case == in ))`): pop and re-process ')'.
				stack = stack[:len(stack)-1]
				continue
			}
			if cur.kind == rwParen {
				popped := *cur
				stack = stack[:len(stack)-1]
				if popped.isInnerOf2 {
					needsRewrite := i+1 >= len(cmd) || cmd[i+1] != ')' || popped.hasSemi
					if !needsRewrite && forceAll && !popped.isArithCand && !popped.hasArithOnlySyntax {
						needsRewrite = true
					}
					if needsRewrite {
						insertAfter = append(insertAfter, popped.openIdx-1)
					}
				}
				// Empty `()` (such as `f()`) may be followed directly by a compound command.
				if popped.openIdx == i-1 {
					top().atCmdPos = true
				}
				i++
				continue
			}
			if cur.kind == rwCmdSubst {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			i++
			continue
		}

		// Read an unquoted word token for keyword tracking (case/in/esac/function/then/do/...).
		wordStart := i
		for i < len(cmd) && !isRewriteWordBreak(cmd[i]) {
			i++
		}
		if i == wordStart {
			i++
			continue
		}
		word := cmd[wordStart:i]

		if cur.kind == rwCase {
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
			stack = append(stack, rwFrame{kind: rwCase, atCmdPos: false})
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

	if len(insertAfter) == 0 {
		return cmd, false
	}
	slices.Sort(insertAfter)
	var out strings.Builder
	out.Grow(len(cmd) + len(insertAfter))
	cursor := 0
	for _, pos := range insertAfter {
		if pos < cursor || pos >= len(cmd) {
			continue
		}
		out.WriteString(cmd[cursor : pos+1])
		out.WriteByte(' ')
		cursor = pos + 1
	}
	out.WriteString(cmd[cursor:])
	return out.String(), true
}
