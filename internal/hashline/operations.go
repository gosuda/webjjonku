package hashline

import (
	"cmp"
	"fmt"
	"slices"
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

type lineReplacement struct {
	end   int
	cells []lineCell
}

type lineEdits struct {
	terminators   []string
	fallback      string
	replacements  map[int]lineReplacement
	before, after map[int][]lineCell
	eof           []lineCell
}

func executeResolvedOpsWithEOL(lines, lineEOLs []string, defaultEOL string, ops []resolvedOp, clip *Clipboard) ([]lineCell, error) {
	edits := lineEdits{
		terminators:  lineEOLs,
		fallback:     cmp.Or(defaultEOL, "\n"),
		replacements: make(map[int]lineReplacement),
		before:       make(map[int][]lineCell),
		after:        make(map[int][]lineCell),
	}
	for _, r := range ops {
		text := r.op.Lines
		switch r.op.Kind {
		case OpCutRange, OpCutBlock:
			clip.Cut(r.op.Register, lines[r.start-1:r.end])
			text = nil
		case OpPasteRange, OpPasteBlock, OpPasteBefore, OpPasteAfter, OpPasteAfterBlock, OpPasteEOF:
			pasted, err := clip.Paste(r.op.Register)
			if err != nil {
				return nil, err
			}
			text = pasted
		}
		edits.add(r, text)
	}
	return edits.render(lines), nil
}

func (e *lineEdits) cells(dst []lineCell, text []string, start, end int) []lineCell {
	if len(text) == 0 {
		return dst
	}
	eol := e.fallback
	for ln := max(1, start); ln <= min(len(e.terminators), end); ln++ {
		if terminator := e.terminators[ln-1]; terminator != "" {
			eol = terminator
			break
		}
	}
	dst = slices.Grow(dst, len(text))
	for _, line := range text {
		dst = append(dst, lineCell{text: line, eol: eol})
	}
	return dst
}

func (e *lineEdits) add(r resolvedOp, text []string) {
	if r.hasRange {
		e.replacements[r.start] = lineReplacement{end: r.end, cells: e.cells(nil, text, r.start, r.end)}
		return
	}
	switch r.op.Kind {
	case OpPutBefore, OpPasteBefore:
		e.before[r.start] = e.cells(e.before[r.start], text, r.start, r.start)
	case OpPutAfter, OpPasteAfter:
		e.after[r.start] = e.cells(e.after[r.start], text, r.start, r.start)
	case OpPutAfterBlock, OpPasteAfterBlock:
		e.after[r.end] = e.cells(e.after[r.end], text, r.end, r.end)
	case OpPutEOF, OpPasteEOF:
		last := len(e.terminators)
		e.eof = e.cells(e.eof, text, last, last)
	}
}

func (e *lineEdits) render(lines []string) []lineCell {
	out := make([]lineCell, 0, len(lines)+len(e.eof))
	for ln := 1; ln <= len(lines); {
		out = append(out, e.before[ln]...)
		end := ln
		if rep, ok := e.replacements[ln]; ok {
			out = append(out, rep.cells...)
			end = rep.end
		} else {
			eol := e.fallback
			if ln <= len(e.terminators) {
				eol = e.terminators[ln-1]
			}
			out = append(out, lineCell{text: lines[ln-1], eol: eol})
		}
		for ; ln <= end; ln++ {
			out = append(out, e.after[ln]...)
		}
	}
	out = append(out, e.before[len(lines)+1]...)
	return append(out, e.eof...)
}
