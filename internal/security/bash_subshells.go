package security

import (
	"slices"
	"strings"
)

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

type nonArithSubshellRewrite struct {
	cmd         string
	forceAll    bool
	stack       []rwFrame
	insertAfter []int
}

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
	r := &nonArithSubshellRewrite{
		cmd:      cmd,
		forceAll: forceAll,
		stack:    []rwFrame{{kind: rwTop, atCmdPos: true}},
	}
	r.run()
	return r.result()
}

func (r *nonArithSubshellRewrite) top() *rwFrame {
	return &r.stack[len(r.stack)-1]
}

func (r *nonArithSubshellRewrite) pop() {
	r.stack = r.stack[:len(r.stack)-1]
}

func (r *nonArithSubshellRewrite) run() {
	for i := 0; i < len(r.cmd); {
		cur := r.top()
		switch cur.kind {
		case rwDblQuote:
			i = r.stepDblQuote(i)
		case rwParamExp:
			i = r.stepParamExp(i)
		default:
			i = r.stepCommand(i, cur)
		}
	}
}

func (r *nonArithSubshellRewrite) result() (string, bool) {
	if len(r.insertAfter) == 0 {
		return r.cmd, false
	}
	slices.Sort(r.insertAfter)
	var out strings.Builder
	out.Grow(len(r.cmd) + len(r.insertAfter))
	cursor := 0
	for _, pos := range r.insertAfter {
		if pos < cursor || pos >= len(r.cmd) {
			continue
		}
		out.WriteString(r.cmd[cursor : pos+1])
		out.WriteByte(' ')
		cursor = pos + 1
	}
	out.WriteString(r.cmd[cursor:])
	return out.String(), true
}

func skipSingleQuoted(cmd string, i int) int {
	i++
	for i < len(cmd) && cmd[i] != '\'' {
		i++
	}
	if i < len(cmd) {
		i++
	}
	return i
}

func (r *nonArithSubshellRewrite) pushDollarParen(i int) int {
	if i+2 < len(r.cmd) && r.cmd[i+2] == '(' {
		r.stack = append(r.stack,
			rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true},
			rwFrame{kind: rwParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
		)
		return i + 3
	}
	r.stack = append(r.stack, rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true})
	return i + 2
}

func (r *nonArithSubshellRewrite) stepDblQuote(i int) int {
	ch := r.cmd[i]
	if ch == '\\' && i+1 < len(r.cmd) {
		return i + 2
	}
	if ch == '"' {
		r.pop()
		return i + 1
	}
	if ch == '`' {
		r.stack = append(r.stack, rwFrame{kind: rwBacktick, atCmdPos: true})
		return i + 1
	}
	if ch == '$' && i+1 < len(r.cmd) {
		if r.cmd[i+1] == '(' {
			return r.pushDollarParen(i)
		}
		if r.cmd[i+1] == '{' {
			r.stack = append(r.stack, rwFrame{kind: rwParamExp})
			return i + 2
		}
	}
	return i + 1
}

func (r *nonArithSubshellRewrite) stepParamExp(i int) int {
	ch := r.cmd[i]
	if ch == '\\' && i+1 < len(r.cmd) {
		return i + 2
	}
	if ch == '\'' {
		return skipSingleQuoted(r.cmd, i)
	}
	if ch == '$' && i+1 < len(r.cmd) && r.cmd[i+1] == '\'' {
		_, next := decodeAnsiCSpan(r.cmd, i+2)
		return next
	}
	if ch == '"' {
		r.stack = append(r.stack, rwFrame{kind: rwDblQuote})
		return i + 1
	}
	if ch == '`' {
		r.stack = append(r.stack, rwFrame{kind: rwBacktick, atCmdPos: true})
		return i + 1
	}
	if ch == '$' && i+1 < len(r.cmd) {
		if r.cmd[i+1] == '{' {
			r.stack = append(r.stack, rwFrame{kind: rwParamExp})
			return i + 2
		}
		if r.cmd[i+1] == '(' {
			return r.pushDollarParen(i)
		}
	}
	if ch == '}' {
		r.pop()
		return i + 1
	}
	return i + 1
}

func markCasePatToken(cur *rwFrame) {
	if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
		cur.caseSawPatToken = true
	}
}

func clearCmdPos(cur *rwFrame) {
	cur.atCmdPos = false
	cur.afterFuncKw = false
}

func (r *nonArithSubshellRewrite) stepCommand(i int, cur *rwFrame) int {
	if next, ok := r.cmdEarly(i, cur); ok {
		return next
	}
	return r.cmdLate(i, cur)
}

func (r *nonArithSubshellRewrite) cmdEarly(i int, cur *rwFrame) (int, bool) {
	if next, ok := r.cmdEscape(i, cur); ok {
		return next, true
	}
	if next, ok := r.cmdSingle(i, cur); ok {
		return next, true
	}
	if next, ok := r.cmdAnsiOrQuote(i, cur); ok {
		return next, true
	}
	if next, ok := r.cmdBacktick(i, cur); ok {
		return next, true
	}
	if next, ok := r.cmdCommentSpace(i, cur); ok {
		return next, true
	}
	return r.cmdDollar(i, cur)
}

func (r *nonArithSubshellRewrite) cmdLate(i int, cur *rwFrame) int {
	if next, ok := r.cmdSemi(i, cur); ok {
		return next
	}
	if next, ok := r.cmdSep(i, cur); ok {
		return next
	}
	if next, ok := r.cmdHeredoc(i, cur); ok {
		return next
	}
	if next, ok := r.cmdOpen(i, cur); ok {
		return next
	}
	if next, ok := r.cmdClose(i, cur); ok {
		return next
	}
	return r.stepWord(i, cur)
}

func (r *nonArithSubshellRewrite) cmdEscape(i int, cur *rwFrame) (int, bool) {
	if r.cmd[i] != '\\' || i+1 >= len(r.cmd) {
		return i, false
	}
	markCasePatToken(cur)
	clearCmdPos(cur)
	return i + 2, true
}

func (r *nonArithSubshellRewrite) cmdSingle(i int, cur *rwFrame) (int, bool) {
	if r.cmd[i] != '\'' {
		return i, false
	}
	markCasePatToken(cur)
	clearCmdPos(cur)
	return skipSingleQuoted(r.cmd, i), true
}

func (r *nonArithSubshellRewrite) cmdAnsiOrQuote(i int, cur *rwFrame) (int, bool) {
	if r.cmd[i] == '$' && i+1 < len(r.cmd) && r.cmd[i+1] == '\'' {
		markCasePatToken(cur)
		clearCmdPos(cur)
		_, next := decodeAnsiCSpan(r.cmd, i+2)
		return next, true
	}
	if r.cmd[i] == '"' {
		markCasePatToken(cur)
		clearCmdPos(cur)
		r.stack = append(r.stack, rwFrame{kind: rwDblQuote})
		return i + 1, true
	}
	return i, false
}

func (r *nonArithSubshellRewrite) cmdBacktick(i int, cur *rwFrame) (int, bool) {
	if r.cmd[i] != '`' {
		return i, false
	}
	if cur.kind == rwBacktick {
		r.pop()
		return i + 1, true
	}
	markCasePatToken(cur)
	clearCmdPos(cur)
	r.stack = append(r.stack, rwFrame{kind: rwBacktick, atCmdPos: true})
	return i + 1, true
}

func (r *nonArithSubshellRewrite) cmdCommentSpace(i int, cur *rwFrame) (int, bool) {
	ch := r.cmd[i]
	if ch == '#' && (i == 0 || isWinCommentBoundary(r.cmd[i-1])) {
		for i < len(r.cmd) && r.cmd[i] != '\n' {
			i++
		}
		return i, true
	}
	if isWinSpace(ch) {
		if ch == '\n' || ch == '\r' {
			cur.atCmdPos = true
			cur.afterFuncKw = false
		}
		return i + 1, true
	}
	return i, false
}

func (r *nonArithSubshellRewrite) cmdDollar(i int, cur *rwFrame) (int, bool) {
	if r.cmd[i] != '$' || i+1 >= len(r.cmd) {
		return i, false
	}
	if r.cmd[i+1] == '{' {
		markCasePatToken(cur)
		clearCmdPos(cur)
		r.stack = append(r.stack, rwFrame{kind: rwParamExp})
		return i + 2, true
	}
	if r.cmd[i+1] == '(' {
		markCasePatToken(cur)
		clearCmdPos(cur)
		return r.pushDollarParen(i), true
	}
	return i, false
}

func (r *nonArithSubshellRewrite) cmdSemi(i int, cur *rwFrame) (int, bool) {
	if r.cmd[i] != ';' {
		return i, false
	}
	if next, ok := r.caseSemi(i, cur); ok {
		return next, true
	}
	if cur.kind == rwParen {
		cur.hasSemi = true
	}
	cur.atCmdPos = true
	cur.afterFuncKw = false
	return i + 1, true
}

func (r *nonArithSubshellRewrite) caseSemi(i int, cur *rwFrame) (int, bool) {
	if cur.kind != rwCase || !cur.caseInBody || cur.caseInPat {
		return i, false
	}
	if i+1 >= len(r.cmd) {
		return i, false
	}
	next := r.cmd[i+1]
	if next != ';' && next != '&' {
		return i, false
	}
	advance := 2
	if next == ';' && i+2 < len(r.cmd) && r.cmd[i+2] == '&' {
		advance = 3
	}
	cur.caseInPat = true
	cur.caseSawPatToken = false
	cur.atCmdPos = true
	cur.afterFuncKw = false
	return i + advance, true
}

func (r *nonArithSubshellRewrite) cmdSep(i int, cur *rwFrame) (int, bool) {
	ch := r.cmd[i]
	if ch == '&' || ch == '|' || ch == '{' {
		if cur.kind == rwCase && cur.caseInBody && cur.caseInPat && ch == '|' {
			return i + 1, true
		}
		cur.atCmdPos = true
		cur.afterFuncKw = false
		return i + 1, true
	}
	if ch == '}' {
		cur.atCmdPos = true
		cur.afterFuncKw = false
		return i + 1, true
	}
	return i, false
}

func (r *nonArithSubshellRewrite) cmdHeredoc(i int, cur *rwFrame) (int, bool) {
	if r.cmd[i] != '<' || i+1 >= len(r.cmd) || r.cmd[i+1] != '<' {
		return i, false
	}
	if cur.kind == rwParen && cur.isInnerOf2 && !cur.isArithCand {
		cur.hasArithOnlySyntax = true
	}
	clearCmdPos(cur)
	return i + 2, true
}

func innerOfDouble(cmd string, i int, cur *rwFrame) bool {
	return i > 0 && cmd[i-1] == '(' &&
		cur.kind == rwParen && cur.openIdx == i-1 &&
		canStartSubshellAt(cmd, i-1) && !isPrecededByForKeyword(cmd, i-1)
}

func (r *nonArithSubshellRewrite) cmdOpen(i int, cur *rwFrame) (int, bool) {
	if r.cmd[i] != '(' {
		return i, false
	}
	if cur.kind == rwCase && cur.caseInBody && cur.caseInPat && !cur.caseSawPatToken {
		return i + 1, true
	}
	if cur.kind == rwParen && !cur.atCmdPos {
		cur.hasArithOnlySyntax = true
	}
	r.stack = append(r.stack, rwFrame{
		kind:       rwParen,
		openIdx:    i,
		isInnerOf2: innerOfDouble(r.cmd, i, cur),
		atCmdPos:   true,
	})
	return i + 1, true
}

func (r *nonArithSubshellRewrite) cmdClose(i int, cur *rwFrame) (int, bool) {
	if r.cmd[i] != ')' {
		return i, false
	}
	if cur.kind == rwCase {
		return r.closeCase(i, cur), true
	}
	if cur.kind == rwParen {
		r.closeParen(i, cur)
		return i + 1, true
	}
	if cur.kind == rwCmdSubst {
		r.pop()
	}
	return i + 1, true
}

func (r *nonArithSubshellRewrite) closeCase(i int, cur *rwFrame) int {
	if cur.caseInBody && cur.caseInPat && cur.caseSawPatToken {
		cur.caseInPat = false
		cur.caseSawPatToken = false
		cur.atCmdPos = true
		return i + 1
	}
	r.pop()
	return i
}

func (r *nonArithSubshellRewrite) closeParen(i int, cur *rwFrame) {
	popped := *cur
	r.pop()
	if popped.isInnerOf2 {
		r.noteInnerClose(i, popped)
	}
	if popped.openIdx == i-1 {
		r.top().atCmdPos = true
	}
}

func (r *nonArithSubshellRewrite) noteInnerClose(i int, popped rwFrame) {
	needsRewrite := i+1 >= len(r.cmd) || r.cmd[i+1] != ')' || popped.hasSemi
	if !needsRewrite && r.forceAll && !popped.isArithCand && !popped.hasArithOnlySyntax {
		needsRewrite = true
	}
	if needsRewrite {
		r.insertAfter = append(r.insertAfter, popped.openIdx-1)
	}
}

func (r *nonArithSubshellRewrite) stepWord(i int, cur *rwFrame) int {
	wordStart := i
	for i < len(r.cmd) && !isRewriteWordBreak(r.cmd[i]) {
		i++
	}
	if i == wordStart {
		return i + 1
	}
	word := r.cmd[wordStart:i]
	if cur.kind == rwCase && r.caseWord(word, cur) {
		return i
	}
	if cur.afterFuncKw {
		cur.afterFuncKw = false
		cur.atCmdPos = true
		return i
	}
	if cur.atCmdPos && word == "case" {
		cur.atCmdPos = false
		r.stack = append(r.stack, rwFrame{kind: rwCase, atCmdPos: false})
		return i
	}
	if cur.atCmdPos && word == "function" {
		cur.afterFuncKw = true
		cur.atCmdPos = false
		return i
	}
	switch word {
	case "if", "then", "elif", "else", "do", "while", "until", "!", "time", "coproc", "]]":
		cur.atCmdPos = true
	default:
		cur.atCmdPos = false
	}
	return i
}

func (r *nonArithSubshellRewrite) caseWord(word string, cur *rwFrame) bool {
	if word == "]]" {
		r.pop()
		r.top().atCmdPos = true
		return true
	}
	if !cur.caseInBody {
		if word == "in" {
			cur.caseInBody = true
			cur.caseInPat = true
			cur.caseSawPatToken = false
		}
		return true
	}
	if cur.caseInPat {
		if word == "esac" && !cur.caseSawPatToken {
			r.pop()
			r.top().atCmdPos = true
			return true
		}
		cur.caseSawPatToken = true
		return true
	}
	if word == "esac" {
		r.pop()
		r.top().atCmdPos = true
		return true
	}
	return false
}
