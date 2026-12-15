package artifact

import (
	"fmt"
	"strings"
	"testing"
)

func TestMinimizeGoTest(t *testing.T) {
	t.Parallel()

	// 1. Exit 0 summary with ok, no tests, and skipped tests.
	passOut := "\x1b[32mok  \tpkg/a\t0.10s\x1b[0m\n" +
		"--- SKIP: TestOptional (0.00s)\n" +
		"ok  \tpkg/b\t0.20s\n" +
		"?   \tpkg/c\t[no test files]\n"
	got, applied := Minimize("go test -v ./...", 0, []byte(passOut))
	if !applied {
		t.Fatalf("expected go test pass minimization to apply")
	}
	want := "go test: 2 packages ok, 1 no tests, 1 tests skipped\n"
	if got != want {
		t.Fatalf("go test pass: got %q, want %q", got, want)
	}

	// 2. Benchmark bypass keeps benchmark rows.
	benchOut := "goos: linux\nBenchmarkParse-8   \t100000\t120 ns/op\nPASS\nok  \tpkg/a\t1.20s\n"
	gotBench, _ := Minimize("go test -bench=. ./...", 0, []byte(benchOut))
	if !strings.Contains(gotBench, "BenchmarkParse-8") {
		t.Fatalf("benchmark output was wrongly collapsed: %q", gotBench)
	}

	// 3. Exit != 0 with -json decoding, location + next line, and consecutive dedup.
	jsonFail := strings.Join([]string{
		`{"Action":"run","Package":"pkg/a","Test":"TestAdd"}`,
		`{"Action":"output","Package":"pkg/a","Test":"TestAdd","Output":"=== RUN   TestAdd\n"}`,
		`{"Action":"output","Package":"pkg/a","Test":"TestAdd","Output":"    add_test.go:42: assertion mismatch\n"}`,
		`{"Action":"output","Package":"pkg/a","Test":"TestAdd","Output":"    context after location line\n"}`,
		`{"Action":"output","Package":"pkg/a","Test":"TestAdd","Output":"    error: duplicate detail\n"}`,
		`{"Action":"output","Package":"pkg/a","Test":"TestAdd","Output":"    error: duplicate detail\n"}`,
		`{"Action":"output","Package":"pkg/a","Test":"TestAdd","Output":"    error: duplicate detail\n"}`,
		`{"Action":"output","Package":"pkg/a","Test":"TestAdd","Output":"--- FAIL: TestAdd (0.01s)\n"}`,
		`{"Action":"fail","Package":"pkg/a","Test":"TestAdd"}`,
		`{"Action":"output","Package":"pkg/a","Output":"FAIL\tpkg/a\t0.02s\n"}`,
		`{"Action":"fail","Package":"pkg/a"}`,
	}, "\n") + "\n"
	gotFail, appliedFail := Minimize("go test -json ./...", 1, []byte(jsonFail))
	if !appliedFail {
		t.Fatalf("expected go test -json failure minimization to apply")
	}
	for _, must := range []string{
		"add_test.go:42: assertion mismatch",
		"context after location line",
		"error: duplicate detail (x3)",
		"--- FAIL: TestAdd",
		"FAIL\tpkg/a",
	} {
		if !strings.Contains(gotFail, must) {
			t.Fatalf("go test -json fail missing %q in:\n%s", must, gotFail)
		}
	}
	if strings.Contains(gotFail, "=== RUN") {
		t.Fatalf("verbose RUN chatter should be stripped:\n%s", gotFail)
	}
}

func TestMinimizeGolangciLint(t *testing.T) {
	t.Parallel()

	// 1. JSON report > 40 issues capped at 40 + elision marker.
	var issues []string
	for i := 1; i <= 45; i++ {
		issues = append(issues, fmt.Sprintf(
			`{"FromLinter":"govet","Text":"msg %d","Pos":{"Filename":"a.go","Line":%d,"Column":2}}`,
			i, i,
		))
	}
	jsonReport := `{"Issues":[` + strings.Join(issues, ",") + `]}`
	gotJSON, applied := Minimize("golangci-lint run --out-format=json", 1, []byte(jsonReport))
	if !applied {
		t.Fatalf("expected golangci-lint JSON minimizer to apply")
	}
	if !strings.Contains(gotJSON, "golangci-lint: 45 issues") ||
		!strings.Contains(gotJSON, "a.go:40:2: msg 40 (govet)") ||
		!strings.Contains(gotJSON, "[...5 issues elided...]") {
		t.Fatalf("unexpected golangci-lint JSON output:\n%s", gotJSON)
	}

	// 2. Text output strips runner chatter and caps 24 per file.
	var textLines []string
	textLines = append(textLines, "level=info msg=\"runner start\"")
	textLines = append(textLines, "level=warning msg=\"slow linter\"")
	for i := 1; i <= 28; i++ {
		textLines = append(textLines, fmt.Sprintf("pkg/foo.go:%d:1: unused var x%d (unused)", i, i))
	}
	gotText, appliedText := Minimize("golangci-lint run", 1, []byte(strings.Join(textLines, "\n")))
	if !appliedText {
		t.Fatalf("expected golangci-lint text minimizer to apply")
	}
	if strings.Contains(gotText, "level=info") || strings.Contains(gotText, "level=warning") {
		t.Fatalf("runner chatter not stripped:\n%s", gotText)
	}
	if !strings.Contains(gotText, "[...4 issues elided in pkg/foo.go...]") {
		t.Fatalf("expected 24/file cap elision marker:\n%s", gotText)
	}
}

func TestMinimizeGitStatus(t *testing.T) {
	t.Parallel()

	// 1. --porcelain and -z passthrough unchanged.
	porcelain := " M main.go\n?? new.txt\n"
	if got, applied := Minimize("git status --porcelain=v1", 0, []byte(porcelain)); applied || got != porcelain {
		t.Fatalf("--porcelain must passthrough: applied=%v got=%q", applied, got)
	}
	if got, applied := Minimize("git status -z", 0, []byte(porcelain)); applied || got != porcelain {
		t.Fatalf("-z must passthrough: applied=%v got=%q", applied, got)
	}

	// 2. -s <= 16 KiB passthrough unchanged.
	if got, applied := Minimize("git status -s", 0, []byte(porcelain)); applied || got != porcelain {
		t.Fatalf("small -s must passthrough: applied=%v got=%q", applied, got)
	}

	// 3. Long status with rebase state vs untracked file named "rebasing.txt".
	longStatus := strings.Join([]string{
		"On branch feature/x",
		"Your branch is ahead of 'origin/feature/x' by 2 commits.",
		"  (use \"git push\" to publish your local commits)",
		"Changes to be committed:",
		"  (use \"git restore --staged <file>...\" to unstage)",
		"\tmodified:   internal/a.go",
		"Changes not staged for commit:",
		"\tmodified:   internal/b.go",
		"Untracked files:",
		"  (use \"git add <file>...\" to include in what will be committed)",
		"\trebasing-notes.txt",
	}, "\n") + "\n"
	got, applied := Minimize("git -C /repo status", 0, []byte(longStatus))
	if !applied {
		t.Fatalf("expected long git status to minimize")
	}
	if strings.Contains(got, "state:") {
		t.Fatalf("untracked filename mentioning 'rebasing' must NOT trigger state header:\n%s", got)
	}
	for _, must := range []string{
		"On branch feature/x",
		"staged: 1, unstaged: 1, untracked: 1",
		"S modified:   internal/a.go",
		"M modified:   internal/b.go",
		"? rebasing-notes.txt",
	} {
		if !strings.Contains(got, must) {
			t.Fatalf("git status missing %q in:\n%s", must, got)
		}
	}

	rebaseStatus := "interactive rebase in progress; onto abc1234\nUnmerged paths:\n\tboth modified:   a.go\n"
	gotRebase, appliedRebase := Minimize("git status", 0, []byte(rebaseStatus))
	if !appliedRebase || !strings.Contains(gotRebase, "state: interactive rebase in progress") {
		t.Fatalf("expected rebase state hoisted: applied=%v out=\n%s", appliedRebase, gotRebase)
	}
}

func TestMinimizeGitDiff(t *testing.T) {
	t.Parallel()

	checkSmallGitDiff(t)
	checkGitDiffNames(t)
	checkLargeGitDiff(t)
}

func checkSmallGitDiff(t *testing.T) {
	t.Helper()

	// 1. Small unified diff (<= 16 KiB) passes through whole!
	smallDiff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,2 +1,2 @@\n-old\n+new\n"
	if got, applied := Minimize("git diff", 0, []byte(smallDiff)); applied || got != smallDiff {
		t.Fatalf("diff <= 16 KiB must passthrough: applied=%v", applied)
	}
}

func checkGitDiffNames(t *testing.T) {
	t.Helper()

	// 2. Large --name-only > 16 KiB caps at top 20.
	var names []string
	for i := 1; i <= 350; i++ {
		names = append(names, fmt.Sprintf("very/long/directory/path/prefix/component/file_%03d.go", i))
	}
	bigNames := strings.Join(names, "\n") + "\n"
	if len(bigNames) <= InlineMaxBytes {
		t.Fatalf("test fixture too small: %d", len(bigNames))
	}
	gotNames, appliedNames := Minimize("git diff --name-only", 0, []byte(bigNames))
	if !appliedNames || !strings.Contains(gotNames, "[...330 entries elided...]") {
		t.Fatalf("expected --name-only top 20 cap: applied=%v out=\n%s", appliedNames, gotNames)
	}
}

func checkLargeGitDiff(t *testing.T) {
	t.Helper()

	bigDiff := buildLargeGitDiff(t)

	if _, appliedWD := Minimize("git diff --word-diff", 0, []byte(bigDiff)); appliedWD {
		t.Fatalf("--word-diff must passthrough")
	}

	gotDiff, appliedDiff := Minimize("git diff", 0, []byte(bigDiff))
	if !appliedDiff {
		t.Fatalf("expected large unified diff to minimize")
	}
	if !strings.Contains(gotDiff, "16 files changed") {
		t.Fatalf("expected exact 16 files (no phantom files from ---/+++ inside hunks):\n%s", gotDiff)
	}
	if !strings.Contains(gotDiff, "--- Changes ---") {
		t.Fatalf("missing --- Changes --- section:\n%s", gotDiff)
	}
	if !strings.Contains(gotDiff, "[...3 files elided from changes...]") {
		t.Fatalf("expected top 12 non-lockfile files cap (15 non-lock - 12 = 3 elided):\n%s", gotDiff)
	}
	if strings.Contains(gotDiff, "diff go.sum") {
		t.Fatalf("lockfile go.sum should be stat-only, not expanded in Changes:\n%s", gotDiff)
	}
}

func buildLargeGitDiff(t *testing.T) string {
	t.Helper()

	// 3. Large unified diff (> 16 KiB) with "-- " / "+++ " payload lines inside a hunk
	// must NOT confuse hunk payload for diff headers.
	var b strings.Builder
	for f := 1; f <= 15; f++ {
		name := fmt.Sprintf("pkg/file%02d.go", f)
		fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n", name, name, name, name)
		b.WriteString("@@ -1,10 +1,10 @@\n")
		b.WriteString("--- sql comment removed inside hunk\n")
		b.WriteString("+++ fake header added inside hunk\n")
		for k := range 8 {
			fmt.Fprintf(&b, "-old line %d %s\n", k, strings.Repeat("x", 80))
			fmt.Fprintf(&b, "+new line %d %s\n", k, strings.Repeat("y", 80))
		}
	}
	b.WriteString("diff --git a/go.sum b/go.sum\n--- a/go.sum\n+++ b/go.sum\n@@ -1,2 +1,2 @@\n-oldhash\n+newhash\n")
	bigDiff := b.String()
	if len(bigDiff) <= InlineMaxBytes {
		t.Fatalf("unified diff fixture too small: %d", len(bigDiff))
	}
	return bigDiff
}

func TestMinimizeGitLog(t *testing.T) {
	t.Parallel()

	var commits []string
	for i := 1; i <= 80; i++ {
		commits = append(commits, fmt.Sprintf("abc%04d commit message %d", i, i))
	}
	raw := strings.Join(commits, "\n") + "\n"

	// Custom --format / --pretty passthrough unchanged.
	if got, applied := Minimize("git log --format=%H", 0, []byte(raw)); applied || got != raw {
		t.Fatalf("--format must passthrough: applied=%v", applied)
	}
	if got, applied := Minimize("git log --pretty=oneline", 0, []byte(raw)); applied || got != raw {
		t.Fatalf("--pretty must passthrough: applied=%v", applied)
	}

	got, applied := Minimize("git log --oneline", 0, []byte(raw))
	if !applied {
		t.Fatalf("expected git log to condense")
	}
	if !strings.Contains(got, "abc0001") ||
		!strings.Contains(got, "abc0032") ||
		!strings.Contains(got, "[...32 lines elided...]") ||
		!strings.Contains(got, "abc0080") {
		t.Fatalf("unexpected git log output:\n%s", got)
	}
}

func TestMinimizePytest(t *testing.T) {
	t.Parallel()

	// 1. Exit 0 drops header/dots/PASSED, keeps summary + XFAIL.
	passRaw := strings.Join([]string{
		"============================= test session starts ==============================",
		"platform linux -- Python 3.12.0, pytest-8.1.1",
		"rootdir: /repo",
		"collected 10 items",
		"tests/test_a.py::test_one PASSED [ 10%]",
		".........x [100%]",
		"XFAIL tests/test_a.py::test_known_bug",
		"=================== 9 passed, 1 xfailed in 0.42s ===================",
	}, "\n") + "\n"

	gotPass, applied := Minimize("pytest -v", 0, []byte(passRaw))
	if !applied {
		t.Fatalf("expected pytest exit 0 to minimize")
	}
	if !strings.Contains(gotPass, "pytest: 9 passed, 1 xfailed in 0.42s") ||
		!strings.Contains(gotPass, "XFAIL tests/test_a.py::test_known_bug") ||
		strings.Contains(gotPass, "rootdir:") ||
		strings.Contains(gotPass, "PASSED") {
		t.Fatalf("unexpected pytest pass output:\n%s", gotPass)
	}

	// 2. Exit != 0 enforces SEPARATE caps of 10 for ERRORS vs FAILURES + uncapped short summary.
	var fb strings.Builder
	fb.WriteString("==================================== ERRORS ====================================\n")
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&fb, "_____________________ ERROR collecting test_err_%02d.py ______________________\n", i)
		fmt.Fprintf(&fb, "ImportError: missing dep %d\n", i)
	}
	fb.WriteString("=================================== FAILURES ===================================\n")
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&fb, "______________________________ test_fail_%02d ______________________________\n", i)
		fmt.Fprintf(&fb, "assert %d == 0\n", i)
	}
	fb.WriteString("=========================== short test summary info ============================\n")
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&fb, "ERROR tests/test_err_%02d.py\n", i)
		fmt.Fprintf(&fb, "FAILED tests/test_mod.py::test_fail_%02d\n", i)
	}
	fb.WriteString("======================== 12 failed, 12 errors in 1.12s =========================\n")

	gotFail, appliedFail := Minimize("python3 -m pytest", 1, []byte(fb.String()))
	if !appliedFail {
		t.Fatalf("expected pytest fail to minimize")
	}
	for _, must := range []string{
		"[...2 errors elided...]",
		"[...2 failures elided...]",
		"test_fail_01",
		"test_fail_10",
		"FAILED tests/test_mod.py::test_fail_12",
		"ERROR tests/test_err_12.py",
	} {
		if !strings.Contains(gotFail, must) {
			t.Fatalf("pytest fail missing %q in:\n%s", must, gotFail)
		}
	}
}

func TestMinimizeNodeTests(t *testing.T) {
	t.Parallel()

	// 1. Exit 0 strips pass chatter, keeps summary.
	passRaw := strings.Join([]string{
		"PASS src/a.test.ts",
		"  ✓ adds numbers (2 ms)",
		"  console.log debug",
		"Ran all test suites.",
		"Test Suites: 3 passed, 3 total",
		"Tests:       18 passed, 18 total",
		"Time:        1.23 s",
	}, "\n") + "\n"
	gotPass, applied := Minimize("npx jest", 0, []byte(passRaw))
	if !applied {
		t.Fatalf("expected jest pass to minimize")
	}
	if strings.Contains(gotPass, "PASS src/") || strings.Contains(gotPass, "console.log") {
		t.Fatalf("pass chatter not stripped:\n%s", gotPass)
	}
	if !strings.Contains(gotPass, "Test Suites: 3 passed, 3 total") {
		t.Fatalf("missing summary:\n%s", gotPass)
	}

	// 2. Exit != 0 keeps failure block + refreshed context.
	failRaw := strings.Join([]string{
		"PASS src/ok.test.ts",
		"FAIL src/bad.test.ts",
		"  ● calculates tax",
		"    Expected: 10",
		"    Received: 12",
		"      > 14 | expect(tax(100)).toBe(10);",
		"        at Object.<anonymous> (src/bad.test.ts:14:22)",
		"Test Files  1 failed | 1 passed (2)",
	}, "\n") + "\n"
	gotFail, appliedFail := Minimize("vitest run", 1, []byte(failRaw))
	if !appliedFail {
		t.Fatalf("expected vitest fail to minimize")
	}
	for _, must := range []string{"FAIL src/bad.test.ts", "Expected: 10", "Received: 12", "at Object.<anonymous>"} {
		if !strings.Contains(gotFail, must) {
			t.Fatalf("vitest fail missing %q in:\n%s", must, gotFail)
		}
	}
	if strings.Contains(gotFail, "PASS src/ok.test.ts") {
		t.Fatalf("unrelated PASS line should be dropped:\n%s", gotFail)
	}
}

func TestMinimizeCargoTest(t *testing.T) {
	t.Parallel()

	// 1. Exit 0 hoists first lock-wait and ignores nested --nocapture inner suite.
	passRaw := strings.Join([]string{
		"    Blocking waiting for file lock on build directory",
		"    Blocking waiting for file lock on build directory",
		"   Compiling mycrate v0.1.0",
		"warning: unused variable `x`",
		"running 3 tests",
		"running 1 test",
		"test inner_subproc ... ok",
		"test result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.01s",
		"test a ... ok",
		"test b ... ok",
		"test c ... ok",
		"test result: ok. 3 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.12s",
	}, "\n") + "\n"

	gotPass, applied := Minimize("cargo test -- --nocapture", 0, []byte(passRaw))
	if !applied {
		t.Fatalf("expected cargo test pass to minimize")
	}
	if strings.Count(gotPass, "Blocking waiting for file lock") != 1 {
		t.Fatalf("expected lock wait hoisted exactly once:\n%s", gotPass)
	}
	if !strings.Contains(gotPass, "cargo test: 3 passed (1 suites, 1 warnings, 0.12s)") {
		t.Fatalf("nested suite should not be double-counted; got:\n%s", gotPass)
	}

	// 2. Exit != 0 drops all "test ... ok" lines and keeps failures.
	failRaw := strings.Join([]string{
		"running 3 tests",
		"test ok_one ... ok",
		"test ok_two ... ok",
		"test broken ... FAILED",
		"failures:",
		"---- broken stdout ----",
		"thread 'broken' panicked at src/lib.rs:12:5: assertion failed",
		"failures:",
		"    broken",
		"test result: FAILED. 2 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out",
	}, "\n") + "\n"
	gotFail, appliedFail := Minimize("cargo test", 101, []byte(failRaw))
	if !appliedFail {
		t.Fatalf("expected cargo test fail to minimize")
	}
	if strings.Contains(gotFail, "test ok_one ... ok") || strings.Contains(gotFail, "test ok_two ... ok") {
		t.Fatalf("passing test lines must be dropped on failure:\n%s", gotFail)
	}
	if !strings.Contains(gotFail, "panicked at src/lib.rs:12:5") || !strings.Contains(gotFail, "test result: FAILED") {
		t.Fatalf("failure details missing:\n%s", gotFail)
	}
}

func TestMinimizeTSC(t *testing.T) {
	t.Parallel()

	var lines []string
	// File with parens in path (15 errors -> cap 12).
	for i := 1; i <= 15; i++ {
		lines = append(lines, fmt.Sprintf("src/(dashboard)/page.tsx(%d,1): error TS2322: Type 'number' is not assignable to 'string'.", i))
	}
	// Colon format + code-frame gutter noise.
	lines = append(lines, "src/app.ts:10:5 - error TS2304: Cannot find name 'foo'.")
	lines = append(lines, "10 | const x = foo;")
	lines = append(lines, "               ~~~")
	lines = append(lines, "Found 16 errors in 2 files.")

	got, applied := Minimize("npx tsc --noEmit --pretty false", 2, []byte(strings.Join(lines, "\n")+"\n"))
	if !applied {
		t.Fatalf("expected tsc minimizer to apply")
	}
	for _, must := range []string{
		"16 diagnostics in 2 files",
		"Top codes: TS2322 (15), TS2304 (1)",
		"src/(dashboard)/page.tsx:1:1: error TS2322:",
		"[...3 diagnostics elided in src/(dashboard)/page.tsx...]",
		"src/app.ts:10:5: error TS2304:",
	} {
		if !strings.Contains(got, must) {
			t.Fatalf("tsc output missing %q in:\n%s", must, got)
		}
	}
	if strings.Contains(got, "10 | const x") || strings.Contains(got, "~~~") {
		t.Fatalf("code frame / underline noise not stripped:\n%s", got)
	}
}

func TestMinimizeTSCParenInMessage(t *testing.T) {
	t.Parallel()

	// Property: reTSCParen must match the first (line,col): location token non-greedily
	// even when the path contains parentheses and the diagnostic message contains (digits,digits):.
	raw := "src/(dashboard)/page.tsx(3,1): error TS2322: In call fn(10,20): Type 'string' is not assignable.\n"
	got, applied := Minimize("tsc --noEmit", 2, []byte(raw))
	if !applied {
		t.Fatalf("expected tsc minimizer to apply")
	}
	for _, must := range []string{
		"1 diagnostics in 1 files",
		"Top codes: TS2322 (1)",
		"src/(dashboard)/page.tsx:3:1: error TS2322: In call fn(10,20): Type 'string' is not assignable.",
	} {
		if !strings.Contains(got, must) {
			t.Fatalf("tsc output missing %q in:\n%s", must, got)
		}
	}
}

func TestMinimizeTSCColonWithParenInMessageAndContinuation(t *testing.T) {
	t.Parallel()

	// Property: Colon-format tsc --pretty diagnostics must match reTSCColon before reTSCParen
	// even when their messages contain (digits,digits):, indented continuation lines must not
	// be misclassified as diagnostic files, and pipe-prefixed underlines must be stripped.
	cases := []struct {
		name      string
		raw       string
		mustHave  []string
		mustAvoid []string
	}{
		{
			name: "colon format with paren coords in message",
			raw:  "src/app.ts:12:5 - error TS2345: Argument of type fn(1,2): string is not assignable.\n",
			mustHave: []string{
				"1 diagnostics in 1 files",
				"Top codes: TS2345 (1)",
				"src/app.ts:12:5: error TS2345: Argument of type fn(1,2): string is not assignable.",
			},
			mustAvoid: []string{
				"fn:1:2:",
			},
		},
		{
			name: "colon format with parens in path and message plus continuation and pipe underline",
			raw: strings.Join([]string{
				"src/(dashboard)/page.tsx:3:1 - error TS2322: In call fn(10,20): Type 'string' is not assignable.",
				"  In call fn(10,20): Type 'string' is not assignable to type 'number'.",
				"\tSee helper(30,40): mismatched return.",
				"3 | const x = fn(10,20);",
				"  | ~~~~~~~~~~~~~~~~~~",
				"  |   ^^^^^",
			}, "\n") + "\n",
			mustHave: []string{
				"1 diagnostics in 1 files",
				"Top codes: TS2322 (1)",
				"src/(dashboard)/page.tsx:3:1: error TS2322: In call fn(10,20): Type 'string' is not assignable.",
				"In call fn(10,20): Type 'string' is not assignable to type 'number'.",
			},
			mustAvoid: []string{
				"fn:10:20:",
				"helper:30:40:",
				"2 diagnostics",
				"3 diagnostics",
				"~~~",
				"^^^",
			},
		},
		{
			name: "windows drive path colon format with paren coords in message",
			raw:  `C:\repo\src\app.ts:12:5 - error TS2345: Argument of type fn(1,2): bad.` + "\n",
			mustHave: []string{
				"1 diagnostics in 1 files",
				"Top codes: TS2345 (1)",
				`C:\repo\src\app.ts:12:5: error TS2345: Argument of type fn(1,2): bad.`,
			},
			mustAvoid: []string{
				"fn:1:2:",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, applied := Minimize("tsc --noEmit", 2, []byte(tc.raw))
			if !applied {
				t.Fatalf("expected tsc minimizer to apply")
			}
			for _, must := range tc.mustHave {
				if !strings.Contains(got, must) {
					t.Fatalf("tsc output missing %q in:\n%s", must, got)
				}
			}
			for _, bad := range tc.mustAvoid {
				if strings.Contains(got, bad) {
					t.Fatalf("tsc output unexpectedly contained %q in:\n%s", bad, got)
				}
			}
		})
	}
}

func TestMinimizePipedAndZeroEmDash(t *testing.T) {
	t.Parallel()

	raw := "ok  \tpkg/a\t0.01s\n"
	if got, applied := Minimize("go test ./... | grep ok", 0, []byte(raw)); applied || got != raw {
		t.Fatalf("piped command must passthrough: applied=%v got=%q", applied, got)
	}

	// bun test exit 0 strips (pass) chatter and keeps summary.
	bunPass := "(pass) math > adds\n(pass) math > subs\n 2 pass\n 0 fail\nRan 2 tests across 1 files.\n"
	gotBun, appliedBun := Minimize("bun test", 0, []byte(bunPass))
	if !appliedBun || strings.Contains(gotBun, "(pass)") || !strings.Contains(gotBun, "Ran 2 tests across 1 files.") {
		t.Fatalf("bun test pass unexpected: applied=%v out=%q", appliedBun, gotBun)
	}

	// Node test exit != 0 with no failure trigger falls back to head_tail(80, 80).
	var unmatched []string
	for i := 1; i <= 200; i++ {
		unmatched = append(unmatched, fmt.Sprintf("plain output line %d", i))
	}
	gotNodeFallback, appliedNodeFB := Minimize("jest", 1, []byte(strings.Join(unmatched, "\n")+"\n"))
	if !appliedNodeFB || !strings.Contains(gotNodeFallback, "[...40 lines elided...]") {
		t.Fatalf("expected node head_tail(80, 80) fallback: applied=%v", appliedNodeFB)
	}

	// Cargo build error with no test failures falls back to condenseBuildOutput.
	cargoBuildErr := "   Compiling demo v0.1.0\n   Checking dep v0.2.0\nsrc/main.rs:5:1: cannot find value `x`\nsrc/main.rs:5:1: cannot find value `x`\n"
	gotCargoBuild, appliedCargoBuild := Minimize("cargo test", 101, []byte(cargoBuildErr))
	if !appliedCargoBuild || strings.Contains(gotCargoBuild, "Compiling demo") || !strings.Contains(gotCargoBuild, "(x2)") {
		t.Fatalf("cargo build fallback unexpected: applied=%v out=%q", appliedCargoBuild, gotCargoBuild)
	}

	for _, out := range []string{gotBun, gotNodeFallback, gotCargoBuild} {
		if strings.Contains(out, "\u2014") {
			t.Fatalf("em-dash found in minimizer output: %q", out)
		}
	}
}
