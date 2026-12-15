package security

import (
	"strings"
)

func skipEnvFlags(args []decodedArg, start int) (int, []string) {
	var payloads []string
	i := start
	for i < len(args) {
		tok := args[i].posix
		if tok == "--" {
			i++
			break
		}
		if tok == "-" {
			i++
			continue
		}
		if tok == "--split-string" && i+1 < len(args) {
			payloads = append(payloads, args[i+1].posix)
			i += 2
			continue
		}
		if rest, ok := strings.CutPrefix(tok, "--split-string="); ok {
			payloads = append(payloads, rest)
			i++
			continue
		}
		if strings.HasPrefix(tok, "--") {
			i += longFlagAdvance(tok, envValueFlags)
			continue
		}
		if strings.HasPrefix(tok, "-") && len(tok) > 1 {
			advance, payload, hasPayload := envShortFlagAdvance(args, i, tok)
			if hasPayload {
				payloads = append(payloads, payload)
			}
			i += advance
			continue
		}
		if isEnvAssignment(args[i].raw) || isEnvAssignment(tok) {
			i++
			continue
		}
		break
	}
	return min(i, len(args)), payloads
}

func envShortFlagAdvance(args []decodedArg, i int, tok string) (int, string, bool) {
	for k := 1; k < len(tok); k++ {
		if tok[k] == 'S' {
			if rest := tok[k+1:]; rest != "" {
				return 1, rest, true
			}
			if i+1 < len(args) {
				return 2, args[i+1].posix, true
			}
			return 1, "", false
		}
		if envValueFlags["-"+string(tok[k])] {
			if k == len(tok)-1 {
				return 2, "", false
			}
			return 1, "", false
		}
	}
	return 1, "", false
}

func longFlagAdvance(tok string, valueFlags map[string]bool) int {
	if valueFlags[tok] {
		return 2
	}
	return 1
}

func shortFlagAdvance(tok string, valueFlags map[string]bool) int {
	for k := 1; k < len(tok); k++ {
		if valueFlags["-"+string(tok[k])] {
			if k == len(tok)-1 {
				return 2
			}
			return 1
		}
	}
	return 1
}

func skipWrapperFlags(args []decodedArg, valueFlags map[string]bool, skipAssignments bool) int {
	i := 1
	for i < len(args) {
		tok := args[i].posix
		if tok == "--" {
			i++
			break
		}
		if tok == "-" {
			i++
			continue
		}
		if strings.HasPrefix(tok, "--") {
			i += longFlagAdvance(tok, valueFlags)
			continue
		}
		if strings.HasPrefix(tok, "-") && len(tok) > 1 {
			i += shortFlagAdvance(tok, valueFlags)
			continue
		}
		if skipAssignments && (isEnvAssignment(args[i].raw) || isEnvAssignment(tok)) {
			i++
			continue
		}
		break
	}
	return min(i, len(args))
}

func skipCommandFlags(args []decodedArg, start int) (int, bool) {
	i := start
	for i < len(args) {
		tok := args[i].posix
		if tok == "--" {
			return i + 1, false
		}
		if !strings.HasPrefix(tok, "-") || len(tok) == 1 {
			break
		}
		if strings.ContainsAny(tok[1:], "vV") {
			return i, true
		}
		i++
	}
	return min(i, len(args)), false
}
