package artifact

import (
	"fmt"
	"path"
	"regexp"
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

	target, args, ok := parseCommandTarget(cmd)
	if !ok {
		return string(raw), false
	}

	stripped := StripANSI(strings.ReplaceAll(string(raw), "\r\n", "\n"))
	if strings.TrimSpace(stripped) == "" {
		return string(raw), false
	}

	// Global machine-readable flag passthrough for non-JSON-native filters.
	if hasGlobalMachineReadableFlag(target, args) {
		return string(raw), false
	}

	var out string
	var matched bool
	switch target {
	case "go_test":
		out, matched = minimizeGoTest(exitCode, stripped)
	case "golangci-lint":
		out, matched = minimizeGolangciLint(stripped)
	case "git_status":
		out, matched = minimizeGitStatus(args, stripped, len(raw))
	case "git_diff":
		out, matched = minimizeGitDiff(args, stripped, len(raw))
	case "git_log":
		out, matched = minimizeGitLog(args, stripped)
	case "pytest":
		out, matched = minimizePytest(exitCode, stripped)
	case "node_test":
		out, matched = minimizeNodeTests(exitCode, stripped)
	case "cargo_test":
		out, matched = minimizeCargoTest(exitCode, stripped)
	case "tsc":
		out, matched = minimizeTSC(stripped)
	default:
		return string(raw), false
	}

	if !matched || out == "" || out == stripped || out == string(raw) {
		return string(raw), false
	}
	return out, true
}

func parseCommandTarget(cmd string) (target string, args []string, ok bool) {
	seg, piped := lastCommandSegment(cmd)
	if piped || strings.TrimSpace(seg) == "" {
		return "", nil, false
	}
	tokens := splitShellTokens(seg)
	if len(tokens) == 0 {
		return "", nil, false
	}

	// Unwrap leading env assignments and common command wrappers.
	idx := 0
	for idx < len(tokens) {
		tok := tokens[idx]
		if isEnvAssign(tok) {
			idx++
			continue
		}
		base := execBaseName(tok)
		switch base {
		case "env", "time", "command", "nohup", "sudo", "doas":
			idx++
			for idx < len(tokens) && strings.HasPrefix(tokens[idx], "-") {
				idx++
			}
			continue
		case "timeout":
			idx++
			for idx < len(tokens) && strings.HasPrefix(tokens[idx], "-") {
				idx++
			}
			if idx < len(tokens) {
				idx++ // duration argument
			}
			continue
		case "npx", "bunx":
			idx++
			for idx < len(tokens) && strings.HasPrefix(tokens[idx], "-") {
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
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--outputjson" || a == "--output-json":
			return true
		case a == "-f" && i+1 < len(args):
			fmtName := strings.ToLower(args[i+1])
			if fmtName != "stylish" && fmtName != "text" && fmtName != "colored-line-number" {
				return true
			}
		case strings.HasPrefix(a, "--format="):
			// Handled explicitly in git_log; passthrough for other tools too.
			return true
		case a == "--format":
			return true
		case target == "git_log" && (a == "--pretty" || strings.HasPrefix(a, "--pretty=")):
			return true
		case (a == "--porcelain" || strings.HasPrefix(a, "--porcelain=")):
			return true
		}
		if target == "tsc" && (a == "--listFiles" || a == "--listEmittedFiles" || a == "--showConfig") {
			return true
		}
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
		for _, f := range flags {
			if a == f {
				return true
			}
		}
	}
	return false
}

func hasFlagPrefix(args []string, prefixes ...string) bool {
	for _, a := range args {
		for _, p := range prefixes {
			if strings.HasPrefix(a, p) {
				return true
			}
		}
	}
	return false
}

func headTailLines(lines []string, head, tail int) []string {
	if len(lines) <= head+tail {
		return lines
	}
	omitted := len(lines) - head - tail
	out := make([]string, 0, head+1+tail)
	out = append(out, lines[:head]...)
	out = append(out, fmt.Sprintf("[...%d lines elided...]", omitted))
	out = append(out, lines[len(lines)-tail:]...)
	return out
}

func dedupConsecutiveLines(lines []string) []string {
	if len(lines) == 0 {
		return nil
	}
	out := make([]string, 0, len(lines))
	prev := lines[0]
	count := 1
	flush := func() {
		if count > 1 {
			out = append(out, fmt.Sprintf("%s (x%d)", prev, count))
		} else {
			out = append(out, prev)
		}
	}
	for i := 1; i < len(lines); i++ {
		if lines[i] == prev {
			count++
			continue
		}
		flush()
		prev = lines[i]
		count = 1
	}
	flush()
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
	var filtered []string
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
		filtered = append(filtered, line)
	}
	if len(filtered) == 0 {
		return ""
	}

	byFile := make(map[string][]string)
	var fileOrder []string
	var other []string
	for _, line := range filtered {
		if m := reFileColonLine.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			f := m[1]
			if _, ok := byFile[f]; !ok {
				fileOrder = append(fileOrder, f)
			}
			byFile[f] = append(byFile[f], strings.TrimSpace(line))
		} else {
			other = append(other, line)
		}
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
	out = headTailLines(out, headCap, tailCap)
	return strings.Join(out, "\n") + "\n"
}
