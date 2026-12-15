package hashline

import (
	"fmt"
	"strconv"
	"strings"
)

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
