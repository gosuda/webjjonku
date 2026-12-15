package security

import (
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"
)

func appendWordPart(posixBuf, winBuf *strings.Builder, part syntax.WordPart, src string, inDblQuote bool) {
	switch p := part.(type) {
	case *syntax.Lit:
		if inDblQuote {
			posixBuf.WriteString(unescapeDblQuoteLit(p.Value))
			winBuf.WriteString(stripPosixLineCont(p.Value))
		} else {
			posixBuf.WriteString(unescapeUnquotedLit(p.Value))
			winBuf.WriteString(stripPosixLineCont(p.Value))
		}
	case *syntax.SglQuoted:
		val := p.Value
		if p.Dollar {
			val = decodeAnsiCValue(val)
		}
		posixBuf.WriteString(val)
		winBuf.WriteString(val)
	case *syntax.DblQuoted:
		for _, inner := range p.Parts {
			appendWordPart(posixBuf, winBuf, inner, src, true)
		}
	case *syntax.ParamExp:
		text := renderParamExp(p)
		posixBuf.WriteString(text)
		winBuf.WriteString(text)
	default:
		raw := sliceNodeRaw(src, part)
		posixBuf.WriteString(raw)
		winBuf.WriteString(raw)
	}
}

func renderParamExp(p *syntax.ParamExp) string {
	if p.Param == nil {
		return "${}"
	}
	simple := p.Exp == nil && p.Slice == nil && p.Repl == nil && p.Index == nil &&
		!p.Excl && !p.Length && !p.Width && !p.IsSet && p.Names == 0 && len(p.Modifiers) == 0
	if simple {
		if p.Short {
			return "$" + p.Param.Value
		}
		return "${" + p.Param.Value + "}"
	}
	return "${" + p.Param.Value + "...}"
}

func unescapeUnquotedLit(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			if s[i+1] == '\n' {
				i += 2
				continue
			}
			if s[i+1] == '\r' && i+2 < len(s) && s[i+2] == '\n' {
				i += 3
				continue
			}
			out.WriteByte(s[i+1])
			i += 2
			continue
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func unescapeDblQuoteLit(s string) string {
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
			if next == '$' || next == '`' || next == '"' || next == '\\' {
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

func stripPosixLineCont(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			if s[i+1] == '\n' {
				i += 2
				continue
			}
			if s[i+1] == '\r' && i+2 < len(s) && s[i+2] == '\n' {
				i += 3
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func sliceNodeRaw(src string, node syntax.Node) string {
	if node == nil {
		return ""
	}
	pos, end := node.Pos(), node.End()
	if !pos.IsValid() || !end.IsValid() || pos.IsRecovered() || end.IsRecovered() {
		return ""
	}
	startOff, endOff := pos.Offset(), end.Offset()
	if startOff > endOff || endOff > uint(len(src)) {
		return ""
	}
	return src[startOff:endOff]
}

func sliceCallRawFromFirstArg(src string, call *syntax.CallExpr) string {
	if call == nil || len(call.Args) == 0 {
		return ""
	}
	pos, end := call.Args[0].Pos(), call.End()
	if !pos.IsValid() || !end.IsValid() || pos.IsRecovered() || end.IsRecovered() {
		return ""
	}
	startOff, endOff := pos.Offset(), end.Offset()
	if startOff > endOff || endOff > uint(len(src)) {
		return ""
	}
	return src[startOff:endOff]
}

// decodeAnsiCValue decodes the body of a Bash/Zsh ANSI-C single-quoted string ($'...'),
// supporting single-char escapes, \xHH, \uHHHH, \UHHHHHHHH, \nnn octal, and \cX control chars.
// Matching Bash C-string semantics, decoding terminates output at the first NUL byte.
func decodeAnsiCValue(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != '\\' || i+1 >= len(s) {
			out.WriteByte(s[i])
			i++
			continue
		}
		var nul bool
		i, nul = decodeAnsiCEscape(&out, s, i, false)
		if nul {
			break
		}
	}
	return out.String()
}

// decodeAnsiCSpan decodes an ANSI-C single-quoted span starting right after "$'" and
// returns the decoded value plus the index immediately following the closing quote.
func decodeAnsiCSpan(s string, start int) (string, int) {
	var out strings.Builder
	truncated := false
	for i := start; i < len(s); {
		if s[i] == '\'' {
			return out.String(), i + 1
		}
		if s[i] != '\\' || i+1 >= len(s) {
			if !truncated {
				out.WriteByte(s[i])
			}
			i++
			continue
		}
		var nul bool
		i, nul = decodeAnsiCEscape(&out, s, i, truncated)
		if nul {
			truncated = true
		}
	}
	return out.String(), len(s)
}

func decodeAnsiCEscape(out *strings.Builder, s string, i int, truncated bool) (int, bool) {
	writeByte := func(b byte) bool {
		if b == 0 {
			return true
		}
		if !truncated {
			out.WriteByte(b)
		}
		return false
	}
	writeRune := func(r rune) bool {
		if r == 0 {
			return true
		}
		if !truncated {
			out.WriteRune(r)
		}
		return false
	}

	esc := s[i+1]
	switch esc {
	case 'a':
		return i + 2, writeByte('\a')
	case 'b':
		return i + 2, writeByte('\b')
	case 'e', 'E':
		return i + 2, writeByte(0x1b)
	case 'f':
		return i + 2, writeByte('\f')
	case 'n':
		return i + 2, writeByte('\n')
	case 'r':
		return i + 2, writeByte('\r')
	case 't':
		return i + 2, writeByte('\t')
	case 'v':
		return i + 2, writeByte('\v')
	case '\\', '\'', '"', '?':
		return i + 2, writeByte(esc)
	case 'c':
		if i+2 < len(s) {
			ctrl := s[i+2]
			if ctrl == '?' {
				return i + 3, writeByte(0x7f)
			}
			if ctrl == '\\' && i+3 < len(s) && s[i+3] == '\\' {
				return i + 4, writeByte(0x1c)
			}
			return i + 3, writeByte(ctrl & 0x1f)
		}
		if !truncated {
			out.WriteString(`\c`)
		}
		return i + 2, false
	case 'x':
		end := min(i+4, len(s))
		hexDigits := takeHex(s[i+2 : end])
		if len(hexDigits) > 0 {
			if v, err := strconv.ParseUint(hexDigits, 16, 8); err == nil {
				return i + 2 + len(hexDigits), writeByte(byte(v))
			}
		}
		if !truncated {
			out.WriteString(`\x`)
		}
		return i + 2, false
	case 'u':
		end := min(i+6, len(s))
		hexDigits := takeHex(s[i+2 : end])
		if len(hexDigits) > 0 {
			if v, err := strconv.ParseUint(hexDigits, 16, 32); err == nil && utf8.ValidRune(rune(v)) {
				return i + 2 + len(hexDigits), writeRune(rune(v))
			}
		}
		if !truncated {
			out.WriteString(`\u`)
		}
		return i + 2, false
	case 'U':
		end := min(i+10, len(s))
		hexDigits := takeHex(s[i+2 : end])
		if len(hexDigits) > 0 {
			if v, err := strconv.ParseUint(hexDigits, 16, 32); err == nil && utf8.ValidRune(rune(v)) {
				return i + 2 + len(hexDigits), writeRune(rune(v))
			}
		}
		if !truncated {
			out.WriteString(`\U`)
		}
		return i + 2, false
	default:
		if esc >= '0' && esc <= '7' {
			end := min(i+4, len(s))
			octDigits := takeOctal(s[i+1 : end])
			if v, err := strconv.ParseUint(octDigits, 8, 16); err == nil {
				return i + 1 + len(octDigits), writeByte(byte(v))
			}
		}
		if !truncated {
			out.WriteByte('\\')
			out.WriteByte(esc)
		}
		return i + 2, false
	}
}

func takeHex(s string) string {
	n := 0
	for n < len(s) && isHexDigit(s[n]) {
		n++
	}
	return s[:n]
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func takeOctal(s string) string {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '7' {
		n++
	}
	return s[:n]
}

type byteRange struct {
	start int
	end   int
}

func isQuotedHeredocDelim(w *syntax.Word) bool {
	if w == nil {
		return false
	}
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.SglQuoted, *syntax.DblQuoted:
			return true
		case *syntax.Lit:
			if strings.ContainsRune(p.Value, '\\') {
				return true
			}
		}
	}
	return false
}

// stripQuotedHeredocBodies removes literal bodies of quoted heredocs (<<'EOF', <<"EOF", <<\EOF)
// from src using the parsed Bash AST so downstream Windows ambiguity checks never inspect
// literal heredoc data lines.
func stripQuotedHeredocBodies(file *syntax.File, src string) string {
	if file == nil {
		return src
	}
	var ranges []byteRange
	syntax.Walk(file, func(node syntax.Node) bool {
		r, ok := node.(*syntax.Redirect)
		if !ok {
			return true
		}
		if (r.Op == syntax.Hdoc || r.Op == syntax.DashHdoc) && isQuotedHeredocDelim(r.Word) && r.Hdoc != nil {
			pos, end := r.Hdoc.Pos(), r.Hdoc.End()
			if pos.IsValid() && end.IsValid() && !pos.IsRecovered() && !end.IsRecovered() {
				sOff, eOff := int(pos.Offset()), int(end.Offset())
				if 0 <= sOff && sOff < eOff && eOff <= len(src) {
					ranges = append(ranges, byteRange{start: sOff, end: eOff})
				}
			}
		}
		return true
	})
	if len(ranges) == 0 {
		return src
	}
	slices.SortFunc(ranges, func(a, b byteRange) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return a.end - b.end
	})
	var out strings.Builder
	out.Grow(len(src))
	cursor := 0
	for _, rng := range ranges {
		if rng.start < cursor {
			if rng.end > cursor {
				cursor = rng.end
			}
			continue
		}
		out.WriteString(src[cursor:rng.start])
		if strings.ContainsRune(src[rng.start:rng.end], '\n') {
			out.WriteByte('\n')
		}
		cursor = rng.end
	}
	out.WriteString(src[cursor:])
	return out.String()
}

// needsWindowsPassForAST reports whether a validly parsed Bash AST contains genuine
// Windows-vs-Bash quoting/continuation ambiguities outside quoted heredoc bodies:
//  1. PowerShell backtick-newline continuations (`\n or `\r\n)
//  2. Double-quoted Windows drive/root paths ending in \"
//  3. Unquoted Windows drive/root paths ending in \ before space/tab
func needsWindowsPassForAST(file *syntax.File, src string, effectiveSrc string) bool {
	if strings.Contains(effectiveSrc, "`\n") || strings.Contains(effectiveSrc, "`\r\n") {
		return true
	}
	if file == nil {
		return false
	}

	needed := false
	// quoteStack holds the active inDblQuote state at each AST nesting level;
	// entering CmdSubst/ProcSubst resets quoting context to unquoted.
	quoteStack := []bool{false}

	syntax.Walk(file, func(node syntax.Node) bool {
		if needed {
			return false
		}
		if node == nil {
			if len(quoteStack) > 1 {
				quoteStack = quoteStack[:len(quoteStack)-1]
			}
			return true
		}

		// Skip descending into quoted heredoc bodies.
		if r, ok := node.(*syntax.Redirect); ok {
			if (r.Op == syntax.Hdoc || r.Op == syntax.DashHdoc) && isQuotedHeredocDelim(r.Word) {
				return false
			}
		}

		inDbl := quoteStack[len(quoteStack)-1]
		nextInDbl := inDbl
		switch n := node.(type) {
		case *syntax.DblQuoted:
			nextInDbl = true
			raw := sliceNodeRaw(src, n)
			if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
				if hasDblQuotedWindowsPathBS(raw[1 : len(raw)-1]) {
					needed = true
					return false
				}
			}
		case *syntax.CmdSubst, *syntax.ProcSubst:
			nextInDbl = false
		case *syntax.Lit:
			if !inDbl && hasUnquotedWindowsPathBS(n.Value) {
				needed = true
				return false
			}
		}
		quoteStack = append(quoteStack, nextInDbl)
		return true
	})

	return needed
}

func hasDblQuotedWindowsPathBS(body string) bool {
	for i := 0; i < len(body); {
		if body[i] == '\\' && i+1 < len(body) {
			if body[i+1] == '"' && isQuotedWindowsPath(body[:i]) {
				return true
			}
			i += 2
			continue
		}
		i++
	}
	return false
}

func hasUnquotedWindowsPathBS(val string) bool {
	for i := 0; i+1 < len(val); i++ {
		if val[i] == '\\' && (val[i+1] == ' ' || val[i+1] == '\t') {
			if isUnquotedWindowsPathBeforeSpace(val[:i]) {
				return true
			}
		}
	}
	return false
}

func isUnquotedWindowsPathBeforeSpace(prefix string) bool {
	if isQuotedWindowsPath(prefix) {
		return true
	}
	if strings.HasPrefix(prefix, "-") {
		if colon := strings.IndexByte(prefix, ':'); colon > 1 {
			val := prefix[colon+1:]
			if val == "" {
				flag := strings.ToLower(prefix[:colon])
				return flag == "-path" || flag == "-literalpath"
			}
			return isQuotedWindowsPath(val)
		}
	}
	return false
}

func isWinDestructiveCall(args []decodedArg) bool {
	for _, a := range args {
		switch argExecutableBasename(a) {
		case "rd", "rmdir", "remove-item", "ri", "del":
			return true
		}
	}
	return false
}

func wordHasUnquotedRootBS(w *syntax.Word) bool {
	if w == nil {
		return false
	}
	for _, part := range w.Parts {
		lit, ok := part.(*syntax.Lit)
		if !ok {
			continue
		}
		if len(lit.Value) >= 2 && lit.Value[0] == '\\' && (lit.Value[1] == ' ' || lit.Value[1] == '\t') {
			return true
		}
	}
	return false
}
