package search

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/security"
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
	MaxBytes    int    `json:"max_bytes,omitempty"`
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

	ctxLines := req.Context
	if ctxLines < 0 {
		ctxLines = 0
	}
	if ctxLines > MaxGrepContext {
		ctxLines = MaxGrepContext
	}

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

	skip := req.Skip
	if skip < 0 {
		skip = 0
	}

	includeGlobs, excludeGlobs := parseIncludeExcludeGlobs(req.IncludeGlob)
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

	// Search workspace targets.
	if len(wsTargets) > 0 {
		if e.workspace == nil {
			return GrepResult{}, ErrNoWorkspace
		}
		wsHits, rgUsed, err := e.grepWorkspaceTargets(ctx, req.Pattern, wsTargets, includeGlobs, excludeGlobs, ctxLines, req.IgnoreCase, req.FilesOnly)
		if err != nil {
			return GrepResult{}, err
		}
		usedRG = rgUsed
		allHits = append(allHits, wsHits...)
	}

	// Search artifact://N targets via Pure Go RE2.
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
			hits := grepBytesRE2(fmt.Sprintf("artifact://%d", id), "", "", true, data, re, ctxLines, req.FilesOnly)
			if hits != nil {
				allHits = append(allHits, hits)
			}
		}
	}

	if len(allHits) == 0 {
		return GrepResult{Output: "", UsedRipgrep: usedRG}, nil
	}

	// Deduplicate by displayPath (preserving deterministic sorted order).
	merged := mergeGrepFileHits(allHits)

	if req.FilesOnly {
		return e.formatGrepFilesOnly(merged, skip, maxResults, maxBytes, usedRG), nil
	}

	// Apply per-file round-robin fairness cap with Skip and MaxResults.
	selected, totalMatches, fairnessTruncated := applyRoundRobinFairness(merged, skip, maxResults, ctxLines)
	if len(selected) == 0 {
		return GrepResult{Output: "", UsedRipgrep: usedRG}, nil
	}

	return e.formatAndSeedGrepFor(ctx, selected, totalMatches, fairnessTruncated, maxBytes, usedRG), nil
}

func (e *Engine) grepWorkspaceTargets(
	ctx context.Context,
	pattern string,
	rawTargets []string,
	includeGlobs, excludeGlobs []string,
	ctxLines int,
	ignoreCase, filesOnly bool,
) ([]*grepFileHits, bool, error) {
	type rootGroup struct {
		rootAbs string
		rels    []string
	}
	groupsByRoot := make(map[string]*rootGroup)
	var rootOrder []string

	chatID := chatctx.FromContext(ctx)
	for _, raw := range rawTargets {
		resolved, err := e.workspace.ResolvePathFor(chatID, raw)
		if err != nil {
			return nil, false, err
		}
		if !resolved.Exists {
			return nil, false, fmt.Errorf("grep path %q: %w", raw, os.ErrNotExist)
		}
		linfo, err := os.Lstat(resolved.AbsPath)
		if err != nil {
			return nil, false, fmt.Errorf("lstat %q: %w", resolved.RelPath, err)
		}
		if isSpecialFile(linfo.Mode()) {
			return nil, false, fmt.Errorf("%q: %w", resolved.RelPath, ErrSpecialFile)
		}
		info, err := os.Stat(resolved.AbsPath)
		if err != nil {
			return nil, false, fmt.Errorf("stat %q: %w", resolved.RelPath, err)
		}
		if isSpecialFile(info.Mode()) {
			return nil, false, fmt.Errorf("%q: %w", resolved.RelPath, ErrSpecialFile)
		}

		grp, ok := groupsByRoot[resolved.Root]
		if !ok {
			grp = &rootGroup{rootAbs: resolved.Root}
			groupsByRoot[resolved.Root] = grp
			rootOrder = append(rootOrder, resolved.Root)
		}
		grp.rels = append(grp.rels, resolved.RelPath)
	}

	rgPath := ""
	if !e.forceGoGrep {
		if p, err := exec.LookPath("rg"); err == nil {
			rgPath = p
		}
	}

	var all []*grepFileHits
	usedRG := false
	for _, rootAbs := range rootOrder {
		grp := groupsByRoot[rootAbs]
		rootHandle, cleanupRoot, err := e.openRootHandle(grp.rootAbs)
		if err != nil {
			return nil, false, fmt.Errorf("open workspace root %q: %w", grp.rootAbs, err)
		}
		var baseEnv []string
		var isSensitive func(string) bool
		if e.workspace != nil {
			baseEnv = e.workspace.EnvForPath(grp.rootAbs)
			isSensitive = e.workspace.IsSensitivePath
		}
		if rgPath != "" {
			hits, err := runRipgrepGroup(ctx, rgPath, rootHandle, grp.rootAbs, grp.rels, pattern, includeGlobs, excludeGlobs, ctxLines, ignoreCase, filesOnly, baseEnv, isSensitive)
			if err == nil {
				cleanupRoot()
				usedRG = true
				all = append(all, hits...)
				continue
			}
			// If rg rejected an invalid regex pattern, surface the error directly.
			var regexErr *grepRegexError
			if errors.As(err, &regexErr) {
				cleanupRoot()
				return nil, false, err
			}
			// Otherwise fall back to Pure Go RE2 cleanly.
		}

		hits, err := runGoGrepGroup(ctx, rootHandle, grp.rootAbs, grp.rels, pattern, includeGlobs, excludeGlobs, ctxLines, ignoreCase, filesOnly, isSensitive)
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

func runRipgrepGroup(
	ctx context.Context,
	rgPath string,
	root *os.Root,
	rootAbs string,
	relTargets []string,
	pattern string,
	includeGlobs, excludeGlobs []string,
	ctxLines int,
	ignoreCase, filesOnly bool,
	baseEnv []string,
	isSensitive func(string) bool,
) ([]*grepFileHits, error) {
	allowDefaults := explicitDefaultsInPattern(append(append([]string{}, relTargets...), includeGlobs...)...)
	excludeRules := compileExcludeGlobRules(excludeGlobs)
	ignoreFiles, err := collectConfinedGitignores(ctx, root, rootAbs, relTargets, allowDefaults, excludeRules)
	if err != nil {
		return nil, err
	}
	return runRipgrepBatch(ctx, rgPath, root, rootAbs, relTargets, ignoreFiles, allowDefaults, excludeRules, pattern, includeGlobs, excludeGlobs, ctxLines, ignoreCase, filesOnly, baseEnv, isSensitive)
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

	matcher := newGitignoreMatcher(rootAbs, allowDefaults)
	var ignoreFiles []confinedGitignore
	seenIgnoreDirs := make(map[string]bool)

	addDirIgnore := func(relDir, dirAbs string) {
		relDir = cleanRelSlash(relDir)
		if seenIgnoreDirs[relDir] {
			return
		}
		seenIgnoreDirs[relDir] = true
		relIgnore := ".gitignore"
		if relDir != "" {
			relIgnore = relDir + "/.gitignore"
		}
		p := filepath.Join(dirAbs, ".gitignore")
		if isReadableIgnoreFile(root, rootAbs, relIgnore, p) {
			ignoreFiles = append(ignoreFiles, confinedGitignore{
				relDir:    relDir,
				relIgnore: relIgnore,
				absPath:   p,
			})
		}
	}

	type walkKey struct {
		dirRel          string
		explicitRootRel string
	}
	walked := make(map[walkKey]bool)

	var walkDir func(dirAbs, dirRel, explicitRootRel string) error
	walkDir = func(dirAbs, dirRel, explicitRootRel string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		wk := walkKey{dirRel: dirRel, explicitRootRel: explicitRootRel}
		if walked[wk] {
			return nil
		}
		walked[wk] = true

		addDirIgnore(dirRel, dirAbs)
		matcher.loadDir(dirRel)

		entries, err := os.ReadDir(dirAbs)
		if err != nil {
			return nil
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if isSpecialFile(entry.Type()) || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			if !entry.IsDir() {
				continue
			}
			name := entry.Name()
			var childRel string
			if dirRel == "" {
				childRel = name
			} else {
				childRel = dirRel + "/" + name
			}
			if matcher.IsIgnoredUnderRoot(childRel, explicitRootRel, true) {
				continue
			}
			if isExcludedByGlobRules(childRel, true, excludeRules) {
				continue
			}
			if err := walkDir(filepath.Join(dirAbs, name), childRel, explicitRootRel); err != nil {
				return err
			}
		}
		return nil
	}

	// Always check root .gitignore once.
	addDirIgnore("", rootAbs)

	for _, rel := range relTargets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		clean := cleanRelSlash(rel)

		// Collect strict ancestors from root down to path.Dir(clean).
		if clean != "" {
			parent := path.Dir(clean)
			if parent != "." && parent != "" {
				curAbs := rootAbs
				curRel := ""
				for _, seg := range strings.Split(parent, "/") {
					if seg == "" || seg == "." {
						continue
					}
					curAbs = filepath.Join(curAbs, seg)
					if curRel == "" {
						curRel = seg
					} else {
						curRel += "/" + seg
					}
					addDirIgnore(curRel, curAbs)
					matcher.loadDir(curRel)
				}
			}
		}

		// For directory targets, walk non-symlink, non-ignored, non-excluded
		// descendant directories to discover nested .gitignore files.
		targetAbs := rootAbs
		var info os.FileInfo
		var err error
		if clean != "" {
			targetAbs = filepath.Join(rootAbs, filepath.FromSlash(clean))
			info, err = root.Stat(filepath.FromSlash(clean))
		} else {
			info, err = os.Stat(rootAbs)
		}
		if err != nil || !info.IsDir() {
			continue
		}
		if clean != "" && isExcludedByGlobRules(clean, true, excludeRules) {
			continue
		}
		if err := walkDir(targetAbs, clean, clean); err != nil {
			return nil, err
		}
	}

	sort.Slice(ignoreFiles, func(i, j int) bool {
		di := gitignoreDirDepth(ignoreFiles[i].relDir)
		dj := gitignoreDirDepth(ignoreFiles[j].relDir)
		if di != dj {
			return di < dj
		}
		return ignoreFiles[i].relDir < ignoreFiles[j].relDir
	})
	return ignoreFiles, nil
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
	linfo, err := os.Lstat(ig.absPath)
	if err != nil || isSpecialFile(linfo.Mode()) || linfo.IsDir() {
		return nil
	}
	relClean := cleanRelSlash(ig.relIgnore)
	if relClean == "" {
		return nil
	}
	relOS := filepath.FromSlash(relClean)
	rlinfo, err := root.Lstat(relOS)
	if err != nil || isSpecialFile(rlinfo.Mode()) || rlinfo.IsDir() {
		return nil
	}
	sinfo, err := root.Stat(relOS)
	if err != nil || isSpecialFile(sinfo.Mode()) || !sinfo.Mode().IsRegular() {
		return nil
	}

	f, err := root.Open(relOS)
	if err != nil {
		return nil
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil || isSpecialFile(finfo.Mode()) || !finfo.Mode().IsRegular() {
		return nil
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	if ig.relDir == "" {
		for sc.Scan() {
			buf.WriteString(strings.TrimRight(sc.Text(), "\r"))
			buf.WriteByte('\n')
		}
	} else {
		escapedAnc := escapeIgnoreGlobMeta(ig.relDir)
		for sc.Scan() {
			for _, rewritten := range rewriteAncestorGitignoreLine(sc.Text(), escapedAnc) {
				buf.WriteString(rewritten)
				buf.WriteByte('\n')
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("scan confined gitignore %q: %w", relClean, err)
	}
	return nil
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

func runRipgrepBatch(
	ctx context.Context,
	rgPath string,
	root *os.Root,
	rootAbs string,
	relTargets []string,
	ignoreFiles []confinedGitignore,
	allowDefaults map[string]bool,
	excludeRules []gitignoreRule,
	pattern string,
	includeGlobs, excludeGlobs []string,
	ctxLines int,
	ignoreCase, filesOnly bool,
	baseEnv []string,
	isSensitive func(string) bool,
) ([]*grepFileHits, error) {
	mergedIgnorePath, err := writeMergedConfinedGitignores(root, rootAbs, ignoreFiles)
	if err != nil {
		return nil, err
	}
	if mergedIgnorePath != "" {
		defer func() {
			_ = os.Remove(mergedIgnorePath)
		}()
	}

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
	if ignoreCase {
		args = append(args, "-i")
	}
	if ctxLines > 0 && !filesOnly {
		args = append(args, "-C", fmt.Sprintf("%d", ctxLines))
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
		if !allowDefaults[name] {
			args = append(args, "--glob", "!"+name, "--glob", "!**/"+name+"/**")
		}
	}
	// Do not pass positive includeGlobs as ripgrep --glob flags: in ripgrep,
	// positive --glob overrides --ignore-file and earlier `!` default-ignore
	// globs. Keep only negative exclusions on the rg command line (expanding
	// nested brace alternations that ripgrep rejects) and apply includeGlobs
	// via Go-side matchesGlobFiltersWithRules below.
	for _, g := range excludeGlobs {
		for _, expanded := range expandNestedBraceGlob(g, maxNestedBraceGlobExpansions) {
			if expanded == "" {
				continue
			}
			args = append(args, "--glob", "!"+expanded)
		}
	}

	args = append(args, "-e", pattern, "--")
	for _, rel := range relTargets {
		if rel == "" {
			rel = "."
		}
		args = append(args, filepath.FromSlash(rel))
	}

	cmd := exec.CommandContext(ctx, rgPath, args...)
	cmd.Dir = rootAbs
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}
	cmd.Env = security.ScrubEnv(baseEnv)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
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
		return nil, err
	}

	byPath := make(map[string]*grepFileHits)
	var order []string

	sc := bufio.NewScanner(&stdout)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var env rgJSONEnvelope
		if json.Unmarshal(sc.Bytes(), &env) != nil {
			continue
		}
		if env.Type != "match" && env.Type != "context" {
			continue
		}
		var d rgLineData
		if json.Unmarshal(env.Data, &d) != nil {
			continue
		}
		if d.Lines.Text == "" && d.Lines.Bytes != "" {
			continue
		}
		rel := cleanRelSlash(d.Path.Text)
		if rel == "" {
			continue
		}
		if !matchesGlobFiltersWithRules(rel, includeGlobs, excludeRules) {
			continue
		}
		absPath := filepath.Clean(filepath.Join(rootAbs, filepath.FromSlash(rel)))
		if isSensitive != nil && isSensitive(absPath) {
			continue
		}
		fh, ok := byPath[rel]
		if !ok {
			fh = &grepFileHits{
				displayPath: rel,
				rootAbs:     rootAbs,
				absPath:     absPath,
			}
			byPath[rel] = fh
			order = append(order, rel)
		}
		text := strings.TrimRight(d.Lines.Text, "\r\n")
		col := 0
		if len(d.Submatches) > 0 {
			col = d.Submatches[0].Start
		}
		fh.lines = append(fh.lines, grepLine{
			lineNum:      d.LineNumber,
			text:         text,
			isMatch:      env.Type == "match",
			matchByteCol: col,
		})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan ripgrep output: %w", err)
	}

	out := make([]*grepFileHits, 0, len(order))
	for _, k := range order {
		out = append(out, byPath[k])
	}
	return out, nil
}

func runGoGrepGroup(
	ctx context.Context,
	root *os.Root,
	rootAbs string,
	relTargets []string,
	pattern string,
	includeGlobs, excludeGlobs []string,
	ctxLines int,
	ignoreCase, filesOnly bool,
	isSensitive func(string) bool,
) ([]*grepFileHits, error) {
	re, err := compileGrepRegex(pattern, ignoreCase)
	if err != nil {
		return nil, err
	}

	if root == nil {
		localRoot, err := os.OpenRoot(rootAbs)
		if err != nil {
			return nil, fmt.Errorf("open workspace root %q: %w", rootAbs, err)
		}
		defer localRoot.Close()
		root = localRoot
	}

	allowDefaults := explicitDefaultsInPattern(append(append([]string{}, relTargets...), includeGlobs...)...)
	matcher := newGitignoreMatcher(rootAbs, allowDefaults)
	excludeRules := compileExcludeGlobRules(excludeGlobs)

	var results []*grepFileHits
	visited := make(map[string]bool)

	scanFile := func(absPath, relSlash string) error {
		if visited[absPath] {
			return nil
		}
		visited[absPath] = true
		if isSensitive != nil && isSensitive(absPath) {
			return nil
		}

		if !matchesGlobFiltersWithRules(relSlash, includeGlobs, excludeRules) {
			return nil
		}

		// Guard against FIFOs, devices, and sockets before opening.
		linfo, err := os.Lstat(absPath)
		if err != nil || isSpecialFile(linfo.Mode()) || linfo.IsDir() {
			return nil
		}

		relClean := cleanRelSlash(relSlash)
		if relClean == "" {
			return nil
		}
		relOS := filepath.FromSlash(relClean)

		// Kernel-confined stat checks before opening reject escaping symlinks
		// and symlinks-to-FIFOs without ever blocking on open.
		rlinfo, err := root.Lstat(relOS)
		if err != nil || isSpecialFile(rlinfo.Mode()) || rlinfo.IsDir() {
			return nil
		}
		sinfo, err := root.Stat(relOS)
		if err != nil || isSpecialFile(sinfo.Mode()) || !sinfo.Mode().IsRegular() {
			return nil
		}
		// Skip huge files > MaxTaggedFileBytes in pure-Go fallback to avoid OOM.
		if sinfo.Size() > hashline.MaxTaggedFileBytes {
			return nil
		}

		f, err := root.Open(relOS)
		if err != nil {
			return nil
		}
		defer f.Close()

		// Re-check opened descriptor to guard against TOCTOU swaps.
		finfo, err := f.Stat()
		if err != nil || isSpecialFile(finfo.Mode()) || !finfo.Mode().IsRegular() || finfo.Size() > hashline.MaxTaggedFileBytes {
			return nil
		}

		probe := make([]byte, binaryProbeBytes)
		n, perr := io.ReadFull(f, probe)
		if perr != nil && !errors.Is(perr, io.EOF) && !errors.Is(perr, io.ErrUnexpectedEOF) {
			return nil
		}
		probe = probe[:n]
		if isBinaryBytes(probe) {
			return nil
		}
		var data []byte
		if errors.Is(perr, io.EOF) || errors.Is(perr, io.ErrUnexpectedEOF) {
			data = probe
		} else {
			maxRest := hashline.MaxTaggedFileBytes - int64(len(probe))
			rest, rerr := io.ReadAll(io.LimitReader(f, maxRest+1))
			if rerr != nil || int64(len(rest)) > maxRest {
				return nil
			}
			data = make([]byte, len(probe)+len(rest))
			copy(data, probe)
			copy(data[len(probe):], rest)
		}

		hits := grepBytesRE2(relClean, rootAbs, absPath, false, data, re, ctxLines, filesOnly)
		if hits != nil {
			results = append(results, hits)
		}
		return nil
	}

	var walkDir func(dirAbs, dirRel, explicitRootRel string) error
	walkDir = func(dirAbs, dirRel, explicitRootRel string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := os.ReadDir(dirAbs)
		if err != nil {
			return nil
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			// Skip special files and all symlinks during directory traversal
			// (matching ripgrep default non-symlink-following walk semantics).
			if isSpecialFile(entry.Type()) || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			var rel string
			if dirRel == "" {
				rel = name
			} else {
				rel = dirRel + "/" + name
			}
			isDir := entry.IsDir()
			if matcher.IsIgnoredUnderRoot(rel, explicitRootRel, isDir) {
				continue
			}
			if isDir && isExcludedByGlobRules(rel, true, excludeRules) {
				continue
			}
			full := filepath.Join(dirAbs, name)
			if isDir {
				if err := walkDir(full, rel, explicitRootRel); err != nil {
					return err
				}
				continue
			}
			if err := scanFile(full, rel); err != nil {
				return err
			}
		}
		return nil
	}

	for _, rel := range relTargets {
		clean := cleanRelSlash(rel)
		targetAbs := rootAbs
		var info os.FileInfo
		if clean != "" {
			targetAbs = filepath.Join(rootAbs, filepath.FromSlash(clean))
			info, err = root.Stat(filepath.FromSlash(clean))
		} else {
			info, err = os.Stat(rootAbs)
		}
		if err != nil {
			continue
		}
		if info.IsDir() {
			if clean != "" && isExcludedByGlobRules(clean, true, excludeRules) {
				continue
			}
			if err := walkDir(targetAbs, clean, clean); err != nil {
				return nil, err
			}
		} else {
			if err := scanFile(targetAbs, clean); err != nil {
				return nil, err
			}
		}
	}

	return results, nil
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

func grepBytesRE2(displayPath, rootAbs, absPath string, isArtifact bool, data []byte, re *regexp.Regexp, ctxLines int, filesOnly bool) *grepFileHits {
	lines := splitNormalizedLines(string(data))
	if len(lines) == 0 {
		return nil
	}

	type matchPos struct {
		idx int
		col int
	}
	var matches []matchPos
	for i, line := range lines {
		loc := re.FindStringIndex(line)
		if loc != nil {
			matches = append(matches, matchPos{idx: i, col: loc[0]})
			if filesOnly {
				return &grepFileHits{
					displayPath: displayPath,
					rootAbs:     rootAbs,
					absPath:     absPath,
					isArtifact:  isArtifact,
					lines: []grepLine{{
						lineNum:      i + 1,
						text:         line,
						isMatch:      true,
						matchByteCol: loc[0],
					}},
				}
			}
		}
	}
	if len(matches) == 0 {
		return nil
	}

	included := make(map[int]grepLine, len(matches)*(1+2*ctxLines))
	for _, m := range matches {
		included[m.idx] = grepLine{
			lineNum:      m.idx + 1,
			text:         lines[m.idx],
			isMatch:      true,
			matchByteCol: m.col,
		}
		lo := m.idx - ctxLines
		if lo < 0 {
			lo = 0
		}
		hi := m.idx + ctxLines
		if hi >= len(lines) {
			hi = len(lines) - 1
		}
		for j := lo; j <= hi; j++ {
			if existing, ok := included[j]; !ok || !existing.isMatch {
				if j != m.idx {
					included[j] = grepLine{
						lineNum: j + 1,
						text:    lines[j],
						isMatch: false,
					}
				}
			}
		}
	}

	outLines := make([]grepLine, 0, len(included))
	for _, gl := range included {
		outLines = append(outLines, gl)
	}
	sort.Slice(outLines, func(i, j int) bool {
		return outLines[i].lineNum < outLines[j].lineNum
	})

	return &grepFileHits{
		displayPath: displayPath,
		rootAbs:     rootAbs,
		absPath:     absPath,
		isArtifact:  isArtifact,
		lines:       outLines,
	}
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

func (e *Engine) formatGrepFilesOnly(files []*grepFileHits, skip, maxResults, maxBytes int, usedRG bool) GrepResult {
	if skip >= len(files) {
		return GrepResult{Output: "", UsedRipgrep: usedRG}
	}
	sliced := files[skip:]
	truncated := false
	if len(sliced) > maxResults {
		sliced = sliced[:maxResults]
		truncated = true
	}

	paths := make([]string, 0, len(sliced))
	summaries := make([]GrepFileSummary, 0, len(sliced))
	for _, fh := range sliced {
		paths = append(paths, fh.displayPath)
		hits := 0
		for _, gl := range fh.lines {
			if gl.isMatch {
				hits++
			}
		}
		if hits == 0 {
			hits = 1
		}
		summaries = append(summaries, GrepFileSummary{
			DisplayPath: fh.displayPath,
			AbsPath:     fh.absPath,
			IsArtifact:  fh.isArtifact,
			MatchCount:  hits,
		})
	}
	out := FormatGroupedPaths(paths)
	if maxBytes > 0 && len(out) > maxBytes {
		cut := floorUTF8Bytes(out, maxBytes)
		out = out[:cut] + "\n[...output truncated by byte budget...]"
		truncated = true
	} else if truncated {
		out += fmt.Sprintf("\n[...%d more matching files omitted...]", len(files)-skip-len(sliced))
	}

	return GrepResult{
		Output:      out,
		MatchCount:  len(sliced),
		FileCount:   len(sliced),
		Files:       summaries,
		Truncated:   truncated,
		UsedRipgrep: usedRG,
	}
}

type grepRenderFile struct {
	hits        *grepFileHits
	tag         string
	canSnapshot bool
	fullText    string
}

func readFileForGrepSeed(root *os.Root, rootAbs, relSlash, absPath string) (tag string, canSnap bool, fullText string) {
	relClean := cleanRelSlash(relSlash)
	if relClean == "" {
		return "", false, ""
	}
	// Guard against FIFOs, devices, and sockets before opening.
	if absPath != "" {
		linfo, err := os.Lstat(absPath)
		if err != nil || isSpecialFile(linfo.Mode()) || linfo.IsDir() {
			return "", false, ""
		}
	}
	if root == nil {
		if rootAbs == "" {
			return "", false, ""
		}
		localRoot, err := os.OpenRoot(rootAbs)
		if err != nil {
			return "", false, ""
		}
		defer localRoot.Close()
		root = localRoot
	}

	relOS := filepath.FromSlash(relClean)
	rlinfo, err := root.Lstat(relOS)
	if err != nil || isSpecialFile(rlinfo.Mode()) || rlinfo.IsDir() {
		return "", false, ""
	}
	sinfo, err := root.Stat(relOS)
	if err != nil || isSpecialFile(sinfo.Mode()) || !sinfo.Mode().IsRegular() || sinfo.Size() > hashline.MaxTaggedFileBytes {
		return "", false, ""
	}

	f, err := root.Open(relOS)
	if err != nil {
		return "", false, ""
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil || isSpecialFile(finfo.Mode()) || !finfo.Mode().IsRegular() || finfo.Size() > hashline.MaxTaggedFileBytes {
		return "", false, ""
	}

	data, err := io.ReadAll(io.LimitReader(f, hashline.MaxTaggedFileBytes+1))
	if err != nil || int64(len(data)) > hashline.MaxTaggedFileBytes {
		return "", false, ""
	}
	tag, canSnap = hashline.FileHashWithCutoff(data)
	if canSnap {
		fullText = string(data)
	}
	return tag, canSnap, fullText
}

func (e *Engine) formatAndSeedGrep(
	files []*grepFileHits,
	matchCount int,
	fairnessTruncated bool,
	maxBytes int,
	usedRG bool,
) GrepResult {
	return e.formatAndSeedGrepFor(context.Background(), files, matchCount, fairnessTruncated, maxBytes, usedRG)
}

func (e *Engine) formatAndSeedGrepFor(
	ctx context.Context,
	files []*grepFileHits,
	matchCount int,
	fairnessTruncated bool,
	maxBytes int,
	usedRG bool,
) GrepResult {
	chatID := chatctx.FromContext(ctx)
	rootsByAbs := make(map[string]*os.Root)
	var rootClosers []func()
	defer func() {
		for _, fn := range rootClosers {
			fn()
		}
	}()

	entries := make([]PathEntry[*grepRenderFile], 0, len(files))
	for _, fh := range files {
		rf := &grepRenderFile{hits: fh}
		if !fh.isArtifact && fh.absPath != "" {
			rootAbs := fh.rootAbs
			if rootAbs == "" && e != nil && e.workspace != nil {
				rootAbs = e.workspace.ActiveRootFor(chatID)
			}
			if rootAbs != "" {
				rootHandle, ok := rootsByAbs[rootAbs]
				if !ok {
					if rh, cleanup, err := e.openRootHandle(rootAbs); err == nil {
						rootHandle = rh
						rootsByAbs[rootAbs] = rh
						rootClosers = append(rootClosers, cleanup)
					}
				}
				if rootHandle != nil {
					rf.tag, rf.canSnapshot, rf.fullText = readFileForGrepSeed(rootHandle, rootAbs, fh.displayPath, fh.absPath)
				}
			}
		}
		entries = append(entries, PathEntry[*grepRenderFile]{
			Path:  fh.displayPath,
			Value: rf,
		})
	}

	tree := BuildPathTree(entries)

	type seedRecord struct {
		rf            *grepRenderFile
		headerEmitted bool
		fullLines     []int
	}
	var seedRecords []*seedRecord

	var b strings.Builder
	truncated := fairnessTruncated
	byteTruncated := false

	appendLine := func(s string) bool {
		addLen := len(s)
		if b.Len() > 0 {
			addLen++
		}
		if maxBytes > 0 && b.Len()+addLen > maxBytes {
			byteTruncated = true
			truncated = true
			return false
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(s)
		return true
	}

	WalkPathTree(tree,
		func(headerDepth int, chainName string) {
			if byteTruncated {
				return
			}
			if b.Len() > 0 {
				if !appendLine("") {
					return
				}
			}
			appendLine(fmt.Sprintf("%s %s/", strings.Repeat("#", headerDepth), chainName))
		},
		func(enclosingDepth int, file PathTreeFile[*grepRenderFile]) {
			if byteTruncated {
				return
			}
			rf := file.Value
			if enclosingDepth == 0 && b.Len() > 0 {
				if !appendLine("") {
					return
				}
			}
			fileHeader := fmt.Sprintf("%s %s", strings.Repeat("#", enclosingDepth+1), file.Name)
			if rf.tag != "" {
				fileHeader += "#" + rf.tag
			}
			if !appendLine(fileHeader) {
				return
			}

			rec := &seedRecord{
				rf:            rf,
				headerEmitted: true,
			}
			seedRecords = append(seedRecords, rec)

			prevLine := 0
			for _, gl := range rf.hits.lines {
				if prevLine > 0 && gl.lineNum > prevLine+1 {
					if !appendLine("...") {
						break
					}
				}
				displayText, colTrunc := truncateMatchCentered(gl.text, gl.matchByteCol, GrepMaxLineBytes)
				row := fmt.Sprintf("%d:%s", gl.lineNum, displayText)
				if !appendLine(row) {
					break
				}
				if !colTrunc {
					rec.fullLines = append(rec.fullLines, gl.lineNum)
				}
				prevLine = gl.lineNum
			}
		},
	)

	if byteTruncated {
		b.WriteString("\n[...output truncated by byte budget...]")
	} else if fairnessTruncated {
		b.WriteString("\n[...additional matches omitted; refine pattern or increase max_results...]")
	}

	// Seed EditStore strictly AFTER byte truncation so only surviving non-truncated
	// lines are marked seen; header-only files receive sentinel [0] so the tag is
	// registered without marking unseen lines editable.
	if e.edits != nil {
		for _, rec := range seedRecords {
			if !rec.headerEmitted || rec.rf.hits.isArtifact || !rec.rf.canSnapshot {
				continue
			}
			seen := rec.fullLines
			if len(seen) == 0 {
				seen = []int{0}
			}
			e.edits.RecordSnapshotFor(chatID, rec.rf.hits.absPath, rec.rf.fullText, seen)
			e.edits.RecordSeenLinesFor(chatID, rec.rf.hits.absPath, rec.rf.tag, seen)
		}
	}

	summaries := make([]GrepFileSummary, 0, len(seedRecords))
	for _, rec := range seedRecords {
		if !rec.headerEmitted || rec.rf == nil || rec.rf.hits == nil {
			continue
		}
		fh := rec.rf.hits
		fs := GrepFileSummary{
			DisplayPath: fh.displayPath,
			AbsPath:     fh.absPath,
			IsArtifact:  fh.isArtifact,
		}
		for _, gl := range fh.lines {
			if !gl.isMatch {
				continue
			}
			fs.MatchCount++
			displayText, _ := truncateMatchCentered(gl.text, gl.matchByteCol, GrepMaxLineBytes)
			fs.Matches = append(fs.Matches, GrepMatchPreview{
				Line: gl.lineNum,
				Text: displayText,
			})
		}
		if fs.MatchCount == 0 {
			fs.MatchCount = len(fh.lines)
		}
		summaries = append(summaries, fs)
	}

	return GrepResult{
		Output:      b.String(),
		MatchCount:  matchCount,
		FileCount:   len(seedRecords),
		Files:       summaries,
		Truncated:   truncated,
		UsedRipgrep: usedRG,
	}
}

// truncateMatchCentered truncates a grep line to at most maxBytes strictly on
// UTF-8 rune boundaries, centering the kept window around matchByteIdx and
// appending " [col C]" (1-based rune column) when truncated.
func truncateMatchCentered(line string, matchByteIdx int, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(line) <= maxBytes {
		return line, false
	}
	if matchByteIdx < 0 {
		matchByteIdx = 0
	}
	if matchByteIdx > len(line) {
		matchByteIdx = len(line)
	}
	matchByteIdx = floorUTF8Bytes(line, matchByteIdx)

	// Compute 1-based rune column of matchByteIdx.
	runeCol := utf8.RuneCountInString(line[:matchByteIdx]) + 1
	colSuffix := fmt.Sprintf(" [col %d]", runeCol)

	const ellipsis = "..."
	if maxBytes <= len(colSuffix)+2*len(ellipsis) {
		cut := floorUTF8Bytes(line, maxBytes)
		return line[:cut], true
	}

	// Reserve worst-case space for leading "...", trailing "...", and " [col C]".
	avail := maxBytes - len(colSuffix) - 2*len(ellipsis)
	if avail < 8 {
		avail = 8
	}

	half := avail / 2
	start := matchByteIdx - half
	if start < 0 {
		start = 0
	}
	end := start + avail
	if end > len(line) {
		end = len(line)
		start = end - avail
		if start < 0 {
			start = 0
		}
	}

	// Snap window boundaries onto valid UTF-8 rune boundaries without exceeding avail.
	if start > 0 {
		start = ceilUTF8Bytes(line, start)
	}
	if end < len(line) {
		end = floorUTF8Bytes(line, end)
	}
	if end < start {
		end = start
	}

	var out strings.Builder
	if start > 0 {
		out.WriteString(ellipsis)
	}
	out.WriteString(line[start:end])
	if end < len(line) {
		out.WriteString(ellipsis)
	}
	out.WriteString(colSuffix)
	return out.String(), true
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
		if strings.HasPrefix(tok, "!") {
			if g := strings.TrimPrefix(tok, "!"); g != "" {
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
	closeIdx = -1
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
