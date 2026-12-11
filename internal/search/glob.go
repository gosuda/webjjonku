package search

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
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
	pattern := strings.TrimSpace(req.Pattern)
	if pattern == "" {
		return GlobResult{}, errors.New("glob pattern is required")
	}
	pattern = strings.ReplaceAll(pattern, "\\", "/")
	if !doublestar.ValidatePattern(pattern) {
		return GlobResult{}, fmt.Errorf("invalid glob pattern %q", req.Pattern)
	}

	if e.workspace == nil {
		return GlobResult{}, ErrNoWorkspace
	}

	baseTarget := req.Path
	if strings.TrimSpace(baseTarget) == "" {
		baseTarget = "."
	}
	resolved, err := e.workspace.ResolvePathFor(chatctx.FromContext(ctx), baseTarget)
	if err != nil {
		return GlobResult{}, err
	}
	if !resolved.Exists {
		return GlobResult{}, fmt.Errorf("glob path %q: %w", baseTarget, os.ErrNotExist)
	}
	info, err := os.Stat(resolved.AbsPath)
	if err != nil {
		return GlobResult{}, fmt.Errorf("stat %q: %w", resolved.RelPath, err)
	}
	if !info.IsDir() {
		return GlobResult{}, fmt.Errorf("%q: %w", resolved.RelPath, ErrNotDirectory)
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

	allowDefaults := explicitDefaultsInPattern(pattern, resolved.RelPath)
	matcher := newGitignoreMatcher(resolved.Root, allowDefaults)

	baseRel := cleanRelSlash(resolved.RelPath)

	var matches []globMatchItem
	partial := false

	var walkDir func(dirAbs, relFromRoot, relFromBase string) error
	walkDir = func(dirAbs, relFromRoot, relFromBase string) error {
		if err := walkCtx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				partial = true
				return nil
			}
			return err
		}

		entries, err := os.ReadDir(dirAbs)
		if err != nil {
			return nil
		}
		for _, entry := range entries {
			if err := walkCtx.Err(); err != nil {
				if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					partial = true
					return nil
				}
				return err
			}

			name := entry.Name()
			if isSpecialFile(entry.Type()) {
				continue
			}

			childRootRel := name
			if relFromRoot != "" {
				childRootRel = relFromRoot + "/" + name
			}
			childBaseRel := name
			if relFromBase != "" {
				childBaseRel = relFromBase + "/" + name
			}

			isDir := entry.IsDir()
			if matcher.IsIgnoredUnderRoot(childRootRel, baseRel, isDir) {
				continue
			}

			fullPath := filepath.Join(dirAbs, name)
			if isDir {
				if err := walkDir(fullPath, childRootRel, childBaseRel); err != nil {
					return err
				}
				if partial {
					return nil
				}
				continue
			}

			if ok, merr := doublestar.Match(pattern, childBaseRel); merr == nil && ok {
				fi, serr := entry.Info()
				if serr != nil || isSpecialFile(fi.Mode()) {
					continue
				}
				matches = append(matches, globMatchItem{
					relPath:       childRootRel,
					mtimeUnixNano: fi.ModTime().UnixNano(),
				})
			}
		}
		return nil
	}

	if err := walkDir(resolved.AbsPath, baseRel, ""); err != nil {
		return GlobResult{}, err
	}

	// Sort by mtime descending, tie-break by normalized path ascending.
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].mtimeUnixNano != matches[j].mtimeUnixNano {
			return matches[i].mtimeUnixNano > matches[j].mtimeUnixNano
		}
		return matches[i].relPath < matches[j].relPath
	})

	total := len(matches)
	elided := 0
	if len(matches) > maxResults {
		elided = len(matches) - maxResults
		matches = matches[:maxResults]
	}

	paths := make([]string, len(matches))
	for i, m := range matches {
		paths[i] = m.relPath
	}

	out := FormatGroupedPaths(paths)
	if elided > 0 {
		if out != "" {
			out += "\n"
		}
		out += fmt.Sprintf("[...%d more matches omitted...]", elided)
	}
	if partial {
		if out != "" {
			out += "\n"
		}
		out += fmt.Sprintf("[Partial results: search timed out after %s; more matches may exist]", formatTimeoutLabel(timeout))
	}

	return GlobResult{
		Output:  out,
		RootAbs: resolved.Root,
		BaseAbs: resolved.AbsPath,
		Matches: paths,
		Total:   total,
		Partial: partial,
	}, nil
}

func formatTimeoutLabel(d time.Duration) string {
	if d%time.Second == 0 && d >= time.Second {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return d.String()
}
