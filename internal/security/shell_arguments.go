package security

import (
	"strings"
)

type posixShellScan struct {
	st       *checkState
	args     []decodedArg
	depth    int
	sawDashC bool
	i        int
}

func (st *checkState) checkPOSIXShellArgs(args []decodedArg, depth int) error {
	scan := &posixShellScan{st: st, args: args, depth: depth}
	return scan.run()
}

func (sc *posixShellScan) run() error {
	for sc.i < len(sc.args) {
		done, err := sc.step()
		if err != nil || done {
			return err
		}
	}
	return nil
}

func (sc *posixShellScan) step() (bool, error) {
	tok := sc.args[sc.i].posix
	if tok == "--" || tok == "-" || tok == "+" {
		return sc.finishAtTerminator()
	}
	if strings.HasPrefix(tok, "--") {
		sc.skipPosixLongOpt(tok)
		return false, nil
	}
	if isPosixFlagCluster(tok) {
		sc.applyPosixFlagCluster(tok)
		return false, nil
	}
	if sc.sawDashC {
		return true, sc.st.checkDepth(tok, sc.depth+1, modeFull)
	}
	return true, nil
}

func (sc *posixShellScan) finishAtTerminator() (bool, error) {
	if sc.sawDashC && sc.i+1 < len(sc.args) {
		return true, sc.st.checkDepth(sc.args[sc.i+1].posix, sc.depth+1, modeFull)
	}
	return true, nil
}

func (sc *posixShellScan) skipPosixLongOpt(tok string) {
	sc.i++
	if tok == "--rcfile" || tok == "--init-file" {
		sc.i++
	}
}

func (sc *posixShellScan) applyPosixFlagCluster(tok string) {
	if tok[0] == '-' && isDashCFlag(tok) {
		sc.sawDashC = true
	}
	sc.i++
	for j := 1; j < len(tok); j++ {
		if tok[j] == 'o' || tok[j] == 'O' {
			sc.i++
		}
	}
}

func isPosixFlagCluster(tok string) bool {
	return len(tok) > 1 && (tok[0] == '-' || tok[0] == '+')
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
		next, ok := advanceCmdSwitch(lower, i, sw)
		if !ok {
			return 0, false
		}
		i = next
	}
	return 0, false
}

func advanceCmdSwitch(lower string, i int, sw byte) (int, bool) {
	switch sw {
	case 'a', 'u', 'q', 'd', 's', 'x', 'y':
		return advanceCmdSimpleSwitch(lower, i)
	case 'e', 'f', 'v':
		return advanceCmdOnOffSwitch(lower, i)
	case 't':
		return advanceCmdHexSwitch(lower, i)
	default:
		return 0, false
	}
}

func atCmdSwitchBoundary(lower string, next int) bool {
	return next >= len(lower) || lower[next] == '/'
}

func advanceCmdSimpleSwitch(lower string, i int) (int, bool) {
	next := i + 2
	if !atCmdSwitchBoundary(lower, next) {
		return 0, false
	}
	return next, true
}

func advanceCmdOnOffSwitch(lower string, i int) (int, bool) {
	if strings.HasPrefix(lower[i+2:], ":on") {
		next := i + 5
		if !atCmdSwitchBoundary(lower, next) {
			return 0, false
		}
		return next, true
	}
	if strings.HasPrefix(lower[i+2:], ":off") {
		next := i + 6
		if !atCmdSwitchBoundary(lower, next) {
			return 0, false
		}
		return next, true
	}
	return 0, false
}

func advanceCmdHexSwitch(lower string, i int) (int, bool) {
	if i+2 >= len(lower) || lower[i+2] != ':' {
		return 0, false
	}
	j := i + 3
	for j < len(lower) && j < i+5 && isHexDigit(lower[j]) {
		j++
	}
	if j == i+3 || !atCmdSwitchBoundary(lower, j) {
		return 0, false
	}
	return j, true
}

func (st *checkState) checkCmdArgs(args []decodedArg, depth int, rawLine string, mode checkMode) error {
	rawPayload, err := st.checkRawCmdPayload(rawLine, depth, mode)
	if err != nil {
		return err
	}
	if mode == modeWinNoEscape && rawPayload != "" {
		return nil
	}
	dualMode := mode
	if mode == modeWin && rawPayload != "" {
		dualMode = modeWinNoEscape
	}
	for i, a := range args {
		handled, err := st.checkCmdExecArg(a, args[i+1:], depth, dualMode, rawPayload)
		if handled {
			return err
		}
	}
	return nil
}

func (st *checkState) checkRawCmdPayload(rawLine string, depth int, mode checkMode) (string, error) {
	if rawLine == "" {
		return "", nil
	}
	payload, ok := extractRawCmdPayload(rawLine)
	if !ok {
		return "", nil
	}
	rawMode := modeWin
	if mode == modeWinNoEscape {
		rawMode = modeWinNoEscape
	}
	return payload, st.checkDepth(payload, depth+1, rawMode)
}

func (st *checkState) checkCmdExecArg(a decodedArg, rest []decodedArg, depth int, dualMode checkMode, rawPayload string) (bool, error) {
	if endIdx, ok := findCmdExecSwitchEnd(a.posix); ok {
		if endIdx == len(a.posix) {
			return true, st.checkCmdExecAtEnd(rest, depth, dualMode, rawPayload)
		}
		return true, st.checkDualShellPayload(rest, a.posix[endIdx:], cmdWinGlueHead(a), depth, dualMode, rawPayload)
	}
	if endIdx, ok := findCmdExecSwitchEnd(a.win); ok {
		if endIdx == len(a.win) {
			return true, st.checkCmdExecAtEnd(rest, depth, dualMode, rawPayload)
		}
		return true, st.checkDualShellPayload(rest, a.win[endIdx:], a.win[endIdx:], depth, dualMode, rawPayload)
	}
	return false, nil
}

func (st *checkState) checkCmdExecAtEnd(rest []decodedArg, depth int, dualMode checkMode, rawPayload string) error {
	if len(rest) > 0 {
		return st.checkDualShellPayload(rest, "", "", depth, dualMode, rawPayload)
	}
	return nil
}

func cmdWinGlueHead(a decodedArg) string {
	if wEnd, wok := findCmdExecSwitchEnd(a.win); wok && wEnd < len(a.win) {
		return a.win[wEnd:]
	}
	return ""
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
	winJoined := joinWinShellParts(winHead, rest)
	if mode != modeFull {
		return st.checkDualWinPayload(rest, posixHead, winJoined, depth, mode, skipWinPayload)
	}
	return st.checkDualFullPayload(rest, posixHead, winJoined, depth, skipWinPayload)
}

func (st *checkState) checkDualWinPayload(rest []decodedArg, posixHead, winJoined string, depth int, mode checkMode, skipWinPayload string) error {
	if winJoined != "" && winJoined != skipWinPayload {
		if err := st.checkDepth(winJoined, depth+1, mode); err != nil {
			return err
		}
	}
	if mode == modeWin {
		posixJoined := joinPosixShellParts(posixHead, rest)
		if posixJoined != "" && posixJoined != winJoined && posixJoined != skipWinPayload {
			if err := st.checkDepth(posixJoined, depth+1, modeWinNoEscape); err != nil {
				return err
			}
		}
	}
	return nil
}

func (st *checkState) checkDualFullPayload(rest []decodedArg, posixHead, winJoined string, depth int, skipWinPayload string) error {
	posixJoined := joinPosixShellParts(posixHead, rest)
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

func joinWinShellParts(winHead string, rest []decodedArg) string {
	parts := make([]string, 0, len(rest)+1)
	if winHead != "" {
		parts = append(parts, winHead)
	}
	for _, a := range rest {
		parts = append(parts, a.win)
	}
	return strings.Join(parts, " ")
}

func joinPosixShellParts(posixHead string, rest []decodedArg) string {
	parts := make([]string, 0, len(rest)+1)
	if posixHead != "" {
		parts = append(parts, posixHead)
	}
	for _, a := range rest {
		parts = append(parts, a.posix)
	}
	return strings.Join(parts, " ")
}
