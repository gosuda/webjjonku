package security

import (
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

func (st *checkState) checkWindowsSegment(seg string, depth int, bashParseFailed bool, mode checkMode) error {
	rawTokens := splitWindowsTokens(seg, bashParseFailed)
	if len(rawTokens) == 0 {
		return nil
	}

	startIdx := findWindowsExecutableStart(rawTokens)
	if startIdx < 0 || startIdx >= len(rawTokens) {
		return nil
	}

	cleaned := stripWinRedirections(rawTokens[startIdx:])
	if len(cleaned) == 0 {
		return nil
	}

	args := make([]decodedArg, len(cleaned))
	for i, raw := range cleaned {
		args[i] = decodeWindowsToken(raw, bashParseFailed)
	}
	return st.checkCallArgs(args, depth, skipLeadingRawTokens(seg, startIdx), mode)
}

func splitWindowsTokens(seg string, winNoEscape bool) []string {
	var tokens []string
	var cur strings.Builder

	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}

	for i := 0; i < len(seg); {
		ch := seg[i]
		if isWinSpace(ch) {
			flush()
			i++
			continue
		}
		if ch == '\'' || ch == '"' || (ch == '$' && i+1 < len(seg) && seg[i+1] == '\'') {
			next := scanQuotedSpan(seg, i, winNoEscape)
			cur.WriteString(seg[i:next])
			i = next
			continue
		}
		// Split glued redirections such as `reboot>/dev/null` or `rm -rf />/dev/null`.
		if (ch == '>' || ch == '<') && cur.Len() > 0 && !isAllDigits(cur.String()) {
			flush()
			cur.WriteByte(ch)
			i++
			continue
		}
		cur.WriteByte(ch)
		i++
	}
	flush()
	return tokens
}

func findWindowsExecutableStart(tokens []string) int {
	i := 0
	for i < len(tokens) {
		if next, ok := winSkipRedir(tokens, i); ok {
			i = next
			continue
		}
		if next, ok := winSkipFunctionHead(tokens, i); ok {
			i = next
			continue
		}
		if next, ok := winSkipCoprocHead(tokens, i); ok {
			i = next
			continue
		}
		if next, ok := winSkipLoopHead(tokens, i); ok {
			i = next
			continue
		}
		if next, ok := winSkipLeadingWord(tokens, i); ok {
			i = next
			continue
		}
		return i
	}
	return -1
}

func winSkipRedir(tokens []string, i int) (int, bool) {
	if isWinStandaloneRedir(tokens[i]) {
		return i + 2, true
	}
	if isWinCombinedRedir(tokens[i]) {
		return i + 1, true
	}
	return i, false
}

func winSkipFunctionHead(tokens []string, i int) (int, bool) {
	if tokens[i] != "function" {
		return i, false
	}
	i++
	if i < len(tokens) && tokens[i] != "{" {
		i++
	}
	if i < len(tokens) && tokens[i] == "{" {
		i++
	}
	return i, true
}

func winSkipCoprocHead(tokens []string, i int) (int, bool) {
	if tokens[i] != "coproc" {
		return i, false
	}
	i++
	if i+1 < len(tokens) && winCoprocStarters[tokens[i+1]] && !winLeadingKeywords[tokens[i]] {
		i++
	}
	return i, true
}

func winSkipLoopHead(tokens []string, i int) (int, bool) {
	if (tokens[i] == "for" || tokens[i] == "select") && i+2 < len(tokens) && (tokens[i+2] == "do" || tokens[i+2] == "{") {
		return i + 3, true
	}
	return i, false
}

func winSkipLeadingWord(tokens []string, i int) (int, bool) {
	raw := tokens[i]
	if raw == "time" {
		if i+1 < len(tokens) && strings.HasPrefix(tokens[i+1], "-") {
			return i, false
		}
		return i + 1, true
	}
	if winLeadingKeywords[raw] || isEnvAssignment(raw) {
		return i + 1, true
	}
	return i, false
}

func decodeWindowsToken(raw string, winNoEscape bool) decodedArg {
	arg := decodedArg{
		posix: unquoteWinPosixWord(raw, winNoEscape),
		win:   unquoteWinPreservingWord(raw, winNoEscape),
		raw:   raw,
	}
	if strings.Contains(raw, "${") {
		arg.rmTargets = expandWinRawRMTargets(raw)
	}
	return arg
}

func expandWinRawRMTargets(raw string) []string {
	src := "x " + raw
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(src), "")
	if err != nil || file == nil || len(file.Stmts) != 1 {
		return nil
	}
	call, ok := file.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) != 2 {
		return nil
	}
	return expandRMWordCandidates(call.Args[1], src, 0)
}

func unquoteWinPosixWord(word string, winNoEscape bool) string {
	var out strings.Builder
	out.Grow(len(word))
	for i := 0; i < len(word); {
		ch := word[i]
		if ch == '\'' {
			text, end := decodeWinPosixSingleSpan(word, i, winNoEscape)
			out.WriteString(text)
			i = end
			continue
		}
		if ch == '$' && i+1 < len(word) && word[i+1] == '\'' {
			dec, end := decodeAnsiCSpan(word, i+2)
			out.WriteString(dec)
			i = end
			continue
		}
		if ch == '"' {
			text, end := decodeWinPosixDoubleSpan(word, i, winNoEscape)
			out.WriteString(text)
			i = end
			continue
		}
		if ch == '\\' && i+1 < len(word) {
			out.WriteByte(word[i+1])
			i += 2
			continue
		}
		out.WriteByte(ch)
		i++
	}
	return out.String()
}

func decodeWinPosixSingleSpan(word string, i int, winNoEscape bool) (string, int) {
	end := scanQuotedSpan(word, i, winNoEscape)
	innerEnd := end
	if end > i+1 && word[end-1] == '\'' {
		innerEnd = end - 1
	}
	return word[i+1 : innerEnd], end
}

func decodeWinPosixDoubleSpan(word string, i int, winNoEscape bool) (string, int) {
	bodyStart := i + 1
	end := scanQuotedSpan(word, i, winNoEscape)
	innerEnd := end
	if end > bodyStart && word[end-1] == '"' {
		innerEnd = end - 1
	}
	body := word[bodyStart:innerEnd]
	if winNoEscape || (len(body) > 0 && body[len(body)-1] == '\\' && isQuotedWindowsPath(body[:len(body)-1])) {
		return body, end
	}
	return unescapeDblQuoteLit(body), end
}

func unquoteWinPreservingWord(word string, winNoEscape bool) string {
	if !strings.ContainsAny(word, `"'`) {
		return word
	}
	var out strings.Builder
	out.Grow(len(word))
	for i := 0; i < len(word); {
		ch := word[i]
		if ch == '\'' {
			end := scanQuotedSpan(word, i, winNoEscape)
			innerEnd := end
			if end > i+1 && word[end-1] == '\'' {
				innerEnd = end - 1
			}
			out.WriteString(word[i+1 : innerEnd])
			i = end
			continue
		}
		if ch == '$' && i+1 < len(word) && word[i+1] == '\'' {
			dec, end := decodeAnsiCSpan(word, i+2)
			out.WriteString(dec)
			i = end
			continue
		}
		if ch == '"' {
			bodyStart := i + 1
			end := scanQuotedSpan(word, i, winNoEscape)
			innerEnd := end
			if end > bodyStart && word[end-1] == '"' {
				innerEnd = end - 1
			}
			out.WriteString(word[bodyStart:innerEnd])
			i = end
			continue
		}
		out.WriteByte(ch)
		i++
	}
	return out.String()
}

func unquoteWindowsArg(raw string) string {
	if len(raw) >= 2 && ((raw[0] == '"' && raw[len(raw)-1] == '"') || (raw[0] == '\'' && raw[len(raw)-1] == '\'')) {
		return raw[1 : len(raw)-1]
	}
	return raw
}
