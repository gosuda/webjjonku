package secretshield

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

const (
	// minGlobalRescanBytes is the minimum secret length eligible for context-free
	// global re-masking across subsequent outputs (prevents short values from
	// colliding with line numbers or ordinary words).
	minGlobalRescanBytes = 8
	// maxVaultEntries bounds in-memory reversible secret placeholders per Hub runtime.
	maxVaultEntries = 4096
)

// ErrUnknownPlaceholder is returned by Vault.UnmaskStrict when input contains a
// placeholder matching secret masker grammar that has no known value in the vault.
var ErrUnknownPlaceholder = errors.New("unknown secret placeholder")

type vaultEntry struct {
	placeholder string
	ruleIdx     int
}

// Vault maintains stable, reversible {{secret:builtin<i>:<n>}} placeholders for
// a Hub runtime so MCP tool outputs never leak raw secrets to web models while
// edit and write_file can safely restore known placeholders at the file-edit
// boundary. Shell execution tools MUST NEVER call UnmaskStrict.
type Vault struct {
	mu            sync.Mutex
	byValue       map[string]vaultEntry
	byPlaceholder map[string]string
	nextRuleSeq   map[int]int
}

// NewVault constructs an empty thread-safe reversible secret placeholder Vault.
func NewVault() *Vault {
	return &Vault{
		byValue:       make(map[string]vaultEntry),
		byPlaceholder: make(map[string]string),
		nextRuleSeq:   make(map[int]int),
	}
}

// MaskString masks secrets in s using stable reversible placeholders
// ({{secret:builtin<i>:<n>}}) for single-line secrets, while keeping multi-line
// PEM private keys and live runtime Hub auth secrets non-reversible.
func (v *Vault) MaskString(s string) (string, int) {
	return v.maskStringWithContext(s, false)
}

// MaskStringForPath behaves like MaskString while using filePath's extension to
// prevent unquoted source-code variable assignments from being over-masked.
func (v *Vault) MaskStringForPath(filePath, s string) (string, int) {
	return v.maskStringWithContext(s, isQuotedStringCodePath(filePath))
}

func (v *Vault) maskStringWithContext(s string, initialInCode bool) (string, int) {
	if s == "" {
		return s, 0
	}
	if v == nil {
		return maskStringWithContext(s, initialInCode)
	}

	known := v.snapshotKnownForRescan()
	accepted := findAcceptedSpansWithContext(s, known, initialInCode)
	if len(accepted) == 0 {
		return s, 0
	}

	var b strings.Builder
	b.Grow(len(s))
	cursor := 0
	for _, sp := range accepted {
		b.WriteString(s[cursor:sp.start])
		raw := s[sp.start:sp.end]
		if sp.knownPlaceholder != "" {
			b.WriteString(sp.knownPlaceholder)
		} else if sp.reversible && sp.ruleIdx >= 0 && !strings.ContainsAny(raw, "\r\n") && !isDynamicRuntimeSecret(raw) {
			b.WriteString(v.registerPlaceholder(sp.ruleIdx, raw, sp.replacement))
		} else {
			b.WriteString(sp.replacement)
		}
		cursor = sp.end
	}
	b.WriteString(s[cursor:])
	return b.String(), len(accepted)
}

// MaskJSONValue recursively masks secrets in strings, slices, and maps using v.
func (v *Vault) MaskJSONValue(val any) (any, int) {
	if v == nil {
		return MaskJSONValue(val)
	}
	switch x := val.(type) {
	case nil:
		return nil, 0
	case string:
		return v.MaskString(x)
	case []string:
		return v.jsonStringSlice(x)
	case []any:
		return v.jsonAnySlice(x)
	case map[string]string:
		return v.jsonStringMap(x)
	case map[string]any:
		return v.jsonAnyMap(x)
	default:
		return val, 0
	}
}

func (v *Vault) jsonStringSlice(x []string) ([]string, int) {
	out := make([]string, len(x))
	total := 0
	for i, item := range x {
		m, n := v.MaskString(item)
		out[i] = m
		total += n
	}
	return out, total
}

func (v *Vault) jsonAnySlice(x []any) ([]any, int) {
	out := make([]any, len(x))
	total := 0
	for i, item := range x {
		m, n := v.MaskJSONValue(item)
		out[i] = m
		total += n
	}
	return out, total
}

func (v *Vault) jsonStringMap(x map[string]string) (map[string]string, int) {
	out := make(map[string]string, len(x))
	total := 0
	for k, item := range x {
		m, n := v.maskSecretEntry(k, item)
		out[k] = m
		total += n
	}
	return out, total
}

func (v *Vault) jsonAnyMap(x map[string]any) (map[string]any, int) {
	out := make(map[string]any, len(x))
	total := 0
	for k, item := range x {
		if str, ok := item.(string); ok {
			m, n := v.maskSecretEntry(k, str)
			out[k] = m
			total += n
			continue
		}
		m, n := v.MaskJSONValue(item)
		out[k] = m
		total += n
	}
	return out, total
}

func (v *Vault) maskSecretEntry(key, raw string) (string, int) {
	m, n := v.MaskString(raw)
	if isSecretKey(key) && !isPlaceholder(raw) && !isCleanlyRedactedSecretValue(m) {
		return v.maskRawSettingValue(raw), 1
	}
	return m, n
}

// UnmaskStrict restores every known secret placeholder in s in a single pass.
// If s contains a token matching secret masker grammar ({{secret:builtin<i>:<n>}},
// etc.) with no known mapping in v, UnmaskStrict fails closed with ErrUnknownPlaceholder.
// Unrelated templates such as {{secret:example}} or {{env}} pass through unchanged.
func (v *Vault) UnmaskStrict(s string) (string, error) {
	if s == "" || !strings.Contains(s, "{{secret:") {
		return s, nil
	}
	matches := rePlaceholderGrammar.FindAllStringIndex(s, -1)
	if len(matches) == 0 {
		return s, nil
	}

	if v == nil {
		tok := s[matches[0][0]:matches[0][1]]
		return "", fmt.Errorf("%w: %s (re-read the file to refresh secret placeholders before editing)", ErrUnknownPlaceholder, tok)
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	var b strings.Builder
	b.Grow(len(s))
	cursor := 0
	for _, m := range matches {
		tok := s[m[0]:m[1]]
		raw, ok := v.byPlaceholder[tok]
		if !ok {
			return "", fmt.Errorf("%w: %s (re-read the file to refresh secret placeholders before editing)", ErrUnknownPlaceholder, tok)
		}
		b.WriteString(s[cursor:m[0]])
		b.WriteString(raw)
		cursor = m[1]
	}
	b.WriteString(s[cursor:])
	return b.String(), nil
}

func (v *Vault) maskRawSettingValue(raw string) string {
	if raw == "" || strings.ContainsAny(raw, "\r\n") || isDynamicRuntimeSecret(raw) {
		return "[REDACTED: secret setting]"
	}
	return v.registerPlaceholder(ruleSecretSetting, raw, "[REDACTED: secret setting]")
}

func (v *Vault) registerPlaceholder(ruleIdx int, raw, fallback string) string {
	v.mu.Lock()
	defer v.mu.Unlock()

	if existing, ok := v.byValue[raw]; ok {
		return existing.placeholder
	}
	if len(v.byValue) >= maxVaultEntries {
		return fallback
	}
	v.nextRuleSeq[ruleIdx]++
	ph := fmt.Sprintf("{{secret:builtin%d:%d}}", ruleIdx, v.nextRuleSeq[ruleIdx])
	v.byValue[raw] = vaultEntry{placeholder: ph, ruleIdx: ruleIdx}
	v.byPlaceholder[ph] = raw
	return ph
}

func (v *Vault) snapshotKnownForRescan() []knownSecret {
	v.mu.Lock()
	defer v.mu.Unlock()

	if len(v.byValue) == 0 {
		return nil
	}
	out := make([]knownSecret, 0, len(v.byValue))
	for raw, ent := range v.byValue {
		if len(raw) < minGlobalRescanBytes {
			continue
		}
		if ent.ruleIdx == ruleSecretSetting && isLowEntropyIdentifierWord(raw) {
			continue
		}
		out = append(out, knownSecret{
			raw:         raw,
			placeholder: ent.placeholder,
			ruleIdx:     ent.ruleIdx,
		})
	}
	// Longest-first with deterministic lexical tie-breaking.
	sort.Slice(out, func(i, j int) bool {
		if len(out[i].raw) != len(out[j].raw) {
			return len(out[i].raw) > len(out[j].raw)
		}
		return out[i].raw < out[j].raw
	})
	return out
}

func isDynamicRuntimeSecret(raw string) bool {
	dynMu.RLock()
	defer dynMu.RUnlock()
	_, ok := dynSecrets[raw]
	return ok
}
