package artifact

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// --- 1. go test ---

type goTestJSONEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
	Output  string `json:"Output"`
}

func minimizeGoTest(exitCode int, stripped string) (string, bool) {
	rawLines := splitLinesPreserve(stripped)
	if len(rawLines) == 0 {
		return "", false
	}

	// Opportunistically decode `go test -json` events.
	var decodedLines []string
	var jsonEvents []goTestJSONEvent
	jsonDetected := false
	for _, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
			var ev goTestJSONEvent
			if err := json.Unmarshal([]byte(trimmed), &ev); err == nil && ev.Action != "" {
				jsonDetected = true
				jsonEvents = append(jsonEvents, ev)
				if ev.Output != "" {
					for _, ol := range splitLinesPreserve(ev.Output) {
						decodedLines = append(decodedLines, ol)
					}
				}
				continue
			}
		}
		decodedLines = append(decodedLines, line)
	}

	// Benchmark bypass: preserve benchmark output via head_tail(140, 80).
	for _, line := range decodedLines {
		if strings.HasPrefix(strings.TrimSpace(line), "Benchmark") {
			capped := headTailLines(decodedLines, 140, 80)
			return strings.Join(capped, "\n") + "\n", true
		}
	}

	if exitCode == 0 {
		okPkgs := 0
		noTestPkgs := 0
		skippedTests := 0

		if jsonDetected {
			seenPkg := make(map[string]string)
			for _, ev := range jsonEvents {
				if ev.Test == "" && ev.Package != "" {
					switch ev.Action {
					case "pass":
						seenPkg[ev.Package] = "ok"
					case "skip":
						if seenPkg[ev.Package] == "" {
							seenPkg[ev.Package] = "notest"
						}
					}
				} else if ev.Test != "" && ev.Action == "skip" {
					skippedTests++
				}
			}
			for _, st := range seenPkg {
				if st == "ok" {
					okPkgs++
				} else if st == "notest" {
					noTestPkgs++
				}
			}
		} else {
			for _, line := range decodedLines {
				trimmed := strings.TrimSpace(line)
				switch {
				case strings.HasPrefix(line, "ok\t") || strings.HasPrefix(line, "ok  "):
					okPkgs++
				case strings.HasPrefix(line, "?\t") || strings.HasPrefix(line, "?   "):
					noTestPkgs++
				case strings.Contains(strings.ToLower(trimmed), "--- skip"):
					skippedTests++
				}
			}
		}

		if okPkgs == 0 && noTestPkgs == 0 && skippedTests == 0 {
			return "", false
		}
		var b strings.Builder
		fmt.Fprintf(&b, "go test: %d packages ok", okPkgs)
		if noTestPkgs > 0 {
			fmt.Fprintf(&b, ", %d no tests", noTestPkgs)
		}
		if skippedTests > 0 {
			fmt.Fprintf(&b, ", %d tests skipped", skippedTests)
		}
		b.WriteByte('\n')
		return b.String(), true
	}

	// exitCode != 0: extract failures, panics, locations (+1 following line), errors, package summaries.
	var kept []string
	keepNext := false
	for _, line := range decodedLines {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)

		isLoc := strings.Contains(trimmed, ".go:")
		isKeep := strings.HasPrefix(trimmed, "FAIL") ||
			strings.HasPrefix(trimmed, "--- FAIL") ||
			strings.HasPrefix(trimmed, "panic:") ||
			strings.HasPrefix(trimmed, "goroutine ") ||
			strings.HasPrefix(trimmed, "# ") ||
			strings.HasPrefix(line, "ok\t") ||
			strings.HasPrefix(line, "?\t") ||
			isLoc ||
			strings.Contains(lower, "error:") ||
			strings.Contains(lower, "fatal") ||
			strings.Contains(lower, "failed") ||
			strings.Contains(lower, "expected") ||
			strings.Contains(lower, "actual") ||
			(strings.Contains(lower, "got") && strings.Contains(lower, "want")) ||
			strings.Contains(lower, "assert") ||
			strings.Contains(lower, "timeout") ||
			strings.Contains(lower, "signal") ||
			strings.Contains(lower, "data race") ||
			strings.Contains(lower, "race detected")

		if isKeep {
			kept = append(kept, line)
			keepNext = isLoc
			continue
		}
		if keepNext {
			if trimmed != "" {
				kept = append(kept, line)
			}
			keepNext = false
		}
	}

	if len(kept) == 0 {
		capped := headTailLines(decodedLines, 140, 80)
		return strings.Join(capped, "\n") + "\n", true
	}

	deduped := dedupConsecutiveLines(kept)
	capped := headTailLines(deduped, 140, 80)
	return strings.Join(capped, "\n") + "\n", true
}

// --- 2. golangci-lint ---

type golangciJSONReport struct {
	Issues []struct {
		FromLinter string `json:"FromLinter"`
		Text       string `json:"Text"`
		Pos        struct {
			Filename string `json:"Filename"`
			Line     int    `json:"Line"`
			Column   int    `json:"Column"`
		} `json:"Pos"`
	} `json:"Issues"`
}

var reGolangciLine = regexp.MustCompile(`^([^\s:][^:]*):(\d+)(?::(\d+))?:\s*(.+)$`)

func minimizeGolangciLint(stripped string) (string, bool) {
	trimmedAll := strings.TrimSpace(stripped)
	if strings.HasPrefix(trimmedAll, "{") {
		var rep golangciJSONReport
		if err := json.Unmarshal([]byte(trimmedAll), &rep); err == nil && rep.Issues != nil {
			const maxJSONIssues = 40
			var out []string
			out = append(out, fmt.Sprintf("golangci-lint: %d issues", len(rep.Issues)))
			limit := len(rep.Issues)
			if limit > maxJSONIssues {
				limit = maxJSONIssues
			}
			for i := 0; i < limit; i++ {
				iss := rep.Issues[i]
				out = append(out, fmt.Sprintf("%s:%d:%d: %s (%s)",
					iss.Pos.Filename, iss.Pos.Line, iss.Pos.Column, iss.Text, iss.FromLinter))
			}
			if len(rep.Issues) > maxJSONIssues {
				out = append(out, fmt.Sprintf("[...%d issues elided...]", len(rep.Issues)-maxJSONIssues))
			}
			return strings.Join(out, "\n") + "\n", true
		}
	}

	rawLines := splitLinesPreserve(stripped)
	byFile := make(map[string][]string)
	var fileOrder []string
	var other []string

	for _, line := range rawLines {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "level=info") || strings.HasPrefix(t, "level=warning") {
			continue
		}
		if m := reGolangciLine.FindStringSubmatch(t); m != nil {
			f := m[1]
			if _, ok := byFile[f]; !ok {
				fileOrder = append(fileOrder, f)
			}
			byFile[f] = append(byFile[f], t)
		} else {
			other = append(other, line)
		}
	}

	if len(fileOrder) == 0 && len(other) == 0 {
		return "", false
	}

	const maxPerFile = 24
	var out []string
	for _, f := range fileOrder {
		items := byFile[f]
		if len(items) > maxPerFile {
			out = append(out, items[:maxPerFile]...)
			out = append(out, fmt.Sprintf("[...%d issues elided in %s...]", len(items)-maxPerFile, f))
		} else {
			out = append(out, items...)
		}
	}
	out = append(out, other...)
	out = headTailLines(out, 160, 80)
	return strings.Join(out, "\n") + "\n", true
}

// --- 3. git status ---

func minimizeGitStatus(args []string, stripped string, rawBytes int) (string, bool) {
	if hasFlag(args, "--porcelain", "-z", "--null") || hasFlagPrefix(args, "--porcelain=") {
		return "", false
	}
	if (hasFlag(args, "-s", "--short")) && rawBytes <= InlineMaxBytes {
		return "", false
	}

	lines := splitLinesPreserve(stripped)
	if len(lines) == 0 {
		return "", false
	}

	// Short format > 16 KiB condensation.
	if hasFlag(args, "-s", "--short") {
		var branch string
		var staged, unstaged, untracked, conflicts int
		var paths []string
		for _, line := range lines {
			if strings.HasPrefix(line, "## ") {
				branch = strings.TrimPrefix(line, "## ")
				continue
			}
			if len(line) < 3 {
				continue
			}
			x, y := line[0], line[1]
			switch {
			case x == '?' && y == '?':
				untracked++
			case x == 'U' || y == 'U' || (x == 'A' && y == 'A') || (x == 'D' && y == 'D'):
				conflicts++
			default:
				if x != ' ' && x != '?' {
					staged++
				}
				if y != ' ' && y != '?' {
					unstaged++
				}
			}
			paths = append(paths, line)
		}
		return formatGitStatusSummary("", branch, "", "", staged, unstaged, untracked, conflicts, paths), true
	}

	// Standard long `git status`.
	const (
		secHeader    = 0
		secStaged    = 1
		secUnstaged  = 2
		secUnmerged  = 3
		secUntracked = 4
	)
	section := secHeader
	var stateLine, branchLine, divLine, stashLine string
	var stagedPaths, unstagedPaths, untrackedPaths, conflictPaths []string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)

		switch {
		case strings.HasPrefix(trimmed, "Changes to be committed:"):
			section = secStaged
			continue
		case strings.HasPrefix(trimmed, "Changes not staged for commit:"):
			section = secUnstaged
			continue
		case strings.HasPrefix(trimmed, "Unmerged paths:"):
			section = secUnmerged
			continue
		case strings.HasPrefix(trimmed, "Untracked files:"):
			section = secUntracked
			continue
		}

		// Skip parenthesized hint lines.
		if strings.HasPrefix(trimmed, "(") && strings.HasSuffix(trimmed, ")") {
			continue
		}

		if section == secHeader {
			switch {
			case strings.HasPrefix(trimmed, "On branch ") || strings.HasPrefix(trimmed, "HEAD detached"):
				branchLine = trimmed
			case strings.HasPrefix(trimmed, "Your branch is ") || strings.HasPrefix(trimmed, "Your branch and "):
				divLine = trimmed
			case strings.Contains(lower, "stash"):
				stashLine = trimmed
			case isGitOperationState(lower):
				if stateLine == "" {
					stateLine = trimmed
				}
			}
			continue
		}

		// State detection ONLY outside untracked section.
		if section != secUntracked && stateLine == "" && isGitOperationState(lower) {
			stateLine = trimmed
			continue
		}

		if strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "        ") {
			switch section {
			case secStaged:
				stagedPaths = append(stagedPaths, "S "+trimmed)
			case secUnstaged:
				unstagedPaths = append(unstagedPaths, "M "+trimmed)
			case secUnmerged:
				conflictPaths = append(conflictPaths, "U "+trimmed)
			case secUntracked:
				untrackedPaths = append(untrackedPaths, "? "+trimmed)
			}
		}
	}

	if branchLine == "" && stateLine == "" && len(stagedPaths) == 0 && len(unstagedPaths) == 0 && len(untrackedPaths) == 0 && len(conflictPaths) == 0 {
		return "", false
	}

	var allPaths []string
	allPaths = append(allPaths, conflictPaths...)
	allPaths = append(allPaths, stagedPaths...)
	allPaths = append(allPaths, unstagedPaths...)
	allPaths = append(allPaths, untrackedPaths...)

	return formatGitStatusSummary(
		stateLine, branchLine, divLine, stashLine,
		len(stagedPaths), len(unstagedPaths), len(untrackedPaths), len(conflictPaths),
		allPaths,
	), true
}

func isGitOperationState(lower string) bool {
	return strings.Contains(lower, "rebasing") ||
		strings.Contains(lower, "rebase in progress") ||
		strings.Contains(lower, "cherry-pick") ||
		strings.Contains(lower, "currently reverting") ||
		strings.Contains(lower, "bisecting") ||
		strings.Contains(lower, "am session") ||
		strings.Contains(lower, "unmerged paths") ||
		strings.Contains(lower, "you have unmerged paths")
}

func formatGitStatusSummary(stateLine, branchLine, divLine, stashLine string, staged, unstaged, untracked, conflicts int, paths []string) string {
	var out []string
	if stateLine != "" {
		out = append(out, "state: "+stateLine)
	}
	if branchLine != "" {
		out = append(out, branchLine)
	}
	if divLine != "" {
		out = append(out, divLine)
	}
	if stashLine != "" {
		out = append(out, stashLine)
	}
	counts := fmt.Sprintf("staged: %d, unstaged: %d, untracked: %d", staged, unstaged, untracked)
	if conflicts > 0 {
		counts += fmt.Sprintf(", conflicts: %d", conflicts)
	}
	out = append(out, counts)

	const maxPaths = 30
	limit := len(paths)
	if limit > maxPaths {
		limit = maxPaths
	}
	out = append(out, paths[:limit]...)
	if len(paths) > maxPaths {
		out = append(out, fmt.Sprintf("[...%d paths elided...]", len(paths)-maxPaths))
	}
	return strings.Join(out, "\n") + "\n"
}

// --- 4. git diff ---

var reHunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

type diffHunk struct {
	header  string
	changes []string
	total   int
}

type diffFile struct {
	path   string
	adds   int
	dels   int
	hunks  []diffHunk
	isLock bool
}

func minimizeGitDiff(args []string, stripped string, rawBytes int) (string, bool) {
	if hasFlag(args, "--word-diff", "--color-words", "--summary") ||
		hasFlagPrefix(args, "--word-diff=", "--color-words=") {
		return "", false
	}
	// Whole patches <= 16 KiB pass through untouched.
	if rawBytes <= InlineMaxBytes {
		return "", false
	}

	lines := splitLinesPreserve(stripped)
	if len(lines) == 0 {
		return "", false
	}

	if hasFlag(args, "--name-only", "--name-status", "--numstat") {
		var nonEmpty []string
		for _, line := range lines {
			if strings.TrimSpace(line) != "" {
				nonEmpty = append(nonEmpty, line)
			}
		}
		if len(nonEmpty) <= 20 {
			return "", false
		}
		out := append([]string{}, nonEmpty[:20]...)
		out = append(out, fmt.Sprintf("[...%d entries elided...]", len(nonEmpty)-20))
		return strings.Join(out, "\n") + "\n", true
	}

	// Parse unified diff tracking @@ -a,b +c,d @@ hunk line counters so
	// removed "--" or added "++" payload lines are never mistaken for headers.
	var files []*diffFile
	var curFile *diffFile
	var curHunk *diffHunk
	oldRem := 0
	newRem := 0

	for _, line := range lines {
		inHunk := oldRem > 0 || newRem > 0
		if inHunk {
			if strings.HasPrefix(line, `\`) {
				continue
			}
			if strings.HasPrefix(line, "-") {
				oldRem--
				if curFile != nil {
					curFile.dels++
					if curHunk != nil {
						curHunk.total++
						if len(curHunk.changes) < 6 {
							curHunk.changes = append(curHunk.changes, truncateLineChars(line, 180))
						}
					}
				}
				continue
			}
			if strings.HasPrefix(line, "+") {
				newRem--
				if curFile != nil {
					curFile.adds++
					if curHunk != nil {
						curHunk.total++
						if len(curHunk.changes) < 6 {
							curHunk.changes = append(curHunk.changes, truncateLineChars(line, 180))
						}
					}
				}
				continue
			}
			if strings.HasPrefix(line, " ") || line == "" {
				if oldRem > 0 {
					oldRem--
				}
				if newRem > 0 {
					newRem--
				}
				continue
			}
			// Unexpected header line terminates hunk cleanly.
			oldRem = 0
			newRem = 0
			curHunk = nil
		}

		if strings.HasPrefix(line, "diff --git ") {
			p := extractDiffGitPath(line)
			curFile = &diffFile{path: p, isLock: isLockOrGeneratedPath(p)}
			files = append(files, curFile)
			curHunk = nil
			continue
		}
		if curFile != nil && strings.HasPrefix(line, "+++ b/") {
			curFile.path = strings.TrimPrefix(line, "+++ b/")
			curFile.isLock = isLockOrGeneratedPath(curFile.path)
			continue
		}
		if m := reHunkHeader.FindStringSubmatch(line); m != nil {
			if curFile == nil {
				curFile = &diffFile{path: "patch"}
				files = append(files, curFile)
			}
			oldRem = parseHunkCount(m[2])
			newRem = parseHunkCount(m[4])
			curFile.hunks = append(curFile.hunks, diffHunk{header: line})
			curHunk = &curFile.hunks[len(curFile.hunks)-1]
			continue
		}
	}

	if len(files) == 0 {
		capped := headTailLines(lines, 100, 60)
		return strings.Join(capped, "\n") + "\n", true
	}

	var out []string
	totalAdds, totalDels := 0, 0
	for _, f := range files {
		totalAdds += f.adds
		totalDels += f.dels
	}

	// Top 20 file stat summary.
	statCap := len(files)
	if statCap > 20 {
		statCap = 20
	}
	for i := 0; i < statCap; i++ {
		f := files[i]
		out = append(out, fmt.Sprintf("%s | %d +%d -%d", f.path, f.adds+f.dels, f.adds, f.dels))
	}
	if len(files) > 20 {
		out = append(out, fmt.Sprintf("[...%d files elided...]", len(files)-20))
	}
	out = append(out, fmt.Sprintf("%d files changed, +%d -%d", len(files), totalAdds, totalDels))

	// Top 12 files x 8 hunks x 6 changed lines.
	out = append(out, "--- Changes ---")
	shownFiles := 0
	elidedFiles := 0
	for _, f := range files {
		if f.isLock {
			continue
		}
		if shownFiles >= 12 {
			elidedFiles++
			continue
		}
		shownFiles++
		out = append(out, fmt.Sprintf("diff %s (+%d -%d)", f.path, f.adds, f.dels))
		hunkCap := len(f.hunks)
		if hunkCap > 8 {
			hunkCap = 8
		}
		for hi := 0; hi < hunkCap; hi++ {
			h := f.hunks[hi]
			out = append(out, h.header)
			out = append(out, h.changes...)
			if h.total > len(h.changes) {
				out = append(out, fmt.Sprintf("[...%d changed lines elided...]", h.total-len(h.changes)))
			}
		}
		if len(f.hunks) > 8 {
			out = append(out, fmt.Sprintf("[...%d hunks elided...]", len(f.hunks)-8))
		}
	}
	if elidedFiles > 0 {
		out = append(out, fmt.Sprintf("[...%d files elided from changes...]", elidedFiles))
	}

	return strings.Join(out, "\n") + "\n", true
}

func parseHunkCount(s string) int {
	if s == "" {
		return 1
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func extractDiffGitPath(line string) string {
	fields := strings.Fields(line)
	if len(fields) >= 4 {
		return strings.TrimPrefix(fields[3], "b/")
	}
	return strings.TrimPrefix(line, "diff --git ")
}

func isLockOrGeneratedPath(p string) bool {
	base := strings.ToLower(path.Base(p))
	switch base {
	case "package-lock.json", "yarn.lock", "pnpm-lock.yaml", "cargo.lock", "go.sum", "poetry.lock", "composer.lock":
		return true
	}
	return false
}

// --- 5. git log ---

func minimizeGitLog(args []string, stripped string) (string, bool) {
	if hasFlag(args, "--format", "--pretty") || hasFlagPrefix(args, "--format=", "--pretty=") {
		return "", false
	}
	lines := splitLinesPreserve(stripped)
	if len(lines) <= 48 {
		return "", false
	}
	capped := headTailLines(lines, 32, 16)
	return strings.Join(capped, "\n") + "\n", true
}

// Sort helper used by tsc/lint minimizers.
func sortCodeCounts(counts map[string]int) []string {
	type kv struct {
		code  string
		count int
	}
	list := make([]kv, 0, len(counts))
	for k, v := range counts {
		list = append(list, kv{code: k, count: v})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].count != list[j].count {
			return list[i].count > list[j].count
		}
		return list[i].code < list[j].code
	})
	limit := len(list)
	if limit > 8 {
		limit = 8
	}
	parts := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		parts = append(parts, fmt.Sprintf("%s (%d)", list[i].code, list[i].count))
	}
	return parts
}
