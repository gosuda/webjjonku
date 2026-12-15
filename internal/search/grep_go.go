package search

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"gosuda.org/webjjonku/internal/hashline"
)

func listReadableDirEntries(dirAbs string) []os.DirEntry {
	entries, err := os.ReadDir(dirAbs)
	if err != nil {
		return nil
	}
	return entries
}

func childRelSlash(dirRel, name string) string {
	if dirRel == "" {
		return name
	}
	return dirRel + "/" + name
}

func isSpecialOrDirFile(info os.FileInfo, err error) bool {
	return err != nil || isSpecialFile(info.Mode()) || info.IsDir()
}

func isSpecialOrNonRegularFile(info os.FileInfo, err error) bool {
	return err != nil || isSpecialFile(info.Mode()) || !info.Mode().IsRegular()
}

func openConfinedRegularFile(root *os.Root, absPath, relSlash string) (*os.File, string, os.FileInfo, bool) {
	linfo, err := os.Lstat(absPath)
	if isSpecialOrDirFile(linfo, err) {
		return nil, "", nil, false
	}
	relClean := cleanRelSlash(relSlash)
	if relClean == "" {
		return nil, "", nil, false
	}
	relOS := filepath.FromSlash(relClean)
	rlinfo, err := root.Lstat(relOS)
	if isSpecialOrDirFile(rlinfo, err) {
		return nil, relClean, nil, false
	}
	sinfo, err := root.Stat(relOS)
	if isSpecialOrNonRegularFile(sinfo, err) {
		return nil, relClean, nil, false
	}
	f, err := root.Open(relOS)
	if err != nil {
		return nil, relClean, nil, false
	}
	finfo, err := f.Stat()
	if isSpecialOrNonRegularFile(finfo, err) {
		_ = f.Close()
		return nil, relClean, nil, false
	}
	return f, relClean, finfo, true
}

type goGrepWalk struct {
	group   *grepGroup
	query   *grepQuery
	re      *regexp.Regexp
	matcher *gitignoreMatcher
	visited map[string]bool
	results []*grepFileHits
}

func (w *goGrepWalk) scanFile(absPath, relSlash string) *grepFileHits {
	if w.visited[absPath] {
		return nil
	}
	w.visited[absPath] = true
	if w.group.isSensitive != nil && w.group.isSensitive(absPath) {
		return nil
	}
	if !matchesGlobFiltersWithRules(relSlash, w.query.includeGlobs, w.query.excludeRules) {
		return nil
	}
	relClean, data, ok := w.readFile(absPath, relSlash)
	if !ok {
		return nil
	}
	return grepBytesRE2(grepFileHits{displayPath: relClean, rootAbs: w.group.rootAbs, absPath: absPath}, data, w.re, w.query)
}

func (w *goGrepWalk) readFile(absPath, relSlash string) (string, []byte, bool) {
	f, relClean, finfo, ok := openConfinedRegularFile(w.group.root, absPath, relSlash)
	if !ok {
		return "", nil, false
	}
	defer f.Close()
	if finfo.Size() > hashline.MaxTaggedFileBytes {
		return "", nil, false
	}
	data := readGrepFileData(f)
	if data == nil {
		return "", nil, false
	}
	return relClean, data, true
}

func readGrepFileData(f *os.File) []byte {
	probe := make([]byte, binaryProbeBytes)
	n, perr := io.ReadFull(f, probe)
	if perr != nil && !errors.Is(perr, io.EOF) && !errors.Is(perr, io.ErrUnexpectedEOF) {
		return nil
	}
	probe = probe[:n]
	if isBinaryBytes(probe) {
		return nil
	}
	if errors.Is(perr, io.EOF) || errors.Is(perr, io.ErrUnexpectedEOF) {
		return probe
	}
	maxRest := hashline.MaxTaggedFileBytes - int64(len(probe))
	rest, rerr := io.ReadAll(io.LimitReader(f, maxRest+1))
	if rerr != nil || int64(len(rest)) > maxRest {
		return nil
	}
	data := make([]byte, len(probe)+len(rest))
	copy(data, probe)
	copy(data[len(probe):], rest)
	return data
}

func (w *goGrepWalk) walkDir(ctx context.Context, dirAbs, dirRel, explicitRootRel string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, entry := range listReadableDirEntries(dirAbs) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := w.visitEntry(ctx, dirAbs, dirRel, explicitRootRel, entry); err != nil {
			return err
		}
	}
	return nil
}

func (w *goGrepWalk) visitEntry(ctx context.Context, dirAbs, dirRel, explicitRootRel string, entry os.DirEntry) error {
	name := entry.Name()
	if isSpecialFile(entry.Type()) || entry.Type()&os.ModeSymlink != 0 {
		return nil
	}
	rel := childRelSlash(dirRel, name)
	isDir := entry.IsDir()
	if w.matcher.IsIgnoredUnderRoot(rel, explicitRootRel, isDir) {
		return nil
	}
	if isDir && isExcludedByGlobRules(rel, true, w.query.excludeRules) {
		return nil
	}
	full := filepath.Join(dirAbs, name)
	if isDir {
		return w.walkDir(ctx, full, rel, explicitRootRel)
	}
	if hits := w.scanFile(full, rel); hits != nil {
		w.results = append(w.results, hits)
	}
	return nil
}

func (w *goGrepWalk) runTarget(ctx context.Context, rel string) error {
	clean := cleanRelSlash(rel)
	targetAbs, info := existingGrepTarget(w.group.root, w.group.rootAbs, clean)
	if info == nil {
		return nil
	}
	if info.IsDir() {
		if clean != "" && isExcludedByGlobRules(clean, true, w.query.excludeRules) {
			return nil
		}
		return w.walkDir(ctx, targetAbs, clean, clean)
	}
	if hits := w.scanFile(targetAbs, clean); hits != nil {
		w.results = append(w.results, hits)
	}
	return nil
}

func runGoGrepGroup(ctx context.Context, group *grepGroup, query *grepQuery) ([]*grepFileHits, error) {
	re, err := compileGrepRegex(query.pattern, query.ignoreCase)
	if err != nil {
		return nil, err
	}
	walk := &goGrepWalk{
		group:   group,
		query:   query,
		re:      re,
		matcher: newGitignoreMatcher(group.rootAbs, group.allowDefaults),
		visited: make(map[string]bool),
	}
	for _, rel := range group.rels {
		if err := walk.runTarget(ctx, rel); err != nil {
			return nil, err
		}
	}
	return walk.results, nil
}

func compileGrepRegex(pattern string, ignoreCase bool) (*regexp.Regexp, error) {
	expr := pattern
	if ignoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, &grepRegexError{msg: err.Error()}
	}
	return re, nil
}

type grepMatchPos struct {
	idx int
	col int
}

func grepBytesRE2(file grepFileHits, data []byte, re *regexp.Regexp, query *grepQuery) *grepFileHits {
	lines := splitNormalizedLines(string(data))
	if len(lines) == 0 {
		return nil
	}
	matches := findGrepMatches(lines, re)
	if len(matches) == 0 {
		return nil
	}
	if query.filesOnly {
		m := matches[0]
		file.lines = []grepLine{{
			lineNum:      m.idx + 1,
			text:         lines[m.idx],
			isMatch:      true,
			matchByteCol: m.col,
		}}
		return &file
	}
	file.lines = buildGrepContextLines(lines, matches, query.ctxLines)
	return &file
}

func findGrepMatches(lines []string, re *regexp.Regexp) []grepMatchPos {
	var matches []grepMatchPos
	for i, line := range lines {
		if loc := re.FindStringIndex(line); loc != nil {
			matches = append(matches, grepMatchPos{idx: i, col: loc[0]})
		}
	}
	return matches
}

func buildGrepContextLines(lines []string, matches []grepMatchPos, ctxLines int) []grepLine {
	included := make(map[int]grepLine, len(matches)*(1+2*ctxLines))
	for _, m := range matches {
		included[m.idx] = grepLine{
			lineNum:      m.idx + 1,
			text:         lines[m.idx],
			isMatch:      true,
			matchByteCol: m.col,
		}
	}
	for _, m := range matches {
		addGrepContextLines(included, lines, m.idx, ctxLines)
	}
	outLines := make([]grepLine, 0, len(included))
	for _, gl := range included {
		outLines = append(outLines, gl)
	}
	slices.SortFunc(outLines, func(a, b grepLine) int { return cmp.Compare(a.lineNum, b.lineNum) })
	return outLines
}

func addGrepContextLines(included map[int]grepLine, lines []string, matchIdx, ctxLines int) {
	lo := max(matchIdx-ctxLines, 0)
	hi := min(matchIdx+ctxLines, len(lines)-1)
	for j := lo; j <= hi; j++ {
		if j == matchIdx {
			continue
		}
		if existing, ok := included[j]; ok && existing.isMatch {
			continue
		}
		included[j] = grepLine{lineNum: j + 1, text: lines[j]}
	}
}
