package security

import (
	"slices"
	"strings"
)

type arithSpan struct {
	start       int
	end         int
	isExpansion bool
	inDblQuote  bool
}

type arithFrameKind int

const (
	arithTop arithFrameKind = iota
	arithDblQuote
	arithCmdSubst
	arithBacktick
	arithParen
	arithParamExp
	arithCase
)

type arithCmdFrame struct {
	kind            arithFrameKind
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

type arithCmdScan struct {
	cmd   string
	stack []arithCmdFrame
	spans []arithSpan
}

// neutralizeNonForArithmCmds replaces outermost non-for `(( ... ))` arithmetic commands
// and `$(( ... ))` arithmetic expansions (closing at `))` with no top-level `;`) with
// `( true <preserved substs> )` or `$( true <preserved substs> )` so LangBash can parse
// trailing commands even when an invalid arithmetic expression fails strict AST parsing.
func neutralizeNonForArithmCmds(cmd string) (string, bool) {
	if !strings.Contains(cmd, "((") {
		return cmd, false
	}
	s := &arithCmdScan{
		cmd:   cmd,
		stack: []arithCmdFrame{{kind: arithTop, atCmdPos: true}},
	}
	s.run()
	return s.result()
}

func (f *arithCmdFrame) markPatToken() {
	if f.kind == arithCase && f.caseInBody && f.caseInPat {
		f.caseSawPatToken = true
	}
}

func (f *arithCmdFrame) clearCmdPos() {
	f.atCmdPos = false
	f.afterFuncKw = false
}

func (s *arithCmdScan) top() *arithCmdFrame {
	return &s.stack[len(s.stack)-1]
}

func (s *arithCmdScan) pop() {
	s.stack = s.stack[:len(s.stack)-1]
}

func (s *arithCmdScan) run() {
	for i := 0; i < len(s.cmd); {
		cur := s.top()
		switch cur.kind {
		case arithDblQuote:
			i = s.stepDblQuote(i)
		case arithParamExp:
			i = s.stepParamExp(i)
		default:
			i = s.stepCommand(i, cur)
		}
	}
}

func (s *arithCmdScan) result() (string, bool) {
	if len(s.spans) == 0 {
		return s.cmd, false
	}
	slices.SortFunc(s.spans, func(a, b arithSpan) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return b.end - a.end
	})
	var out strings.Builder
	out.Grow(len(s.cmd))
	cursor := 0
	for _, sp := range s.spans {
		if sp.start < cursor {
			continue
		}
		out.WriteString(s.cmd[cursor:sp.start])
		s.writeSpan(&out, sp)
		cursor = sp.end
	}
	out.WriteString(s.cmd[cursor:])
	res := out.String()
	return res, res != s.cmd
}

func (s *arithCmdScan) writeSpan(out *strings.Builder, sp arithSpan) {
	bodyStart := sp.start + 2
	if sp.isExpansion {
		bodyStart = sp.start + 3
	}
	body := s.cmd[bodyStart : sp.end-2]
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
}

func (s *arithCmdScan) pushDollar(i int, inDbl bool) int {
	if s.cmd[i+1] == '{' {
		s.stack = append(s.stack, arithCmdFrame{kind: arithParamExp, inDblQuote: inDbl})
		return i + 2
	}
	if i+2 < len(s.cmd) && s.cmd[i+2] == '(' {
		s.stack = append(s.stack,
			arithCmdFrame{kind: arithCmdSubst, openIdx: i + 1, inDblQuote: inDbl, atCmdPos: true},
			arithCmdFrame{kind: arithParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
		)
		return i + 3
	}
	s.stack = append(s.stack, arithCmdFrame{kind: arithCmdSubst, openIdx: i + 1, atCmdPos: true})
	return i + 2
}

func (s *arithCmdScan) stepDblQuote(i int) int {
	ch := s.cmd[i]
	if ch == '\\' && i+1 < len(s.cmd) {
		return i + 2
	}
	if ch == '"' {
		s.pop()
		return i + 1
	}
	if ch == '`' {
		s.stack = append(s.stack, arithCmdFrame{kind: arithBacktick, atCmdPos: true})
		return i + 1
	}
	if ch == '$' && i+1 < len(s.cmd) && (s.cmd[i+1] == '(' || s.cmd[i+1] == '{') {
		return s.pushDollar(i, true)
	}
	return i + 1
}

func (s *arithCmdScan) stepParamExp(i int) int {
	cur := s.top()
	if next, ok := s.paramQuote(i, cur); ok {
		return next
	}
	ch := s.cmd[i]
	if ch == '$' && i+1 < len(s.cmd) && (s.cmd[i+1] == '(' || s.cmd[i+1] == '{') {
		return s.pushDollar(i, cur.inDblQuote)
	}
	if ch == '}' {
		s.pop()
		return i + 1
	}
	return i + 1
}

func (s *arithCmdScan) paramQuote(i int, cur *arithCmdFrame) (int, bool) {
	ch := s.cmd[i]
	if ch == '\\' && i+1 < len(s.cmd) {
		return i + 2, true
	}
	if !cur.inDblQuote && ch == '\'' {
		return skipSingleQuoted(s.cmd, i), true
	}
	if !cur.inDblQuote && ch == '$' && i+1 < len(s.cmd) && s.cmd[i+1] == '\'' {
		_, next := decodeAnsiCSpan(s.cmd, i+2)
		return next, true
	}
	if ch == '"' {
		s.stack = append(s.stack, arithCmdFrame{kind: arithDblQuote})
		return i + 1, true
	}
	if ch == '`' {
		s.stack = append(s.stack, arithCmdFrame{kind: arithBacktick, atCmdPos: true})
		return i + 1, true
	}
	return i, false
}

func (s *arithCmdScan) stepCommand(i int, cur *arithCmdFrame) int {
	if next, ok := s.cmdEarly(i, cur); ok {
		return next
	}
	return s.cmdLate(i, cur)
}

func (s *arithCmdScan) cmdEarly(i int, cur *arithCmdFrame) (int, bool) {
	if next, ok := s.cmdEscape(i, cur); ok {
		return next, true
	}
	if next, ok := s.cmdSingle(i, cur); ok {
		return next, true
	}
	if next, ok := s.cmdAnsiOrQuote(i, cur); ok {
		return next, true
	}
	if next, ok := s.cmdBacktick(i, cur); ok {
		return next, true
	}
	if next, ok := s.cmdCommentSpace(i, cur); ok {
		return next, true
	}
	return s.cmdDollar(i, cur)
}

func (s *arithCmdScan) cmdLate(i int, cur *arithCmdFrame) int {
	if next, ok := s.cmdSemi(i, cur); ok {
		return next
	}
	if next, ok := s.cmdSep(i, cur); ok {
		return next
	}
	if next, ok := s.cmdOpen(i, cur); ok {
		return next
	}
	if next, ok := s.cmdClose(i, cur); ok {
		return next
	}
	return s.stepWord(i, cur)
}

func (s *arithCmdScan) cmdEscape(i int, cur *arithCmdFrame) (int, bool) {
	if s.cmd[i] != '\\' || i+1 >= len(s.cmd) {
		return i, false
	}
	cur.markPatToken()
	cur.clearCmdPos()
	return i + 2, true
}

func (s *arithCmdScan) cmdSingle(i int, cur *arithCmdFrame) (int, bool) {
	if s.cmd[i] != '\'' {
		return i, false
	}
	cur.markPatToken()
	cur.clearCmdPos()
	return skipSingleQuoted(s.cmd, i), true
}

func (s *arithCmdScan) cmdAnsiOrQuote(i int, cur *arithCmdFrame) (int, bool) {
	if s.cmd[i] == '$' && i+1 < len(s.cmd) && s.cmd[i+1] == '\'' {
		cur.markPatToken()
		cur.clearCmdPos()
		_, next := decodeAnsiCSpan(s.cmd, i+2)
		return next, true
	}
	if s.cmd[i] == '"' {
		cur.markPatToken()
		cur.clearCmdPos()
		s.stack = append(s.stack, arithCmdFrame{kind: arithDblQuote})
		return i + 1, true
	}
	return i, false
}

func (s *arithCmdScan) cmdBacktick(i int, cur *arithCmdFrame) (int, bool) {
	if s.cmd[i] != '`' {
		return i, false
	}
	if cur.kind == arithBacktick {
		s.pop()
		return i + 1, true
	}
	cur.markPatToken()
	cur.clearCmdPos()
	s.stack = append(s.stack, arithCmdFrame{kind: arithBacktick, atCmdPos: true})
	return i + 1, true
}

func (s *arithCmdScan) cmdCommentSpace(i int, cur *arithCmdFrame) (int, bool) {
	ch := s.cmd[i]
	if ch == '#' && (i == 0 || isWinCommentBoundary(s.cmd[i-1])) {
		for i < len(s.cmd) && s.cmd[i] != '\n' {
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

func (s *arithCmdScan) cmdDollar(i int, cur *arithCmdFrame) (int, bool) {
	if s.cmd[i] != '$' || i+1 >= len(s.cmd) {
		return i, false
	}
	if s.cmd[i+1] != '{' && s.cmd[i+1] != '(' {
		return i, false
	}
	cur.markPatToken()
	cur.clearCmdPos()
	return s.pushDollar(i, false), true
}

func (s *arithCmdScan) cmdSemi(i int, cur *arithCmdFrame) (int, bool) {
	if s.cmd[i] != ';' {
		return i, false
	}
	if next, ok := s.caseSemi(i, cur); ok {
		return next, true
	}
	if cur.kind == arithParen {
		cur.hasSemi = true
	}
	cur.atCmdPos = true
	cur.afterFuncKw = false
	return i + 1, true
}

func (s *arithCmdScan) caseSemi(i int, cur *arithCmdFrame) (int, bool) {
	if cur.kind != arithCase || !cur.caseInBody || cur.caseInPat {
		return i, false
	}
	if i+1 >= len(s.cmd) || (s.cmd[i+1] != ';' && s.cmd[i+1] != '&') {
		return i, false
	}
	advance := 2
	if s.cmd[i+1] == ';' && i+2 < len(s.cmd) && s.cmd[i+2] == '&' {
		advance = 3
	}
	cur.caseInPat = true
	cur.caseSawPatToken = false
	cur.atCmdPos = true
	cur.afterFuncKw = false
	return i + advance, true
}

func (s *arithCmdScan) cmdSep(i int, cur *arithCmdFrame) (int, bool) {
	ch := s.cmd[i]
	if ch != '&' && ch != '|' && ch != '{' && ch != '}' {
		return i, false
	}
	if cur.kind == arithCase && cur.caseInBody && cur.caseInPat && ch == '|' {
		return i + 1, true
	}
	cur.atCmdPos = true
	cur.afterFuncKw = false
	return i + 1, true
}

func (s *arithCmdScan) cmdOpen(i int, cur *arithCmdFrame) (int, bool) {
	if s.cmd[i] != '(' {
		return i, false
	}
	if cur.kind == arithCase && cur.caseInBody && cur.caseInPat && !cur.caseSawPatToken {
		return i + 1, true
	}
	s.stack = append(s.stack, arithCmdFrame{
		kind: arithParen, openIdx: i, isInnerOf2: s.innerParen(i, cur), atCmdPos: true,
	})
	return i + 1, true
}

func (s *arithCmdScan) innerParen(i int, cur *arithCmdFrame) bool {
	return i > 0 && s.cmd[i-1] == '(' &&
		cur.kind == arithParen && cur.openIdx == i-1 &&
		canStartSubshellAt(s.cmd, i-1) && !isPrecededByForKeyword(s.cmd, i-1)
}

func (s *arithCmdScan) cmdClose(i int, cur *arithCmdFrame) (int, bool) {
	if s.cmd[i] != ')' {
		return i, false
	}
	if cur.kind == arithCase {
		return s.closeCase(i, cur), true
	}
	if cur.kind == arithParen {
		return s.closeParen(i, cur), true
	}
	if cur.kind == arithCmdSubst {
		s.pop()
		return i + 1, true
	}
	return i + 1, true
}

func (s *arithCmdScan) closeCase(i int, cur *arithCmdFrame) int {
	if cur.caseInBody && cur.caseInPat && cur.caseSawPatToken {
		cur.caseInPat = false
		cur.caseSawPatToken = false
		cur.atCmdPos = true
		return i + 1
	}
	s.pop()
	return i
}

func (s *arithCmdScan) closeParen(i int, cur *arithCmdFrame) int {
	popped := *cur
	s.pop()
	if s.arithSpanReady(popped, i) {
		if next, ok := s.closeArithSpan(popped, i); ok {
			return next
		}
	}
	if popped.openIdx == i-1 {
		s.top().atCmdPos = true
	}
	return i + 1
}

func (s *arithCmdScan) arithSpanReady(popped arithCmdFrame, i int) bool {
	return popped.isInnerOf2 && !popped.hasSemi && i+1 < len(s.cmd) && s.cmd[i+1] == ')'
}

func (s *arithCmdScan) closeArithSpan(popped arithCmdFrame, i int) (int, bool) {
	if !popped.isArithCand {
		if s.top().kind != arithParen || s.top().openIdx != popped.openIdx-1 {
			return i, false
		}
		s.pop()
		s.spans = append(s.spans, arithSpan{start: popped.openIdx - 1, end: i + 2})
		s.top().atCmdPos = false
		return i + 2, true
	}
	if s.top().kind != arithCmdSubst || s.top().openIdx != popped.openIdx-1 ||
		popped.openIdx < 2 || s.cmd[popped.openIdx-2] != '$' {
		return i, false
	}
	inDbl := s.top().inDblQuote
	s.pop()
	s.spans = append(s.spans, arithSpan{
		start: popped.openIdx - 2, end: i + 2, isExpansion: true, inDblQuote: inDbl,
	})
	s.top().atCmdPos = false
	return i + 2, true
}

func (s *arithCmdScan) stepWord(i int, cur *arithCmdFrame) int {
	wordStart := i
	for i < len(s.cmd) && !isRewriteWordBreak(s.cmd[i]) {
		i++
	}
	if i == wordStart {
		return i + 1
	}
	word := s.cmd[wordStart:i]
	if cur.kind == arithCase && s.caseWord(word, cur) {
		return i
	}
	if cur.afterFuncKw {
		cur.afterFuncKw = false
		cur.atCmdPos = true
		return i
	}
	if cur.atCmdPos && word == "case" {
		cur.atCmdPos = false
		s.stack = append(s.stack, arithCmdFrame{kind: arithCase, atCmdPos: false})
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

func (s *arithCmdScan) caseWord(word string, cur *arithCmdFrame) bool {
	if word == "]]" {
		s.pop()
		s.top().atCmdPos = true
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
			s.pop()
			s.top().atCmdPos = true
			return true
		}
		cur.caseSawPatToken = true
		return true
	}
	if word == "esac" {
		s.pop()
		s.top().atCmdPos = true
		return true
	}
	return false
}
