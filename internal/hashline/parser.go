package hashline

import (
	"fmt"
	"strconv"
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

func finalizeBody(op *Operation) ([]string, error) {
	var warns []string
	hasPlus := false
	hasMinus := false
	hasBare := false
	allMinusAreBullets := true

	for _, row := range op.Lines {
		switch row[0] {
		case '+':
			hasPlus = true
		case '-':
			hasMinus = true
			if row != "-" && !strings.HasPrefix(row, "- ") {
				allMinusAreBullets = false
			}
		default:
			hasBare = true
		}
	}

	if hasBare {
		warns = append(warns, fmt.Sprintf("line %d: auto-piped bare non-prefixed body lines", op.LineNo))
	}
	if hasMinus {
		switch {
		case hasPlus:
			warns = append(warns, fmt.Sprintf("line %d: dropped unified-diff '-' rows inside %s", op.LineNo, op.Kind))
		case allMinusAreBullets:
			warns = append(warns, fmt.Sprintf("line %d: auto-piped Markdown bullet '-' rows inside %s", op.LineNo, op.Kind))
		default:
			return nil, &ParseError{
				Line:    op.LineNo,
				Code:    "MINUS_ROW_REJECTED",
				Message: "bare '-' rows are not allowed in Hashline v2; prefix literal '-' lines with '+' (e.g. '+- item')",
			}
		}
	}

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
	if len(out) == 0 {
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

func splitOpHeader(trimmed string) (string, string) {
	for _, verb := range []string{"PUT", "CUT", "REM", "MV"} {
		rest, ok := strings.CutPrefix(trimmed, verb)
		if ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t' || rest[0] == ':') {
			return verb, rest
		}
	}
	return "", ""
}

func parseOpHeader(verb, suffix string, lineNo int) (Operation, []string, error) {
	missing := suffix == "" || suffix[0] == ':'
	switch verb {
	case "REM":
		if suffix != "" {
			return Operation{}, nil, &ParseError{
				Line:    lineNo,
				Code:    "INVALID_REM",
				Message: "REM takes no arguments and no colon",
			}
		}
		return Operation{Kind: OpRem, LineNo: lineNo}, nil, nil
	case "MV":
		if missing {
			return Operation{}, nil, &ParseError{
				Line:    lineNo,
				Code:    "INVALID_MV",
				Message: "MV requires a destination path",
			}
		}
		dest, err := parseMoveDest(strings.TrimSpace(suffix), lineNo)
		if err != nil {
			return Operation{}, nil, err
		}
		return Operation{Kind: OpMove, MoveDest: dest, LineNo: lineNo}, nil, nil
	case "CUT":
		if missing {
			return Operation{}, nil, &ParseError{
				Line:    lineNo,
				Code:    "INVALID_CUT",
				Message: "CUT requires a line range or block anchor",
			}
		}
		return parseCutHeader(strings.TrimSpace(suffix), lineNo)
	default:
		if missing {
			return Operation{}, nil, &ParseError{
				Line:    lineNo,
				Code:    "INVALID_PUT",
				Message: "PUT requires a target range, block, or gap cursor",
			}
		}
		op, err := parsePutHeader(strings.TrimSpace(suffix), lineNo)
		return op, nil, err
	}
}

func parseMoveDest(rest string, lineNo int) (string, error) {
	if rest == "" {
		return "", &ParseError{
			Line:    lineNo,
			Code:    "INVALID_MV",
			Message: "MV destination path cannot be empty",
		}
	}
	if rest[0] == '"' || rest[0] == '\'' {
		quote := rest[0]
		var b strings.Builder
		escaped := false
		closed := false
		var endIdx int
		for i := 1; i < len(rest); i++ {
			c := rest[i]
			if escaped {
				b.WriteByte(c)
				escaped = false
				continue
			}
			if c == '\\' && quote == '"' {
				escaped = true
				continue
			}
			if c == quote {
				closed = true
				endIdx = i
				break
			}
			b.WriteByte(c)
		}
		if !closed || strings.TrimSpace(rest[endIdx+1:]) != "" {
			return "", &ParseError{
				Line:    lineNo,
				Code:    "INVALID_MV",
				Message: fmt.Sprintf("malformed quoted MV destination: %q", rest),
			}
		}
		dest := b.String()
		if dest == "" {
			return "", &ParseError{
				Line:    lineNo,
				Code:    "INVALID_MV",
				Message: "MV destination path cannot be empty",
			}
		}
		return dest, nil
	}
	if strings.ContainsAny(rest, " \t") {
		return "", &ParseError{
			Line:    lineNo,
			Code:    "INVALID_MV",
			Message: fmt.Sprintf("unquoted MV destination cannot contain spaces (wrap in quotes): %q", rest),
		}
	}
	return rest, nil
}

func parseCutHeader(rest string, lineNo int) (Operation, []string, error) {
	var warns []string
	if before, ok := strings.CutSuffix(rest, ":"); ok {
		rest = strings.TrimSpace(before)
		warns = append(warns, fmt.Sprintf("line %d: trailing ':' on CUT ignored (CUT is bodyless)", lineNo))
	}
	target, reg, err := parseRegisteredTarget("CUT", rest, lineNo)
	if err != nil {
		return Operation{}, nil, err
	}
	op, err := parseRangeOrBlock(target, reg, lineNo, OpCutRange, OpCutBlock)
	if err != nil {
		return Operation{}, nil, err
	}
	return op, warns, nil
}

func parseRegisteredTarget(verb, rest string, lineNo int) (string, string, error) {
	fields := strings.Fields(rest)
	if len(fields) == 0 || len(fields) > 2 {
		if verb == "CUT" {
			return "", "", &ParseError{
				Line:    lineNo,
				Code:    "INVALID_CUT",
				Message: fmt.Sprintf("invalid CUT syntax: %q", rest),
			}
		}
		return "", "", &ParseError{
			Line:    lineNo,
			Code:    "INVALID_PUT",
			Message: fmt.Sprintf("invalid PUT paste syntax: %q", rest),
		}
	}
	if len(fields) == 1 {
		return fields[0], "", nil
	}
	reg, err := parseRegisterName(fields[1], lineNo)
	if err != nil {
		return "", "", err
	}
	return fields[0], reg, nil
}

func parsePutHeader(rest string, lineNo int) (Operation, error) {
	if rest == "" {
		return Operation{}, &ParseError{
			Line:    lineNo,
			Code:    "INVALID_PUT",
			Message: "PUT requires a target",
		}
	}

	var reg string
	target, body := strings.CutSuffix(rest, ":")
	if body {
		target = strings.TrimSpace(target)
		if strings.ContainsAny(target, " \t") {
			return Operation{}, &ParseError{
				Line:    lineNo,
				Code:    "INVALID_PUT",
				Message: fmt.Sprintf("body-taking PUT cannot take extra arguments before ':': %q", rest),
			}
		}
	} else {
		var err error
		target, reg, err = parseRegisteredTarget("PUT", rest, lineNo)
		if err != nil {
			return Operation{}, err
		}
	}

	kind := func(inline, paste OpKind) OpKind {
		if body {
			return inline
		}
		return paste
	}
	op := Operation{Register: reg, LineNo: lineNo}
	switch {
	case target == ">$":
		op.Kind = kind(OpPutEOF, OpPasteEOF)
		return op, nil
	case strings.HasPrefix(target, "<"):
		op.Kind = kind(OpPutBefore, OpPasteBefore)
		target = target[1:]
	case strings.HasPrefix(target, ">"):
		var block bool
		target, block = strings.CutSuffix(target[1:], "*")
		if block {
			op.Kind = kind(OpPutAfterBlock, OpPasteAfterBlock)
		} else {
			op.Kind = kind(OpPutAfter, OpPasteAfter)
		}
	case !body && reg == "":
		return Operation{}, &ParseError{
			Line:    lineNo,
			Code:    "MISSING_COLON_OR_REGISTER",
			Message: fmt.Sprintf("PUT %s requires trailing ':' for inline body or @name register for paste", target),
		}
	default:
		return parseRangeOrBlock(target, reg, lineNo, kind(OpPutRange, OpPasteRange), kind(OpPutBlock, OpPasteBlock))
	}
	n, err := parsePositiveLine(target, lineNo)
	if err != nil {
		return Operation{}, err
	}
	op.Start, op.End = n, n
	return op, nil
}

func parseRangeOrBlock(target, reg string, lineNo int, rangeKind, blockKind OpKind) (Operation, error) {
	op := Operation{Register: reg, LineNo: lineNo}
	var err error
	if before, ok := strings.CutSuffix(target, "*"); ok {
		op.Kind = blockKind
		op.Start, err = parsePositiveLine(before, lineNo)
		op.End = op.Start
	} else {
		op.Kind = rangeKind
		op.Start, op.End, err = parseLineRange(target, lineNo)
	}
	if err != nil {
		return Operation{}, err
	}
	return op, nil
}

func parseRegisterName(tok string, lineNo int) (string, error) {
	if !strings.HasPrefix(tok, "@") {
		return "", &ParseError{
			Line:    lineNo,
			Code:    "INVALID_REGISTER",
			Message: fmt.Sprintf("register %q must start with '@'", tok),
		}
	}
	name := tok[1:]
	if len(name) == 0 || len(name) > 64 {
		return "", &ParseError{
			Line:    lineNo,
			Code:    "INVALID_REGISTER",
			Message: fmt.Sprintf("register name %q must be 1..64 characters", tok),
		}
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return "", &ParseError{
				Line:    lineNo,
				Code:    "INVALID_REGISTER",
				Message: fmt.Sprintf("register name %q contains invalid character %q", tok, c),
			}
		}
	}
	return name, nil
}

func parsePositiveLine(s string, lineNo int) (int, error) {
	if s == "" {
		return 0, &ParseError{
			Line:    lineNo,
			Code:    "INVALID_LINE_NUMBER",
			Message: "missing line number",
		}
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, &ParseError{
				Line:    lineNo,
				Code:    "INVALID_LINE_NUMBER",
				Message: fmt.Sprintf("invalid line number %q", s),
			}
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, &ParseError{
			Line:    lineNo,
			Code:    "INVALID_LINE_NUMBER",
			Message: fmt.Sprintf("line number %q must be >= 1", s),
		}
	}
	return n, nil
}

// parseLineRange parses N, N.=M, or lenient N-M, N..M, N…M.
func parseLineRange(s string, lineNo int) (int, int, error) {
	for _, sep := range []string{".=", "..", "\u2026", "-"} {
		if before, after, ok := strings.Cut(s, sep); ok {
			left := before
			right := after
			start, err := parsePositiveLine(left, lineNo)
			if err != nil {
				return 0, 0, err
			}
			end, err := parsePositiveLine(right, lineNo)
			if err != nil {
				return 0, 0, err
			}
			if end < start {
				return 0, 0, &ParseError{
					Line:    lineNo,
					Code:    "InvalidAbsoluteRange",
					Message: fmt.Sprintf("range end %d is less than start %d", end, start),
				}
			}
			if end-start+1 > MaxExpandedRangeLines {
				return 0, 0, &ParseError{
					Line:    lineNo,
					Code:    "RANGE_TOO_LARGE",
					Message: fmt.Sprintf("range span %d exceeds maximum %d lines", end-start+1, MaxExpandedRangeLines),
				}
			}
			return start, end, nil
		}
	}
	n, err := parsePositiveLine(s, lineNo)
	if err != nil {
		return 0, 0, err
	}
	return n, n, nil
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
