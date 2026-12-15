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
		if tok == "--split-string" {
			if i+1 < len(args) {
				payloads = append(payloads, args[i+1].posix)
				i += 2
			} else {
				i++
			}
			continue
		}
		if strings.HasPrefix(tok, "--split-string=") {
			payloads = append(payloads, strings.TrimPrefix(tok, "--split-string="))
			i++
			continue
		}
		if strings.HasPrefix(tok, "--") {
			if envValueFlags[tok] {
				i += 2
			} else {
				i++
			}
			continue
		}
		if strings.HasPrefix(tok, "-") && len(tok) > 1 {
			consumed := false
			for k := 1; k < len(tok); k++ {
				c := tok[k]
				if c == 'S' {
					rest := tok[k+1:]
					if rest != "" {
						payloads = append(payloads, rest)
						i++
					} else if i+1 < len(args) {
						payloads = append(payloads, args[i+1].posix)
						i += 2
					} else {
						i++
					}
					consumed = true
					break
				}
				short := "-" + string(c)
				if envValueFlags[short] {
					if k == len(tok)-1 {
						i += 2
					} else {
						i++
					}
					consumed = true
					break
				}
			}
			if !consumed {
				i++
			}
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

func skipWrapperFlags(args []decodedArg, start int, valueFlags map[string]bool, skipAssignments bool) int {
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
		if strings.HasPrefix(tok, "--") {
			if valueFlags[tok] {
				i += 2
			} else {
				i++
			}
			continue
		}
		if strings.HasPrefix(tok, "-") && len(tok) > 1 {
			consumed := false
			for k := 1; k < len(tok); k++ {
				short := "-" + string(tok[k])
				if valueFlags[short] {
					if k == len(tok)-1 {
						i += 2
					} else {
						i++
					}
					consumed = true
					break
				}
			}
			if !consumed {
				i++
			}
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
