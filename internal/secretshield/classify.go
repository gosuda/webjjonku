package secretshield

import (
	"strings"
)

var nonSecretKeySuffixes = []string{
	"_FILE", "_PATH", "_DIR", "_DIRECTORY", "_HOST", "_HOSTNAME", "_PORT",
	"_USER", "_USERNAME", "_EMAIL", "_NAME", "_TYPE", "_MODE", "_ENABLED",
	"_DISABLED", "_TIMEOUT", "_TTL", "_EXPIRES", "_EXPIRY", "_LENGTH",
	"_COUNT", "_LIMIT", "_MAX", "_MIN", "_HEADER", "_ALGO", "_ALGORITHM",
	"_PREFIX", "_SUFFIX", "_SCOPE", "_SCOPES", "_ISSUER", "_AUDIENCE",
	"_PUBLIC_KEY", "_PUBKEY", "_ID", "_URL", "_URI", "_ENDPOINT",
}

func isSecretKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	norm := strings.NewReplacer("-", "_", ".", "_").Replace(upper)
	if isNonSecretKey(norm) {
		return false
	}
	for tok := range strings.SplitSeq(norm, "_") {
		switch tok {
		case "SECRET", "SECRETS", "TOKEN", "TOKENS", "PASSWORD", "PASSWD", "APIKEY", "PRIVKEY", "CREDENTIAL", "CREDENTIALS":
			return true
		}
	}
	return hasSecretPhrase(norm)
}

func isNonSecretKey(norm string) bool {
	// Explicitly exempt non-secret metadata keys.
	if norm == "PUBLIC_KEY" || norm == "PUBKEY" || norm == "PASSTHROUGH" || norm == "PASS" {
		return true
	}
	for _, suf := range nonSecretKeySuffixes {
		if strings.HasSuffix(norm, suf) {
			return true
		}
	}
	return false
}

func hasSecretPhrase(norm string) bool {
	return strings.Contains(norm, "API_KEY") ||
		strings.Contains(norm, "ACCESS_KEY") ||
		strings.Contains(norm, "PRIVATE_KEY") ||
		strings.Contains(norm, "SIGNING_KEY") ||
		strings.Contains(norm, "AUTH_KEY") ||
		strings.Contains(norm, "MASTER_KEY") ||
		strings.Contains(norm, "ENCRYPTION_KEY") ||
		strings.Contains(norm, "CLIENT_SECRET")
}

func isPlaceholder(val string) bool {
	v := strings.TrimSpace(val)
	if len(v) < 4 {
		return true
	}
	if strings.Contains(v, redactedPrefix) {
		return true
	}
	if isTemplateRef(v) {
		return true
	}
	if isRepeatedChar(v) {
		return true
	}
	lower := strings.ToLower(v)
	if isPlaceholderWord(lower) {
		return true
	}
	if hasPlaceholderPrefix(lower) {
		return true
	}
	return isTestMockSlug(lower)
}

func isTemplateRef(v string) bool {
	// Template / env-var references.
	return strings.HasPrefix(v, "$") ||
		(strings.HasPrefix(v, "<") && strings.HasSuffix(v, ">")) ||
		(strings.HasPrefix(v, "{{") && strings.HasSuffix(v, "}}")) ||
		(strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}")) ||
		(strings.HasPrefix(v, "%") && strings.HasSuffix(v, "%"))
}

func isRepeatedChar(v string) bool {
	// All repeated single char (e.g. "********", "xxxxxxxx", "00000000").
	for i := 1; i < len(v); i++ {
		if v[i] != v[0] {
			return false
		}
	}
	return true
}

func isPlaceholderWord(lower string) bool {
	switch lower {
	case "true", "false", "null", "none", "nil", "undefined", "empty",
		"redacted", "changeme", "change-me", "change_me", "replace-me", "replace_me",
		"placeholder", "example", "sample", "dummy", "fake", "mock", "test", "testing",
		"todo", "fixme", "your-api-key", "your_api_key", "your-token", "your_token",
		"your-secret", "your_secret", "your-password", "your_password",
		"insert-here", "insert_here":
		return true
	}
	return false
}

func hasPlaceholderPrefix(lower string) bool {
	for _, prefix := range []string{
		"your_", "your-", "example_", "example-", "placeholder", "dummy_", "dummy-",
		"sample_", "sample-", "changeme", "replace_me", "replace-me", "process.env.", "os.getenv(",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// isTestMockSlug detects short, low-entropy hyphen/underscore mock tokens such as
// "cli-test-token" or "mock-access-token" so unit-test fixtures are not over-masked
// by the generic secret-setting rule. High-confidence token prefixes (sk-, ghp_, AKIA,
// eyJ, etc.) bypass isPlaceholder and remain strictly masked.
func isTestMockSlug(lower string) bool {
	if len(lower) > 40 || strings.ContainsAny(lower, " \t\r\n") || !strings.ContainsAny(lower, "-_") {
		return false
	}
	parts := strings.FieldsFunc(lower, func(r rune) bool { return r == '-' || r == '_' })
	if len(parts) < 2 {
		return false
	}
	hasMockWord := false
	for _, p := range parts {
		if p == "" {
			continue
		}
		if isMockWord(p) {
			hasMockWord = true
			continue
		}
		if !isPlainMockPart(p) {
			return false
		}
	}
	return hasMockWord
}

func isMockWord(p string) bool {
	switch p {
	case "test", "testing", "mock", "fake", "dummy", "example", "sample", "fixture", "stub", "placeholder":
		return true
	}
	return false
}

func isPlainMockPart(p string) bool {
	// Reject anything resembling a real random key/hash segment.
	if len(p) >= 16 {
		return false
	}
	if len(p) >= 10 && hasMixedAlphaDigit(p) {
		return false
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func hasMixedAlphaDigit(s string) bool {
	hasAlpha := false
	hasDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			hasAlpha = true
		} else if c >= '0' && c <= '9' {
			hasDigit = true
		}
	}
	return hasAlpha && hasDigit
}

// looksLikeUnquotedCodeExpr identifies obvious source-code RHS expressions
// (field access chains like s.lease.token, function calls like getToken(),
// pointer/deref/index expressions, or type annotations) so generic setting
// scanning does not redact Go/TS/Python code while still catching raw secrets.
func looksLikeUnquotedCodeExpr(val string) bool {
	v := strings.TrimSpace(val)
	if v == "" {
		return false
	}
	// Language type declarations (e.g. "token: string", "secret: []byte", "apiKey: string | null").
	lower := strings.ToLower(v)
	switch lower {
	case "string", "str", "[]byte", "bytes", "int", "int64", "uint64", "bool", "boolean",
		"any", "unknown", "never", "void", "error", "interface{}", "object",
		"string | null", "string | undefined", "string | null | undefined":
		return true
	}
	// Pointer/dereference/channel/negation prefixes.
	if v[0] == '&' || v[0] == '*' || v[0] == '!' || strings.HasPrefix(v, "<-") {
		return true
	}
	// Function/method call, indexing, arrow functions, logical/comparison/arithmetic operators.
	if strings.ContainsAny(v, "()[]") {
		return true
	}
	for _, op := range []string{"->", "=>", "&&", "||", "==", "!=", "<-", " + ", " - "} {
		if strings.Contains(v, op) {
			return true
		}
	}
	// Dotted identifier chain (e.g. s.lease.token, cfg.Auth.Token, this.token).
	if isDottedIdentifierChain(v) {
		return true
	}
	return false
}

func isDottedIdentifierChain(v string) bool {
	if strings.HasPrefix(v, "eyJ") || !strings.Contains(v, ".") || strings.ContainsAny(v, " \t:/@-") {
		return false
	}
	segs := strings.Split(v, ".")
	if len(segs) < 2 {
		return false
	}
	for _, seg := range segs {
		if !isIdentSegment(seg) {
			return false
		}
	}
	return true
}

func isIdentSegment(seg string) bool {
	if seg == "" || len(seg) > 24 {
		return false
	}
	if !isIdentStart(seg[0]) {
		return false
	}
	for i := 1; i < len(seg); i++ {
		if !isIdentPart(seg[i]) {
			return false
		}
	}
	if len(seg) >= 12 && hasMixedAlphaDigit(strings.ToLower(seg)) {
		return false
	}
	return true
}

// isHarmlessContainerUncovered reports whether the bytes inside a container span that
// are not covered by its enclosed higher-priority span(s) are strictly harmless
// (exact match, an auth scheme prefix such as "Bearer "/"Basic ", or a credentialed URL
// shell "https?://<cred>@host/path" with no whitespace).
func isHarmlessContainerUncovered(s string, cand span, overlapping []span) bool {
	if len(overlapping) == 1 && isSingleCoverHarmless(s, cand, overlapping[0]) {
		return true
	}
	return isURLCoverHarmless(s, cand, overlapping)
}

func isSingleCoverHarmless(s string, cand span, p span) bool {
	prefix := s[cand.start:p.start]
	suffix := s[p.end:cand.end]
	if prefix == "" && suffix == "" {
		return true
	}
	if suffix == "" && isAuthSchemePrefixOnly(prefix) {
		return true
	}
	// Unquoted setting line (e.g. log message "token: wja_... end"): if the token
	// starts at the value start (or after "Bearer "/"Basic ") and trailing text is
	// separated by whitespace, keep the specific token label and preserve the log prose.
	return isUnquotedValueCover(cand, prefix, suffix)
}

func isUnquotedValueCover(cand span, prefix string, suffix string) bool {
	return cand.priority == 16 && !cand.quoted &&
		(prefix == "" || isAuthSchemePrefixOnly(prefix)) &&
		len(suffix) > 0 && (suffix[0] == ' ' || suffix[0] == '\t')
}

func isURLCoverHarmless(s string, cand span, overlapping []span) bool {
	if cand.priority >= 15 && len(overlapping) >= 1 && overlapping[0].ruleIdx == ruleURLCredential {
		p0 := overlapping[0]
		prefix := strings.ToLower(s[cand.start:p0.start])
		return (prefix == "http://" || prefix == "https://") &&
			p0.end < cand.end && s[p0.end] == '@' &&
			!strings.ContainsAny(s[p0.end:cand.end], " \t\r\n")
	}
	return false
}

func isAuthSchemePrefixOnly(prefix string) bool {
	lower := strings.ToLower(prefix)
	for _, scheme := range []string{"bearer", "basic"} {
		if strings.HasPrefix(lower, scheme) && len(prefix) > len(scheme) {
			if strings.Trim(prefix[len(scheme):], " \t") == "" {
				return true
			}
		}
	}
	return false
}

// isCleanlyRedactedSecretValue reports whether a masked secret-field value has no
// unredacted secret bytes alongside its redaction marker(s).
func isCleanlyRedactedSecretValue(s string) bool {
	trimmed := strings.TrimSpace(s)
	if isSingleRedactedMarker(trimmed) {
		return true
	}
	if rest, ok := trimAuthSchemePrefix(trimmed); ok && isSingleRedactedMarker(rest) {
		return true
	}
	return isCleanRedactedURLShell(trimmed)
}

func isSingleRedactedMarker(s string) bool {
	if strings.HasPrefix(s, redactedPrefix) && strings.HasSuffix(s, "]") {
		return strings.IndexByte(s, ']') == len(s)-1
	}
	if strings.HasPrefix(s, "{{secret:") && strings.HasSuffix(s, "}}") {
		if loc := rePlaceholderGrammar.FindStringIndex(s); loc != nil && loc[0] == 0 && loc[1] == len(s) {
			return true
		}
	}
	return false
}

func trimAuthSchemePrefix(s string) (string, bool) {
	lower := strings.ToLower(s)
	for _, scheme := range []string{"bearer", "basic"} {
		if strings.HasPrefix(lower, scheme) && len(s) > len(scheme) && (s[len(scheme)] == ' ' || s[len(scheme)] == '\t') {
			return strings.TrimLeft(s[len(scheme):], " \t"), true
		}
	}
	return "", false
}

func isCleanRedactedURLShell(s string) bool {
	lower := strings.ToLower(s)
	var rest string
	switch {
	case strings.HasPrefix(lower, "https://"):
		rest = s[len("https://"):]
	case strings.HasPrefix(lower, "http://"):
		rest = s[len("http://"):]
	default:
		return false
	}
	atIdx := strings.IndexByte(rest, '@')
	if atIdx <= 0 {
		return false
	}
	credPart := rest[:atIdx]
	if credPart != "[REDACTED: URL credential]" && !isSingleRedactedMarker(credPart) {
		return false
	}
	afterAt := rest[atIdx+1:]
	return afterAt != "" && !strings.ContainsAny(afterAt, " \t\r\n")
}
