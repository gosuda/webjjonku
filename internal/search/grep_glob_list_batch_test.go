package search

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/workspace"
)

func TestBatchSeparatesLimitsAndPreservesOrder(t *testing.T) {
	t.Parallel()
	root, eng, _, _ := setupTestEngine(t)
	writeTestFile(t, root, "first.txt", strings.Repeat("a line of text\n", 16)+"last row\n")
	writeTestFile(t, root, "second.txt", "other\n")
	got, err := eng.BatchRead(t.Context(), BatchReadRequest{Requests: []BatchItem{
		{Kind: "read", Read: &ReadRequest{Path: "first.txt:raw", MaxBytes: 64}},
		{Kind: "glob", Glob: &GlobRequest{Pattern: "*.txt", MaxResults: 1}},
		{Kind: "read", Read: &ReadRequest{Path: "first.txt:raw", MaxBytes: 1024}},
		{Kind: "glob", Glob: &GlobRequest{Pattern: "*.txt", MaxResults: 2}},
		{Kind: "glob", Glob: &GlobRequest{Pattern: "*.txt", MaxResults: 1}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Items[0].Truncated || !strings.Contains(got.Items[2].Output, "last row") {
		t.Fatalf("distinct read windows lost their budgets: %s", got.Output)
	}
	if len(got.Items[1].GlobMeta.Matches) != 1 || len(got.Items[3].GlobMeta.Matches) != 2 || got.Items[4].DuplicateOf != 2 {
		t.Fatalf("glob results must retain the limit and first matching index: %s", got.Output)
	}
}

func TestBatchGrepRespectsPerRequestBudgets(t *testing.T) {
	t.Parallel()
	root, eng, _, _ := setupTestEngine(t, WithForceGoGrep(true))
	writeTestFile(t, root, "sample.txt", "match "+strings.Repeat("x", 120)+"\n")
	small := GrepRequest{Pattern: "match", Path: "sample.txt", MaxBytes: 32}
	full := small
	full.MaxBytes = 512
	repeat := full
	got, err := eng.BatchRead(t.Context(), BatchReadRequest{Requests: []BatchItem{
		{Kind: "grep", Grep: &small},
		{Kind: "grep", Grep: &full},
		{Kind: "grep", Grep: &repeat},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Items[0].Truncated || !strings.Contains(got.Items[1].Output, "match xxx") || got.Items[2].DuplicateOf != 2 {
		t.Fatalf("only requests with the same budget should share results: %s", got.Output)
	}
}

func TestGrepBothEnginesFeaturesAndEditStoreSeeding(t *testing.T) {
	t.Parallel()

	engines := []struct {
		name      string
		forceGo   bool
		requireRG bool
	}{
		{name: "pure_go_re2", forceGo: true},
		{name: "ripgrep", forceGo: false, requireRG: true},
	}

	for _, tc := range engines {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.requireRG {
				if _, err := exec.LookPath("rg"); err != nil {
					t.Skip("rg not available on PATH")
				}
			}

			root, eng, edits, artStore := setupTestEngine(t, WithForceGoGrep(tc.forceGo))
			ctx := context.Background()

			writeTestFile(t, root, ".gitignore", "ignored.log\n!keep.log\n")
			writeTestFile(t, root, "ignored.log", "NEEDLE_TOKEN ignored\n")
			writeTestFile(t, root, "keep.log", "NEEDLE_TOKEN kept\n")
			writeTestFile(t, root, "node_modules/pkg/index.js", "NEEDLE_TOKEN in node_modules\n")
			writeTestFile(t, root, "src/core/engine.go", strings.Join([]string{
				"package core",
				"func Alpha() {",
				"    // NEEDLE_TOKEN alpha",
				"}",
				"func Beta() {",
				"    // filler1",
				"    // filler2",
				"    // NEEDLE_TOKEN beta",
				"}",
			}, "\n")+"\n")
			writeTestFile(t, root, "src/core/engine_test.go", "package core\n// NEEDLE_TOKEN in test\n")
			writeTestFile(t, root, "src/other/util.go", "package other\n// NEEDLE_TOKEN util\n")
			// File with one normal matching line and one >512-byte matching line with multi-byte UTF-8 runes.
			widePrefix := strings.Repeat("가나다라", 80) // 960 bytes
			wideSuffix := strings.Repeat("마바사아", 80)
			wideAbs := writeTestFile(t, root, "src/wide.txt", strings.Join([]string{
				"short NEEDLE_TOKEN line",
				widePrefix + "NEEDLE_TOKEN" + wideSuffix,
			}, "\n")+"\n")

			// 1. Multi-path + !glob exclusion + gitignore verification.
			checkBothEnginesMulti(t, eng, tc.forceGo, tc.requireRG)

			// 2. Artifact search via artifact://N.
			ref, err := artStore.Spill("grep-sess", []byte("first\nartifact NEEDLE_TOKEN hit\nlast\n"))
			if err != nil {
				t.Fatalf("Spill: %v", err)
			}
			artRes, err := eng.Grep(ctx, GrepRequest{
				Pattern: "NEEDLE_TOKEN",
				Path:    ref.URI,
			})
			if err != nil {
				t.Fatalf("Grep artifact: %v", err)
			}
			if !strings.Contains(artRes.Output, "# "+ref.URI) || !strings.Contains(artRes.Output, "2:artifact NEEDLE_TOKEN hit") {
				t.Errorf("artifact grep output unexpected:\n%s", artRes.Output)
			}

			// 3. 512B match-centered truncation + EditStore seeding invariant.
			checkBothEnginesWide(t, eng, edits, root, wideAbs)

			// 4. Header-only seeding sentinel [0] when byte budget truncates before any full line.
			checkBothEnginesHeader(t, eng, edits, root)

			// 5. Directory walk respects root .gitignore negation, nested .gitignore, Context, and FilesOnly.
			checkBothEnginesDirWalk(t, eng, root)
		})
	}
}

func checkBothEnginesMulti(t *testing.T, eng *Engine, forceGo, requireRG bool) {
	t.Helper()
	ctx := context.Background()
	res, err := eng.Grep(ctx, GrepRequest{
		Pattern:     "NEEDLE_TOKEN",
		Path:        "src/core;src/other;keep.log;ignored.log",
		IncludeGlob: "!*_test.go",
	})
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if requireRG && !res.UsedRipgrep {
		t.Errorf("expected UsedRipgrep=true when rg is on PATH")
	}
	if forceGo && res.UsedRipgrep {
		t.Errorf("expected UsedRipgrep=false when forceGo=true")
	}
	if strings.Contains(res.Output, "engine_test.go") {
		t.Errorf("!glob exclusion failed to exclude engine_test.go:\n%s", res.Output)
	}
	if strings.Contains(res.Output, "node_modules") {
		t.Errorf("default ignore failed to exclude node_modules:\n%s", res.Output)
	}
	// Prefix-folded format checks: "# src/" -> "## core/" -> "### engine.go#TAG" and "..." between non-adjacent lines.
	if !strings.Contains(res.Output, "# src/") || !strings.Contains(res.Output, "### engine.go#") {
		t.Errorf("expected prefix-folded '# src/' -> '### engine.go#TAG' headers, got:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "\n...\n") {
		t.Errorf("expected '...' separator between non-adjacent matched lines in engine.go:\n%s", res.Output)
	}
}

func checkBothEnginesWide(t *testing.T, eng *Engine, edits *hashline.EditStore, root, wideAbs string) {
	t.Helper()
	ctx := context.Background()
	wideRes, err := eng.Grep(ctx, GrepRequest{
		Pattern: "NEEDLE_TOKEN",
		Path:    "src/wide.txt",
	})
	if err != nil {
		t.Fatalf("Grep wide.txt: %v", err)
	}
	if !utf8.ValidString(wideRes.Output) {
		t.Fatalf("match-centered truncation produced invalid UTF-8")
	}
	if !strings.Contains(wideRes.Output, "[col ") || !strings.Contains(wideRes.Output, "...") {
		t.Errorf("expected 512B match-centered truncation with '...' and '[col C]', got:\n%s", wideRes.Output)
	}
	// Verify EditStore seeding on wide.txt:
	// Line 1 (short, non-truncated) MUST be immediately editable!
	// Line 2 (column-truncated >512B) MUST NOT be marked seen (ErrUnseenLines)!
	wideData, err := os.ReadFile(wideAbs)
	if err != nil {
		t.Fatalf("ReadFile wide.txt: %v", err)
	}
	wideTag := hashline.FileHash(string(wideData))
	patchTruncatedLine := fmt.Sprintf("[src/wide.txt#%s]\nPUT 2:\n+replaced wide line\n", wideTag)
	if _, err := edits.Apply(ctx, patchTruncatedLine, &hashline.OSFileIO{BaseDir: root}); !errors.Is(err, hashline.ErrUnseenLines) {
		t.Errorf("editing column-truncated line 2 error = %v, want ErrUnseenLines", err)
	}
	patchSurvivingLine := fmt.Sprintf("[src/wide.txt#%s]\nPUT 1:\n+edited line one\n", wideTag)
	if _, err := edits.Apply(ctx, patchSurvivingLine, &hashline.OSFileIO{BaseDir: root}); err != nil {
		t.Errorf("editing surviving non-truncated line 1 failed: %v", err)
	}
}

func checkBothEnginesHeader(t *testing.T, eng *Engine, edits *hashline.EditStore, root string) {
	t.Helper()
	ctx := context.Background()
	headerOnlyAbs := writeTestFile(t, root, "src/only_header.txt", "NEEDLE_TOKEN_HEADER_ONLY "+strings.Repeat("X", 80)+"\n")
	hoRes, err := eng.Grep(ctx, GrepRequest{
		Pattern:  "NEEDLE_TOKEN_HEADER_ONLY",
		Path:     "src/only_header.txt",
		MaxBytes: 38, // Fits "# src/\n## only_header.txt#TAG" but NOT the match row!
	})
	if err != nil {
		t.Fatalf("Grep header-only: %v", err)
	}
	if !hoRes.Truncated {
		t.Errorf("expected byte budget truncation on header-only test, out=%q", hoRes.Output)
	}
	hoData, _ := os.ReadFile(headerOnlyAbs)
	hoTag := hashline.FileHash(string(hoData))
	if snap, ok := edits.ByHash(headerOnlyAbs, hoTag); ok {
		if snap.SeenLines == nil {
			t.Errorf("header-only snapshot must be restricted (sentinel [0]), got nil")
		}
		if _, line1Seen := snap.SeenLines[1]; line1Seen {
			t.Errorf("truncated line 1 must not be marked seen in header-only snapshot")
		}
	}
}

func checkBothEnginesDirWalk(t *testing.T, eng *Engine, root string) {
	t.Helper()
	ctx := context.Background()
	writeTestFile(t, root, "nested/.gitignore", "secret.txt\n")
	writeTestFile(t, root, "nested/secret.txt", "DIR_WALK_TOKEN secret\n")
	writeTestFile(t, root, "nested/public.txt", "before\nDIR_WALK_TOKEN public\nafter\n")
	writeTestFile(t, root, "keep.log", "DIR_WALK_TOKEN kept\n")
	writeTestFile(t, root, "ignored.log", "DIR_WALK_TOKEN ignored\n")
	dirRes, err := eng.Grep(ctx, GrepRequest{
		Pattern: "DIR_WALK_TOKEN",
		Context: 1,
	})
	if err != nil {
		t.Fatalf("Grep dir walk: %v", err)
	}
	if strings.Contains(dirRes.Output, "secret.txt") || strings.Contains(dirRes.Output, "ignored.log") {
		t.Errorf("gitignore failed during directory grep:\n%s", dirRes.Output)
	}
	if !strings.Contains(dirRes.Output, "keep.log#") || !strings.Contains(dirRes.Output, "1:before") || !strings.Contains(dirRes.Output, "3:after") {
		t.Errorf("expected negated keep.log and context lines in dir walk:\n%s", dirRes.Output)
	}
	filesOnlyRes, err := eng.Grep(ctx, GrepRequest{
		Pattern:   "DIR_WALK_TOKEN",
		FilesOnly: true,
	})
	if err != nil {
		t.Fatalf("Grep FilesOnly: %v", err)
	}
	if !strings.Contains(filesOnlyRes.Output, "public.txt") || strings.Contains(filesOnlyRes.Output, "2:DIR_WALK_TOKEN") {
		t.Errorf("FilesOnly output unexpected:\n%s", filesOnlyRes.Output)
	}
}

func TestTruncateMatchCenteredUTF8Bounds(t *testing.T) {
	t.Parallel()
	line := strings.Repeat("한글테스트", 60) + "EXACT_MATCH" + strings.Repeat("가나다라마", 60)
	matchIdx := strings.Index(line, "EXACT_MATCH")
	out, trunc := truncateMatchCentered(line, matchIdx, GrepMaxLineBytes)
	if !trunc {
		t.Fatalf("expected truncation for %d-byte line", len(line))
	}
	if len(out) > GrepMaxLineBytes {
		t.Errorf("truncated line length %d exceeds %d", len(out), GrepMaxLineBytes)
	}
	if !utf8.ValidString(out) {
		t.Errorf("truncated line is not valid UTF-8: %q", out)
	}
	if !strings.Contains(out, "EXACT_MATCH") {
		t.Errorf("match-centered window lost match text: %q", out)
	}
	if !strings.Contains(out, "[col ") {
		t.Errorf("truncated line missing [col C] suffix: %q", out)
	}
}

func TestGrepRoundRobinFairness(t *testing.T) {
	t.Parallel()
	root, eng, _, _ := setupTestEngine(t, WithForceGoGrep(true))
	ctx := context.Background()

	// File A has 50 matches; files B, C, D each have 2 matches.
	// With MaxResults=8, round-robin fairness MUST include matches from all 4 files!
	var noisy strings.Builder
	for i := 1; i <= 50; i++ {
		fmt.Fprintf(&noisy, "FAIR_MATCH noisy %d\n", i)
	}
	writeTestFile(t, root, "a_noisy.txt", noisy.String())
	writeTestFile(t, root, "b_quiet.txt", "FAIR_MATCH b1\nFAIR_MATCH b2\n")
	writeTestFile(t, root, "c_quiet.txt", "FAIR_MATCH c1\nFAIR_MATCH c2\n")
	writeTestFile(t, root, "d_quiet.txt", "FAIR_MATCH d1\nFAIR_MATCH d2\n")

	res, err := eng.Grep(ctx, GrepRequest{
		Pattern:    "FAIR_MATCH",
		MaxResults: 8,
	})
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	for _, wantFile := range []string{"a_noisy.txt#", "b_quiet.txt#", "c_quiet.txt#", "d_quiet.txt#"} {
		if !strings.Contains(res.Output, wantFile) {
			t.Errorf("round-robin fairness starved %q:\n%s", wantFile, res.Output)
		}
	}
	if res.MatchCount != 8 || !res.Truncated {
		t.Errorf("MatchCount=%d Truncated=%v, want 8 and true", res.MatchCount, res.Truncated)
	}
}

func TestGlobMtimeSortPrefixFoldAndPartialTimeout(t *testing.T) {
	t.Parallel()
	root, eng, _, _ := setupTestEngine(t)
	ctx := context.Background()

	writeTestFile(t, root, ".gitignore", "ignored.go\n")
	writeTestFile(t, root, "ignored.go", "package ignored\n")
	writeTestFile(t, root, "node_modules/x.go", "package nm\n")

	fOld := writeTestFile(t, root, "pkg/a/old.go", "package a\n")
	fMid := writeTestFile(t, root, "pkg/a/mid.go", "package a\n")
	fNew := writeTestFile(t, root, "pkg/b/new.go", "package b\n")

	now := time.Now()
	_ = os.Chtimes(fOld, now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	_ = os.Chtimes(fMid, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	_ = os.Chtimes(fNew, now.Add(-1*time.Hour), now.Add(-1*time.Hour))

	res, err := eng.Glob(ctx, GlobRequest{Pattern: "**/*.go"})
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if res.Partial {
		t.Errorf("expected complete glob result")
	}
	wantOrder := []string{"pkg/b/new.go", "pkg/a/mid.go", "pkg/a/old.go"}
	if len(res.Matches) != len(wantOrder) {
		t.Fatalf("Matches = %v, want %v", res.Matches, wantOrder)
	}
	for i := range wantOrder {
		if res.Matches[i] != wantOrder[i] {
			t.Errorf("Matches[%d] = %q, want %q (full=%v)", i, res.Matches[i], wantOrder[i], res.Matches)
		}
	}
	if !strings.Contains(res.Output, "# pkg/") || !strings.Contains(res.Output, "## b/") {
		t.Errorf("expected prefix-folded glob output, got:\n%s", res.Output)
	}

	// Partial timeout test: 1ns timeout triggers Partial=true and explicit incomplete notice.
	resPartial, err := eng.Glob(ctx, GlobRequest{
		Pattern: "**/*.go",
		Timeout: 1 * time.Nanosecond,
	})
	if err != nil {
		t.Fatalf("Glob with short timeout must return partial result, not error: %v", err)
	}
	if !resPartial.Partial {
		t.Errorf("expected Partial=true on expired glob timeout")
	}
	if !strings.Contains(resPartial.Output, "[Partial results: search timed out after") {
		t.Errorf("missing partial timeout notice in output:\n%s", resPartial.Output)
	}
}

func checkListDirRoot(t *testing.T, eng *Engine) {
	t.Helper()
	ctx := context.Background()
	listRes, err := eng.ListDirectory(ctx, ListDirRequest{Path: ".", Limit: 3})
	if err != nil {
		t.Fatalf("ListDirectory root: %v", err)
	}
	if !listRes.Truncated || listRes.Shown != 3 {
		t.Errorf("ListDirectory Shown=%d Truncated=%v, want 3 and true", listRes.Shown, listRes.Truncated)
	}
	if strings.Contains(listRes.Output, "build/") || strings.Contains(listRes.Output, "node_modules/") {
		t.Errorf("root listing should respect gitignore/default ignores:\n%s", listRes.Output)
	}
	if !strings.Contains(listRes.Output, "dir\t-\tsub/") {
		t.Errorf("expected tab-separated dir entry, got:\n%s", listRes.Output)
	}
}

func checkListDirEscape(t *testing.T, eng *Engine) {
	t.Helper()
	ctx := context.Background()
	buildRes, err := eng.ListDirectory(ctx, ListDirRequest{Path: "build"})
	if err != nil {
		t.Fatalf("ListDirectory build: %v", err)
	}
	if !strings.Contains(buildRes.Output, "file\t5\toutput.bin") {
		t.Errorf("gitignore escape hatch failed for build/:\n%s", buildRes.Output)
	}
	nmRes, err := eng.ListDirectory(ctx, ListDirRequest{Path: "node_modules"})
	if err != nil {
		t.Fatalf("ListDirectory node_modules: %v", err)
	}
	if !strings.Contains(nmRes.Output, "dir\t-\tdep/") {
		t.Errorf("default-ignore escape hatch failed for node_modules/:\n%s", nmRes.Output)
	}
}

func checkListDirTreeBudget(t *testing.T, eng *Engine) {
	t.Helper()
	ctx := context.Background()
	treeRes, err := eng.Tree(ctx, TreeRequest{Path: ".", Depth: 4, MaxNodes: 4})
	if err != nil {
		t.Fatalf("Tree: %v", err)
	}
	if !treeRes.Truncated || treeRes.Nodes != 4 {
		t.Errorf("Tree Nodes=%d Truncated=%v, want 4 and true:\n%s", treeRes.Nodes, treeRes.Truncated, treeRes.Output)
	}
	if !strings.Contains(treeRes.Output, "[Tree truncated at 4 nodes]") {
		t.Errorf("missing tree truncation marker:\n%s", treeRes.Output)
	}
	if strings.Contains(treeRes.Output, "node_modules") || strings.Contains(treeRes.Output, "build/") {
		t.Errorf("Tree should exclude ignored directories:\n%s", treeRes.Output)
	}
}

func TestListDirectorySliceAndGitignoreEscapeHatchAndTreeBudget(t *testing.T) {
	t.Parallel()
	root, eng, _, _ := setupTestEngine(t)

	writeTestFile(t, root, ".gitignore", "build/\n")
	writeTestFile(t, root, "build/output.bin", "12345")
	writeTestFile(t, root, "node_modules/dep/pkg.json", "{}")
	writeTestFile(t, root, "alpha.txt", "hello")
	writeTestFile(t, root, "beta.txt", "world!")
	writeTestFile(t, root, "gamma.txt", "123")
	writeTestFile(t, root, "sub/one.go", "package sub\n")
	writeTestFile(t, root, "sub/two.go", "package sub\n")
	writeTestFile(t, root, "sub2/three.go", "package sub2\n")

	// Normal root listing omits ignored build/ and node_modules/, sorts dirs before files, and respects Limit.
	checkListDirRoot(t, eng)

	// Escape hatch: explicitly listing gitignored "build" or default-ignored "node_modules" still shows contents!
	checkListDirEscape(t, eng)

	// Tree shared global node budget across subtrees.
	checkListDirTreeBudget(t, eng)
}

func checkBatchLimits(t *testing.T, eng *Engine) {
	t.Helper()
	ctx := context.Background()
	if _, err := eng.BatchRead(ctx, BatchReadRequest{}); !errors.Is(err, ErrEmptyBatch) {
		t.Errorf("empty BatchRead error = %v, want ErrEmptyBatch", err)
	}
	// Reject > 16 requests.
	tooMany := make([]BatchItem, 17)
	for i := range tooMany {
		tooMany[i] = BatchItem{Kind: "read", Read: &ReadRequest{Path: "a.go"}}
	}
	if _, err := eng.BatchRead(ctx, BatchReadRequest{Requests: tooMany}); !errors.Is(err, ErrBatchTooLarge) {
		t.Errorf(">16 BatchRead error = %v, want ErrBatchTooLarge", err)
	}
}

func checkBatchDedup(t *testing.T, eng *Engine) string {
	t.Helper()
	ctx := context.Background()
	res, err := eng.BatchRead(ctx, BatchReadRequest{
		Requests: []BatchItem{
			{Kind: "read", Read: &ReadRequest{Path: "a.go"}},
			{Kind: "grep", Grep: &GrepRequest{Pattern: "const B"}},
			{Kind: "glob", Glob: &GlobRequest{Pattern: "*.go"}},
			{Kind: "read", Read: &ReadRequest{Path: "a.go"}}, // duplicate of #1
			{Kind: "read", Read: &ReadRequest{Path: "b.go"}},
		},
	})
	if err != nil {
		t.Fatalf("BatchRead: %v", err)
	}
	if len(res.Items) != 5 {
		t.Fatalf("len(Items) = %d, want 5", len(res.Items))
	}
	if !res.Items[3].Deduplicated || res.Items[3].DuplicateOf != 1 {
		t.Errorf("item 3 should be deduplicated against #1, got %+v", res.Items[3])
	}
	if res.Items[3].Output != res.Items[0].Output {
		t.Errorf("deduplicated item should reuse section #1 output")
	}
	return res.Output
}

func checkBatchOrder(t *testing.T, output string) {
	t.Helper()
	idx1 := strings.Index(output, "=== [1/5] read: a.go ===")
	idx2 := strings.Index(output, "=== [2/5] grep:")
	idx3 := strings.Index(output, "=== [3/5] glob: *.go ===")
	idx4 := strings.Index(output, "=== [4/5] read: a.go (duplicate of #1) ===")
	idx5 := strings.Index(output, "=== [5/5] read: b.go ===")
	if !(idx1 >= 0 && idx1 < idx2 && idx2 < idx3 && idx3 < idx4 && idx4 < idx5) {
		t.Fatalf("BatchRead sections out of order (%d, %d, %d, %d, %d):\n%s",
			idx1, idx2, idx3, idx4, idx5, output)
	}
}

func checkBatchSixteen(t *testing.T, eng *Engine, root string) {
	t.Helper()
	ctx := context.Background()
	sixteen := make([]BatchItem, 16)
	for i := range sixteen {
		if i%2 == 0 {
			sixteen[i] = BatchItem{Kind: "read", Read: &ReadRequest{Path: fmt.Sprintf("a.go:%d", (i%2)+1)}}
		} else {
			sixteen[i] = BatchItem{Kind: "grep", Grep: &GrepRequest{Pattern: "package"}}
		}
	}
	res16, err := eng.BatchRead(ctx, BatchReadRequest{Requests: sixteen})
	if err != nil {
		t.Fatalf("BatchRead(16): %v", err)
	}
	if len(res16.Items) != 16 {
		t.Fatalf("len(res16.Items) = %d, want 16", len(res16.Items))
	}
	if filepath.Base(root) == "" {
		t.Fatalf("unexpected empty root")
	}
}

func TestBatchReadConcurrentDedupOrderAndLimits(t *testing.T) {
	t.Parallel()
	root, eng, _, _ := setupTestEngine(t, WithForceGoGrep(true))

	writeTestFile(t, root, "a.go", "package main\nconst A = 1\n")
	writeTestFile(t, root, "b.go", "package main\nconst B = 2\n")

	checkBatchLimits(t, eng)

	// Mixed concurrent batch with duplicate requests: verify deduplication + exact order.
	checkBatchOrder(t, checkBatchDedup(t, eng))

	// Verify max 16 concurrent items execute cleanly under -race.
	checkBatchSixteen(t, eng, root)
}

func checkHiddenOff(t *testing.T, eng *Engine) {
	t.Helper()
	ctx := context.Background()
	hiddenOff, err := eng.ListDirectory(ctx, ListDirRequest{Path: ".", Limit: 3})
	if err != nil {
		t.Fatalf("ListDirectory(ShowHidden=false): %v", err)
	}
	if hiddenOff.Total != 3 || hiddenOff.Shown != 3 || hiddenOff.Truncated {
		t.Errorf("ShowHidden=false Total=%d Shown=%d Truncated=%v, want Total=3 Shown=3 Truncated=false:\n%s",
			hiddenOff.Total, hiddenOff.Shown, hiddenOff.Truncated, hiddenOff.Output)
	}
	for _, forbidden := range []string{".env", ".hidden_dir", ".gitignore", ".git", ".ignored_hidden"} {
		if strings.Contains(hiddenOff.Output, forbidden) {
			t.Errorf("ShowHidden=false leaked hidden entry %q:\n%s", forbidden, hiddenOff.Output)
		}
	}
	for _, required := range []string{"dir\t-\tvisible_dir/", "file\t2\talpha.txt", "file\t2\tbeta.txt"} {
		if !strings.Contains(hiddenOff.Output, required) {
			t.Errorf("ShowHidden=false missing visible entry %q:\n%s", required, hiddenOff.Output)
		}
	}
}

func checkHiddenOn(t *testing.T, eng *Engine) {
	t.Helper()
	ctx := context.Background()
	hiddenOn, err := eng.ListDirectory(ctx, ListDirRequest{Path: ".", ShowHidden: true})
	if err != nil {
		t.Fatalf("ListDirectory(ShowHidden=true): %v", err)
	}
	for _, required := range []string{"dir\t-\t.hidden_dir/", "file\t9\t.env", "file\t16\t.gitignore", "dir\t-\tvisible_dir/"} {
		if !strings.Contains(hiddenOn.Output, required) {
			t.Errorf("ShowHidden=true missing expected entry %q:\n%s", required, hiddenOn.Output)
		}
	}
	for _, forbidden := range []string{"\t.git/", "\t.ignored_hidden"} {
		if strings.Contains(hiddenOn.Output, forbidden) {
			t.Errorf("ShowHidden=true should keep %q ignored:\n%s", forbidden, hiddenOn.Output)
		}
	}
}

// Property: ListDirectory omits entries starting with "." when ShowHidden is false
// (before Limit slicing and stat) and includes non-ignored dotfiles/dot-dirs when
// ShowHidden is true, while keeping default-ignored .git excluded unless targeted.
// Seam: Engine.ListDirectory.
// Fault: Ignoring ListDirRequest.ShowHidden and returning dotfiles by default.
func TestListDirectoryShowHiddenInvariant(t *testing.T) {
	t.Parallel()
	root, eng, _, _ := setupTestEngine(t)
	ctx := context.Background()

	writeTestFile(t, root, ".env", "SECRET=1\n")
	writeTestFile(t, root, ".hidden_dir/inside.txt", "hidden\n")
	writeTestFile(t, root, ".git/config", "[core]\n")
	writeTestFile(t, root, ".gitignore", ".ignored_hidden\n")
	writeTestFile(t, root, ".ignored_hidden", "ignored\n")
	writeTestFile(t, root, "visible_dir/file.txt", "ok\n")
	writeTestFile(t, root, "alpha.txt", "a\n")
	writeTestFile(t, root, "beta.txt", "b\n")

	// Default ShowHidden=false: zero dotfiles or dot-dirs, and hidden entries must not consume Limit slots.
	checkHiddenOff(t, eng)

	// ShowHidden=true: .env, .hidden_dir/, .gitignore are included, while .git and gitignored .ignored_hidden stay excluded.
	checkHiddenOn(t, eng)

	// Explicit escape hatch: targeting ".git" still lists its contents.
	gitRes, err := eng.ListDirectory(ctx, ListDirRequest{Path: ".git"})
	if err != nil {
		t.Fatalf("ListDirectory(.git): %v", err)
	}
	if !strings.Contains(gitRes.Output, "file\t7\tconfig") {
		t.Errorf("explicit .git listing missing config:\n%s", gitRes.Output)
	}
}

// Property: formatAndSeedGrepFor stats files before reading, skipping files larger
// than hashline.MaxTaggedFileBytes and non-regular files without tagging or snapshotting.
// Seam: Engine.formatAndSeedGrepFor.
// Fault: Unbounded os.ReadFile before Stat/Lstat causing OOM on >64 MiB files or reading non-regular entries.
func TestFormatAndSeedGrepOversizedAndNonRegularGuard(t *testing.T) {
	t.Parallel()
	root, eng, edits, _ := setupTestEngine(t, WithForceGoGrep(true))

	// Create a >64 MiB sparse file so Stat.Size() > hashline.MaxTaggedFileBytes.
	hugePath := filepath.Join(root, "huge.txt")
	f, err := os.Create(hugePath)
	if err != nil {
		t.Fatalf("Create huge.txt: %v", err)
	}
	if err := f.Truncate(hashline.MaxTaggedFileBytes + 4096); err != nil {
		_ = f.Close()
		t.Fatalf("Truncate huge.txt: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close huge.txt: %v", err)
	}

	dirPath := filepath.Join(root, "not_a_file")
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	smallPath := writeTestFile(t, root, "small.txt", "MATCH_LINE\n")

	hits := []*grepFileHits{
		{
			displayPath: "huge.txt",
			rootAbs:     root,
			absPath:     hugePath,
			lines:       []grepLine{{lineNum: 1, text: "MATCH_LINE", isMatch: true}},
		},
		{
			displayPath: "not_a_file",
			rootAbs:     root,
			absPath:     dirPath,
			lines:       []grepLine{{lineNum: 1, text: "MATCH_LINE", isMatch: true}},
		},
		{
			displayPath: "small.txt",
			rootAbs:     root,
			absPath:     smallPath,
			lines:       []grepLine{{lineNum: 1, text: "MATCH_LINE", isMatch: true}},
		},
	}

	res := eng.formatAndSeedGrepFor(context.Background(), hits, DefaultGrepMaxBytes, GrepResult{MatchCount: 3, UsedRipgrep: true})
	if strings.Contains(res.Output, "# huge.txt#") {
		t.Errorf("oversized file must remain untagged, got:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "# huge.txt\n") {
		t.Errorf("expected untagged header for huge.txt, got:\n%s", res.Output)
	}
	if strings.Contains(res.Output, "# not_a_file#") {
		t.Errorf("non-regular directory entry must remain untagged, got:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "# small.txt#") {
		t.Errorf("normal file should still be tagged, got:\n%s", res.Output)
	}
	if _, ok := edits.Latest(hugePath); ok {
		t.Errorf("oversized file must not be recorded in EditStore")
	}
	if _, ok := edits.Latest(smallPath); !ok {
		t.Errorf("normal file should be recorded in EditStore")
	}
}

// Property: Ripgrep and Pure Go RE2 produce identical matched file sets on both
// root and subdirectory/multi-path queries, honoring workspace .gitignore (including
// negation !keep.log and nested .gitignore without sibling cross-contamination),
// searching hidden dotfiles, excluding .git by default, and ignoring parent .gitignore
// files outside workspace root.
// Seam: Engine.Grep (rg vs ForceGoGrep).
// Fault: rg missing --hidden or dropping workspace .gitignore on subdirectory targets via --no-ignore-parent.
func TestGrepRipgrepAndGoRE2ParitySubdirGitignoreAndHidden(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not available on PATH")
	}

	// Place workspace inside an outer directory containing a hostile parent .gitignore
	// that ignores *.go; neither engine may honor .gitignore files outside workspace root.
	outer := t.TempDir()
	writeTestFile(t, outer, ".gitignore", "*.go\n")

	for _, withGitDir := range []bool{false, true} {
		name := "non_git_workspace"
		if withGitDir {
			name = "git_workspace"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wsRoot := filepath.Join(outer, name)
			if err := os.MkdirAll(wsRoot, 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}

			ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			t.Cleanup(func() { _ = ws.Close() })

			rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
			goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))
			ctx := context.Background()

			writeTestFile(t, wsRoot, ".gitignore", "*.log\n!keep.log\nignored_dir/\n")
			writeTestFile(t, wsRoot, "dirA/.gitignore", "*.bak\n!keep.bak\n")
			writeTestFile(t, wsRoot, "dirA/drop.log", "MATCH_TOKEN drop log\n")
			writeTestFile(t, wsRoot, "dirA/keep.log", "MATCH_TOKEN keep log\n")
			writeTestFile(t, wsRoot, "dirA/a.go", "package dira // MATCH_TOKEN\n")
			writeTestFile(t, wsRoot, "dirA/a.tmp", "MATCH_TOKEN tmp\n")
			writeTestFile(t, wsRoot, "dirA/sub/drop.bak", "MATCH_TOKEN drop bak\n")
			writeTestFile(t, wsRoot, "dirA/sub/keep.bak", "MATCH_TOKEN keep bak\n")
			writeTestFile(t, wsRoot, "dirA/sub/sub.go", "package sub // MATCH_TOKEN\n")
			writeTestFile(t, wsRoot, "dirB/b.go", "package dirb // MATCH_TOKEN\n")
			writeTestFile(t, wsRoot, "dirB/drop.log", "MATCH_TOKEN dirB drop log\n")
			writeTestFile(t, wsRoot, "dirB/sibling.bak", "MATCH_TOKEN sibling bak must not be ignored by dirA/.gitignore\n")
			writeTestFile(t, wsRoot, "ignored_dir/skip.go", "package skip // MATCH_TOKEN\n")
			writeTestFile(t, wsRoot, ".hidden.yml", "key: MATCH_TOKEN\n")
			writeTestFile(t, wsRoot, "dirA/.hidden_sub.yml", "key: MATCH_TOKEN\n")
			if withGitDir {
				writeTestFile(t, wsRoot, ".git/config", "# MATCH_TOKEN inside git\n")
			}

			cases := []struct {
				label       string
				req         GrepRequest
				wantFiles   []string
				forbidFiles []string
			}{
				{
					label: "root_all",
					req: GrepRequest{
						Pattern:     "MATCH_TOKEN",
						Path:        "",
						IncludeGlob: "!*.tmp",
						FilesOnly:   true,
					},
					wantFiles:   []string{".hidden.yml", ".hidden_sub.yml", "a.go", "keep.log", "keep.bak", "sub.go", "b.go", "sibling.bak"},
					forbidFiles: []string{"drop.log", "drop.bak", "a.tmp", "skip.go", "config"},
				},
				{
					label: "multi_subdir_dirA_dirB",
					req: GrepRequest{
						Pattern:     "MATCH_TOKEN",
						Path:        "dirA;dirB",
						IncludeGlob: "!*.tmp",
						FilesOnly:   true,
					},
					wantFiles:   []string{".hidden_sub.yml", "a.go", "keep.log", "keep.bak", "sub.go", "b.go", "sibling.bak"},
					forbidFiles: []string{"drop.log", "drop.bak", "a.tmp", "skip.go", ".hidden.yml", "config"},
				},
				{
					label: "nested_subdir_with_sibling_isolation",
					req: GrepRequest{
						Pattern:   "MATCH_TOKEN",
						Path:      "dirA/sub;dirB",
						FilesOnly: true,
					},
					wantFiles:   []string{"keep.bak", "sub.go", "b.go", "sibling.bak"},
					forbidFiles: []string{"drop.bak", "drop.log", "skip.go"},
				},
			}

			for _, tc := range cases {
				t.Run(tc.label, func(t *testing.T) {
					rgRes, err := rgEng.Grep(ctx, tc.req)
					if err != nil {
						t.Fatalf("rg Grep: %v", err)
					}
					if !rgRes.UsedRipgrep {
						t.Fatalf("expected UsedRipgrep=true")
					}
					goRes, err := goEng.Grep(ctx, tc.req)
					if err != nil {
						t.Fatalf("go Grep: %v", err)
					}
					if goRes.UsedRipgrep {
						t.Fatalf("expected UsedRipgrep=false")
					}

					if rgRes.Output != goRes.Output {
						t.Errorf("rg vs pure Go RE2 output diverged!\n--- rg ---\n%s\n--- go ---\n%s", rgRes.Output, goRes.Output)
					}
					if rgRes.FileCount != goRes.FileCount {
						t.Errorf("FileCount diverged: rg=%d go=%d", rgRes.FileCount, goRes.FileCount)
					}
					for _, want := range tc.wantFiles {
						if !strings.Contains(rgRes.Output, want) {
							t.Errorf("rg output missing %q:\n%s", want, rgRes.Output)
						}
						if !strings.Contains(goRes.Output, want) {
							t.Errorf("go output missing %q:\n%s", want, goRes.Output)
						}
					}
					for _, forbid := range tc.forbidFiles {
						if strings.Contains(rgRes.Output, forbid) {
							t.Errorf("rg output leaked forbidden %q:\n%s", forbid, rgRes.Output)
						}
						if strings.Contains(goRes.Output, forbid) {
							t.Errorf("go output leaked forbidden %q:\n%s", forbid, goRes.Output)
						}
					}
				})
			}
		})
	}
}

func ancestorCandidates() []string {
	return []string{
		// Challenger 1 reproducer: dirA/sub and sibling dirB
		"dirA/sub/rel_ignored.txt",
		"dirA/sub/keep.log",
		"dirA/sub/anchored.txt",
		"dirA/sub/drop.log",
		"dirA/sub/ok.go",
		"dirA/sub/gen/out.txt",
		"dirA/sub/cache/item.txt",
		"dirA/anchored_top.txt",
		"dirA/sub/anchored_top.txt",
		"dirB/rel_ignored.txt",
		"dirB/sub/rel_ignored.txt",
		"dirB/sub/anchored.txt",
		"dirB/sub/keep.log",
		"dirB/sub/ok.go",
		"dirB/ok.go",
		"dirB/drop.log",
		"a/b/c/foo.txt",
		"a/b/c/bar.log",
		"a/b/c/drop.log",
		"a/b/c/drop.tmp",
		"a/b/c/keep.tmp",
		"a/b/c/reignored.log",
		"a/b/c/leaf_keep.log",
		"a/b/c/#hash.txt",
		"a/b/c/!bang.txt",
		"a/b/c/ok.go",
		// Glob/brace metacharacters in ancestor directory names
		"dir[1]/sub/secret.txt",
		"dir[1]/sub/ok.go",
		"brace{1,2}/sub/secret.txt",
		"brace{1,2}/sub/ok.go",
	}
}

func populateAncestorWS(t *testing.T, root string, candidates []string) {
	t.Helper()
	const token = "ORACLE_ANCESTOR_TOKEN"
	writeTestFile(t, root, ".gitignore", "*.log\n")
	writeTestFile(t, root, "dirA/.gitignore", strings.Join([]string{
		"# comment line must be ignored",
		"",
		"sub/rel_ignored.txt",
		"!sub/keep.log",
		"/sub/anchored.txt",
		"sub/gen/",
		"cache/",
		"/anchored_top.txt",
	}, "\n")+"\n")
	writeTestFile(t, root, "a/.gitignore", strings.Join([]string{
		"!b/c/reignored.log",
		"*.tmp",
	}, "\n")+"\n")
	writeTestFile(t, root, "a/b/.gitignore", strings.Join([]string{
		"c/foo.txt",
		"!c/bar.log",
		"c/reignored.log",
		"!c/keep.tmp",
		`\#hash.txt`,
		`\!` + "bang.txt",
	}, "\n")+"\n")
	writeTestFile(t, root, "a/b/c/.gitignore", "!leaf_keep.log\n")
	writeTestFile(t, root, "dir[1]/.gitignore", "sub/secret.txt\n")
	writeTestFile(t, root, "brace{1,2}/.gitignore", "sub/secret.txt\n")
	for _, rel := range candidates {
		writeTestFile(t, root, rel, token+" "+rel+"\n")
	}
}

func buildAncestorOracle(t *testing.T, root string, candidates []string) map[string]bool {
	t.Helper()
	initCmd := exec.Command("git", "init", "-q")
	initCmd.Dir = root
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init oracle: %v (%s)", err, string(out))
	}
	kept := make(map[string]bool, len(candidates))
	for _, rel := range candidates {
		chk := exec.Command("git", "check-ignore", "-q", rel)
		chk.Dir = root
		err := chk.Run()
		if err == nil {
			kept[rel] = false
			continue
		}
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == 1 {
			kept[rel] = true
			continue
		}
		t.Fatalf("git check-ignore %q unexpected error: %v", rel, err)
	}
	return kept
}

func checkAncestorOracle(t *testing.T, oracleKept map[string]bool) {
	t.Helper()
	if oracleKept["dirA/sub/rel_ignored.txt"] || !oracleKept["dirA/sub/keep.log"] || oracleKept["dirA/sub/anchored.txt"] {
		t.Fatalf("unexpected git oracle on dirA/sub: %+v", oracleKept)
	}
	if !oracleKept["dirA/sub/anchored_top.txt"] || oracleKept["dirA/anchored_top.txt"] {
		t.Fatalf("unexpected git oracle on /anchored_top.txt: %+v", oracleKept)
	}
	if oracleKept["a/b/c/#hash.txt"] || oracleKept["a/b/c/!bang.txt"] || !oracleKept["a/b/c/bar.log"] || oracleKept["a/b/c/foo.txt"] {
		t.Fatalf("unexpected git oracle on a/b/c: %+v", oracleKept)
	}
}

func expectedAncestorFiles(candidates []string, oracleKept map[string]bool, targetPaths string) []string {
	targets := strings.Split(targetPaths, ";")
	var want []string
	for _, rel := range candidates {
		if !oracleKept[rel] {
			continue
		}
		for _, tp := range targets {
			if rel == tp || strings.HasPrefix(rel, tp+"/") {
				want = append(want, rel)
				break
			}
		}
	}
	return want
}

func extractAncestorFiles(output string) []string {
	var stack []string
	var files []string
	for line := range strings.SplitSeq(output, "\n") {
		if line == "" {
			continue
		}
		hashes := 0
		for hashes < len(line) && line[hashes] == '#' {
			hashes++
		}
		if hashes > 0 && hashes < len(line) && line[hashes] == ' ' && strings.HasSuffix(line, "/") {
			chain := strings.TrimSuffix(line[hashes+1:], "/")
			depth := hashes - 1
			if depth <= len(stack) {
				stack = stack[:depth]
			}
			stack = append(stack, chain)
			continue
		}
		full := line
		if len(stack) > 0 {
			full = strings.Join(stack, "/") + "/" + line
		}
		files = append(files, full)
	}
	return files
}

func checkAncestorQuery(t *testing.T, rgEng, goEng *Engine, path string, wantFiles []string) {
	t.Helper()
	const token = "ORACLE_ANCESTOR_TOKEN"
	ctx := context.Background()
	req := GrepRequest{
		Pattern:   token,
		Path:      path,
		FilesOnly: true,
	}
	rgRes, err := rgEng.Grep(ctx, req)
	if err != nil {
		t.Fatalf("rg Grep(%q): %v", path, err)
	}
	if !rgRes.UsedRipgrep {
		t.Fatalf("expected UsedRipgrep=true")
	}
	goRes, err := goEng.Grep(ctx, req)
	if err != nil {
		t.Fatalf("go Grep(%q): %v", path, err)
	}
	if goRes.UsedRipgrep {
		t.Fatalf("expected UsedRipgrep=false")
	}
	rgFiles := extractAncestorFiles(rgRes.Output)
	goFiles := extractAncestorFiles(goRes.Output)
	wantSet := make(map[string]bool, len(wantFiles))
	for _, f := range wantFiles {
		wantSet[f] = true
	}
	assertExactSet := func(engine string, got []string) {
		t.Helper()
		gotSet := make(map[string]bool, len(got))
		for _, f := range got {
			gotSet[f] = true
			if !wantSet[f] {
				t.Errorf("%s leaked gitignored file %q (got=%v, want=%v)", engine, f, got, wantFiles)
			}
		}
		for _, f := range wantFiles {
			if !gotSet[f] {
				t.Errorf("%s dropped non-ignored file %q (got=%v, want=%v)", engine, f, got, wantFiles)
			}
		}
	}
	assertExactSet("git_vs_pure_go", goFiles)
	assertExactSet("git_vs_ripgrep", rgFiles)
	if rgRes.Output != goRes.Output {
		t.Errorf("rg vs pure Go RE2 output diverged for path %q!\n--- rg ---\n%s\n--- go ---\n%s", path, rgRes.Output, goRes.Output)
	}
}

// Property: For any workspace (git or non-git) with hierarchical .gitignore files
// across root and non-root ancestor directories (containing slash-qualified relative
// rules, anchored rules, negated slash-qualified overrides, basename rules, dir-only
// rules, escaped \#/\! literals, 3-level precedence, and glob-metacharacter ancestor
// directory names), Engine.Grep under both ripgrep and Pure Go RE2 MUST match the
// exact set of non-ignored files computed independently by `git check-ignore -q`
// on both single-subdir and multi-path queries, with zero sibling cross-contamination.
// Seam: Engine.Grep (ripgrep vs ForceGoGrep).
// Independent oracle: `git check-ignore -q` on a real git repository.
// Fault: Passing non-root ancestor .gitignore verbatim to `rg --ignore-file` with
// cmd.Dir=rootAbs, mis-anchoring patterns relative to workspace root instead of
// filepath.Dir(ignorePath) and causing false positives (leaked ignored files) and
// false negatives (dropped negated overrides).
func TestGrepNonRootAncestorGitignoreMatchesGitCheckIgnore(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not available on PATH")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on PATH")
	}

	// Candidate files containing token; every file is checked against `git check-ignore -q`
	// to derive the independent ground-truth expected match set for each target path.
	candidateFiles := ancestorCandidates()

	// Build a ground-truth git repository to compute the oracle via `git check-ignore -q`.
	oracleRoot := t.TempDir()
	populateAncestorWS(t, oracleRoot, candidateFiles)
	oracleKept := buildAncestorOracle(t, oracleRoot, candidateFiles)

	// Sanity check that the oracle actually distinguishes ignored vs kept files.
	checkAncestorOracle(t, oracleKept)

	queries := []struct {
		label string
		path  string
	}{
		{label: "dirA_sub_single", path: "dirA/sub"},
		{label: "dirA_sub_and_sibling_dirB", path: "dirA/sub;dirB"},
		{label: "dirA_sub_and_dirB_sub", path: "dirA/sub;dirB/sub"},
		{label: "three_level_a_b_c", path: "a/b/c"},
		{label: "glob_brackets_dir1_sub", path: "dir[1]/sub"},
		{label: "glob_braces_sub", path: "brace{1,2}/sub"},
	}

	for _, withGit := range []bool{false, true} {
		modeName := "non_git_workspace"
		if withGit {
			modeName = "git_workspace"
		}
		t.Run(modeName, func(t *testing.T) {
			t.Parallel()
			wsRoot := t.TempDir()
			populateAncestorWS(t, wsRoot, candidateFiles)
			if withGit {
				cmd := exec.Command("git", "init", "-q")
				cmd.Dir = wsRoot
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git init: %v (%s)", err, string(out))
				}
			}

			ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			t.Cleanup(func() { _ = ws.Close() })

			rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
			goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))

			for _, q := range queries {
				t.Run(q.label, func(t *testing.T) {
					checkAncestorQuery(t, rgEng, goEng, q.path, expectedAncestorFiles(candidateFiles, oracleKept, q.path))
				})
			}
		})
	}
}

// Property: Rewritten ancestor ignore temp files created for ripgrep MUST always
// be removed before Engine.Grep returns, leaving zero leaked files in TMPDIR.
// Seam: Engine.Grep with ripgrep and non-root ancestor .gitignore.
// Fault: Missing defer os.Remove leaking temporary webjjonku-rgignore-* files.
func TestGrepRipgrepTempIgnoreCleanup(t *testing.T) {
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not available on PATH")
	}

	isolatedTmp := t.TempDir()
	t.Setenv("TMPDIR", isolatedTmp)
	t.Setenv("TEMP", isolatedTmp)
	t.Setenv("TMP", isolatedTmp)

	root, eng, _, _ := setupTestEngine(t, WithForceGoGrep(false))
	writeTestFile(t, root, ".gitignore", "*.log\n")
	writeTestFile(t, root, "dirA/.gitignore", "sub/drop.txt\n!sub/keep.log\n")
	writeTestFile(t, root, "dirA/sub/drop.txt", "CLEANUP_TOKEN\n")
	writeTestFile(t, root, "dirA/sub/keep.log", "CLEANUP_TOKEN\n")

	res, err := eng.Grep(context.Background(), GrepRequest{
		Pattern:   "CLEANUP_TOKEN",
		Path:      "dirA/sub",
		FilesOnly: true,
	})
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if !res.UsedRipgrep {
		t.Fatalf("expected UsedRipgrep=true")
	}
	if !strings.Contains(res.Output, "keep.log") || strings.Contains(res.Output, "drop.txt") {
		t.Fatalf("unexpected grep output:\n%s", res.Output)
	}

	entries, err := os.ReadDir(isolatedTmp)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", isolatedTmp, err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), "webjjonku-rgignore-") {
			t.Errorf("leaked temporary ignore file: %s", ent.Name())
		}
	}
}

// extractFilesFromGroupedOutput reconstructs sorted slash-separated relative paths
// from prefix-folded Grep FilesOnly output.
func extractFilesFromGroupedOutput(output string) []string {
	var stack []string
	var files []string
	for line := range strings.SplitSeq(output, "\n") {
		if line == "" {
			continue
		}
		hashes := 0
		for hashes < len(line) && line[hashes] == '#' {
			hashes++
		}
		if hashes > 0 && hashes < len(line) && line[hashes] == ' ' && strings.HasSuffix(line, "/") {
			chain := strings.TrimSuffix(line[hashes+1:], "/")
			depth := hashes - 1
			if depth <= len(stack) {
				stack = stack[:depth]
			}
			stack = append(stack, chain)
			continue
		}
		full := line
		if len(stack) > 0 {
			full = strings.Join(stack, "/") + "/" + line
		}
		files = append(files, full)
	}
	sort.Strings(files)
	return files
}

func assertExactFileSet(t *testing.T, label string, got, want []string) {
	t.Helper()
	gotSorted := append([]string(nil), got...)
	wantSorted := append([]string(nil), want...)
	sort.Strings(gotSorted)
	sort.Strings(wantSorted)
	if len(gotSorted) != len(wantSorted) {
		t.Errorf("%s file set mismatch:\n got: %v\nwant: %v", label, gotSorted, wantSorted)
		return
	}
	for i := range wantSorted {
		if gotSorted[i] != wantSorted[i] {
			t.Errorf("%s file set mismatch:\n got: %v\nwant: %v", label, gotSorted, wantSorted)
			return
		}
	}
}

// Property: For any IncludeGlob filter (extension globs, catch-all "*" and "**/*",
// combined positive+negative globs, and nested subdirectory targets), Engine.Grep
// under both ripgrep and Pure Go RE2 MUST respect root/ancestor .gitignore rules
// and default ignores (.git, node_modules, dist, __pycache__) with zero leakage
// and exact rg == Pure Go RE2 parity matching the git check-ignore oracle.
// Seam: Engine.Grep (ripgrep vs ForceGoGrep).
// Independent oracle: `git check-ignore -q` plus default-ignore and glob rules.
// Fault: Passing positive includeGlobs to `rg --glob`, which overrides .gitignore,
// --ignore-file, and earlier default-ignore `!` globs.
func TestGrepIncludeGlobRespectsGitignoreAndDefaultIgnores(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not available on PATH")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on PATH")
	}

	const token = "ORACLE_INCLUDE_TOKEN"

	populate := func(t *testing.T, root string, withGit bool) {
		t.Helper()
		if withGit {
			initCmd := exec.Command("git", "init", "-q")
			initCmd.Dir = root
			if out, err := initCmd.CombinedOutput(); err != nil {
				t.Fatalf("git init: %v (%s)", err, string(out))
			}
		}
		writeTestFile(t, root, ".gitignore", "build/\nignored.js\n*.pb.go\n")
		writeTestFile(t, root, "dirA/.gitignore", "sub/ignored.go\n")

		files := []string{
			"app.js",
			"app.go",
			"api.pb.go",
			"ignored.js",
			"build/out.js",
			"node_modules/pkg/index.js",
			"dist/bundle.js",
			"__pycache__/mod.js",
			".git/probe_marker",
			"dirA/sub/ignored.go",
			"dirA/sub/ok.go",
			"dirA/sub/extra.js",
		}
		for _, rel := range files {
			writeTestFile(t, root, rel, token+" "+rel+"\n")
		}
	}

	// Verify git check-ignore ground truth independently.
	oracleRoot := t.TempDir()
	populate(t, oracleRoot, true)
	gitIgnored := func(rel string) bool {
		t.Helper()
		chk := exec.Command("git", "check-ignore", "-q", rel)
		chk.Dir = oracleRoot
		err := chk.Run()
		if err == nil {
			return true
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return false
		}
		t.Fatalf("git check-ignore %q unexpected error: %v", rel, err)
		return false
	}
	if !gitIgnored("api.pb.go") || !gitIgnored("ignored.js") || !gitIgnored("build/out.js") || !gitIgnored("dirA/sub/ignored.go") {
		t.Fatalf("git oracle sanity check failed on ignored files")
	}
	if gitIgnored("app.go") || gitIgnored("app.js") || gitIgnored("dirA/sub/ok.go") || gitIgnored("dirA/sub/extra.js") {
		t.Fatalf("git oracle sanity check failed on kept files")
	}

	cases := []struct {
		label       string
		path        string
		includeGlob string
		want        []string
	}{
		{
			label:       "star_go",
			includeGlob: "*.go",
			want:        []string{"app.go", "dirA/sub/ok.go"},
		},
		{
			label:       "star_js",
			includeGlob: "*.js",
			want:        []string{"app.js", "dirA/sub/extra.js"},
		},
		{
			label:       "catchall_star",
			includeGlob: "*",
			want:        []string{"app.go", "app.js", "dirA/sub/extra.js", "dirA/sub/ok.go"},
		},
		{
			label:       "catchall_doublestar",
			includeGlob: "**/*",
			want:        []string{"app.go", "app.js", "dirA/sub/extra.js", "dirA/sub/ok.go"},
		},
		{
			label:       "positive_and_negative_glob",
			includeGlob: "*.go,!app.go",
			want:        []string{"dirA/sub/ok.go"},
		},
		{
			label:       "nested_subdir_star_go",
			path:        "dirA/sub",
			includeGlob: "*.go",
			want:        []string{"dirA/sub/ok.go"},
		},
	}

	for _, withGit := range []bool{false, true} {
		mode := "non_git_workspace"
		if withGit {
			mode = "git_workspace"
		}
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			wsRoot := t.TempDir()
			populate(t, wsRoot, withGit)

			ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			t.Cleanup(func() { _ = ws.Close() })

			rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
			goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))
			ctx := context.Background()

			for _, tc := range cases {
				t.Run(tc.label, func(t *testing.T) {
					req := GrepRequest{
						Pattern:     token,
						Path:        tc.path,
						IncludeGlob: tc.includeGlob,
						FilesOnly:   true,
					}
					rgRes, err := rgEng.Grep(ctx, req)
					if err != nil {
						t.Fatalf("rg Grep: %v", err)
					}
					if !rgRes.UsedRipgrep {
						t.Fatalf("expected UsedRipgrep=true")
					}
					goRes, err := goEng.Grep(ctx, req)
					if err != nil {
						t.Fatalf("go Grep: %v", err)
					}
					if goRes.UsedRipgrep {
						t.Fatalf("expected UsedRipgrep=false")
					}

					rgFiles := extractFilesFromGroupedOutput(rgRes.Output)
					goFiles := extractFilesFromGroupedOutput(goRes.Output)
					assertExactFileSet(t, "rg", rgFiles, tc.want)
					assertExactFileSet(t, "pure_go_re2", goFiles, tc.want)
					if rgRes.Output != goRes.Output {
						t.Errorf("rg vs pure Go RE2 output diverged:\n--- rg ---\n%s\n--- go ---\n%s", rgRes.Output, goRes.Output)
					}
				})
			}
		})
	}
}

// Property:
//  1. A .gitignore rule ending in "/**" (e.g., "foo/**", "**/bar/**") MUST match
//     only entries strictly beneath <prefix>/, never <prefix> itself (matching
//     `git check-ignore -q`).
//  2. Explicitly targeting a directory in Engine.Grep (rg and Pure Go RE2),
//     Engine.Glob, Engine.ListDirectory, and Engine.Tree MUST NOT bypass rules
//     for direct children (such as "foo/**" or root "*.log") and MUST NOT drop
//     nested non-ignored descendants when the targeted directory itself matched
//     a directory rule (such as "ignored_sub/"), while still enforcing rules and
//     default ignores strictly below the explicit target.
//
// Seam: Engine.Grep (ripgrep vs ForceGoGrep), Engine.Glob, Engine.ListDirectory, Engine.Tree.
// Independent oracle: `git check-ignore -q` plus ripgrep explicit-target rules.
// Fault: doublestar.Match("foo/**", "foo") self-match and depth-1 skipRootCheck/skipRootIgnore
// toggle leaking direct children (a/foo/bar.go, a/ignored_sub/drop.log) while dropping
// nested descendants (a/ignored_sub/nested/deep.go).
func TestExplicitTargetIgnoredDirAndDoubleStarSuffixParity(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not available on PATH")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on PATH")
	}

	const token = "ORACLE_EXPLICIT_TOKEN"

	populate := func(t *testing.T, root string, withGit bool) {
		t.Helper()
		if withGit {
			initCmd := exec.Command("git", "init", "-q")
			initCmd.Dir = root
			if out, err := initCmd.CombinedOutput(); err != nil {
				t.Fatalf("git init: %v (%s)", err, string(out))
			}
		}
		writeTestFile(t, root, ".gitignore", "*.log\n")
		writeTestFile(t, root, "a/.gitignore", "ignored_sub/\nfoo/**\n**/bar/**\n")
		writeTestFile(t, root, "a/ignored_sub/.gitignore", "!keep.log\n")

		files := []string{
			"a/foo/bar.go",
			"a/foo/sub/baz.go",
			"a/x/bar/hit.go",
			"a/ignored_sub/top.go",
			"a/ignored_sub/nested/deep.go",
			"a/ignored_sub/drop.log",
			"a/ignored_sub/keep.log",
			"a/ignored_sub/node_modules/pkg/dep.go",
			"a/ignored_sub/ignored_sub/nested_same.go",
		}
		for _, rel := range files {
			writeTestFile(t, root, rel, token+" "+rel+"\n")
		}
	}

	// Independent ground-truth oracle via git check-ignore -q.
	oracleRoot := t.TempDir()
	populate(t, oracleRoot, true)
	gitCheckIgnored := func(rel string) bool {
		t.Helper()
		chk := exec.Command("git", "check-ignore", "-q", rel)
		chk.Dir = oracleRoot
		err := chk.Run()
		if err == nil {
			return true
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return false
		}
		t.Fatalf("git check-ignore %q unexpected error: %v", rel, err)
		return false
	}
	if gitCheckIgnored("a/foo") {
		t.Fatalf("git oracle: expected a/foo itself NOT to be ignored by foo/**")
	}
	if !gitCheckIgnored("a/foo/bar.go") || !gitCheckIgnored("a/foo/sub") {
		t.Fatalf("git oracle: expected entries under a/foo/ to be ignored by foo/**")
	}
	if gitCheckIgnored("a/x/bar") || !gitCheckIgnored("a/x/bar/hit.go") {
		t.Fatalf("git oracle: expected **/bar/** to ignore entries inside a/x/bar but not a/x/bar itself")
	}
	if !gitCheckIgnored("a/ignored_sub") {
		t.Fatalf("git oracle: expected a/ignored_sub to be ignored by ignored_sub/")
	}

	for _, withGit := range []bool{false, true} {
		mode := "non_git_workspace"
		if withGit {
			mode = "git_workspace"
		}
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			wsRoot := t.TempDir()
			populate(t, wsRoot, withGit)

			ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			t.Cleanup(func() { _ = ws.Close() })

			rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
			goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))
			ctx := context.Background()

			cases := []struct {
				label     string
				path      string
				checkGlob bool
				want      []string
			}{
				{
					label:     "prefix_doublestar_a_foo",
					path:      "a/foo",
					checkGlob: true,
					want:      nil,
				},
				{
					label:     "leading_and_trailing_doublestar_a_x_bar",
					path:      "a/x/bar",
					checkGlob: true,
					want:      nil,
				},
				{
					label:     "explicit_ignored_dir_a_ignored_sub",
					path:      "a/ignored_sub",
					checkGlob: true,
					want: []string{
						"a/ignored_sub/keep.log",
						"a/ignored_sub/nested/deep.go",
						"a/ignored_sub/top.go",
					},
				},
				{
					label:     "nested_inside_ignored_dir",
					path:      "a/ignored_sub/nested",
					checkGlob: true,
					want:      []string{"a/ignored_sub/nested/deep.go"},
				},
				{
					label:     "multipath_ignored_sub_and_foo",
					path:      "a/ignored_sub;a/foo",
					checkGlob: false,
					want: []string{
						"a/ignored_sub/keep.log",
						"a/ignored_sub/nested/deep.go",
						"a/ignored_sub/top.go",
					},
				},
			}

			for _, tc := range cases {
				t.Run(tc.label, func(t *testing.T) {
					req := GrepRequest{
						Pattern:   token,
						Path:      tc.path,
						FilesOnly: true,
					}
					rgRes, err := rgEng.Grep(ctx, req)
					if err != nil {
						t.Fatalf("rg Grep(%q): %v", tc.path, err)
					}
					if !rgRes.UsedRipgrep {
						t.Fatalf("expected UsedRipgrep=true")
					}
					goRes, err := goEng.Grep(ctx, req)
					if err != nil {
						t.Fatalf("go Grep(%q): %v", tc.path, err)
					}
					if goRes.UsedRipgrep {
						t.Fatalf("expected UsedRipgrep=false")
					}

					rgFiles := extractFilesFromGroupedOutput(rgRes.Output)
					goFiles := extractFilesFromGroupedOutput(goRes.Output)
					assertExactFileSet(t, "rg", rgFiles, tc.want)
					assertExactFileSet(t, "pure_go_re2", goFiles, tc.want)
					if rgRes.Output != goRes.Output {
						t.Errorf("rg vs pure Go RE2 diverged for %q:\n--- rg ---\n%s\n--- go ---\n%s", tc.path, rgRes.Output, goRes.Output)
					}

					if tc.checkGlob {
						globRes, err := goEng.Glob(ctx, GlobRequest{
							Pattern: "**/*",
							Path:    tc.path,
						})
						if err != nil {
							t.Fatalf("Glob(%q): %v", tc.path, err)
						}
						// Glob matches all non-ignored files including dotfiles (.gitignore);
						// filter out .gitignore before comparing with token-bearing files.
						var globNonDot []string
						for _, m := range globRes.Matches {
							if strings.HasSuffix(m, "/.gitignore") || m == ".gitignore" {
								continue
							}
							globNonDot = append(globNonDot, m)
						}
						assertExactFileSet(t, "glob", globNonDot, tc.want)
					}
				})
			}

			// Verify ListDirectory and Tree on explicitly targeted a/ignored_sub also apply
			// root/ancestor/local .gitignore rules and default ignores consistently.
			listRes, err := goEng.ListDirectory(ctx, ListDirRequest{Path: "a/ignored_sub"})
			if err != nil {
				t.Fatalf("ListDirectory(a/ignored_sub): %v", err)
			}
			for _, want := range []string{"dir\t-\tnested/", "top.go", "keep.log"} {
				if !strings.Contains(listRes.Output, want) {
					t.Errorf("ListDirectory(a/ignored_sub) missing %q:\n%s", want, listRes.Output)
				}
			}
			for _, forbid := range []string{"drop.log", "node_modules/", "ignored_sub/"} {
				if strings.Contains(listRes.Output, forbid) {
					t.Errorf("ListDirectory(a/ignored_sub) leaked ignored entry %q:\n%s", forbid, listRes.Output)
				}
			}

			treeRes, err := goEng.Tree(ctx, TreeRequest{Path: "a/ignored_sub", Depth: 4})
			if err != nil {
				t.Fatalf("Tree(a/ignored_sub): %v", err)
			}
			for _, want := range []string{"nested/", "deep.go", "top.go", "keep.log"} {
				if !strings.Contains(treeRes.Output, want) {
					t.Errorf("Tree(a/ignored_sub) missing %q:\n%s", want, treeRes.Output)
				}
			}
			for _, forbid := range []string{"drop.log", "node_modules/", "nested_same.go"} {
				if strings.Contains(treeRes.Output, forbid) {
					t.Errorf("Tree(a/ignored_sub) leaked ignored entry %q:\n%s", forbid, treeRes.Output)
				}
			}
		})
	}
}

// Property: Because a gitignore pattern ending in "/**" (e.g. "foo/**", "sub/dir/**")
// does NOT ignore the prefix directory itself, walking from an ancestor directory
// MUST descend into the prefix directory so negated children (e.g. "!foo/keep.go")
// remain visible in Grep (rg and Pure Go RE2), Glob, and ListDirectory, matching
// `git check-ignore -q`.
// Seam: Engine.Grep (rg vs ForceGoGrep), Engine.Glob, Engine.ListDirectory.
// Independent oracle: `git check-ignore -q`.
// Fault: doublestar.Match("foo/**", "foo") returning true and pruning directory "foo"
// before negated children like "!foo/keep.go" can be reached.
func TestGitignoreDoubleStarSuffixNeverSelfMatchesPrefixDir(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not available on PATH")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on PATH")
	}

	const token = "ORACLE_DOUBLESTAR_NEGATE"

	wsRoot := t.TempDir()
	initCmd := exec.Command("git", "init", "-q")
	initCmd.Dir = wsRoot
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, string(out))
	}

	writeTestFile(t, wsRoot, "a/.gitignore", "foo/**\n!foo/keep.go\n")
	writeTestFile(t, wsRoot, "a/foo/bar.go", token+" bar\n")
	writeTestFile(t, wsRoot, "a/foo/keep.go", token+" keep\n")
	writeTestFile(t, wsRoot, "a/foo/sub/baz.go", token+" baz\n")

	// Independent oracle check via git check-ignore -q.
	for _, tc := range []struct {
		rel     string
		ignored bool
	}{
		{rel: "a/foo", ignored: false},
		{rel: "a/foo/bar.go", ignored: true},
		{rel: "a/foo/keep.go", ignored: false},
		{rel: "a/foo/sub", ignored: true},
		{rel: "a/foo/sub/baz.go", ignored: true},
	} {
		chk := exec.Command("git", "check-ignore", "-q", tc.rel)
		chk.Dir = wsRoot
		err := chk.Run()
		gotIgnored := err == nil
		if gotIgnored != tc.ignored {
			t.Fatalf("git oracle mismatch for %q: got ignored=%v, want %v (err=%v)", tc.rel, gotIgnored, tc.ignored, err)
		}
	}

	ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })

	rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
	goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))
	ctx := context.Background()

	want := []string{"a/foo/keep.go"}
	for _, target := range []string{".", "a"} {
		req := GrepRequest{Pattern: token, Path: target, FilesOnly: true}
		rgRes, err := rgEng.Grep(ctx, req)
		if err != nil {
			t.Fatalf("rg Grep(%q): %v", target, err)
		}
		goRes, err := goEng.Grep(ctx, req)
		if err != nil {
			t.Fatalf("go Grep(%q): %v", target, err)
		}
		assertExactFileSet(t, "rg("+target+")", extractFilesFromGroupedOutput(rgRes.Output), want)
		assertExactFileSet(t, "pure_go_re2("+target+")", extractFilesFromGroupedOutput(goRes.Output), want)
		if rgRes.Output != goRes.Output {
			t.Errorf("rg vs pure Go RE2 diverged for %q:\n--- rg ---\n%s\n--- go ---\n%s", target, rgRes.Output, goRes.Output)
		}

		globRes, err := goEng.Glob(ctx, GlobRequest{Pattern: "**/*.go", Path: target})
		if err != nil {
			t.Fatalf("Glob(%q): %v", target, err)
		}
		assertExactFileSet(t, "glob("+target+")", globRes.Matches, want)
	}

	listRes, err := goEng.ListDirectory(ctx, ListDirRequest{Path: "a"})
	if err != nil {
		t.Fatalf("ListDirectory(a): %v", err)
	}
	if !strings.Contains(listRes.Output, "dir\t-\tfoo/") {
		t.Errorf("ListDirectory(a) must still show non-ignored directory foo/:\n%s", listRes.Output)
	}
}

// Property: For all Grep queries using negative !glob exclusions (trailing-slash
// directory-only !dir/, bare-name !dir matching both directories and regular files,
// root-anchored !/dir/ and !/file, doublestar !vendor/** and !vendor/**/, path-qualified
// !pkg/*.go, literal leading-# !#hash.go, and subdirectory targets Path="pkg") as well
// as root-anchored positive includeGlobs (/app.go, /pkg/*.go), ripgrep (UsedRipgrep=true)
// and Pure Go RE2 (UsedRipgrep=false) MUST produce identical file sets and formatted
// output matching gitignore-style root-anchored glob semantics.
// Seam: Engine.Grep (WithForceGoGrep(false) vs WithForceGoGrep(true)).
// Independent oracle: gitignore-style glob semantics and ripgrep ground truth.
// Faults detected:
//   - Pure Go RE2 failing to match !vendor/, !vendor, and !/vendor/ against ancestor dirs
//   - Trailing-slash !vendor/ or !dir_named_file/ wrongly excluding regular files
//   - Bare !vendor failing to exclude regular file other/vendor
//   - Leading / in !/app.go, !/vendor/, or /app.go not stripped and root-anchored
//   - Leading # in !#hash.go misinterpreted as a gitignore comment
func TestGrepExcludeAndAnchoredGlobParity(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not available on PATH")
	}

	const token = "ORACLE_EXCLUDE_GLOB_PARITY"

	for _, withGit := range []bool{true, false} {
		mode := "non_git"
		if withGit {
			mode = "git_repo"
		}
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			wsRoot := t.TempDir()
			if withGit {
				if _, err := exec.LookPath("git"); err != nil {
					t.Skip("git not available on PATH")
				}
				initCmd := exec.Command("git", "init", "-q")
				initCmd.Dir = wsRoot
				if out, err := initCmd.CombinedOutput(); err != nil {
					t.Fatalf("git init: %v (%s)", err, string(out))
				}
			}

			allFiles := []string{
				"#hash.go",
				"app.go",
				"dir_named_file",
				"other/vendor",
				"pkg/app.go",
				"pkg/ok.go",
				"pkg/vendor/inner.go",
				"pkg/vendor_file",
				"vendor/lib.go",
				"vendor/nested/deep.go",
			}
			for _, rel := range allFiles {
				writeTestFile(t, wsRoot, rel, token+" "+rel+"\n")
			}

			ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			t.Cleanup(func() { _ = ws.Close() })

			rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
			goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))
			ctx := context.Background()

			cases := []struct {
				label       string
				path        string
				includeGlob string
				want        []string
			}{
				{
					label:       "exclude_dir_trailing_slash",
					path:        ".",
					includeGlob: "!vendor/",
					want: []string{
						"#hash.go",
						"app.go",
						"dir_named_file",
						"other/vendor",
						"pkg/app.go",
						"pkg/ok.go",
						"pkg/vendor_file",
					},
				},
				{
					label:       "include_go_exclude_dir_trailing_slash",
					path:        ".",
					includeGlob: "*.go,!vendor/",
					want: []string{
						"#hash.go",
						"app.go",
						"pkg/app.go",
						"pkg/ok.go",
					},
				},
				{
					label:       "exclude_bare_name_dir_and_file",
					path:        ".",
					includeGlob: "!vendor",
					want: []string{
						"#hash.go",
						"app.go",
						"dir_named_file",
						"pkg/app.go",
						"pkg/ok.go",
						"pkg/vendor_file",
					},
				},
				{
					label:       "include_go_exclude_bare_name",
					path:        ".",
					includeGlob: "*.go,!vendor",
					want: []string{
						"#hash.go",
						"app.go",
						"pkg/app.go",
						"pkg/ok.go",
					},
				},
				{
					label:       "exclude_root_anchored_dir",
					path:        ".",
					includeGlob: "!/vendor/",
					want: []string{
						"#hash.go",
						"app.go",
						"dir_named_file",
						"other/vendor",
						"pkg/app.go",
						"pkg/ok.go",
						"pkg/vendor/inner.go",
						"pkg/vendor_file",
					},
				},
				{
					label:       "exclude_root_anchored_file",
					path:        ".",
					includeGlob: "!/app.go",
					want: []string{
						"#hash.go",
						"dir_named_file",
						"other/vendor",
						"pkg/app.go",
						"pkg/ok.go",
						"pkg/vendor/inner.go",
						"pkg/vendor_file",
						"vendor/lib.go",
						"vendor/nested/deep.go",
					},
				},
				{
					label:       "include_go_exclude_root_anchored_file",
					path:        ".",
					includeGlob: "*.go,!/app.go",
					want: []string{
						"#hash.go",
						"pkg/app.go",
						"pkg/ok.go",
						"pkg/vendor/inner.go",
						"vendor/lib.go",
						"vendor/nested/deep.go",
					},
				},
				{
					label:       "include_star_exclude_root_anchored_file",
					path:        ".",
					includeGlob: "*,!/app.go",
					want: []string{
						"#hash.go",
						"dir_named_file",
						"other/vendor",
						"pkg/app.go",
						"pkg/ok.go",
						"pkg/vendor/inner.go",
						"pkg/vendor_file",
						"vendor/lib.go",
						"vendor/nested/deep.go",
					},
				},
				{
					label:       "include_root_anchored_file_only",
					path:        ".",
					includeGlob: "/app.go",
					want: []string{
						"app.go",
					},
				},
				{
					label:       "include_root_anchored_pkg_go",
					path:        ".",
					includeGlob: "/pkg/*.go",
					want: []string{
						"pkg/app.go",
						"pkg/ok.go",
					},
				},
				{
					label:       "exclude_vendor_doublestar",
					path:        ".",
					includeGlob: "!vendor/**",
					want: []string{
						"#hash.go",
						"app.go",
						"dir_named_file",
						"other/vendor",
						"pkg/app.go",
						"pkg/ok.go",
						"pkg/vendor/inner.go",
						"pkg/vendor_file",
					},
				},
				{
					label:       "exclude_vendor_doublestar_dir_only",
					path:        ".",
					includeGlob: "!vendor/**/",
					want: []string{
						"#hash.go",
						"app.go",
						"dir_named_file",
						"other/vendor",
						"pkg/app.go",
						"pkg/ok.go",
						"pkg/vendor/inner.go",
						"pkg/vendor_file",
						"vendor/lib.go",
					},
				},
				{
					label:       "include_go_exclude_pkg_shallow_go",
					path:        ".",
					includeGlob: "*.go,!pkg/*.go",
					want: []string{
						"#hash.go",
						"app.go",
						"pkg/vendor/inner.go",
						"vendor/lib.go",
						"vendor/nested/deep.go",
					},
				},
				{
					label:       "exclude_trailing_slash_does_not_match_regular_file",
					path:        ".",
					includeGlob: "!dir_named_file/",
					want:        allFiles,
				},
				{
					label:       "exclude_bare_matches_regular_file",
					path:        ".",
					includeGlob: "!dir_named_file",
					want: []string{
						"#hash.go",
						"app.go",
						"other/vendor",
						"pkg/app.go",
						"pkg/ok.go",
						"pkg/vendor/inner.go",
						"pkg/vendor_file",
						"vendor/lib.go",
						"vendor/nested/deep.go",
					},
				},
				{
					label:       "exclude_literal_leading_hash",
					path:        ".",
					includeGlob: "!#hash.go",
					want: []string{
						"app.go",
						"dir_named_file",
						"other/vendor",
						"pkg/app.go",
						"pkg/ok.go",
						"pkg/vendor/inner.go",
						"pkg/vendor_file",
						"vendor/lib.go",
						"vendor/nested/deep.go",
					},
				},
				{
					label:       "subpath_pkg_with_root_anchored_exclude_vendor",
					path:        "pkg",
					includeGlob: "!/vendor/",
					want: []string{
						"pkg/app.go",
						"pkg/ok.go",
						"pkg/vendor/inner.go",
						"pkg/vendor_file",
					},
				},
				{
					label:       "subpath_pkg_with_unanchored_exclude_vendor",
					path:        "pkg",
					includeGlob: "!vendor/",
					want: []string{
						"pkg/app.go",
						"pkg/ok.go",
						"pkg/vendor_file",
					},
				},
				{
					label:       "subpath_pkg_with_root_anchored_exclude_app",
					path:        "pkg",
					includeGlob: "!/app.go",
					want: []string{
						"pkg/app.go",
						"pkg/ok.go",
						"pkg/vendor/inner.go",
						"pkg/vendor_file",
					},
				},
				{
					label:       "explicit_vendor_path_excluded_by_vendor_slash",
					path:        "vendor",
					includeGlob: "!vendor/",
					want:        nil,
				},
			}

			for _, tc := range cases {
				t.Run(tc.label, func(t *testing.T) {
					req := GrepRequest{
						Pattern:     token,
						Path:        tc.path,
						IncludeGlob: tc.includeGlob,
						FilesOnly:   true,
					}
					rgRes, err := rgEng.Grep(ctx, req)
					if err != nil {
						t.Fatalf("rg Grep(%q, %q): %v", tc.path, tc.includeGlob, err)
					}
					if !rgRes.UsedRipgrep {
						t.Fatalf("expected UsedRipgrep=true")
					}
					goRes, err := goEng.Grep(ctx, req)
					if err != nil {
						t.Fatalf("go Grep(%q, %q): %v", tc.path, tc.includeGlob, err)
					}
					if goRes.UsedRipgrep {
						t.Fatalf("expected UsedRipgrep=false")
					}

					rgFiles := extractFilesFromGroupedOutput(rgRes.Output)
					goFiles := extractFilesFromGroupedOutput(goRes.Output)
					assertExactFileSet(t, "rg", rgFiles, tc.want)
					assertExactFileSet(t, "pure_go_re2", goFiles, tc.want)
					if rgRes.Output != goRes.Output {
						t.Errorf("rg vs pure Go RE2 diverged for path=%q glob=%q:\n--- rg ---\n%s\n--- go ---\n%s",
							tc.path, tc.includeGlob, rgRes.Output, goRes.Output)
					}
				})
			}
		})
	}
}

func linkSymlinkWalk(t *testing.T, wsRoot, outsideDir, secretFile string) string {
	t.Helper()
	escapeLink := filepath.Join(wsRoot, "escape_link.txt")
	if err := os.Symlink(secretFile, escapeLink); err != nil {
		t.Skipf("symlinks unavailable in this environment: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(wsRoot, "escape_dir")); err != nil {
		t.Fatalf("symlink escape_dir: %v", err)
	}
	if err := os.Symlink(filepath.Join(wsRoot, "app.go"), filepath.Join(wsRoot, "internal_link.go")); err != nil {
		t.Fatalf("symlink internal_link.go: %v", err)
	}
	if err := os.Symlink("app.go", filepath.Join(wsRoot, "rel_internal_link.go")); err != nil {
		t.Fatalf("symlink rel_internal_link.go: %v", err)
	}
	if err := os.Symlink(filepath.Join(wsRoot, "pkg"), filepath.Join(wsRoot, "internal_dir_link")); err != nil {
		t.Fatalf("symlink internal_dir_link: %v", err)
	}
	if err := os.Symlink("pkg", filepath.Join(wsRoot, "rel_internal_dir_link")); err != nil {
		t.Fatalf("symlink rel_internal_dir_link: %v", err)
	}
	return escapeLink
}

func setupSymlinkWalk(t *testing.T) (*workspace.Manager, *Engine, *hashline.EditStore, string, string) {
	t.Helper()
	outsideDir := t.TempDir()
	secretFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("EXFIL_TOKEN_999 OUTSIDE_SECRET_BODY\n"), 0o600); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "nested.txt"), []byte("EXFIL_TOKEN_999 NESTED_SECRET_BODY\n"), 0o600); err != nil {
		t.Fatalf("write outside nested secret: %v", err)
	}
	wsRoot := t.TempDir()
	if _, err := exec.LookPath("git"); err == nil {
		initCmd := exec.Command("git", "init", "-q")
		initCmd.Dir = wsRoot
		if out, err := initCmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v (%s)", err, string(out))
		}
	}
	writeTestFile(t, wsRoot, "app.go", "EXFIL_TOKEN_999 in_workspace_app\n")
	writeTestFile(t, wsRoot, "pkg/real.go", "EXFIL_TOKEN_999 in_workspace_pkg\n")
	escapeLink := linkSymlinkWalk(t, wsRoot, outsideDir, secretFile)
	ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	goEdits := hashline.NewEditStore()
	goEng := NewEngine(ws, goEdits, nil, nil, WithForceGoGrep(true))
	return ws, goEng, goEdits, escapeLink, secretFile
}

func checkSymlinkGo(t *testing.T, goEng *Engine, goEdits *hashline.EditStore, escapeLink, secretFile string) (string, string) {
	t.Helper()
	ctx := context.Background()
	wantFiles := []string{"app.go", "pkg/real.go"}
	goFilesRes, err := goEng.Grep(ctx, GrepRequest{Pattern: "EXFIL_TOKEN_999", FilesOnly: true})
	if err != nil {
		t.Fatalf("go Grep(FilesOnly): %v", err)
	}
	assertExactFileSet(t, "pure_go_re2", extractFilesFromGroupedOutput(goFilesRes.Output), wantFiles)
	goFullRes, err := goEng.Grep(ctx, GrepRequest{Pattern: "EXFIL_TOKEN_999"})
	if err != nil {
		t.Fatalf("go Grep(full): %v", err)
	}
	for _, forbidden := range []string{"OUTSIDE_SECRET_BODY", "NESTED_SECRET_BODY", "escape_link.txt", "escape_dir", "internal_link.go", "rel_internal_link.go", "internal_dir_link", "rel_internal_dir_link"} {
		if strings.Contains(goFullRes.Output, forbidden) {
			t.Errorf("Pure Go Grep leaked %q:\n%s", forbidden, goFullRes.Output)
		}
	}
	if _, ok := goEdits.Latest(escapeLink); ok {
		t.Errorf("EditStore must not be seeded with escape_link.txt")
	}
	if _, ok := goEdits.Latest(secretFile); ok {
		t.Errorf("EditStore must not be seeded with outside secret file")
	}
	return goFilesRes.Output, goFullRes.Output
}

func checkSymlinkRG(t *testing.T, ws *workspace.Manager, goFilesOutput, goFullOutput string) {
	t.Helper()
	if _, err := exec.LookPath("rg"); err != nil {
		return
	}
	ctx := context.Background()
	wantFiles := []string{"app.go", "pkg/real.go"}
	rgEdits := hashline.NewEditStore()
	rgEng := NewEngine(ws, rgEdits, nil, nil, WithForceGoGrep(false))
	rgFilesRes, err := rgEng.Grep(ctx, GrepRequest{Pattern: "EXFIL_TOKEN_999", FilesOnly: true})
	if err != nil {
		t.Fatalf("rg Grep(FilesOnly): %v", err)
	}
	if !rgFilesRes.UsedRipgrep {
		t.Fatalf("expected UsedRipgrep=true for normal query")
	}
	assertExactFileSet(t, "rg", extractFilesFromGroupedOutput(rgFilesRes.Output), wantFiles)
	if rgFilesRes.Output != goFilesOutput {
		t.Errorf("rg vs pure Go FilesOnly diverged:\n--- rg ---\n%s\n--- go ---\n%s", rgFilesRes.Output, goFilesOutput)
	}
	rgFullRes, err := rgEng.Grep(ctx, GrepRequest{Pattern: "EXFIL_TOKEN_999"})
	if err != nil {
		t.Fatalf("rg Grep(full): %v", err)
	}
	if rgFullRes.Output != goFullOutput {
		t.Errorf("rg vs pure Go full output diverged:\n--- rg ---\n%s\n--- go ---\n%s", rgFullRes.Output, goFullOutput)
	}
}

func checkSymlinkFallback(t *testing.T, ws *workspace.Manager, escapeLink, secretFile string) {
	t.Helper()
	if _, err := exec.LookPath("rg"); err != nil {
		return
	}
	ctx := context.Background()
	// Malformed glob attack: rg exits 2 and falls back to Pure Go RE2.
	// Fallback MUST NOT exfiltrate outside-workspace symlinks or seed EditStore.
	fallbackEdits := hashline.NewEditStore()
	fallbackEng := NewEngine(ws, fallbackEdits, nil, nil, WithForceGoGrep(false))
	attackRes, err := fallbackEng.Grep(ctx, GrepRequest{
		Pattern:     "OUTSIDE_SECRET_BODY",
		IncludeGlob: "![x",
	})
	if err != nil {
		t.Fatalf("rg fallback Grep: %v", err)
	}
	if attackRes.MatchCount != 0 || strings.Contains(attackRes.Output, "OUTSIDE_SECRET_BODY") || strings.Contains(attackRes.Output, "escape_link.txt") {
		t.Errorf("malformed-glob fallback exfiltrated outside secret (matches=%d):\n%s", attackRes.MatchCount, attackRes.Output)
	}
	if _, ok := fallbackEdits.Latest(escapeLink); ok {
		t.Errorf("malformed-glob fallback seeded EditStore with escape_link.txt")
	}
	if _, ok := fallbackEdits.Latest(secretFile); ok {
		t.Errorf("malformed-glob fallback seeded EditStore with outside secret file")
	}
}

// Property: Grep (both ripgrep and Pure Go RE2, including fallback on malformed globs)
// MUST NOT follow symlinks during directory walks, MUST enforce *os.Root kernel
// confinement in file scanning and EditStore seeding, MUST match rg 100% by skipping
// both outside-workspace and in-workspace symlinks during walks, and MUST reject
// escaping .gitignore symlinks in Pure Go walks and ancestor .gitignore loading.
// Seam: Engine.Grep (WithForceGoGrep false/true), Engine.Glob, Engine.ListDirectory,
// Engine.Tree, EditStore.Latest, and Engine.formatAndSeedGrepFor.
// Independent oracle: workspace boundary invariant (zero bytes from outsideDir may
// appear in output or EditStore; only regular in-workspace files match; escaping
// .gitignore files must not suppress in-workspace files) and ripgrep walk parity.
// Faults detected:
//   - runGoGrepGroup.walkDir failing to skip os.ModeSymlink entries
//   - rg fallback on malformed IncludeGlob ("![x") exfiltrating outside-workspace symlinks
//   - readFileForGrepSeed reading escaping symlinks via unconfined os.ReadFile
//   - gitignoreMatcher.loadDir / isReadableIgnoreFile / writeRewrittenAncestorGitignore
//     following escaping .gitignore symlinks outside rootAbs
func TestGrepSymlinkConfinementAndParity(t *testing.T) {
	t.Parallel()

	t.Run("walk_confinement_and_rg_parity", func(t *testing.T) {
		t.Parallel()
		ws, goEng, goEdits, escapeLink, secretFile := setupSymlinkWalk(t)
		goFilesOutput, goFullOutput := checkSymlinkGo(t, goEng, goEdits, escapeLink, secretFile)
		checkSymlinkRG(t, ws, goFilesOutput, goFullOutput)
		checkSymlinkFallback(t, ws, escapeLink, secretFile)
	})

	t.Run("seed_confinement_rejects_escaping_symlink", func(t *testing.T) {
		t.Parallel()

		outsideDir := t.TempDir()
		secretFile := filepath.Join(outsideDir, "secret.txt")
		if err := os.WriteFile(secretFile, []byte("SEED_EXFIL_SECRET\n"), 0o600); err != nil {
			t.Fatalf("write outside secret: %v", err)
		}

		wsRoot := t.TempDir()
		escapeLink := filepath.Join(wsRoot, "escape_link.txt")
		if err := os.Symlink(secretFile, escapeLink); err != nil {
			t.Skipf("symlinks unavailable in this environment: %v", err)
		}

		ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() { _ = ws.Close() })

		edits := hashline.NewEditStore()
		eng := NewEngine(ws, edits, nil, nil)

		hits := []*grepFileHits{
			{
				displayPath: "escape_link.txt",
				rootAbs:     wsRoot,
				absPath:     escapeLink,
				lines:       []grepLine{{lineNum: 1, text: "SEED_EXFIL_SECRET", isMatch: true}},
			},
		}
		res := eng.formatAndSeedGrepFor(context.Background(), hits, DefaultGrepMaxBytes, GrepResult{MatchCount: 1})
		if strings.Contains(res.Output, "# escape_link.txt#") {
			t.Errorf("escaping symlink must not be read or tagged by readFileForGrepSeed:\n%s", res.Output)
		}
		if _, ok := edits.Latest(escapeLink); ok {
			t.Errorf("EditStore must not be seeded for escaping symlink")
		}
		if _, ok := edits.Latest(secretFile); ok {
			t.Errorf("EditStore must not be seeded for outside secret target")
		}
	})

	t.Run("escaping_gitignore_symlink_rejected", func(t *testing.T) {
		t.Parallel()

		outsideDir := t.TempDir()
		evilIgnore := filepath.Join(outsideDir, "evil_ignore")
		if err := os.WriteFile(evilIgnore, []byte("target.go\n*.go\n"), 0o600); err != nil {
			t.Fatalf("write evil_ignore: %v", err)
		}

		wsRoot := t.TempDir()
		writeTestFile(t, wsRoot, "sub/target.go", "GITIGNORE_ESCAPE_TOKEN in_sub\n")
		writeTestFile(t, wsRoot, "sub/deep/target.go", "GITIGNORE_ESCAPE_TOKEN in_deep\n")

		if err := os.Symlink(evilIgnore, filepath.Join(wsRoot, ".gitignore")); err != nil {
			t.Skipf("symlinks unavailable in this environment: %v", err)
		}
		if err := os.Symlink(evilIgnore, filepath.Join(wsRoot, "sub", ".gitignore")); err != nil {
			t.Fatalf("symlink sub/.gitignore: %v", err)
		}

		ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() { _ = ws.Close() })

		goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))
		ctx := context.Background()

		wantAll := []string{"sub/deep/target.go", "sub/target.go"}

		goRes, err := goEng.Grep(ctx, GrepRequest{Pattern: "GITIGNORE_ESCAPE_TOKEN", FilesOnly: true})
		if err != nil {
			t.Fatalf("go Grep: %v", err)
		}
		assertExactFileSet(t, "pure_go_re2", extractFilesFromGroupedOutput(goRes.Output), wantAll)

		globRes, err := goEng.Glob(ctx, GlobRequest{Pattern: "**/*.go"})
		if err != nil {
			t.Fatalf("Glob: %v", err)
		}
		assertExactFileSet(t, "glob", globRes.Matches, wantAll)

		listRes, err := goEng.ListDirectory(ctx, ListDirRequest{Path: "sub"})
		if err != nil {
			t.Fatalf("ListDirectory: %v", err)
		}
		if !strings.Contains(listRes.Output, "target.go") {
			t.Errorf("ListDirectory(sub) must not apply escaping .gitignore symlink:\n%s", listRes.Output)
		}

		treeRes, err := goEng.Tree(ctx, TreeRequest{Path: "sub", Depth: 3})
		if err != nil {
			t.Fatalf("Tree: %v", err)
		}
		if !strings.Contains(treeRes.Output, "target.go") {
			t.Errorf("Tree(sub) must not apply escaping .gitignore symlink:\n%s", treeRes.Output)
		}

		if _, err := exec.LookPath("rg"); err == nil {
			rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
			rgDeepRes, err := rgEng.Grep(ctx, GrepRequest{
				Pattern:   "GITIGNORE_ESCAPE_TOKEN",
				Path:      "sub/deep",
				FilesOnly: true,
			})
			if err != nil {
				t.Fatalf("rg Grep(sub/deep): %v", err)
			}
			if !rgDeepRes.UsedRipgrep {
				t.Fatalf("expected UsedRipgrep=true for sub/deep")
			}
			assertExactFileSet(t, "rg(sub/deep)", extractFilesFromGroupedOutput(rgDeepRes.Output), []string{"sub/deep/target.go"})
		}
	})
}

// Property: For all brace-alternation include and exclude globs (including single
// brace groups, negated brace groups, mixed comma/whitespace lists, nested braces,
// and root-anchored brace patterns), parseIncludeExcludeGlobs MUST preserve commas
// inside {...} brace groups and split only on top-level separators outside braces,
// so ripgrep (UsedRipgrep=true, no silent fallback) and Pure Go RE2 produce 100%
// identical expected file sets and formatted output.
// Seam: Engine.Grep (WithForceGoGrep(false) vs WithForceGoGrep(true)).
// Independent oracle: expected file sets derived from workspace layout and glob
// brace-alternation semantics, plus ripgrep ground truth (UsedRipgrep=true).
// Faults detected:
//   - Naive strings.FieldsFunc splitting on commas inside {...} brace alternations
//   - !*.{go,txt} crashing rg with exit code 2 (unclosed alternate group) and causing
//     silent fallback to Pure Go RE2 with corrupted glob tokens
//   - Failing to track nested brace depth in *.{go,{txt,md}}
func TestGrepBraceAlternationGlobsParity(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not available on PATH")
	}

	const token = "ORACLE_BRACE_GLOB_TOKEN"

	wsRoot := t.TempDir()
	files := []string{
		"app.go",
		"notes.md",
		"readme.txt",
		"pkg/notes.md",
		"pkg/ok.go",
		"vendor/lib.go",
		"other/vendor",
	}
	for _, rel := range files {
		writeTestFile(t, wsRoot, rel, token+" "+rel+"\n")
	}

	ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })

	ctx := context.Background()

	cases := []struct {
		label       string
		includeGlob string
		want        []string
	}{
		{
			label:       "include_brace_ext",
			includeGlob: "*.{go,txt}",
			want:        []string{"app.go", "pkg/ok.go", "readme.txt", "vendor/lib.go"},
		},
		{
			label:       "exclude_brace_ext",
			includeGlob: "!*.{go,txt}",
			want:        []string{"notes.md", "other/vendor", "pkg/notes.md"},
		},
		{
			label:       "include_brace_and_exclude_brace_dirs",
			includeGlob: "*.{go,txt},!{vendor,pkg}/",
			want:        []string{"app.go", "readme.txt"},
		},
		{
			label:       "exclude_brace_bare_names",
			includeGlob: "!{vendor,pkg}",
			want:        []string{"app.go", "notes.md", "readme.txt"},
		},
		{
			label:       "root_anchored_double_brace",
			includeGlob: "/{app,notes}.{go,md}",
			want:        []string{"app.go", "notes.md"},
		},
		{
			label:       "nested_braces",
			includeGlob: "*.{go,{txt,md}}",
			want:        []string{"app.go", "notes.md", "pkg/notes.md", "pkg/ok.go", "readme.txt", "vendor/lib.go"},
		},
		{
			label:       "whitespace_separated_brace_globs",
			includeGlob: "*.{go,txt} !{vendor,pkg}/",
			want:        []string{"app.go", "readme.txt"},
		},
		{
			label:       "root_anchored_exclude_brace",
			includeGlob: "!/{app,notes}.{go,md}",
			want:        []string{"other/vendor", "pkg/notes.md", "pkg/ok.go", "readme.txt", "vendor/lib.go"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
			goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))
			req := GrepRequest{
				Pattern:     token,
				IncludeGlob: tc.includeGlob,
				FilesOnly:   true,
			}
			rgRes, err := rgEng.Grep(ctx, req)
			if err != nil {
				t.Fatalf("rg Grep(%q): %v", tc.includeGlob, err)
			}
			if !rgRes.UsedRipgrep {
				t.Fatalf("expected UsedRipgrep=true for %q (no silent fallback)", tc.includeGlob)
			}
			goRes, err := goEng.Grep(ctx, req)
			if err != nil {
				t.Fatalf("go Grep(%q): %v", tc.includeGlob, err)
			}
			if goRes.UsedRipgrep {
				t.Fatalf("expected UsedRipgrep=false for Pure Go engine")
			}

			assertExactFileSet(t, "rg", extractFilesFromGroupedOutput(rgRes.Output), tc.want)
			assertExactFileSet(t, "pure_go_re2", extractFilesFromGroupedOutput(goRes.Output), tc.want)
			if rgRes.Output != goRes.Output {
				t.Errorf("rg vs pure Go diverged for %q:\n--- rg ---\n%s\n--- go ---\n%s",
					tc.includeGlob, rgRes.Output, goRes.Output)
			}
		})
	}
}

// Property: For all workspace searches (root, ".", nested subdirs, and explicit
// ignored targets), Engine.Grep MUST enforce *os.Root confinement on root and
// nested .gitignore files (rejecting escaping symlinks outside the workspace),
// MUST ignore .ignore and .rgignore files for engine parity, and MUST still
// enforce confined regular .gitignore rules (including nested overrides and
// explicit ignored directory targets) with UsedRipgrep=true and 100% rg == Pure Go RE2 parity.
// Seam: Engine.Grep (WithForceGoGrep(false) vs WithForceGoGrep(true)).
// Independent oracle: expected file sets derived from workspace layout and
// confined .gitignore semantics.
// Faults detected:
//   - rg natively following escaping root/.gitignore or sub/.gitignore symlinks outside workspace
//   - rg natively reading .ignore / .rgignore files and diverging from Pure Go RE2
//   - Passing --no-ignore without collecting confined root/nested .gitignore rules
func TestGrepGitignoreConfinementAndDotIgnoreParity(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not available on PATH")
	}

	t.Run("root_escaping_gitignore_symlink_rejected", func(t *testing.T) {
		t.Parallel()
		const token = "TOKEN_ROOT_IGNORE"

		outsideDir := t.TempDir()
		evilIgnore := filepath.Join(outsideDir, "evil_ignore")
		if err := os.WriteFile(evilIgnore, []byte("app.go\nsub_app.go\n"), 0o600); err != nil {
			t.Fatalf("write evil_ignore: %v", err)
		}

		wsRoot := t.TempDir()
		writeTestFile(t, wsRoot, "app.go", token+" root\n")
		writeTestFile(t, wsRoot, "sub/sub_app.go", token+" sub\n")
		if err := os.Symlink(evilIgnore, filepath.Join(wsRoot, ".gitignore")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() { _ = ws.Close() })

		rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
		goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))
		ctx := context.Background()

		want := []string{"app.go", "sub/sub_app.go"}
		for _, targetPath := range []string{"", "."} {
			req := GrepRequest{Pattern: token, Path: targetPath, FilesOnly: true}
			rgRes, err := rgEng.Grep(ctx, req)
			if err != nil {
				t.Fatalf("rg Grep(path=%q): %v", targetPath, err)
			}
			if !rgRes.UsedRipgrep {
				t.Fatalf("expected UsedRipgrep=true for path=%q", targetPath)
			}
			goRes, err := goEng.Grep(ctx, req)
			if err != nil {
				t.Fatalf("go Grep(path=%q): %v", targetPath, err)
			}
			assertExactFileSet(t, "rg(path="+targetPath+")", extractFilesFromGroupedOutput(rgRes.Output), want)
			assertExactFileSet(t, "go(path="+targetPath+")", extractFilesFromGroupedOutput(goRes.Output), want)
			if rgRes.Output != goRes.Output {
				t.Errorf("rg vs go diverged for path=%q:\n--- rg ---\n%s\n--- go ---\n%s", targetPath, rgRes.Output, goRes.Output)
			}
		}
	})

	t.Run("nested_escaping_gitignore_symlink_rejected", func(t *testing.T) {
		t.Parallel()
		const token = "TOKEN_NESTED_IGNORE"

		outsideDir := t.TempDir()
		evilIgnore := filepath.Join(outsideDir, "evil_ignore")
		if err := os.WriteFile(evilIgnore, []byte("sub_app.go\ndeep_app.go\n"), 0o600); err != nil {
			t.Fatalf("write evil_ignore: %v", err)
		}

		wsRoot := t.TempDir()
		writeTestFile(t, wsRoot, "app.go", token+" root\n")
		writeTestFile(t, wsRoot, "sub/sub_app.go", token+" sub\n")
		writeTestFile(t, wsRoot, "sub/deep/deep_app.go", token+" deep\n")
		if err := os.Symlink(evilIgnore, filepath.Join(wsRoot, "sub", ".gitignore")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() { _ = ws.Close() })

		rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
		goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))
		ctx := context.Background()

		cases := []struct {
			path string
			want []string
		}{
			{path: ".", want: []string{"app.go", "sub/deep/deep_app.go", "sub/sub_app.go"}},
			{path: "sub", want: []string{"sub/deep/deep_app.go", "sub/sub_app.go"}},
		}
		for _, tc := range cases {
			req := GrepRequest{Pattern: token, Path: tc.path, FilesOnly: true}
			rgRes, err := rgEng.Grep(ctx, req)
			if err != nil {
				t.Fatalf("rg Grep(path=%q): %v", tc.path, err)
			}
			if !rgRes.UsedRipgrep {
				t.Fatalf("expected UsedRipgrep=true for path=%q", tc.path)
			}
			goRes, err := goEng.Grep(ctx, req)
			if err != nil {
				t.Fatalf("go Grep(path=%q): %v", tc.path, err)
			}
			assertExactFileSet(t, "rg(path="+tc.path+")", extractFilesFromGroupedOutput(rgRes.Output), tc.want)
			assertExactFileSet(t, "go(path="+tc.path+")", extractFilesFromGroupedOutput(goRes.Output), tc.want)
			if rgRes.Output != goRes.Output {
				t.Errorf("rg vs go diverged for path=%q:\n--- rg ---\n%s\n--- go ---\n%s", tc.path, rgRes.Output, goRes.Output)
			}
		}
	})

	t.Run("dot_ignore_and_rgignore_not_applied", func(t *testing.T) {
		t.Parallel()
		const token = "TOKEN_DOTIGNORE_PARITY"

		wsRoot := t.TempDir()
		writeTestFile(t, wsRoot, ".ignore", "secret.go\n")
		writeTestFile(t, wsRoot, ".rgignore", "other.go\n")
		writeTestFile(t, wsRoot, ".gitignore", "dropped.log\n")
		writeTestFile(t, wsRoot, "app.go", token+" app\n")
		writeTestFile(t, wsRoot, "secret.go", token+" secret\n")
		writeTestFile(t, wsRoot, "other.go", token+" other\n")
		writeTestFile(t, wsRoot, "dropped.log", token+" dropped\n")

		ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() { _ = ws.Close() })

		rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
		goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))
		ctx := context.Background()

		req := GrepRequest{Pattern: token, Path: ".", FilesOnly: true}
		rgRes, err := rgEng.Grep(ctx, req)
		if err != nil {
			t.Fatalf("rg Grep: %v", err)
		}
		if !rgRes.UsedRipgrep {
			t.Fatalf("expected UsedRipgrep=true")
		}
		goRes, err := goEng.Grep(ctx, req)
		if err != nil {
			t.Fatalf("go Grep: %v", err)
		}

		want := []string{"app.go", "other.go", "secret.go"}
		assertExactFileSet(t, "rg", extractFilesFromGroupedOutput(rgRes.Output), want)
		assertExactFileSet(t, "go", extractFilesFromGroupedOutput(goRes.Output), want)
		if rgRes.Output != goRes.Output {
			t.Errorf("rg vs go diverged:\n--- rg ---\n%s\n--- go ---\n%s", rgRes.Output, goRes.Output)
		}
	})

	t.Run("confined_nested_and_explicit_ignored_targets_preserved", func(t *testing.T) {
		t.Parallel()
		const token = "TOKEN_CONFINED_GITIGNORE"

		wsRoot := t.TempDir()
		writeTestFile(t, wsRoot, ".gitignore", "*.log\n")
		writeTestFile(t, wsRoot, "a/.gitignore", "ignored_sub/\nfoo/**\n")
		writeTestFile(t, wsRoot, "a/ignored_sub/.gitignore", "local_drop.go\n")
		writeTestFile(t, wsRoot, "a/ignored_sub/top.go", token+" top\n")
		writeTestFile(t, wsRoot, "a/ignored_sub/drop.log", token+" log\n")
		writeTestFile(t, wsRoot, "a/ignored_sub/local_drop.go", token+" local\n")
		writeTestFile(t, wsRoot, "a/ignored_sub/nested/deep.go", token+" deep\n")
		writeTestFile(t, wsRoot, "a/foo/f.go", token+" foo\n")
		writeTestFile(t, wsRoot, "a/keep.go", token+" keep\n")
		writeTestFile(t, wsRoot, "b/.gitignore", "b_only.go\n")
		writeTestFile(t, wsRoot, "b/b_only.go", token+" b_only\n")
		writeTestFile(t, wsRoot, "b/ok.go", token+" b_ok\n")
		writeTestFile(t, wsRoot, "c/b_only.go", token+" c_not_ignored\n")

		ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() { _ = ws.Close() })

		rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
		goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))
		ctx := context.Background()

		cases := []struct {
			name string
			path string
			want []string
		}{
			{
				name: "root_walk_honors_all_nested_gitignores",
				path: ".",
				want: []string{"a/keep.go", "b/ok.go", "c/b_only.go"},
			},
			{
				name: "explicit_ignored_dir_searches_inside_and_honors_inner_gitignore",
				path: "a/ignored_sub",
				want: []string{"a/ignored_sub/nested/deep.go", "a/ignored_sub/top.go"},
			},
			{
				name: "explicit_dir_with_starstar_rule_remains_empty",
				path: "a/foo",
				want: nil,
			},
			{
				name: "multipath_explicit_ignored_and_foo",
				path: "a/ignored_sub;a/foo",
				want: []string{"a/ignored_sub/nested/deep.go", "a/ignored_sub/top.go"},
			},
			{
				name: "multipath_sibling_isolation",
				path: "b;c",
				want: []string{"b/ok.go", "c/b_only.go"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := GrepRequest{Pattern: token, Path: tc.path, FilesOnly: true}
				rgRes, err := rgEng.Grep(ctx, req)
				if err != nil {
					t.Fatalf("rg Grep(%q): %v", tc.path, err)
				}
				if !rgRes.UsedRipgrep {
					t.Fatalf("expected UsedRipgrep=true for %q", tc.path)
				}
				goRes, err := goEng.Grep(ctx, req)
				if err != nil {
					t.Fatalf("go Grep(%q): %v", tc.path, err)
				}
				assertExactFileSet(t, "rg", extractFilesFromGroupedOutput(rgRes.Output), tc.want)
				assertExactFileSet(t, "go", extractFilesFromGroupedOutput(goRes.Output), tc.want)
				if rgRes.Output != goRes.Output {
					t.Errorf("rg vs go diverged for %q:\n--- rg ---\n%s\n--- go ---\n%s", tc.path, rgRes.Output, goRes.Output)
				}
			})
		}
	})
}

// Property: For all backslash-escaped glob metacharacters and delimiters
// (\,, \{, \}, \ , \!), positive include globs MUST match the literal filenames
// and negative exclude globs MUST exclude them identically across ripgrep
// (UsedRipgrep=true) and Pure Go RE2.
// Seam: Engine.Grep (WithForceGoGrep(false) vs WithForceGoGrep(true)).
// Independent oracle: exact expected file sets derived from literal filenames.
// Fault detected: parseExcludeGlobRule and matchSingleGlob unconditionally
// running strings.ReplaceAll(pattern, "\\", "/"), corrupting escaped characters
// into path separators and breaking both positive matches and rg == Pure Go parity.
func TestGrepEscapedGlobMetacharactersParity(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not available on PATH")
	}

	const token = "ORACLE_ESCAPED_GLOB_TOKEN"

	wsRoot := t.TempDir()
	allFiles := []string{
		"a b.go",
		"a,b.go",
		"a{b.go",
		"a}b.go",
		"app.go",
		"sub/!bang.go",
	}
	for _, rel := range allFiles {
		writeTestFile(t, wsRoot, rel, token+" "+rel+"\n")
	}

	ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })

	ctx := context.Background()

	without := func(drop string) []string {
		out := make([]string, 0, len(allFiles)-1)
		for _, f := range allFiles {
			if f != drop {
				out = append(out, f)
			}
		}
		return out
	}

	cases := []struct {
		label       string
		includeGlob string
		want        []string
	}{
		{label: "include_escaped_comma", includeGlob: `a\,b.go`, want: []string{"a,b.go"}},
		{label: "exclude_escaped_comma", includeGlob: `!a\,b.go`, want: without("a,b.go")},
		{label: "include_escaped_lbrace", includeGlob: `a\{b.go`, want: []string{"a{b.go"}},
		{label: "exclude_escaped_lbrace", includeGlob: `!a\{b.go`, want: without("a{b.go")},
		{label: "include_escaped_rbrace", includeGlob: `a\}b.go`, want: []string{"a}b.go"}},
		{label: "exclude_escaped_rbrace", includeGlob: `!a\}b.go`, want: without("a}b.go")},
		{label: "include_escaped_space", includeGlob: `a\ b.go`, want: []string{"a b.go"}},
		{label: "exclude_escaped_space", includeGlob: `!a\ b.go`, want: without("a b.go")},
		{label: "include_escaped_leading_bang", includeGlob: `\!bang.go`, want: []string{"sub/!bang.go"}},
		{label: "exclude_escaped_leading_bang", includeGlob: `!\!bang.go`, want: without("sub/!bang.go")},
		{label: "include_anchored_escaped_bang", includeGlob: `sub/\!bang.go`, want: []string{"sub/!bang.go"}},
		{label: "exclude_anchored_escaped_bang", includeGlob: `!sub/\!bang.go`, want: without("sub/!bang.go")},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
			goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))
			req := GrepRequest{
				Pattern:     token,
				IncludeGlob: tc.includeGlob,
				FilesOnly:   true,
			}
			rgRes, err := rgEng.Grep(ctx, req)
			if err != nil {
				t.Fatalf("rg Grep(%q): %v", tc.includeGlob, err)
			}
			if !rgRes.UsedRipgrep {
				t.Fatalf("expected UsedRipgrep=true for %q", tc.includeGlob)
			}
			goRes, err := goEng.Grep(ctx, req)
			if err != nil {
				t.Fatalf("go Grep(%q): %v", tc.includeGlob, err)
			}
			assertExactFileSet(t, "rg", extractFilesFromGroupedOutput(rgRes.Output), tc.want)
			assertExactFileSet(t, "pure_go_re2", extractFilesFromGroupedOutput(goRes.Output), tc.want)
			if rgRes.Output != goRes.Output {
				t.Errorf("rg vs pure Go diverged for %q:\n--- rg ---\n%s\n--- go ---\n%s",
					tc.includeGlob, rgRes.Output, goRes.Output)
			}
		})
	}
}

// Property: For all nested brace alternation exclude globs (depth >= 2),
// Engine.Grep MUST flatten/expand them for rg --glob so ripgrep executes with
// UsedRipgrep=true (zero exit-code-2 silent fallback) and achieves 100% parity
// with Pure Go RE2.
// Seam: Engine.Grep (WithForceGoGrep(false) vs WithForceGoGrep(true)).
// Independent oracle: expected file sets derived from brace expansion semantics
// and workspace layout.
// Fault detected: Passing nested brace exclude globs like !*.{go,{txt,md}}
// verbatim to rg --glob causes rg exit 2 ("nested alternate groups are not
// allowed") and silent fallback (UsedRipgrep=false).
func TestGrepNestedBraceExcludeGlobsParity(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not available on PATH")
	}

	const token = "ORACLE_NESTED_BRACE_EXCLUDE"

	wsRoot := t.TempDir()
	files := []string{
		"app.go",
		"data.json",
		"notes.md",
		"readme.txt",
		"pkg/ok.go",
		"pkg/notes.md",
		"vendor/lib.go",
		"other/misc.txt",
		"other/keep.json",
	}
	for _, rel := range files {
		writeTestFile(t, wsRoot, rel, token+" "+rel+"\n")
	}

	ws, err := workspace.NewManager([]string{wsRoot}, wsRoot)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })

	ctx := context.Background()

	cases := []struct {
		label       string
		includeGlob string
		want        []string
	}{
		{
			label:       "nested_brace_exclude_ext",
			includeGlob: "!*.{go,{txt,md}}",
			want:        []string{"data.json", "other/keep.json"},
		},
		{
			label:       "nested_brace_include_and_nested_brace_exclude_dirs",
			includeGlob: "*.{go,{txt,md}},!{vendor,{pkg,other}}/",
			want:        []string{"app.go", "notes.md", "readme.txt"},
		},
		{
			label:       "root_anchored_double_nested_exclude",
			includeGlob: "!/{app,{notes,readme}}.{go,{md,txt}}",
			want:        []string{"data.json", "other/keep.json", "other/misc.txt", "pkg/notes.md", "pkg/ok.go", "vendor/lib.go"},
		},
		{
			label:       "triple_nested_exclude_dirs",
			includeGlob: "!{vendor,{pkg,{other}}}/",
			want:        []string{"app.go", "data.json", "notes.md", "readme.txt"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			rgEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(false))
			goEng := NewEngine(ws, hashline.NewEditStore(), nil, nil, WithForceGoGrep(true))
			req := GrepRequest{
				Pattern:     token,
				IncludeGlob: tc.includeGlob,
				FilesOnly:   true,
			}
			rgRes, err := rgEng.Grep(ctx, req)
			if err != nil {
				t.Fatalf("rg Grep(%q): %v", tc.includeGlob, err)
			}
			if !rgRes.UsedRipgrep {
				t.Fatalf("expected UsedRipgrep=true for %q (no silent fallback on nested brace exclude)", tc.includeGlob)
			}
			goRes, err := goEng.Grep(ctx, req)
			if err != nil {
				t.Fatalf("go Grep(%q): %v", tc.includeGlob, err)
			}
			assertExactFileSet(t, "rg", extractFilesFromGroupedOutput(rgRes.Output), tc.want)
			assertExactFileSet(t, "pure_go_re2", extractFilesFromGroupedOutput(goRes.Output), tc.want)
			if rgRes.Output != goRes.Output {
				t.Errorf("rg vs pure Go diverged for %q:\n--- rg ---\n%s\n--- go ---\n%s",
					tc.includeGlob, rgRes.Output, goRes.Output)
			}
		})
	}
}
