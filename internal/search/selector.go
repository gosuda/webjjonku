package search

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ErrInvalidSelector indicates a malformed inline read selector.
var ErrInvalidSelector = errors.New("invalid read selector")

// LineRange represents a single parsed line range specification.
// If Tail > 0, it denotes the last Tail lines of a file (resolved against totalLines).
// Otherwise, Start >= 1 and End == 0 denotes an open-ended range [Start..EOF],
// while End >= Start denotes an inclusive range [Start..End].
type LineRange struct {
	Start int
	End   int
	Tail  int
}

// ResolvedRange is a concrete, clamped, 1-based inclusive line interval [Start..End].
type ResolvedRange struct {
	Start int
	End   int
}

// ParsedSelector holds the parsed components of a smart read_file path argument.
type ParsedSelector struct {
	Path       string
	IsArtifact bool
	ArtifactID int
	Raw        bool
	Ranges     []LineRange
}

// HasSelector reports whether any line range or :raw modifier was specified.
func (s ParsedSelector) HasSelector() bool {
	return s.Raw || len(s.Ranges) > 0
}

// IsSingleRange reports whether exactly one line range selector was specified.
func (s ParsedSelector) IsSingleRange() bool {
	return len(s.Ranges) == 1
}

// NormalizedSelector returns a deterministic canonical representation of the
// selector modifiers for duplicate-read cache keying. Bare reads return "".
func (s ParsedSelector) NormalizedSelector() string {
	if !s.HasSelector() {
		return ""
	}
	if len(s.Ranges) == 0 {
		return "raw"
	}

	var concrete []LineRange
	maxTail := 0
	for _, r := range s.Ranges {
		if r.Tail > 0 {
			if r.Tail > maxTail {
				maxTail = r.Tail
			}
		} else {
			concrete = append(concrete, r)
		}
	}

	merged := mergeConcreteRanges(concrete)
	parts := make([]string, 0, len(merged)+1)
	for _, r := range merged {
		switch {
		case r.End == 0:
			parts = append(parts, fmt.Sprintf("%d-", r.Start))
		case r.Start == r.End:
			parts = append(parts, strconv.Itoa(r.Start))
		default:
			parts = append(parts, fmt.Sprintf("%d-%d", r.Start, r.End))
		}
	}
	if maxTail > 0 {
		parts = append(parts, fmt.Sprintf("-%d", maxTail))
	}

	joined := strings.Join(parts, ",")
	if s.Raw {
		return "raw:" + joined
	}
	return joined
}

// ResolveRanges resolves all parsed ranges against totalLines, clamping bounds
// to [1..totalLines], sorting by start line, and merging overlapping or adjacent
// intervals (cur.Start <= last.End + 1).
func (s ParsedSelector) ResolveRanges(totalLines int) []ResolvedRange {
	if totalLines <= 0 || len(s.Ranges) == 0 {
		return nil
	}

	raw := make([]ResolvedRange, 0, len(s.Ranges))
	for _, r := range s.Ranges {
		var start, end int
		if r.Tail > 0 {
			start = totalLines - r.Tail + 1
			if start < 1 {
				start = 1
			}
			end = totalLines
		} else {
			start = r.Start
			end = r.End
			if end == 0 || end > totalLines {
				end = totalLines
			}
			if start > totalLines {
				continue
			}
			if start < 1 {
				start = 1
			}
		}
		if start <= end {
			raw = append(raw, ResolvedRange{Start: start, End: end})
		}
	}
	if len(raw) == 0 {
		return nil
	}

	sort.Slice(raw, func(i, j int) bool {
		if raw[i].Start != raw[j].Start {
			return raw[i].Start < raw[j].Start
		}
		return raw[i].End < raw[j].End
	})

	merged := make([]ResolvedRange, 0, len(raw))
	for _, cur := range raw {
		if len(merged) == 0 {
			merged = append(merged, cur)
			continue
		}
		last := &merged[len(merged)-1]
		if cur.Start <= last.End+1 {
			if cur.End > last.End {
				last.End = cur.End
			}
		} else {
			merged = append(merged, cur)
		}
	}
	return merged
}

// ParseSelector parses an inline smart read path selector.
//
// Supported forms:
//   - bare path: path
//   - single line: path:N
//   - inclusive range: path:A-B or path:A..B
//   - open-ended range: path:A-
//   - count range: path:A+N (N >= 1, end = A+N-1)
//   - tail range: path:-N (N >= 1)
//   - multi-range: path:A-B,C-D
//   - raw mode: path:raw, path:raw:A-B, path:A-B:raw
//   - artifact URIs: artifact://N, artifact://N:A-B, artifact://N:raw:A-B
//   - Windows drive paths: C:\dir\file.go:10-20
func ParseSelector(input string) (ParsedSelector, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return ParsedSelector{}, fmt.Errorf("%w: empty path", ErrInvalidSelector)
	}

	if strings.HasPrefix(trimmed, "artifact://") {
		return parseArtifactSelector(trimmed)
	}

	searchStart := 0
	// Skip Windows drive letter prefix such as C: or D:
	if len(trimmed) >= 2 && isASCIIAlpha(trimmed[0]) && trimmed[1] == ':' {
		searchStart = 2
	}

	// Only inspect colons after the final path separator so drive letters and
	// directory segments are never mistaken for selectors.
	lastSep := -1
	for i := searchStart; i < len(trimmed); i++ {
		if trimmed[i] == '/' || trimmed[i] == '\\' {
			lastSep = i
		}
	}
	scanFrom := searchStart
	if lastSep >= scanFrom {
		scanFrom = lastSep + 1
	}

	colonRel := strings.IndexByte(trimmed[scanFrom:], ':')
	if colonRel < 0 {
		return ParsedSelector{Path: trimmed}, nil
	}

	colonIdx := scanFrom + colonRel
	filePath := trimmed[:colonIdx]
	if filePath == "" {
		return ParsedSelector{}, fmt.Errorf("%w: missing path before selector %q", ErrInvalidSelector, trimmed)
	}

	selPart := trimmed[colonIdx+1:]
	rawMode, ranges, err := parseSelectorSpec(selPart)
	if err != nil {
		return ParsedSelector{}, fmt.Errorf("%w in %q: %v", ErrInvalidSelector, input, err)
	}

	return ParsedSelector{
		Path:   filePath,
		Raw:    rawMode,
		Ranges: ranges,
	}, nil
}

func parseArtifactSelector(input string) (ParsedSelector, error) {
	const prefix = "artifact://"
	rest := input[len(prefix):]
	if rest == "" {
		return ParsedSelector{}, fmt.Errorf("%w: missing artifact id in %q", ErrInvalidSelector, input)
	}

	var idPart, selPart string
	hasSel := false
	if colonIdx := strings.IndexByte(rest, ':'); colonIdx >= 0 {
		idPart = rest[:colonIdx]
		selPart = rest[colonIdx+1:]
		hasSel = true
	} else {
		idPart = rest
	}

	id, err := parsePositiveInt(idPart)
	if err != nil {
		return ParsedSelector{}, fmt.Errorf("%w: invalid artifact id %q in %q", ErrInvalidSelector, idPart, input)
	}

	res := ParsedSelector{
		Path:       fmt.Sprintf("artifact://%d", id),
		IsArtifact: true,
		ArtifactID: id,
	}
	if !hasSel {
		return res, nil
	}

	rawMode, ranges, err := parseSelectorSpec(selPart)
	if err != nil {
		return ParsedSelector{}, fmt.Errorf("%w in %q: %v", ErrInvalidSelector, input, err)
	}
	res.Raw = rawMode
	res.Ranges = ranges
	return res, nil
}

func parseSelectorSpec(spec string) (rawMode bool, ranges []LineRange, err error) {
	if spec == "" {
		return false, nil, errors.New("empty selector after ':'")
	}

	segments := strings.Split(spec, ":")
	if len(segments) > 2 {
		return false, nil, fmt.Errorf("too many selector segments in %q; use :raw, :A-B, :raw:A-B, or :A-B:raw", spec)
	}

	sawRaw := false
	sawRanges := false
	for _, seg := range segments {
		if seg == "" {
			return false, nil, fmt.Errorf("empty selector segment in %q", spec)
		}
		if seg == "raw" {
			if sawRaw {
				return false, nil, errors.New("duplicate :raw modifier")
			}
			sawRaw = true
			continue
		}
		if sawRanges {
			return false, nil, fmt.Errorf("malformed compound selector %q", spec)
		}
		parsed, err := parseRangeList(seg)
		if err != nil {
			return false, nil, err
		}
		ranges = parsed
		sawRanges = true
	}

	return sawRaw, ranges, nil
}

func parseRangeList(list string) ([]LineRange, error) {
	tokens := strings.Split(list, ",")
	ranges := make([]LineRange, 0, len(tokens))
	for _, tok := range tokens {
		if tok == "" {
			return nil, fmt.Errorf("empty range item in %q", list)
		}
		r, err := parseSingleRange(tok)
		if err != nil {
			return nil, err
		}
		ranges = append(ranges, r)
	}
	return ranges, nil
}

func parseSingleRange(tok string) (LineRange, error) {
	// Tail range: -N (N >= 1)
	if strings.HasPrefix(tok, "-") {
		n, err := parsePositiveInt(tok[1:])
		if err != nil {
			return LineRange{}, fmt.Errorf("invalid tail range %q; expected -N with N >= 1", tok)
		}
		return LineRange{Tail: n}, nil
	}

	// Count range: A+N (A >= 1, N >= 1)
	if plusIdx := strings.IndexByte(tok, '+'); plusIdx >= 0 {
		start, err1 := parsePositiveInt(tok[:plusIdx])
		count, err2 := parsePositiveInt(tok[plusIdx+1:])
		if err1 != nil || err2 != nil {
			return LineRange{}, fmt.Errorf("invalid count range %q; expected A+N with A >= 1 and N >= 1", tok)
		}
		// Guard against integer overflow when computing start + count - 1.
		if count-1 > (int(^uint(0)>>1) - start) {
			return LineRange{}, fmt.Errorf("count range %q overflows line number", tok)
		}
		return LineRange{Start: start, End: start + count - 1}, nil
	}

	// Dot-dot range: A..B (A >= 1, B >= A)
	if dotIdx := strings.Index(tok, ".."); dotIdx >= 0 {
		start, err1 := parsePositiveInt(tok[:dotIdx])
		end, err2 := parsePositiveInt(tok[dotIdx+2:])
		if err1 != nil || err2 != nil {
			return LineRange{}, fmt.Errorf("invalid range %q; expected A..B with positive line numbers", tok)
		}
		if end < start {
			return LineRange{}, fmt.Errorf("invalid range %q: end line %d is before start line %d", tok, end, start)
		}
		return LineRange{Start: start, End: end}, nil
	}

	// Dash range: A- or A-B
	if dashIdx := strings.IndexByte(tok, '-'); dashIdx >= 0 {
		start, err := parsePositiveInt(tok[:dashIdx])
		if err != nil {
			return LineRange{}, fmt.Errorf("invalid range %q; expected A-B or A- with positive line numbers", tok)
		}
		endPart := tok[dashIdx+1:]
		if endPart == "" {
			return LineRange{Start: start, End: 0}, nil
		}
		end, err := parsePositiveInt(endPart)
		if err != nil {
			return LineRange{}, fmt.Errorf("invalid range %q; expected A-B with positive line numbers", tok)
		}
		if end < start {
			return LineRange{}, fmt.Errorf("invalid range %q: end line %d is before start line %d", tok, end, start)
		}
		return LineRange{Start: start, End: end}, nil
	}

	// Single line: N (N >= 1)
	n, err := parsePositiveInt(tok)
	if err != nil {
		return LineRange{}, fmt.Errorf("invalid line selector %q; expected positive line number or range", tok)
	}
	return LineRange{Start: n, End: n}, nil
}

func parsePositiveInt(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty integer")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("non-digit character in %q", s)
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 1 {
		return 0, fmt.Errorf("expected positive integer >= 1, got %q", s)
	}
	return v, nil
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func mergeConcreteRanges(ranges []LineRange) []LineRange {
	if len(ranges) <= 1 {
		return ranges
	}
	cp := make([]LineRange, len(ranges))
	copy(cp, ranges)
	sort.Slice(cp, func(i, j int) bool {
		if cp[i].Start != cp[j].Start {
			return cp[i].Start < cp[j].Start
		}
		// Open-ended (End == 0) covers further than any finite End.
		if cp[i].End == 0 {
			return false
		}
		if cp[j].End == 0 {
			return true
		}
		return cp[i].End < cp[j].End
	})

	out := make([]LineRange, 0, len(cp))
	for _, cur := range cp {
		if len(out) == 0 {
			out = append(out, cur)
			continue
		}
		last := &out[len(out)-1]
		if last.End == 0 {
			// Already open-ended to EOF; absorbs all later ranges.
			continue
		}
		if cur.Start <= last.End+1 {
			if cur.End == 0 || cur.End > last.End {
				last.End = cur.End
			}
		} else {
			out = append(out, cur)
		}
	}
	return out
}
