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

	// Trim common prefix and suffix first to shrink the DP problem.
	prefix := 0
	for prefix < n && prefix < m && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < n-prefix && suffix < m-prefix &&
		oldLines[n-1-suffix] == newLines[m-1-suffix] {
		suffix++
	}

	aLen := n - prefix - suffix
	bLen := m - prefix - suffix
	if aLen == 0 && bLen == 0 {
		ops := make([]DiffOp, n)
		for i := range n {
			ops[i] = DiffOp{Kind: DiffEqual, OldLine: i + 1, NewLine: i + 1, Text: oldLines[i]}
		}
		return ops, true
	}

	// Intern middle slice lines to compact integer IDs for fast comparison.
	aIDs, bIDs := internLines(oldLines[prefix:n-suffix], newLines[prefix:m-suffix])

	maxD := min(maxEdits, aLen+bLen)
	offset := maxD
	vSize := 2*maxD + 1
	v := make([]int, vSize)
	trace := make([][]int, 0, min(maxD+1, 256))

	foundD := -1
	for d := 0; d <= maxD; d++ {
		snap := make([]int, 2*d+1)
		copy(snap, v[offset-d:offset+d+1])
		trace = append(trace, snap)

		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < aLen && y < bLen && aIDs[x] == bIDs[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= aLen && y >= bLen {
				foundD = d
				break
			}
		}
		if foundD >= 0 {
			break
		}
	}

	if foundD < 0 {
		return nil, false
	}

	// Backtrack middle edits in reverse order.
	midRev := make([]DiffOp, 0, aLen+bLen)
	x := aLen
	y := bLen
	for d := foundD; d > 0; d-- {
		prev := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && prev[(k-1)+d] < prev[(k+1)+d]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := prev[prevK+d]
		prevY := prevX - prevK

		for x > prevX && y > prevY {
			x--
			y--
			midRev = append(midRev, DiffOp{
				Kind:    DiffEqual,
				OldLine: prefix + x + 1,
				NewLine: prefix + y + 1,
				Text:    oldLines[prefix+x],
			})
		}

		if x == prevX {
			y--
			midRev = append(midRev, DiffOp{
				Kind:    DiffInsert,
				NewLine: prefix + y + 1,
				Text:    newLines[prefix+y],
			})
		} else {
			x--
			midRev = append(midRev, DiffOp{
				Kind:    DiffDelete,
				OldLine: prefix + x + 1,
				Text:    oldLines[prefix+x],
			})
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		midRev = append(midRev, DiffOp{
			Kind:    DiffEqual,
			OldLine: prefix + x + 1,
			NewLine: prefix + y + 1,
			Text:    oldLines[prefix+x],
		})
	}

	ops := make([]DiffOp, 0, prefix+len(midRev)+suffix)
	for i := range prefix {
		ops = append(ops, DiffOp{
			Kind:    DiffEqual,
			OldLine: i + 1,
			NewLine: i + 1,
			Text:    oldLines[i],
		})
	}
	for _, m := range slices.Backward(midRev) {
		ops = append(ops, m)
	}
	for i := range suffix {
		oldIdx := n - suffix + i
		newIdx := m - suffix + i
		ops = append(ops, DiffOp{
			Kind:    DiffEqual,
			OldLine: oldIdx + 1,
			NewLine: newIdx + 1,
			Text:    oldLines[oldIdx],
		})
	}
	return ops, true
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
		for _, op := range ops {
			if op.Kind == DiffEqual && op.OldLine == op.NewLine {
				if oldSeen == nil {
					carried[op.NewLine] = struct{}{}
				} else if _, seen := oldSeen[op.OldLine]; seen {
					carried[op.NewLine] = struct{}{}
				}
			}
		}
		return carried
	}

	// Fallback when edit distance exceeds CarryMaxEdits: common prefix + equal-length suffix.
	n := len(oldLines)
	m := len(newLines)
	prefix := 0
	for prefix < n && prefix < m && oldLines[prefix] == newLines[prefix] {
		lineNum := prefix + 1
		if oldSeen == nil {
			carried[lineNum] = struct{}{}
		} else if _, seen := oldSeen[lineNum]; seen {
			carried[lineNum] = struct{}{}
		}
		prefix++
	}
	if n == m {
		for i := n - 1; i >= prefix && oldLines[i] == newLines[i]; i-- {
			lineNum := i + 1
			if oldSeen == nil {
				carried[lineNum] = struct{}{}
			} else if _, seen := oldSeen[lineNum]; seen {
				carried[lineNum] = struct{}{}
			}
		}
	}
	return carried
}
