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
