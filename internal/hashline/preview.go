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

type droppedLine struct {
	line       int
	text       string
	isBoundary bool
}

// buildUnmatchedDeletedSummaries surfaces non-trivial lines inside PUT replacements
// that disappeared completely (no close match in the replacement body), prioritizing
// inclusive boundary lines so silent semantic deletions (such as dropping a single
// statement inside an if-block without breaking syntax) are immediately visible.
func buildUnmatchedDeletedSummaries(beforeLines []string, ops []resolvedOp) []string {
	boundary, interior, total := collectDroppedLines(beforeLines, ops)
	return formatDroppedSummaries(boundary, interior, total)
}

func collectDroppedLines(beforeLines []string, ops []resolvedOp) (boundary, interior []droppedLine, total int) {
	for _, r := range ops {
		if !validRange(r, len(beforeLines)) || !isPutRangeOp(r) || len(r.op.Lines) == 0 {
			continue
		}
		for _, item := range rangeDroppedLines(beforeLines, r) {
			total++
			boundary, interior = appendDropped(boundary, interior, item)
		}
	}
	return boundary, interior, total
}

func appendDropped(boundary, interior []droppedLine, item droppedLine) ([]droppedLine, []droppedLine) {
	if item.isBoundary {
		if len(boundary) < maxDroppedSummaryLines {
			boundary = append(boundary, item)
		}
		return boundary, interior
	}
	if len(interior) < maxDroppedSummaryLines {
		interior = append(interior, item)
	}
	return boundary, interior
}

func rangeDroppedLines(beforeLines []string, r resolvedOp) []droppedLine {
	trimmedNew := trimSpaceLines(r.op.Lines)
	var out []droppedLine
	for ln := r.start; ln <= r.end; ln++ {
		oldTrim := strings.TrimSpace(beforeLines[ln-1])
		if isTrivialDelimiterLine(oldTrim) || lineMatchedInReplacement(oldTrim, trimmedNew) {
			continue
		}
		out = append(out, droppedLine{line: ln, text: compactBoundarySnippet(oldTrim), isBoundary: ln == r.start || ln == r.end})
	}
	return out
}

func formatDroppedSummaries(boundary, interior []droppedLine, total int) []string {
	if total == 0 {
		return nil
	}
	shown := min(total, maxDroppedSummaryLines)
	out := make([]string, 0, shown+1)
	for _, group := range [][]droppedLine{boundary, interior} {
		for _, item := range group {
			if len(out) < shown {
				out = append(out, droppedSummary(item))
			}
		}
	}
	if total > shown {
		out = append(out, fmt.Sprintf("- (... +%d more dropped lines)", total-shown))
	}
	return out
}

func droppedSummary(item droppedLine) string {
	if item.isBoundary {
		return fmt.Sprintf("- dropped %d (boundary): %q", item.line, item.text)
	}
	return fmt.Sprintf("- dropped %d: %q", item.line, item.text)
}

func trimSpaceLines(lines []string) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = strings.TrimSpace(line)
	}
	return out
}

func validRange(r resolvedOp, lineCount int) bool {
	return r.hasRange && r.start >= 1 && r.end <= lineCount && r.end >= r.start
}

func isPutRangeOp(r resolvedOp) bool {
	return r.op.Kind == OpPutRange || r.op.Kind == OpPutBlock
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
	suspect, hint := boundarySuspects(canonical, beforeLines, ops)
	suffix := ""
	if wasClean && !isClean {
		suffix = syntaxDetailSuffix(canonical, afterNorm)
	}
	switch {
	case wasClean && !isClean && suspect != "":
		return []string{fmt.Sprintf("[BOUNDARY WARNING: edit broke syntax/delimiter balance%s; check %s%s]", suffix, suspect, hint)}
	case wasClean && !isClean:
		return []string{fmt.Sprintf("[BOUNDARY WARNING: edit broke syntax cleanliness%s; verify inclusive end lines%s]", suffix, hint)}
	case !wasClean && suspect != "":
		return []string{fmt.Sprintf("[BOUNDARY WARNING: delimiter balance changed around %s; verify inclusive end line%s]", suspect, hint)}
	}
	return nil
}

func syntaxDetailSuffix(canonical, afterNorm string) string {
	if ok, detail := ParseSyntaxError(canonical, afterNorm); !ok && detail != "" {
		return " (" + detail + ")"
	}
	return ""
}

func boundarySuspects(canonical string, beforeLines []string, ops []resolvedOp) (string, string) {
	var suspect, hint string
	for _, r := range ops {
		if !validRange(r, len(beforeLines)) || !isPutRangeOp(r) {
			continue
		}
		if hint == "" && r.op.Kind == OpPutRange {
			if bs, be, _, ok := SuggestEnclosingBlock(canonical, beforeLines, r.start); ok {
				hint = fmt.Sprintf("; prefer PUT %d*: for block lines %d..%d", bs, bs, be)
			}
		}
		if suspect == "" {
			suspect = suspectBoundaryFor(beforeLines, r)
		}
		if suspect != "" && hint != "" {
			break
		}
	}
	return suspect, hint
}

func suspectBoundaryFor(beforeLines []string, r resolvedOp) string {
	endLine := strings.TrimSpace(beforeLines[r.end-1])
	if !looksLikeStructuralBoundary(endLine) {
		return ""
	}
	if !balancesDiffer(beforeLines[r.start-1:r.end], r.op.Lines) {
		return ""
	}
	return fmt.Sprintf("inclusive end line %d (%q)", r.end, compactBoundarySnippet(endLine))
}

func balancesDiffer(oldLines, newLines []string) bool {
	oldPar, oldBrace, oldBrack := delimiterBalanceLines(oldLines)
	newPar, newBrace, newBrack := delimiterBalanceLines(newLines)
	return oldPar != newPar || oldBrace != newBrace || oldBrack != newBrack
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

type delimiterCounts struct {
	paren, brace, bracket int
}

type lexState uint8

const (
	lexNormal lexState = iota
	lexSingle
	lexDouble
	lexBacktick
)

func delimiterBalanceLines(lines []string) (paren, brace, bracket int) {
	var counts delimiterCounts
	for _, line := range lines {
		counts.scanLine(line)
	}
	return counts.paren, counts.brace, counts.bracket
}

func (counts *delimiterCounts) scanLine(line string) {
	state := lexNormal
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch state {
		case lexSingle, lexDouble:
			quote := byte('\'')
			if state == lexDouble {
				quote = '"'
			}
			var closed bool
			escaped, closed = advanceEscapedQuote(c, escaped, quote)
			if closed {
				state = lexNormal
			}
		case lexBacktick:
			if c == '`' {
				state = lexNormal
			}
		default:
			if c == '/' && i+1 < len(line) && line[i+1] == '/' {
				return
			}
			state = counts.advanceNormal(c)
		}
	}
}

func advanceEscapedQuote(c byte, escaped bool, quote byte) (bool, bool) {
	if escaped {
		return false, false
	}
	if c == '\\' {
		return true, false
	}
	if c == quote {
		return false, true
	}
	return false, false
}

func (counts *delimiterCounts) advanceNormal(c byte) lexState {
	switch c {
	case '"':
		return lexDouble
	case '\'':
		return lexSingle
	case '`':
		return lexBacktick
	case '(':
		counts.paren++
	case ')':
		counts.paren--
	case '{':
		counts.brace++
	case '}':
		counts.brace--
	case '[':
		counts.bracket++
	case ']':
		counts.bracket--
	}
	return lexNormal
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
	lines := st.beforeLines
	anchors := anchorLines(sec, len(lines))
	display := sortedDisplayLines(anchors, len(lines))
	return &TagMismatchError{
		Path:      st.displayPath,
		Expected:  sec.Tag,
		Actual:    st.oldTag,
		Reason:    reason,
		ReplyBody: formatMismatchBody(st, lines, anchors, display),
	}, display
}

func anchorLines(sec Section, lineCount int) map[int]struct{} {
	anchors := make(map[int]struct{})
	for _, op := range sec.Ops {
		if !opUsesLineAnchor(op) || lineCount == 0 {
			continue
		}
		anchors[min(max(op.Start, 1), lineCount)] = struct{}{}
		if op.Kind == OpPutRange || op.Kind == OpCutRange || op.Kind == OpPasteRange {
			anchors[min(max(op.End, 1), lineCount)] = struct{}{}
		}
	}
	if len(anchors) == 0 && lineCount > 0 {
		anchors[1] = struct{}{}
	}
	return anchors
}

func sortedDisplayLines(anchors map[int]struct{}, lineCount int) []int {
	displaySet := make(map[int]struct{})
	for anchor := range anchors {
		lo := max(1, anchor-MismatchContextLines)
		hi := min(lineCount, anchor+MismatchContextLines)
		for ln := lo; ln <= hi; ln++ {
			displaySet[ln] = struct{}{}
		}
	}
	display := make([]int, 0, len(displaySet))
	for ln := range displaySet {
		display = append(display, ln)
	}
	sort.Ints(display)
	return display
}

func formatMismatchBody(st *stagedSection, lines []string, anchors map[int]struct{}, display []int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s#%s]", st.displayPath, st.oldTag)
	for i, ln := range display {
		b.WriteByte('\n')
		if i > 0 && ln > display[i-1]+1 {
			b.WriteString("...\n")
		}
		prefix := " "
		if _, isAnchor := anchors[ln]; isAnchor {
			prefix = "*"
		}
		fmt.Fprintf(&b, "%s%d:%s", prefix, ln, lines[ln-1])
	}
	return b.String()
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
	writePreviewRows(&b, previewRowsForOps(ops, markedPreviewOps(ops)))
	return b.String()
}

type previewRow struct {
	lineNum  int
	text     string
	ellipsis bool
}

type previewRowBuilder struct {
	rows     []previewRow
	lastLine int
}

func (b *previewRowBuilder) emit(lineNum int, text string) {
	if b.lastLine > 0 && lineNum > b.lastLine+1 && !b.endsWithEllipsis() {
		b.rows = append(b.rows, previewRow{ellipsis: true})
	}
	b.rows = append(b.rows, previewRow{lineNum: lineNum, text: text})
	b.lastLine = lineNum
}

func (b *previewRowBuilder) endsWithEllipsis() bool {
	return len(b.rows) > 0 && b.rows[len(b.rows)-1].ellipsis
}

func (b *previewRowBuilder) emitOps(ops []DiffOp) {
	for _, op := range ops {
		b.emit(op.NewLine, op.Text)
	}
}

func (b *previewRowBuilder) emitInsertRun(ops []DiffOp, start, end int) {
	const maxUncollapsedRun = 2*ResponseAddedRunContextLines + 1
	if end-start <= maxUncollapsedRun {
		b.emitOps(ops[start:end])
		return
	}
	ctx := ResponseAddedRunContextLines
	b.emitOps(ops[start : start+ctx])
	b.rows = append(b.rows, previewRow{ellipsis: true})
	b.lastLine = ops[end-ctx].NewLine - 1
	b.emitOps(ops[end-ctx : end])
}

func previewRowsForOps(ops []DiffOp, keep []bool) []previewRow {
	var b previewRowBuilder
	for i := 0; i < len(ops); {
		switch ops[i].Kind {
		case DiffDelete:
			i++
		case DiffInsert:
			end := i + 1
			for end < len(ops) && ops[end].Kind == DiffInsert {
				end++
			}
			b.emitInsertRun(ops, i, end)
			i = end
		default:
			if keep[i] {
				b.emit(ops[i].NewLine, ops[i].Text)
			}
			i++
		}
	}
	return b.rows
}

func writePreviewRows(b *strings.Builder, rows []previewRow) {
	for _, r := range rows {
		b.WriteByte('\n')
		if r.ellipsis {
			b.WriteString("...")
			continue
		}
		fmt.Fprintf(b, "%d:%s", r.lineNum, r.text)
	}
}

func markedPreviewOps(ops []DiffOp) []bool {
	const hunkContext = 2
	keep := make([]bool, len(ops))
	for i, op := range ops {
		if op.Kind == DiffEqual {
			continue
		}
		keep[i] = true
		markPrecedingContext(ops, keep, i, hunkContext)
		markFollowingContext(ops, keep, i, hunkContext)
	}
	return keep
}

func markPrecedingContext(ops []DiffOp, keep []bool, i, contextLines int) {
	marked := 0
	for j := i - 1; j >= 0 && marked < contextLines; j-- {
		if ops[j].Kind == DiffInsert {
			return
		}
		if ops[j].Kind == DiffEqual {
			keep[j] = true
			marked++
		}
	}
}

func markFollowingContext(ops []DiffOp, keep []bool, i, contextLines int) {
	marked := 0
	for j := i + 1; j < len(ops) && marked < contextLines; j++ {
		if ops[j].Kind == DiffInsert {
			return
		}
		if ops[j].Kind == DiffEqual {
			keep[j] = true
			marked++
		}
	}
}
