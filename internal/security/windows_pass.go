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
	var candidates []string
	if mode != modeFull {
		// Parent already expanded PowerShell backtick-newline continuations across the full command.
		candidates = []string{cmd}
	} else {
		candidates = expandPSLineContinuations(cmd)
	}
	for _, candidate := range candidates {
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
		var noEscModes []bool
		switch mode {
		case modeWinNoEscape:
			noEscModes = []bool{true}
		case modeWin:
			noEscModes = []bool{false}
			if strings.Contains(candidate, `\"`) {
				noEscModes = append(noEscModes, true)
			}
		default:
			noEscModes = []bool{false}
			if bashParseFailed && strings.Contains(candidate, `\"`) {
				noEscModes = append(noEscModes, true)
			}
		}
		for _, winNoEscape := range noEscModes {
			if err := checkFallbackForkBomb(candidate, winNoEscape); err != nil {
				return err
			}
			segMode := candMode
			if winNoEscape {
				segMode = modeWinNoEscape
			}
			subMode := segMode
			if mode == modeFull {
				subMode = modeFull
			}
			if err := st.checkDblQuotedSubsts(candidate, depth, winNoEscape, subMode); err != nil {
				return err
			}
			segments := splitWindowsSegments(candidate, bashParseFailed, winNoEscape)
			for _, seg := range segments {
				if err := st.checkWindowsSegment(seg, depth, winNoEscape, segMode); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
