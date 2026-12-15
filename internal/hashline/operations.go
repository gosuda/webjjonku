package hashline

import (
	"fmt"
	"slices"
	"sort"
)

func resolveSectionOps(canonical string, lines []string, ops []Operation) ([]resolvedOp, error) {
	resolved := make([]resolvedOp, len(ops))
	var spans []*resolvedOp
	for i := range ops {
		op := &ops[i]
		r := &resolved[i]
		*r = resolvedOp{op: *op, start: op.Start, end: op.End}
		var err error
		switch op.Kind {
		case OpPutBlock, OpCutBlock, OpPasteBlock, OpPutAfterBlock, OpPasteAfterBlock:
			r.end, err = ResolveBlock(canonical, lines, op.Start)
			r.hasRange = op.Kind != OpPutAfterBlock && op.Kind != OpPasteAfterBlock
		default:
			err = r.resolveLineTarget(len(lines))
		}
		if err != nil {
			return nil, err
		}
		if r.hasRange || op.Kind == OpPutBefore || op.Kind == OpPasteBefore {
			spans = append(spans, r)
		}
	}
	if err := checkResolvedSpans(spans); err != nil {
		return nil, err
	}
	return resolved, nil
}

func (r *resolvedOp) resolveLineTarget(lineCount int) error {
	op := &r.op
	switch op.Kind {
	case OpPutRange, OpCutRange, OpPasteRange:
		if op.Start < 1 || op.End > lineCount {
			return fmt.Errorf("line %d: range %d.=%d out of bounds (file has %d lines)", op.LineNo, op.Start, op.End, lineCount)
		}
		r.hasRange = true
	case OpPutBefore, OpPasteBefore:
		if op.Start > lineCount+1 {
			return fmt.Errorf("line %d: insert before line %d out of bounds (file has %d lines)", op.LineNo, op.Start, lineCount)
		}
	case OpPutAfter, OpPasteAfter:
		if op.Start < 1 || op.Start > lineCount {
			return fmt.Errorf("line %d: insert after line %d out of bounds (file has %d lines)", op.LineNo, op.Start, lineCount)
		}
	}
	return nil
}

func checkResolvedSpans(spans []*resolvedOp) error {
	slices.SortFunc(spans, func(a, b *resolvedOp) int {
		return a.start - b.start
	})
	var prev *resolvedOp
	for _, r := range spans {
		if !r.hasRange {
			if prev != nil && prev.start < r.start && r.start <= prev.end {
				return &ParseError{
					Line: r.op.LineNo,
					Code: "OVERLAPPING_RANGE",
					Message: fmt.Sprintf("PUT <%d overlaps range %d.=%d on line %d; use PUT <%d or PUT >%d instead",
						r.start, prev.start, prev.end, prev.op.LineNo, prev.start, prev.end),
				}
			}
			continue
		}
		if prev != nil && r.start <= prev.end {
			if r.op.LineNo < prev.op.LineNo {
				r, prev = prev, r
			}
			return fmt.Errorf("line %d: resolved range %d.=%d overlaps with %d.=%d", r.op.LineNo, r.start, r.end, prev.start, prev.end)
		}
		prev = r
	}
	return nil
}

// executeResolvedOpsWithEOL executes resolved operations while preserving each
// surviving line's original LF/CRLF terminator and choosing local EOL for edits.
func executeResolvedOpsWithEOL(lines, lineEOLs []string, defaultEOL string, ops []resolvedOp, clip *Clipboard) ([]lineCell, error) {
	if defaultEOL == "" {
		defaultEOL = "\n"
	}
	eolAt := func(ln int) string {
		if ln >= 1 && ln <= len(lineEOLs) && lineEOLs[ln-1] != "" {
			return lineEOLs[ln-1]
		}
		return defaultEOL
	}
	rangeEOL := func(start, end int) string {
		for ln := start; ln <= end; ln++ {
			if ln >= 1 && ln <= len(lineEOLs) && lineEOLs[ln-1] != "" {
				return lineEOLs[ln-1]
			}
		}
		return defaultEOL
	}
	makeCells := func(texts []string, eol string) []lineCell {
		out := make([]lineCell, len(texts))
		for i, t := range texts {
			out[i] = lineCell{text: t, eol: eol}
		}
		return out
	}

	type replacement struct {
		start int
		end   int
		cells []lineCell
	}
	var replacements []replacement
	insertsBefore := make(map[int][]lineCell) // 1-based line N (1 = BOF)
	insertsAfter := make(map[int][]lineCell)  // 1-based line N
	var insertsEOF []lineCell

	eofEOL := defaultEOL
	if len(lineEOLs) > 0 && lineEOLs[len(lineEOLs)-1] != "" {
		eofEOL = lineEOLs[len(lineEOLs)-1]
	}

	for _, r := range ops {
		switch r.op.Kind {
		case OpPutRange, OpPutBlock:
			replacements = append(replacements, replacement{
				start: r.start,
				end:   r.end,
				cells: makeCells(r.op.Lines, rangeEOL(r.start, r.end)),
			})
		case OpCutRange, OpCutBlock:
			captured := slices.Clone(lines[r.start-1 : r.end])
			clip.Cut(r.op.Register, captured)
			replacements = append(replacements, replacement{
				start: r.start,
				end:   r.end,
				cells: nil,
			})
		case OpPasteRange, OpPasteBlock:
			pasted, err := clip.Paste(r.op.Register)
			if err != nil {
				return nil, err
			}
			replacements = append(replacements, replacement{
				start: r.start,
				end:   r.end,
				cells: makeCells(pasted, rangeEOL(r.start, r.end)),
			})
		case OpPutBefore:
			insertsBefore[r.start] = append(insertsBefore[r.start], makeCells(r.op.Lines, eolAt(r.start))...)
		case OpPasteBefore:
			pasted, err := clip.Paste(r.op.Register)
			if err != nil {
				return nil, err
			}
			insertsBefore[r.start] = append(insertsBefore[r.start], makeCells(pasted, eolAt(r.start))...)
		case OpPutAfter:
			insertsAfter[r.start] = append(insertsAfter[r.start], makeCells(r.op.Lines, eolAt(r.start))...)
		case OpPasteAfter:
			pasted, err := clip.Paste(r.op.Register)
			if err != nil {
				return nil, err
			}
			insertsAfter[r.start] = append(insertsAfter[r.start], makeCells(pasted, eolAt(r.start))...)
		case OpPutAfterBlock:
			insertsAfter[r.end] = append(insertsAfter[r.end], makeCells(r.op.Lines, eolAt(r.end))...)
		case OpPasteAfterBlock:
			pasted, err := clip.Paste(r.op.Register)
			if err != nil {
				return nil, err
			}
			insertsAfter[r.end] = append(insertsAfter[r.end], makeCells(pasted, eolAt(r.end))...)
		case OpPutEOF:
			insertsEOF = append(insertsEOF, makeCells(r.op.Lines, eofEOL)...)
		case OpPasteEOF:
			pasted, err := clip.Paste(r.op.Register)
			if err != nil {
				return nil, err
			}
			insertsEOF = append(insertsEOF, makeCells(pasted, eofEOL)...)
		case OpRem, OpMove:
			// Handled at section level after edits.
		}
	}

	sort.Slice(replacements, func(i, j int) bool {
		return replacements[i].start < replacements[j].start
	})

	repByStart := make(map[int]replacement, len(replacements))
	for _, rep := range replacements {
		repByStart[rep.start] = rep
	}

	out := make([]lineCell, 0, len(lines)+len(insertsEOF))
	n := len(lines)

	// Handle BOF/EOF inserts even on empty or newly created files.
	if n == 0 {
		out = append(out, insertsBefore[1]...)
		out = append(out, insertsEOF...)
		return out, nil
	}

	for ln := 1; ln <= n; {
		if ins, ok := insertsBefore[ln]; ok {
			out = append(out, ins...)
		}
		if rep, ok := repByStart[ln]; ok {
			out = append(out, rep.cells...)
			// Emit any insertsAfter attached to the end of this replaced range.
			for k := rep.start; k <= rep.end; k++ {
				if ins, ok := insertsAfter[k]; ok {
					out = append(out, ins...)
				}
			}
			ln = rep.end + 1
			continue
		}
		origEOL := ""
		if ln <= len(lineEOLs) {
			origEOL = lineEOLs[ln-1]
		} else {
			origEOL = defaultEOL
		}
		out = append(out, lineCell{text: lines[ln-1], eol: origEOL})
		if ins, ok := insertsAfter[ln]; ok {
			out = append(out, ins...)
		}
		ln++
	}

	if ins, ok := insertsBefore[n+1]; ok {
		out = append(out, ins...)
	}
	out = append(out, insertsEOF...)
	return out, nil
}
