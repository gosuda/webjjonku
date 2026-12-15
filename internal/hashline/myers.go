package hashline

import "slices"

// DiffOpKind classifies an operation emitted by Myers line diff.
type DiffOpKind uint8

const (
	DiffEqual DiffOpKind = iota
	DiffDelete
	DiffInsert
)

// DiffOp represents a single line-level edit step between oldLines and newLines.
// OldLine and NewLine are 1-based line numbers when applicable (0 when unused).
type DiffOp struct {
	Kind    DiffOpKind
	OldLine int
	NewLine int
	Text    string
}

// MyersDiff computes an exact shortest edit script between oldLines and newLines
// using the O(ND) Myers algorithm over interned line IDs.
// If edit distance exceeds a high safety ceiling, it falls back to common
// prefix/suffix plus a bulk replace so pathological inputs remain bounded.
func MyersDiff(oldLines, newLines []string) []DiffOp {
	const safetyMaxD = 8192
	ops, ok := MyersDiffBounded(oldLines, newLines, safetyMaxD)
	if ok {
		return ops
	}
	return prefixSuffixDiff(oldLines, newLines)
}

// MyersDiffBounded computes a Myers line diff if the edit distance D is at most
// maxEdits. If D exceeds maxEdits, it returns (nil, false).
func MyersDiffBounded(oldLines, newLines []string, maxEdits int) ([]DiffOp, bool) {
	n := len(oldLines)
	m := len(newLines)
	if n == 0 && m == 0 {
		return nil, true
	}
	prefix, suffix := commonSpan(oldLines, newLines)
	aLen := n - prefix - suffix
	bLen := m - prefix - suffix
	if aLen == 0 && bLen == 0 {
		ops := make([]DiffOp, n)
		for i := range n {
			ops[i] = DiffOp{Kind: DiffEqual, OldLine: i + 1, NewLine: i + 1, Text: oldLines[i]}
		}
		return ops, true
	}
	aIDs, bIDs := internLines(oldLines[prefix:n-suffix], newLines[prefix:m-suffix])
	maxD := min(maxEdits, aLen+bLen)
	trace, foundD := myersTrace(aIDs, bIDs, maxD)
	if foundD < 0 {
		return nil, false
	}
	midRev := myersBacktrack(oldLines, newLines, prefix, suffix, trace, foundD)
	ops := make([]DiffOp, 0, prefix+len(midRev)+suffix)
	for i := range prefix {
		ops = append(ops, DiffOp{Kind: DiffEqual, OldLine: i + 1, NewLine: i + 1, Text: oldLines[i]})
	}
	for _, op := range slices.Backward(midRev) {
		ops = append(ops, op)
	}
	for i := range suffix {
		oldIdx := n - suffix + i
		newIdx := m - suffix + i
		ops = append(ops, DiffOp{Kind: DiffEqual, OldLine: oldIdx + 1, NewLine: newIdx + 1, Text: oldLines[oldIdx]})
	}
	return ops, true
}

func commonSpan(oldLines, newLines []string) (int, int) {
	n := len(oldLines)
	m := len(newLines)
	prefix := 0
	for prefix < n && prefix < m && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < n-prefix && suffix < m-prefix && oldLines[n-1-suffix] == newLines[m-1-suffix] {
		suffix++
	}
	return prefix, suffix
}

func myersTrace(aIDs, bIDs []int, maxD int) ([][]int, int) {
	offset := maxD
	v := make([]int, 2*maxD+1)
	trace := make([][]int, 0, min(maxD+1, 256))
	for d := 0; d <= maxD; d++ {
		snap := make([]int, 2*d+1)
		copy(snap, v[offset-d:offset+d+1])
		trace = append(trace, snap)
		if myersStep(aIDs, bIDs, v, offset, d) {
			return trace, d
		}
	}
	return trace, -1
}

func myersStep(aIDs, bIDs []int, v []int, offset, d int) bool {
	for k := -d; k <= d; k += 2 {
		x := myersNextX(v, offset, k, d)
		y := x - k
		x, y = myersSnake(aIDs, bIDs, x, y)
		v[offset+k] = x
		if x >= len(aIDs) && y >= len(bIDs) {
			return true
		}
	}
	return false
}

func myersNextX(v []int, offset, k, d int) int {
	if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
		return v[offset+k+1]
	}
	return v[offset+k-1] + 1
}

func myersSnake(aIDs, bIDs []int, x, y int) (int, int) {
	for x < len(aIDs) && y < len(bIDs) && aIDs[x] == bIDs[y] {
		x++
		y++
	}
	return x, y
}

func myersBacktrack(oldLines, newLines []string, prefix, suffix int, trace [][]int, foundD int) []DiffOp {
	aLen := len(oldLines) - prefix - suffix
	bLen := len(newLines) - prefix - suffix
	midRev := make([]DiffOp, 0, aLen+bLen)
	x := aLen
	y := bLen
	for d := foundD; d > 0; d-- {
		prev := trace[d]
		prevK := myersPrevK(prev, d, x-y)
		prevX := prev[prevK+d]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			midRev = append(midRev, DiffOp{Kind: DiffEqual, OldLine: prefix + x + 1, NewLine: prefix + y + 1, Text: oldLines[prefix+x]})
		}
		if x == prevX {
			y--
			midRev = append(midRev, DiffOp{Kind: DiffInsert, NewLine: prefix + y + 1, Text: newLines[prefix+y]})
		} else {
			x--
			midRev = append(midRev, DiffOp{Kind: DiffDelete, OldLine: prefix + x + 1, Text: oldLines[prefix+x]})
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		midRev = append(midRev, DiffOp{Kind: DiffEqual, OldLine: prefix + x + 1, NewLine: prefix + y + 1, Text: oldLines[prefix+x]})
	}
	return midRev
}

func myersPrevK(prev []int, d, k int) int {
	if k == -d || (k != d && prev[(k-1)+d] < prev[(k+1)+d]) {
		return k + 1
	}
	return k - 1
}

func internLines(a, b []string) ([]int, []int) {
	ids := make(map[string]int, len(a)+len(b))
	nextID := 1
	intern := func(s string) int {
		if id, ok := ids[s]; ok {
			return id
		}
		id := nextID
		nextID++
		ids[s] = id
		return id
	}
	aIDs := make([]int, len(a))
	for i, s := range a {
		aIDs[i] = intern(s)
	}
	bIDs := make([]int, len(b))
	for i, s := range b {
		bIDs[i] = intern(s)
	}
	return aIDs, bIDs
}

func prefixSuffixDiff(oldLines, newLines []string) []DiffOp {
	n := len(oldLines)
	m := len(newLines)
	prefix := 0
	for prefix < n && prefix < m && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < n-prefix && suffix < m-prefix &&
		oldLines[n-1-suffix] == newLines[m-1-suffix] {
		suffix++
	}

	ops := make([]DiffOp, 0, n+m)
	for i := range prefix {
		ops = append(ops, DiffOp{Kind: DiffEqual, OldLine: i + 1, NewLine: i + 1, Text: oldLines[i]})
	}
	for i := prefix; i < n-suffix; i++ {
		ops = append(ops, DiffOp{Kind: DiffDelete, OldLine: i + 1, Text: oldLines[i]})
	}
	for i := prefix; i < m-suffix; i++ {
		ops = append(ops, DiffOp{Kind: DiffInsert, NewLine: i + 1, Text: newLines[i]})
	}
	for i := range suffix {
		oldIdx := n - suffix + i
		newIdx := m - suffix + i
		ops = append(ops, DiffOp{Kind: DiffEqual, OldLine: oldIdx + 1, NewLine: newIdx + 1, Text: oldLines[oldIdx]})
	}
	return ops
}

// BuildLineMap maps 1-based line numbers in oldLines to 1-based line numbers in
// newLines for untouched equal runs from MyersDiff.
func BuildLineMap(oldLines, newLines []string) map[int]int {
	ops := MyersDiff(oldLines, newLines)
	lineMap := make(map[int]int, min(len(oldLines), len(newLines)))
	for _, op := range ops {
		if op.Kind == DiffEqual {
			lineMap[op.OldLine] = op.NewLine
		}
	}
	return lineMap
}

// BuildReverseLineMap maps 1-based line numbers in newLines back to 1-based
// line numbers in oldLines for untouched equal runs from MyersDiff.
func BuildReverseLineMap(oldLines, newLines []string) map[int]int {
	ops := MyersDiff(oldLines, newLines)
	rev := make(map[int]int, min(len(oldLines), len(newLines)))
	for _, op := range ops {
		if op.Kind == DiffEqual {
			rev[op.NewLine] = op.OldLine
		}
	}
	return rev
}

// CarriedSeenLines carries only unshifted unchanged previously-seen lines
// (oldLine == newLine) from oldLines to newLines using Myers diff bounded by
// CarryMaxEdits, falling back to common prefix plus equal-length suffix.
// If oldSeen is nil (unrestricted), all unshifted unchanged lines are carried.
func CarriedSeenLines(oldLines, newLines []string, oldSeen map[int]struct{}) map[int]struct{} {
	carried := make(map[int]struct{})
	ops, ok := MyersDiffBounded(oldLines, newLines, CarryMaxEdits)
	if ok {
		addCarriedOps(carried, ops, oldSeen)
		return carried
	}
	addCarriedFallback(carried, oldLines, newLines, oldSeen)
	return carried
}

func addCarriedOps(carried map[int]struct{}, ops []DiffOp, oldSeen map[int]struct{}) {
	for _, op := range ops {
		if op.Kind == DiffEqual && op.OldLine == op.NewLine {
			addCarried(carried, op.NewLine, oldSeen)
		}
	}
}

func addCarried(carried map[int]struct{}, line int, oldSeen map[int]struct{}) {
	if oldSeen == nil {
		carried[line] = struct{}{}
		return
	}
	if _, seen := oldSeen[line]; seen {
		carried[line] = struct{}{}
	}
}

func addCarriedFallback(carried map[int]struct{}, oldLines, newLines []string, oldSeen map[int]struct{}) {
	n := len(oldLines)
	m := len(newLines)
	prefix := 0
	for prefix < n && prefix < m && oldLines[prefix] == newLines[prefix] {
		addCarried(carried, prefix+1, oldSeen)
		prefix++
	}
	if n == m {
		for i := n - 1; i >= prefix && oldLines[i] == newLines[i]; i-- {
			addCarried(carried, i+1, oldSeen)
		}
	}
}
