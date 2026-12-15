package artifact

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

var (
	rePytestDots       = regexp.MustCompile(`^[.sFxXEs ]+(?:\[\s*\d+%\])?$`)
	rePytestSummaryBar = regexp.MustCompile(`^=+\s+(.+?)\s+=+$`)
	rePytestBlockHead  = regexp.MustCompile(`^_{3,}\s+(.+?)\s+_{3,}$`)
)

func minimizePytest(exitCode int, lines []string) string {
	if exitCode == 0 {
		return pytestSuccessOutput(lines)
	}
	return pytestFailureOutput(lines)
}

func pytestSuccessOutput(lines []string) string {
	var summary string
	var xlines []string
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" || isPytestPassNoise(t) {
			continue
		}
		if hasAnyPrefix(t, "XFAIL ", "XPASS ") {
			xlines = append(xlines, t)
			continue
		}
		if s := pytestPassSummary(t); s != "" {
			summary = s
		}
	}
	if summary == "" && len(xlines) == 0 {
		return ""
	}
	var out []string
	if summary != "" {
		out = append(out, "pytest: "+summary)
	}
	out = append(out, xlines...)
	return strings.Join(out, "\n") + "\n"
}

func isPytestPassNoise(t string) bool {
	return isPytestHeaderLine(t) || rePytestDots.MatchString(t) || (strings.Contains(t, "::") && hasAnySubstring(t, " PASSED", " SKIPPED"))
}

func pytestPassSummary(t string) string {
	if m := rePytestSummaryBar.FindStringSubmatch(t); m != nil {
		lower := strings.ToLower(m[1])
		if hasAnySubstring(lower, "passed", "skipped", "no tests ran", "xfailed") {
			return m[1]
		}
	}
	return ""
}

const maxPytestBlocks = 10

type pytestGroup struct {
	header    string
	kind      string
	count     int
	lines     []string
	keepBlock bool
}

func (g *pytestGroup) add(line, t string) {
	if rePytestBlockHead.MatchString(t) {
		g.count++
		g.keepBlock = g.count <= maxPytestBlocks
	}
	if g.keepBlock {
		g.lines = append(g.lines, line)
	}
}

func (g *pytestGroup) appendTo(out []string) []string {
	if g.count == 0 {
		return out
	}
	out = append(out, g.header)
	out = append(out, g.lines...)
	if g.count > maxPytestBlocks {
		out = append(out, fmt.Sprintf("[...%d %s elided...]", g.count-maxPytestBlocks, g.kind))
	}
	return out
}

func pytestBarTitle(t string) string {
	if m := rePytestSummaryBar.FindStringSubmatch(t); m != nil {
		return strings.ToLower(strings.TrimSpace(m[1]))
	}
	return ""
}

func isPytestResult(t string) bool {
	return strings.HasPrefix(t, "FAILED ") || strings.HasPrefix(t, "ERROR ") ||
		strings.HasPrefix(t, "XFAIL ") || strings.HasPrefix(t, "XPASS ")
}

func pytestFailureOutput(lines []string) string {
	errorsGroup := pytestGroup{header: "=== ERRORS ===", kind: "errors"}
	failuresGroup := pytestGroup{header: "=== FAILURES ===", kind: "failures"}
	var active *pytestGroup
	inShort := false
	var shortLines []string
	var finalSummary string
	for _, line := range lines {
		t := strings.TrimSpace(line)
		switch title := pytestBarTitle(t); {
		case title == "errors":
			active, inShort = &errorsGroup, false
			active.keepBlock = false
		case title == "failures":
			active, inShort = &failuresGroup, false
			active.keepBlock = false
		case strings.Contains(title, "short test summary info"):
			active, inShort = nil, true
		case strings.Contains(title, "failed") || strings.Contains(title, "error"):
			active, inShort = nil, false
			finalSummary = t
		case active != nil:
			active.add(line, t)
		case t != "" && (inShort || isPytestResult(t)):
			shortLines = append(shortLines, t)
		}
	}
	var out []string
	for _, group := range []*pytestGroup{&errorsGroup, &failuresGroup} {
		out = group.appendTo(out)
	}
	if len(shortLines) > 0 {
		out = append(out, "=== short test summary info ===")
		out = append(out, shortLines...)
	}
	if finalSummary != "" {
		out = append(out, finalSummary)
	}
	if len(out) == 0 {
		return headTailLines(lines, 100, 60)
	}
	return strings.Join(out, "\n") + "\n"
}

func isPytestHeaderLine(t string) bool {
	lower := strings.ToLower(t)
	return strings.Contains(lower, "test session starts") ||
		strings.HasPrefix(lower, "rootdir:") ||
		strings.HasPrefix(lower, "configfile:") ||
		strings.HasPrefix(lower, "plugins:") ||
		strings.HasPrefix(lower, "platform ") ||
		strings.HasPrefix(lower, "cachedir:") ||
		strings.HasPrefix(lower, "collecting ") ||
		strings.HasPrefix(lower, "collected ")
}

var (
	rePlaywrightFail = regexp.MustCompile(`^\s*\d+\)\s+`)
	reCodeFrameLine  = regexp.MustCompile(`^\s*>?\s*\d+\s*\|`)
	reNodePassCount  = regexp.MustCompile(`(?i)\b\d+\s+passed\b`)
	reBunRanAcross   = regexp.MustCompile(`(?i)^Ran\s+\d+\s+tests?\s+across`)
)

func minimizeNodeTests(exitCode int, lines []string) string {
	if exitCode == 0 {
		return nodeSuccessOutput(lines)
	}
	return nodeFailureOutput(lines)
}

func nodeSuccessOutput(lines []string) string {
	var out []string
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" || isNodePassChatter(t) {
			continue
		}
		if isNodeSummaryLine(t) {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

func nodeFailureOutput(lines []string) string {
	var out []string
	matchedFailure := false
	trailing := 0
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if isNodeFailureTrigger(t, line) {
			matchedFailure = true
			trailing = 10
			out = append(out, line)
			continue
		}
		if trailing > 0 {
			out = append(out, line)
			trailing = nodeNextTrailing(trailing, t)
			continue
		}
		if isNodeSummaryLine(t) {
			out = append(out, line)
		}
	}
	if !matchedFailure {
		return headTailLines(lines, 80, 80)
	}
	return headTailLines(out, 140, 80)
}

func nodeNextTrailing(trailing int, t string) int {
	if isNodeErrorContext(t) {
		return 10
	}
	return trailing - 1
}

func isNodePassChatter(t string) bool {
	return hasAnyPrefix(t, "console.", "Ran all test suites", "(pass)", "PASS ", "\u2713", "\u2714", "\u221a", "\u25cb", "RUN ", "DEV ")
}

func isNodeSummaryLine(t string) bool {
	return hasAnyPrefix(t, "Test Suites:", "Tests:", "Snapshots:", "Time:", "Test Files", "Duration", "Start at") || reNodePassCount.MatchString(t) || reBunRanAcross.MatchString(t) || strings.HasSuffix(t, " pass") || strings.HasSuffix(t, " fail")
}

func isNodeFailureTrigger(t, rawLine string) bool {
	return t == "FAILURES" || strings.Contains(t, "Failed Tests") || hasAnyPrefix(t, "(fail)", "FAIL ", "\u25cf ", "\u2715", "\u00d7", "\u2717", "\u276f") || hasAnySubstring(t, "Error:", "error:", "AssertionError", "TimeoutError") || rePlaywrightFail.MatchString(rawLine) || reCodeFrameLine.MatchString(rawLine)
}

func isNodeErrorContext(t string) bool {
	return hasAnyPrefix(t, "at ", "Expected", "Received", ">", "|", "\u2192") || reCodeFrameLine.MatchString(t)
}

var (
	reCargoRunning    = regexp.MustCompile(`^running\s+\d+\s+tests?$`)
	reCargoResultOk   = regexp.MustCompile(`^test result: ok\.\s+(\d+)\s+passed;\s+(\d+)\s+failed;\s+(\d+)\s+ignored;\s+(\d+)\s+measured;\s+(\d+)\s+filtered out(?:;\s+finished in\s+([0-9.]+)s)?`)
	reCargoTestOkLine = regexp.MustCompile(`^test\s+.+\.\.\.\s+ok$`)
)

type cargoTestTotals struct {
	depth, suites, passed, ignored, measured, filtered, warnings int
	seconds                                                      float64
}

func (c *cargoTestTotals) add(line string) {
	if strings.HasPrefix(line, "warning:") || strings.HasPrefix(line, "warning[") {
		c.warnings++
	}
	if reCargoRunning.MatchString(line) {
		c.depth++
		return
	}
	m := reCargoResultOk.FindStringSubmatch(line)
	if m == nil {
		return
	}
	if c.depth > 0 {
		c.depth--
	}
	// Ignore nested --nocapture test subprocesses (depth > 0 after decrement).
	if c.depth > 0 {
		return
	}
	c.suites++
	c.passed += atoiSafe(m[1])
	c.ignored += atoiSafe(m[3])
	c.measured += atoiSafe(m[4])
	c.filtered += atoiSafe(m[5])
	if m[6] != "" {
		if secs, err := strconv.ParseFloat(m[6], 64); err == nil {
			c.seconds += secs
		}
	}
}

func (c *cargoTestTotals) format() string {
	if c.suites == 0 {
		return ""
	}
	var out strings.Builder
	fmt.Fprintf(&out, "cargo test: %d passed (%d suites", c.passed, c.suites)
	if c.ignored > 0 {
		fmt.Fprintf(&out, ", %d ignored", c.ignored)
	}
	if c.measured > 0 {
		fmt.Fprintf(&out, ", %d measured", c.measured)
	}
	if c.filtered > 0 {
		fmt.Fprintf(&out, ", %d filtered", c.filtered)
	}
	if c.warnings > 0 {
		fmt.Fprintf(&out, ", %d warnings", c.warnings)
	}
	if c.seconds > 0 {
		fmt.Fprintf(&out, ", %.2fs", c.seconds)
	}
	out.WriteString(")\n")
	return out.String()
}

type cargoFailures struct {
	fallback, kept  []string
	inDetail, found bool
}

func (f *cargoFailures) add(line, trimmed string) {
	if !f.found {
		f.fallback = append(f.fallback, line)
	}
	switch {
	case reCargoTestOkLine.MatchString(trimmed):
		return
	case strings.HasPrefix(trimmed, "---- ") && strings.HasSuffix(trimmed, " ----"):
		f.inDetail, f.found = true, true
	case trimmed == "failures:" || strings.HasPrefix(trimmed, "test result: FAILED"):
		f.inDetail, f.found = false, true
	case f.inDetail, strings.HasPrefix(trimmed, "running "):
	case strings.HasPrefix(trimmed, "error:"), strings.HasPrefix(trimmed, "error["),
		strings.HasPrefix(trimmed, "thread '"), strings.Contains(trimmed, "panicked at"),
		strings.HasSuffix(trimmed, "... FAILED"):
		f.found = true
	default:
		return
	}
	f.kept = append(f.kept, line)
}

func minimizeCargoTest(exitCode int, lines []string) string {
	var totals cargoTestTotals
	var hoistedLock string
	failures := cargoFailures{fallback: lines[:0]}
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.Contains(t, "Blocking waiting for file lock") {
			if hoistedLock == "" {
				hoistedLock = t
			}
			continue
		}
		if exitCode == 0 {
			totals.add(t)
		} else {
			failures.add(line, t)
		}
	}

	var out string
	switch {
	case exitCode == 0:
		out = totals.format()
	case failures.found:
		if hoistedLock != "" {
			failures.kept = slices.Insert(failures.kept, 0, hoistedLock)
		}
		return headTailLines(failures.kept, 120, 60)
	default:
		out = condenseBuildOutput(failures.fallback, 20, 120, 60)
	}
	if out != "" && hoistedLock != "" {
		return hoistedLock + "\n" + out
	}
	return out
}

func atoiSafe(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
}

var (
	reTSCParen    = regexp.MustCompile(`^(.+?)\((\d+),(\d+)\):\s*(.+)$`)
	reTSCColon    = regexp.MustCompile(`^((?:[A-Za-z]:)?[^\s:][^:]*):(\d+):(\d+)(?:\s*-\s*|\s*:\s*)(.+)$`)
	reTSCode      = regexp.MustCompile(`\b(TS\d{4,5})\b`)
	reTSGutter    = regexp.MustCompile(`^\s*\d+\s*\|`)
	reTSUnderline = regexp.MustCompile(`^\s*\|?\s*[~^]+\s*$`)
)

func minimizeTSC(lines []string) string {
	collector := newTSCCollector()
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if isTSCNoise(line, t) {
			continue
		}
		collector.add(line, t)
	}
	if collector.total == 0 {
		return ""
	}
	return collector.output()
}

type tscDiag struct {
	file, entry, msg string
}

type tscCollector struct {
	byFile     map[string][]string
	codeCounts map[string]int
	ungrouped  []string
	total      int
}

func newTSCCollector() *tscCollector {
	return &tscCollector{
		byFile:     make(map[string][]string),
		codeCounts: make(map[string]int),
	}
}

func (c *tscCollector) add(line, t string) {
	diag, ok := parseTSCDiag(line, t)
	if !ok {
		if len(c.ungrouped) < 40 {
			c.ungrouped = append(c.ungrouped, truncateLineChars(t, 180))
		}
		return
	}
	c.total++
	c.byFile[diag.file] = append(c.byFile[diag.file], diag.entry)
	if cm := reTSCode.FindStringSubmatch(diag.msg); cm != nil {
		c.codeCounts[cm[1]]++
	}
}

func parseTSCDiag(line, t string) (tscDiag, bool) {
	if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
		return tscDiag{}, false
	}
	var m []string
	if found := reTSCColon.FindStringSubmatch(t); found != nil {
		m = found
	} else if found := reTSCParen.FindStringSubmatch(t); found != nil {
		m = found
	}
	if m == nil {
		return tscDiag{}, false
	}
	return tscDiag{
		file:  m[1],
		entry: truncateLineChars(fmt.Sprintf("%s:%s:%s: %s", m[1], m[2], m[3], m[4]), 180),
		msg:   m[4],
	}, true
}

func isTSCNoise(line, t string) bool {
	return t == "" || reTSGutter.MatchString(line) || reTSUnderline.MatchString(t) || (strings.HasPrefix(t, "Found ") && strings.Contains(t, "error"))
}

func (c *tscCollector) output() string {
	files := sortedTSCFiles(c.byFile)
	var out []string
	out = append(out, fmt.Sprintf("%d diagnostics in %d files", c.total, len(files)))
	if len(c.codeCounts) > 0 {
		out = append(out, "Top codes: "+strings.Join(sortCodeCounts(c.codeCounts), ", "))
	}
	for _, f := range files {
		out = appendTSCFileDiags(out, f, c.byFile[f])
	}
	out = append(out, c.ungrouped...)
	return headTailLines(out, 180, 100)
}

func sortedTSCFiles(byFile map[string][]string) []string {
	files := make([]string, 0, len(byFile))
	for f := range byFile {
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool {
		if len(byFile[files[i]]) != len(byFile[files[j]]) {
			return len(byFile[files[i]]) > len(byFile[files[j]])
		}
		return files[i] < files[j]
	})
	return files
}

func appendTSCFileDiags(out []string, file string, diags []string) []string {
	const maxPerFile = 12
	if len(diags) > maxPerFile {
		out = append(out, diags[:maxPerFile]...)
		out = append(out, fmt.Sprintf("[...%d diagnostics elided in %s...]", len(diags)-maxPerFile, file))
	} else {
		out = append(out, diags...)
	}
	return out
}
