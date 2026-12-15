package search

import (
	"bufio"
	"bytes"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

const binaryProbeBytes = 8192

var defaultIgnoredNames = map[string]struct{}{
	".git":         {},
	"node_modules": {},
	"dist":         {},
	"__pycache__":  {},
}

// isSpecialFile reports whether mode describes a FIFO, device, or socket that
// could hang or misbehave if opened for reading.
func isSpecialFile(mode fs.FileMode) bool {
	return mode&(os.ModeNamedPipe|os.ModeDevice|os.ModeCharDevice|os.ModeSocket) != 0
}

// isBinaryBytes checks the initial probe window (up to 8 KiB) for NUL bytes.
func isBinaryBytes(data []byte) bool {
	probe := data
	if len(probe) > binaryProbeBytes {
		probe = probe[:binaryProbeBytes]
	}
	return bytes.IndexByte(probe, 0) >= 0
}

type gitignoreRule struct {
	baseRel  string // slash-separated dir relative to walk root ("" for root)
	pattern  string // normalized pattern without leading '!' or '/' or trailing '/'
	negated  bool
	dirOnly  bool
	anchored bool
}

// gitignoreMatcher evaluates default ignores plus hierarchical .gitignore files.
type gitignoreMatcher struct {
	rootAbs       string
	rules         []gitignoreRule
	loadedDirs    map[string]bool
	allowDefaults map[string]bool // default-ignored names explicitly requested by caller
}

func newGitignoreMatcher(rootAbs string, allowDefaults map[string]bool) *gitignoreMatcher {
	m := &gitignoreMatcher{
		rootAbs:       filepath.Clean(rootAbs),
		loadedDirs:    make(map[string]bool),
		allowDefaults: allowDefaults,
	}
	m.loadDir("")
	return m
}

// loadDir reads <rootAbs>/<dirRel>/.gitignore once if present, enforcing
// kernel-level *os.Root confinement so symlinks escaping rootAbs and special
// files (FIFOs, devices, sockets) are never opened.
func (m *gitignoreMatcher) loadDir(dirRel string) {
	dirRel = cleanRelSlash(dirRel)
	if m.loadedDirs[dirRel] {
		return
	}
	m.loadedDirs[dirRel] = true

	relIgnore := ".gitignore"
	if dirRel != "" {
		relIgnore = dirRel + "/.gitignore"
	}
	ignorePath := filepath.Join(m.rootAbs, filepath.FromSlash(relIgnore))

	fi, err := os.Lstat(ignorePath)
	if !isUsableIgnore(fi, err) {
		return
	}
	m.loadIgnoreFile(relIgnore, dirRel)
}

func isUsableIgnore(fi fs.FileInfo, err error) bool {
	if err != nil {
		return false
	}
	if fi.IsDir() {
		return false
	}
	return !isSpecialFile(fi.Mode())
}

func openIgnore(root *os.Root, relOS string) (*os.File, bool) {
	linfo, err := root.Lstat(relOS)
	if !isUsableIgnore(linfo, err) {
		return nil, false
	}
	sinfo, err := root.Stat(relOS)
	if !isUsableIgnore(sinfo, err) || !sinfo.Mode().IsRegular() {
		return nil, false
	}
	f, err := root.Open(relOS)
	if err != nil {
		return nil, false
	}
	finfo, err := f.Stat()
	if !isUsableIgnore(finfo, err) || !finfo.Mode().IsRegular() {
		f.Close()
		return nil, false
	}
	return f, true
}

func (m *gitignoreMatcher) loadIgnoreFile(relIgnore, dirRel string) {
	root, err := os.OpenRoot(m.rootAbs)
	if err != nil {
		return
	}
	defer root.Close()

	relOS := filepath.FromSlash(relIgnore)
	f, ok := openIgnore(root, relOS)
	if !ok {
		return
	}
	defer f.Close()
	m.appendIgnoreRules(f, dirRel)
}

func (m *gitignoreMatcher) appendIgnoreRules(f *os.File, dirRel string) {
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	for sc.Scan() {
		if rule, ok := parseGitignoreLine(dirRel, sc.Text()); ok {
			m.rules = append(m.rules, rule)
		}
	}
	if sc.Err() != nil {
		return
	}
}

// loadAncestors ensures .gitignore files along every ancestor from root down to dirRel are loaded.
func (m *gitignoreMatcher) loadAncestors(dirRel string) {
	m.loadDir("")
	dirRel = cleanRelSlash(dirRel)
	if dirRel == "" {
		return
	}
	parts := strings.Split(dirRel, "/")
	cur := ""
	for _, p := range parts {
		if cur == "" {
			cur = p
		} else {
			cur += "/" + p
		}
		m.loadDir(cur)
	}
}

// IsIgnored reports whether relPath (slash-separated, relative to rootAbs) is ignored.
func (m *gitignoreMatcher) IsIgnored(relPath string, isDir bool) bool {
	return m.IsIgnoredUnderRoot(relPath, "", isDir)
}

// IsIgnoredUnderRoot reports whether relPath (slash-separated, relative to rootAbs)
// is ignored when walking beneath an explicitly targeted directory explicitRootRel.
// When explicitRootRel is "" or ".", all ancestors are evaluated as in IsIgnored.
// When explicitRootRel is non-empty and relPath lies strictly beneath explicitRootRel,
// directory rules and default ignores matching explicitRootRel (or its ancestors) do
// not reject relPath, while all rules and default ignores are still evaluated against
// intermediate ancestors strictly below explicitRootRel and against relPath itself.
func (m *gitignoreMatcher) IsIgnoredUnderRoot(relPath, explicitRootRel string, isDir bool) bool {
	relPath = cleanRelSlash(relPath)
	if relPath == "" {
		return false
	}

	explicitRootRel = cleanRelSlash(explicitRootRel)
	if explicitRootRel != "" {
		if relPath == explicitRootRel {
			return false
		}
		if !strings.HasPrefix(relPath, explicitRootRel+"/") {
			explicitRootRel = ""
		}
	}

	// Check default-ignored path segments strictly below explicitRootRel
	// (or all segments when explicitRootRel is empty) unless explicitly allowed.
	checkRel := relPath
	if explicitRootRel != "" {
		checkRel = strings.TrimPrefix(relPath, explicitRootRel+"/")
	}
	for seg := range strings.SplitSeq(checkRel, "/") {
		if _, isDefault := defaultIgnoredNames[seg]; isDefault {
			if !m.allowDefaults[seg] {
				return true
			}
		}
	}

	// Ensure ancestor .gitignore files from root down to relPath's parent are loaded.
	if parent := path.Dir(relPath); parent != "." && parent != "" {
		m.loadAncestors(parent)
	} else {
		m.loadDir("")
	}

	// Evaluate intermediate ancestor directories strictly below explicitRootRel top-down.
	// If any intermediate directory is ignored, everything beneath it is ignored.
	subParts := strings.Split(checkRel, "/")
	cur := explicitRootRel
	for i := 0; i < len(subParts)-1; i++ {
		if cur == "" {
			cur = subParts[i]
		} else {
			cur += "/" + subParts[i]
		}
		if m.isPathDirectlyIgnored(cur, true) {
			return true
		}
	}

	return m.isPathDirectlyIgnored(relPath, isDir)
}

// isPathDirectlyIgnored evaluates loaded rules directly against targetRel
// without re-evaluating ancestor directories.
func (m *gitignoreMatcher) isPathDirectlyIgnored(targetRel string, isDir bool) bool {
	ignored := false
	for _, rule := range m.rules {
		if !isUnderBase(targetRel, rule.baseRel) {
			continue
		}
		subRel := targetRel
		if rule.baseRel != "" {
			subRel = strings.TrimPrefix(targetRel, rule.baseRel+"/")
		}
		if rule.matchesDirect(subRel, isDir) {
			ignored = !rule.negated
		}
	}
	return ignored
}

func parseGitignoreLine(baseRel, raw string) (gitignoreRule, bool) {
	line := strings.TrimRight(raw, "\r")
	if line == "" {
		return gitignoreRule{}, false
	}

	line = trimTrailingUnescapedSpaces(line)
	if line == "" {
		return gitignoreRule{}, false
	}

	if strings.HasPrefix(line, "#") {
		return gitignoreRule{}, false
	}

	negated := false
	if strings.HasPrefix(line, "!") {
		negated = true
		line = line[1:]
	} else if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
		line = line[1:]
	}

	if line == "" {
		return gitignoreRule{}, false
	}

	dirOnly := false
	if strings.HasSuffix(line, "/") {
		dirOnly = true
		line = strings.TrimRight(line, "/")
	}
	if line == "" {
		return gitignoreRule{}, false
	}

	anchored := false
	if strings.HasPrefix(line, "/") {
		anchored = true
		line = strings.TrimLeft(line, "/")
	} else if strings.Contains(line, "/") {
		// In gitignore semantics, a slash anywhere in the pattern (other than
		// trailing) anchors the pattern relative to the .gitignore directory.
		anchored = true
	}

	if line == "" {
		return gitignoreRule{}, false
	}

	return gitignoreRule{
		baseRel:  baseRel,
		pattern:  line,
		negated:  negated,
		dirOnly:  dirOnly,
		anchored: anchored,
	}, true
}

func (r gitignoreRule) matchesDirect(subRel string, isDir bool) bool {
	if r.dirOnly && !isDir {
		return false
	}
	return r.matchPath(subRel)
}

func (r gitignoreRule) matchPath(rel string) bool {
	if strings.HasSuffix(r.pattern, "/**") {
		prefix := r.pattern
		for strings.HasSuffix(prefix, "/**") {
			prefix = strings.TrimSuffix(prefix, "/**")
		}
		// In gitignore semantics, "<prefix>/**" matches only entries strictly
		// beneath <prefix>/, never <prefix> itself.
		if prefix == "" {
			return strings.Contains(rel, "/")
		}
		for idx := strings.IndexByte(rel, '/'); idx >= 0; {
			if ok, err := doublestar.Match(prefix, rel[:idx]); err == nil && ok {
				return true
			}
			next := strings.IndexByte(rel[idx+1:], '/')
			if next < 0 {
				break
			}
			idx += 1 + next
		}
		return false
	}
	if r.anchored {
		ok, err := doublestar.Match(r.pattern, rel)
		return err == nil && ok
	}
	// Unanchored pattern matches basename or anywhere in the subtree.
	base := path.Base(rel)
	if ok, err := doublestar.Match(r.pattern, base); err == nil && ok {
		return true
	}
	if ok, err := doublestar.Match("**/"+r.pattern, rel); err == nil && ok {
		return true
	}
	return false
}

func trimTrailingUnescapedSpaces(s string) string {
	end := len(s)
	for end > 0 && s[end-1] == ' ' {
		// Count preceding backslashes.
		bs := 0
		for i := end - 2; i >= 0 && s[i] == '\\'; i-- {
			bs++
		}
		if bs%2 == 1 {
			// Escaped space; unescape it and stop trimming.
			return s[:end-2] + " "
		}
		end--
	}
	return s[:end]
}

func cleanRelSlash(rel string) string {
	rel = strings.ReplaceAll(rel, "\\", "/")
	rel = strings.TrimPrefix(rel, "./")
	rel = strings.Trim(rel, "/")
	if rel == "." {
		return ""
	}
	return rel
}

func isUnderBase(relPath, baseRel string) bool {
	if baseRel == "" {
		return relPath != ""
	}
	return strings.HasPrefix(relPath, baseRel+"/")
}

// explicitDefaultsInPattern detects whether a glob pattern or target path
// explicitly names any default-ignored directory (such as .git or node_modules).
func explicitDefaultsInPattern(patterns ...string) map[string]bool {
	allowed := make(map[string]bool)
	for _, p := range patterns {
		norm := strings.ReplaceAll(p, "\\", "/")
		for seg := range strings.SplitSeq(norm, "/") {
			seg = strings.TrimPrefix(seg, "!")
			if _, ok := defaultIgnoredNames[seg]; ok {
				allowed[seg] = true
			}
		}
	}
	return allowed
}
