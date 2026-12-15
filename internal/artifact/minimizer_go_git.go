package artifact

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

type goTestJSONEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
	Output  string `json:"Output"`
}

func parseGoTestEvent(line string) *goTestJSONEvent {
	if !strings.HasPrefix(line, "{") || !strings.HasSuffix(line, "}") {
		return nil
	}
	var ev goTestJSONEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil || ev.Action == "" {
		return nil
	}
	return &ev
}

type goTestScan struct {
	decoded                                                  []string
	passed                                                   map[string]bool
	exitCode                                                 int
	jsonDetected, benchmark                                  bool
	okPkgs, skippedTests, plainOk, plainNoTest, plainSkipped int
}

func scanGoTest(exitCode int, lines []string) goTestScan {
	scan := goTestScan{
		passed:   make(map[string]bool),
		exitCode: exitCode,
	}
	for i, line := range lines {
		ev := parseGoTestEvent(strings.TrimSpace(line))
		if ev == nil {
			scan.observePlain(line)
			continue
		}
		if !scan.jsonDetected {
			scan.decoded = lines[:i:i]
			scan.jsonDetected = true
		}
		scan.observeEvent(ev)
	}
	if !scan.jsonDetected {
		scan.decoded = lines
	}
	return scan
}

func (s *goTestScan) observePlain(line string) {
	trimmed := strings.TrimSpace(line)
	s.benchmark = s.benchmark || strings.HasPrefix(trimmed, "Benchmark")
	if s.jsonDetected {
		s.decoded = append(s.decoded, line)
		return
	}
	s.countPlain(line, trimmed)
}

func (s *goTestScan) countPlain(line, trimmed string) {
	switch {
	case strings.HasPrefix(line, "ok\t") || strings.HasPrefix(line, "ok  "):
		s.plainOk++
	case strings.HasPrefix(line, "?\t") || strings.HasPrefix(line, "?   "):
		s.plainNoTest++
	case strings.Contains(strings.ToLower(trimmed), "--- skip"):
		s.plainSkipped++
	}
}

func (s *goTestScan) observeEvent(ev *goTestJSONEvent) {
	for output := range strings.Lines(ev.Output) {
		s.benchmark = s.benchmark || strings.HasPrefix(strings.TrimSpace(output), "Benchmark")
		s.decoded = append(s.decoded, strings.TrimSuffix(output, "\n"))
	}
	s.countEvent(ev)
}

func (s *goTestScan) countEvent(ev *goTestJSONEvent) {
	if s.exitCode != 0 || s.benchmark {
		return
	}
	if ev.Test != "" {
		if ev.Action == "skip" {
			s.skippedTests++
		}
		return
	}
	if ev.Package == "" || s.passed[ev.Package] {
		return
	}
	switch ev.Action {
	case "pass":
		s.passed[ev.Package] = true
		s.okPkgs++
	case "skip":
		s.passed[ev.Package] = false
	}
}

func (s *goTestScan) summary() string {
	okPkgs := s.okPkgs
	noTestPkgs := len(s.passed) - s.okPkgs
	skippedTests := s.skippedTests
	if !s.jsonDetected {
		okPkgs = s.plainOk
		noTestPkgs = s.plainNoTest
		skippedTests = s.plainSkipped
	}
	if okPkgs == 0 && noTestPkgs == 0 && skippedTests == 0 {
		return ""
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
	return b.String()
}

func minimizeGoTest(exitCode int, lines []string) string {
	scan := scanGoTest(exitCode, lines)
	if scan.benchmark {
		return headTailLines(scan.decoded, 140, 80)
	}
	if exitCode != 0 {
		return goTestFailureOutput(scan.decoded)
	}
	return scan.summary()
}

type goFailureLineKind int

const (
	goLineOther goFailureLineKind = iota
	goLineLocation
	goLineKept
)

var goFailurePrefixes = []string{"FAIL", "--- FAIL", "panic:", "goroutine ", "# "}

var goFailureKeywords = []string{"error:", "fatal", "failed", "expected", "actual", "assert", "timeout", "signal", "data race", "race detected"}

func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func hasAnySubstring(s string, substrs ...string) bool {
	for _, substr := range substrs {
		if strings.Contains(s, substr) {
			return true
		}
	}
	return false
}

func classifyGoFailureLine(line string) goFailureLineKind {
	trimmed := strings.TrimSpace(line)
	lower := strings.ToLower(trimmed)
	if strings.Contains(trimmed, ".go:") {
		return goLineLocation
	}
	if hasAnyPrefix(trimmed, goFailurePrefixes...) || hasAnyPrefix(line, "ok\t", "?\t") || hasAnySubstring(lower, goFailureKeywords...) || (strings.Contains(lower, "got") && strings.Contains(lower, "want")) {
		return goLineKept
	}
	return goLineOther
}

func goTestFailureOutput(lines []string) string {
	kept := lines[:0]
	keepNext := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		kind := classifyGoFailureLine(line)
		if kind != goLineOther || (keepNext && trimmed != "") {
			kept = append(kept, line)
		}
		keepNext = kind == goLineLocation
	}
	if len(kept) > 0 {
		lines = dedupConsecutiveLines(kept)
	}
	return headTailLines(lines, 140, 80)
}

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

func minimizeGolangciJSON(trimmed string) string {
	var rep golangciJSONReport
	if err := json.Unmarshal([]byte(trimmed), &rep); err != nil || rep.Issues == nil {
		return ""
	}
	const maxJSONIssues = 40
	var out strings.Builder
	fmt.Fprintf(&out, "golangci-lint: %d issues\n", len(rep.Issues))
	for _, iss := range rep.Issues[:min(len(rep.Issues), maxJSONIssues)] {
		fmt.Fprintf(&out, "%s:%d:%d: %s (%s)\n",
			iss.Pos.Filename, iss.Pos.Line, iss.Pos.Column, iss.Text, iss.FromLinter)
	}
	if len(rep.Issues) > maxJSONIssues {
		fmt.Fprintf(&out, "[...%d issues elided...]\n", len(rep.Issues)-maxJSONIssues)
	}
	return out.String()
}

func minimizeGolangciLint(lines []string) string {
	byFile := make(map[string][]string)
	var fileOrder []string
	var other []string

	for _, line := range lines {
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
		return ""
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
	return headTailLines(out, 160, 80)
}

type gitStatusSummary struct {
	state, branch, divergence, stash       string
	staged, unstaged, untracked, conflicts int
	total                                  int
	paths                                  []string
}

func (s *gitStatusSummary) addPath(pos int, prefix, line string) {
	const maxPaths = 30
	s.total++
	if pos >= maxPaths {
		return
	}
	if len(s.paths) == maxPaths {
		s.paths = s.paths[:maxPaths-1]
	}
	s.paths = slices.Insert(s.paths, pos, prefix+line)
}

func minimizeShortGitStatus(lines []string) string {
	var status gitStatusSummary
	for _, line := range lines {
		if after, ok := strings.CutPrefix(line, "## "); ok {
			status.branch = after
			continue
		}
		if len(line) < 3 {
			continue
		}
		x, y := line[0], line[1]
		switch {
		case x == '?' && y == '?':
			status.untracked++
		case isShortGitConflict(x, y):
			status.conflicts++
		default:
			if x != ' ' && x != '?' {
				status.staged++
			}
			if y != ' ' && y != '?' {
				status.unstaged++
			}
		}
		status.addPath(status.total, "", line)
	}
	return status.format()
}

func isShortGitConflict(x, y byte) bool {
	return x == 'U' || y == 'U' || (x == 'A' && y == 'A') || (x == 'D' && y == 'D')
}

type gitStatusSection int

const (
	secHeader gitStatusSection = iota
	secStaged
	secUnstaged
	secUnmerged
	secUntracked
)

func minimizeGitStatus(lines []string) string {
	status := scanGitStatus(lines)
	if status.branch == "" && status.state == "" && status.total == 0 {
		return ""
	}
	return status.format()
}

func scanGitStatus(lines []string) gitStatusSummary {
	var status gitStatusSummary
	section := secHeader
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if next, handled := nextGitStatusSection(section, trimmed); handled {
			section = next
			continue
		}
		if section == secHeader {
			status.observeHeader(trimmed)
		} else {
			status.observeSectionPath(section, line, trimmed)
		}
	}
	return status
}

func nextGitStatusSection(section gitStatusSection, trimmed string) (gitStatusSection, bool) {
	switch {
	case trimmed == "", strings.HasPrefix(trimmed, "(") && strings.HasSuffix(trimmed, ")"):
		return section, true
	case strings.HasPrefix(trimmed, "Changes to be committed:"):
		return secStaged, true
	case strings.HasPrefix(trimmed, "Changes not staged for commit:"):
		return secUnstaged, true
	case strings.HasPrefix(trimmed, "Unmerged paths:"):
		return secUnmerged, true
	case strings.HasPrefix(trimmed, "Untracked files:"):
		return secUntracked, true
	default:
		return section, false
	}
}

func (s *gitStatusSummary) observeHeader(trimmed string) {
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(trimmed, "On branch ") || strings.HasPrefix(trimmed, "HEAD detached"):
		s.branch = trimmed
	case strings.HasPrefix(trimmed, "Your branch is ") || strings.HasPrefix(trimmed, "Your branch and "):
		s.divergence = trimmed
	case strings.Contains(lower, "stash"):
		s.stash = trimmed
	case s.state == "" && isGitOperationState(lower):
		s.state = trimmed
	}
}

func (s *gitStatusSummary) observeSectionPath(section gitStatusSection, line, trimmed string) {
	if section != secUntracked && s.state == "" && isGitOperationState(strings.ToLower(trimmed)) {
		s.state = trimmed
		return
	}
	if !strings.HasPrefix(line, "\t") && !strings.HasPrefix(line, "        ") {
		return
	}
	s.recordPath(section, trimmed)
}

func (s *gitStatusSummary) recordPath(section gitStatusSection, trimmed string) {
	switch section {
	case secUnmerged:
		s.addPath(s.conflicts, "U ", trimmed)
		s.conflicts++
	case secStaged:
		s.addPath(s.conflicts+s.staged, "S ", trimmed)
		s.staged++
	case secUnstaged:
		s.addPath(s.conflicts+s.staged+s.unstaged, "M ", trimmed)
		s.unstaged++
	case secUntracked:
		s.addPath(s.total, "? ", trimmed)
		s.untracked++
	}
}

func isGitOperationState(lower string) bool {
	return strings.Contains(lower, "rebasing") ||
		strings.Contains(lower, "rebase in progress") ||
		strings.Contains(lower, "cherry-pick") ||
		strings.Contains(lower, "currently reverting") ||
		strings.Contains(lower, "bisecting") ||
		strings.Contains(lower, "am session") ||
		strings.Contains(lower, "unmerged paths")
}

func (s *gitStatusSummary) format() string {
	var out []string
	if s.state != "" {
		out = append(out, "state: "+s.state)
	}
	for _, line := range []string{s.branch, s.divergence, s.stash} {
		if line != "" {
			out = append(out, line)
		}
	}
	counts := fmt.Sprintf("staged: %d, unstaged: %d, untracked: %d", s.staged, s.unstaged, s.untracked)
	if s.conflicts > 0 {
		counts += fmt.Sprintf(", conflicts: %d", s.conflicts)
	}
	out = append(out, counts)
	out = append(out, s.paths...)
	if omitted := s.total - len(s.paths); omitted > 0 {
		out = append(out, fmt.Sprintf("[...%d paths elided...]", omitted))
	}
	return strings.Join(out, "\n") + "\n"
}

var reHunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

type diffHunk struct {
	header  string
	changes []string
	total   int
}

type diffFile struct {
	path           string
	adds, dels     int
	hunks          []diffHunk
	totalHunks     int
	oldRem, newRem int
}

func (f *diffFile) consumeHunkLine(line string, hunk *diffHunk) bool {
	if f.oldRem <= 0 && f.newRem <= 0 {
		return false
	}
	switch {
	case strings.HasPrefix(line, `\`):
		return true
	case strings.HasPrefix(line, "-"):
		f.oldRem--
		f.dels++
	case strings.HasPrefix(line, "+"):
		f.newRem--
		f.adds++
	case line == "", strings.HasPrefix(line, " "):
		if f.oldRem > 0 {
			f.oldRem--
		}
		if f.newRem > 0 {
			f.newRem--
		}
		return true
	default:
		f.oldRem, f.newRem = 0, 0
		return false
	}
	if hunk != nil {
		hunk.total++
		if len(hunk.changes) < 6 {
			hunk.changes = append(hunk.changes, truncateLineChars(line, 180))
		}
	}
	return true
}

const maxChangeFiles = 12

type diffSummary struct {
	files, adds, dels int
	changeFiles       int
	stats, changes    []string
}

func (s *diffSummary) add(f *diffFile) {
	s.files++
	s.adds += f.adds
	s.dels += f.dels
	if s.files <= 20 {
		s.stats = append(s.stats, fmt.Sprintf("%s | %d +%d -%d", f.path, f.adds+f.dels, f.adds, f.dels))
	}
	if isLockOrGeneratedPath(f.path) {
		return
	}
	s.changeFiles++
	if s.changeFiles > maxChangeFiles {
		return
	}
	s.changes = append(s.changes, fmt.Sprintf("diff %s (+%d -%d)", f.path, f.adds, f.dels))
	for _, h := range f.hunks {
		s.changes = append(s.changes, h.header)
		s.changes = append(s.changes, h.changes...)
		if omitted := h.total - len(h.changes); omitted > 0 {
			s.changes = append(s.changes, fmt.Sprintf("[...%d changed lines elided...]", omitted))
		}
	}
	if omitted := f.totalHunks - len(f.hunks); omitted > 0 {
		s.changes = append(s.changes, fmt.Sprintf("[...%d hunks elided...]", omitted))
	}
}

func minimizeGitDiffNames(lines []string) string {
	var out []string
	total := 0
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		total++
		if total <= 20 {
			out = append(out, line)
		}
	}
	if total == len(out) {
		return ""
	}
	out = append(out, fmt.Sprintf("[...%d entries elided...]", total-len(out)))
	return strings.Join(out, "\n") + "\n"
}

func minimizeGitDiff(args, lines []string) string {
	if hasFlag(args, "--name-only", "--name-status", "--numstat") {
		return minimizeGitDiffNames(lines)
	}
	scan := scanGitDiff(lines)
	if scan.file == nil {
		return headTailLines(lines, 100, 60)
	}
	scan.summary.add(scan.file)
	return scan.summary.format()
}

type diffScan struct {
	summary diffSummary
	file    *diffFile
	hunk    *diffHunk
}

// Parse unified diff tracking @@ -a,b +c,d @@ hunk line counters so
// removed "--" or added "++" payload lines are never mistaken for headers.
func scanGitDiff(lines []string) diffScan {
	var scan diffScan
	for _, line := range lines {
		scan.observe(line)
	}
	return scan
}

func (s *diffScan) observe(line string) {
	if s.file != nil && s.file.consumeHunkLine(line, s.hunk) {
		return
	}
	if strings.HasPrefix(line, "diff --git ") {
		s.startFile(line)
		return
	}
	if after, ok := strings.CutPrefix(line, "+++ b/"); s.file != nil && ok {
		s.file.path = after
		return
	}
	if m := reHunkHeader.FindStringSubmatch(line); m != nil {
		s.startHunk(line, m)
	}
}

func (s *diffScan) startFile(line string) {
	if s.file != nil {
		s.summary.add(s.file)
	}
	s.file = &diffFile{path: extractDiffGitPath(line)}
	s.hunk = nil
}

func (s *diffScan) startHunk(line string, m []string) {
	if s.file == nil {
		s.file = &diffFile{path: "patch"}
	}
	s.file.oldRem = parseHunkCount(m[2])
	s.file.newRem = parseHunkCount(m[4])
	s.file.totalHunks++
	s.hunk = nil
	if s.summary.changeFiles < maxChangeFiles && s.file.totalHunks <= 8 {
		s.file.hunks = append(s.file.hunks, diffHunk{header: line})
		s.hunk = &s.file.hunks[len(s.file.hunks)-1]
	}
}

func (s *diffSummary) format() string {
	out := s.stats
	if omitted := s.files - len(out); omitted > 0 {
		out = append(out, fmt.Sprintf("[...%d files elided...]", omitted))
	}
	out = append(out, fmt.Sprintf("%d files changed, +%d -%d", s.files, s.adds, s.dels))
	out = append(out, "--- Changes ---")
	out = append(out, s.changes...)
	if s.changeFiles > maxChangeFiles {
		out = append(out, fmt.Sprintf("[...%d files elided from changes...]", s.changeFiles-maxChangeFiles))
	}
	return strings.Join(out, "\n") + "\n"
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
	limit := min(len(list), 8)
	parts := make([]string, 0, limit)
	for i := range limit {
		parts = append(parts, fmt.Sprintf("%s (%d)", list[i].code, list[i].count))
	}
	return parts
}
