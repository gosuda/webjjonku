package search

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gosuda.org/webjjonku/internal/chatctx"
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
	if err := ctx.Err(); err != nil {
		return ListDirResult{}, err
	}
	if e.workspace == nil {
		return ListDirResult{}, ErrNoWorkspace
	}

	target := req.Path
	if strings.TrimSpace(target) == "" {
		target = "."
	}
	resolved, err := e.workspace.ResolvePathFor(chatctx.FromContext(ctx), target)
	if err != nil {
		return ListDirResult{}, err
	}
	if !resolved.Exists {
		return ListDirResult{}, fmt.Errorf("directory %q: %w", target, os.ErrNotExist)
	}
	info, err := os.Stat(resolved.AbsPath)
	if err != nil {
		return ListDirResult{}, fmt.Errorf("stat %q: %w", resolved.RelPath, err)
	}
	if !info.IsDir() {
		return ListDirResult{}, fmt.Errorf("%q: %w", resolved.RelPath, ErrNotDirectory)
	}

	limit := req.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}

	baseRel := cleanRelSlash(resolved.RelPath)
	allowDefaults := explicitDefaultsInPattern(baseRel)
	matcher := newGitignoreMatcher(resolved.Root, allowDefaults)

	rawEntries, err := os.ReadDir(resolved.AbsPath)
	if err != nil {
		return ListDirResult{}, fmt.Errorf("read directory %q: %w", resolved.RelPath, err)
	}

	filtered := make([]os.DirEntry, 0, len(rawEntries))
	for _, entry := range rawEntries {
		if err := ctx.Err(); err != nil {
			return ListDirResult{}, err
		}
		name := entry.Name()
		if !req.ShowHidden && strings.HasPrefix(name, ".") {
			continue
		}
		isDir := entry.IsDir()

		childRel := name
		if baseRel != "" {
			childRel = baseRel + "/" + name
		}
		if matcher.IsIgnoredUnderRoot(childRel, baseRel, isDir) {
			continue
		}

		filtered = append(filtered, entry)
	}

	// Sort deterministically: directories first, then files, lexically ascending.
	sort.Slice(filtered, func(i, j int) bool {
		di := filtered[i].IsDir()
		dj := filtered[j].IsDir()
		if di != dj {
			return di
		}
		return filtered[i].Name() < filtered[j].Name()
	})

	total := len(filtered)
	truncated := false
	if len(filtered) > limit {
		filtered = filtered[:limit]
		truncated = true
	}

	// Only call entry.Info() (stat) AFTER slicing to limit.
	var b strings.Builder
	entries := make([]ListDirEntry, 0, len(filtered))
	dirCount := 0
	fileCount := 0
	for i, entry := range filtered {
		if err := ctx.Err(); err != nil {
			return ListDirResult{}, err
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		name := entry.Name()
		if entry.IsDir() {
			dirCount++
			entries = append(entries, ListDirEntry{Name: name, IsDir: true})
			fmt.Fprintf(&b, "dir\t-\t%s/", name)
			continue
		}
		sizeStr := "-"
		var sizeBytes int64 = -1
		if fi, serr := entry.Info(); serr == nil {
			if fi.IsDir() {
				dirCount++
				entries = append(entries, ListDirEntry{Name: name, IsDir: true})
				fmt.Fprintf(&b, "dir\t-\t%s/", name)
				continue
			}
			sizeBytes = fi.Size()
			sizeStr = fmt.Sprintf("%d", sizeBytes)
		}
		fileCount++
		entries = append(entries, ListDirEntry{Name: name, IsDir: false, Size: sizeBytes})
		fmt.Fprintf(&b, "file\t%s\t%s", sizeStr, name)
	}

	if truncated {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "[...%d more entries omitted; pass higher limit to inspect...]", total-len(filtered))
	}

	return ListDirResult{
		Output:    b.String(),
		AbsPath:   resolved.AbsPath,
		Entries:   entries,
		Dirs:      dirCount,
		Files:     fileCount,
		Total:     total,
		Shown:     len(filtered),
		Truncated: truncated,
	}, nil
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
	if err := ctx.Err(); err != nil {
		return TreeResult{}, err
	}
	if e.workspace == nil {
		return TreeResult{}, ErrNoWorkspace
	}

	target := req.Path
	if strings.TrimSpace(target) == "" {
		target = "."
	}
	resolved, err := e.workspace.ResolvePathFor(chatctx.FromContext(ctx), target)
	if err != nil {
		return TreeResult{}, err
	}
	if !resolved.Exists {
		return TreeResult{}, fmt.Errorf("directory %q: %w", target, os.ErrNotExist)
	}
	info, err := os.Stat(resolved.AbsPath)
	if err != nil {
		return TreeResult{}, fmt.Errorf("stat %q: %w", resolved.RelPath, err)
	}
	if !info.IsDir() {
		return TreeResult{}, fmt.Errorf("%q: %w", resolved.RelPath, ErrNotDirectory)
	}

	maxDepth := req.Depth
	if maxDepth <= 0 {
		maxDepth = DefaultTreeDepth
	}
	if maxDepth > MaxTreeDepth {
		maxDepth = MaxTreeDepth
	}

	maxNodes := req.MaxNodes
	if maxNodes <= 0 {
		maxNodes = DefaultTreeMaxNodes
	}
	if maxNodes > MaxTreeNodes {
		maxNodes = MaxTreeNodes
	}

	baseRel := cleanRelSlash(resolved.RelPath)
	allowDefaults := explicitDefaultsInPattern(baseRel)
	matcher := newGitignoreMatcher(resolved.Root, allowDefaults)

	rootLabel := "./"
	if baseRel != "" {
		rootLabel = baseRel + "/"
	}

	var b strings.Builder
	b.WriteString(rootLabel)
	nodesUsed := 0
	truncated := false

	var renderDir func(dirAbs, relFromRoot, prefix string, depth int) error
	renderDir = func(dirAbs, relFromRoot, prefix string, depth int) error {
		if depth > maxDepth {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		rawEntries, err := os.ReadDir(dirAbs)
		if err != nil {
			return nil
		}

		filtered := make([]os.DirEntry, 0, len(rawEntries))
		for _, entry := range rawEntries {
			name := entry.Name()
			isDir := entry.IsDir()
			childRoot := name
			if relFromRoot != "" {
				childRoot = relFromRoot + "/" + name
			}
			if matcher.IsIgnoredUnderRoot(childRoot, baseRel, isDir) {
				continue
			}
			filtered = append(filtered, entry)
		}

		sort.Slice(filtered, func(i, j int) bool {
			di := filtered[i].IsDir()
			dj := filtered[j].IsDir()
			if di != dj {
				return di
			}
			return filtered[i].Name() < filtered[j].Name()
		})

		for idx, entry := range filtered {
			if nodesUsed >= maxNodes {
				truncated = true
				return nil
			}
			nodesUsed++

			isLast := idx == len(filtered)-1
			connector := "|-- "
			childPrefix := prefix + "|   "
			if isLast {
				connector = "`-- "
				childPrefix = prefix + "    "
			}

			name := entry.Name()
			isDir := entry.IsDir()
			display := name
			if isDir {
				display += "/"
			}
			b.WriteByte('\n')
			b.WriteString(prefix)
			b.WriteString(connector)
			b.WriteString(display)

			if isDir && depth < maxDepth {
				childRoot := name
				if relFromRoot != "" {
					childRoot = relFromRoot + "/" + name
				}
				if err := renderDir(filepath.Join(dirAbs, name), childRoot, childPrefix, depth+1); err != nil {
					return err
				}
				if truncated {
					return nil
				}
			}
		}
		return nil
	}

	if err := renderDir(resolved.AbsPath, baseRel, "", 1); err != nil {
		return TreeResult{}, err
	}

	if truncated {
		fmt.Fprintf(&b, "\n[Tree truncated at %d nodes]", maxNodes)
	}

	return TreeResult{
		Output:    b.String(),
		AbsPath:   resolved.AbsPath,
		Depth:     maxDepth,
		Nodes:     nodesUsed,
		Truncated: truncated,
	}, nil
}
