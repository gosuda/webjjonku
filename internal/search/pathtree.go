package search

import (
	"fmt"
	"path"
	"strings"
)

// PathEntry associates a normalized path with a caller-defined payload value.
type PathEntry[T any] struct {
	Path  string
	Value T
}

// PathTreeFile is a leaf entry inside a PathTreeNode.
type PathTreeFile[T any] struct {
	Name     string
	FullPath string
	Value    T
}

// PathTreeNode is a prefix-trie directory node preserving first-seen insertion order.
type PathTreeNode[T any] struct {
	Name         string
	Files        []PathTreeFile[T]
	Subdirs      []*PathTreeNode[T]
	subdirByName map[string]*PathTreeNode[T]
}

func newPathTreeNode[T any](name string) *PathTreeNode[T] {
	return &PathTreeNode[T]{
		Name:         name,
		subdirByName: make(map[string]*PathTreeNode[T]),
	}
}

// BuildPathTree constructs a prefix trie from entries while preserving
// first-seen order for both direct files and subdirectories. URL-like paths
// (containing "://") remain at the tree root.
func BuildPathTree[T any](entries []PathEntry[T]) *PathTreeNode[T] {
	root := newPathTreeNode[T]("")
	for _, entry := range entries {
		norm := normalizeTreePath(entry.Path)
		if norm == "" {
			continue
		}
		if isURLLikePath(norm) {
			root.Files = append(root.Files, PathTreeFile[T]{
				Name:     norm,
				FullPath: norm,
				Value:    entry.Value,
			})
			continue
		}

		parts := strings.Split(norm, "/")
		cur := root
		for i := 0; i < len(parts)-1; i++ {
			seg := parts[i]
			child, ok := cur.subdirByName[seg]
			if !ok {
				child = newPathTreeNode[T](seg)
				cur.subdirByName[seg] = child
				cur.Subdirs = append(cur.Subdirs, child)
			}
			cur = child
		}
		cur.Files = append(cur.Files, PathTreeFile[T]{
			Name:     parts[len(parts)-1],
			FullPath: norm,
			Value:    entry.Value,
		})
	}
	return root
}

// WalkPathTree traverses root in depth-first order, emitting a node's direct
// Files before its Subdirs and collapsing single-child directory chains
// (len(node.Files) == 0 && len(node.Subdirs) == 1) into a single header such as
// "# a/b/c/" at depth+1.
//
// onDir receives headerDepth (>= 1, the number of '#' markers) and chainName
// (without trailing '/'). onFile receives the enclosing directory's headerDepth
// (0 for root-level files) and the leaf file.
func WalkPathTree[T any](
	root *PathTreeNode[T],
	onDir func(headerDepth int, chainName string),
	onFile func(enclosingDepth int, file PathTreeFile[T]),
) {
	if root == nil {
		return
	}
	walkPathTreeDepth(root, 0, onDir, onFile)
}

func walkPathTreeDepth[T any](
	node *PathTreeNode[T],
	depth int,
	onDir func(headerDepth int, chainName string),
	onFile func(enclosingDepth int, file PathTreeFile[T]),
) {
	for _, f := range node.Files {
		if onFile != nil {
			onFile(depth, f)
		}
	}
	for _, sub := range node.Subdirs {
		var builder strings.Builder
		builder.WriteString(sub.Name)
		cur := sub
		for len(cur.Files) == 0 && len(cur.Subdirs) == 1 {
			cur = cur.Subdirs[0]
			builder.WriteString("/")
			builder.WriteString(cur.Name)
		}
		chainName := builder.String()
		headerDepth := depth + 1
		if onDir != nil {
			onDir(headerDepth, chainName)
		}
		walkPathTreeDepth(cur, headerDepth, onDir, onFile)
	}
}

// LabeledPath pairs a path with an optional parenthetical label (for example, "RW").
type LabeledPath struct {
	Path  string
	Label string
}

// FormatGroupedPaths formats paths into a prefix-folded directory tree with
// bare filenames under collapsed "# dir/" headers.
func FormatGroupedPaths(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	entries := make([]PathEntry[string], 0, len(paths))
	for _, p := range paths {
		entries = append(entries, PathEntry[string]{Path: p})
	}
	return formatPathTreeLabels(BuildPathTree(entries))
}

// FormatLabeledPaths formats labeled paths into a prefix-folded directory tree,
// emitting "file.go (LABEL)" when Label is non-empty or bare "file.go" otherwise.
func FormatLabeledPaths(items []LabeledPath) string {
	if len(items) == 0 {
		return ""
	}
	entries := make([]PathEntry[string], 0, len(items))
	for _, item := range items {
		entries = append(entries, PathEntry[string]{Path: item.Path, Value: item.Label})
	}
	return formatPathTreeLabels(BuildPathTree(entries))
}

func formatPathTreeLabels(root *PathTreeNode[string]) string {
	var lines []string
	WalkPathTree(root,
		func(headerDepth int, chainName string) {
			lines = append(lines, fmt.Sprintf("%s %s/", strings.Repeat("#", headerDepth), chainName))
		},
		func(_ int, file PathTreeFile[string]) {
			if file.Value != "" {
				lines = append(lines, fmt.Sprintf("%s (%s)", file.Name, file.Value))
			} else {
				lines = append(lines, file.Name)
			}
		},
	)
	return strings.Join(lines, "\n")
}

func normalizeTreePath(p string) string {
	s := strings.TrimSpace(p)
	if s == "" {
		return ""
	}
	if isURLLikePath(s) {
		return s
	}
	s = strings.ReplaceAll(s, "\\", "/")
	cleaned := path.Clean(s)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func isURLLikePath(p string) bool {
	return strings.Contains(p, "://")
}
