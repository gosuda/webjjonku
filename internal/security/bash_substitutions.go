package security

import (
	"strings"
)

type substSnippetFrameKind int

const (
	substSnippetTop substSnippetFrameKind = iota
	substSnippetDblQuote
	substSnippetParamExp
	substSnippetCmdSubst
	substSnippetParen
	substSnippetCase
)

type substSnippetFrame struct {
	kind            substSnippetFrameKind
	start           int
	inDbl           bool
	caseInBody      bool
	caseInPat       bool
	caseSawPatToken bool
	atCmdPos        bool
}

type substSnippetScanner struct {
	body          string
	i             int
	stack         []substSnippetFrame
	cmdSubstDepth int
	dblQuoteDepth int
	out           []string
}

func extractTopLevelSubstSnippets(body string, initInDbl bool) []string {
	if !strings.Contains(body, "$(") && !strings.ContainsRune(body, '`') {
		return nil
	}
	s := &substSnippetScanner{
		body:  body,
		stack: []substSnippetFrame{{kind: substSnippetTop}},
	}
	if initInDbl {
		s.dblQuoteDepth = 1
	}
	s.run()
	return s.out
}

func (s *substSnippetScanner) run() {
	for s.i < len(s.body) {
		s.step()
	}
}

func (s *substSnippetScanner) step() {
	cur := s.top()
	ch := s.body[s.i]
	switch cur.kind {
	case substSnippetDblQuote:
		s.stepDblQuote(cur, ch)
	case substSnippetParamExp:
		s.stepParamExp(cur, ch)
	default:
		s.stepPlain(cur, ch)
	}
}

func (s *substSnippetScanner) top() *substSnippetFrame {
	return &s.stack[len(s.stack)-1]
}

func (s *substSnippetScanner) pop() {
	s.stack = s.stack[:len(s.stack)-1]
}

func (s *substSnippetScanner) emitBacktick(raw string) {
	if s.cmdSubstDepth != 0 {
		return
	}
	if s.dblQuoteDepth > 0 {
		s.out = append(s.out, `"`+raw+`"`)
	} else {
		s.out = append(s.out, raw)
	}
}

func (s *substSnippetScanner) backtickEnd(i int) int {
	end := scanBacktickSpan(s.body, i+1, false)
	if end > i+1 {
		s.emitBacktick(s.body[i:end])
		return end
	}
	return i + 1
}

func (s *substSnippetScanner) markCasePat(cur *substSnippetFrame) {
	if cur.kind == substSnippetCase && cur.caseInBody && cur.caseInPat {
		cur.caseSawPatToken = true
	}
}

func startsQuotedSpan(s string, i int) bool {
	return s[i] == '\'' || (s[i] == '$' && i+1 < len(s) && s[i+1] == '\'')
}

func (s *substSnippetScanner) openDollarMode(cur *substSnippetFrame, plain bool) (int, bool) {
	i := s.i
	if i+1 >= len(s.body) {
		return i, false
	}
	next := s.body[i+1]
	if next != '{' && next != '(' {
		return i, false
	}
	if plain {
		s.markCasePat(cur)
		cur.atCmdPos = false
	}
	if next == '{' {
		inDbl := !plain && (cur.kind == substSnippetDblQuote || cur.inDbl)
		s.stack = append(s.stack, substSnippetFrame{kind: substSnippetParamExp, start: i, inDbl: inDbl})
		return i + 2, true
	}
	if i+2 < len(s.body) && s.body[i+2] == '(' {
		s.stack = append(s.stack,
			substSnippetFrame{kind: substSnippetParen, start: i + 1},
			substSnippetFrame{kind: substSnippetParen, start: i + 2})
		return i + 3, true
	}
	s.stack = append(s.stack, substSnippetFrame{kind: substSnippetCmdSubst, start: i, atCmdPos: true})
	s.cmdSubstDepth++
	return i + 2, true
}

func (s *substSnippetScanner) openDollarQuoted(cur *substSnippetFrame) (int, bool) {
	return s.openDollarMode(cur, false)
}

func (s *substSnippetScanner) openDollarPlain(cur *substSnippetFrame) (int, bool) {
	return s.openDollarMode(cur, true)
}

func (s *substSnippetScanner) stepDblQuote(cur *substSnippetFrame, ch byte) {
	if ch == '\\' && s.i+1 < len(s.body) {
		s.i += 2
		return
	}
	if ch == '"' {
		s.pop()
		s.dblQuoteDepth--
		s.i++
		return
	}
	if ch == '$' {
		if n, ok := s.openDollarQuoted(cur); ok {
			s.i = n
			return
		}
	}
	if ch == '`' {
		s.i = s.backtickEnd(s.i)
		return
	}
	s.i++
}

func (s *substSnippetScanner) stepParamExp(cur *substSnippetFrame, ch byte) {
	if ch == '\\' && s.i+1 < len(s.body) {
		s.i += 2
		return
	}
	if !cur.inDbl && startsQuotedSpan(s.body, s.i) {
		s.i = scanQuotedSpan(s.body, s.i, false)
		return
	}
	if ch == '"' {
		s.stack = append(s.stack, substSnippetFrame{kind: substSnippetDblQuote, start: s.i})
		s.dblQuoteDepth++
		s.i++
		return
	}
	if ch == '`' {
		s.i = s.backtickEnd(s.i)
		return
	}
	if ch == '$' {
		if n, ok := s.openDollarQuoted(cur); ok {
			s.i = n
			return
		}
	}
	if ch == '}' {
		s.pop()
	}
	s.i++
}

func (s *substSnippetScanner) stepPlain(cur *substSnippetFrame, ch byte) {
	if s.stepPlainEscape(cur, ch) {
		return
	}
	if s.stepPlainQuote(cur) {
		return
	}
	if s.stepPlainDblQuote(cur, ch) {
		return
	}
	if s.stepPlainBacktick(cur, ch) {
		return
	}
	if s.stepPlainBlank(cur, ch) {
		return
	}
	if s.stepPlainDollar(cur, ch) {
		return
	}
	if s.stepSemi(cur, ch) {
		return
	}
	if s.stepOperator(cur, ch) {
		return
	}
	if s.stepOpenParen(cur, ch) {
		return
	}
	if s.stepCloseParen(cur, ch) {
		return
	}
	s.stepWord(cur)
}

func (s *substSnippetScanner) stepPlainEscape(cur *substSnippetFrame, ch byte) bool {
	if ch == '\\' && s.i+1 < len(s.body) {
		s.markCasePat(cur)
		cur.atCmdPos = false
		s.i += 2
		return true
	}
	return false
}

func (s *substSnippetScanner) stepPlainQuote(cur *substSnippetFrame) bool {
	if !startsQuotedSpan(s.body, s.i) {
		return false
	}
	s.markCasePat(cur)
	cur.atCmdPos = false
	s.i = scanQuotedSpan(s.body, s.i, false)
	return true
}

func (s *substSnippetScanner) stepPlainDblQuote(cur *substSnippetFrame, ch byte) bool {
	if ch != '"' {
		return false
	}
	s.markCasePat(cur)
	cur.atCmdPos = false
	s.stack = append(s.stack, substSnippetFrame{kind: substSnippetDblQuote, start: s.i})
	s.dblQuoteDepth++
	s.i++
	return true
}

func (s *substSnippetScanner) stepPlainBacktick(cur *substSnippetFrame, ch byte) bool {
	if ch != '`' {
		return false
	}
	s.markCasePat(cur)
	cur.atCmdPos = false
	s.i = s.backtickEnd(s.i)
	return true
}

func (s *substSnippetScanner) stepPlainBlank(cur *substSnippetFrame, ch byte) bool {
	if ch == '#' && s.cmdSubstDepth > 0 && (s.i == 0 || isWinCommentBoundary(s.body[s.i-1])) {
		for s.i < len(s.body) && s.body[s.i] != '\n' {
			s.i++
		}
		return true
	}
	if isWinSpace(ch) {
		if ch == '\n' || ch == '\r' {
			cur.atCmdPos = true
		}
		s.i++
		return true
	}
	return false
}

func (s *substSnippetScanner) stepPlainDollar(cur *substSnippetFrame, ch byte) bool {
	if ch != '$' {
		return false
	}
	n, ok := s.openDollarPlain(cur)
	if !ok {
		return false
	}
	s.i = n
	return true
}

func (s *substSnippetScanner) stepSemi(cur *substSnippetFrame, ch byte) bool {
	if ch != ';' {
		return false
	}
	if cur.kind == substSnippetCase && cur.caseInBody && !cur.caseInPat && s.i+1 < len(s.body) &&
		(s.body[s.i+1] == ';' || s.body[s.i+1] == '&') {
		if s.body[s.i+1] == ';' && s.i+2 < len(s.body) && s.body[s.i+2] == '&' {
			s.i += 3
		} else {
			s.i += 2
		}
		cur.caseInPat = true
		cur.caseSawPatToken = false
		cur.atCmdPos = true
		return true
	}
	cur.atCmdPos = true
	s.i++
	return true
}

func (s *substSnippetScanner) stepOperator(cur *substSnippetFrame, ch byte) bool {
	if ch != '&' && ch != '|' && ch != '{' && ch != '}' {
		return false
	}
	if cur.kind == substSnippetCase && cur.caseInBody && cur.caseInPat && ch == '|' {
		s.i++
		return true
	}
	cur.atCmdPos = true
	s.i++
	return true
}

func (s *substSnippetScanner) stepOpenParen(cur *substSnippetFrame, ch byte) bool {
	if ch != '(' {
		return false
	}
	if cur.kind == substSnippetCase && cur.caseInBody && cur.caseInPat && !cur.caseSawPatToken {
		s.i++
		return true
	}
	if cur.kind != substSnippetTop {
		s.stack = append(s.stack, substSnippetFrame{kind: substSnippetParen, start: s.i, atCmdPos: true})
	}
	s.i++
	return true
}

func (s *substSnippetScanner) stepCloseParen(cur *substSnippetFrame, ch byte) bool {
	if ch != ')' {
		return false
	}
	if cur.kind == substSnippetCase {
		s.closeCaseParen(cur)
		return true
	}
	if cur.kind == substSnippetParen {
		popped := *cur
		s.pop()
		if popped.start == s.i-1 {
			s.top().atCmdPos = true
		}
	} else if cur.kind == substSnippetCmdSubst {
		popped := *cur
		s.pop()
		s.cmdSubstDepth--
		if s.cmdSubstDepth == 0 {
			s.out = append(s.out, s.body[popped.start:s.i+1])
		}
	}
	s.i++
	return true
}

func (s *substSnippetScanner) closeCaseParen(cur *substSnippetFrame) {
	if cur.caseInBody && cur.caseInPat && cur.caseSawPatToken {
		cur.caseInPat = false
		cur.caseSawPatToken = false
		cur.atCmdPos = true
		s.i++
		return
	}
	s.pop()
}

func (s *substSnippetScanner) stepWord(cur *substSnippetFrame) {
	if s.cmdSubstDepth == 0 {
		s.i++
		return
	}
	wordStart := s.i
	for s.i < len(s.body) && !isRewriteWordBreak(s.body[s.i]) {
		s.i++
	}
	if s.i == wordStart {
		s.i++
		return
	}
	word := s.body[wordStart:s.i]
	if s.stepCaseWord(cur, word) {
		return
	}
	s.finishWord(cur, word)
}

func (s *substSnippetScanner) stepCaseWord(cur *substSnippetFrame, word string) bool {
	if cur.kind != substSnippetCase {
		return false
	}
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

func (s *substSnippetScanner) finishWord(cur *substSnippetFrame, word string) {
	if cur.atCmdPos && word == "case" {
		cur.atCmdPos = false
		s.stack = append(s.stack, substSnippetFrame{kind: substSnippetCase})
		return
	}
	cur.atCmdPos = isSubstCmdPosWord(word)
}

func isSubstCmdPosWord(word string) bool {
	switch word {
	case "if", "then", "elif", "else", "do", "while", "until", "!", "time", "coproc", "]]":
		return true
	default:
		return false
	}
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
