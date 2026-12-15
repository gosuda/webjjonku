package secretshield

import (
	"path/filepath"
	"strings"
)

func findSecretSettingSpans(s string, initialInCode bool) []span {
	var spans []span
	inCode := initialInCode
	offset := 0
	for offset <= len(s) {
		nlIdx := strings.IndexByte(s[offset:], '\n')
		var lineEnd int
		var nextOffset int
		if nlIdx < 0 {
			lineEnd = len(s)
			nextOffset = len(s) + 1
		} else {
			lineEnd = offset + nlIdx
			nextOffset = lineEnd + 1
		}
		line := s[offset:lineEnd]
		line = strings.TrimSuffix(line, "\r")

		trimmed := strings.TrimSpace(line)
		if secInCode, updated := detectSectionCodeContext(trimmed); updated {
			inCode = secInCode
		}
		lineInCode := inCode || grepPrefixIsCodePath(line)

		if !isTestPassLine(trimmed) {
			prefixLen := stripDisplayPrefix(line)
			effective := line[prefixLen:]
			if !isTestPassLine(strings.TrimSpace(effective)) {
				if m := reSettingLine.FindStringSubmatchIndex(effective); m != nil {
					openQ := effective[m[4]:m[5]]
					key := effective[m[6]:m[7]]
					closeQ := effective[m[8]:m[9]]
					if openQ == closeQ && isSecretKey(key) {
						sepRaw := effective[m[10]:m[11]]
						sepTrim := strings.TrimSpace(sepRaw)
						valRelStart := m[12]
						valRaw := effective[valRelStart:]
						isGoShortDecl := false
						if sepTrim == ":" && strings.HasPrefix(valRaw, "=") {
							isGoShortDecl = true
							trimAfter := strings.TrimLeft(valRaw[1:], " \t")
							valRelStart += len(valRaw) - len(trimAfter)
							valRaw = trimAfter
						}
						innerStart, innerEnd, quoted, ok := extractSettingValueSpan(valRaw)
						if ok {
							valStr := valRaw[innerStart:innerEnd]
							if !quoted && (lineInCode || isGoShortDecl || looksLikeUnquotedCodeExpr(valStr) || looksLikeUnquotedCodeAssignment(key, sepRaw, valStr)) {
								// Skip unquoted source-code expressions/identifiers such as "token = initialToken"
								// or "cfg.Relay.Token = envTok". High-confidence token prefixes (sk-, ghp_, AKIA,
								// eyJ, etc.) and quoted literals are still caught independently.
							} else if !isPlaceholder(valStr) {
								spans = append(spans, span{
									start:       offset + prefixLen + valRelStart + innerStart,
									end:         offset + prefixLen + valRelStart + innerEnd,
									priority:    16,
									ruleIdx:     ruleSecretSetting,
									reversible:  true,
									container:   true,
									quoted:      quoted,
									replacement: "[REDACTED: secret setting]",
								})
							}
						}
					}
				}
			}
		}

		if nextOffset > len(s) {
			break
		}
		offset = nextOffset
	}
	return spans
}

// isQuotedStringCodePath reports whether path belongs to a programming language
// where string literals must be quoted, so unquoted RHS identifiers on assignment
// lines are variables rather than raw secret literals.
func isQuotedStringCodePath(p string) bool {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(p)))
	switch ext {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs",
		".py", ".pyi", ".rs", ".java", ".kt", ".kts",
		".c", ".cc", ".cpp", ".cxx", ".h", ".hpp",
		".cs", ".swift", ".rb", ".php", ".scala", ".zig":
		return true
	default:
		return false
	}
}

// detectSectionCodeContext inspects tool output section headers ([PATH#TAG],
// [PATH#NEW], diff --git, +++ b/PATH, --- a/PATH) to track whether subsequent
// lines belong to a quoted-string source code file or a config/env/text file.
func detectSectionCodeContext(trimmed string) (isCode bool, updated bool) {
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		inner := trimmed[1 : len(trimmed)-1]
		if hashIdx := strings.LastIndexByte(inner, '#'); hashIdx > 0 {
			tag := inner[hashIdx+1:]
			if len(tag) == 4 || strings.EqualFold(tag, "NEW") {
				return isQuotedStringCodePath(inner[:hashIdx]), true
			}
		}
	}
	if strings.HasPrefix(trimmed, "diff --git ") {
		fields := strings.Fields(trimmed)
		if len(fields) >= 4 {
			return isQuotedStringCodePath(strings.TrimPrefix(fields[3], "b/")), true
		}
	}
	if strings.HasPrefix(trimmed, "+++ ") {
		p := strings.TrimSpace(trimmed[4:])
		if p != "/dev/null" {
			return isQuotedStringCodePath(strings.TrimPrefix(p, "b/")), true
		}
	}
	return false, false
}

// grepPrefixIsCodePath checks single-line grep matches shaped like "path/to/file.go:123:...".
func grepPrefixIsCodePath(line string) bool {
	colon := strings.IndexByte(line, ':')
	if colon <= 1 || colon > 260 {
		return false
	}
	pathPart := strings.TrimSpace(line[:colon])
	if strings.ContainsAny(pathPart, " \t=\"'") {
		return false
	}
	return isQuotedStringCodePath(pathPart)
}

// looksLikeUnquotedCodeAssignment detects source-code variable assignments even
// when no file-path header is present (for example "cfg.Relay.Token = envTok" or
// "token = initialToken"), while preserving unquoted .env/YAML secrets such as
// "DB_PASSWORD=realProdPassword99" or "password: supersecretvalue".
func looksLikeUnquotedCodeAssignment(key, sepRaw, val string) bool {
	if !strings.Contains(sepRaw, "=") {
		return false
	}
	// Require spaced assignment (" = ") typical of Go/JS/TS/Python/Rust code rather than .env ("KEY=VAL").
	if len(sepRaw) < 3 || (sepRaw[0] != ' ' && sepRaw[0] != '\t') || (sepRaw[len(sepRaw)-1] != ' ' && sepRaw[len(sepRaw)-1] != '\t') {
		return false
	}
	v := strings.TrimSpace(val)
	if v == "" {
		return false
	}
	// 1. Dotted struct/object LHS (e.g. cfg.Relay.Token = envTok, s.token = tok)
	// with a plain identifier RHS.
	if isDottedCodeLHS(key) && isSimpleCodeIdentifier(v) {
		return true
	}
	// 2. Non-ALL_CAPS variable LHS (e.g. token = initialToken) with a pure-alpha
	// camelCase or snake_case identifier RHS (no digits or secret punctuation).
	if hasLowerASCII(key) && isPureAlphaCodeIdentifier(v) {
		return true
	}
	return false
}

func isDottedCodeLHS(key string) bool {
	if !strings.Contains(key, ".") || !hasLowerASCII(key) {
		return false
	}
	return isDottedIdentifierChain(key)
}

func hasLowerASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'a' && s[i] <= 'z' {
			return true
		}
	}
	return false
}

func isSimpleCodeIdentifier(v string) bool {
	if len(v) == 0 || len(v) > 40 {
		return false
	}
	if !((v[0] >= 'a' && v[0] <= 'z') || (v[0] >= 'A' && v[0] <= 'Z') || v[0] == '_') {
		return false
	}
	for i := 1; i < len(v); i++ {
		c := v[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	// Reject long mixed-alpha-digit strings that could be random tokens/passwords.
	if len(v) >= 10 && hasMixedAlphaDigit(strings.ToLower(v)) {
		return false
	}
	return true
}

func isPureAlphaCodeIdentifier(v string) bool {
	if len(v) < 2 || len(v) > 40 {
		return false
	}
	if !((v[0] >= 'a' && v[0] <= 'z') || (v[0] >= 'A' && v[0] <= 'Z') || v[0] == '_') {
		return false
	}
	hasCamel := false
	hasUnderscore := false
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c == '_' {
			hasUnderscore = true
			continue
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
		if i > 0 && v[i-1] >= 'a' && v[i-1] <= 'z' && c >= 'A' && c <= 'Z' {
			hasCamel = true
		}
	}
	return hasCamel || hasUnderscore
}

// isLowEntropyIdentifierWord reports whether raw is a short pure-letter/underscore
// identifier (no digits or symbols, < 20 bytes) that must not be promoted into
// context-free global Vault rescanning where it would poison unrelated code identifiers.
func isLowEntropyIdentifierWord(raw string) bool {
	if len(raw) == 0 || len(raw) >= 20 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_') {
			return false
		}
	}
	return true
}

// stripDisplayPrefix skips optional read_file/grep line-number prefixes ("\d+:")
// and/or unified-diff prefixes ("+" or "-", excluding "+++"/"---") and returns
// the byte offset where the underlying source line starts.
func stripDisplayPrefix(line string) int {
	pos := 0
	if n := matchLineNumPrefix(line); n > 0 {
		pos = n
	}
	rest := line[pos:]
	if len(rest) > 0 && (rest[0] == '+' || rest[0] == '-') &&
		!strings.HasPrefix(rest, "+++") && !strings.HasPrefix(rest, "---") {
		pos++
		if n := matchLineNumPrefix(line[pos:]); n > 0 {
			pos += n
		}
	}
	return pos
}

func matchLineNumPrefix(s string) int {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i > 0 && i < len(s) && s[i] == ':' {
		return i + 1
	}
	return 0
}

func isTestPassLine(trimmed string) bool {
	if strings.HasPrefix(trimmed, "PASS:") || strings.HasPrefix(trimmed, "--- PASS:") {
		return true
	}
	return false
}

func extractSettingValueSpan(valRaw string) (int, int, bool, bool) {
	trimmedRight := strings.TrimRight(valRaw, " \t")
	if trimmedRight == "" {
		return 0, 0, false, false
	}

	// Quoted value: "..." or '...'
	if trimmedRight[0] == '"' || trimmedRight[0] == '\'' {
		quote := trimmedRight[0]
		for i := 1; i < len(trimmedRight); i++ {
			if trimmedRight[i] == '\\' && quote == '"' && i+1 < len(trimmedRight) {
				i++
				continue
			}
			if trimmedRight[i] == quote {
				return 1, i, true, i > 1
			}
		}
		return 0, 0, false, false
	}

	// Unquoted value: stop at inline comment (# preceded by space) or trailing comma/semicolon.
	end := len(trimmedRight)
	for i := 0; i < len(trimmedRight); i++ {
		if trimmedRight[i] == '#' && i > 0 && (trimmedRight[i-1] == ' ' || trimmedRight[i-1] == '\t') {
			end = i
			break
		}
	}
	candidate := strings.TrimRight(trimmedRight[:end], " \t,;")
	if candidate == "" {
		return 0, 0, false, false
	}
	return 0, len(candidate), false, true
}

func stripMatchingQuotesRange(raw string, absStart, absEnd int) (int, int) {
	if len(raw) >= 2 {
		if (raw[0] == '"' && raw[len(raw)-1] == '"') || (raw[0] == '\'' && raw[len(raw)-1] == '\'') {
			return absStart + 1, absEnd - 1
		}
	}
	return absStart, absEnd
}
