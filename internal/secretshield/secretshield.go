package secretshield

import (
	"errors"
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

	protected := protectedRanges(s)

	spans := pemSpans(s)

	spans = append(spans, dynamicSpans(s)...)

	spans = append(spans, knownSpans(s, extraKnown, protected)...)

	spans = append(spans, tokenSpans(s)...)

	spans = append(spans, headerSpans(s)...)

	spans = append(spans, credentialURLSpans(s, protected)...)

	spans = append(spans, querySpans(s)...)

	spans = append(spans, cliFlagSpans(s)...)

	// 13. Secret-named env/config settings (line-by-line with quote match, file-type context & PASS: exemption).
	spans = append(spans, findSecretSettingSpans(s, initialInCode)...)
	return acceptSpans(s, spans, protected)
}

func pemSpans(s string) []span {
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
	return spans
}

func dynamicSpans(s string) []span {
	var spans []span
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
	return spans
}

func knownSpans(s string, extraKnown []knownSecret, protected [][2]int) []span {
	var spans []span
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
			if !overlapsProtected(protected, absStart, absEnd) {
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
	return spans
}

func protectedRanges(s string) [][2]int {
	// Never scan inside existing reversible placeholders.
	if !strings.Contains(s, "{{secret:") {
		return nil
	}
	matches := rePlaceholderGrammar.FindAllStringIndex(s, -1)
	protected := make([][2]int, 0, len(matches))
	for _, m := range matches {
		protected = append(protected, [2]int{m[0], m[1]})
	}
	return protected
}

func overlapsProtected(protected [][2]int, start, end int) bool {
	for _, p := range protected {
		if start < p[1] && p[0] < end {
			return true
		}
	}
	return false
}

func tokenSpans(s string) []span {
	rules := []struct {
		re          *regexp.Regexp
		priority    int
		ruleIdx     int
		replacement string
		skip        func([]int) bool
	}{
		// 2. Anthropic key (matched before OpenAI).
		{re: reAnthropicKey, priority: 2, ruleIdx: ruleAnthropicKey, replacement: "[REDACTED: Anthropic key]"},
		// 3. OpenAI key (explicitly skipping sk-ant-).
		{re: reOpenAIKey, priority: 3, ruleIdx: ruleOpenAIKey, replacement: "[REDACTED: OpenAI key]", skip: func(m []int) bool {
			return strings.HasPrefix(s[m[0]:m[1]], "sk-ant-")
		}},
		// 4. GitHub token.
		{re: reGitHubToken, priority: 4, ruleIdx: ruleGitHubToken, replacement: "[REDACTED: GitHub token]"},
		// 5. AWS access key.
		{re: reAWSAccessKey, priority: 5, ruleIdx: ruleAWSAccessKey, replacement: "[REDACTED: AWS access key]"},
		// 6. Stripe key.
		{re: reStripeKey, priority: 6, ruleIdx: ruleStripeKey, replacement: "[REDACTED: Stripe key]"},
		// 7. Slack token.
		{re: reSlackToken, priority: 7, ruleIdx: ruleSlackToken, replacement: "[REDACTED: Slack token]"},
		// 8. Google API key (exact 39-char boundary equivalent to (?![0-9A-Za-z_-])).
		{re: reGoogleAPIKey, priority: 8, ruleIdx: ruleGoogleAPIKey, replacement: "[REDACTED: Google API key]", skip: func(m []int) bool {
			return m[1]-m[0] != 39 || strings.HasPrefix(s[m[1]:], redactedPrefix)
		}},
		// 9. JWT.
		{re: reJWT, priority: 9, ruleIdx: ruleJWT, replacement: "[REDACTED: JWT]"},
		// 10. WebJjonku token regex (workspace fixtures/configs; dynamic live Hub keys handled above as non-reversible).
		{re: reWebJjonkuTok, priority: 10, ruleIdx: ruleWebJjonkuTok, replacement: "[REDACTED: WebJjonku token]"},
	}
	var spans []span
	for _, rule := range rules {
		for _, m := range rule.re.FindAllStringIndex(s, -1) {
			if rule.skip != nil && rule.skip(m) {
				continue
			}
			spans = append(spans, span{start: m[0], end: m[1], priority: rule.priority, ruleIdx: rule.ruleIdx, reversible: true, replacement: rule.replacement})
		}
	}
	return spans
}

func headerSpans(s string) []span {
	var spans []span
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
	return spans
}

func credentialURLSpans(s string, protected [][2]int) []span {
	var spans []span
	// 12. Credentialed URL (https?://user:pass@).
	for _, m := range reCredURL.FindAllStringSubmatchIndex(s, -1) {
		user := s[m[4]:m[5]]
		pass := s[m[6]:m[7]]
		if (isPlaceholder(pass) && isPlaceholder(user)) ||
			strings.Contains(user, redactedPrefix) ||
			strings.Contains(pass, redactedPrefix) ||
			overlapsProtected(protected, m[4], m[7]) {
			continue
		}
		spans = append(spans, span{start: m[4], end: m[7], priority: 13, ruleIdx: ruleURLCredential, reversible: true, container: true, replacement: "[REDACTED: URL credential]"})
	}
	return spans
}

func querySpans(s string) []span {
	var spans []span
	// 14a. Query-string signatures & secret query params.
	for _, m := range reQuerySecret.FindAllStringSubmatchIndex(s, -1) {
		val := s[m[4]:m[5]]
		if isPlaceholder(val) || strings.HasPrefix(s[m[5]:], redactedPrefix) {
			continue
		}
		spans = append(spans, span{start: m[4], end: m[5], priority: 14, ruleIdx: ruleQuerySecret, reversible: true, container: true, replacement: "[REDACTED: query secret]"})
	}
	return spans
}

func cliFlagSpans(s string) []span {
	var spans []span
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
	return spans
}

func acceptSpans(s string, spans []span, protected [][2]int) []span {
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
		if cand.start >= cand.end || overlapsProtected(protected, cand.start, cand.end) {
			continue
		}
		overlapping, fullyCovered, partiallyOutside := candidateOverlaps(cand, accepted)
		if fullyCovered {
			continue
		}
		switch {
		case len(overlapping) == 0:
			accepted = append(accepted, cand)
		case cand.container && !partiallyOutside:
			accepted = acceptContainer(s, cand, accepted, overlapping)
		}
	}

	if len(accepted) == 0 {
		return nil
	}

	sort.Slice(accepted, func(i, j int) bool {
		return accepted[i].start < accepted[j].start
	})
	return accepted
}

func candidateOverlaps(cand span, accepted []span) ([]span, bool, bool) {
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
	return overlapping, fullyCovered, partiallyOutside
}

func acceptContainer(s string, cand span, accepted, overlapping []span) []span {
	sort.Slice(overlapping, func(i, j int) bool {
		return overlapping[i].start < overlapping[j].start
	})
	if isHarmlessContainerUncovered(s, cand, overlapping) {
		return accepted
	}
	filtered := make([]span, 0, len(accepted))
	for _, prev := range accepted {
		if cand.start < prev.end && prev.start < cand.end {
			continue
		}
		filtered = append(filtered, prev)
	}
	filtered = append(filtered, cand)
	return filtered
}

// MaskJSONValue recursively masks secrets in strings, slices, and maps.
func MaskJSONValue(v any) (any, int) {
	switch val := v.(type) {
	case nil:
		return nil, 0
	case string:
		return MaskString(val)
	case []string:
		return maskStringSlice(val)
	case []any:
		return maskAnySlice(val)
	case map[string]string:
		return maskStringMap(val)
	case map[string]any:
		return maskAnyMap(val)
	default:
		return v, 0
	}
}

func maskStringSlice(val []string) ([]string, int) {
	out := make([]string, len(val))
	total := 0
	for i, item := range val {
		m, n := MaskString(item)
		out[i] = m
		total += n
	}
	return out, total
}

func maskAnySlice(val []any) ([]any, int) {
	out := make([]any, len(val))
	total := 0
	for i, item := range val {
		m, n := MaskJSONValue(item)
		out[i] = m
		total += n
	}
	return out, total
}

func maskStringMap(val map[string]string) (map[string]string, int) {
	out := make(map[string]string, len(val))
	total := 0
	for k, item := range val {
		m, n := maskSecretValue(k, item)
		out[k] = m
		total += n
	}
	return out, total
}

func maskAnyMap(val map[string]any) (map[string]any, int) {
	out := make(map[string]any, len(val))
	total := 0
	for k, item := range val {
		if str, ok := item.(string); ok {
			m, n := maskSecretValue(k, str)
			out[k] = m
			total += n
			continue
		}
		m, n := MaskJSONValue(item)
		out[k] = m
		total += n
	}
	return out, total
}

func maskSecretValue(key, item string) (string, int) {
	m, n := MaskString(item)
	if isSecretKey(key) && !isPlaceholder(item) && (n == 0 || !isCleanlyRedactedSecretValue(m)) {
		return "[REDACTED: secret setting]", 1
	}
	return m, n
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
