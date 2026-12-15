package security

import (
	"fmt"
	"strings"
)

// checkOuterCmdNestedQuotes detects Windows `cmd /c "..."` or `cmd /k "..."` invocations
// containing nested inner double quotes (e.g. `cmd /c "echo "a&b" & rd /s /q C:\Windows"`).
// Under cmd.exe /c rules, the first `"` and last `"` are stripped verbatim before evaluating
// inner quotes and metacharacters; left-to-right shell quote pairing would otherwise split
// on metacharacters inside inner quotes and hide trailing chained commands.
func (st *checkState) checkOuterCmdNestedQuotes(cmd string, depth int, bashParseFailed bool, recurseMode checkMode) error {
	if !containsFoldASCII(cmd, "cmd") || strings.Count(cmd, `"`) < 4 {
		return nil
	}
	scan := outerCmdNestedScan{st: st, cmd: cmd, depth: depth, failed: bashParseFailed, mode: recurseMode, atStart: true}
	return scan.run()
}

type outerCmdNestedScan struct {
	st      *checkState
	cmd     string
	depth   int
	failed  bool
	mode    checkMode
	pos     int
	atStart bool
}

func (sc *outerCmdNestedScan) run() error {
	for sc.pos < len(sc.cmd) {
		if err := sc.step(); err != nil {
			return err
		}
	}
	return nil
}

func (sc *outerCmdNestedScan) step() error {
	ch := sc.cmd[sc.pos]
	if isWinSpace(ch) {
		sc.pos++
		return nil
	}
	if ch == '#' && (sc.pos == 0 || isWinCommentBoundary(sc.cmd[sc.pos-1])) {
		sc.pos = skipWinLineEnd(sc.cmd, sc.pos)
		return nil
	}
	if isOuterCmdSep(ch) {
		sc.atStart = true
		sc.pos++
		return nil
	}
	handled, err := sc.tryPayload()
	if err != nil {
		return err
	}
	if handled {
		return nil
	}
	if isOuterSingleQuoteStart(sc.cmd, sc.pos) {
		sc.pos = scanQuotedSpan(sc.cmd, sc.pos, sc.failed)
		return nil
	}
	if ch == '"' {
		sc.scanDoubleQuote()
		return nil
	}
	sc.scanWordOrEscape()
	return nil
}

func (sc *outerCmdNestedScan) tryPayload() (bool, error) {
	if !sc.atStart {
		return false, nil
	}
	payloads, consumed, ok, overflow := extractOuterCmdNestedQuotePayloads(sc.cmd[sc.pos:], sc.failed)
	sc.atStart = false
	if !ok && !overflow {
		return false, nil
	}
	for _, payload := range payloads {
		if err := sc.st.checkDepth(payload, sc.depth+1, sc.mode); err != nil {
			return false, err
		}
	}
	if overflow {
		return true, fmt.Errorf("%w: nested cmd quote candidate count exceeded limit (%d)", ErrBlockedCommand, maxOuterCmdCandidates)
	}
	sc.pos += consumed
	return true, nil
}

func (sc *outerCmdNestedScan) scanDoubleQuote() {
	end := scanQuotedSpan(sc.cmd, sc.pos, sc.failed)
	if substPos, ok := findEmbeddedSubstInDblQuote(sc.cmd[sc.pos+1:end], sc.failed); ok {
		sc.pos = sc.pos + 1 + substPos
		sc.atStart = true
		return
	}
	sc.pos = end
}

func (sc *outerCmdNestedScan) scanWordOrEscape() {
	if sc.cmd[sc.pos] == '\\' && sc.pos+1 < len(sc.cmd) && !sc.failed {
		sc.pos += 2
		return
	}
	sc.scanWord()
}

func (sc *outerCmdNestedScan) scanWord() {
	wordStart := sc.pos
	for sc.pos < len(sc.cmd) && !isOuterCmdWordBreak(sc.cmd[sc.pos]) {
		sc.pos++
	}
	if sc.pos == wordStart {
		sc.pos++
		return
	}
	if isOuterCmdKeyword(sc.cmd[wordStart:sc.pos]) {
		sc.atStart = true
	}
}

func isOuterCmdSep(b byte) bool {
	switch b {
	case '\n', '\r', ';', '&', '|', '(', ')', '{', '}', '`':
		return true
	}
	return false
}

func isOuterCmdKeyword(word string) bool {
	switch word {
	case "then", "do", "else", "elif", "if", "while", "until", "]]", "}", "!", "time", "coproc":
		return true
	}
	return false
}

func isOuterSingleQuoteStart(s string, pos int) bool {
	return s[pos] == '\'' || (s[pos] == '$' && pos+1 < len(s) && s[pos+1] == '\'')
}

func skipWinLineEnd(s string, pos int) int {
	for pos < len(s) && s[pos] != '\n' {
		pos++
	}
	return pos
}

func skipWinSpaces(s string, pos int) int {
	for pos < len(s) && isWinSpace(s[pos]) {
		pos++
	}
	return pos
}

func skipNextRawToken(s string, pos int) int {
	remAfter := skipLeadingRawTokens(s[pos:], 1)
	return len(s) - len(remAfter)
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
	pos, ok := unwrapToCmdToken(s, bashParseFailed)
	if !ok {
		return nil, 0, false, false
	}
	return payloadAfterCmdSwitch(s, pos, bashParseFailed)
}

func unwrapToCmdToken(s string, bashParseFailed bool) (int, bool) {
	pos := 0
	for pos < len(s) {
		pos = skipWinSpaces(s, pos)
		if pos >= len(s) {
			return 0, false
		}
		tok, nextPos := readRawToken(s, pos, bashParseFailed)
		if tok == "" {
			return 0, false
		}
		if isWinStandaloneRedir(tok) {
			pos = skipNextRawToken(s, nextPos)
			continue
		}
		if isLeadingCmdSkipToken(tok) {
			pos = nextPos
			continue
		}
		base := argExecutableBasename(decodeWindowsToken(tok, bashParseFailed))
		if isOuterWrapperBase(base) {
			pos = skipWrapperRawPrefix(s, pos, base, bashParseFailed)
			continue
		}
		if base != "cmd" {
			return 0, false
		}
		return nextPos, true
	}
	return 0, false
}

func isLeadingCmdSkipToken(tok string) bool {
	return isWinCombinedRedir(tok) || isEnvAssignment(tok) || (winLeadingKeywords[tok] && tok != "time")
}

func isOuterWrapperBase(base string) bool {
	switch base {
	case "sudo", "doas", "env", "exec", "command", "nohup", "builtin", "time":
		return true
	}
	return false
}

func payloadAfterCmdSwitch(s string, pos int, bashParseFailed bool) (payloads []string, consumed int, ok bool, overflow bool) {
	for pos < len(s) {
		pos = skipWinSpaces(s, pos)
		if pos >= len(s) {
			return nil, 0, false, false
		}
		tokStart := pos
		tok, nextPos := readRawToken(s, pos, bashParseFailed)
		if isWinStandaloneRedir(tok) {
			pos = skipNextRawToken(s, nextPos)
			continue
		}
		if isWinCombinedRedir(tok) {
			pos = nextPos
			continue
		}
		if remStart, matched := matchCmdSwitchOffset(tok, tokStart, nextPos); matched {
			return cmdSwitchPayloads(s, remStart)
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

func cmdSwitchPayloads(s string, remStart int) (payloads []string, consumed int, ok bool, overflow bool) {
	rem := s[remStart:]
	leadTrim := len(rem) - len(strings.TrimLeft(rem, " \t"))
	remStart += leadTrim
	rem = rem[leadTrim:]
	cands, innerEnd, ok, overflow := extractBalancedOuterCmdQuotes(rem)
	if !ok && !overflow {
		return nil, 0, false, false
	}
	return cands, remStart + innerEnd, ok, overflow
}

func skipWrapperRawPrefix(s string, start int, base string, winNoEscape bool) int {
	_, pos := readRawToken(s, start, winNoEscape)
	flags, skipAssign := wrapperValueFlags(base)
	sc := wrapperRawScan{s: s, pos: pos, flags: flags, skipAssign: skipAssign, noEscape: winNoEscape}
	sc.run()
	return sc.pos
}

type wrapperRawScan struct {
	s          string
	pos        int
	flags      map[string]bool
	skipAssign bool
	noEscape   bool
}

func (sc *wrapperRawScan) run() {
	for sc.pos < len(sc.s) {
		if sc.step() {
			break
		}
	}
}

func (sc *wrapperRawScan) step() bool {
	sc.pos = skipWinSpaces(sc.s, sc.pos)
	if sc.pos >= len(sc.s) {
		return true
	}
	tok, nextPos := readRawToken(sc.s, sc.pos, sc.noEscape)
	if isWinStandaloneRedir(tok) {
		sc.pos = skipNextRawToken(sc.s, nextPos)
		return false
	}
	if isWinCombinedRedir(tok) {
		sc.pos = nextPos
		return false
	}
	dec := unquoteWinPosixWord(tok, sc.noEscape)
	if dec == "--" {
		sc.pos = nextPos
		return true
	}
	if sc.advanceDashToken(dec, nextPos) {
		return false
	}
	if sc.skipAssign && (isEnvAssignment(tok) || isEnvAssignment(dec)) {
		sc.pos = nextPos
		return false
	}
	return true
}

func (sc *wrapperRawScan) advanceDashToken(dec string, nextPos int) bool {
	if dec == "-" {
		sc.pos = nextPos
		return true
	}
	if strings.HasPrefix(dec, "--") {
		sc.pos = nextPos
		if sc.flags[dec] {
			sc.pos = skipNextRawToken(sc.s, sc.pos)
		}
		return true
	}
	if strings.HasPrefix(dec, "-") && len(dec) > 1 {
		sc.pos = afterShortFlagValue(dec, sc.flags, sc.s, nextPos)
		return true
	}
	return false
}

func afterShortFlagValue(dec string, flags map[string]bool, s string, pos int) int {
	for k := 1; k < len(dec); k++ {
		if !flags["-"+string(dec[k])] {
			continue
		}
		if k == len(dec)-1 {
			return skipNextRawToken(s, pos)
		}
		break
	}
	return pos
}

func wrapperValueFlags(base string) (map[string]bool, bool) {
	switch base {
	case "sudo":
		return sudoValueFlags, true
	case "doas":
		return doasValueFlags, false
	case "env":
		return envValueFlags, true
	case "exec":
		return execValueFlags, false
	case "time":
		return timeValueFlags, false
	}
	return nil, false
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
func extractBalancedOuterCmdQuotes(rem string) (candidates []string, consumed int, ok bool, overflow bool) {
	if len(rem) < 4 || rem[0] != '"' {
		return nil, 0, false, false
	}
	q2Rel := strings.IndexByte(rem[1:], '"')
	if q2Rel < 0 {
		return nil, 0, false, false
	}
	q2 := q2Rel + 1
	if isCleanBalancedOuterChain(rem, q2) {
		return nil, 0, false, false
	}
	scan := balancedCmdQuoteScan{rem: rem, quotes: 1}
	scan.run()
	if scan.firstEnd == 0 {
		return nil, 0, false, false
	}
	return scan.candidates, scan.firstEnd, true, scan.overflow
}

func isCleanBalancedOuterChain(rem string, q2 int) bool {
	if q2 <= 1 || isWinSpace(rem[q2-1]) {
		return false
	}
	tail := rem[q2+1:]
	return startsChainedCommandAfterQuote(tail, false) && hasCleanBalancedTailQuotes(tail)
}

type balancedCmdQuoteScan struct {
	rem        string
	candidates []string
	quotes     int
	firstEnd   int
	overflow   bool
}

func (sc *balancedCmdQuoteScan) run() {
	for i := 1; i < len(sc.rem) && !sc.overflow; i++ {
		sc.consider(i)
	}
}

func (sc *balancedCmdQuoteScan) consider(i int) {
	if sc.rem[i] != '"' {
		return
	}
	sc.quotes++
	if sc.quotes < 4 || sc.quotes%2 != 0 {
		return
	}
	if isWinSpace(sc.rem[i-1]) {
		return
	}
	if !isOuterCmdPayloadEnd(sc.rem[i+1:]) {
		return
	}
	candidate := sc.rem[1:i]
	if !hasUnescapedOrWinPathInnerQuote(candidate) {
		return
	}
	sc.addCandidate(i, candidate)
}

func (sc *balancedCmdQuoteScan) addCandidate(i int, candidate string) {
	if sc.firstEnd == 0 {
		sc.firstEnd = i + 1
	}
	if len(sc.candidates) > 0 && sc.candidates[len(sc.candidates)-1] == candidate {
		return
	}
	if len(sc.candidates) >= maxOuterCmdCandidates {
		sc.overflow = true
		return
	}
	sc.candidates = append(sc.candidates, candidate)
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
	i := skipSpacesTabs(tail, 0)
	for i < len(tail) {
		if isWinRedirStop(tail[i]) {
			break
		}
		tok, next := readRawToken(tail, i, true)
		if isWinStandaloneRedir(tok) {
			i = skipNextRawToken(tail, next)
			continue
		}
		if isWinCombinedRedir(tok) {
			i = skipSpacesTabs(tail, next)
			continue
		}
		break
	}
	return i
}

func skipSpacesTabs(s string, pos int) int {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t') {
		pos++
	}
	return pos
}

func isWinRedirStop(b byte) bool {
	switch b {
	case '\n', '\r', ';', '&', '|', ')', '}', '`':
		return true
	}
	return false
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
	i = skipSpacesTabs(tail, i)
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
