package search

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/workspace"
)

// ListDirRequest specifies parameters for Engine.ListDirectory.
type ListDirRequest struct {
	Path       string `json:"path,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	ShowHidden bool   `json:"show_hidden,omitempty"`
}

// ListDirEntry captures structured metadata for one directory entry.
type ListDirEntry struct {
	Name  string
	IsDir bool
	Size  int64
}

// ListDirResult holds the formatted tab-separated listing and entry counts.
type ListDirResult struct {
	Output    string
	AbsPath   string
	Entries   []ListDirEntry
	Dirs      int
	Files     int
	Total     int
	Shown     int
	Truncated bool
}

// ListDirectory lists a directory in deterministic tab-separated format
// ("dir\t-\tname/" and "file\t<bytes>\tname"), respecting .gitignore while
// providing an escape hatch when req.Path explicitly targets an ignored
// directory. Entries are sliced to Limit BEFORE calling stat() on each entry to
// avoid stat storms in large directories.
func (e *Engine) ListDirectory(ctx context.Context, req ListDirRequest) (ListDirResult, error) {
	resolved, err := e.resolveDir(ctx, req.Path)
	if err != nil {
		return ListDirResult{}, err
	}

	limit := req.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}
	limit = min(limit, MaxListLimit)

	baseRel := cleanRelSlash(resolved.RelPath)
	matcher := newGitignoreMatcher(resolved.Root, explicitDefaultsInPattern(baseRel))

	rawEntries, err := os.ReadDir(resolved.AbsPath)
	if err != nil {
		return ListDirResult{}, fmt.Errorf("read directory %q: %w", resolved.RelPath, err)
	}

	filtered, err := filterListEntries(ctx, rawEntries, baseRel, matcher, req.ShowHidden)
	if err != nil {
		return ListDirResult{}, err
	}

	// Sort deterministically: directories first, then files, lexically ascending.
	sortDirEntries(filtered)

	total := len(filtered)
	truncated := len(filtered) > limit
	if truncated {
		filtered = filtered[:limit]
	}

	entries, dirCount, fileCount, output, err := renderListEntries(ctx, filtered, total, truncated)
	if err != nil {
		return ListDirResult{}, err
	}

	return ListDirResult{
		Output:    output,
		AbsPath:   resolved.AbsPath,
		Entries:   entries,
		Dirs:      dirCount,
		Files:     fileCount,
		Total:     total,
		Shown:     len(filtered),
		Truncated: truncated,
	}, nil
}

func (e *Engine) resolveDir(ctx context.Context, target string) (workspace.ResolvedPath, error) {
	if err := ctx.Err(); err != nil {
		return workspace.ResolvedPath{}, err
	}
	if e.workspace == nil {
		return workspace.ResolvedPath{}, ErrNoWorkspace
	}
	if strings.TrimSpace(target) == "" {
		target = "."
	}
	resolved, err := e.workspace.ResolvePathFor(chatctx.FromContext(ctx), target)
	if err != nil {
		return workspace.ResolvedPath{}, err
	}
	if !resolved.Exists {
		return workspace.ResolvedPath{}, fmt.Errorf("directory %q: %w", target, os.ErrNotExist)
	}
	info, err := os.Stat(resolved.AbsPath)
	if err != nil {
		return workspace.ResolvedPath{}, fmt.Errorf("stat %q: %w", resolved.RelPath, err)
	}
	if !info.IsDir() {
		return workspace.ResolvedPath{}, fmt.Errorf("%q: %w", resolved.RelPath, ErrNotDirectory)
	}
	return resolved, nil
}

func filterListEntries(ctx context.Context, rawEntries []os.DirEntry, baseRel string, matcher *gitignoreMatcher, showHidden bool) ([]os.DirEntry, error) {
	filtered := make([]os.DirEntry, 0, len(rawEntries))
	for _, entry := range rawEntries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := entry.Name()
		if !showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		if matcher.IsIgnoredUnderRoot(childRelSlash(baseRel, name), baseRel, entry.IsDir()) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered, nil
}

func renderListEntries(ctx context.Context, filtered []os.DirEntry, total int, truncated bool) ([]ListDirEntry, int, int, string, error) {
	// Only call entry.Info() (stat) AFTER slicing to limit.
	var b strings.Builder
	entries := make([]ListDirEntry, 0, len(filtered))
	dirCount := 0
	fileCount := 0
	for i, entry := range filtered {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, "", err
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		item, line := formatListEntry(entry)
		entries = append(entries, item)
		if item.IsDir {
			dirCount++
		} else {
			fileCount++
		}
		b.WriteString(line)
	}

	if truncated {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "[...%d more entries omitted; pass higher limit to inspect...]", total-len(filtered))
	}

	return entries, dirCount, fileCount, b.String(), nil
}

func formatListEntry(entry os.DirEntry) (ListDirEntry, string) {
	name := entry.Name()
	if entry.IsDir() {
		return ListDirEntry{Name: name, IsDir: true}, "dir\t-\t" + name + "/"
	}
	sizeStr := "-"
	var sizeBytes int64 = -1
	if fi, serr := entry.Info(); serr == nil {
		if fi.IsDir() {
			return ListDirEntry{Name: name, IsDir: true}, "dir\t-\t" + name + "/"
		}
		sizeBytes = fi.Size()
		sizeStr = fmt.Sprintf("%d", sizeBytes)
	}
	return ListDirEntry{Name: name, Size: sizeBytes}, "file\t" + sizeStr + "\t" + name
}

func sortDirEntries(entries []os.DirEntry) {
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		if a.IsDir() != b.IsDir() {
			if a.IsDir() {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name(), b.Name())
	})
}

// TreeRequest specifies parameters for Engine.Tree.
type TreeRequest struct {
	Path     string `json:"path,omitempty"`
	Depth    int    `json:"depth,omitempty"`
	MaxNodes int    `json:"max_nodes,omitempty"`
}

// TreeResult holds the rendered ASCII directory tree and node counts.
type TreeResult struct {
	Output    string
	AbsPath   string
	Depth     int
	Nodes     int
	Truncated bool
}

// Tree renders an ASCII directory tree respecting .gitignore and default
// ignores while enforcing a shared global node budget across all subtrees.
func (e *Engine) Tree(ctx context.Context, req TreeRequest) (TreeResult, error) {
	resolved, err := e.resolveDir(ctx, req.Path)
	if err != nil {
		return TreeResult{}, err
	}

	maxDepth := req.Depth
	if maxDepth <= 0 {
		maxDepth = DefaultTreeDepth
	}
	maxDepth = min(maxDepth, MaxTreeDepth)

	maxNodes := req.MaxNodes
	if maxNodes <= 0 {
		maxNodes = DefaultTreeMaxNodes
	}
	maxNodes = min(maxNodes, MaxTreeNodes)

	baseRel := cleanRelSlash(resolved.RelPath)
	matcher := newGitignoreMatcher(resolved.Root, explicitDefaultsInPattern(baseRel))

	rootLabel := "./"
	if baseRel != "" {
		rootLabel = baseRel + "/"
	}

	renderer := &treeRenderer{
		ctx:      ctx,
		matcher:  matcher,
		baseRel:  baseRel,
		maxDepth: maxDepth,
		maxNodes: maxNodes,
	}
	renderer.builder.WriteString(rootLabel)
	if err := renderer.renderDir(resolved.AbsPath, baseRel, "", 1); err != nil {
		return TreeResult{}, err
	}
	if renderer.truncated {
		fmt.Fprintf(&renderer.builder, "\n[Tree truncated at %d nodes]", maxNodes)
	}

	return TreeResult{
		Output:    renderer.builder.String(),
		AbsPath:   resolved.AbsPath,
		Depth:     maxDepth,
		Nodes:     renderer.nodesUsed,
		Truncated: renderer.truncated,
	}, nil
}

type treeRenderer struct {
	ctx       context.Context
	matcher   *gitignoreMatcher
	baseRel   string
	maxDepth  int
	maxNodes  int
	builder   strings.Builder
	nodesUsed int
	truncated bool
}

func (r *treeRenderer) renderDir(dirAbs, relFromRoot, prefix string, depth int) error {
	if depth > r.maxDepth {
		return nil
	}
	if err := r.ctx.Err(); err != nil {
		return err
	}

	filtered := r.visibleEntries(dirAbs, relFromRoot)
	for idx, entry := range filtered {
		if r.nodesUsed >= r.maxNodes {
			r.truncated = true
			return nil
		}
		r.nodesUsed++

		connector, childPrefix, display := treeEntryText(entry, prefix, idx == len(filtered)-1)
		r.builder.WriteByte('\n')
		r.builder.WriteString(prefix)
		r.builder.WriteString(connector)
		r.builder.WriteString(display)

		if entry.IsDir() && depth < r.maxDepth {
			childRoot := childRelSlash(relFromRoot, entry.Name())
			if err := r.renderDir(filepath.Join(dirAbs, entry.Name()), childRoot, childPrefix, depth+1); err != nil {
				return err
			}
			if r.truncated {
				return nil
			}
		}
	}
	return nil
}

func (r *treeRenderer) visibleEntries(dirAbs, relFromRoot string) []os.DirEntry {
	rawEntries := listReadableDirEntries(dirAbs)
	filtered := make([]os.DirEntry, 0, len(rawEntries))
	for _, entry := range rawEntries {
		if r.matcher.IsIgnoredUnderRoot(childRelSlash(relFromRoot, entry.Name()), r.baseRel, entry.IsDir()) {
			continue
		}
		filtered = append(filtered, entry)
	}
	sortDirEntries(filtered)
	return filtered
}

func treeEntryText(entry os.DirEntry, prefix string, isLast bool) (string, string, string) {
	connector := "|-- "
	childPrefix := prefix + "|   "
	if isLast {
		connector = "`-- "
		childPrefix = prefix + "    "
	}
	display := entry.Name()
	if entry.IsDir() {
		display += "/"
	}
	return connector, childPrefix, display
}
