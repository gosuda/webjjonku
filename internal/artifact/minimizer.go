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

	idx := 0
	for idx < len(tokens) {
		tok := tokens[idx]
		if isEnvAssign(tok) {
			idx++
			continue
		}
		base := execBaseName(tok)
		switch base {
		case "env", "time", "command", "nohup", "sudo", "doas", "npx", "bunx", "timeout":
			idx++
			for idx < len(tokens) && strings.HasPrefix(tokens[idx], "-") {
				idx++
			}
			if base == "timeout" && idx < len(tokens) {
				idx++
			}
			continue
		case "pnpm", "yarn":
			if idx+1 < len(tokens) {
				next := tokens[idx+1]
				if next == "exec" || next == "dlx" || next == "run" {
					idx += 2
					continue
				}
				switch execBaseName(next) {
				case "jest", "vitest", "tsc":
					idx++
					continue
				}
			}
		}
		break
	}
	if idx >= len(tokens) {
		return "", nil, false
	}

	exe := execBaseName(tokens[idx])
	rest := tokens[idx+1:]

	switch exe {
	case "go":
		if len(rest) > 0 && rest[0] == "test" {
			return "go_test", rest[1:], true
		}
	case "golangci-lint":
		return "golangci-lint", rest, true
	case "git":
		sub, subArgs := extractGitSubcommand(rest)
		switch sub {
		case "status":
			return "git_status", subArgs, true
		case "diff":
			return "git_diff", subArgs, true
		case "log":
			return "git_log", subArgs, true
		}
	case "pytest", "py.test":
		return "pytest", rest, true
	case "python", "python3", "py":
		for i := 0; i+1 < len(rest); i++ {
			if rest[i] == "-m" && rest[i+1] == "pytest" {
				return "pytest", rest[i+2:], true
			}
		}
	case "jest", "vitest":
		return "node_test", rest, true
	case "bun":
		if len(rest) > 0 && rest[0] == "test" {
			return "node_test", rest[1:], true
		}
	case "cargo":
		if len(rest) > 0 && (rest[0] == "test" || rest[0] == "nextest") {
			return "cargo_test", rest[1:], true
		}
	case "tsc":
		return "tsc", rest, true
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

func lastCommandSegment(cmd string) (segment string, hasPipe bool) {
	var inSingle, inDouble, escaped bool
	lastStart := 0
	n := len(cmd)
	for i := 0; i < n; i++ {
		ch := cmd[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle || inDouble {
			continue
		}
		switch ch {
		case ';':
			lastStart = i + 1
			hasPipe = false
		case '&':
			if i+1 < n && cmd[i+1] == '&' {
				i++
				lastStart = i + 1
				hasPipe = false
			}
		case '|':
			if i+1 < n && cmd[i+1] == '|' {
				i++
				lastStart = i + 1
				hasPipe = false
			} else {
				hasPipe = true
			}
		}
	}
	return strings.TrimSpace(cmd[lastStart:]), hasPipe
}

func splitShellTokens(s string) []string {
	var tokens []string
	var cur strings.Builder
	var inSingle, inDouble, escaped, inToken bool

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			inToken = true
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			inToken = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			inToken = true
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			inToken = true
			continue
		}
		if !inSingle && !inDouble && (ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r') {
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

func isEnvAssign(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	name := tok[:eq]
	for i := 0; i < len(name); i++ {
		c := name[i]
		if i == 0 && !(c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')) {
			return false
		}
		if !(c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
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
	byFile := make(map[string][]string)
	var fileOrder, other []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "Compiling ") ||
			strings.HasPrefix(trimmed, "Checking ") ||
			strings.HasPrefix(trimmed, "Fresh ") ||
			strings.HasPrefix(trimmed, "Finished ") ||
			strings.HasPrefix(trimmed, "Downloading ") ||
			strings.HasPrefix(trimmed, "Downloaded ") ||
			strings.HasPrefix(trimmed, "Updating ") ||
			strings.HasPrefix(trimmed, "Locking ") ||
			strings.HasPrefix(trimmed, "Adding ") {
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
	if len(fileOrder) == 0 && len(other) == 0 {
		return ""
	}

	sort.SliceStable(fileOrder, func(i, j int) bool {
		if len(byFile[fileOrder[i]]) != len(byFile[fileOrder[j]]) {
			return len(byFile[fileOrder[i]]) > len(byFile[fileOrder[j]])
		}
		return fileOrder[i] < fileOrder[j]
	})

	var out []string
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
	out = append(out, dedupConsecutiveLines(other)...)
	return headTailLines(out, headCap, tailCap)
}
