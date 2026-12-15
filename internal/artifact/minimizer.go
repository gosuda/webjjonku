package artifact

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
)

var reANSICSI = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]")

// StripANSI removes ANSI CSI escape sequences from s.
func StripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	return reANSICSI.ReplaceAllString(s, "")
}

// Minimize applies a Pure Go command-specific output filter when applicable.
// Callers MUST spill raw bytes to Store before substituting minimized output.
func Minimize(cmd string, exitCode int, raw []byte) (minimized string, applied bool) {
	if len(raw) == 0 {
		return "", false
	}
	text := string(raw)
	loc, ok := locateCommand(cmd, len(raw))
	if !ok {
		return text, false
	}
	stripped := StripANSI(strings.ReplaceAll(text, "\r\n", "\n"))
	trimmed := strings.TrimSpace(stripped)
	if trimmed == "" {
		return text, false
	}
	if loc.target == "golangci-lint" && strings.HasPrefix(trimmed, "{") {
		if out := minimizeGolangciJSON(trimmed); out != "" {
			return out, true
		}
	}
	out := summarizeCommand(loc, exitCode, splitLinesPreserve(stripped))
	if out == "" || out == stripped || out == text {
		return text, false
	}
	return out, true
}

type commandLocation struct {
	target      string
	args        []string
	shortStatus bool
}

func locateCommand(cmd string, rawLen int) (commandLocation, bool) {
	target, args, ok := parseCommandTarget(cmd)
	if !ok || hasGlobalMachineReadableFlag(target, args) {
		return commandLocation{}, false
	}
	shortStatus := target == "git_status" && hasFlag(args, "-s", "--short")
	if rawLen <= InlineMaxBytes && (target == "git_diff" || shortStatus) {
		return commandLocation{}, false
	}
	return commandLocation{target: target, args: args, shortStatus: shortStatus}, true
}

func summarizeCommand(loc commandLocation, exitCode int, lines []string) string {
	switch loc.target {
	case "go_test":
		return minimizeGoTest(exitCode, lines)
	case "golangci-lint":
		return minimizeGolangciLint(lines)
	case "git_status":
		if loc.shortStatus {
			return minimizeShortGitStatus(lines)
		}
		return minimizeGitStatus(lines)
	case "git_diff":
		return minimizeGitDiff(loc.args, lines)
	case "git_log":
		if len(lines) > 48 {
			return headTailLines(lines, 32, 16)
		}
	case "pytest":
		return minimizePytest(exitCode, lines)
	case "node_test":
		return minimizeNodeTests(exitCode, lines)
	case "cargo_test":
		return minimizeCargoTest(exitCode, lines)
	case "tsc":
		return minimizeTSC(lines)
	}
	return ""
}

func parseCommandTarget(cmd string) (target string, args []string, ok bool) {
	seg, piped := lastCommandSegment(cmd)
	if piped || seg == "" {
		return "", nil, false
	}
	tokens := splitShellTokens(seg)
	idx := exeIndex(tokens)
	if idx >= len(tokens) {
		return "", nil, false
	}
	return targetForExe(execBaseName(tokens[idx]), tokens[idx+1:])
}

func exeIndex(tokens []string) int {
	idx := 0
	for idx < len(tokens) {
		if isEnvAssign(tokens[idx]) {
			idx++
			continue
		}
		next, consumed := skipExePrefix(tokens, idx)
		if !consumed {
			break
		}
		idx = next
	}
	return idx
}

func skipExePrefix(tokens []string, idx int) (int, bool) {
	switch execBaseName(tokens[idx]) {
	case "env", "time", "command", "nohup", "sudo", "doas", "npx", "bunx", "timeout":
		return skipWrapper(tokens, idx), true
	case "pnpm", "yarn":
		return pnpmIndex(tokens, idx)
	}
	return idx, false
}

func skipWrapper(tokens []string, idx int) int {
	base := execBaseName(tokens[idx])
	idx++
	for idx < len(tokens) && strings.HasPrefix(tokens[idx], "-") {
		idx++
	}
	if base == "timeout" && idx < len(tokens) {
		idx++
	}
	return idx
}

func pnpmIndex(tokens []string, idx int) (int, bool) {
	if idx+1 >= len(tokens) {
		return idx, false
	}
	next := tokens[idx+1]
	if next == "exec" || next == "dlx" || next == "run" {
		return idx + 2, true
	}
	switch execBaseName(next) {
	case "jest", "vitest", "tsc":
		return idx + 1, true
	}
	return idx, false
}

func targetForExe(exe string, rest []string) (string, []string, bool) {
	if slices.Contains([]string{"jest", "vitest"}, exe) {
		return "node_test", rest, true
	}
	if exe == "golangci-lint" || exe == "tsc" {
		return exe, rest, true
	}
	if target, args, ok := subcommandTarget(exe, rest); ok {
		return target, args, true
	}
	if exe == "git" {
		return gitTarget(rest)
	}
	return pytestTarget(exe, rest)
}

func subcommandTarget(exe string, rest []string) (string, []string, bool) {
	switch exe {
	case "go":
		if len(rest) > 0 && rest[0] == "test" {
			return "go_test", rest[1:], true
		}
	case "bun":
		if len(rest) > 0 && rest[0] == "test" {
			return "node_test", rest[1:], true
		}
	case "cargo":
		if len(rest) > 0 && (rest[0] == "test" || rest[0] == "nextest") {
			return "cargo_test", rest[1:], true
		}
	}
	return "", nil, false
}

func gitTarget(rest []string) (string, []string, bool) {
	sub, subArgs := extractGitSubcommand(rest)
	switch sub {
	case "status":
		return "git_status", subArgs, true
	case "diff":
		return "git_diff", subArgs, true
	case "log":
		return "git_log", subArgs, true
	}
	return "", nil, false
}

func pytestTarget(exe string, rest []string) (string, []string, bool) {
	switch exe {
	case "pytest", "py.test":
		return "pytest", rest, true
	case "python", "python3", "py":
		for i := 0; i+1 < len(rest); i++ {
			if rest[i] == "-m" && rest[i+1] == "pytest" {
				return "pytest", rest[i+2:], true
			}
		}
	}
	return "", nil, false
}

func extractGitSubcommand(args []string) (sub string, subArgs []string) {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			return "", nil
		}
		switch a {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--super-prefix", "--config-env":
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		return a, args[i+1:]
	}
	return "", nil
}

func hasGlobalMachineReadableFlag(target string, args []string) bool {
	for i := range args {
		if isMachineReadableFlag(target, args[i:]) {
			return true
		}
	}
	return false
}

func isMachineReadableFlag(target string, args []string) bool {
	a := args[0]
	flag, _, _ := strings.Cut(a, "=")
	if slices.Contains([]string{"--outputjson", "--output-json"}, a) ||
		slices.Contains([]string{"--format", "--porcelain"}, flag) {
		return true
	}
	if a == "-f" && len(args) > 1 {
		return !slices.Contains([]string{"stylish", "text", "colored-line-number"}, strings.ToLower(args[1]))
	}
	switch target {
	case "git_log":
		return flag == "--pretty"
	case "git_status":
		return slices.Contains([]string{"-z", "--null"}, a)
	case "git_diff":
		return slices.Contains([]string{"--word-diff", "--color-words"}, flag) || a == "--summary"
	case "tsc":
		return slices.Contains([]string{"--listFiles", "--listEmittedFiles", "--showConfig"}, a)
	}
	return false
}

type quoteScan struct {
	single, double, escaped bool
}

func (q *quoteScan) quoted() bool {
	return q.single || q.double
}

func (q *quoteScan) toggle(ch byte) bool {
	switch {
	case ch == '\\' && !q.single:
		q.escaped = true
		return true
	case ch == '\'' && !q.double:
		q.single = !q.single
		return true
	case ch == '"' && !q.single:
		q.double = !q.double
		return true
	}
	return false
}

func lastCommandSegment(cmd string) (segment string, hasPipe bool) {
	var q quoteScan
	lastStart := 0
	for i := 0; i < len(cmd); i++ {
		if q.escaped {
			q.escaped = false
			continue
		}
		if q.toggle(cmd[i]) {
			continue
		}
		if q.quoted() {
			continue
		}
		var skip int
		lastStart, hasPipe, skip = separatorAt(cmd, i, lastStart, hasPipe)
		i += skip
	}
	return strings.TrimSpace(cmd[lastStart:]), hasPipe
}

func separatorAt(cmd string, i, lastStart int, hasPipe bool) (int, bool, int) {
	switch cmd[i] {
	case ';':
		return i + 1, false, 0
	case '&':
		if i+1 < len(cmd) && cmd[i+1] == '&' {
			return i + 2, false, 1
		}
	case '|':
		if i+1 < len(cmd) && cmd[i+1] == '|' {
			return i + 2, false, 1
		}
		return lastStart, true, 0
	}
	return lastStart, hasPipe, 0
}

func splitShellTokens(s string) []string {
	var tokens []string
	var cur strings.Builder
	var q quoteScan
	var inToken bool
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if q.escaped {
			cur.WriteByte(ch)
			q.escaped = false
			inToken = true
			continue
		}
		if q.toggle(ch) {
			inToken = true
			continue
		}
		if !q.quoted() && isShellSpace(ch) {
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		cur.WriteByte(ch)
		inToken = true
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func isShellSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
}

func isEnvAssign(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	return isEnvName(tok[:eq])
}

func isEnvName(name string) bool {
	if !isEnvStart(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		if !isEnvChar(name[i]) {
			return false
		}
	}
	return true
}

func isEnvStart(c byte) bool {
	return c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func isEnvChar(c byte) bool {
	return isEnvStart(c) || (c >= '0' && c <= '9')
}

func execBaseName(tok string) string {
	norm := strings.ReplaceAll(tok, "\\", "/")
	base := strings.ToLower(path.Base(norm))
	base = strings.TrimSuffix(base, ".exe")
	base = strings.TrimSuffix(base, ".cmd")
	base = strings.TrimSuffix(base, ".bat")
	return base
}

func hasFlag(args []string, flags ...string) bool {
	for _, a := range args {
		if slices.Contains(flags, a) {
			return true
		}
	}
	return false
}

func headTailLines(lines []string, head, tail int) string {
	if omitted := len(lines) - head - tail; omitted > 0 {
		lines[head] = fmt.Sprintf("[...%d lines elided...]", omitted)
		copy(lines[head+1:], lines[len(lines)-tail:])
		lines = lines[:head+1+tail]
	}
	return strings.Join(lines, "\n") + "\n"
}

func dedupConsecutiveLines(lines []string) []string {
	out := lines[:0]
	for len(lines) > 0 {
		line := lines[0]
		count := 1
		for count < len(lines) && lines[count] == line {
			count++
		}
		if count > 1 {
			line = fmt.Sprintf("%s (x%d)", line, count)
		}
		out = append(out, line)
		lines = lines[count:]
	}
	return out
}

func truncateLineChars(line string, maxBytes int) string {
	if len(line) <= maxBytes {
		return line
	}
	return capLineUTF8(line, maxBytes)
}

var reFileColonLine = regexp.MustCompile(`^([^\s:][^:]*\.(?:go|rs|ts|tsx|js|jsx|py|c|cc|cpp|h|hpp)):(\d+)(?::(\d+))?:\s*(.+)$`)

func condenseBuildOutput(lines []string, perFileCap, headCap, tailCap int) string {
	byFile, fileOrder, other := groupBuildLines(lines)
	if len(fileOrder) == 0 && len(other) == 0 {
		return ""
	}
	sortBuildFiles(byFile, fileOrder)
	out := appendBuildFiles(nil, byFile, fileOrder, perFileCap)
	out = append(out, dedupConsecutiveLines(other)...)
	return headTailLines(out, headCap, tailCap)
}

var buildNoisePrefixes = []string{
	"Compiling ", "Checking ", "Fresh ", "Finished ", "Downloading ",
	"Downloaded ", "Updating ", "Locking ", "Adding ",
}

func isBuildNoise(trimmed string) bool {
	for _, prefix := range buildNoisePrefixes {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

func groupBuildLines(lines []string) (map[string][]string, []string, []string) {
	byFile := make(map[string][]string)
	var fileOrder, other []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || isBuildNoise(trimmed) {
			continue
		}
		if m := reFileColonLine.FindStringSubmatch(trimmed); m != nil {
			f := m[1]
			if _, ok := byFile[f]; !ok {
				fileOrder = append(fileOrder, f)
			}
			byFile[f] = append(byFile[f], trimmed)
		} else {
			other = append(other, line)
		}
	}
	return byFile, fileOrder, other
}

func sortBuildFiles(byFile map[string][]string, fileOrder []string) {
	sort.SliceStable(fileOrder, func(i, j int) bool {
		if len(byFile[fileOrder[i]]) != len(byFile[fileOrder[j]]) {
			return len(byFile[fileOrder[i]]) > len(byFile[fileOrder[j]])
		}
		return fileOrder[i] < fileOrder[j]
	})
}

func appendBuildFiles(out []string, byFile map[string][]string, fileOrder []string, perFileCap int) []string {
	for _, f := range fileOrder {
		items := dedupConsecutiveLines(byFile[f])
		if len(items) > perFileCap {
			elided := len(items) - perFileCap
			out = append(out, items[:perFileCap]...)
			out = append(out, fmt.Sprintf("[...%d diagnostics elided in %s...]", elided, f))
		} else {
			out = append(out, items...)
		}
	}
	return out
}
