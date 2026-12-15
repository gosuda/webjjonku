package search

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"gosuda.org/webjjonku/internal/chatctx"
)

// GlobRequest specifies parameters for Engine.Glob.
type GlobRequest struct {
	Pattern    string        `json:"pattern"`
	Path       string        `json:"path,omitempty"`
	MaxResults int           `json:"max_results,omitempty"`
	Timeout    time.Duration `json:"-"`
}

// GlobResult holds the prefix-folded output, mtime-sorted matches, and partial
// timeout status from Engine.Glob.
type GlobResult struct {
	Output  string
	RootAbs string
	BaseAbs string
	Matches []string
	Total   int
	Partial bool
}

type globMatchItem struct {
	relPath       string
	mtimeUnixNano int64
}

// Glob finds files matching req.Pattern using Pure Go doublestar/v4 while
// honoring .gitignore and default ignores (unless explicitly targeted by the
// pattern). Matches are sorted by mtime descending (tie-break path ascending)
// and formatted via FormatGroupedPaths. If the walk timeout (default 5s) expires
// mid-walk, partial matches collected so far are returned with Partial=true and
// an explicit incomplete notice.
func (e *Engine) Glob(ctx context.Context, req GlobRequest) (GlobResult, error) {
	if err := ctx.Err(); err != nil {
		return GlobResult{}, err
	}
	pattern, err := globPattern(req.Pattern)
	if err != nil {
		return GlobResult{}, err
	}
	if e.workspace == nil {
		return GlobResult{}, ErrNoWorkspace
	}
	rootAbs, baseAbs, relPath, err := e.globBaseDir(ctx, req.Path)
	if err != nil {
		return GlobResult{}, err
	}
	maxResults := req.MaxResults
	if maxResults <= 0 {
		maxResults = DefaultGlobMaxResults
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = e.globTimeout
	}
	walkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	baseRel := cleanRelSlash(relPath)
	w := &globWalk{
		pattern: pattern,
		matcher: newGitignoreMatcher(rootAbs, explicitDefaultsInPattern(pattern, relPath)),
		baseRel: baseRel,
	}
	contexts := globContexts{parent: ctx, walk: walkCtx}
	if err := w.walkDir(contexts, baseAbs, globRels{root: baseRel}); err != nil {
		return GlobResult{}, err
	}
	return w.result(rootAbs, baseAbs, maxResults, timeout), nil
}

func globPattern(raw string) (string, error) {
	pattern := strings.TrimSpace(raw)
	if pattern == "" {
		return "", errors.New("glob pattern is required")
	}
	pattern = strings.ReplaceAll(pattern, "\\", "/")
	if !doublestar.ValidatePattern(pattern) {
		return "", fmt.Errorf("invalid glob pattern %q", raw)
	}
	return pattern, nil
}

func (e *Engine) globBaseDir(ctx context.Context, target string) (string, string, string, error) {
	baseTarget := target
	if strings.TrimSpace(baseTarget) == "" {
		baseTarget = "."
	}
	resolved, err := e.workspace.ResolvePathFor(chatctx.FromContext(ctx), baseTarget)
	if err != nil {
		return "", "", "", err
	}
	if !resolved.Exists {
		return "", "", "", fmt.Errorf("glob path %q: %w", baseTarget, os.ErrNotExist)
	}
	info, err := os.Stat(resolved.AbsPath)
	if err != nil {
		return "", "", "", fmt.Errorf("stat %q: %w", resolved.RelPath, err)
	}
	if !info.IsDir() {
		return "", "", "", fmt.Errorf("%q: %w", resolved.RelPath, ErrNotDirectory)
	}
	return resolved.Root, resolved.AbsPath, resolved.RelPath, nil
}

type globWalk struct {
	pattern string
	matcher *gitignoreMatcher
	baseRel string
	matches []globMatchItem
	partial bool
}

type globContexts struct {
	parent context.Context
	walk   context.Context
}

type globRels struct {
	root string
	base string
}

func globStop(contexts globContexts) (bool, error) {
	err := contexts.walk.Err()
	if err == nil {
		return false, nil
	}
	if errors.Is(err, context.DeadlineExceeded) && contexts.parent.Err() == nil {
		return true, nil
	}
	return false, err
}

func (w *globWalk) walkDir(contexts globContexts, dirAbs string, rels globRels) error {
	timedOut, err := globStop(contexts)
	if err != nil {
		return err
	}
	if timedOut {
		w.partial = true
		return nil
	}
	for _, entry := range listReadableDirEntries(dirAbs) {
		stop, err := w.visitEntry(contexts, dirAbs, rels, entry)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}
	return nil
}

func (w *globWalk) visitEntry(contexts globContexts, dirAbs string, rels globRels, entry os.DirEntry) (bool, error) {
	timedOut, err := globStop(contexts)
	if err != nil {
		return false, err
	}
	if timedOut {
		w.partial = true
		return true, nil
	}
	name := entry.Name()
	if isSpecialFile(entry.Type()) {
		return false, nil
	}
	childRootRel := childRelSlash(rels.root, name)
	childBaseRel := childRelSlash(rels.base, name)
	isDir := entry.IsDir()
	if w.matcher.IsIgnoredUnderRoot(childRootRel, w.baseRel, isDir) {
		return false, nil
	}
	if isDir {
		child := globRels{root: childRootRel, base: childBaseRel}
		if err := w.walkDir(contexts, filepath.Join(dirAbs, name), child); err != nil {
			return false, err
		}
		return w.partial, nil
	}
	w.addMatch(entry, childRootRel, childBaseRel)
	return false, nil
}

func (w *globWalk) addMatch(entry os.DirEntry, rootRel, baseRel string) {
	ok, err := doublestar.Match(w.pattern, baseRel)
	if err != nil || !ok {
		return
	}
	fi, err := entry.Info()
	if err != nil || isSpecialFile(fi.Mode()) {
		return
	}
	w.matches = append(w.matches, globMatchItem{
		relPath:       rootRel,
		mtimeUnixNano: fi.ModTime().UnixNano(),
	})
}

func (w *globWalk) result(rootAbs, baseAbs string, maxResults int, timeout time.Duration) GlobResult {
	slices.SortFunc(w.matches, func(a, b globMatchItem) int {
		return cmp.Or(
			cmp.Compare(b.mtimeUnixNano, a.mtimeUnixNano),
			cmp.Compare(a.relPath, b.relPath),
		)
	})
	total := len(w.matches)
	elided := 0
	if len(w.matches) > maxResults {
		elided = len(w.matches) - maxResults
		w.matches = w.matches[:maxResults]
	}
	paths := make([]string, len(w.matches))
	for i, m := range w.matches {
		paths[i] = m.relPath
	}
	out := FormatGroupedPaths(paths)
	if elided > 0 {
		out = appendGlobLine(out, fmt.Sprintf("[...%d more matches omitted...]", elided))
	}
	if w.partial {
		notice := fmt.Sprintf("[Partial results: search timed out after %s; more matches may exist]", formatTimeoutLabel(timeout))
		out = appendGlobLine(out, notice)
	}
	return GlobResult{
		Output:  out,
		RootAbs: rootAbs,
		BaseAbs: baseAbs,
		Matches: paths,
		Total:   total,
		Partial: w.partial,
	}
}

func appendGlobLine(out, line string) string {
	if out != "" {
		out += "\n"
	}
	return out + line
}

func formatTimeoutLabel(d time.Duration) string {
	if d%time.Second == 0 && d >= time.Second {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return d.String()
}
