package lsp

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
)

var (
	symbolOccurrenceRe = regexp.MustCompile(`^(.+)#(\d+)$`)
	symbolIdentifierRe = regexp.MustCompile(`^[$A-Za-z_][\w$]*$`)
)

// ParseSymbolSpec parses "symbol" or "symbol#N" into (symbol, occurrence).
// Greedy matching ensures "#priv#2" parses as ("#priv", 2).
// An occurrence < 1 is rejected.
func ParseSymbolSpec(symbolSpec string) (symbol string, occurrence int, err error) {
	if symbolSpec == "" {
		return "", 1, nil
	}
	matches := symbolOccurrenceRe.FindStringSubmatch(symbolSpec)
	if len(matches) == 3 {
		occ, convErr := strconv.Atoi(matches[2])
		if convErr != nil || occ < 1 {
			return "", 0, fmt.Errorf("invalid symbol occurrence in %q: must be >= 1", symbolSpec)
		}
		return matches[1], occ, nil
	}
	return symbolSpec, 1, nil
}

// ResolveSymbolUTF16 resolves symbolSpec (or the first non-whitespace rune when
// symbolSpec is empty) on lineText to a 0-based UTF-16 code unit offset.
func ResolveSymbolUTF16(lineText, symbolSpec string) (int, error) {
	if symbolSpec == "" {
		col := 0
		for _, r := range lineText {
			if !unicode.IsSpace(r) {
				return col, nil
			}
			col += runeUTF16Len(r)
		}
		return 0, nil
	}

	symbol, occurrence, err := ParseSymbolSpec(symbolSpec)
	if err != nil {
		return 0, err
	}

	matches := findLineMatchesUTF16(lineText, symbol, false)
	if len(matches) == 0 {
		matches = findLineMatchesUTF16(lineText, symbol, true)
	}
	if len(matches) < occurrence {
		return 0, fmt.Errorf("symbol %q occurrence #%d not found on line (found %d)", symbol, occurrence, len(matches))
	}
	return matches[occurrence-1], nil
}

// FindSymbolInFile searches content for symbolSpec when a line number is omitted
// and returns a 1-based line number and 0-based UTF-16 code unit column.
func FindSymbolInFile(content, symbolSpec string) (line1 int, utf16Col int, err error) {
	lines := splitLines(content)
	if len(lines) == 0 {
		return 0, 0, errors.New("file content is empty")
	}
	if symbolSpec == "" {
		for idx, line := range lines {
			if strings.TrimSpace(line) != "" {
				col, colErr := ResolveSymbolUTF16(line, "")
				return idx + 1, col, colErr
			}
		}
		return 1, 0, nil
	}

	symbol, occurrence, err := ParseSymbolSpec(symbolSpec)
	if err != nil {
		return 0, 0, err
	}

	type fileMatch struct {
		line1 int
		col   int
	}
	collect := func(caseInsensitive bool) []fileMatch {
		var out []fileMatch
		for idx, line := range lines {
			cols := findLineMatchesUTF16(line, symbol, caseInsensitive)
			for _, col := range cols {
				out = append(out, fileMatch{line1: idx + 1, col: col})
			}
		}
		return out
	}

	matches := collect(false)
	if len(matches) == 0 {
		matches = collect(true)
	}
	if len(matches) < occurrence {
		return 0, 0, fmt.Errorf("symbol %q occurrence #%d not found in file (found %d)", symbol, occurrence, len(matches))
	}
	target := matches[occurrence-1]
	return target.line1, target.col, nil
}

func findLineMatchesUTF16(lineText, symbol string, caseInsensitive bool) []int {
	if symbol == "" {
		return nil
	}
	lineRunes := []rune(lineText)
	symRunes := []rune(symbol)
	if len(symRunes) == 0 || len(symRunes) > len(lineRunes) {
		return nil
	}

	utf16Prefix := make([]int, len(lineRunes)+1)
	for i, r := range lineRunes {
		utf16Prefix[i+1] = utf16Prefix[i] + runeUTF16Len(r)
	}

	requireBounds := symbolIdentifierRe.MatchString(symbol)
	var matches []int

	for i := 0; i <= len(lineRunes)-len(symRunes); {
		if runesMatchAt(lineRunes, i, symRunes, caseInsensitive) {
			if !requireBounds || hasIdentifierBoundaries(lineRunes, i, i+len(symRunes)) {
				matches = append(matches, utf16Prefix[i])
				i += len(symRunes)
				continue
			}
		}
		i++
	}
	return matches
}

func runesMatchAt(haystack []rune, offset int, needle []rune, caseInsensitive bool) bool {
	if !caseInsensitive {
		for j, nr := range needle {
			if haystack[offset+j] != nr {
				return false
			}
		}
		return true
	}
	for j, nr := range needle {
		if unicode.ToLower(haystack[offset+j]) != unicode.ToLower(nr) {
			return false
		}
	}
	return true
}

func hasIdentifierBoundaries(runes []rune, start, end int) bool {
	if start > 0 && isIdentRune(runes[start-1]) {
		return false
	}
	if end < len(runes) && isIdentRune(runes[end]) {
		return false
	}
	return true
}

func isIdentRune(r rune) bool {
	return (r >= 'A' && r <= 'Z') ||
		(r >= 'a' && r <= 'z') ||
		(r >= '0' && r <= '9') ||
		r == '_' ||
		r == '$'
}

func runeUTF16Len(r rune) int {
	n := utf16.RuneLen(r)
	if n < 0 {
		return 1
	}
	return n
}

// utf16ColToByteOffset converts a 0-based UTF-16 code unit offset within line
// to a UTF-8 byte offset clamped to [0, len(line)].
func utf16ColToByteOffset(line string, utf16Col int) int {
	if utf16Col <= 0 {
		return 0
	}
	units := 0
	for byteIdx, r := range line {
		if units >= utf16Col {
			return byteIdx
		}
		units += runeUTF16Len(r)
	}
	return len(line)
}

func splitLines(content string) []string {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	return strings.Split(normalized, "\n")
}
