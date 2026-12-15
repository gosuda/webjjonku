package hashline

import (
	"strings"
	"unicode/utf8"
)

const (
	// DefaultDiffMaxLines is the default maximum rendered diff lines per file in live terminal output.
	DefaultDiffMaxLines = 40
	// DefaultCreatedPreviewLines caps inline diff preview lines for newly created files.
	DefaultCreatedPreviewLines = 20
	// DefaultDiffContextLines is the number of unchanged lines retained before and after each change.
	DefaultDiffContextLines = 2
	maxDiffContextHeader    = 72
)

// FileChange captures one file mutation produced by EditStore.Apply for live diff rendering.
type FileChange struct {
	DisplayPath   string
	CanonicalPath string
	MoveDest      string
	MoveCanonical string
	Created       bool
	Removed       bool
	OldTag        string
	NewTag        string
	BeforeLines   []string
	AfterLines    []string
}

// DiffLine represents one line in a terminal diff hunk.
type DiffLine struct {
	Kind    DiffOpKind `json:"kind"`
	OldLine int        `json:"oldLine,omitempty"`
	NewLine int        `json:"newLine,omitempty"`
	Text    string     `json:"text"`
}

// DiffHunk groups contiguous diff lines with an optional enclosing syntax header.
type DiffHunk struct {
	StartLine int        `json:"startLine"`
	Context   string     `json:"context,omitempty"`
	Lines     []DiffLine `json:"lines"`
}

// FileDiff summarizes a single file change with Myers diff hunks and enclosing syntax context.
type FileDiff struct {
	AbsPath     string     `json:"absPath"`
	MoveAbsPath string     `json:"moveAbsPath,omitempty"`
	RelPath     string     `json:"relPath,omitempty"`
	Created     bool       `json:"created,omitempty"`
	Removed     bool       `json:"removed,omitempty"`
	OldTag      string     `json:"oldTag,omitempty"`
	NewTag      string     `json:"newTag,omitempty"`
	Added       int        `json:"added"`
	Deleted     int        `json:"deleted"`
	Hunks       []DiffHunk `json:"hunks,omitempty"`
	Truncated   int        `json:"truncated,omitempty"`
}

// SplitLines normalizes BOM and CRLF line endings and splits text into logical lines.
func SplitLines(raw string) []string {
	return parseTextFormat(raw).lines
}

// BuildFileDiff constructs a bounded FileDiff using MyersDiff and EnclosingConstructs.
func BuildFileDiff(change FileChange, maxLines int) FileDiff {
	if maxLines <= 0 {
		maxLines = DefaultDiffMaxLines
	}

	fd := FileDiff{
		AbsPath:     change.CanonicalPath,
		MoveAbsPath: change.MoveCanonical,
		RelPath:     change.DisplayPath,
		Created:     change.Created,
		Removed:     change.Removed,
		OldTag:      change.OldTag,
		NewTag:      change.NewTag,
	}

	if fd.Removed {
		fd.Deleted = len(change.BeforeLines)
		return fd
	}

	if fd.Created {
		fd.addCreated(change.AfterLines, maxLines)
		return fd
	}

	fd.addHunks(change.BeforeLines, change.AfterLines, maxLines)
	return fd
}

func (fd *FileDiff) addCreated(afterLines []string, maxLines int) {
	fd.Added = len(afterLines)
	show := min(fd.Added, maxLines, DefaultCreatedPreviewLines)
	if show == 0 {
		return
	}
	hunk := DiffHunk{
		StartLine: 1,
		Lines:     make([]DiffLine, show),
	}
	for i := range show {
		hunk.Lines[i] = DiffLine{
			Kind:    DiffInsert,
			NewLine: i + 1,
			Text:    afterLines[i],
		}
	}
	fd.Hunks = []DiffHunk{hunk}
	fd.Truncated = fd.Added - show
}

func (fd *FileDiff) addHunks(beforeLines, afterLines []string, maxLines int) {
	targetPath := fd.AbsPath
	if fd.MoveAbsPath != "" {
		targetPath = fd.MoveAbsPath
	}

	ops := MyersDiff(beforeLines, afterLines)
	remaining := maxLines
	for i := 0; i < len(ops); {
		if ops[i].Kind == DiffEqual {
			i++
			continue
		}

		span, next, added, deleted := hunkSpan(ops, i)
		i = next
		fd.Added += added
		fd.Deleted += deleted
		show := min(remaining, len(span))
		fd.Truncated += len(span) - show
		if show == 0 {
			continue
		}
		fd.Hunks = append(fd.Hunks, buildDiffHunk(span, show, hunkSyntaxContext(targetPath, beforeLines, afterLines, span)))
		remaining -= show
	}
}

func hunkSpan(ops []DiffOp, i int) (span []DiffOp, next, added, deleted int) {
	start := max(0, i-DefaultDiffContextLines)
	end := i
	for ; i < len(ops) && i-DefaultDiffContextLines <= end; i++ {
		switch ops[i].Kind {
		case DiffEqual:
			continue
		case DiffInsert:
			added++
		case DiffDelete:
			deleted++
		}
		end = min(len(ops), i+1+DefaultDiffContextLines)
	}
	return ops[start:end], i, added, deleted
}

func buildDiffHunk(span []DiffOp, show int, context string) DiffHunk {
	hunk := DiffHunk{
		StartLine: span[0].NewLine,
		Lines:     make([]DiffLine, show),
		Context:   context,
	}
	if hunk.StartLine <= 0 {
		hunk.StartLine = span[0].OldLine
	}
	for j, op := range span[:show] {
		hunk.Lines[j] = DiffLine(op)
	}
	return hunk
}

func hunkSyntaxContext(filename string, beforeLines, afterLines []string, span []DiffOp) string {
	anchorNew := 0
	anchorOld := 0
	for _, ln := range span {
		if ln.Kind == DiffInsert && ln.NewLine > 0 {
			anchorNew = ln.NewLine
			break
		}
		if ln.Kind == DiffDelete && anchorOld == 0 && ln.OldLine > 0 {
			anchorOld = ln.OldLine
		}
	}
	var frames []ConstructFrame
	if anchorNew > 0 && len(afterLines) > 0 {
		frames = EnclosingConstructs(filename, afterLines, anchorNew)
	} else if anchorOld > 0 && len(beforeLines) > 0 {
		frames = EnclosingConstructs(filename, beforeLines, anchorOld)
	}
	if len(frames) == 0 {
		return ""
	}
	opener := strings.TrimSpace(frames[len(frames)-1].Opener)
	if opener == "" {
		return ""
	}
	return truncateDiffHeader(opener, maxDiffContextHeader)
}

func truncateDiffHeader(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes-3 {
			return s[:i] + "..."
		}
		count++
	}
	return s
}
