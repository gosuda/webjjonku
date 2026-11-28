package security

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

var (
	// ErrEmptyCommand indicates an empty or whitespace-only shell command was provided.
	ErrEmptyCommand = errors.New("shell command is empty")
	// ErrInvalidCommand indicates a malformed command such as one containing a NUL byte.
	ErrInvalidCommand = errors.New("shell command is invalid")
	// ErrBlockedCommand indicates a catastrophic or disallowed system command was rejected.
	ErrBlockedCommand = errors.New("shell command blocked by security guardrail")
)

const (
	maxParseDepth = 16
	maxParseSteps = 256
	maxParseBytes = 512 * 1024
)

var blockedExecutables = map[string]bool{
	"shutdown": true,
	"reboot":   true,
	"halt":     true,
	"poweroff": true,
}

var safeDDSinks = map[string]bool{
	"/dev/null":   true,
	"/dev/zero":   true,
	"/dev/stdout": true,
	"/dev/stderr": true,
}

var (
	sudoValueFlags = map[string]bool{
		"-u": true, "-g": true, "-C": true, "-D": true, "-h": true,
		"-p": true, "-r": true, "-R": true, "-t": true, "-T": true, "-U": true,
		"--user": true, "--group": true, "--chroot": true, "--chdir": true,
		"--host": true, "--prompt": true, "--role": true, "--type": true,
		"--command-timeout": true, "--other-user": true,
	}
	doasValueFlags = map[string]bool{
		"-u": true, "-C": true,
	}
	envValueFlags = map[string]bool{
		"-u": true, "-C": true,
		"--unset": true, "--chdir": true,
	}
	execValueFlags = map[string]bool{
		"-a": true,
	}
	timeValueFlags = map[string]bool{
		"-f": true, "-o": true, "--format": true, "--output": true,
	}
)

// decodedArg holds dual POSIX and Windows representations of a single command word
// alongside its raw source text and optional parameter-expansion target candidates.
type decodedArg struct {
	posix     string
	win       string
	raw       string
	rmTargets []string
}

type checkMode int

const (
	modeFull checkMode = iota
	modeWin
	modeWinNoEscape
)

type winMemoKey struct {
	cmd             string
	bashParseFailed bool
	mode            checkMode
}

// checkState tracks per-call memoization of cleared (cmd, depth) pairs and hard
// step and byte budgets so deeply nested shell chains stay strictly bounded.
type checkState struct {
	seenBash    map[string]int
	seenWin     map[winMemoKey]int
	steps       int
	parsedBytes int
}

// CheckCommand validates a shell command against catastrophic command patterns
// and power-control executables (shutdown, reboot, halt, poweroff) across POSIX/Bash
// AST forms, line continuations, quotes, ANSI-C escapes, subshells, wrappers, and
// Windows cmd.exe / PowerShell command syntax.
func CheckCommand(cmd string) error {
	if strings.ContainsRune(cmd, 0) {
		return fmt.Errorf("%w: NUL byte not allowed", ErrInvalidCommand)
	}
	if strings.TrimSpace(cmd) == "" {
		return ErrEmptyCommand
	}
	st := &checkState{
		seenBash: make(map[string]int),
		seenWin:  make(map[winMemoKey]int),
	}
	return st.checkDepth(cmd, 0, modeFull)
}

func (st *checkState) checkDepth(cmd string, depth int, mode checkMode) error {
	if depth > maxParseDepth {
		return fmt.Errorf("%w: command nesting depth exceeded limit (%d)", ErrBlockedCommand, maxParseDepth)
	}
	if strings.TrimSpace(cmd) == "" {
		return nil
	}
	st.steps++
	if st.steps > maxParseSteps {
		return fmt.Errorf("%w: command parse step budget exceeded (%d)", ErrBlockedCommand, maxParseSteps)
	}
	st.parsedBytes += len(cmd)
	if st.parsedBytes > maxParseBytes {
		return fmt.Errorf("%w: command parsed byte budget exceeded (%d)", ErrBlockedCommand, maxParseBytes)
	}

	if mode != modeFull {
		key := winMemoKey{cmd: cmd, bashParseFailed: false, mode: mode}
		if prev, ok := st.seenWin[key]; !ok || depth > prev {
			if err := st.checkWindowsPass(cmd, depth, false, mode); err != nil {
				return err
			}
			st.seenWin[key] = depth
		}
		return nil
	}

	if prev, ok := st.seenBash[cmd]; ok && depth <= prev {
		return nil
	}

	file, src, parseErr, blockedErr := st.checkBashAST(cmd, depth)
	if blockedErr != nil {
		return blockedErr
	}

	if parseErr != nil {
		key := winMemoKey{cmd: cmd, bashParseFailed: true, mode: modeFull}
		if prev, ok := st.seenWin[key]; !ok || depth > prev {
			if err := st.checkWindowsPass(cmd, depth, true, modeFull); err != nil {
				return err
			}
			st.seenWin[key] = depth
		}
		st.seenBash[cmd] = depth
		return nil
	}

	// Valid Bash AST: exclude quoted heredoc bodies before inspecting for nested-quote
	// cmd /c invocations or genuine Windows-vs-Bash quoting/continuation ambiguities.
	effective := stripQuotedHeredocBodies(file, src)
	if err := st.checkOuterCmdNestedQuotes(effective, depth, false, modeWin); err != nil {
		return err
	}

	if needsWindowsPassForAST(file, src, effective) {
		key := winMemoKey{cmd: effective, bashParseFailed: false, mode: modeFull}
		if prev, ok := st.seenWin[key]; !ok || depth > prev {
			if err := st.checkWindowsPass(effective, depth, false, modeFull); err != nil {
				return err
			}
			st.seenWin[key] = depth
		}
	}

	st.seenBash[cmd] = depth
	return nil
}

// checkCallArgs unwraps command wrappers (sudo, doas, env, exec, command, nohup,
// time, builtin) and applies command-level security policies to the effective command.
func (st *checkState) checkCallArgs(args []decodedArg, depth int, rawLine string, mode checkMode) error {
	cur := args
	for len(cur) > 0 {
		base := argExecutableBasename(cur[0])
		switch base {
		case "sudo":
			next := skipWrapperFlags(cur, 1, sudoValueFlags, true)
			rawLine = skipLeadingRawTokens(rawLine, next)
			cur = cur[next:]
			continue
		case "doas":
			next := skipWrapperFlags(cur, 1, doasValueFlags, false)
			rawLine = skipLeadingRawTokens(rawLine, next)
			cur = cur[next:]
			continue
		case "env":
			next, payloads := skipEnvFlags(cur, 1)
			hasComment := false
			for _, p := range payloads {
				if strings.ContainsRune(p, '#') {
					hasComment = true
				}
				if strings.TrimSpace(p) == "" {
					continue
				}
				if err := st.checkDepth("env "+p, depth+1, modeFull); err != nil {
					return err
				}
			}
			if len(payloads) > 0 && next < len(cur) {
				remParts := make([]string, 0, len(cur)-next)
				for _, a := range cur[next:] {
					if a.raw != "" {
						remParts = append(remParts, a.raw)
					} else {
						remParts = append(remParts, a.posix)
					}
				}
				combined := "env " + strings.Join(payloads, " ") + " " + strings.Join(remParts, " ")
				if err := st.checkDepth(combined, depth+1, modeFull); err != nil {
					return err
				}
			}
			if len(payloads) > 0 && !hasComment {
				return nil
			}
			rawLine = skipLeadingRawTokens(rawLine, next)
			cur = cur[next:]
			continue
		case "exec":
			next := skipWrapperFlags(cur, 1, execValueFlags, false)
			rawLine = skipLeadingRawTokens(rawLine, next)
			cur = cur[next:]
			continue
		case "command":
			next, lookupOnly := skipCommandFlags(cur, 1)
			if lookupOnly {
				return nil
			}
			rawLine = skipLeadingRawTokens(rawLine, next)
			cur = cur[next:]
			continue
		case "nohup", "builtin":
			next := 1
			if next < len(cur) && cur[next].posix == "--" {
				next++
			}
			rawLine = skipLeadingRawTokens(rawLine, next)
			cur = cur[next:]
			continue
		case "time":
			next := skipWrapperFlags(cur, 1, timeValueFlags, false)
			rawLine = skipLeadingRawTokens(rawLine, next)
			cur = cur[next:]
			continue
		}

		// Reached effective executable.
		if blockedExecutables[base] {
			return fmt.Errorf("%w: blocked system power command %q", ErrBlockedCommand, base)
		}
		if isMKFSCommand(base) {
			return fmt.Errorf("%w: filesystem formatting command (%s)", ErrBlockedCommand, base)
		}
		if base == "diskpart" {
			return fmt.Errorf("%w: diskpart disk management command", ErrBlockedCommand)
		}
		if base == "stop-computer" || base == "restart-computer" {
			return fmt.Errorf("%w: system power command (%s)", ErrBlockedCommand, base)
		}

		rest := cur[1:]
		switch base {
		case "rm":
			return checkRMArgs(rest)
		case "dd":
			return checkDDArgs(rest)
		case "diskutil":
			return checkDiskutilArgs(rest)
		case "remove-item", "ri", "del":
			return checkPSRemoveArgs(rest)
		case "rd", "rmdir":
			return checkCmdRDArgs(rest)
		case "format", "format.com":
			return checkFormatArgs(rest)
		case "eval":
			for len(rest) > 0 && rest[0].posix == "--" {
				rest = rest[1:]
			}
			if len(rest) > 0 {
				parts := make([]string, len(rest))
				for i, a := range rest {
					parts[i] = a.posix
				}
				return st.checkDepth(strings.Join(parts, " "), depth+1, modeFull)
			}
		case "sh", "bash", "zsh", "dash", "ksh", "ash":
			return st.checkPOSIXShellArgs(rest, depth)
		case "cmd":
			return st.checkCmdArgs(rest, depth, buildRedirFreeRawLine(cur, rawLine), mode)
		case "pwsh", "powershell":
			return st.checkPWSHArgs(rest, depth, mode)
		}
		return nil
	}
	return nil
}

func buildRedirFreeRawLine(cur []decodedArg, fallback string) string {
	parts := make([]string, 0, len(cur))
	for _, a := range cur {
		if a.raw == "" {
			return fallback
		}
		parts = append(parts, a.raw)
	}
	if len(parts) == 0 {
		return fallback
	}
	return strings.Join(parts, " ")
}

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

func isMKFSCommand(base string) bool {
	return base == "mkfs" || strings.HasPrefix(base, "mkfs.") || strings.HasPrefix(base, "newfs_")
}

func isDashCFlag(tok string) bool {
	if !strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "--") || len(tok) < 2 {
		return false
	}
	return strings.ContainsRune(tok[1:], 'c')
}

func checkRMArgs(args []decodedArg) error {
	var hasRecursive, hasForce, endOfFlags bool
	var targets []decodedArg

	for _, a := range args {
		arg := a.posix
		if !endOfFlags {
			if arg == "--" {
				endOfFlags = true
				continue
			}
			if arg == "--no-preserve-root" {
				return fmt.Errorf("%w: rm with --no-preserve-root", ErrBlockedCommand)
			}
			if arg == "--recursive" {
				hasRecursive = true
				continue
			}
			if arg == "--force" {
				hasForce = true
				continue
			}
			if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && len(arg) > 1 {
				if strings.ContainsAny(arg[1:], "rR") {
					hasRecursive = true
				}
				if strings.ContainsRune(arg[1:], 'f') {
					hasForce = true
				}
				continue
			}
		}
		targets = append(targets, a)
	}

	if hasRecursive && hasForce {
		for _, target := range targets {
			if isCatastrophicRMTarget(target.posix) {
				return fmt.Errorf("%w: recursive forced rm targeting %q", ErrBlockedCommand, target.posix)
			}
			for _, cand := range target.rmTargets {
				if isCatastrophicRMTarget(cand) {
					return fmt.Errorf("%w: recursive forced rm targeting %q", ErrBlockedCommand, cand)
				}
			}
		}
	}
	return nil
}

func isCatastrophicRMTarget(target string) bool {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return false
	}

	for _, homePrefix := range []string{"~", "$HOME", "${HOME}"} {
		if trimmed == homePrefix {
			return true
		}
		if strings.HasPrefix(trimmed, homePrefix+"/") {
			if isNormalizedRootOrWildcard(trimmed[len(homePrefix):]) {
				return true
			}
		}
	}

	if strings.HasPrefix(trimmed, "/") {
		return isNormalizedRootOrWildcard(trimmed)
	}
	return false
}

func isNormalizedRootOrWildcard(p string) bool {
	cleaned := path.Clean(p)
	return cleaned == "/" || cleaned == "/*" || cleaned == "/**" || cleaned == "/.*"
}

func checkDDArgs(args []decodedArg) error {
	for _, a := range args {
		arg := a.posix
		if len(arg) >= 3 && strings.EqualFold(arg[:3], "of=") {
			target := strings.TrimSpace(arg[3:])
			cleaned := path.Clean(strings.ToLower(target))
			if strings.HasPrefix(cleaned, "/dev/") && !safeDDSinks[cleaned] {
				return fmt.Errorf("%w: dd writing directly to device %q", ErrBlockedCommand, target)
			}
		}
	}
	return nil
}

func checkDiskutilArgs(args []decodedArg) error {
	for _, a := range args {
		arg := strings.ToLower(a.posix)
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if strings.HasPrefix(arg, "erase") || strings.HasPrefix(arg, "partition") || strings.HasPrefix(arg, "zero") {
			return fmt.Errorf("%w: destructive diskutil operation %q", ErrBlockedCommand, arg)
		}
		break
	}
	return nil
}

func checkPSRemoveArgs(args []decodedArg) error {
	var hasRecurse, hasForce bool
	var targets []string

	for _, a := range args {
		arg := unquoteWindowsArg(a.win)
		lower := strings.ToLower(arg)
		switch lower {
		case "-recurse", "-recurse:$true":
			hasRecurse = true
			continue
		case "-force", "-force:$true":
			hasForce = true
			continue
		}
		if strings.HasPrefix(lower, "-path:") {
			if val := unquoteWindowsArg(arg[len("-path:"):]); val != "" {
				targets = append(targets, val)
			}
			continue
		}
		if strings.HasPrefix(lower, "-literalpath:") {
			if val := unquoteWindowsArg(arg[len("-literalpath:"):]); val != "" {
				targets = append(targets, val)
			}
			continue
		}
		if strings.HasPrefix(lower, "-") {
			continue
		}
		targets = append(targets, arg)
	}

	if hasRecurse && hasForce {
		for _, target := range targets {
			if isCatastrophicPSRemoveTarget(target) {
				return fmt.Errorf("%w: recursive forced Remove-Item targeting %q", ErrBlockedCommand, target)
			}
		}
	}
	return nil
}

func isCatastrophicPSRemoveTarget(target string) bool {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(target), `\`, "/"))
	if s == "" {
		return false
	}
	for _, homePrefix := range []string{"~", "$home", "${home}", "$env:userprofile"} {
		if s == homePrefix {
			return true
		}
		if strings.HasPrefix(s, homePrefix+"/") {
			if isNormalizedRootOrWildcard(s[len(homePrefix):]) {
				return true
			}
		}
	}
	if len(s) >= 2 && s[0] >= 'a' && s[0] <= 'z' && s[1] == ':' {
		rest := s[2:]
		if rest == "" || (strings.HasPrefix(rest, "/") && isNormalizedRootOrWildcard(rest)) {
			return true
		}
		return false
	}
	if strings.HasPrefix(s, "/") {
		return isNormalizedRootOrWildcard(s)
	}
	return false
}

func checkCmdRDArgs(args []decodedArg) error {
	var hasS, hasQ bool
	var targets []string

	for _, a := range args {
		arg := unquoteWindowsArg(a.win)
		lower := strings.ToLower(arg)
		if sFlag, qFlag, ok := parseCmdRDSwitches(lower); ok {
			if sFlag {
				hasS = true
			}
			if qFlag {
				hasQ = true
			}
			continue
		}
		targets = append(targets, arg)
	}

	if hasS && hasQ {
		for _, target := range targets {
			if isCatastrophicCmdRDTarget(target) {
				return fmt.Errorf("%w: recursive quiet rd/rmdir targeting %q", ErrBlockedCommand, target)
			}
		}
	}
	return nil
}

// parseCmdRDSwitches parses standalone or glued cmd.exe rd/rmdir switches
// (such as "/s", "/q", "/s/q", "/q/s").
func parseCmdRDSwitches(lower string) (hasS, hasQ, ok bool) {
	if !strings.HasPrefix(lower, "/") || len(lower) < 2 {
		return false, false, false
	}
	parts := strings.Split(lower[1:], "/")
	for _, p := range parts {
		switch p {
		case "s":
			hasS = true
		case "q":
			hasQ = true
		default:
			return false, false, false
		}
	}
	return hasS, hasQ, true
}

func isCatastrophicCmdRDTarget(target string) bool {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(target), `\`, "/"))
	if s == "" {
		return false
	}
	if len(s) >= 2 && s[0] >= 'a' && s[0] <= 'z' && s[1] == ':' {
		s = s[2:]
	}
	if !strings.HasPrefix(s, "/") {
		return false
	}
	cleaned := path.Clean(s)
	return cleaned == "/" || cleaned == "/*" || cleaned == "/windows" || cleaned == "/windows/system32"
}

func checkFormatArgs(args []decodedArg) error {
	for _, a := range args {
		arg := unquoteWindowsArg(a.win)
		if len(arg) >= 2 && isASCIIAlpha(arg[0]) && arg[1] == ':' {
			return fmt.Errorf("%w: drive format command targeting %q", ErrBlockedCommand, arg)
		}
	}
	return nil
}

func argExecutableBasename(a decodedArg) string {
	trimmedWin := strings.Trim(a.win, `"'`)
	if looksLikeWindowsPath(trimmedWin) {
		return normalizeExeBase(trimmedWin)
	}
	return normalizeExeBase(a.posix)
}

func looksLikeWindowsPath(s string) bool {
	if len(s) >= 3 && isASCIIAlpha(s[0]) && s[1] == ':' && (s[2] == '\\' || s[2] == '/') {
		return true
	}
	return strings.HasPrefix(s, `\\`) && len(s) > 2
}

func normalizeExeBase(p string) string {
	if lastSep := strings.LastIndexAny(p, `/\`); lastSep >= 0 {
		p = p[lastSep+1:]
	}
	p = strings.ToLower(p)
	p = strings.TrimSuffix(p, ".exe")
	return p
}

func isEnvAssignment(raw string) bool {
	eq := strings.IndexByte(raw, '=')
	if eq <= 0 {
		return false
	}
	name := raw[:eq]
	for idx := 0; idx < len(name); idx++ {
		c := name[idx]
		if idx == 0 {
			if !isASCIIAlpha(c) && c != '_' {
				return false
			}
		} else if !isASCIIAlpha(c) && !(c >= '0' && c <= '9') && c != '_' {
			return false
		}
	}
	return true
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// ScrubEnv filters a process environment slice, preserving normal user developer
// variables and stripping only WebJjonku server-internal variables (case-insensitive):
// WEBJJONKU_PIN, WEBJJONKU_CONFIG_DIR, WEBJJONKU_IPC_TOKEN, WEBJJONKU_SERVICE_MODE,
// WEBJJONKU_OAUTH_*, and WEBJJONKU_INTERNAL_*.
func ScrubEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		key := entry
		if idx := strings.IndexByte(entry, '='); idx >= 0 {
			key = entry[:idx]
		}
		if isServerInternalEnvKey(key) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func isServerInternalEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	switch upper {
	case "WEBJJONKU_PIN",
		"WEBJJONKU_KEY",
		"WEBJJONKU_RELAY_TOKEN",
		"WEBJJONKU_CONFIG_DIR",
		"WEBJJONKU_IPC_TOKEN",
		"WEBJJONKU_SERVICE_MODE":
		return true
	}
	return strings.HasPrefix(upper, "WEBJJONKU_OAUTH_") ||
		strings.HasPrefix(upper, "WEBJJONKU_INTERNAL_")
}
