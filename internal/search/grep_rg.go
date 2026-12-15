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
	"sort"
	"strings"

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
				for seg := range strings.SplitSeq(parent, "/") {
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
	if query.ctxLines > 0 && !query.filesOnly {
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

func parseRipgrepHits(stdout io.Reader, group *grepGroup, query *grepQuery) ([]*grepFileHits, error) {
	byPath := make(map[string]*grepFileHits)
	var out []*grepFileHits

	sc := bufio.NewScanner(stdout)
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
	return out, nil
}
