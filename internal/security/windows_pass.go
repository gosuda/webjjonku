package security

import (
	"regexp"
	"strings"
)

var (
	// Fallback fork-bomb detectors for malformed shell lines that fail Bash AST parsing
	// (e.g. `echo "C:\Windows\" && :(){ :|:& };:` or `:(){ :& :; };:`).
	fallbackForkBombPipeRE = regexp.MustCompile(`(?:^|[\s;|&(` + "`" + `])(?:function\s+)?([a-zA-Z_][a-zA-Z0-9_-]*|:)\s*(?:\(\s*\))?\s*[\{\(]\s*([a-zA-Z_][a-zA-Z0-9_-]*|:)\s*\|&?\s*([a-zA-Z_][a-zA-Z0-9_-]*|:)\s*(?:&|;)?\s*;?\s*[\}\)]`)
	fallbackForkBombBgRE   = regexp.MustCompile(`(?:^|[\s;|&(` + "`" + `])(?:function\s+)?([a-zA-Z_][a-zA-Z0-9_-]*|:)\s*(?:\(\s*\))?\s*[\{\(]\s*([a-zA-Z_][a-zA-Z0-9_-]*|:)\s*&\s*([a-zA-Z_][a-zA-Z0-9_-]*|:)\s*(?:&|;)?\s*;?\s*[\}\)]`)
)

var winLeadingKeywords = map[string]bool{
	"!":      true,
	"if":     true,
	"then":   true,
	"else":   true,
	"elif":   true,
	"do":     true,
	"while":  true,
	"until":  true,
	"time":   true,
	"coproc": true,
	"{":      true,
	"}":      true,
	"fi":     true,
	"done":   true,
	"esac":   true,
	"[[":     true,
	"]]":     true,
}

var winCoprocStarters = map[string]bool{
	"{": true, "if": true, "while": true, "until": true,
	"for": true, "select": true, "[[": true, "case": true,
}

func containsFoldASCII(s, needle string) bool {
	if len(needle) == 0 || len(s) < len(needle) {
		return false
	}
	for i := 0; i <= len(s)-len(needle); i++ {
		if strings.EqualFold(s[i:i+len(needle)], needle) {
			return true
		}
	}
	return false
}

func (st *checkState) checkWindowsPass(cmd string, depth int, bashParseFailed bool, mode checkMode) error {
	for _, candidate := range windowsPassCandidates(cmd, mode) {
		if err := st.checkWindowsPassCandidate(candidate, depth, bashParseFailed, mode); err != nil {
			return err
		}
	}
	return nil
}

func windowsPassCandidates(cmd string, mode checkMode) []string {
	if mode != modeFull {
		// Parent already expanded PowerShell backtick-newline continuations across the full command.
		return []string{cmd}
	}
	return expandPSLineContinuations(cmd)
}

func windowsPassEscapeModes(candidate string, bashParseFailed bool, mode checkMode) []bool {
	switch mode {
	case modeWinNoEscape:
		return []bool{true}
	case modeWin:
		noEscModes := []bool{false}
		if strings.Contains(candidate, `\"`) {
			noEscModes = append(noEscModes, true)
		}
		return noEscModes
	default:
		noEscModes := []bool{false}
		if bashParseFailed && strings.Contains(candidate, `\"`) {
			noEscModes = append(noEscModes, true)
		}
		return noEscModes
	}
}

func (st *checkState) checkWindowsPassCandidate(candidate string, depth int, bashParseFailed bool, mode checkMode) error {
	// Windows-pass segments keep recursive cmd/pwsh checks in Windows mode so nested
	// backtick-newline or escaped-quote chains do not fan out into repeated 5-dialect Bash parses.
	// Any inner POSIX shell (sh/bash/eval/env -S) still re-enters modeFull.
	candMode := mode
	if candMode == modeFull {
		candMode = modeWin
	}
	if err := st.checkOuterCmdNestedQuotes(candidate, depth, bashParseFailed, candMode); err != nil {
		return err
	}
	for _, winNoEscape := range windowsPassEscapeModes(candidate, bashParseFailed, mode) {
		segMode := candMode
		if winNoEscape {
			segMode = modeWinNoEscape
		}
		subMode := segMode
		if mode == modeFull {
			subMode = modeFull
		}
		pass := windowsPassEscapePass{
			candidate:       candidate,
			depth:           depth,
			bashParseFailed: bashParseFailed,
			segMode:         segMode,
			subMode:         subMode,
			winNoEscape:     winNoEscape,
		}
		if err := st.checkWindowsPassEscape(pass); err != nil {
			return err
		}
	}
	return nil
}

type windowsPassEscapePass struct {
	candidate       string
	depth           int
	bashParseFailed bool
	segMode         checkMode
	subMode         checkMode
	winNoEscape     bool
}

func (st *checkState) checkWindowsPassEscape(pass windowsPassEscapePass) error {
	if err := checkFallbackForkBomb(pass.candidate, pass.winNoEscape); err != nil {
		return err
	}
	if err := st.checkDblQuotedSubsts(pass.candidate, pass.depth, pass.winNoEscape, pass.subMode); err != nil {
		return err
	}
	for _, seg := range splitWindowsSegments(pass.candidate, pass.bashParseFailed, pass.winNoEscape) {
		if err := st.checkWindowsSegment(seg, pass.depth, pass.winNoEscape, pass.segMode); err != nil {
			return err
		}
	}
	return nil
}
