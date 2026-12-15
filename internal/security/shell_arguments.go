package security

import (
	"strings"
)

func (st *checkState) checkPOSIXShellArgs(args []decodedArg, depth int) error {
	sawDashC := false
	for i := 0; i < len(args); i++ {
		tok := args[i].posix
		if tok == "--" || tok == "-" || tok == "+" {
			if sawDashC && i+1 < len(args) {
				return st.checkDepth(args[i+1].posix, depth+1, modeFull)
			}
			break
		}
		if strings.HasPrefix(tok, "--") {
			if tok == "--rcfile" || tok == "--init-file" {
				i++
			}
			continue
		}
		if (strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "+")) && len(tok) > 1 {
			if tok[0] == '-' && isDashCFlag(tok) {
				sawDashC = true
			}
			for j := 1; j < len(tok); j++ {
				if tok[j] == 'o' || tok[j] == 'O' {
					i++
				}
			}
			continue
		}
		if sawDashC {
			return st.checkDepth(tok, depth+1, modeFull)
		}
		break
	}
	return nil
}

// findCmdExecSwitchEnd parses zero or more glued cmd.exe option switches
// (/a, /u, /q, /d, /s, /x, /y, /e:on, /e:off, /f:on, /f:off, /v:on, /v:off, /t:XX)
// followed by /c or /k, returning the byte offset immediately after /c or /k.
func findCmdExecSwitchEnd(tok string) (int, bool) {
	if len(tok) < 2 || tok[0] != '/' {
		return 0, false
	}
	lower := strings.ToLower(tok)
	for i := 0; i < len(lower); {
		if lower[i] != '/' || i+1 >= len(lower) {
			return 0, false
		}
		sw := lower[i+1]
		if sw == 'c' || sw == 'k' {
			return i + 2, true
		}
		switch sw {
		case 'a', 'u', 'q', 'd', 's', 'x', 'y':
			next := i + 2
			if next < len(lower) && lower[next] != '/' {
				return 0, false
			}
			i = next
		case 'e', 'f', 'v':
			if strings.HasPrefix(lower[i+2:], ":on") {
				next := i + 5
				if next < len(lower) && lower[next] != '/' {
					return 0, false
				}
				i = next
			} else if strings.HasPrefix(lower[i+2:], ":off") {
				next := i + 6
				if next < len(lower) && lower[next] != '/' {
					return 0, false
				}
				i = next
			} else {
				return 0, false
			}
		case 't':
			if i+2 >= len(lower) || lower[i+2] != ':' {
				return 0, false
			}
			j := i + 3
			for j < len(lower) && j < i+5 && isHexDigit(lower[j]) {
				j++
			}
			if j == i+3 || (j < len(lower) && lower[j] != '/') {
				return 0, false
			}
			i = j
		default:
			return 0, false
		}
	}
	return 0, false
}

func (st *checkState) checkCmdArgs(args []decodedArg, depth int, rawLine string, mode checkMode) error {
	rawPayload := ""
	if rawLine != "" {
		if payload, ok := extractRawCmdPayload(rawLine); ok {
			rawPayload = payload
			rawMode := modeWin
			if mode == modeWinNoEscape {
				rawMode = modeWinNoEscape
			}
			if err := st.checkDepth(payload, depth+1, rawMode); err != nil {
				return err
			}
		}
	}

	if mode == modeWinNoEscape && rawPayload != "" {
		return nil
	}

	dualMode := mode
	if mode == modeWin && rawPayload != "" {
		dualMode = modeWinNoEscape
	}

	for i, a := range args {
		if endIdx, ok := findCmdExecSwitchEnd(a.posix); ok {
			if endIdx == len(a.posix) {
				if i+1 < len(args) {
					return st.checkDualShellPayload(args[i+1:], "", "", depth, dualMode, rawPayload)
				}
				return nil
			}
			winHead := ""
			if wEnd, wok := findCmdExecSwitchEnd(a.win); wok && wEnd < len(a.win) {
				winHead = a.win[wEnd:]
			}
			return st.checkDualShellPayload(args[i+1:], a.posix[endIdx:], winHead, depth, dualMode, rawPayload)
		}
		if endIdx, ok := findCmdExecSwitchEnd(a.win); ok {
			if endIdx == len(a.win) {
				if i+1 < len(args) {
					return st.checkDualShellPayload(args[i+1:], "", "", depth, dualMode, rawPayload)
				}
				return nil
			}
			return st.checkDualShellPayload(args[i+1:], a.win[endIdx:], a.win[endIdx:], depth, dualMode, rawPayload)
		}
	}
	return nil
}

func (st *checkState) checkPWSHArgs(args []decodedArg, depth int, mode checkMode) error {
	for i, a := range args {
		tok := strings.ToLower(a.posix)
		if (tok == "-c" || tok == "-command") && i+1 < len(args) {
			return st.checkDualShellPayload(args[i+1:], "", "", depth, mode, "")
		}
	}
	return nil
}

func (st *checkState) checkDualShellPayload(rest []decodedArg, posixHead, winHead string, depth int, mode checkMode, skipWinPayload string) error {
	winParts := make([]string, 0, len(rest)+1)
	if winHead != "" {
		winParts = append(winParts, winHead)
	}
	for _, a := range rest {
		winParts = append(winParts, a.win)
	}
	winJoined := strings.Join(winParts, " ")

	if mode != modeFull {
		if winJoined != "" && winJoined != skipWinPayload {
			if err := st.checkDepth(winJoined, depth+1, mode); err != nil {
				return err
			}
		}
		if mode == modeWin {
			posixParts := make([]string, 0, len(rest)+1)
			if posixHead != "" {
				posixParts = append(posixParts, posixHead)
			}
			for _, a := range rest {
				posixParts = append(posixParts, a.posix)
			}
			posixJoined := strings.Join(posixParts, " ")
			if posixJoined != "" && posixJoined != winJoined && posixJoined != skipWinPayload {
				if err := st.checkDepth(posixJoined, depth+1, modeWinNoEscape); err != nil {
					return err
				}
			}
		}
		return nil
	}

	posixParts := make([]string, 0, len(rest)+1)
	if posixHead != "" {
		posixParts = append(posixParts, posixHead)
	}
	for _, a := range rest {
		posixParts = append(posixParts, a.posix)
	}
	posixJoined := strings.Join(posixParts, " ")
	if err := st.checkDepth(posixJoined, depth+1, modeFull); err != nil {
		return err
	}
	// Inside explicit Windows shells (cmd/pwsh/powershell), backslash never escapes `"`.
	// Run a linear winNoEscape pass whenever the extracted payload contains `\"`, even
	// if Bash parsed it cleanly (e.g. a trailing `"` inside a comment such as `; # "` or `& rem "`).
	if strings.Contains(posixJoined, `\"`) {
		if err := st.checkDepth(posixJoined, depth+1, modeWinNoEscape); err != nil {
			return err
		}
	}
	if winJoined != posixJoined && winJoined != skipWinPayload {
		if err := st.checkDepth(winJoined, depth+1, modeWin); err != nil {
			return err
		}
	}
	return nil
}
