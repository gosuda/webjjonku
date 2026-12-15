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

type dblQuotedSubstKind int

const (
	dblqTop dblQuotedSubstKind = iota
	dblqDblQuote
	dblqCmdSubst
	dblqParen
	dblqCase
)

type dblQuotedSubstFrame struct {
	kind            dblQuotedSubstKind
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

func (f *dblQuotedSubstFrame) noteToken() {
	if f.kind == dblqCase && f.caseInBody && f.caseInPat {
		f.caseSawPatToken = true
	}
	f.atCmdPos = false
	f.afterFuncKw = false
}

type dblQuotedSubstScan struct {
	s           string
	winNoEscape bool
	i           int
	stack       []dblQuotedSubstFrame
	out         []string
	overflow    bool
}

func (sc *dblQuotedSubstScan) top() *dblQuotedSubstFrame {
	return &sc.stack[len(sc.stack)-1]
}

func (sc *dblQuotedSubstScan) push(f dblQuotedSubstFrame) {
	sc.stack = append(sc.stack, f)
}

func (sc *dblQuotedSubstScan) pop() {
	sc.stack = sc.stack[:len(sc.stack)-1]
}

func (sc *dblQuotedSubstScan) addSubst(raw string) {
	if strings.TrimSpace(raw) == "" {
		return
	}
	if len(sc.out) >= maxDblQuoteSubsts {
		sc.overflow = true
		return
	}
	sc.out = append(sc.out, raw)
}

func (sc *dblQuotedSubstScan) atQuotedSpan() bool {
	ch := sc.s[sc.i]
	return ch == '\'' || (ch == '$' && sc.i+1 < len(sc.s) && sc.s[sc.i+1] == '\'')
}

func (sc *dblQuotedSubstScan) atComment() bool {
	return sc.s[sc.i] == '#' && (sc.i == 0 || isWinCommentBoundary(sc.s[sc.i-1]))
}

func (sc *dblQuotedSubstScan) atDollarParen() bool {
	return sc.s[sc.i] == '$' && sc.i+1 < len(sc.s) && sc.s[sc.i+1] == '('
}

func (sc *dblQuotedSubstScan) atBacktickNewline() bool {
	return sc.i+1 < len(sc.s) && (sc.s[sc.i+1] == '\n' || sc.s[sc.i+1] == '\r')
}

func (sc *dblQuotedSubstScan) skipComment() {
	for sc.i < len(sc.s) && sc.s[sc.i] != '\n' {
		sc.i++
	}
}

func (sc *dblQuotedSubstScan) pushDollarParen() {
	if sc.i+2 < len(sc.s) && sc.s[sc.i+2] == '(' {
		sc.stack = append(sc.stack,
			dblQuotedSubstFrame{kind: dblqCmdSubst, bodyStart: sc.i + 2, isArithOuter: true, atCmdPos: true},
			dblQuotedSubstFrame{kind: dblqParen, bodyStart: sc.i + 3, isArithInner: true, atCmdPos: true},
		)
		sc.i += 3
		return
	}
	sc.push(dblQuotedSubstFrame{kind: dblqCmdSubst, bodyStart: sc.i + 2, atCmdPos: true})
	sc.i += 2
}

func (sc *dblQuotedSubstScan) consumeBacktick(unescapeBacktick func(string) string) {
	end := scanBacktickSpan(sc.s, sc.i+1, sc.winNoEscape)
	if end > sc.i+1 {
		raw := sc.s[sc.i+1 : end-1]
		if !sc.winNoEscape && strings.ContainsRune(raw, '\\') {
			raw = unescapeBacktick(raw)
		}
		sc.addSubst(raw)
		sc.i = end
		return
	}
	sc.i++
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
	sc := &dblQuotedSubstScan{
		s:           s,
		winNoEscape: winNoEscape,
		stack:       []dblQuotedSubstFrame{{kind: dblqTop, atCmdPos: true}},
	}
	sc.run()
	return sc.out, sc.overflow
}

func (sc *dblQuotedSubstScan) run() {
	for sc.i < len(sc.s) && !sc.overflow {
		sc.step()
	}
}

func (sc *dblQuotedSubstScan) step() {
	switch sc.top().kind {
	case dblqTop:
		sc.stepTop()
	case dblqDblQuote:
		sc.stepDblQuote()
	default:
		sc.stepInner()
	}
}

func (sc *dblQuotedSubstScan) stepTop() {
	ch := sc.s[sc.i]
	if sc.atQuotedSpan() {
		sc.i = scanQuotedSpan(sc.s, sc.i, sc.winNoEscape)
		return
	}
	if sc.atComment() {
		sc.skipComment()
		return
	}
	if !sc.winNoEscape && ch == '\\' && sc.i+1 < len(sc.s) {
		sc.i += 2
		return
	}
	if ch == '`' {
		if sc.atBacktickNewline() {
			sc.i++
			return
		}
		sc.consumeBacktick(unescapeUnquotedBacktick)
		return
	}
	if ch == '"' {
		sc.push(dblQuotedSubstFrame{kind: dblqDblQuote, bodyStart: sc.i + 1})
		sc.i++
		return
	}
	sc.i++
}

func (sc *dblQuotedSubstScan) dblQuoteEscape(cur *dblQuotedSubstFrame) bool {
	if sc.winNoEscape || sc.s[sc.i] != '\\' || sc.i+1 >= len(sc.s) {
		return false
	}
	if sc.s[sc.i+1] == '"' && isQuotedWindowsPath(sc.s[cur.bodyStart:sc.i]) {
		sc.pop()
	}
	sc.i += 2
	return true
}

func (sc *dblQuotedSubstScan) stepDblQuote() {
	cur := sc.top()
	if sc.dblQuoteEscape(cur) {
		return
	}
	ch := sc.s[sc.i]
	if sc.winNoEscape && ch == '`' && sc.i+1 < len(sc.s) && sc.s[sc.i+1] == '"' {
		sc.i += 2
		return
	}
	if ch == '"' {
		sc.pop()
		sc.i++
		return
	}
	if sc.atDollarParen() {
		sc.pushDollarParen()
		return
	}
	if ch == '`' {
		if sc.atBacktickNewline() {
			sc.i++
			return
		}
		sc.consumeBacktick(unescapeDblQuoteLit)
		return
	}
	sc.i++
}

func (sc *dblQuotedSubstScan) stepInner() {
	cur := sc.top()
	if sc.innerToken(cur) {
		return
	}
	if sc.innerSemi(cur) {
		return
	}
	if sc.innerOperator(cur) {
		return
	}
	if sc.innerOpenParen(cur) {
		return
	}
	if sc.innerCloseParen(cur) {
		return
	}
	sc.innerWord(cur)
}

func (sc *dblQuotedSubstScan) innerToken(cur *dblQuotedSubstFrame) bool {
	if sc.innerEscape(cur) {
		return true
	}
	if sc.innerQuote(cur) {
		return true
	}
	if sc.atComment() {
		sc.skipComment()
		return true
	}
	if sc.innerSpace(cur) {
		return true
	}
	if sc.innerBacktick(cur) {
		return true
	}
	if sc.innerDollarParen(cur) {
		return true
	}
	return false
}

func (sc *dblQuotedSubstScan) innerEscape(cur *dblQuotedSubstFrame) bool {
	ch := sc.s[sc.i]
	if !sc.winNoEscape && ch == '\\' && sc.i+1 < len(sc.s) {
		cur.noteToken()
		sc.i += 2
		return true
	}
	if sc.winNoEscape && ch == '`' && sc.i+1 < len(sc.s) && sc.s[sc.i+1] == '"' {
		cur.noteToken()
		sc.i += 2
		return true
	}
	return false
}

func (sc *dblQuotedSubstScan) innerQuote(cur *dblQuotedSubstFrame) bool {
	if sc.atQuotedSpan() {
		cur.noteToken()
		sc.i = scanQuotedSpan(sc.s, sc.i, sc.winNoEscape)
		return true
	}
	if sc.s[sc.i] == '"' {
		cur.noteToken()
		sc.push(dblQuotedSubstFrame{kind: dblqDblQuote, bodyStart: sc.i + 1})
		sc.i++
		return true
	}
	return false
}

func (sc *dblQuotedSubstScan) innerSpace(cur *dblQuotedSubstFrame) bool {
	if !isWinSpace(sc.s[sc.i]) {
		return false
	}
	if sc.s[sc.i] == '\n' || sc.s[sc.i] == '\r' {
		cur.atCmdPos = true
		cur.afterFuncKw = false
	}
	sc.i++
	return true
}

func (sc *dblQuotedSubstScan) innerBacktick(cur *dblQuotedSubstFrame) bool {
	if sc.s[sc.i] != '`' {
		return false
	}
	if sc.atBacktickNewline() {
		sc.i++
		return true
	}
	cur.noteToken()
	sc.consumeBacktick(unescapeUnquotedBacktick)
	return true
}

func (sc *dblQuotedSubstScan) innerDollarParen(cur *dblQuotedSubstFrame) bool {
	if !sc.atDollarParen() {
		return false
	}
	cur.noteToken()
	sc.pushDollarParen()
	return true
}

func (sc *dblQuotedSubstScan) caseSemiTerminator(cur *dblQuotedSubstFrame) bool {
	if cur.kind != dblqCase || !cur.caseInBody || cur.caseInPat || sc.i+1 >= len(sc.s) {
		return false
	}
	if sc.s[sc.i+1] != ';' && sc.s[sc.i+1] != '&' {
		return false
	}
	if sc.s[sc.i+1] == ';' && sc.i+2 < len(sc.s) && sc.s[sc.i+2] == '&' {
		sc.i += 3
	} else {
		sc.i += 2
	}
	cur.caseInPat = true
	cur.caseSawPatToken = false
	cur.atCmdPos = true
	cur.afterFuncKw = false
	return true
}

func (sc *dblQuotedSubstScan) innerSemi(cur *dblQuotedSubstFrame) bool {
	if sc.s[sc.i] != ';' {
		return false
	}
	if sc.caseSemiTerminator(cur) {
		return true
	}
	if cur.kind == dblqParen {
		cur.hasSemi = true
	}
	cur.atCmdPos = true
	cur.afterFuncKw = false
	sc.i++
	return true
}

func (sc *dblQuotedSubstScan) innerOperator(cur *dblQuotedSubstFrame) bool {
	ch := sc.s[sc.i]
	if ch == '&' || ch == '|' || ch == '{' {
		if cur.kind == dblqCase && cur.caseInBody && cur.caseInPat && ch == '|' {
			sc.i++
			return true
		}
		cur.atCmdPos = true
		cur.afterFuncKw = false
		sc.i++
		return true
	}
	if ch == '}' {
		cur.atCmdPos = true
		cur.afterFuncKw = false
		sc.i++
		return true
	}
	return false
}

func (sc *dblQuotedSubstScan) innerOpenParen(cur *dblQuotedSubstFrame) bool {
	if sc.s[sc.i] != '(' {
		return false
	}
	if cur.kind == dblqCase && cur.caseInBody && cur.caseInPat && !cur.caseSawPatToken {
		sc.i++
		return true
	}
	sc.push(dblQuotedSubstFrame{kind: dblqParen, bodyStart: sc.i + 1, atCmdPos: true})
	sc.i++
	return true
}

func (sc *dblQuotedSubstScan) popCaseFrame() {
	sc.pop()
	sc.top().atCmdPos = true
}

func (sc *dblQuotedSubstScan) closeCaseParen(cur *dblQuotedSubstFrame) {
	if cur.caseInBody && cur.caseInPat && cur.caseSawPatToken {
		cur.caseInPat = false
		cur.caseSawPatToken = false
		cur.atCmdPos = true
		sc.i++
		return
	}
	sc.pop()
}

func (sc *dblQuotedSubstScan) finishParenClose(popped dblQuotedSubstFrame) {
	if popped.isArithInner && (sc.i+1 >= len(sc.s) || sc.s[sc.i+1] != ')' || popped.hasSemi) {
		if parent := sc.top(); parent.kind == dblqCmdSubst && parent.isArithOuter {
			parent.isArithOuter = false
		}
	}
	if popped.bodyStart == sc.i {
		sc.top().atCmdPos = true
	}
}

func (sc *dblQuotedSubstScan) innerCloseParen(cur *dblQuotedSubstFrame) bool {
	if sc.s[sc.i] != ')' {
		return false
	}
	if cur.kind == dblqCase {
		sc.closeCaseParen(cur)
		return true
	}
	popped := *cur
	sc.pop()
	if popped.kind == dblqParen {
		sc.finishParenClose(popped)
	} else if popped.kind == dblqCmdSubst && !popped.isArithOuter {
		sc.addSubst(sc.s[popped.bodyStart:sc.i])
	}
	sc.i++
	return true
}

func (sc *dblQuotedSubstScan) innerWord(cur *dblQuotedSubstFrame) {
	wordStart := sc.i
	for sc.i < len(sc.s) && !isRewriteWordBreak(sc.s[sc.i]) {
		sc.i++
	}
	if sc.i == wordStart {
		sc.i++
		return
	}
	word := sc.s[wordStart:sc.i]
	if sc.caseWord(cur, word) {
		return
	}
	sc.plainWord(cur, word)
}

func (sc *dblQuotedSubstScan) caseWord(cur *dblQuotedSubstFrame, word string) bool {
	if cur.kind != dblqCase {
		return false
	}
	if word == "]]" {
		sc.popCaseFrame()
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
			sc.popCaseFrame()
			return true
		}
		cur.caseSawPatToken = true
		return true
	}
	if word == "esac" {
		sc.popCaseFrame()
		return true
	}
	return false
}

func (sc *dblQuotedSubstScan) plainWord(cur *dblQuotedSubstFrame, word string) {
	if cur.afterFuncKw {
		cur.afterFuncKw = false
		cur.atCmdPos = true
		return
	}
	if cur.atCmdPos && word == "case" {
		cur.atCmdPos = false
		sc.push(dblQuotedSubstFrame{kind: dblqCase, atCmdPos: false})
		return
	}
	if cur.atCmdPos && word == "function" {
		cur.afterFuncKw = true
		cur.atCmdPos = false
		return
	}
	cur.atCmdPos = wordStartsCmd(word)
}

func wordStartsCmd(word string) bool {
	switch word {
	case "if", "then", "elif", "else", "do", "while", "until", "!", "time", "coproc", "]]":
		return true
	default:
		return false
	}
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
