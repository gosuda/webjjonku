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
func BuildFileDiff(
	absPath, relPath, oldTag, newTag string,
	beforeLines, afterLines []string,
	created, removed bool,
	moveAbsPath string,
	maxLines int,
) FileDiff {
	if maxLines <= 0 {
		maxLines = DefaultDiffMaxLines
	}

	fd := FileDiff{
		AbsPath:     absPath,
		MoveAbsPath: moveAbsPath,
		RelPath:     relPath,
		Created:     created,
		Removed:     removed,
		OldTag:      oldTag,
		NewTag:      newTag,
	}

	if removed {
		fd.Deleted = len(beforeLines)
		return fd
	}

	if created {
		fd.Added = len(afterLines)
		limit := min(maxLines, DefaultCreatedPreviewLines)
		if len(afterLines) == 0 {
			return fd
		}
		show := min(len(afterLines), limit)
		hunk := DiffHunk{
			StartLine: 1,
			Lines:     make([]DiffLine, 0, show),
		}
		for i := 0; i < show; i++ {
			hunk.Lines = append(hunk.Lines, DiffLine{
				Kind:    DiffInsert,
				NewLine: i + 1,
				Text:    afterLines[i],
			})
		}
		fd.Hunks = []DiffHunk{hunk}
		if len(afterLines) > show {
			fd.Truncated = len(afterLines) - show
		}
		return fd
	}

	ops := MyersDiff(beforeLines, afterLines)
	nOps := len(ops)
	if nOps == 0 {
		return fd
	}

	keep := make([]bool, nOps)
	for i, op := range ops {
		switch op.Kind {
		case DiffInsert:
			fd.Added++
		case DiffDelete:
			fd.Deleted++
		}
		if op.Kind == DiffEqual {
			continue
		}
		keep[i] = true
		ctx := 0
		for j := i - 1; j >= 0 && ctx < DefaultDiffContextLines; j-- {
			if ops[j].Kind == DiffEqual {
				keep[j] = true
				ctx++
			} else {
				break
			}
		}
		ctx = 0
		for j := i + 1; j < nOps && ctx < DefaultDiffContextLines; j++ {
			if ops[j].Kind == DiffEqual {
				keep[j] = true
				ctx++
			} else {
				break
			}
		}
	}

	if fd.Added == 0 && fd.Deleted == 0 {
		return fd
	}

	var allHunks []DiffHunk
	var cur *DiffHunk
	for i, op := range ops {
		if !keep[i] {
			if cur != nil {
				allHunks = append(allHunks, *cur)
				cur = nil
			}
			continue
		}
		if cur == nil {
			startLine := op.NewLine
			if startLine <= 0 {
				startLine = op.OldLine
			}
			cur = &DiffHunk{
				StartLine: startLine,
			}
		}
		cur.Lines = append(cur.Lines, DiffLine{
			Kind:    op.Kind,
			OldLine: op.OldLine,
			NewLine: op.NewLine,
			Text:    op.Text,
		})
	}
	if cur != nil {
		allHunks = append(allHunks, *cur)
	}

	// Populate enclosing syntax header per hunk and apply maxLines truncation budget.
	emitted := 0
	omitted := 0
	targetPath := absPath
	if moveAbsPath != "" {
		targetPath = moveAbsPath
	}

	for _, h := range allHunks {
		if emitted >= maxLines {
			omitted += len(h.Lines)
			continue
		}
		h.Context = hunkSyntaxContext(targetPath, beforeLines, afterLines, h)
		remaining := maxLines - emitted
		if len(h.Lines) > remaining {
			omitted += len(h.Lines) - remaining
			h.Lines = h.Lines[:remaining]
		}
		emitted += len(h.Lines)
		fd.Hunks = append(fd.Hunks, h)
	}
	fd.Truncated = omitted
	return fd
}

func hunkSyntaxContext(filename string, beforeLines, afterLines []string, h DiffHunk) string {
	// Prefer locating the first inserted/modified line in afterLines, falling back to deleted line in beforeLines.
	anchorNew := 0
	anchorOld := 0
	for _, ln := range h.Lines {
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
	} else if h.StartLine > 0 && len(afterLines) > 0 {
		frames = EnclosingConstructs(filename, afterLines, h.StartLine)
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
