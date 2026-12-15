package search

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"

	"gosuda.org/webjjonku/internal/hashline"
)

func runGoGrepGroup(ctx context.Context, group *grepGroup, query *grepQuery) ([]*grepFileHits, error) {
	re, err := compileGrepRegex(query.pattern, query.ignoreCase)
	if err != nil {
		return nil, err
	}

	root, rootAbs := group.root, group.rootAbs
	matcher := newGitignoreMatcher(rootAbs, group.allowDefaults)

	var results []*grepFileHits
	visited := make(map[string]bool)

	scanFile := func(absPath, relSlash string) error {
		if visited[absPath] {
			return nil
		}
		visited[absPath] = true
		if group.isSensitive != nil && group.isSensitive(absPath) {
			return nil
		}

		if !matchesGlobFiltersWithRules(relSlash, query.includeGlobs, query.excludeRules) {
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

		hits := grepBytesRE2(relClean, rootAbs, absPath, false, data, re, query.ctxLines, query.filesOnly)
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
			if isDir && isExcludedByGlobRules(rel, true, query.excludeRules) {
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

	for _, rel := range group.rels {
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
			if clean != "" && isExcludedByGlobRules(clean, true, query.excludeRules) {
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
		lo := max(m.idx-ctxLines, 0)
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
