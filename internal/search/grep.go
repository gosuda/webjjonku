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
	page, err := e.selectGrepPage(ctx, req)
	if err != nil {
		return GrepResult{}, err
	}
	if req.FilesOnly {
		rendered := page.renderFilesOnly()
		return rendered.deliver(ctx, len(rendered.output)), nil
	}
	return e.formatAndSeedGrepFor(ctx, page.files, page.maxBytes, page.meta), nil
}

type grepPage struct {
	files        []*grepFileHits
	maxBytes     int
	omittedFiles int
	meta         GrepResult
}

func (e *Engine) selectGrepPage(ctx context.Context, req GrepRequest) (grepPage, error) {
	if err := ctx.Err(); err != nil {
		return grepPage{}, err
	}
	if req.Pattern == "" {
		return grepPage{}, errors.New("grep pattern is required")
	}
	if len(req.Pattern) > MaxGrepPatternBytes {
		return grepPage{}, fmt.Errorf("grep pattern exceeds maximum length of %d bytes", MaxGrepPatternBytes)
	}
	req.Context = min(max(req.Context, 0), MaxGrepContext)
	wsTargets, artIDs, err := splitGrepTargets(splitMultiPaths(req.Path))
	if err != nil {
		return grepPage{}, err
	}
	allHits, usedRG, err := e.collectGrepHits(ctx, wsTargets, artIDs, req)
	if err != nil {
		return grepPage{}, err
	}
	maxResults, maxBytes, skip := e.grepLimits(req)
	page := grepPage{maxBytes: maxBytes, meta: GrepResult{UsedRipgrep: usedRG}}
	if len(allHits) == 0 {
		return page, nil
	}
	merged := mergeGrepFileHits(allHits)
	if req.FilesOnly {
		remaining := merged[min(skip, len(merged)):]
		page.files = remaining[:min(maxResults, len(remaining))]
		page.omittedFiles = len(remaining) - len(page.files)
		page.meta.Truncated = page.omittedFiles > 0
	} else {
		page.files, page.meta.Truncated = applyRoundRobinFairness(merged, skip, maxResults, req.Context)
	}
	return page, nil
}

func (e *Engine) grepLimits(req GrepRequest) (int, int, int) {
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
	return maxResults, maxBytes, max(req.Skip, 0)
}

func splitGrepTargets(targets []string) ([]string, []int, error) {
	var wsTargets []string
	var artIDs []int
	for _, t := range targets {
		if !strings.HasPrefix(t, "artifact://") {
			wsTargets = append(wsTargets, t)
			continue
		}
		sel, err := ParseSelector(t)
		if err != nil || !sel.IsArtifact {
			return nil, nil, fmt.Errorf("invalid artifact target %q", t)
		}
		artIDs = append(artIDs, sel.ArtifactID)
	}
	return wsTargets, artIDs, nil
}

func (e *Engine) collectGrepHits(ctx context.Context, wsTargets []string, artIDs []int, req GrepRequest) ([]*grepFileHits, bool, error) {
	var allHits []*grepFileHits
	usedRG := false
	if len(wsTargets) > 0 {
		if e.workspace == nil {
			return nil, false, ErrNoWorkspace
		}
		var err error
		allHits, usedRG, err = e.grepWorkspaceTargets(ctx, wsTargets, req)
		if err != nil {
			return nil, false, err
		}
	}
	if len(artIDs) > 0 {
		if e.artifacts == nil {
			return nil, false, artifact.ErrStoreUnavailable
		}
		hits, err := e.grepArtifacts(ctx, artIDs, req)
		if err != nil {
			return nil, false, err
		}
		allHits = append(allHits, hits...)
	}
	return allHits, usedRG, nil
}

func (e *Engine) grepArtifacts(ctx context.Context, artIDs []int, req GrepRequest) ([]*grepFileHits, error) {
	re, err := compileGrepRegex(req.Pattern, req.IgnoreCase)
	if err != nil {
		return nil, err
	}
	var hits []*grepFileHits
	for _, id := range artIDs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := e.artifacts.Read(id)
		if err != nil {
			return nil, err
		}
		if isBinaryBytes(data) {
			continue
		}
		fh := grepBytesRE2(grepFileHits{displayPath: fmt.Sprintf("artifact://%d", id), isArtifact: true}, data, re, &grepQuery{ctxLines: req.Context, filesOnly: req.FilesOnly})
		if fh != nil {
			hits = append(hits, fh)
		}
	}
	return hits, nil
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
	alias         string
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

func (e *Engine) resolveGrepTargets(ctx context.Context, rawTargets []string) ([]*grepGroup, error) {
	byRoot := make(map[string]*grepGroup)
	var groups []*grepGroup
	chatID := chatctx.FromContext(ctx)
	for _, raw := range rawTargets {
		resolved, err := e.workspace.ResolvePathFor(chatID, raw)
		if err != nil {
			return nil, err
		}
		if !resolved.Exists {
			return nil, fmt.Errorf("grep path %q: %w", raw, os.ErrNotExist)
		}
		linfo, err := os.Lstat(resolved.AbsPath)
		if err != nil {
			return nil, fmt.Errorf("lstat %q: %w", resolved.RelPath, err)
		}
		if isSpecialFile(linfo.Mode()) {
			return nil, fmt.Errorf("%q: %w", resolved.RelPath, ErrSpecialFile)
		}
		info, err := os.Stat(resolved.AbsPath)
		if err != nil {
			return nil, fmt.Errorf("stat %q: %w", resolved.RelPath, err)
		}
		if isSpecialFile(info.Mode()) {
			return nil, fmt.Errorf("%q: %w", resolved.RelPath, ErrSpecialFile)
		}
		group := byRoot[resolved.Root]
		if group == nil {
			group = &grepGroup{rootAbs: resolved.Root, alias: resolved.Alias}
			byRoot[resolved.Root] = group
			groups = append(groups, group)
		}
		group.rels = append(group.rels, resolved.RelPath)
	}
	return groups, nil
}

func (e *Engine) grepWorkspaceTargets(ctx context.Context, rawTargets []string, req GrepRequest) ([]*grepFileHits, bool, error) {
	groups, err := e.resolveGrepTargets(ctx, rawTargets)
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
	for _, group := range groups {
		hits, rg, err := e.grepRoot(ctx, group, &query, rgPath)
		if err != nil {
			return nil, false, err
		}
		if len(groups) > 1 && len(hits) > 0 {
			e.qualifyGrepPaths(ctx, group, hits)
		}
		usedRG = usedRG || rg
		all = append(all, hits...)
	}
	return all, usedRG, nil
}

func (e *Engine) grepRoot(ctx context.Context, group *grepGroup, query *grepQuery, rgPath string) ([]*grepFileHits, bool, error) {
	root, cleanup, err := e.openRootHandle(group.rootAbs)
	if err != nil {
		return nil, false, fmt.Errorf("open workspace root %q: %w", group.rootAbs, err)
	}
	defer cleanup()
	group.root = root
	group.allowDefaults = explicitDefaultsInPattern(append(group.rels, query.includeGlobs...)...)
	group.isSensitive = e.workspace.IsSensitivePath
	if rgPath != "" {
		group.baseEnv = e.workspace.EnvForPath(group.rootAbs)
		hits, err := runRipgrepGroup(ctx, rgPath, group, query)
		if err == nil {
			return hits, true, nil
		}
		if _, invalid := errors.AsType[*grepRegexError](err); invalid {
			return nil, false, err
		}
	}
	hits, err := runGoGrepGroup(ctx, group, query)
	return hits, false, err
}

func (e *Engine) qualifyGrepPaths(ctx context.Context, group *grepGroup, hits []*grepFileHits) {
	resolved, err := e.workspace.ResolvePathFor(chatctx.FromContext(ctx), group.alias)
	useAlias := group.alias != "" && err == nil && resolved.AbsPath == group.rootAbs
	for _, fh := range hits {
		if useAlias {
			fh.displayPath = group.alias + "/" + fh.displayPath
		} else {
			fh.displayPath = filepath.ToSlash(fh.absPath)
		}
	}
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
	out := hits[:0]
	for _, fh := range hits {
		key := fh.absPath
		if fh.isArtifact {
			key = fh.displayPath
		}
		if existing := byKey[key]; existing != nil {
			existing.lines = append(existing.lines, fh.lines...)
			continue
		}
		byKey[key] = fh
		out = append(out, fh)
	}
	for _, fh := range out {
		sortAndDedupLines(fh)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].displayPath < out[j].displayPath
	})
	return out
}

func sortAndDedupLines(fh *grepFileHits) {
	// Ensure lines within each file are sorted and deduplicated.
	if len(fh.lines) < 2 {
		return
	}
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
}

type fairnessState struct {
	fh       *grepFileHits
	matches  []grepLine
	cursor   int
	selected map[int]bool
}

func (st *fairnessState) nextMatch() (grepLine, bool) {
	if st.cursor >= len(st.matches) {
		return grepLine{}, false
	}
	gl := st.matches[st.cursor]
	st.cursor++
	return gl, true
}

func newFairnessStates(files []*grepFileHits) ([]*fairnessState, int) {
	states := make([]*fairnessState, 0, len(files))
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
		states = append(states, &fairnessState{
			fh:       fh,
			matches:  m,
			selected: make(map[int]bool),
		})
	}
	return states, totalAvailable
}

func selectFairness(states []*fairnessState, skip, maxResults int) int {
	targetTotal := skip + maxResults
	taken := 0
	emitted := 0
	for taken < targetTotal && emitted < maxResults {
		progressed := false
		for _, st := range states {
			gl, ok := st.nextMatch()
			if !ok {
				continue
			}
			progressed = true
			taken++
			if taken > skip {
				st.selected[gl.lineNum] = true
				emitted++
			}
			if emitted >= maxResults {
				break
			}
		}
		if !progressed {
			break
		}
	}
	return emitted
}

func nearSelectedMatch(lineNum int, selected map[int]bool, ctxLines int) bool {
	if ctxLines <= 0 {
		return false
	}
	for selLN := range selected {
		diff := lineNum - selLN
		if diff < 0 {
			diff = -diff
		}
		if diff <= ctxLines {
			return true
		}
	}
	return false
}

func keptFairnessLines(st *fairnessState, ctxLines int) []grepLine {
	// Keep all selected match lines plus any context line within ctxLines of a selected match.
	var kept []grepLine
	for _, gl := range st.fh.lines {
		if st.selected[gl.lineNum] || (!gl.isMatch && nearSelectedMatch(gl.lineNum, st.selected, ctxLines)) {
			kept = append(kept, gl)
		}
	}
	return kept
}

func fairnessOutput(states []*fairnessState, ctxLines int) []*grepFileHits {
	var out []*grepFileHits
	for _, st := range states {
		if len(st.selected) == 0 {
			continue
		}
		kept := keptFairnessLines(st, ctxLines)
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
	return out
}

// applyRoundRobinFairness selects up to maxResults matching lines (after skip)
// by cycling one match per file per round so a single noisy file cannot starve
// matches in other files. Associated context lines for selected matches are kept.
func applyRoundRobinFairness(files []*grepFileHits, skip, maxResults, ctxLines int) ([]*grepFileHits, bool) {
	states, totalAvailable := newFairnessStates(files)
	if skip >= totalAvailable {
		return nil, false
	}
	emitted := selectFairness(states, skip, maxResults)
	return fairnessOutput(states, ctxLines), totalAvailable > skip+emitted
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

type globBraceScanner struct {
	inClass    bool
	classStart bool
	escaped    bool
}

func (s *globBraceScanner) active(c byte) bool {
	if s.escaped {
		s.escaped = false
		return false
	}
	if c == '\\' {
		s.escaped = true
		return false
	}
	if s.inClass {
		if s.classStart && (c == '!' || c == '^') {
			return false
		}
		if !s.classStart && c == ']' {
			s.inClass = false
		}
		s.classStart = false
		return false
	}
	if c == '[' {
		s.inClass = true
		s.classStart = true
		return false
	}
	return true
}

func hasBalancedNestedBraces(pattern string) bool {
	var s globBraceScanner
	depth := 0
	maxDepth := 0
	for i := 0; i < len(pattern); i++ {
		if !s.active(pattern[i]) {
			continue
		}
		switch pattern[i] {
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
	var s globBraceScanner
	for i := 0; i < len(pattern); i++ {
		if !s.active(pattern[i]) {
			continue
		}
		switch pattern[i] {
		case '}':
			return -1, -1, nil, false
		case '{':
			end, choices := braceAlternatives(pattern, i)
			if end < 0 {
				return -1, -1, nil, false
			}
			return i, end, choices, true
		}
	}
	return -1, -1, nil, true
}

func braceAlternatives(pattern string, open int) (int, []string) {
	var s globBraceScanner
	var alts []string
	start, depth := open+1, 1
	for i := start; i < len(pattern); i++ {
		c := pattern[i]
		if !s.active(c) {
			continue
		}
		switch {
		case c == '{':
			depth++
		case c == '}' && depth == 1:
			return i, append(alts, pattern[start:i])
		case c == '}':
			depth--
		case c == ',' && depth == 1:
			alts = append(alts, pattern[start:i])
			start = i + 1
		}
	}
	return -1, nil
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
