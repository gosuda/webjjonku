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
