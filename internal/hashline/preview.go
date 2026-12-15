package hashline

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

func (st *stagedSection) annotatedPreview(preview string) string {
	var extra strings.Builder
	for _, group := range [][]string{st.replacedSummaries, st.droppedSummaries, st.warnings} {
		for _, item := range group {
			extra.WriteByte('\n')
			extra.WriteString(item)
		}
	}
	if extra.Len() == 0 {
		return preview
	}
	return insertAfterPreviewHeader(preview, st.moveDisplay != "", extra.String())
}

const (
	maxReplacedSummaryLines = 12
	maxDroppedSummaryLines  = 6
	maxBoundarySnippetRunes = 60
)

func buildReplacedBoundarySummaries(beforeLines []string, ops []resolvedOp) []string {
	var out []string
	omitted := 0
	for _, r := range ops {
		if !r.hasRange || r.start < 1 || r.end > len(beforeLines) || r.end < r.start {
			continue
		}
		if len(out) >= maxReplacedSummaryLines {
			omitted++
			continue
		}
		first := compactBoundarySnippet(beforeLines[r.start-1])
		if r.start == r.end {
			out = append(out, fmt.Sprintf("- replaced %d: %q", r.start, first))
			continue
		}
		last := compactBoundarySnippet(beforeLines[r.end-1])
		out = append(out, fmt.Sprintf("- replaced %d..%d (%d: %q .. %d: %q)", r.start, r.end, r.start, first, r.end, last))
	}
	if omitted > 0 {
		out = append(out, fmt.Sprintf("- (... +%d more replaced ranges)", omitted))
	}
	return out
}

// buildUnmatchedDeletedSummaries surfaces non-trivial lines inside PUT replacements
// that disappeared completely (no close match in the replacement body), prioritizing
// inclusive boundary lines so silent semantic deletions (such as dropping a single
// statement inside an if-block without breaking syntax) are immediately visible.
func buildUnmatchedDeletedSummaries(beforeLines []string, ops []resolvedOp) []string {
	type droppedItem struct {
		line       int
		text       string
		isBoundary bool
	}
	var boundaryDrops []droppedItem
	var interiorDrops []droppedItem

	for _, r := range ops {
		if !r.hasRange || r.start < 1 || r.end > len(beforeLines) || r.end < r.start {
			continue
		}
		if r.op.Kind != OpPutRange && r.op.Kind != OpPutBlock {
			continue
		}
		if len(r.op.Lines) == 0 {
			continue // Explicit empty-body delete: already reported by replaced summary.
		}
		trimmedNew := make([]string, len(r.op.Lines))
		for i, nl := range r.op.Lines {
			trimmedNew[i] = strings.TrimSpace(nl)
		}
		for ln := r.start; ln <= r.end; ln++ {
			oldTrim := strings.TrimSpace(beforeLines[ln-1])
			if isTrivialDelimiterLine(oldTrim) {
				continue
			}
			if lineMatchedInReplacement(oldTrim, trimmedNew) {
				continue
			}
			item := droppedItem{
				line:       ln,
				text:       compactBoundarySnippet(oldTrim),
				isBoundary: ln == r.start || ln == r.end,
			}
			if item.isBoundary {
				boundaryDrops = append(boundaryDrops, item)
			} else {
				interiorDrops = append(interiorDrops, item)
			}
		}
	}

	all := append(boundaryDrops, interiorDrops...)
	if len(all) == 0 {
		return nil
	}
	limit := min(len(all), maxDroppedSummaryLines)
	out := make([]string, 0, limit+1)
	for _, d := range all[:limit] {
		if d.isBoundary {
			out = append(out, fmt.Sprintf("- dropped %d (boundary): %q", d.line, d.text))
		} else {
			out = append(out, fmt.Sprintf("- dropped %d: %q", d.line, d.text))
		}
	}
	if len(all) > limit {
		out = append(out, fmt.Sprintf("- (... +%d more dropped lines)", len(all)-limit))
	}
	return out
}

func isTrivialDelimiterLine(trimmed string) bool {
	switch trimmed {
	case "", "{", "}", "(", ")", "[", "]", "},", "),", "],", "};", ");", "];":
		return true
	}
	return false
}

func lineMatchedInReplacement(oldTrim string, newTrimmed []string) bool {
	for _, n := range newTrimmed {
		if n == "" {
			continue
		}
		if n == oldTrim {
			return true
		}
		if len(oldTrim) >= 8 && strings.Contains(n, oldTrim) {
			return true
		}
		if len(n) >= 8 && strings.Contains(oldTrim, n) {
			return true
		}
		if tokenJaccard(oldTrim, n) >= 0.50 {
			return true
		}
	}
	return false
}

func compactBoundarySnippet(line string) string {
	s := strings.TrimSpace(line)
	if utf8.RuneCountInString(s) <= maxBoundarySnippetRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxBoundarySnippetRunes-3 {
			return s[:i] + "..."
		}
		count++
	}
	return s
}

func checkBoundaryWarnings(canonical, beforeNorm string, beforeLines []string, afterRaw string, ops []resolvedOp) []string {
	afterNorm := parseTextFormat(afterRaw).normalized
	wasClean := ParsesCleanly(canonical, beforeNorm)
	isClean := ParsesCleanly(canonical, afterNorm)

	var warns []string
	var suspectBoundary string
	var blockHint string
	for _, r := range ops {
		if !r.hasRange || r.start < 1 || r.end > len(beforeLines) || r.end < r.start {
			continue
		}
		if r.op.Kind != OpPutRange && r.op.Kind != OpPutBlock {
			continue
		}
		if blockHint == "" && r.op.Kind == OpPutRange {
			if bs, be, _, ok := SuggestEnclosingBlock(canonical, beforeLines, r.start); ok {
				blockHint = fmt.Sprintf("; prefer PUT %d*: for block lines %d..%d", bs, bs, be)
			}
		}
		endLine := strings.TrimSpace(beforeLines[r.end-1])
		if !looksLikeStructuralBoundary(endLine) {
			continue
		}
		oldPar, oldBrace, oldBrack := delimiterBalanceLines(beforeLines[r.start-1 : r.end])
		newPar, newBrace, newBrack := delimiterBalanceLines(r.op.Lines)
		if oldPar != newPar || oldBrace != newBrace || oldBrack != newBrack {
			if suspectBoundary == "" {
				suspectBoundary = fmt.Sprintf("inclusive end line %d (%q)", r.end, compactBoundarySnippet(endLine))
			}
		}
	}

	if wasClean && !isClean {
		syntaxSuffix := ""
		if ok, detail := ParseSyntaxError(canonical, afterNorm); !ok && detail != "" {
			syntaxSuffix = " (" + detail + ")"
		}
		if suspectBoundary != "" {
			warns = append(warns, fmt.Sprintf("[BOUNDARY WARNING: edit broke syntax/delimiter balance%s; check %s%s]", syntaxSuffix, suspectBoundary, blockHint))
		} else {
			warns = append(warns, fmt.Sprintf("[BOUNDARY WARNING: edit broke syntax cleanliness%s; verify inclusive end lines%s]", syntaxSuffix, blockHint))
		}
	} else if !wasClean && suspectBoundary != "" {
		warns = append(warns, fmt.Sprintf("[BOUNDARY WARNING: delimiter balance changed around %s; verify inclusive end line%s]", suspectBoundary, blockHint))
	}
	return warns
}

func looksLikeStructuralBoundary(trimmed string) bool {
	if trimmed == "" {
		return false
	}
	switch trimmed {
	case ")", "}", "]", "),", "},", "],", ");", "};", "];":
		return true
	}
	last := trimmed[len(trimmed)-1]
	return last == '{' || last == '}' || last == ')' || last == '(' || last == '[' || last == ']'
}

func delimiterBalanceLines(lines []string) (paren, brace, bracket int) {
	for _, line := range lines {
		inSingle := false
		inDouble := false
		inBacktick := false
		escaped := false
		for i := 0; i < len(line); i++ {
			c := line[i]
			if inDouble {
				if escaped {
					escaped = false
				} else if c == '\\' {
					escaped = true
				} else if c == '"' {
					inDouble = false
				}
				continue
			}
			if inSingle {
				if escaped {
					escaped = false
				} else if c == '\\' {
					escaped = true
				} else if c == '\'' {
					inSingle = false
				}
				continue
			}
			if inBacktick {
				if c == '`' {
					inBacktick = false
				}
				continue
			}
			if c == '/' && i+1 < len(line) && line[i+1] == '/' {
				break
			}
			switch c {
			case '"':
				inDouble = true
			case '\'':
				inSingle = true
			case '`':
				inBacktick = true
			case '(':
				paren++
			case ')':
				paren--
			case '{':
				brace++
			case '}':
				brace--
			case '[':
				bracket++
			case ']':
				bracket--
			}
		}
	}
	return paren, brace, bracket
}

func insertAfterPreviewHeader(preview string, hasMoveLine bool, extra string) string {
	if extra == "" {
		return preview
	}
	linesToSkip := 1
	if hasMoveLine {
		linesToSkip = 2
	}
	pos := 0
	for i := 0; i < linesToSkip; i++ {
		nl := strings.IndexByte(preview[pos:], '\n')
		if nl < 0 {
			return preview + extra
		}
		pos += nl + 1
	}
	// Insert right before the trailing newline of the header line(s).
	return preview[:pos-1] + extra + preview[pos-1:]
}

func buildMismatchError(st *stagedSection, sec Section, reason string) (*TagMismatchError, []int) {
	currentLines := st.beforeLines
	anchorSet := make(map[int]struct{})
	for _, op := range sec.Ops {
		if !opUsesLineAnchor(op) {
			continue
		}
		if len(currentLines) == 0 {
			continue
		}
		sLn := min(max(op.Start, 1), len(currentLines))
		eLn := min(max(op.End, 1), len(currentLines))
		if op.Kind == OpPutRange || op.Kind == OpCutRange || op.Kind == OpPasteRange {
			anchorSet[sLn] = struct{}{}
			anchorSet[eLn] = struct{}{}
		} else {
			anchorSet[sLn] = struct{}{}
		}
	}
	if len(anchorSet) == 0 && len(currentLines) > 0 {
		anchorSet[1] = struct{}{}
	}

	// Build +/- MismatchContextLines windows around each anchor.
	displaySet := make(map[int]struct{})
	for a := range anchorSet {
		lo := max(1, a-MismatchContextLines)
		hi := min(len(currentLines), a+MismatchContextLines)
		for ln := lo; ln <= hi; ln++ {
			displaySet[ln] = struct{}{}
		}
	}

	displayLines := make([]int, 0, len(displaySet))
	for ln := range displaySet {
		displayLines = append(displayLines, ln)
	}
	sort.Ints(displayLines)

	var b strings.Builder
	fmt.Fprintf(&b, "[%s#%s]", st.displayPath, st.oldTag)
	for i, ln := range displayLines {
		b.WriteByte('\n')
		if i > 0 && ln > displayLines[i-1]+1 {
			b.WriteString("...\n")
		}
		prefix := " "
		if _, isAnchor := anchorSet[ln]; isAnchor {
			prefix = "*"
		}
		fmt.Fprintf(&b, "%s%d:%s", prefix, ln, currentLines[ln-1])
	}

	return &TagMismatchError{
		Path:      st.displayPath,
		Expected:  sec.Tag,
		Actual:    st.oldTag,
		Reason:    reason,
		ReplyBody: b.String(),
	}, displayLines
}

// BuildCompactDiffPreview formats the compact post-edit reply:
// [PATH#NEWTAG], optional "Moved to <dest>", and changed regions showing
// NEWLINE:TEXT with +/-20 added-run context (collapsing runs > 41 lines with
// "..." in the middle) and omitting removed '-' lines.
func BuildCompactDiffPreview(displayPath, newTag, moveDest string, beforeLines, afterLines []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s#%s]", displayPath, newTag)
	if moveDest != "" {
		fmt.Fprintf(&b, "\nMoved to %s", moveDest)
	}

	ops := MyersDiff(beforeLines, afterLines)

	// Mark changed positions and a small +/-2 context around deletions/insertions,
	// while collapsing long pure-insert runs > 2*ResponseAddedRunContextLines + 1.
	type emitRow struct {
		lineNum  int // 0 means ellipsis "..."
		text     string
		ellipsis bool
	}

	// Identify which op indices are edits, and track runs of inserts.
	const hunkContext = 2
	nOps := len(ops)
	keepOp := make([]bool, nOps)

	for i, op := range ops {
		if op.Kind != DiffEqual {
			keepOp[i] = true
			// Include up to hunkContext preceding equal lines.
			ctx := 0
			for j := i - 1; j >= 0 && ctx < hunkContext; j-- {
				if ops[j].Kind == DiffEqual {
					keepOp[j] = true
					ctx++
				} else if ops[j].Kind == DiffInsert {
					break
				}
			}
			// Include up to hunkContext following equal lines.
			ctx = 0
			for j := i + 1; j < nOps && ctx < hunkContext; j++ {
				if ops[j].Kind == DiffEqual {
					keepOp[j] = true
					ctx++
				} else if ops[j].Kind == DiffInsert {
					break
				}
			}
		}
	}

	maxUncollapsedRun := 2*ResponseAddedRunContextLines + 1
	var rows []emitRow
	lastEmittedLine := 0

	emitLine := func(lineNum int, text string) {
		if lastEmittedLine > 0 && lineNum > lastEmittedLine+1 {
			if len(rows) == 0 || !rows[len(rows)-1].ellipsis {
				rows = append(rows, emitRow{ellipsis: true})
			}
		}
		rows = append(rows, emitRow{lineNum: lineNum, text: text})
		lastEmittedLine = lineNum
	}

	for i := 0; i < nOps; {
		op := ops[i]
		if op.Kind == DiffDelete {
			// Omit '-' removed lines in compact preview.
			i++
			continue
		}
		if op.Kind == DiffInsert {
			j := i
			for j < nOps && ops[j].Kind == DiffInsert {
				j++
			}
			runLen := j - i
			if runLen > maxUncollapsedRun {
				for k := i; k < i+ResponseAddedRunContextLines; k++ {
					emitLine(ops[k].NewLine, ops[k].Text)
				}
				rows = append(rows, emitRow{ellipsis: true})
				lastEmittedLine = ops[j-ResponseAddedRunContextLines].NewLine - 1
				for k := j - ResponseAddedRunContextLines; k < j; k++ {
					emitLine(ops[k].NewLine, ops[k].Text)
				}
			} else {
				for k := i; k < j; k++ {
					emitLine(ops[k].NewLine, ops[k].Text)
				}
			}
			i = j
			continue
		}
		// DiffEqual
		if keepOp[i] {
			emitLine(op.NewLine, op.Text)
		}
		i++
	}

	for _, r := range rows {
		b.WriteByte('\n')
		if r.ellipsis {
			b.WriteString("...")
		} else {
			fmt.Fprintf(&b, "%d:%s", r.lineNum, r.text)
		}
	}
	return b.String()
}
