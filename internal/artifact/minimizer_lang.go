package artifact

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// --- 6. pytest ---

var (
	rePytestDots       = regexp.MustCompile(`^[.sFxXEs ]+(?:\[\s*\d+%\])?$`)
	rePytestSummaryBar = regexp.MustCompile(`^=+\s+(.+?)\s+=+$`)
	rePytestBlockHead  = regexp.MustCompile(`^_{3,}\s+(.+?)\s+_{3,}$`)
)

func minimizePytest(exitCode int, stripped string) (string, bool) {
	lines := splitLinesPreserve(stripped)
	if len(lines) == 0 {
		return "", false
	}

	if exitCode == 0 {
		var summary string
		var xlines []string
		for _, line := range lines {
			t := strings.TrimSpace(line)
			if t == "" {
				continue
			}
			if isPytestHeaderLine(t) || rePytestDots.MatchString(t) {
				continue
			}
			if strings.Contains(t, "::") && (strings.Contains(t, " PASSED") || strings.Contains(t, " SKIPPED")) {
				continue
			}
			if strings.HasPrefix(t, "XFAIL ") || strings.HasPrefix(t, "XPASS ") {
				xlines = append(xlines, t)
				continue
			}
			if m := rePytestSummaryBar.FindStringSubmatch(t); m != nil {
				lower := strings.ToLower(m[1])
				if strings.Contains(lower, "passed") || strings.Contains(lower, "skipped") || strings.Contains(lower, "no tests ran") || strings.Contains(lower, "xfailed") {
					summary = m[1]
				}
			}
		}
		if summary == "" && len(xlines) == 0 {
			return "", false
		}
		var out []string
		if summary != "" {
			out = append(out, "pytest: "+summary)
		}
		out = append(out, xlines...)
		return strings.Join(out, "\n") + "\n", true
	}

	// exitCode != 0: separate caps of 10 for ERRORS vs FAILURES + uncapped short test summary info.
	const maxPytestBlocks = 10
	const (
		secNone     = 0
		secErrors   = 1
		secFailures = 2
		secShort    = 3
	)
	section := secNone
	var errBlocks [][]string
	var failBlocks [][]string
	var curBlock []string
	var shortLines []string
	var finalSummary string

	flushBlock := func() {
		if len(curBlock) == 0 {
			return
		}
		switch section {
		case secErrors:
			errBlocks = append(errBlocks, curBlock)
		case secFailures:
			failBlocks = append(failBlocks, curBlock)
		}
		curBlock = nil
	}

	for _, line := range lines {
		t := strings.TrimSpace(line)
		if m := rePytestSummaryBar.FindStringSubmatch(t); m != nil {
			title := strings.TrimSpace(m[1])
			upper := strings.ToUpper(title)
			switch {
			case upper == "ERRORS":
				flushBlock()
				section = secErrors
				continue
			case upper == "FAILURES":
				flushBlock()
				section = secFailures
				continue
			case strings.Contains(strings.ToLower(title), "short test summary info"):
				flushBlock()
				section = secShort
				continue
			case strings.Contains(strings.ToLower(title), "failed") || strings.Contains(strings.ToLower(title), "error"):
				flushBlock()
				section = secNone
				finalSummary = t
				continue
			}
		}

		switch section {
		case secErrors, secFailures:
			if rePytestBlockHead.MatchString(t) {
				flushBlock()
				curBlock = []string{line}
			} else if len(curBlock) > 0 {
				curBlock = append(curBlock, line)
			}
		case secShort:
			if t != "" {
				shortLines = append(shortLines, t)
			}
		default:
			if strings.HasPrefix(t, "FAILED ") || strings.HasPrefix(t, "ERROR ") ||
				strings.HasPrefix(t, "XFAIL ") || strings.HasPrefix(t, "XPASS ") {
				shortLines = append(shortLines, t)
			}
		}
	}
	flushBlock()

	if len(errBlocks) == 0 && len(failBlocks) == 0 && len(shortLines) == 0 && finalSummary == "" {
		capped := headTailLines(lines, 100, 60)
		return strings.Join(capped, "\n") + "\n", true
	}

	var out []string
	if len(errBlocks) > 0 {
		out = append(out, "=== ERRORS ===")
		limit := len(errBlocks)
		if limit > maxPytestBlocks {
			limit = maxPytestBlocks
		}
		for i := 0; i < limit; i++ {
			out = append(out, errBlocks[i]...)
		}
		if len(errBlocks) > maxPytestBlocks {
			out = append(out, fmt.Sprintf("[...%d errors elided...]", len(errBlocks)-maxPytestBlocks))
		}
	}
	if len(failBlocks) > 0 {
		out = append(out, "=== FAILURES ===")
		limit := len(failBlocks)
		if limit > maxPytestBlocks {
			limit = maxPytestBlocks
		}
		for i := 0; i < limit; i++ {
			out = append(out, failBlocks[i]...)
		}
		if len(failBlocks) > maxPytestBlocks {
			out = append(out, fmt.Sprintf("[...%d failures elided...]", len(failBlocks)-maxPytestBlocks))
		}
	}
	if len(shortLines) > 0 {
		out = append(out, "=== short test summary info ===")
		out = append(out, shortLines...)
	}
	if finalSummary != "" {
		out = append(out, finalSummary)
	}
	return strings.Join(out, "\n") + "\n", true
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

// --- 7. jest / vitest / bun test ---

var (
	rePlaywrightFail = regexp.MustCompile(`^\s*\d+\)\s+`)
	reCodeFrameLine  = regexp.MustCompile(`^\s*>?\s*\d+\s*\|`)
	reNodePassCount  = regexp.MustCompile(`(?i)\b\d+\s+passed\b`)
	reBunRanAcross   = regexp.MustCompile(`(?i)^Ran\s+\d+\s+tests?\s+across`)
)

func minimizeNodeTests(exitCode int, stripped string) (string, bool) {
	lines := splitLinesPreserve(stripped)
	if len(lines) == 0 {
		return "", false
	}

	if exitCode == 0 {
		var out []string
		for _, line := range lines {
			t := strings.TrimSpace(line)
			if t == "" {
				continue
			}
			if isNodePassChatter(t) {
				continue
			}
			if isNodeSummaryLine(t) {
				out = append(out, t)
			}
		}
		if len(out) == 0 {
			return "", false
		}
		return strings.Join(out, "\n") + "\n", true
	}

	// exitCode != 0: keep summary lines + failure blocks with 10-line refreshed context.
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
			if isNodeErrorContext(t) {
				trailing = 10
			} else {
				trailing--
			}
			continue
		}
		if isNodeSummaryLine(t) {
			out = append(out, line)
		}
	}

	if !matchedFailure {
		capped := headTailLines(lines, 80, 80)
		return strings.Join(capped, "\n") + "\n", true
	}
	capped := headTailLines(out, 140, 80)
	return strings.Join(capped, "\n") + "\n", true
}

func isNodePassChatter(t string) bool {
	return strings.HasPrefix(t, "console.") ||
		strings.HasPrefix(t, "Ran all test suites") ||
		strings.HasPrefix(t, "(pass)") ||
		strings.HasPrefix(t, "PASS ") ||
		strings.HasPrefix(t, "\u2713") ||
		strings.HasPrefix(t, "\u2714") ||
		strings.HasPrefix(t, "\u221a") ||
		strings.HasPrefix(t, "\u25cb") ||
		strings.HasPrefix(t, "RUN ") ||
		strings.HasPrefix(t, "DEV ")
}

func isNodeSummaryLine(t string) bool {
	return strings.HasPrefix(t, "Test Suites:") ||
		strings.HasPrefix(t, "Tests:") ||
		strings.HasPrefix(t, "Snapshots:") ||
		strings.HasPrefix(t, "Time:") ||
		strings.HasPrefix(t, "Test Files") ||
		strings.HasPrefix(t, "Duration") ||
		strings.HasPrefix(t, "Start at") ||
		reNodePassCount.MatchString(t) ||
		reBunRanAcross.MatchString(t) ||
		strings.HasSuffix(t, " pass") ||
		strings.HasSuffix(t, " fail")
}

func isNodeFailureTrigger(t, rawLine string) bool {
	return strings.HasPrefix(t, "(fail)") ||
		strings.HasPrefix(t, "FAIL ") ||
		t == "FAILURES" ||
		strings.Contains(t, "Failed Tests") ||
		strings.HasPrefix(t, "\u25cf ") ||
		strings.HasPrefix(t, "\u2715") ||
		strings.HasPrefix(t, "\u00d7") ||
		strings.HasPrefix(t, "\u2717") ||
		strings.HasPrefix(t, "\u276f") ||
		strings.Contains(t, "Error:") ||
		strings.Contains(t, "error:") ||
		strings.Contains(t, "AssertionError") ||
		strings.Contains(t, "TimeoutError") ||
		rePlaywrightFail.MatchString(rawLine) ||
		reCodeFrameLine.MatchString(rawLine)
}

func isNodeErrorContext(t string) bool {
	return strings.HasPrefix(t, "at ") ||
		strings.HasPrefix(t, "Expected") ||
		strings.HasPrefix(t, "Received") ||
		strings.HasPrefix(t, ">") ||
		strings.HasPrefix(t, "|") ||
		strings.HasPrefix(t, "\u2192") ||
		reCodeFrameLine.MatchString(t)
}

// --- 8. cargo test ---

var (
	reCargoRunning    = regexp.MustCompile(`^running\s+\d+\s+tests?$`)
	reCargoResultOk   = regexp.MustCompile(`^test result: ok\.\s+(\d+)\s+passed;\s+(\d+)\s+failed;\s+(\d+)\s+ignored;\s+(\d+)\s+measured;\s+(\d+)\s+filtered out(?:;\s+finished in\s+([0-9.]+)s)?`)
	reCargoTestOkLine = regexp.MustCompile(`^test\s+.+\.\.\.\s+ok$`)
)

func minimizeCargoTest(exitCode int, stripped string) (string, bool) {
	lines := splitLinesPreserve(stripped)
	if len(lines) == 0 {
		return "", false
	}

	// Hoist first "Blocking waiting for file lock" line and drop duplicates.
	var hoistedLock string
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.Contains(line, "Blocking waiting for file lock") {
			if hoistedLock == "" {
				hoistedLock = strings.TrimSpace(line)
			}
			continue
		}
		filtered = append(filtered, line)
	}

	if exitCode == 0 {
		depth := 0
		suites := 0
		passed, ignored, measured, filterCount, warnings := 0, 0, 0, 0, 0
		var totalSecs float64

		for _, line := range filtered {
			t := strings.TrimSpace(line)
			if strings.HasPrefix(t, "warning:") || strings.HasPrefix(t, "warning[") {
				warnings++
			}
			if reCargoRunning.MatchString(t) {
				depth++
				continue
			}
			if m := reCargoResultOk.FindStringSubmatch(t); m != nil {
				if depth > 0 {
					depth--
				}
				// Ignore nested --nocapture test subprocesses (depth > 0 after decrement).
				if depth == 0 {
					suites++
					passed += atoiSafe(m[1])
					ignored += atoiSafe(m[3])
					measured += atoiSafe(m[4])
					filterCount += atoiSafe(m[5])
					if m[6] != "" {
						if secs, err := strconv.ParseFloat(m[6], 64); err == nil {
							totalSecs += secs
						}
					}
				}
			}
		}

		if suites == 0 {
			return "", false
		}

		var details []string
		details = append(details, fmt.Sprintf("%d suites", suites))
		if ignored > 0 {
			details = append(details, fmt.Sprintf("%d ignored", ignored))
		}
		if measured > 0 {
			details = append(details, fmt.Sprintf("%d measured", measured))
		}
		if filterCount > 0 {
			details = append(details, fmt.Sprintf("%d filtered", filterCount))
		}
		if warnings > 0 {
			details = append(details, fmt.Sprintf("%d warnings", warnings))
		}
		if totalSecs > 0 {
			details = append(details, fmt.Sprintf("%.2fs", totalSecs))
		}

		var out []string
		if hoistedLock != "" {
			out = append(out, hoistedLock)
		}
		out = append(out, fmt.Sprintf("cargo test: %d passed (%s)", passed, strings.Join(details, ", ")))
		return strings.Join(out, "\n") + "\n", true
	}

	// exitCode != 0: unconditionally drop "test ... ok", keep failures/panics/build errors.
	var kept []string
	if hoistedLock != "" {
		kept = append(kept, hoistedLock)
	}
	inDetailBlock := false
	foundFailure := false

	for _, line := range filtered {
		t := strings.TrimSpace(line)
		if reCargoTestOkLine.MatchString(t) {
			continue
		}
		if strings.HasPrefix(t, "---- ") && strings.HasSuffix(t, " ----") {
			inDetailBlock = true
			foundFailure = true
			kept = append(kept, line)
			continue
		}
		if t == "failures:" || strings.HasPrefix(t, "test result: FAILED") {
			inDetailBlock = false
			foundFailure = true
			kept = append(kept, line)
			continue
		}
		if inDetailBlock {
			kept = append(kept, line)
			continue
		}
		if strings.HasPrefix(t, "running ") ||
			strings.HasPrefix(t, "error:") ||
			strings.HasPrefix(t, "error[") ||
			strings.HasPrefix(t, "thread '") ||
			strings.Contains(t, "panicked at") ||
			strings.HasSuffix(t, "... FAILED") {
			if !strings.HasPrefix(t, "running ") {
				foundFailure = true
			}
			kept = append(kept, line)
		}
	}

	if !foundFailure {
		built := condenseBuildOutput(filtered, 20, 120, 60)
		if built == "" {
			return "", false
		}
		if hoistedLock != "" {
			return hoistedLock + "\n" + built, true
		}
		return built, true
	}

	capped := headTailLines(kept, 120, 60)
	return strings.Join(capped, "\n") + "\n", true
}

func atoiSafe(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
}

// --- 9. tsc ---

var (
	reTSCParen    = regexp.MustCompile(`^(.+?)\((\d+),(\d+)\):\s*(.+)$`)
	reTSCColon    = regexp.MustCompile(`^((?:[A-Za-z]:)?[^\s:][^:]*):(\d+):(\d+)(?:\s*-\s*|\s*:\s*)(.+)$`)
	reTSCode      = regexp.MustCompile(`\b(TS\d{4,5})\b`)
	reTSGutter    = regexp.MustCompile(`^\s*\d+\s*\|`)
	reTSUnderline = regexp.MustCompile(`^\s*\|?\s*[~^]+\s*$`)
)

func minimizeTSC(stripped string) (string, bool) {
	lines := splitLinesPreserve(stripped)
	if len(lines) == 0 {
		return "", false
	}

	byFile := make(map[string][]string)
	codeCounts := make(map[string]int)
	var ungrouped []string
	totalDiags := 0

	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" || reTSGutter.MatchString(line) || reTSUnderline.MatchString(t) {
			continue
		}
		if strings.HasPrefix(t, "Found ") && strings.Contains(t, "error") {
			continue
		}

		var file, lineNum, colNum, msg string
		indented := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
		if !indented {
			if m := reTSCColon.FindStringSubmatch(t); m != nil {
				file, lineNum, colNum, msg = m[1], m[2], m[3], m[4]
			} else if m := reTSCParen.FindStringSubmatch(t); m != nil {
				file, lineNum, colNum, msg = m[1], m[2], m[3], m[4]
			}
		}

		if file != "" {
			totalDiags++
			entry := truncateLineChars(fmt.Sprintf("%s:%s:%s: %s", file, lineNum, colNum, msg), 180)
			byFile[file] = append(byFile[file], entry)
			if cm := reTSCode.FindStringSubmatch(msg); cm != nil {
				codeCounts[cm[1]]++
			}
		} else if len(ungrouped) < 40 {
			ungrouped = append(ungrouped, truncateLineChars(t, 180))
		}
	}

	if totalDiags == 0 {
		return "", false
	}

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

	var out []string
	out = append(out, fmt.Sprintf("%d diagnostics in %d files", totalDiags, len(files)))
	if len(codeCounts) > 0 {
		out = append(out, "Top codes: "+strings.Join(sortCodeCounts(codeCounts), ", "))
	}

	const maxPerFile = 12
	for _, f := range files {
		diags := byFile[f]
		if len(diags) > maxPerFile {
			out = append(out, diags[:maxPerFile]...)
			out = append(out, fmt.Sprintf("[...%d diagnostics elided in %s...]", len(diags)-maxPerFile, f))
		} else {
			out = append(out, diags...)
		}
	}
	out = append(out, ungrouped...)
	out = headTailLines(out, 180, 100)
	return strings.Join(out, "\n") + "\n", true
}
