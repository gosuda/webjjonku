package search

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gosuda.org/webjjonku/internal/platform"
	"gosuda.org/webjjonku/internal/security"
)

type rgJSONEnvelope struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

type rgTextField struct {
	Text  string `json:"text"`
	Bytes string `json:"bytes"`
}

type rgSubmatch struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

type rgLineData struct {
	Path       rgTextField  `json:"path"`
	Lines      rgTextField  `json:"lines"`
	LineNumber int          `json:"line_number"`
	Submatches []rgSubmatch `json:"submatches"`
}

type confinedGitignore struct {
	relDir    string // "" for workspace root, or slash-separated relative dir e.g. "dirA" or "a/b"
	relIgnore string // slash-separated path relative to rootAbs e.g. ".gitignore" or "dirA/.gitignore"
	absPath   string // absolute path to the .gitignore file
}

func gitignoreDirDepth(relDir string) int {
	if relDir == "" {
		return -1
	}
	return strings.Count(relDir, "/")
}

// collectConfinedGitignores collects all regular .gitignore files strictly
// confined inside rootAbs that apply to relTargets: strict ancestors from root
// down to each target's parent directory, plus each directory target and its
// non-symlink, non-ignored, non-excluded descendant directories. Results are
// sorted deterministically from root to leaf so nested rules override ancestors.
func collectConfinedGitignores(
	ctx context.Context,
	root *os.Root,
	rootAbs string,
	relTargets []string,
	allowDefaults map[string]bool,
	excludeRules []gitignoreRule,
) ([]confinedGitignore, error) {
	if root == nil {
		localRoot, err := os.OpenRoot(rootAbs)
		if err != nil {
			return nil, fmt.Errorf("open workspace root %q: %w", rootAbs, err)
		}
		defer localRoot.Close()
		root = localRoot
	}
	collector := &confinedGitignoreCollector{
		root:         root,
		rootAbs:      rootAbs,
		matcher:      newGitignoreMatcher(rootAbs, allowDefaults),
		excludeRules: excludeRules,
		seenDirs:     make(map[string]bool),
		walked:       make(map[confinedWalkKey]bool),
	}
	collector.addDirIgnore("", rootAbs)
	for _, rel := range relTargets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := collector.collectTarget(ctx, rel); err != nil {
			return nil, err
		}
	}
	sortConfinedGitignores(collector.ignoreFiles)
	return collector.ignoreFiles, nil
}

type confinedWalkKey struct {
	dirRel          string
	explicitRootRel string
}

type confinedGitignoreCollector struct {
	root         *os.Root
	rootAbs      string
	matcher      *gitignoreMatcher
	excludeRules []gitignoreRule
	ignoreFiles  []confinedGitignore
	seenDirs     map[string]bool
	walked       map[confinedWalkKey]bool
}

func (c *confinedGitignoreCollector) addDirIgnore(relDir, dirAbs string) {
	relDir = cleanRelSlash(relDir)
	if c.seenDirs[relDir] {
		return
	}
	c.seenDirs[relDir] = true
	relIgnore := ".gitignore"
	if relDir != "" {
		relIgnore = relDir + "/.gitignore"
	}
	p := filepath.Join(dirAbs, ".gitignore")
	if isReadableIgnoreFile(c.root, c.rootAbs, relIgnore, p) {
		c.ignoreFiles = append(c.ignoreFiles, confinedGitignore{relDir: relDir, relIgnore: relIgnore, absPath: p})
	}
}

func (c *confinedGitignoreCollector) collectAncestors(clean string) {
	if clean == "" {
		return
	}
	parent := path.Dir(clean)
	if parent == "." || parent == "" {
		return
	}
	curAbs := c.rootAbs
	curRel := ""
	for seg := range strings.SplitSeq(parent, "/") {
		if seg == "" || seg == "." {
			continue
		}
		curAbs = filepath.Join(curAbs, seg)
		curRel = childRelSlash(curRel, seg)
		c.addDirIgnore(curRel, curAbs)
		c.matcher.loadDir(curRel)
	}
}

func (c *confinedGitignoreCollector) walkDir(ctx context.Context, dirAbs, dirRel, explicitRootRel string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	wk := confinedWalkKey{dirRel: dirRel, explicitRootRel: explicitRootRel}
	if c.walked[wk] {
		return nil
	}
	c.walked[wk] = true
	c.addDirIgnore(dirRel, dirAbs)
	c.matcher.loadDir(dirRel)
	for _, entry := range listReadableDirEntries(dirAbs) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.visitDirEntry(ctx, dirAbs, dirRel, explicitRootRel, entry); err != nil {
			return err
		}
	}
	return nil
}

func (c *confinedGitignoreCollector) visitDirEntry(ctx context.Context, dirAbs, dirRel, explicitRootRel string, entry os.DirEntry) error {
	if isSpecialFile(entry.Type()) || entry.Type()&os.ModeSymlink != 0 {
		return nil
	}
	if !entry.IsDir() {
		return nil
	}
	childRel := childRelSlash(dirRel, entry.Name())
	if c.matcher.IsIgnoredUnderRoot(childRel, explicitRootRel, true) {
		return nil
	}
	if isExcludedByGlobRules(childRel, true, c.excludeRules) {
		return nil
	}
	return c.walkDir(ctx, filepath.Join(dirAbs, entry.Name()), childRel, explicitRootRel)
}

func (c *confinedGitignoreCollector) collectTarget(ctx context.Context, rel string) error {
	clean := cleanRelSlash(rel)
	c.collectAncestors(clean)
	targetAbs, info := existingGrepTarget(c.root, c.rootAbs, clean)
	if info == nil || !info.IsDir() {
		return nil
	}
	if clean != "" && isExcludedByGlobRules(clean, true, c.excludeRules) {
		return nil
	}
	return c.walkDir(ctx, targetAbs, clean, clean)
}

func sortConfinedGitignores(ignoreFiles []confinedGitignore) {
	slices.SortFunc(ignoreFiles, func(a, b confinedGitignore) int {
		return cmp.Or(
			cmp.Compare(gitignoreDirDepth(a.relDir), gitignoreDirDepth(b.relDir)),
			cmp.Compare(a.relDir, b.relDir),
		)
	})
}

// escapeIgnoreGlobMeta escapes glob and brace metacharacters in a literal
// relative directory path so ripgrep matches the ancestor directory literally.
func escapeIgnoreGlobMeta(rel string) string {
	var b strings.Builder
	b.Grow(len(rel))
	for i := 0; i < len(rel); i++ {
		switch rel[i] {
		case '*', '?', '[', ']', '{', '}', '\\':
			b.WriteByte('\\')
		}
		b.WriteByte(rel[i])
	}
	return b.String()
}

// trimTrailingUnescapedSpacesRaw trims unescaped trailing ASCII spaces while
// keeping escaped trailing spaces ("\ ") intact so ripgrep parses them identically.
func trimTrailingUnescapedSpacesRaw(s string) string {
	end := len(s)
	for end > 0 && s[end-1] == ' ' {
		bs := 0
		for i := end - 2; i >= 0 && s[i] == '\\'; i-- {
			bs++
		}
		if bs%2 == 1 {
			break
		}
		end--
	}
	return s[:end]
}

// rewriteAncestorGitignoreLine translates a single line from <ancestorRel>/.gitignore
// into one or two root-anchored patterns for ripgrep --ignore-file (which evaluates
// patterns relative to CWD = rootAbs, not filepath.Dir(ignorePath)).
func rewriteAncestorGitignoreLine(raw, escapedAnc string) []string {
	line := strings.TrimRight(raw, "\r")
	line = trimTrailingUnescapedSpacesRaw(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return nil
	}

	negated := false
	if strings.HasPrefix(line, "!") {
		negated = true
		line = line[1:]
	} else if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
		// Once prefixed with "/<ancestorRel>/", leading '#' or '!' is no longer at column 0.
		line = line[1:]
	}
	if line == "" {
		return nil
	}

	dirOnly := strings.HasSuffix(line, "/")
	trimmed := strings.TrimRight(line, "/")
	if trimmed == "" {
		return nil
	}

	hasSlash := strings.Contains(trimmed, "/")
	rest := strings.TrimLeft(trimmed, "/")
	if rest == "" {
		return nil
	}

	prefix := "/" + escapedAnc + "/"
	if negated {
		prefix = "!" + prefix
	}
	suffix := ""
	if dirOnly {
		suffix = "/"
	}

	if hasSlash {
		return []string{prefix + rest + suffix}
	}

	// Basename-only pattern applies directly under ancestorRel and at any deeper
	// depth within ancestorRel without leaking into sibling directories.
	deepPrefix := "/" + escapedAnc + "/**/"
	if negated {
		deepPrefix = "!" + deepPrefix
	}
	return []string{
		prefix + rest + suffix,
		deepPrefix + rest + suffix,
	}
}

// appendConfinedGitignoreRules reads a single .gitignore file through *os.Root
// kernel confinement and appends its rules (verbatim for root, or anchored
// relative to rootAbs for nested directories) to buf.
func appendConfinedGitignoreRules(buf *strings.Builder, root *os.Root, ig confinedGitignore) error {
	f, relClean, _, ok := openConfinedRegularFile(root, ig.absPath, ig.relIgnore)
	if !ok {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	appendGitignoreLines(buf, sc, ig.relDir)
	if err := sc.Err(); err != nil {
		return fmt.Errorf("scan confined gitignore %q: %w", relClean, err)
	}
	return nil
}

func appendGitignoreLines(buf *strings.Builder, sc *bufio.Scanner, relDir string) {
	if relDir == "" {
		for sc.Scan() {
			buf.WriteString(strings.TrimRight(sc.Text(), "\r"))
			buf.WriteByte('\n')
		}
		return
	}
	escapedAnc := escapeIgnoreGlobMeta(relDir)
	for sc.Scan() {
		for _, rewritten := range rewriteAncestorGitignoreLine(sc.Text(), escapedAnc) {
			buf.WriteString(rewritten)
			buf.WriteByte('\n')
		}
	}
}

// writeMergedConfinedGitignores reads all collected .gitignore files strictly
// through *os.Root kernel confinement, rewrites nested rules relative to
// rootAbs, and writes them into one temporary ignore file for ripgrep
// --ignore-file. Returns ("", nil) when no active rules exist.
func writeMergedConfinedGitignores(root *os.Root, rootAbs string, ignoreFiles []confinedGitignore) (string, error) {
	if len(ignoreFiles) == 0 {
		return "", nil
	}
	if root == nil {
		localRoot, err := os.OpenRoot(rootAbs)
		if err != nil {
			return "", fmt.Errorf("open workspace root %q: %w", rootAbs, err)
		}
		defer localRoot.Close()
		root = localRoot
	}

	var buf strings.Builder
	for _, ig := range ignoreFiles {
		if err := appendConfinedGitignoreRules(&buf, root, ig); err != nil {
			return "", err
		}
	}
	if buf.Len() == 0 {
		return "", nil
	}

	tmp, err := os.CreateTemp("", "webjjonku-rgignore-*")
	if err != nil {
		return "", fmt.Errorf("create temp ignore file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := io.WriteString(tmp, buf.String()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("write temp ignore file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("close temp ignore file: %w", err)
	}
	return tmpPath, nil
}

func isReadableIgnoreFile(root *os.Root, rootAbs, relIgnore, absPath string) bool {
	linfo, err := os.Lstat(absPath)
	if err != nil || isSpecialFile(linfo.Mode()) || linfo.IsDir() {
		return false
	}
	relClean := cleanRelSlash(relIgnore)
	if relClean == "" {
		return false
	}
	if root == nil {
		localRoot, err := os.OpenRoot(rootAbs)
		if err != nil {
			return false
		}
		defer localRoot.Close()
		root = localRoot
	}
	relOS := filepath.FromSlash(relClean)
	rlinfo, err := root.Lstat(relOS)
	if err != nil || isSpecialFile(rlinfo.Mode()) || rlinfo.IsDir() {
		return false
	}
	info, err := root.Stat(relOS)
	if err != nil || isSpecialFile(info.Mode()) || !info.Mode().IsRegular() {
		return false
	}
	return true
}

func runRipgrepGroup(ctx context.Context, rgPath string, group *grepGroup, query *grepQuery) ([]*grepFileHits, error) {
	ignoreFiles, err := collectConfinedGitignores(ctx, group.root, group.rootAbs, group.rels, group.allowDefaults, query.excludeRules)
	if err != nil {
		return nil, err
	}
	mergedIgnorePath, err := writeMergedConfinedGitignores(group.root, group.rootAbs, ignoreFiles)
	if err != nil {
		return nil, err
	}
	if mergedIgnorePath != "" {
		defer func() {
			_ = os.Remove(mergedIgnorePath)
		}()
	}

	cmd := exec.CommandContext(ctx, rgPath, ripgrepArgs(group, query, mergedIgnorePath)...)
	cmd.Dir = group.rootAbs
	baseEnv := group.baseEnv
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}
	cmd.Env = security.ScrubEnv(baseEnv)
	platform.HideConsole(cmd)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		exitErr, ok := errors.AsType[*exec.ExitError](err)
		if !ok {
			return nil, err
		}
		if exitErr.ExitCode() == 1 {
			// Exit code 1 means zero matches in ripgrep.
			return nil, nil
		}
		errMsg := strings.TrimSpace(stderr.String())
		if strings.Contains(strings.ToLower(errMsg), "regex parse error") {
			return nil, &grepRegexError{msg: errMsg}
		}
		return nil, fmt.Errorf("ripgrep failed (exit %d): %s", exitErr.ExitCode(), errMsg)
	}
	return parseRipgrepHits(&stdout, group, query)
}

func ripgrepArgs(group *grepGroup, query *grepQuery, mergedIgnorePath string) []string {
	// Pass --no-ignore so rg never opens unconfined .gitignore, .ignore,
	// .rgignore, parent, or global ignore files directly from disk; all
	// *os.Root-confined .gitignore rules are supplied via --ignore-file below.
	args := []string{
		"--json",
		"--no-heading",
		"--color", "never",
		"--hidden",
		"--no-ignore",
	}
	if query.ignoreCase {
		args = append(args, "-i")
	}
	if query.filesOnly {
		args = append(args, "--max-count", "1")
	} else if query.ctxLines > 0 {
		args = append(args, "-C", fmt.Sprintf("%d", query.ctxLines))
	}
	if mergedIgnorePath != "" {
		args = append(args, "--ignore-file", mergedIgnorePath)
	}

	defaultNames := make([]string, 0, len(defaultIgnoredNames))
	for name := range defaultIgnoredNames {
		defaultNames = append(defaultNames, name)
	}
	sort.Strings(defaultNames)
	for _, name := range defaultNames {
		if !group.allowDefaults[name] {
			args = append(args, "--glob", "!"+name, "--glob", "!**/"+name+"/**")
		}
	}
	// Do not pass positive includeGlobs as ripgrep --glob flags: in ripgrep,
	// positive --glob overrides --ignore-file and earlier `!` default-ignore
	// globs. Keep only negative exclusions on the rg command line (expanding
	// nested brace alternations that ripgrep rejects) and apply includeGlobs
	// via Go-side matchesGlobFiltersWithRules below.
	for _, g := range query.excludeGlobs {
		for _, expanded := range expandNestedBraceGlob(g, maxNestedBraceGlobExpansions) {
			if expanded == "" {
				continue
			}
			args = append(args, "--glob", "!"+expanded)
		}
	}

	args = append(args, "-e", query.pattern, "--")
	for _, rel := range group.rels {
		if rel == "" {
			rel = "."
		}
		args = append(args, filepath.FromSlash(rel))
	}
	return args
}

func decodeRipgrepLine(raw []byte) (rgLineData, string) {
	var env rgJSONEnvelope
	if json.Unmarshal(raw, &env) != nil {
		return rgLineData{}, ""
	}
	if env.Type != "match" && env.Type != "context" {
		return rgLineData{}, ""
	}
	var d rgLineData
	if json.Unmarshal(env.Data, &d) != nil {
		return rgLineData{}, ""
	}
	if d.Lines.Text == "" && d.Lines.Bytes != "" {
		return rgLineData{}, ""
	}
	return d, env.Type
}

func parseRipgrepHits(stdout io.Reader, group *grepGroup, query *grepQuery) ([]*grepFileHits, error) {
	byPath := make(map[string]*grepFileHits)
	var out []*grepFileHits

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		d, kind := decodeRipgrepLine(sc.Bytes())
		if kind == "" {
			continue
		}
		rel := cleanRelSlash(d.Path.Text)
		if rel == "" || !matchesGlobFiltersWithRules(rel, query.includeGlobs, query.excludeRules) {
			continue
		}
		absPath := filepath.Clean(filepath.Join(group.rootAbs, filepath.FromSlash(rel)))
		if group.isSensitive != nil && group.isSensitive(absPath) {
			continue
		}
		fh, ok := byPath[rel]
		if !ok {
			fh = &grepFileHits{
				displayPath: rel,
				rootAbs:     group.rootAbs,
				absPath:     absPath,
			}
			byPath[rel] = fh
			out = append(out, fh)
		}
		if query.filesOnly {
			continue
		}
		text := strings.TrimRight(d.Lines.Text, "\r\n")
		col := 0
		if len(d.Submatches) > 0 {
			col = d.Submatches[0].Start
		}
		fh.lines = append(fh.lines, grepLine{
			lineNum:      d.LineNumber,
			text:         text,
			isMatch:      kind == "match",
			matchByteCol: col,
		})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan ripgrep output: %w", err)
	}
	return out, nil
}
