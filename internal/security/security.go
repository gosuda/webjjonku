package security

import (
	"errors"
	"fmt"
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
	if err := st.chargeParseBudget(cmd); err != nil {
		return err
	}
	if mode != modeFull {
		return st.checkWindowsMemoPass(cmd, depth, false, mode)
	}
	if prev, ok := st.seenBash[cmd]; ok && depth <= prev {
		return nil
	}
	file, src, parseErr, blockedErr := st.checkBashAST(cmd, depth)
	if blockedErr != nil {
		return blockedErr
	}
	if parseErr != nil {
		if err := st.checkWindowsMemoPass(cmd, depth, true, modeFull); err != nil {
			return err
		}
		st.seenBash[cmd] = depth
		return nil
	}
	effective := stripQuotedHeredocBodies(file, src)
	if err := st.checkOuterCmdNestedQuotes(effective, depth, false, modeWin); err != nil {
		return err
	}
	if needsWindowsPassForAST(file, src, effective) {
		if err := st.checkWindowsMemoPass(effective, depth, false, modeFull); err != nil {
			return err
		}
	}
	st.seenBash[cmd] = depth
	return nil
}

func (st *checkState) chargeParseBudget(cmd string) error {
	st.steps++
	if st.steps > maxParseSteps {
		return fmt.Errorf("%w: command parse step budget exceeded (%d)", ErrBlockedCommand, maxParseSteps)
	}
	st.parsedBytes += len(cmd)
	if st.parsedBytes > maxParseBytes {
		return fmt.Errorf("%w: command parsed byte budget exceeded (%d)", ErrBlockedCommand, maxParseBytes)
	}
	return nil
}

func (st *checkState) checkWindowsMemoPass(cmd string, depth int, bashParseFailed bool, mode checkMode) error {
	key := winMemoKey{cmd: cmd, bashParseFailed: bashParseFailed, mode: mode}
	if prev, ok := st.seenWin[key]; ok && depth <= prev {
		return nil
	}
	if err := st.checkWindowsPass(cmd, depth, bashParseFailed, mode); err != nil {
		return err
	}
	st.seenWin[key] = depth
	return nil
}

// checkCallArgs unwraps command wrappers (sudo, doas, env, exec, command, nohup,
// time, builtin) and applies command-level security policies to the effective command.
func (st *checkState) checkCallArgs(args []decodedArg, depth int, rawLine string, mode checkMode) error {
	cur := args
	for len(cur) > 0 {
		base := argExecutableBasename(cur[0])
		switch base {
		case "sudo", "doas", "exec", "time", "nohup", "builtin":
			cur, rawLine = advancePastSimpleWrapper(cur, base, rawLine)
			continue
		case "env":
			nextArgs, nextRaw, finished, err := st.unwrapEnvWrapper(cur, depth, rawLine)
			if finished {
				return err
			}
			cur, rawLine = nextArgs, nextRaw
			continue
		case "command":
			next, lookupOnly := skipCommandFlags(cur, 1)
			if lookupOnly {
				return nil
			}
			rawLine = skipLeadingRawTokens(rawLine, next)
			cur = cur[next:]
			continue
		}
		return st.checkEffectiveCmd(cur, depth, rawLine, mode)
	}
	return nil
}

func advancePastSimpleWrapper(cur []decodedArg, base string, rawLine string) ([]decodedArg, string) {
	var next int
	switch base {
	case "sudo":
		next = skipWrapperFlags(cur, sudoValueFlags, true)
	case "doas":
		next = skipWrapperFlags(cur, doasValueFlags, false)
	case "exec":
		next = skipWrapperFlags(cur, execValueFlags, false)
	case "time":
		next = skipWrapperFlags(cur, timeValueFlags, false)
	default:
		next = 1
		if next < len(cur) && cur[next].posix == "--" {
			next++
		}
	}
	return cur[next:], skipLeadingRawTokens(rawLine, next)
}

func (st *checkState) unwrapEnvWrapper(cur []decodedArg, depth int, rawLine string) ([]decodedArg, string, bool, error) {
	next, payloads := skipEnvFlags(cur, 1)
	hasComment, err := st.checkEnvPayloads(payloads, depth)
	if err != nil {
		return cur, rawLine, true, err
	}
	if err := st.checkEnvCombined(payloads, cur, next, depth); err != nil {
		return cur, rawLine, true, err
	}
	if len(payloads) > 0 && !hasComment {
		return cur, rawLine, true, nil
	}
	return cur[next:], skipLeadingRawTokens(rawLine, next), false, nil
}

func (st *checkState) checkEnvPayloads(payloads []string, depth int) (bool, error) {
	hasComment := false
	for _, p := range payloads {
		if strings.ContainsRune(p, '#') {
			hasComment = true
		}
		if strings.TrimSpace(p) == "" {
			continue
		}
		if err := st.checkDepth("env "+p, depth+1, modeFull); err != nil {
			return hasComment, err
		}
	}
	return hasComment, nil
}

func (st *checkState) checkEnvCombined(payloads []string, cur []decodedArg, next, depth int) error {
	if len(payloads) == 0 || next >= len(cur) {
		return nil
	}
	remParts := make([]string, 0, len(cur)-next)
	for _, a := range cur[next:] {
		if a.raw != "" {
			remParts = append(remParts, a.raw)
		} else {
			remParts = append(remParts, a.posix)
		}
	}
	combined := "env " + strings.Join(payloads, " ") + " " + strings.Join(remParts, " ")
	return st.checkDepth(combined, depth+1, modeFull)
}

func checkBlockedExe(base string) error {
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
	return nil
}

func joinEvalArgs(rest []decodedArg) (string, bool) {
	for len(rest) > 0 && rest[0].posix == "--" {
		rest = rest[1:]
	}
	if len(rest) == 0 {
		return "", false
	}
	parts := make([]string, len(rest))
	for i, a := range rest {
		parts[i] = a.posix
	}
	return strings.Join(parts, " "), true
}

func (st *checkState) checkEffectiveCmd(cur []decodedArg, depth int, rawLine string, mode checkMode) error {
	base := argExecutableBasename(cur[0])
	if err := checkBlockedExe(base); err != nil {
		return err
	}
	rest := cur[1:]
	if handled, err := checkDestructiveCmd(base, rest); handled {
		return err
	}
	return st.checkInterpreterCmd(cur, base, depth, rawLine, mode)
}

func checkDestructiveCmd(base string, rest []decodedArg) (bool, error) {
	switch base {
	case "rm":
		return true, checkRMArgs(rest)
	case "dd":
		return true, checkDDArgs(rest)
	case "diskutil":
		return true, checkDiskutilArgs(rest)
	case "remove-item", "ri", "del":
		return true, checkPSRemoveArgs(rest)
	case "rd", "rmdir":
		return true, checkCmdRDArgs(rest)
	case "format", "format.com":
		return true, checkFormatArgs(rest)
	}
	return false, nil
}

func (st *checkState) checkInterpreterCmd(cur []decodedArg, base string, depth int, rawLine string, mode checkMode) error {
	rest := cur[1:]
	switch base {
	case "eval":
		if joined, ok := joinEvalArgs(rest); ok {
			return st.checkDepth(joined, depth+1, modeFull)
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
		key, _, _ := strings.Cut(entry, "=")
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
