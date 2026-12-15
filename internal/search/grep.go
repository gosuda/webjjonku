package search

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/chatctx"
)

// GrepRequest specifies parameters for Engine.Grep.
type GrepRequest struct {
	Pattern     string `json:"pattern"`
	Path        string `json:"path,omitempty"`
	IncludeGlob string `json:"include_glob,omitempty"`
	Context     int    `json:"context,omitempty"`
	IgnoreCase  bool   `json:"ignore_case,omitempty"`
	FilesOnly   bool   `json:"files_only,omitempty"`
	Skip        int    `json:"skip,omitempty"`
	MaxResults  int    `json:"max_results,omitempty"`
	MaxBytes    int    `json:"-"`
}

// GrepMatchPreview captures a single matched line for live terminal logging.
type GrepMatchPreview struct {
	Line int
	Text string
}

// GrepFileSummary captures per-file match metadata for live terminal logging.
type GrepFileSummary struct {
	DisplayPath string
	AbsPath     string
	IsArtifact  bool
	MatchCount  int
	Matches     []GrepMatchPreview
}

// GrepResult holds the formatted prefix-folded output and match metadata from Grep.
type GrepResult struct {
	Output      string
	MatchCount  int
	FileCount   int
	Files       []GrepFileSummary
	Truncated   bool
	UsedRipgrep bool
}

type grepLine struct {
	lineNum      int
	text         string
	isMatch      bool
	matchByteCol int // 0-based byte offset of first match in text (for match lines)
}

type grepFileHits struct {
	displayPath string // slash-separated relative path or "artifact://N"
	rootAbs     string // workspace root directory for kernel-confined reads, "" for artifacts
	absPath     string // canonical absolute path for workspace files, "" for artifacts
	isArtifact  bool
	lines       []grepLine
}

// Grep searches workspace files and/or artifact://N targets using rg --json -e
// when available and falling back to Pure Go RE2 with identical .gitignore,
// special-file, binary-skip, !glob exclusion, round-robin fairness, 512-byte
// match-centered truncation, prefix-folded output, and post-truncation
// EditStore seeding semantics.
func (e *Engine) Grep(ctx context.Context, req GrepRequest) (GrepResult, error) {
	if err := ctx.Err(); err != nil {
		return GrepResult{}, err
	}
	if req.Pattern == "" {
		return GrepResult{}, errors.New("grep pattern is required")
	}
	if len(req.Pattern) > MaxGrepPatternBytes {
		return GrepResult{}, fmt.Errorf("grep pattern exceeds maximum length of %d bytes", MaxGrepPatternBytes)
	}

	req.Context = min(max(req.Context, 0), MaxGrepContext)

	maxResults := req.MaxResults
	if maxResults <= 0 {
		maxResults = DefaultGrepMaxResults
	}
	if maxResults > MaxGrepResults {
		maxResults = MaxGrepResults
	}

	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = e.defaultGrepBytes
	}

	skip := max(req.Skip, 0)

	targets := splitMultiPaths(req.Path)

	var wsTargets []string
	var artIDs []int
	for _, t := range targets {
		if strings.HasPrefix(t, "artifact://") {
			sel, err := ParseSelector(t)
			if err != nil || !sel.IsArtifact {
				return GrepResult{}, fmt.Errorf("invalid artifact target %q", t)
			}
			artIDs = append(artIDs, sel.ArtifactID)
		} else {
			wsTargets = append(wsTargets, t)
		}
	}

	var allHits []*grepFileHits
	usedRG := false

	if len(wsTargets) > 0 {
		if e.workspace == nil {
			return GrepResult{}, ErrNoWorkspace
		}
		var err error
		allHits, usedRG, err = e.grepWorkspaceTargets(ctx, wsTargets, req)
		if err != nil {
			return GrepResult{}, err
		}
	}

	if len(artIDs) > 0 {
		if e.artifacts == nil {
			return GrepResult{}, artifact.ErrStoreUnavailable
		}
		re, err := compileGrepRegex(req.Pattern, req.IgnoreCase)
		if err != nil {
			return GrepResult{}, err
		}
		for _, id := range artIDs {
			if err := ctx.Err(); err != nil {
				return GrepResult{}, err
			}
			data, err := e.artifacts.Read(id)
			if err != nil {
				return GrepResult{}, err
			}
			if isBinaryBytes(data) {
				continue
			}
			hits := grepBytesRE2(grepFileHits{displayPath: fmt.Sprintf("artifact://%d", id), isArtifact: true}, data, re, &grepQuery{ctxLines: req.Context, filesOnly: req.FilesOnly})
			if hits != nil {
				allHits = append(allHits, hits)
			}
		}
	}

	if len(allHits) == 0 {
		return GrepResult{Output: "", UsedRipgrep: usedRG}, nil
	}

	merged := mergeGrepFileHits(allHits)

	if req.FilesOnly {
		return e.formatGrepFilesOnly(merged, skip, maxResults, maxBytes, usedRG), nil
	}

	selected, totalMatches, fairnessTruncated := applyRoundRobinFairness(merged, skip, maxResults, req.Context)
	if len(selected) == 0 {
		return GrepResult{Output: "", UsedRipgrep: usedRG}, nil
	}

	return e.formatAndSeedGrepFor(ctx, selected, maxBytes, GrepResult{
		MatchCount:  totalMatches,
		Truncated:   fairnessTruncated,
		UsedRipgrep: usedRG,
	}), nil
}

type grepQuery struct {
	pattern      string
	includeGlobs []string
	excludeGlobs []string
	excludeRules []gitignoreRule
	ctxLines     int
	ignoreCase   bool
	filesOnly    bool
}

type grepGroup struct {
	root          *os.Root
	rootAbs       string
	rels          []string
	allowDefaults map[string]bool
	baseEnv       []string
	isSensitive   func(string) bool
}

func existingGrepTarget(root *os.Root, rootAbs, clean string) (string, os.FileInfo) {
	abs := rootAbs
	var info os.FileInfo
	var err error
	if clean == "" {
		info, err = os.Stat(rootAbs)
	} else {
		rel := filepath.FromSlash(clean)
		abs = filepath.Join(rootAbs, rel)
		info, err = root.Stat(rel)
	}
	if err != nil {
		return "", nil
	}
	return abs, info
}

func (e *Engine) resolveGrepTargets(ctx context.Context, rawTargets []string) (map[string][]string, []string, error) {
	groupsByRoot := make(map[string][]string)
	var rootOrder []string

	chatID := chatctx.FromContext(ctx)
	for _, raw := range rawTargets {
		resolved, err := e.workspace.ResolvePathFor(chatID, raw)
		if err != nil {
			return nil, nil, err
		}
		if !resolved.Exists {
			return nil, nil, fmt.Errorf("grep path %q: %w", raw, os.ErrNotExist)
		}
		linfo, err := os.Lstat(resolved.AbsPath)
		if err != nil {
			return nil, nil, fmt.Errorf("lstat %q: %w", resolved.RelPath, err)
		}
		if isSpecialFile(linfo.Mode()) {
			return nil, nil, fmt.Errorf("%q: %w", resolved.RelPath, ErrSpecialFile)
		}
		info, err := os.Stat(resolved.AbsPath)
		if err != nil {
			return nil, nil, fmt.Errorf("stat %q: %w", resolved.RelPath, err)
		}
		if isSpecialFile(info.Mode()) {
			return nil, nil, fmt.Errorf("%q: %w", resolved.RelPath, ErrSpecialFile)
		}
		if _, ok := groupsByRoot[resolved.Root]; !ok {
			rootOrder = append(rootOrder, resolved.Root)
		}
		groupsByRoot[resolved.Root] = append(groupsByRoot[resolved.Root], resolved.RelPath)
	}
	return groupsByRoot, rootOrder, nil
}

func (e *Engine) grepWorkspaceTargets(ctx context.Context, rawTargets []string, req GrepRequest) ([]*grepFileHits, bool, error) {
	groupsByRoot, rootOrder, err := e.resolveGrepTargets(ctx, rawTargets)
	if err != nil {
		return nil, false, err
	}
	rgPath := ""
	if !e.forceGoGrep {
		if p, err := exec.LookPath("rg"); err == nil {
			rgPath = p
		}
	}

	query := grepQuery{
		pattern:    req.Pattern,
		ctxLines:   req.Context,
		ignoreCase: req.IgnoreCase,
		filesOnly:  req.FilesOnly,
	}
	query.includeGlobs, query.excludeGlobs = parseIncludeExcludeGlobs(req.IncludeGlob)
	query.excludeRules = compileExcludeGlobRules(query.excludeGlobs)
	var all []*grepFileHits
	usedRG := false
	for _, rootAbs := range rootOrder {
		root, cleanupRoot, err := e.openRootHandle(rootAbs)
		if err != nil {
			return nil, false, fmt.Errorf("open workspace root %q: %w", rootAbs, err)
		}
		rels := groupsByRoot[rootAbs]
		group := grepGroup{
			root:          root,
			rootAbs:       rootAbs,
			rels:          rels,
			allowDefaults: explicitDefaultsInPattern(append(rels, query.includeGlobs...)...),
			baseEnv:       e.workspace.EnvForPath(rootAbs),
			isSensitive:   e.workspace.IsSensitivePath,
		}
		var hits []*grepFileHits
		if rgPath == "" {
			hits, err = runGoGrepGroup(ctx, &group, &query)
		} else {
			hits, err = runRipgrepGroup(ctx, rgPath, &group, &query)
			if err == nil {
				usedRG = true
			} else {
				_, invalidRegex := errors.AsType[*grepRegexError](err)
				if !invalidRegex {
					hits, err = runGoGrepGroup(ctx, &group, &query)
				}
			}
		}
		cleanupRoot()
		if err != nil {
			return nil, false, err
		}
		all = append(all, hits...)
	}
	return all, usedRG, nil
}

// openRootHandle returns a workspace-cached *os.Root (whose cleanup is a no-op
// because e.workspace owns the handle lifecycle) or opens a temporary *os.Root
// when e.workspace is nil (whose cleanup closes the handle).
func (e *Engine) openRootHandle(rootAbs string) (*os.Root, func(), error) {
	if e != nil && e.workspace != nil {
		root, err := e.workspace.OpenRoot(rootAbs)
		if err != nil {
			return nil, nil, err
		}
		return root, func() {}, nil
	}
	root, err := os.OpenRoot(rootAbs)
	if err != nil {
		return nil, nil, err
	}
	return root, func() { _ = root.Close() }, nil
}

type grepRegexError struct {
	msg string
}

func (e *grepRegexError) Error() string {
	return "invalid grep regex: " + e.msg
}

func mergeGrepFileHits(hits []*grepFileHits) []*grepFileHits {
	byKey := make(map[string]*grepFileHits, len(hits))
	for _, fh := range hits {
		existing, ok := byKey[fh.displayPath]
		if !ok {
			byKey[fh.displayPath] = fh
			continue
		}
		if existing.rootAbs == "" && fh.rootAbs != "" {
			existing.rootAbs = fh.rootAbs
		}
		// Merge line records by line number, preferring isMatch=true.
		lineMap := make(map[int]grepLine, len(existing.lines)+len(fh.lines))
		for _, gl := range existing.lines {
			lineMap[gl.lineNum] = gl
		}
		for _, gl := range fh.lines {
			if prev, exists := lineMap[gl.lineNum]; !exists || (!prev.isMatch && gl.isMatch) {
				lineMap[gl.lineNum] = gl
			}
		}
		mergedLines := make([]grepLine, 0, len(lineMap))
		for _, gl := range lineMap {
			mergedLines = append(mergedLines, gl)
		}
		sort.Slice(mergedLines, func(i, j int) bool {
			return mergedLines[i].lineNum < mergedLines[j].lineNum
		})
		existing.lines = mergedLines
	}

	out := make([]*grepFileHits, 0, len(byKey))
	for _, fh := range byKey {
		// Ensure lines within each file are sorted and deduplicated.
		sort.Slice(fh.lines, func(i, j int) bool {
			if fh.lines[i].lineNum != fh.lines[j].lineNum {
				return fh.lines[i].lineNum < fh.lines[j].lineNum
			}
			return fh.lines[i].isMatch && !fh.lines[j].isMatch
		})
		dedup := fh.lines[:0]
		for _, gl := range fh.lines {
			if len(dedup) > 0 && dedup[len(dedup)-1].lineNum == gl.lineNum {
				continue
			}
			dedup = append(dedup, gl)
		}
		fh.lines = dedup
		out = append(out, fh)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].displayPath < out[j].displayPath
	})
	return out
}

// applyRoundRobinFairness selects up to maxResults matching lines (after skip)
// by cycling one match per file per round so a single noisy file cannot starve
// matches in other files. Associated context lines for selected matches are kept.
func applyRoundRobinFairness(files []*grepFileHits, skip, maxResults, ctxLines int) ([]*grepFileHits, int, bool) {
	type fileState struct {
		fh       *grepFileHits
		matches  []grepLine
		cursor   int
		selected map[int]bool // selected match line numbers
	}

	states := make([]*fileState, 0, len(files))
	totalAvailable := 0
	for _, fh := range files {
		var m []grepLine
		for _, gl := range fh.lines {
			if gl.isMatch {
				m = append(m, gl)
			}
		}
		if len(m) == 0 {
			continue
		}
		totalAvailable += len(m)
		states = append(states, &fileState{
			fh:       fh,
			matches:  m,
			selected: make(map[int]bool),
		})
	}

	if len(states) == 0 {
		return nil, 0, false
	}

	targetTotal := skip + maxResults
	taken := 0
	emitted := 0
	for taken < targetTotal {
		progressed := false
		for _, st := range states {
			if st.cursor >= len(st.matches) {
				continue
			}
			progressed = true
			gl := st.matches[st.cursor]
			st.cursor++
			taken++
			if taken > skip {
				st.selected[gl.lineNum] = true
				emitted++
				if emitted >= maxResults {
					break
				}
			}
		}
		if !progressed || emitted >= maxResults {
			break
		}
	}

	truncated := totalAvailable > skip+emitted

	var out []*grepFileHits
	for _, st := range states {
		if len(st.selected) == 0 {
			continue
		}
		// Keep all selected match lines plus any context line within ctxLines of a selected match.
		var kept []grepLine
		for _, gl := range st.fh.lines {
			if st.selected[gl.lineNum] {
				kept = append(kept, gl)
				continue
			}
			if !gl.isMatch && ctxLines > 0 {
				for selLN := range st.selected {
					diff := gl.lineNum - selLN
					if diff < 0 {
						diff = -diff
					}
					if diff <= ctxLines {
						kept = append(kept, gl)
						break
					}
				}
			}
		}
		if len(kept) > 0 {
			out = append(out, &grepFileHits{
				displayPath: st.fh.displayPath,
				rootAbs:     st.fh.rootAbs,
				absPath:     st.fh.absPath,
				isArtifact:  st.fh.isArtifact,
				lines:       kept,
			})
		}
	}

	return out, emitted, truncated
}

func splitMultiPaths(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{"."}
	}
	parts := strings.Split(raw, ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return []string{"."}
	}
	return out
}

// splitGlobTokens splits a comma- or whitespace-delimited glob list while
// keeping commas and whitespace inside {...} brace alternation groups intact
// and respecting backslash escapes.
func splitGlobTokens(raw string) []string {
	var tokens []string
	var cur strings.Builder
	braceDepth := 0
	escaped := false

	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}

	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' {
			cur.WriteByte(c)
			escaped = true
			continue
		}
		switch c {
		case '{':
			braceDepth++
			cur.WriteByte(c)
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
			cur.WriteByte(c)
		case ',', ' ', '\t', '\n', '\r':
			if braceDepth == 0 {
				flush()
			} else {
				cur.WriteByte(c)
			}
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return tokens
}

func parseIncludeExcludeGlobs(raw string) (include, exclude []string) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	tokens := splitGlobTokens(raw)
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		if after, ok := strings.CutPrefix(tok, "!"); ok {
			if g := after; g != "" {
				exclude = append(exclude, g)
			}
		} else {
			include = append(include, tok)
		}
	}
	return include, exclude
}

// normalizeGlobPattern preserves backslash glob escapes on Unix while
// converting non-escape Windows path separators to '/'.
func normalizeGlobPattern(raw string) string {
	return normalizeGlobPatternWithSep(raw, filepath.Separator)
}

func normalizeGlobPatternWithSep(raw string, sep byte) string {
	if sep != '\\' || !strings.ContainsRune(raw, '\\') {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' {
			if i+1 < len(raw) {
				switch raw[i+1] {
				case '*', '?', '[', ']', '{', '}', ',', ' ', '!', '\\':
					b.WriteByte('\\')
					b.WriteByte(raw[i+1])
					i++
					continue
				}
			}
			b.WriteByte('/')
			continue
		}
		b.WriteByte(raw[i])
	}
	return b.String()
}

func hasUnescapedSlash(pattern string) bool {
	escaped := false
	for i := 0; i < len(pattern); i++ {
		if escaped {
			escaped = false
			continue
		}
		if pattern[i] == '\\' {
			escaped = true
			continue
		}
		if pattern[i] == '/' {
			return true
		}
	}
	return false
}

func trimTrailingUnescapedSlashes(pattern string) (string, bool) {
	end := len(pattern)
	hadTrailing := false
	for end > 0 && pattern[end-1] == '/' {
		bs := 0
		for i := end - 2; i >= 0 && pattern[i] == '\\'; i-- {
			bs++
		}
		if bs%2 == 1 {
			break
		}
		hadTrailing = true
		end--
	}
	return pattern[:end], hadTrailing
}

const maxNestedBraceGlobExpansions = 64

// expandNestedBraceGlob expands balanced nested {...} brace alternation groups
// (nesting depth > 1) into flat glob patterns so ripgrep --glob can evaluate
// them natively without falling back. Patterns with depth <= 1, unbalanced
// braces, or expansions exceeding maxExpansions are returned unchanged.
func expandNestedBraceGlob(pattern string, maxExpansions int) []string {
	if maxExpansions <= 0 || !hasBalancedNestedBraces(pattern) {
		return []string{pattern}
	}
	expanded, ok := expandBracePatterns(pattern, maxExpansions)
	if !ok || len(expanded) == 0 {
		return []string{pattern}
	}
	return expanded
}

func hasBalancedNestedBraces(pattern string) bool {
	depth := 0
	maxDepth := 0
	inClass := false
	classStart := false
	escaped := false

	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if inClass {
			if classStart && (c == '!' || c == '^') {
				continue
			}
			if !classStart && c == ']' {
				inClass = false
			}
			classStart = false
			continue
		}
		switch c {
		case '[':
			inClass = true
			classStart = true
		case '{':
			depth++
			if depth > maxDepth {
				maxDepth = depth
			}
		case '}':
			if depth == 0 {
				return false
			}
			depth--
		}
	}
	return depth == 0 && maxDepth > 1
}

func expandBracePatterns(pattern string, maxExpansions int) ([]string, bool) {
	openIdx, closeIdx, alts, ok := splitFirstBraceGroup(pattern)
	if !ok {
		return nil, false
	}
	if openIdx < 0 {
		return []string{pattern}, true
	}

	prefix := pattern[:openIdx]
	suffix := pattern[closeIdx+1:]

	var expandedAlts []string
	for _, alt := range alts {
		sub, subOK := expandBracePatterns(alt, maxExpansions)
		if !subOK || len(expandedAlts)+len(sub) > maxExpansions {
			return nil, false
		}
		expandedAlts = append(expandedAlts, sub...)
	}

	expandedSuffixes, sufOK := expandBracePatterns(suffix, maxExpansions)
	if !sufOK {
		return nil, false
	}
	if len(expandedAlts) > 0 && len(expandedSuffixes) > maxExpansions/len(expandedAlts) {
		return nil, false
	}

	out := make([]string, 0, len(expandedAlts)*len(expandedSuffixes))
	for _, a := range expandedAlts {
		for _, s := range expandedSuffixes {
			out = append(out, prefix+a+s)
		}
	}
	return out, true
}

func splitFirstBraceGroup(pattern string) (openIdx, closeIdx int, alts []string, ok bool) {
	openIdx = -1
	depth := 0
	inClass := false
	classStart := false
	escaped := false
	altStart := 0

	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if inClass {
			if classStart && (c == '!' || c == '^') {
				continue
			}
			if !classStart && c == ']' {
				inClass = false
			}
			classStart = false
			continue
		}
		switch c {
		case '[':
			inClass = true
			classStart = true
		case '{':
			if depth == 0 && openIdx < 0 {
				openIdx = i
				altStart = i + 1
			}
			depth++
		case ',':
			if depth == 1 && openIdx >= 0 {
				alts = append(alts, pattern[altStart:i])
				altStart = i + 1
			}
		case '}':
			if depth == 0 {
				return -1, -1, nil, false
			}
			depth--
			if depth == 0 && openIdx >= 0 {
				alts = append(alts, pattern[altStart:i])
				closeIdx = i
				return openIdx, closeIdx, alts, true
			}
		}
	}
	if depth != 0 {
		return -1, -1, nil, false
	}
	return -1, -1, nil, true
}

// parseExcludeGlobRule parses a negative grep glob (with its leading '!' already
// stripped) using gitignore-style root-anchored semantics matching ripgrep --glob.
// Unlike .gitignore files, leading '#' is treated as a literal filename character.
func parseExcludeGlobRule(g string) (gitignoreRule, bool) {
	line := normalizeGlobPattern(g)
	if line == "" {
		return gitignoreRule{}, false
	}

	line, dirOnly := trimTrailingUnescapedSlashes(line)
	if line == "" {
		return gitignoreRule{}, false
	}

	anchored := false
	if strings.HasPrefix(line, "/") {
		anchored = true
		line = strings.TrimLeft(line, "/")
	} else if hasUnescapedSlash(line) {
		anchored = true
	}
	if line == "" {
		return gitignoreRule{}, false
	}

	return gitignoreRule{
		baseRel:  "",
		pattern:  line,
		negated:  false,
		dirOnly:  dirOnly,
		anchored: anchored,
	}, true
}

func compileExcludeGlobRules(excludeGlobs []string) []gitignoreRule {
	if len(excludeGlobs) == 0 {
		return nil
	}
	rules := make([]gitignoreRule, 0, len(excludeGlobs))
	for _, g := range excludeGlobs {
		if rule, ok := parseExcludeGlobRule(g); ok {
			rules = append(rules, rule)
		}
	}
	return rules
}

// isExcludedByGlobRules evaluates compiled exclude glob rules against every
// ancestor directory prefix of relSlash (isDir=true) and against relSlash itself.
func isExcludedByGlobRules(relSlash string, isDir bool, rules []gitignoreRule) bool {
	if len(rules) == 0 {
		return false
	}
	relSlash = cleanRelSlash(relSlash)
	if relSlash == "" {
		return false
	}

	for idx := strings.IndexByte(relSlash, '/'); idx >= 0; {
		anc := relSlash[:idx]
		for _, rule := range rules {
			if rule.matchesDirect(anc, true) {
				return true
			}
		}
		next := strings.IndexByte(relSlash[idx+1:], '/')
		if next < 0 {
			break
		}
		idx += 1 + next
	}

	for _, rule := range rules {
		if rule.matchesDirect(relSlash, isDir) {
			return true
		}
	}
	return false
}

func matchesGlobFilters(relSlash string, includeGlobs, excludeGlobs []string) bool {
	return matchesGlobFiltersWithRules(relSlash, includeGlobs, compileExcludeGlobRules(excludeGlobs))
}

func matchesGlobFiltersWithRules(relSlash string, includeGlobs []string, excludeRules []gitignoreRule) bool {
	if len(includeGlobs) > 0 {
		matched := false
		for _, g := range includeGlobs {
			if matchSingleGlob(g, relSlash) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if isExcludedByGlobRules(relSlash, false, excludeRules) {
		return false
	}
	return true
}

func matchSingleGlob(pattern, relSlash string) bool {
	pattern = normalizeGlobPattern(pattern)
	relSlash = cleanRelSlash(relSlash)
	if pattern == "" || relSlash == "" {
		return false
	}
	if strings.HasPrefix(pattern, "/") {
		trimmed := strings.TrimLeft(pattern, "/")
		if trimmed == "" {
			return false
		}
		ok, err := doublestar.Match(trimmed, relSlash)
		return err == nil && ok
	}
	if !hasUnescapedSlash(pattern) {
		if ok, err := doublestar.Match(pattern, path.Base(relSlash)); err == nil && ok {
			return true
		}
	}
	ok, err := doublestar.Match(pattern, relSlash)
	return err == nil && ok
}
