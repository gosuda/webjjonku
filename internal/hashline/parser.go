package hashline

import (
	"fmt"
	"strings"
)

// OpKind identifies a Hashline v2 section operation.
type OpKind uint8

const (
	OpPutRange OpKind = iota + 1
	OpPutBlock
	OpPutBefore
	OpPutAfter
	OpPutAfterBlock
	OpPutEOF
	OpCutRange
	OpCutBlock
	OpPasteBefore
	OpPasteAfter
	OpPasteAfterBlock
	OpPasteEOF
	OpPasteRange
	OpPasteBlock
	OpRem
	OpMove
)

// String returns a readable name for OpKind.
func (k OpKind) String() string {
	switch k {
	case OpPutRange:
		return "PUT range"
	case OpPutBlock:
		return "PUT block"
	case OpPutBefore:
		return "PUT before"
	case OpPutAfter:
		return "PUT after"
	case OpPutAfterBlock:
		return "PUT after-block"
	case OpPutEOF:
		return "PUT EOF"
	case OpCutRange:
		return "CUT range"
	case OpCutBlock:
		return "CUT block"
	case OpPasteBefore:
		return "PUT paste-before"
	case OpPasteAfter:
		return "PUT paste-after"
	case OpPasteAfterBlock:
		return "PUT paste-after-block"
	case OpPasteEOF:
		return "PUT paste-EOF"
	case OpPasteRange:
		return "PUT paste-range"
	case OpPasteBlock:
		return "PUT paste-block"
	case OpRem:
		return "REM"
	case OpMove:
		return "MV"
	default:
		return "UNKNOWN"
	}
}

// TakesBody reports whether an operation accepts payload rows.
func (k OpKind) TakesBody() bool {
	switch k {
	case OpPutRange, OpPutBlock, OpPutBefore, OpPutAfter, OpPutAfterBlock, OpPutEOF:
		return true
	default:
		return false
	}
}

// Operation is a single parsed Hashline v2 directive inside a file section.
type Operation struct {
	Kind     OpKind
	Start    int
	End      int
	Register string // named register without leading '@' (empty for anonymous)
	MoveDest string
	Lines    []string
	LineNo   int
}

// NewFileTag is the special section tag used to create a new file inside an edit patch ([PATH#NEW]).
const NewFileTag = "NEW"

// Section groups operations targeting a single [PATH#4HEX] or [PATH#NEW] file header.
type Section struct {
	Path   string
	Tag    string
	IsNew  bool
	Ops    []Operation
	LineNo int
}

// Patch is the result of ParsePatch.
type Patch struct {
	Sections []Section
	Warnings []string
	Aborted  bool
}

// ParseError reports a structured syntax or semantic validation failure during ParsePatch.
type ParseError struct {
	Line    int
	Code    string
	Message string
}

func (e *ParseError) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("hashline parse error at line %d (%s): %s", e.Line, e.Code, e.Message)
	}
	return fmt.Sprintf("hashline parse error (%s): %s", e.Code, e.Message)
}

// ParsePatch tokenizes and parses a Hashline v2 patch string.
func ParsePatch(input string) (*Patch, error) {
	if strings.IndexByte(input, 0) >= 0 {
		return nil, &ParseError{
			Code:    "NUL_BYTE",
			Message: "patch input must not contain NUL bytes",
		}
	}
	input = strings.TrimPrefix(input, "\xef\xbb\xbf")
	input = strings.ReplaceAll(input, "\r\n", "\n")

	var rawLines []string
	if input != "" {
		rawLines = strings.Split(input, "\n")
		// Drop a single trailing empty element produced by a final newline.
		if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
			rawLines = rawLines[:len(rawLines)-1]
		}
	}

	patch := &Patch{}
	var curSec *Section
	var curOp *Operation
	flushOp := func() error {
		if curOp == nil {
			return nil
		}
		warns, err := finalizeBody(curOp)
		if err != nil {
			return err
		}
		patch.Warnings = append(patch.Warnings, warns...)
		curSec.Ops = append(curSec.Ops, *curOp)
		curOp = nil
		return nil
	}

	flushSection := func() error {
		if err := flushOp(); err != nil {
			return err
		}
		if curSec == nil {
			return nil
		}
		warns, err := validateAndNormalizeSection(curSec)
		if err != nil {
			return err
		}
		patch.Warnings = append(patch.Warnings, warns...)
		patch.Sections = append(patch.Sections, *curSec)
		curSec = nil
		return nil
	}

	for idx, raw := range rawLines {
		lineNo := idx + 1
		line := strings.TrimSuffix(raw, "\r")
		trimmed := strings.TrimSpace(line)

		if curOp != nil && len(line) > 0 && (line[0] == '+' || line[0] == '-') {
			curOp.Lines = append(curOp.Lines, line)
			continue
		}

		// Envelopes: *** Begin Patch, *** End Patch, *** Abort
		if trimmed == "*** Begin Patch" {
			if curSec == nil && curOp == nil {
				continue
			}
		}
		if trimmed == "*** End Patch" {
			if err := flushSection(); err != nil {
				return nil, err
			}
			return patch, nil
		}
		if trimmed == "*** Abort" {
			patch.Sections = nil
			patch.Warnings = nil
			patch.Aborted = true
			return patch, nil
		}

		// Blank lines outside '+' payload rows act as separators.
		if trimmed == "" {
			continue
		}

		// Inside an active body op, lines with leading space/tab are bare body rows
		// and must never be interpreted as section/op directives.
		indentedBody := curOp != nil && (line[0] == ' ' || line[0] == '\t')
		if !indentedBody {
			path, tag, header, err := tryParseSectionHeader(trimmed, lineNo)
			if err != nil {
				return nil, err
			}
			if header {
				if err := flushSection(); err != nil {
					return nil, err
				}
				curSec = &Section{Path: path, Tag: tag, IsNew: tag == NewFileTag, LineNo: lineNo}
				continue
			}
			if curSec == nil {
				return nil, &ParseError{
					Line:    lineNo,
					Code:    "EXPECTED_SECTION_HEADER",
					Message: fmt.Sprintf("expected [PATH#4HEX] section header, got %q", trimmed),
				}
			}
		}

		verb, suffix := splitOpHeader(trimmed)
		if !indentedBody && verb != "" {
			op, warns, err := parseOpHeader(verb, suffix, lineNo)
			if err != nil {
				return nil, err
			}
			if err := flushOp(); err != nil {
				return nil, err
			}
			patch.Warnings = append(patch.Warnings, warns...)
			if op.Kind.TakesBody() {
				opCopy := op
				opCopy.Lines = []string{}
				curOp = &opCopy
			} else {
				curSec.Ops = append(curSec.Ops, op)
			}
			continue
		}
		if curOp == nil {
			return nil, &ParseError{
				Line:    lineNo,
				Code:    "UNEXPECTED_LINE",
				Message: fmt.Sprintf("expected operation directive or section header, got %q", trimmed),
			}
		}
		if verb != "" || strings.HasPrefix(trimmed, "[") && (strings.Contains(trimmed, "#") || strings.HasSuffix(trimmed, "]")) {
			return nil, &ParseError{
				Line:    lineNo,
				Code:    "HEADER_SHAPED_BODY",
				Message: fmt.Sprintf("malformed header-shaped line inside active %s body: %q", curOp.Kind, trimmed),
			}
		}
		curOp.Lines = append(curOp.Lines, line)
	}

	if err := flushSection(); err != nil {
		return nil, err
	}
	return patch, nil
}

type bodyPrefixes struct {
	plus        bool
	minus       bool
	bare        bool
	bulletMinus bool
}

func classifyBodyPrefixes(rows []string) bodyPrefixes {
	p := bodyPrefixes{bulletMinus: true}
	for _, row := range rows {
		switch row[0] {
		case '+':
			p.plus = true
		case '-':
			p.minus = true
			if row != "-" && !strings.HasPrefix(row, "- ") {
				p.bulletMinus = false
			}
		default:
			p.bare = true
		}
	}
	return p
}

func minusRowWarning(op *Operation, p bodyPrefixes) (string, error) {
	if !p.minus {
		return "", nil
	}
	if p.plus {
		return fmt.Sprintf("line %d: dropped unified-diff '-' rows inside %s", op.LineNo, op.Kind), nil
	}
	if p.bulletMinus {
		return fmt.Sprintf("line %d: auto-piped Markdown bullet '-' rows inside %s", op.LineNo, op.Kind), nil
	}
	return "", &ParseError{
		Line:    op.LineNo,
		Code:    "MINUS_ROW_REJECTED",
		Message: "bare '-' rows are not allowed in Hashline v2; prefix literal '-' lines with '+' (e.g. '+- item')",
	}
}

func stripBodyPrefixes(op *Operation, hasPlus bool) {
	out := op.Lines[:0]
	for _, row := range op.Lines {
		switch row[0] {
		case '+':
			row = row[1:]
		case '-':
			if hasPlus {
				continue
			}
		}
		out = append(out, row)
	}
	clear(op.Lines[len(out):])
	op.Lines = out
}

func finalizeBody(op *Operation) ([]string, error) {
	p := classifyBodyPrefixes(op.Lines)
	var warns []string
	if p.bare {
		warns = append(warns, fmt.Sprintf("line %d: auto-piped bare non-prefixed body lines", op.LineNo))
	}
	warning, err := minusRowWarning(op, p)
	if err != nil {
		return nil, err
	}
	if warning != "" {
		warns = append(warns, warning)
	}
	stripBodyPrefixes(op, p.plus)
	if len(op.Lines) == 0 {
		switch op.Kind {
		case OpPutRange, OpPutBlock:
			warns = append(warns, fmt.Sprintf("line %d: empty %s converted to delete", op.LineNo, op.Kind))
		default:
			return nil, &ParseError{
				Line:    op.LineNo,
				Code:    "EMPTY_INSERT",
				Message: fmt.Sprintf("%s requires at least one payload row", op.Kind),
			}
		}
	}
	return warns, nil
}

// tryParseSectionHeader parses [PATH#4HEX] or [PATH#NEW].
// Returns (path, tag, true, nil) when valid, ("", "", false, err) when it is
// clearly a malformed section header (e.g. orphan ']' or bad hex tag), or
// ("", "", false, nil) when not a section header.
func tryParseSectionHeader(trimmed string, lineNo int) (string, string, bool, error) {
	if !strings.HasPrefix(trimmed, "[") || !strings.HasSuffix(trimmed, "]") {
		return "", "", false, nil
	}
	inner := trimmed[1 : len(trimmed)-1]
	hashIdx := strings.LastIndexByte(inner, '#')
	if hashIdx < 0 {
		return "", "", false, nil
	}

	pathPart := inner[:hashIdx]
	tagPart := inner[hashIdx+1:]

	isNew := strings.EqualFold(tagPart, NewFileTag)
	if !isNew && !isFourHexDigits(tagPart) {
		// If pathPart looks like a file path or tagPart looks like a hex attempt, reject as malformed header.
		if len(tagPart) > 0 && isHexish(tagPart) {
			return "", "", false, &ParseError{
				Line:    lineNo,
				Code:    "INVALID_SECTION_TAG",
				Message: fmt.Sprintf("section header tag %q must be 4 hex digits or NEW", tagPart),
			}
		}
		return "", "", false, nil
	}

	if pathPart == "" {
		return "", "", false, &ParseError{
			Line:    lineNo,
			Code:    "EMPTY_SECTION_PATH",
			Message: "section header path cannot be empty",
		}
	}
	if headerPathHasOrphanBracket(pathPart) {
		return "", "", false, &ParseError{
			Line:    lineNo,
			Code:    "ORPHAN_BRACKET",
			Message: fmt.Sprintf("section header path %q has unbalanced brackets", pathPart),
		}
	}

	if isNew {
		return pathPart, NewFileTag, true, nil
	}
	return pathPart, strings.ToUpper(tagPart), true, nil
}

func headerPathHasOrphanBracket(path string) bool {
	depth := 0
	for i := 0; i < len(path); i++ {
		switch path[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth < 0 {
				return true
			}
		}
	}
	return depth != 0
}

func isFourHexDigits(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := range 4 {
		if !isHexDigit(s[i]) {
			return false
		}
	}
	return true
}

func isHexish(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func validateAndNormalizeSection(sec *Section) ([]string, error) {
	var warns []string
	if sec.IsNew {
		for _, op := range sec.Ops {
			switch op.Kind {
			case OpPutEOF, OpPasteEOF:
				continue
			case OpPutBefore, OpPasteBefore:
				if op.Start == 1 {
					continue
				}
			}
			return nil, &ParseError{
				Line:    op.LineNo,
				Code:    "NEW_FILE_INVALID_OP",
				Message: fmt.Sprintf("[PATH#NEW] only allows PUT >$:, PUT >$ @reg, or PUT <1: operations, found %s", op.Kind),
			}
		}
		return warns, nil
	}

	hasRem := false
	moveCount := 0

	for _, op := range sec.Ops {
		switch op.Kind {
		case OpRem:
			if hasRem {
				return nil, &ParseError{
					Line:    op.LineNo,
					Code:    "DUPLICATE_REM",
					Message: "multiple REM operations in the same section",
				}
			}
			hasRem = true
		case OpMove:
			moveCount++
			if moveCount > 1 {
				return nil, &ParseError{
					Line:    op.LineNo,
					Code:    "DUPLICATE_MV",
					Message: "multiple MV operations in the same section",
				}
			}
		}
	}

	if hasRem {
		for _, op := range sec.Ops {
			if op.Kind != OpRem && op.Kind != OpCutRange && op.Kind != OpCutBlock {
				return nil, &ParseError{
					Line:    op.LineNo,
					Code:    "REM_INCOMPATIBLE_OP",
					Message: fmt.Sprintf("REM only allows bodyless CUT operations in the same section, found %s", op.Kind),
				}
			}
		}
	}

	// Coalesce exact-duplicate range hunks (PUT N.=M: / PUT N.=M @reg) to the last hunk
	// with a warning, and hard-fail on partial overlaps among concrete range ops.
	type rangeKey struct{ start, end int }
	lastRangeIdx := make(map[rangeKey]int)
	dupRemove := make(map[int]bool)

	for i, op := range sec.Ops {
		if op.Kind != OpPutRange && op.Kind != OpPasteRange && op.Kind != OpCutRange {
			continue
		}
		k := rangeKey{op.Start, op.End}
		if prevIdx, exists := lastRangeIdx[k]; exists {
			prevOp := sec.Ops[prevIdx]
			// Coalesce exact duplicate PUT/paste range hunks to the last hunk.
			if (prevOp.Kind == OpPutRange || prevOp.Kind == OpPasteRange) &&
				(op.Kind == OpPutRange || op.Kind == OpPasteRange) {
				dupRemove[prevIdx] = true
				warns = append(warns, fmt.Sprintf("line %d: duplicate range %d.=%d coalesced to last hunk", op.LineNo, op.Start, op.End))
				lastRangeIdx[k] = i
				continue
			}
			return nil, &ParseError{
				Line:    op.LineNo,
				Code:    "OVERLAPPING_RANGE",
				Message: fmt.Sprintf("conflicting operations on range %d.=%d", op.Start, op.End),
			}
		}
		lastRangeIdx[k] = i
	}

	if len(dupRemove) > 0 {
		filtered := make([]Operation, 0, len(sec.Ops)-len(dupRemove))
		for i, op := range sec.Ops {
			if !dupRemove[i] {
				filtered = append(filtered, op)
			}
		}
		sec.Ops = filtered
	}

	// Check for partial overlaps among remaining concrete range ops.
	type span struct {
		start, end int
		lineNo     int
	}
	var spans []span
	for _, op := range sec.Ops {
		if op.Kind == OpPutRange || op.Kind == OpPasteRange || op.Kind == OpCutRange {
			for _, prev := range spans {
				if op.Start <= prev.end && prev.start <= op.End {
					return nil, &ParseError{
						Line:    op.LineNo,
						Code:    "OVERLAPPING_RANGE",
						Message: fmt.Sprintf("range %d.=%d overlaps with range %d.=%d", op.Start, op.End, prev.start, prev.end),
					}
				}
			}
			spans = append(spans, span{start: op.Start, end: op.End, lineNo: op.LineNo})
		}
	}

	return warns, nil
}
