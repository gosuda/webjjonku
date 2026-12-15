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
	ops        []resolvedOp
	afterCells []lineCell
	afterLines []string
	clipAfter  *Clipboard
	warning    string
}

func (s *EditStore) attemptStaleRecovery(chatID, canonical string, sec Section, tf textFormat, clip *Clipboard) (*recoveryOutcome, error) {
	staleSnap, ok := s.ByHashFor(chatID, canonical, sec.Tag)
	if !ok {
		return nil, fmt.Errorf("no retained snapshot matches expected tag")
	}
	if err := checkStaleOperationKinds(sec); err != nil {
		return nil, err
	}
	if isHeadTailOnlySection(sec) {
		resolved := headTailResolvedOps(sec)
		afterCells, clipFork, err := applyResolvedOnFork(tf, tf.lines, resolved, clip)
		if err != nil {
			return nil, err
		}
		return makeRecoveryOutcome(resolved, afterCells, cellsToLines(afterCells), clipFork, headTailDriftWarning), nil
	}
	resolved, err := resolveSectionOps(canonical, staleSnap.Lines, sec.Ops)
	if err != nil {
		return nil, fmt.Errorf("resolving stale snapshot anchors: %w", err)
	}
	offset, err := validateStaleOffset(canonical, resolved, staleSnap, tf.lines)
	if err != nil {
		return nil, err
	}
	if err := shiftResolvedAnchors(resolved, offset, len(tf.lines)); err != nil {
		return nil, err
	}
	afterCells, clipFork, err := applyResolvedOnFork(tf, tf.lines, resolved, clip)
	if err != nil {
		return nil, fmt.Errorf("applying remapped ops: %w", err)
	}
	afterLines := cellsToLines(afterCells)
	if err := checkSyntaxRegression(canonical, tf.normalized, afterLines, offset); err != nil {
		return nil, err
	}
	warn := fmt.Sprintf("stale tag #%s auto-recovered onto current file (line offset %+d)", sec.Tag, offset)
	return makeRecoveryOutcome(resolved, afterCells, afterLines, clipFork, warn), nil
}

func checkStaleOperationKinds(sec Section) error {
	var hasNonRemMove, hasRemOrMove, hasRem bool
	for _, op := range sec.Ops {
		switch op.Kind {
		case OpRem:
			hasRemOrMove, hasRem = true, true
		case OpMove:
			hasRemOrMove = true
		default:
			hasNonRemMove = true
		}
	}
	if hasRemOrMove && !hasNonRemMove {
		return fmt.Errorf("stale tag recovery rejects bare MV/REM")
	}
	if hasRem {
		return fmt.Errorf("stale tag recovery rejects REM")
	}
	return nil
}

func headTailResolvedOps(sec Section) []resolvedOp {
	resolved := make([]resolvedOp, len(sec.Ops))
	for i, op := range sec.Ops {
		resolved[i] = resolvedOp{op: op, start: op.Start, end: op.End}
	}
	return resolved
}

func applyResolvedOnFork(tf textFormat, currentLines []string, resolved []resolvedOp, clip *Clipboard) ([]lineCell, *Clipboard, error) {
	clipFork := clip.Fork()
	afterCells, err := executeResolvedOpsWithEOL(currentLines, tf.lineEOLs, tf.defaultEOL, resolved, clipFork)
	if err != nil {
		return nil, nil, err
	}
	return afterCells, clipFork, nil
}

func makeRecoveryOutcome(resolved []resolvedOp, afterCells []lineCell, afterLines []string, clipAfter *Clipboard, warning string) *recoveryOutcome {
	return &recoveryOutcome{ops: resolved, afterCells: afterCells, afterLines: afterLines, clipAfter: clipAfter, warning: warning}
}

func checkSeenAnchors(seenLines map[int]struct{}, anchorLines []int) error {
	if seenLines == nil {
		return nil
	}
	var unseen []int
	for _, ln := range anchorLines {
		if _, ok := seenLines[ln]; !ok {
			unseen = append(unseen, ln)
		}
	}
	if len(unseen) > 0 {
		return fmt.Errorf("stale snapshot has unseen anchor lines %v", unseen)
	}
	return nil
}

func validateStaleOffset(canonical string, resolved []resolvedOp, staleSnap Snapshot, currentLines []string) (int, error) {
	anchorLines := collectAnchorLines(resolved)
	if len(anchorLines) == 0 {
		return 0, fmt.Errorf("no mappable anchor lines for stale recovery")
	}
	if err := checkSeenAnchors(staleSnap.SeenLines, anchorLines); err != nil {
		return 0, err
	}
	lineMap := BuildLineMap(staleSnap.Lines, currentLines)
	offset, err := validateUniformOffset(anchorLines, lineMap)
	if err != nil {
		return 0, err
	}
	if err := validateAdjacentContext(anchorLines, offset, lineMap, staleSnap.Lines, currentLines); err != nil {
		return 0, err
	}
	if err := validateSyntaxContextPreserved(canonical, resolved, offset, staleSnap.Lines, currentLines); err != nil {
		return 0, err
	}
	if offset != 0 {
		if err := checkUnshiftedMislanding(resolved, offset, currentLines); err != nil {
			return 0, err
		}
	}
	return offset, nil
}

func shiftResolvedAnchors(resolved []resolvedOp, offset, currentLineCount int) error {
	for i := range resolved {
		r := &resolved[i]
		if !opUsesLineAnchor(r.op) {
			continue
		}
		r.start += offset
		r.end += offset
		r.op.Start = r.start
		r.op.End = r.end
		if r.start < 1 || r.end > currentLineCount {
			return fmt.Errorf("remapped anchor %d..%d out of bounds for current file (%d lines)", r.start, r.end, currentLineCount)
		}
	}
	return nil
}

func checkSyntaxRegression(canonical, currentText string, afterLines []string, offset int) error {
	if offset == 0 {
		return nil
	}
	candidateText := formatLines(afterLines, false, false, strings.HasSuffix(currentText, "\n"))
	if ParsesCleanly(canonical, currentText) && !ParsesCleanly(canonical, candidateText) {
		return fmt.Errorf("guard 5 (syntax regression): remapped edit broke syntax cleanliness")
	}
	return nil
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
type anchorRun struct{ start, end int }

func lineFreq(lines []string) map[string]int {
	freq := make(map[string]int, len(lines))
	for _, l := range lines {
		freq[l]++
	}
	return freq
}

func anchorRuns(anchorLines []int) []anchorRun {
	var runs []anchorRun
	cur := anchorRun{start: anchorLines[0], end: anchorLines[0]}
	for _, a := range anchorLines[1:] {
		if a == cur.end+1 {
			cur.end = a
		} else {
			runs = append(runs, cur)
			cur = anchorRun{start: a, end: a}
		}
	}
	return append(runs, cur)
}

func neighborMaps(lineMap map[int]int, line, offset int) bool {
	m, ok := lineMap[line]
	return ok && m-line == offset
}

type adjacentContext struct {
	offset     int
	lineMap    map[int]int
	staleLines []string
	staleFreq  map[string]int
	currFreq   map[string]int
}

type runNeighbors struct {
	hasBefore bool
	hasAfter  bool
	beforeOK  bool
	afterOK   bool
	unique    bool
}

func isUniqueRun(r anchorRun, ctx adjacentContext) bool {
	for ln := r.start; ln <= r.end; ln++ {
		txt := ctx.staleLines[ln-1]
		if ctx.staleFreq[txt] != 1 || ctx.currFreq[txt] != 1 {
			return false
		}
	}
	return true
}

func runNeighborsFor(r anchorRun, ctx adjacentContext) runNeighbors {
	hasBefore := r.start > 1
	hasAfter := r.end < len(ctx.staleLines)
	unique := false
	if hasBefore || hasAfter {
		unique = isUniqueRun(r, ctx)
	}
	return runNeighbors{
		hasBefore: hasBefore,
		hasAfter:  hasAfter,
		beforeOK:  hasBefore && neighborMaps(ctx.lineMap, r.start-1, ctx.offset),
		afterOK:   hasAfter && neighborMaps(ctx.lineMap, r.end+1, ctx.offset),
		unique:    unique,
	}
}

func uniqueRunFails(n runNeighbors) bool {
	return n.unique && !n.beforeOK && !n.afterOK
}

func duplicateRunFails(n runNeighbors) bool {
	return !n.unique && ((n.hasBefore && !n.beforeOK) || (n.hasAfter && !n.afterOK))
}

func checkAnchorRun(r anchorRun, ctx adjacentContext) error {
	n := runNeighborsFor(r, ctx)
	if !n.hasBefore && !n.hasAfter {
		return nil
	}
	if uniqueRunFails(n) {
		return fmt.Errorf("guard 1 (adjacent context mismatch): neither neighbor of unique anchor run %d..%d maps with offset %+d", r.start, r.end, ctx.offset)
	}
	if duplicateRunFails(n) {
		return fmt.Errorf("guard 1 (adjacent context mismatch): duplicate anchor run %d..%d requires all existing neighbors to map with offset %+d", r.start, r.end, ctx.offset)
	}
	return nil
}

func validateAdjacentContext(anchorLines []int, offset int, lineMap map[int]int, staleLines, currentLines []string) error {
	ctx := adjacentContext{offset: offset, lineMap: lineMap, staleLines: staleLines, staleFreq: lineFreq(staleLines), currFreq: lineFreq(currentLines)}
	for _, r := range anchorRuns(anchorLines) {
		if err := checkAnchorRun(r, ctx); err != nil {
			return err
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
