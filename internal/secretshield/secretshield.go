package secretshield

import (
	"errors"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const (
	redactedPrefix = "[REDACTED:"

	// Stable built-in rule indices for reversible {{secret:builtin<i>:<n>}} placeholders.
	rulePEMKey        = -1 // Multi-line PEM blocks stay non-reversible.
	ruleAWSAccessKey  = 0
	ruleGitHubToken   = 1
	ruleSlackToken    = 2
	ruleGoogleAPIKey  = 3
	ruleAnthropicKey  = 4
	ruleOpenAIKey     = 5
	ruleStripeKey     = 6
	ruleJWT           = 7
	ruleWebJjonkuTok  = 8
	ruleAuthHeader    = 9
	ruleBearerToken   = 10
	ruleURLCredential = 11
	ruleQuerySecret   = 12
	ruleCLISecret     = 13
	ruleSecretSetting = 14
)

var (
	dynMu      sync.RWMutex
	dynSecrets = map[string]struct{}{}

	// rePlaceholderGrammar matches reversible secret placeholders emitted by Vault
	// (and compatible dalgona secret placeholder forms) so UnmaskStrict fails closed
	// on unknown tokens matching this grammar while ignoring unrelated {{...}} templates.
	rePlaceholderGrammar = regexp.MustCompile(`\{\{secret:(?:builtin[0-9]+:[0-9]+|pattern[0-9]+:[0-9]+|keyword:[0-9]+|auth:[A-Za-z0-9_.-]+(?::(?:access|refresh))?|[A-Z0-9_]+(?:_API_KEY|_TOKEN|_SECRET|_PASSWORD))\}\}`)
)

// RegisterDynamicSecret registers an exact runtime secret (such as a user-configured
// static auth key) so MaskString always redacts it even when it has no standard prefix.
func RegisterDynamicSecret(secret string) {
	s := strings.TrimSpace(secret)
	if len(s) < 16 {
		return
	}
	dynMu.Lock()
	dynSecrets[s] = struct{}{}
	dynMu.Unlock()
}

// UnregisterDynamicSecret removes a previously registered runtime secret.
func UnregisterDynamicSecret(secret string) {
	s := strings.TrimSpace(secret)
	if s == "" {
		return
	}
	dynMu.Lock()
	delete(dynSecrets, s)
	dynMu.Unlock()
}

func snapshotDynamicSecrets() []string {
	dynMu.RLock()
	defer dynMu.RUnlock()
	if len(dynSecrets) == 0 {
		return nil
	}
	out := make([]string, 0, len(dynSecrets))
	for k := range dynSecrets {
		out = append(out, k)
	}
	return out
}

type span struct {
	start            int
	end              int
	priority         int
	ruleIdx          int
	reversible       bool
	container        bool
	quoted           bool
	replacement      string
	knownPlaceholder string
}

type knownSecret struct {
	raw         string
	placeholder string
	ruleIdx     int
}

var (
	rePEMBegin      = regexp.MustCompile(`-----BEGIN ((?:[A-Z0-9]+ )*)PRIVATE KEY( BLOCK)?-----`)
	reAnthropicKey  = regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{32,}`)
	reOpenAIKey     = regexp.MustCompile(`\bsk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_-]{32,}`)
	reGitHubToken   = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{22,})\b`)
	reAWSAccessKey  = regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)
	reStripeKey     = regexp.MustCompile(`\b[sr]k_(?:live|test)_[0-9A-Za-z]{20,}\b`)
	reSlackToken    = regexp.MustCompile(`\bxox[abprs]-[0-9A-Za-z-]{10,}`)
	reGoogleAPIKey  = regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35,}`)
	reJWT           = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
	reWebJjonkuTok  = regexp.MustCompile(`\b(?:wja|wjr|wjsec|wjm|wjb|wjk)_[A-Za-z0-9_-]{16,}`)
	reAuthHeader    = regexp.MustCompile(`(?i)\b(Authorization[ \t]*:[ \t]*(?:Bearer|Basic)[ \t]+)([A-Za-z0-9._~+/=-]{8,})`)
	reBearerToken   = regexp.MustCompile(`(?i)\b(Bearer[ \t]+)([A-Za-z0-9._~+/=-]{16,})`)
	reCredURL       = regexp.MustCompile(`\b(https?://)([^/\s:@]+):([^/\s@]+)@`)
	reQuerySecret   = regexp.MustCompile(`(?i)([?&](?:x-amz-signature|x-amz-security-token|x-amz-credential|access_token|refresh_token|id_token|api_key|apikey|client_secret|sig|signature|token)=)([^&#\s"'<>]+)`)
	reCLISecretFlag = regexp.MustCompile(`(?i)((?:^|[\s"'(\[])--?(?:api[-_]?key|token|access[-_]?token|refresh[-_]?token|password|passwd|secret|client[-_]?secret|auth[-_]?token)(?:=|[ \t]+))("[^"\r\n]+"|'[^'\r\n]+'|[^\s"'&;|)]+)`)
	reSettingLine   = regexp.MustCompile(`^([ \t]*(?:export[ \t]+)?)(["']?)([A-Za-z_][A-Za-z0-9_.-]*)(["']?)([ \t]*[:=][ \t]*)(.*)$`)
)

// MaskString redacts secrets from s using Go RE2-safe patterns and returns the
// masked string together with the number of distinct redacted spans.
func MaskString(s string) (string, int) {
	return maskStringWithContext(s, false)
}

// MaskStringForPath behaves like MaskString while using filePath's extension to
// distinguish quoted-string source code files (such as .go, .ts, .py, .rs) from
// config/env files where unquoted secret values appear.
func MaskStringForPath(filePath, s string) (string, int) {
	return maskStringWithContext(s, isQuotedStringCodePath(filePath))
}

func maskStringWithContext(s string, initialInCode bool) (string, int) {
	accepted := findAcceptedSpansWithContext(s, nil, initialInCode)
	if len(accepted) == 0 {
		return s, 0
	}

	var b strings.Builder
	b.Grow(len(s))
	cursor := 0
	for _, sp := range accepted {
		b.WriteString(s[cursor:sp.start])
		b.WriteString(sp.replacement)
		cursor = sp.end
	}
	b.WriteString(s[cursor:])
	return b.String(), len(accepted)
}

func findAcceptedSpans(s string, extraKnown []knownSecret) []span {
	return findAcceptedSpansWithContext(s, extraKnown, false)
}

func findAcceptedSpansWithContext(s string, extraKnown []knownSecret, initialInCode bool) []span {
	if s == "" {
		return nil
	}

	// Never scan inside existing reversible placeholders.
	var protected [][2]int
	if strings.Contains(s, "{{secret:") {
		for _, m := range rePlaceholderGrammar.FindAllStringIndex(s, -1) {
			protected = append(protected, [2]int{m[0], m[1]})
		}
	}
	overlapsProtected := func(start, end int) bool {
		for _, p := range protected {
			if start < p[1] && p[0] < end {
				return true
			}
		}
		return false
	}

	var spans []span

	// 1. PEM private keys (RE2 header + literal matching END scan; always non-reversible).
	for _, m := range rePEMBegin.FindAllStringSubmatchIndex(s, -1) {
		headStart, headEnd := m[0], m[1]
		sub1 := ""
		if m[2] >= 0 && m[3] >= 0 {
			sub1 = s[m[2]:m[3]]
		}
		sub2 := ""
		if m[4] >= 0 && m[5] >= 0 {
			sub2 = s[m[4]:m[5]]
		}
		endMarker := "-----END " + sub1 + "PRIVATE KEY" + sub2 + "-----"
		rest := s[headEnd:]
		relEnd := strings.Index(rest, endMarker)
		if relEnd < 0 {
			// Truncated PEM private key (e.g. cut by read_file range or token budget):
			// redact contiguous PEM/base64 body lines so key material never leaks.
			if truncEnd := findTruncatedPEMEnd(rest); truncEnd > 0 {
				spans = append(spans, span{
					start:       headStart,
					end:         headEnd + truncEnd,
					priority:    1,
					ruleIdx:     rulePEMKey,
					reversible:  false,
					replacement: "[REDACTED: private key]",
				})
			}
			continue
		}
		// Skip unclosed or mismatched BEGIN headers if another BEGIN or END marker
		// intervenes before the matching END marker.
		body := rest[:relEnd]
		if strings.Contains(body, "-----BEGIN ") || strings.Contains(body, "-----END ") {
			continue
		}
		spans = append(spans, span{
			start:       headStart,
			end:         headEnd + relEnd + len(endMarker),
			priority:    1,
			ruleIdx:     rulePEMKey,
			reversible:  false,
			replacement: "[REDACTED: private key]",
		})
	}

	// 1b. Live runtime dynamic secrets (Hub auth keys) are always non-reversible and high priority.
	for _, dyn := range snapshotDynamicSecrets() {
		searchFrom := 0
		for searchFrom < len(s) {
			idx := strings.Index(s[searchFrom:], dyn)
			if idx < 0 {
				break
			}
			absStart := searchFrom + idx
			spans = append(spans, span{
				start:       absStart,
				end:         absStart + len(dyn),
				priority:    1,
				ruleIdx:     ruleWebJjonkuTok,
				reversible:  false,
				replacement: "[REDACTED: WebJjonku token]",
			})
			searchFrom = absStart + len(dyn)
		}
	}

	// 1c. Previously vaulted known single-line secrets (>= 8 bytes, sorted longest-first)
	// so secrets copied out of context still map back to their stable placeholder.
	for _, ks := range extraKnown {
		if ks.raw == "" {
			continue
		}
		searchFrom := 0
		for searchFrom < len(s) {
			idx := strings.Index(s[searchFrom:], ks.raw)
			if idx < 0 {
				break
			}
			absStart := searchFrom + idx
			absEnd := absStart + len(ks.raw)
			if !overlapsProtected(absStart, absEnd) {
				spans = append(spans, span{
					start:            absStart,
					end:              absEnd,
					priority:         2,
					ruleIdx:          ks.ruleIdx,
					reversible:       true,
					replacement:      "[REDACTED: secret setting]",
					knownPlaceholder: ks.placeholder,
				})
			}
			searchFrom = absEnd
		}
	}

	// 2. Anthropic key (matched before OpenAI).
	for _, m := range reAnthropicKey.FindAllStringIndex(s, -1) {
		spans = append(spans, span{start: m[0], end: m[1], priority: 2, ruleIdx: ruleAnthropicKey, reversible: true, replacement: "[REDACTED: Anthropic key]"})
	}

	// 3. OpenAI key (explicitly skipping sk-ant-).
	for _, m := range reOpenAIKey.FindAllStringIndex(s, -1) {
		if strings.HasPrefix(s[m[0]:m[1]], "sk-ant-") {
			continue
		}
		spans = append(spans, span{start: m[0], end: m[1], priority: 3, ruleIdx: ruleOpenAIKey, reversible: true, replacement: "[REDACTED: OpenAI key]"})
	}

	// 4. GitHub token.
	for _, m := range reGitHubToken.FindAllStringIndex(s, -1) {
		spans = append(spans, span{start: m[0], end: m[1], priority: 4, ruleIdx: ruleGitHubToken, reversible: true, replacement: "[REDACTED: GitHub token]"})
	}

	// 5. AWS access key.
	for _, m := range reAWSAccessKey.FindAllStringIndex(s, -1) {
		spans = append(spans, span{start: m[0], end: m[1], priority: 5, ruleIdx: ruleAWSAccessKey, reversible: true, replacement: "[REDACTED: AWS access key]"})
	}

	// 6. Stripe key.
	for _, m := range reStripeKey.FindAllStringIndex(s, -1) {
		spans = append(spans, span{start: m[0], end: m[1], priority: 6, ruleIdx: ruleStripeKey, reversible: true, replacement: "[REDACTED: Stripe key]"})
	}

	// 7. Slack token.
	for _, m := range reSlackToken.FindAllStringIndex(s, -1) {
		spans = append(spans, span{start: m[0], end: m[1], priority: 7, ruleIdx: ruleSlackToken, reversible: true, replacement: "[REDACTED: Slack token]"})
	}

	// 8. Google API key (exact 39-char boundary equivalent to (?![0-9A-Za-z_-])).
	for _, m := range reGoogleAPIKey.FindAllStringIndex(s, -1) {
		if m[1]-m[0] != 39 || strings.HasPrefix(s[m[1]:], redactedPrefix) {
			continue
		}
		spans = append(spans, span{start: m[0], end: m[1], priority: 8, ruleIdx: ruleGoogleAPIKey, reversible: true, replacement: "[REDACTED: Google API key]"})
	}

	// 9. JWT.
	for _, m := range reJWT.FindAllStringIndex(s, -1) {
		spans = append(spans, span{start: m[0], end: m[1], priority: 9, ruleIdx: ruleJWT, reversible: true, replacement: "[REDACTED: JWT]"})
	}

	// 10. WebJjonku token regex (workspace fixtures/configs; dynamic live Hub keys handled above as non-reversible).
	for _, m := range reWebJjonkuTok.FindAllStringIndex(s, -1) {
		spans = append(spans, span{start: m[0], end: m[1], priority: 10, ruleIdx: ruleWebJjonkuTok, reversible: true, replacement: "[REDACTED: WebJjonku token]"})
	}

	// 11. Authorization Bearer/Basic header and standalone Bearer token.
	for _, m := range reAuthHeader.FindAllStringSubmatchIndex(s, -1) {
		val := s[m[4]:m[5]]
		if isPlaceholder(val) || strings.HasPrefix(s[m[5]:], redactedPrefix) {
			continue
		}
		spans = append(spans, span{start: m[4], end: m[5], priority: 11, ruleIdx: ruleAuthHeader, reversible: true, container: true, replacement: "[REDACTED: auth token]"})
	}
	for _, m := range reBearerToken.FindAllStringSubmatchIndex(s, -1) {
		val := s[m[4]:m[5]]
		if isPlaceholder(val) || strings.HasPrefix(s[m[5]:], redactedPrefix) {
			continue
		}
		spans = append(spans, span{start: m[4], end: m[5], priority: 12, ruleIdx: ruleBearerToken, reversible: true, container: true, replacement: "[REDACTED: Bearer token]"})
	}

	// 12. Credentialed URL (https?://user:pass@).
	for _, m := range reCredURL.FindAllStringSubmatchIndex(s, -1) {
		user := s[m[4]:m[5]]
		pass := s[m[6]:m[7]]
		if (isPlaceholder(pass) && isPlaceholder(user)) ||
			strings.Contains(user, redactedPrefix) ||
			strings.Contains(pass, redactedPrefix) ||
			overlapsProtected(m[4], m[7]) {
			continue
		}
		spans = append(spans, span{start: m[4], end: m[7], priority: 13, ruleIdx: ruleURLCredential, reversible: true, container: true, replacement: "[REDACTED: URL credential]"})
	}

	// 14a. Query-string signatures & secret query params.
	for _, m := range reQuerySecret.FindAllStringSubmatchIndex(s, -1) {
		val := s[m[4]:m[5]]
		if isPlaceholder(val) || strings.HasPrefix(s[m[5]:], redactedPrefix) {
			continue
		}
		spans = append(spans, span{start: m[4], end: m[5], priority: 14, ruleIdx: ruleQuerySecret, reversible: true, container: true, replacement: "[REDACTED: query secret]"})
	}

	// 14b. CLI secret flags (--api-key=, --token=, --password=).
	for _, m := range reCLISecretFlag.FindAllStringSubmatchIndex(s, -1) {
		valStart, valEnd := m[4], m[5]
		rawVal := s[valStart:valEnd]
		innerStart, innerEnd := stripMatchingQuotesRange(rawVal, valStart, valEnd)
		innerVal := s[innerStart:innerEnd]
		if strings.HasPrefix(innerVal, "-") || isPlaceholder(innerVal) || strings.HasPrefix(s[valEnd:], redactedPrefix) {
			continue
		}
		spans = append(spans, span{start: innerStart, end: innerEnd, priority: 15, ruleIdx: ruleCLISecret, reversible: true, container: true, replacement: "[REDACTED: CLI secret]"})
	}

	// 13. Secret-named env/config settings (line-by-line with quote match, file-type context & PASS: exemption).
	spans = append(spans, findSecretSettingSpans(s, initialInCode)...)

	if len(spans) == 0 {
		return nil
	}

	// Accept spans in priority order. When a container span (credentialed URL, auth/Bearer
	// header, query secret, CLI flag, or secret setting) strictly encloses higher-priority
	// span(s) and leaves uncovered secret bytes outside them, replace the enclosed spans
	// with the full container span so zero plaintext secret bytes leak.
	sort.SliceStable(spans, func(i, j int) bool {
		if spans[i].priority != spans[j].priority {
			return spans[i].priority < spans[j].priority
		}
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end > spans[j].end
	})

	accepted := make([]span, 0, len(spans))
	for _, cand := range spans {
		if cand.start >= cand.end || overlapsProtected(cand.start, cand.end) {
			continue
		}
		var overlapping []span
		fullyCovered := false
		partiallyOutside := false
		for _, prev := range accepted {
			if cand.start < prev.end && prev.start < cand.end {
				if prev.start <= cand.start && cand.end <= prev.end {
					fullyCovered = true
					break
				}
				if prev.start < cand.start || prev.end > cand.end {
					partiallyOutside = true
				}
				overlapping = append(overlapping, prev)
			}
		}
		if fullyCovered {
			continue
		}
		if len(overlapping) == 0 {
			accepted = append(accepted, cand)
			continue
		}
		if !cand.container || partiallyOutside {
			continue
		}
		sort.Slice(overlapping, func(i, j int) bool {
			return overlapping[i].start < overlapping[j].start
		})
		if isHarmlessContainerUncovered(s, cand, overlapping) {
			continue
		}
		filtered := accepted[:0]
		for _, prev := range accepted {
			if cand.start < prev.end && prev.start < cand.end {
				continue
			}
			filtered = append(filtered, prev)
		}
		accepted = append(filtered, cand)
	}

	if len(accepted) == 0 {
		return nil
	}

	sort.Slice(accepted, func(i, j int) bool {
		return accepted[i].start < accepted[j].start
	})
	return accepted
}

// MaskJSONValue recursively masks secrets in strings, slices, and maps.
func MaskJSONValue(v any) (any, int) {
	switch val := v.(type) {
	case nil:
		return nil, 0
	case string:
		return MaskString(val)
	case []string:
		out := make([]string, len(val))
		total := 0
		for i, item := range val {
			m, n := MaskString(item)
			out[i] = m
			total += n
		}
		return out, total
	case []any:
		out := make([]any, len(val))
		total := 0
		for i, item := range val {
			m, n := MaskJSONValue(item)
			out[i] = m
			total += n
		}
		return out, total
	case map[string]string:
		out := make(map[string]string, len(val))
		total := 0
		for k, item := range val {
			m, n := MaskString(item)
			if isSecretKey(k) && !isPlaceholder(item) && (n == 0 || !isCleanlyRedactedSecretValue(m)) {
				out[k] = "[REDACTED: secret setting]"
				total++
			} else {
				out[k] = m
				total += n
			}
		}
		return out, total
	case map[string]any:
		out := make(map[string]any, len(val))
		total := 0
		for k, item := range val {
			if str, ok := item.(string); ok {
				m, n := MaskString(str)
				if isSecretKey(k) && !isPlaceholder(str) && (n == 0 || !isCleanlyRedactedSecretValue(m)) {
					out[k] = "[REDACTED: secret setting]"
					total++
				} else {
					out[k] = m
					total += n
				}
				continue
			}
			m, n := MaskJSONValue(item)
			out[k] = m
			total += n
		}
		return out, total
	default:
		return v, 0
	}
}

// MaskError redacts secrets from err.Error(). If no secrets were found, err is
// returned unmodified so callers retain error identity. If redaction occurred,
// a new sanitized error is returned without wrapping the unmasked original.
func MaskError(err error) error {
	if err == nil {
		return nil
	}
	masked, n := MaskString(err.Error())
	if n == 0 {
		return err
	}
	return errors.New(masked)
}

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

	// Explicitly exempt non-secret metadata keys.
	if norm == "PUBLIC_KEY" || norm == "PUBKEY" || norm == "PASSTHROUGH" || norm == "PASS" {
		return false
	}
	for _, suf := range nonSecretKeySuffixes {
		if strings.HasSuffix(norm, suf) {
			return false
		}
	}

	tokens := strings.Split(norm, "_")
	for _, tok := range tokens {
		switch tok {
		case "SECRET", "SECRETS", "TOKEN", "TOKENS", "PASSWORD", "PASSWD", "APIKEY", "PRIVKEY", "CREDENTIAL", "CREDENTIALS":
			return true
		}
	}

	if strings.Contains(norm, "API_KEY") ||
		strings.Contains(norm, "ACCESS_KEY") ||
		strings.Contains(norm, "PRIVATE_KEY") ||
		strings.Contains(norm, "SIGNING_KEY") ||
		strings.Contains(norm, "AUTH_KEY") ||
		strings.Contains(norm, "MASTER_KEY") ||
		strings.Contains(norm, "ENCRYPTION_KEY") ||
		strings.Contains(norm, "CLIENT_SECRET") {
		return true
	}

	return false
}

func isPlaceholder(val string) bool {
	v := strings.TrimSpace(val)
	if len(v) < 4 {
		return true
	}
	if strings.Contains(v, redactedPrefix) {
		return true
	}
	// Template / env-var references.
	if strings.HasPrefix(v, "$") ||
		(strings.HasPrefix(v, "<") && strings.HasSuffix(v, ">")) ||
		(strings.HasPrefix(v, "{{") && strings.HasSuffix(v, "}}")) ||
		(strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}")) ||
		(strings.HasPrefix(v, "%") && strings.HasSuffix(v, "%")) {
		return true
	}

	// All repeated single char (e.g. "********", "xxxxxxxx", "00000000").
	allSame := true
	for i := 1; i < len(v); i++ {
		if v[i] != v[0] {
			allSame = false
			break
		}
	}
	if allSame {
		return true
	}

	lower := strings.ToLower(v)
	switch lower {
	case "true", "false", "null", "none", "nil", "undefined", "empty",
		"redacted", "changeme", "change-me", "change_me", "replace-me", "replace_me",
		"placeholder", "example", "sample", "dummy", "fake", "mock", "test", "testing",
		"todo", "fixme", "your-api-key", "your_api_key", "your-token", "your_token",
		"your-secret", "your_secret", "your-password", "your_password",
		"insert-here", "insert_here":
		return true
	}

	for _, prefix := range []string{
		"your_", "your-", "example_", "example-", "placeholder", "dummy_", "dummy-",
		"sample_", "sample-", "changeme", "replace_me", "replace-me", "process.env.", "os.getenv(",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	if isTestMockSlug(lower) {
		return true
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
		switch p {
		case "test", "testing", "mock", "fake", "dummy", "example", "sample", "fixture", "stub", "placeholder":
			hasMockWord = true
			continue
		}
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
	}
	return hasMockWord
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
		if seg == "" || len(seg) > 24 {
			return false
		}
		if !((seg[0] >= 'a' && seg[0] <= 'z') || (seg[0] >= 'A' && seg[0] <= 'Z') || seg[0] == '_') {
			return false
		}
		for i := 1; i < len(seg); i++ {
			c := seg[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
				return false
			}
		}
		if len(seg) >= 12 && hasMixedAlphaDigit(strings.ToLower(seg)) {
			return false
		}
	}
	return true
}

// isHarmlessContainerUncovered reports whether the bytes inside a container span that
// are not covered by its enclosed higher-priority span(s) are strictly harmless
// (exact match, an auth scheme prefix such as "Bearer "/"Basic ", or a credentialed URL
// shell "https?://<cred>@host/path" with no whitespace).
func isHarmlessContainerUncovered(s string, cand span, overlapping []span) bool {
	if len(overlapping) == 1 {
		p := overlapping[0]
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
		if cand.priority == 16 && !cand.quoted &&
			(prefix == "" || isAuthSchemePrefixOnly(prefix)) &&
			len(suffix) > 0 && (suffix[0] == ' ' || suffix[0] == '\t') {
			return true
		}
	}
	if cand.priority >= 15 && len(overlapping) >= 1 && overlapping[0].ruleIdx == ruleURLCredential {
		p0 := overlapping[0]
		prefix := strings.ToLower(s[cand.start:p0.start])
		if (prefix == "http://" || prefix == "https://") &&
			p0.end < cand.end && s[p0.end] == '@' &&
			!strings.ContainsAny(s[p0.end:cand.end], " \t\r\n") {
			return true
		}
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

// findTruncatedPEMEnd scans contiguous PEM header/base64 body lines after a
// -----BEGIN ... PRIVATE KEY----- header when no matching END marker is present
// (for example after partial read_file ranges or token-budget truncation).
// Returns the byte length into rest to redact, or 0 if no real key body follows.
func findTruncatedPEMEnd(rest string) int {
	pos := 0
	// Advance past optional line ending immediately after BEGIN header.
	if strings.HasPrefix(rest, "\r\n") {
		pos = 2
	} else if strings.HasPrefix(rest, "\n") {
		pos = 1
	} else {
		return 0
	}

	b64Chars := 0
	lastKeyEnd := 0
	for pos < len(rest) {
		nl := strings.IndexByte(rest[pos:], '\n')
		var line string
		var nextPos int
		if nl < 0 {
			line = rest[pos:]
			nextPos = len(rest)
		} else {
			line = rest[pos : pos+nl]
			nextPos = pos + nl + 1
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if b64Chars > 0 {
				break
			}
			pos = nextPos
			continue
		}
		if strings.HasPrefix(trimmed, "-----BEGIN ") || strings.HasPrefix(trimmed, "-----END ") {
			break
		}
		// Allow PEM armor headers like "Proc-Type: 4,ENCRYPTED" or "DEK-Info: ..."
		if b64Chars == 0 && (strings.HasPrefix(trimmed, "Proc-Type:") || strings.HasPrefix(trimmed, "DEK-Info:")) {
			lastKeyEnd = pos + len(strings.TrimRight(line, "\r"))
			pos = nextPos
			continue
		}
		// Strip optional display prefixes like "12:" from read_file line-numbered output.
		candidate := trimmed
		if colon := strings.IndexByte(candidate, ':'); colon > 0 && colon <= 8 {
			allDigits := true
			for i := 0; i < colon; i++ {
				if candidate[i] < '0' || candidate[i] > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				candidate = strings.TrimSpace(candidate[colon+1:])
			}
		}
		if isPEMBase64Line(candidate) {
			b64Chars += len(candidate)
			lastKeyEnd = pos + len(strings.TrimRight(line, "\r"))
			pos = nextPos
			continue
		}
		break
	}
	if b64Chars < 16 {
		return 0
	}
	return lastKeyEnd
}

func isPEMBase64Line(s string) bool {
	if len(s) < 4 {
		return false
	}
	trimmed := strings.TrimRight(s, "=")
	if len(s)-len(trimmed) > 2 || len(trimmed) == 0 {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' {
			continue
		}
		return false
	}
	return true
}
