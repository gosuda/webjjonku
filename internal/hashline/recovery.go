package hashline

import (
	"fmt"
	"sort"
	"strings"
)

const (
	headTailDriftWarning = "HEADTAIL_DRIFT_WARNING: file changed since tag, applied BOF/EOF-only edits directly"
	unshiftedCharBudget  = 1 << 23
)

type resolvedOp struct {
	op       Operation
	start    int
	end      int
	hasRange bool
}

type recoveryOutcome struct {
	ops          []resolvedOp
	offset       int
	afterCells   []lineCell
	afterLines   []string
	clipAfter    *Clipboard
	warnings     []string
	headTailOnly bool
}

// attemptStaleRecovery tries to safely remap a section authored against staleSnap
// onto current format tf, enforcing all 5 mislanding guards.
// On any guard failure it returns a descriptive error so the caller falls through
// to a tag-mismatch rejection showing current context.
func attemptStaleRecovery(
	canonical string,
	sec Section,
	staleSnap Snapshot,
	tf textFormat,
	clip *Clipboard,
) (*recoveryOutcome, error) {
	currentLines := tf.lines
	currentText := tf.normalized

	// Bare MV or REM on a stale tag ALWAYS rejects.
	hasNonRemMove := false
	hasRemOrMove := false
	for _, op := range sec.Ops {
		if op.Kind == OpRem || op.Kind == OpMove {
			hasRemOrMove = true
		} else {
			hasNonRemMove = true
		}
	}
	if hasRemOrMove && !hasNonRemMove {
		return nil, fmt.Errorf("stale tag recovery rejects bare MV/REM")
	}
	// REM with stale tag always rejects even when combined with CUT.
	for _, op := range sec.Ops {
		if op.Kind == OpRem {
			return nil, fmt.Errorf("stale tag recovery rejects REM")
		}
	}

	// Headerless BOF/EOF-only edits (no line-anchored ops, no MV/REM) apply directly with drift warning.
	if isHeadTailOnlySection(sec) {
		resolved := make([]resolvedOp, len(sec.Ops))
		for i, op := range sec.Ops {
			resolved[i] = resolvedOp{op: op, start: op.Start, end: op.End}
		}
		clipFork := clip.Fork()
		afterCells, err := executeResolvedOpsWithEOL(currentLines, tf.lineEOLs, tf.defaultEOL, resolved, clipFork)
		if err != nil {
			return nil, err
		}
		return &recoveryOutcome{
			ops:          resolved,
			offset:       0,
			afterCells:   afterCells,
			afterLines:   cellsToLines(afterCells),
			clipAfter:    clipFork,
			warnings:     []string{headTailDriftWarning},
			headTailOnly: true,
		}, nil
	}

	// Resolve all block anchors against the stale snapshot first so we have concrete anchors.
	staleResolved, err := resolveSectionOps(canonical, staleSnap.Lines, sec.Ops)
	if err != nil {
		return nil, fmt.Errorf("resolving stale snapshot anchors: %w", err)
	}

	// Collect all referenced anchor lines in stale snapshot coordinates.
	anchorLines := collectAnchorLines(staleResolved)
	if len(anchorLines) == 0 {
		return nil, fmt.Errorf("no mappable anchor lines for stale recovery")
	}

	// Provenance guard: when the retained stale snapshot has restricted seen_lines,
	// every referenced anchor line must have been observed before stale recovery.
	if staleSnap.SeenLines != nil {
		var unseen []int
		for _, ln := range anchorLines {
			if _, ok := staleSnap.SeenLines[ln]; !ok {
				unseen = append(unseen, ln)
			}
		}
		if len(unseen) > 0 {
			return nil, fmt.Errorf("stale snapshot has unseen anchor lines %v", unseen)
		}
	}

	// Compute lineMap from Myers diff staleSnap.Lines -> currentLines (untouched runs only).
	lineMap := BuildLineMap(staleSnap.Lines, currentLines)

	// Guard 2 (checked together with mapping presence): Uniform Section Offset.
	offset, err := validateUniformOffset(anchorLines, lineMap)
	if err != nil {
		return nil, err
	}

	// Guard 1: Adjacent Context Match.
	if err := validateAdjacentContext(anchorLines, offset, lineMap, staleSnap.Lines, currentLines); err != nil {
		return nil, err
	}

	// Guard 3: Brace/Syntax Context Preservation.
	if err := validateSyntaxContextPreserved(canonical, staleResolved, offset, staleSnap.Lines, currentLines); err != nil {
		return nil, err
	}

	// Guard 4: Unshifted Mislanding Check (when offset != 0).
	if offset != 0 {
		if err := checkUnshiftedMislanding(staleResolved, offset, currentLines); err != nil {
			return nil, err
		}
	}

	// Shift resolved ops by uniform section offset.
	remapped := make([]resolvedOp, len(staleResolved))
	for i, r := range staleResolved {
		nr := r
		if opUsesLineAnchor(r.op) {
			nr.start = r.start + offset
			nr.end = r.end + offset
			nr.op.Start = nr.start
			nr.op.End = nr.end
			if nr.start < 1 || nr.end > len(currentLines) {
				return nil, fmt.Errorf("remapped anchor %d..%d out of bounds for current file (%d lines)", nr.start, nr.end, len(currentLines))
			}
		}
		remapped[i] = nr
	}

	// Execute on a clipboard fork before Guard 5 so clipboard never mutates on syntax regression.
	clipFork := clip.Fork()
	afterCells, err := executeResolvedOpsWithEOL(currentLines, tf.lineEOLs, tf.defaultEOL, remapped, clipFork)
	if err != nil {
		return nil, fmt.Errorf("applying remapped ops: %w", err)
	}
	afterLines := cellsToLines(afterCells)

	// Guard 5: Syntax Regression Check (when offset != 0).
	if offset != 0 {
		candidateText := formatLines(afterLines, false, false, strings.HasSuffix(currentText, "\n"))
		if ParsesCleanly(canonical, currentText) && !ParsesCleanly(canonical, candidateText) {
			return nil, fmt.Errorf("guard 5 (syntax regression): remapped edit broke syntax cleanliness")
		}
	}

	warn := fmt.Sprintf("stale tag #%s auto-recovered onto current file (line offset %+d)", sec.Tag, offset)
	return &recoveryOutcome{
		ops:        remapped,
		offset:     offset,
		afterCells: afterCells,
		afterLines: afterLines,
		clipAfter:  clipFork,
		warnings:   []string{warn},
	}, nil
}

func isHeadTailOnlySection(sec Section) bool {
	if len(sec.Ops) == 0 {
		return false
	}
	for _, op := range sec.Ops {
		switch op.Kind {
		case OpPutEOF, OpPasteEOF:
			continue
		case OpPutBefore, OpPasteBefore:
			if op.Start != 1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func opUsesLineAnchor(op Operation) bool {
	switch op.Kind {
	case OpPutEOF, OpPasteEOF, OpRem, OpMove:
		return false
	case OpPutBefore, OpPasteBefore:
		return op.Start > 1
	default:
		return true
	}
}

func collectAnchorLines(ops []resolvedOp) []int {
	seen := make(map[int]struct{})
	for _, r := range ops {
		if !opUsesLineAnchor(r.op) {
			continue
		}
		switch r.op.Kind {
		case OpPutRange, OpPutBlock, OpCutRange, OpCutBlock, OpPasteRange, OpPasteBlock:
			for ln := r.start; ln <= r.end; ln++ {
				seen[ln] = struct{}{}
			}
		case OpPutAfterBlock, OpPasteAfterBlock:
			seen[r.start] = struct{}{}
			seen[r.end] = struct{}{}
		default:
			seen[r.start] = struct{}{}
		}
	}
	out := make([]int, 0, len(seen))
	for ln := range seen {
		out = append(out, ln)
	}
	sort.Ints(out)
	return out
}

// Guard 2: Every mapped anchor in the section must exist in lineMap and share
// one identical integer offset.
func validateUniformOffset(anchorLines []int, lineMap map[int]int) (int, error) {
	first := true
	var uniform int
	for _, a := range anchorLines {
		mapped, ok := lineMap[a]
		if !ok {
			return 0, fmt.Errorf("guard 2 (anchor missing): anchor line %d was modified or deleted", a)
		}
		off := mapped - a
		if first {
			uniform = off
			first = false
		} else if off != uniform {
			return 0, fmt.Errorf("guard 2 (non-uniform section offset): line %d shifted by %+d, expected %+d", a, off, uniform)
		}
	}
	return uniform, nil
}

// Guard 1: Group contiguous anchor runs and verify immediate before/after neighbors.
// Unique anchor run (all lines occur once in both old and current): >= 1 existing
// neighbor must map with the same offset.
// Duplicate anchor run (any line occurs > 1 time in old or current): ALL existing
// neighbors must map with the same offset.
func validateAdjacentContext(anchorLines []int, offset int, lineMap map[int]int, staleLines, currentLines []string) error {
	staleFreq := make(map[string]int, len(staleLines))
	for _, l := range staleLines {
		staleFreq[l]++
	}
	currFreq := make(map[string]int, len(currentLines))
	for _, l := range currentLines {
		currFreq[l]++
	}

	type run struct{ start, end int }
	var runs []run
	cur := run{start: anchorLines[0], end: anchorLines[0]}
	for _, a := range anchorLines[1:] {
		if a == cur.end+1 {
			cur.end = a
		} else {
			runs = append(runs, cur)
			cur = run{start: a, end: a}
		}
	}
	runs = append(runs, cur)

	for _, r := range runs {
		hasBefore := r.start > 1
		hasAfter := r.end < len(staleLines)
		if !hasBefore && !hasAfter {
			continue
		}

		beforeOK := false
		if hasBefore {
			if m, ok := lineMap[r.start-1]; ok && m-(r.start-1) == offset {
				beforeOK = true
			}
		}
		afterOK := false
		if hasAfter {
			if m, ok := lineMap[r.end+1]; ok && m-(r.end+1) == offset {
				afterOK = true
			}
		}

		allUnique := true
		for ln := r.start; ln <= r.end; ln++ {
			txt := staleLines[ln-1]
			if staleFreq[txt] != 1 || currFreq[txt] != 1 {
				allUnique = false
				break
			}
		}

		if allUnique {
			if !beforeOK && !afterOK {
				return fmt.Errorf("guard 1 (adjacent context mismatch): neither neighbor of unique anchor run %d..%d maps with offset %+d", r.start, r.end, offset)
			}
		} else {
			if (hasBefore && !beforeOK) || (hasAfter && !afterOK) {
				return fmt.Errorf("guard 1 (adjacent context mismatch): duplicate anchor run %d..%d requires all existing neighbors to map with offset %+d", r.start, r.end, offset)
			}
		}
	}
	return nil
}

// Guard 3: Enclosing construct chain (kind, trimmedOpener) must match between
// stale snapshot and current file for the first and last anchor of every edit.
func validateSyntaxContextPreserved(canonical string, ops []resolvedOp, offset int, staleLines, currentLines []string) error {
	for _, r := range ops {
		if !opUsesLineAnchor(r.op) {
			continue
		}
		firstOld := r.start
		lastOld := r.end
		if r.op.Kind == OpPutBefore || r.op.Kind == OpPutAfter || r.op.Kind == OpPasteBefore || r.op.Kind == OpPasteAfter {
			lastOld = r.start
		}

		oldChain := EnclosingConstructs(canonical, staleLines, firstOld)
		newChain := EnclosingConstructs(canonical, currentLines, firstOld+offset)
		if !constructChainsEqual(oldChain, newChain) {
			return fmt.Errorf("guard 3 (syntax context changed): anchor line %d moved across enclosing constructs", firstOld)
		}

		if lastOld != firstOld {
			oldEndChain := EnclosingConstructs(canonical, staleLines, lastOld)
			newEndChain := EnclosingConstructs(canonical, currentLines, lastOld+offset)
			if !constructChainsEqual(oldEndChain, newEndChain) {
				return fmt.Errorf("guard 3 (syntax context changed): anchor end line %d moved across enclosing constructs", lastOld)
			}
		}
	}
	return nil
}

func constructChainsEqual(a, b []ConstructFrame) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Guard 4: When offset != 0, reject if a replacement body keeps >= 0.5 share of
// identifying (>= 8 trimmed chars) current lines at the unshifted authored line
// numbers AND kept > targetKept + 0.3.
func checkUnshiftedMislanding(ops []resolvedOp, offset int, currentLines []string) error {
	budget := unshiftedCharBudget
	for _, r := range ops {
		if r.op.Kind != OpPutRange && r.op.Kind != OpPutBlock {
			continue
		}
		if len(r.op.Lines) == 0 {
			continue
		}

		unshifted := sliceLinesClamped(currentLines, r.start, r.end)
		target := sliceLinesClamped(currentLines, r.start+offset, r.end+offset)

		identUnshifted := identifyingLines(unshifted)
		if len(identUnshifted) == 0 {
			continue
		}
		identTarget := identifyingLines(target)

		kept := shareKeptInBody(identUnshifted, r.op.Lines, &budget)
		targetKept := shareKeptInBody(identTarget, r.op.Lines, &budget)

		if kept >= 0.5 && kept > targetKept+0.3 {
			return fmt.Errorf("guard 4 (unshifted mislanding): replacement for %d..%d matches current lines at unshifted numbers (kept=%.2f vs target=%.2f)", r.start, r.end, kept, targetKept)
		}
	}
	return nil
}

func sliceLinesClamped(lines []string, start, end int) []string {
	if len(lines) == 0 || end < 1 || start > len(lines) {
		return nil
	}
	s := max(start, 1)
	e := min(end, len(lines))
	if s > e {
		return nil
	}
	return lines[s-1 : e]
}

func identifyingLines(lines []string) []string {
	var out []string
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if len(t) >= 8 {
			out = append(out, t)
		}
	}
	return out
}

func shareKeptInBody(ident []string, body []string, budget *int) float64 {
	if len(ident) == 0 {
		return 0
	}
	trimmedBody := make([]string, len(body))
	for i, b := range body {
		trimmedBody[i] = strings.TrimSpace(b)
	}
	matched := 0
	for _, src := range ident {
		if lineKeptInBody(src, trimmedBody, budget) {
			matched++
		}
	}
	return float64(matched) / float64(len(ident))
}

func lineKeptInBody(src string, trimmedBody []string, budget *int) bool {
	for _, b := range trimmedBody {
		if b == src {
			return true
		}
		if len(b) == 0 {
			continue
		}
		if strings.Contains(b, src) || (len(b) >= 8 && strings.Contains(src, b)) {
			return true
		}
		if tokenJaccard(src, b) >= 0.70 {
			return true
		}
		cost := len(src) * len(b)
		if *budget >= cost && cost > 0 && cost <= 1<<18 {
			*budget -= cost
			if lcsSimilarity(src, b) >= 0.75 {
				return true
			}
		}
	}
	return false
}

func tokenizeLine(s string) []string {
	var tokens []string
	start := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		isWord := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
		if isWord {
			if start < 0 {
				start = i
			}
		} else {
			if start >= 0 {
				tokens = append(tokens, s[start:i])
				start = -1
			}
		}
	}
	if start >= 0 {
		tokens = append(tokens, s[start:])
	}
	return tokens
}

func tokenJaccard(a, b string) float64 {
	ta := tokenizeLine(a)
	tb := tokenizeLine(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	setA := make(map[string]struct{}, len(ta))
	for _, t := range ta {
		setA[t] = struct{}{}
	}
	setB := make(map[string]struct{}, len(tb))
	for _, t := range tb {
		setB[t] = struct{}{}
	}
	inter := 0
	for t := range setA {
		if _, ok := setB[t]; ok {
			inter++
		}
	}
	union := len(setA) + len(setB) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func lcsSimilarity(a, b string) float64 {
	n := len(a)
	m := len(b)
	if n == 0 || m == 0 {
		return 0
	}
	prev := make([]int, m+1)
	curr := make([]int, m+1)
	for i := 1; i <= n; i++ {
		for j := 1; j <= m; j++ {
			if a[i-1] == b[j-1] {
				curr[j] = prev[j-1] + 1
			} else if prev[j] >= curr[j-1] {
				curr[j] = prev[j]
			} else {
				curr[j] = curr[j-1]
			}
		}
		prev, curr = curr, prev
		clear(curr)
	}
	lcs := prev[m]
	return float64(2*lcs) / float64(n+m)
}
