package search

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/budget"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/workspace"
)

func setupTestEngine(t *testing.T, opts ...Option) (string, *Engine, *hashline.EditStore, *artifact.Store) {
	t.Helper()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	ws, err := workspace.NewManager([]string{root}, root)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })

	edits := hashline.NewEditStore()
	artStore := artifact.NewStore(root)
	guard := loopguard.NewGuard()
	eng := NewEngine(ws, edits, artStore, guard, opts...)
	return root, eng, edits, artStore
}

func writeTestFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", rel, err)
	}
	return full
}

func TestReadFilePaddingAndRawMode(t *testing.T) {
	t.Parallel()
	root, eng, _, _ := setupTestEngine(t)

	var lines []string
	for i := 1; i <= 20; i++ {
		lines = append(lines, fmt.Sprintf("line-%02d", i))
	}
	writeTestFile(t, root, "sample.txt", strings.Join(lines, "\n")+"\n")

	ctx := context.Background()

	// Non-raw single range: +1 leading, +3 trailing padding -> lines 9..15 for :10-12.
	res, err := eng.ReadFile(ctx, ReadRequest{Path: "sample.txt:10-12"})
	if err != nil {
		t.Fatalf("ReadFile single range: %v", err)
	}
	for _, wantLine := range []string{"9:line-09", "10:line-10", "12:line-12", "15:line-15"} {
		if !strings.Contains(res.Output, wantLine) {
			t.Errorf("expected padded line %q in output:\n%s", wantLine, res.Output)
		}
	}
	if strings.Contains(res.Output, "8:line-08") || strings.Contains(res.Output, "16:line-16") {
		t.Errorf("padding exceeded +1/-3 window:\n%s", res.Output)
	}

	// Raw single range: ZERO padding (exact lines 10..12 only).
	rawRes, err := eng.ReadFile(ctx, ReadRequest{Path: "sample.txt:raw:10-12"})
	if err != nil {
		t.Fatalf("ReadFile raw range: %v", err)
	}
	if strings.Contains(rawRes.Output, "9:line-09") || strings.Contains(rawRes.Output, "13:line-13") {
		t.Errorf(":raw mode must NOT add padding:\n%s", rawRes.Output)
	}
	if !strings.Contains(rawRes.Output, "10:line-10") || !strings.Contains(rawRes.Output, "12:line-12") {
		t.Errorf(":raw mode missing requested lines:\n%s", rawRes.Output)
	}
}

func TestReadFileRetryWithoutLeadingContextWhenBudgetExhausted(t *testing.T) {
	t.Parallel()
	root, eng, _, _ := setupTestEngine(t)

	hugeLine1 := strings.Repeat("A", 400)
	content := strings.Join([]string{
		hugeLine1,
		"TARGET_LINE_TWO",
		"line3",
		"line4",
	}, "\n") + "\n"
	writeTestFile(t, root, "budget.txt", content)

	// MaxBytes is too small to fit line 1 + line 2, so leading context MUST be dropped
	// and requested line 2 MUST still appear in output.
	res, err := eng.ReadFile(context.Background(), ReadRequest{
		Path:     "budget.txt:2",
		MaxBytes: 180,
	})
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.Contains(res.Output, "2:TARGET_LINE_TWO") {
		t.Fatalf("expected retry without leading context to emit line 2, got:\n%s", res.Output)
	}
	if strings.Contains(res.Output, "1:AAAA") {
		t.Errorf("expected oversized leading context line 1 to be omitted on retry, got:\n%s", res.Output)
	}
}

func TestReadLargeUntaggedFileSelectors(t *testing.T) {
	root, eng, _, _ := setupTestEngine(t)
	handle, err := eng.workspace.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	const path = "lines.txt"
	const header = "[lines.txt]\n"
	read := func(t *testing.T, text, selector string, maxBytes int) ReadResult {
		t.Helper()
		full := writeTestFile(t, root, path, text)
		info, err := os.Stat(full)
		if err != nil {
			t.Fatal(err)
		}
		resolved, err := eng.workspace.ResolvePathFor("", path)
		if err != nil {
			t.Fatal(err)
		}
		sel, err := ParseSelector(path + selector)
		if err != nil {
			t.Fatal(err)
		}
		res, err := eng.readLargeUntaggedFile(fileRead{
			ctx:         t.Context(),
			rootHandle:  handle,
			resolved:    resolved,
			info:        info,
			sel:         sel,
			force:       true,
			deferCommit: true,
			maxBytes:    maxBytes,
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	t.Run("tail after truncation to empty", func(t *testing.T) {
		got := read(t, "", ":-2", DefaultReadMaxBytes)
		if got.TotalLines != 0 || got.Truncated || got.Output != strings.TrimSuffix(header, "\n") {
			t.Fatalf("empty tail must contain only the file header, got %+v", got)
		}
	})

	const text = "\ufeffone\r\ntwo\nthree\nfour\nfive\nsix\n끝"
	for _, tc := range []struct {
		name, selector, want string
		bodyBytes            int
		truncated            bool
	}{
		{name: "raw tail", selector: ":-2:raw", want: "6:six\n7:끝"},
		{name: "tail context", selector: ":-2", want: "5:five\n6:six\n7:끝"},
		{name: "disjoint", selector: ":5,1-2", want: "1:one\n2:two\n...\n5:five"},
		{name: "merged tail", selector: ":raw:-2,4-6,1", want: "1:one\n...\n4:four\n5:five\n6:six\n7:끝"},
		{name: "open overlap", selector: ":4-,1,6", want: "1:one\n...\n4:four\n5:five\n6:six\n7:끝"},
		{name: "partial past EOF", selector: ":2,9-", want: "2:two"},
		{name: "separator budget", selector: ":1,4", bodyBytes: len("1:one\n.."), want: "1:one", truncated: true},
		{name: "partial rune", selector: ":raw:-1", bodyBytes: len("7:") + 2, want: "7:", truncated: true},
		{name: "drop tail context", selector: ":-1", bodyBytes: len("7:끝"), want: "7:끝"},
		{name: "drop single context", selector: ":7", bodyBytes: len("7:끝"), want: "7:끝"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			maxBytes := DefaultReadMaxBytes
			if tc.bodyBytes > 0 {
				maxBytes = len(header) + tc.bodyBytes
			}
			want := header + tc.want
			if tc.truncated {
				want += "\n" + readBudgetTruncatedMarker
			}
			for _, ending := range []string{"", "\r\n"} {
				got := read(t, text+ending, tc.selector, maxBytes)
				if got.Output != want || got.Truncated != tc.truncated {
					t.Errorf("%s with ending %q: got %q, truncated=%v; want %q, truncated=%v", tc.selector, ending, got.Output, got.Truncated, want, tc.truncated)
				}
			}
		})
	}

	t.Run("past EOF agrees with tagged reads", func(t *testing.T) {
		for _, selector := range []string{":8", ":raw:8", ":8,10"} {
			got := read(t, text, selector, DefaultReadMaxBytes)
			tagged, err := eng.ReadFile(t.Context(), ReadRequest{Path: path + selector, Force: true})
			if err != nil {
				t.Fatal(err)
			}
			_, body, _ := strings.Cut(tagged.Output, "\n")
			if got.Output != header+body || got.TotalLines != 7 || got.Truncated {
				t.Errorf("%s: got %q (%d lines), want same notice as %q", selector, got.Output, got.TotalLines, tagged.Output)
			}
		}
	})

	t.Run("only CRLF terminates a line with CR", func(t *testing.T) {
		got := read(t, "first\r\r\nlast\r", ":raw:1-2", DefaultReadMaxBytes)
		if got.Output != header+"1:first\r\n2:last\r" || got.TotalLines != 2 {
			t.Errorf("lost standalone CR: %q (%d lines)", got.Output, got.TotalLines)
		}
	})

	t.Run("long physical line counts once", func(t *testing.T) {
		long := strings.Repeat("가", 24000)
		got := read(t, "first\n"+long+"\r\nlast", ":raw:-2", DefaultReadMaxBytes)
		capped, _ := budget.TruncateLine(long, budget.DefaultMaxLineBytes)
		if got.Output != header+"2:"+capped+"\n3:last" || got.TotalLines != 3 || got.Truncated {
			t.Errorf("unexpected long-line tail: %q (%d lines, truncated=%v)", got.Output, got.TotalLines, got.Truncated)
		}
	})
}

func checkFoldedGo(t *testing.T, root string, eng *Engine, edits *hashline.EditStore) {
	t.Helper()
	ctx := context.Background()

	// 1. Build a 130-line Go file with 4 functions of ~25 lines each.
	var goBuf strings.Builder
	goBuf.WriteString("package sample\n\n")
	for fn := 1; fn <= 4; fn++ {
		fmt.Fprintf(&goBuf, "func handler%d(x int) int {\n", fn)
		for j := 1; j <= 28; j++ {
			fmt.Fprintf(&goBuf, "\tx += %d\n", j)
		}
		goBuf.WriteString("\treturn x\n}\n\n")
	}
	goAbs := writeTestFile(t, root, "big.go", goBuf.String())

	goRes, err := eng.ReadFile(ctx, ReadRequest{Path: "big.go"})
	if err != nil {
		t.Fatalf("ReadFile big.go: %v", err)
	}
	if !goRes.Folded {
		t.Fatalf("expected 100+ line Go file to be folded on bare read")
	}
	if !strings.Contains(goRes.Output, "\u2026 }") {
		t.Errorf("expected merged brace-pair fold format 'start-end:head … tail', got:\n%s", goRes.Output)
	}
	if strings.Contains(goRes.Output, "\u2014") {
		t.Errorf("output must not contain em-dash")
	}

	// Verify interior lines of the last folded function remain UNSEEN in EditStore,
	// while its boundary lines ARE seen.
	snap, ok := edits.ByHash(goAbs, goRes.Tag)
	if !ok {
		t.Fatalf("expected snapshot in EditStore for %s#%s", goAbs, goRes.Tag)
	}
	if snap.SeenLines == nil {
		t.Fatalf("expected restricted SeenLines on folded read, got nil (unrestricted)")
	}
	// Function 4 starts around line 99 and ends around line 129; line 110 is strictly interior.
	interiorLine := 110
	if _, isSeen := snap.SeenLines[interiorLine]; isSeen {
		t.Errorf("elided interior line %d must remain UNSEEN in EditStore", interiorLine)
	}
	// Attempt to edit elided interior line via hashline.EditStore.Apply -> must fail with ErrUnseenLines.
	patch := fmt.Sprintf("[%s#%s]\nPUT %d:\n+\tx += 999\n", "big.go", goRes.Tag, interiorLine)
	_, applyErr := edits.Apply(ctx, patch, &hashline.OSFileIO{BaseDir: root})
	if !errors.Is(applyErr, hashline.ErrUnseenLines) {
		t.Errorf("editing elided interior line %d error = %v, want ErrUnseenLines", interiorLine, applyErr)
	}
}

func checkFoldedJS(t *testing.T, root string, eng *Engine, edits *hashline.EditStore) {
	t.Helper()
	ctx := context.Background()

	// 2. Build a 120-line JavaScript file and verify folding + unseen interior lines.
	var jsBuf strings.Builder
	for fn := 1; fn <= 4; fn++ {
		fmt.Fprintf(&jsBuf, "function compute%d(v) {\n", fn)
		for j := 1; j <= 27; j++ {
			fmt.Fprintf(&jsBuf, "  v += %d;\n", j)
		}
		jsBuf.WriteString("  return v;\n}\n\n")
	}
	jsAbs := writeTestFile(t, root, "app.js", jsBuf.String())
	jsRes, err := eng.ReadFile(ctx, ReadRequest{Path: "app.js"})
	if err != nil {
		t.Fatalf("ReadFile app.js: %v", err)
	}
	if !jsRes.Folded {
		t.Fatalf("expected 100+ line JS file to be folded on bare read")
	}
	jsSnap, ok := edits.ByHash(jsAbs, jsRes.Tag)
	if !ok || jsSnap.SeenLines == nil {
		t.Fatalf("expected restricted EditStore snapshot for folded JS file")
	}
	if _, isSeen := jsSnap.SeenLines[105]; isSeen {
		t.Errorf("expected interior JS line 105 to remain unseen")
	}
}

func checkFoldedPython(t *testing.T, root string, eng *Engine, edits *hashline.EditStore) {
	t.Helper()
	ctx := context.Background()

	// 3. Build a 120-line Python file and verify non-brace folding emits ellipsis and keeps interior unseen.
	var pyBuf strings.Builder
	for fn := 1; fn <= 4; fn++ {
		fmt.Fprintf(&pyBuf, "def compute_%d(v):\n", fn)
		for j := 1; j <= 28; j++ {
			fmt.Fprintf(&pyBuf, "    v += %d\n", j)
		}
		pyBuf.WriteString("    return v\n\n")
	}
	pyAbs := writeTestFile(t, root, "script.py", pyBuf.String())
	pyRes, err := eng.ReadFile(ctx, ReadRequest{Path: "script.py"})
	if err != nil {
		t.Fatalf("ReadFile script.py: %v", err)
	}
	if !pyRes.Folded {
		t.Fatalf("expected 100+ line Python file to be folded on bare read")
	}
	if !strings.Contains(pyRes.Output, "\n\u2026\n") && !strings.HasSuffix(pyRes.Output, "\n\u2026") {
		t.Errorf("expected Python non-brace fold to emit ellipsis line, got:\n%s", pyRes.Output)
	}
	pySnap, ok := edits.ByHash(pyAbs, pyRes.Tag)
	if !ok || pySnap.SeenLines == nil {
		t.Fatalf("expected restricted EditStore snapshot for folded Python file")
	}
	if _, isSeen := pySnap.SeenLines[105]; isSeen {
		t.Errorf("expected interior Python line 105 to remain unseen")
	}
}

func checkProseNotFolded(t *testing.T, root string, eng *Engine) {
	t.Helper()
	ctx := context.Background()

	// 4. Prose files (.md and .txt) with 120+ lines MUST NOT be folded.
	var mdBuf strings.Builder
	for i := 1; i <= 120; i++ {
		fmt.Fprintf(&mdBuf, "Paragraph line %d with prose content.\n", i)
	}
	writeTestFile(t, root, "README.md", mdBuf.String())
	writeTestFile(t, root, "notes.txt", mdBuf.String())

	mdRes, err := eng.ReadFile(ctx, ReadRequest{Path: "README.md"})
	if err != nil {
		t.Fatalf("ReadFile README.md: %v", err)
	}
	if mdRes.Folded {
		t.Errorf("markdown prose file must NOT be folded")
	}
	txtRes, err := eng.ReadFile(ctx, ReadRequest{Path: "notes.txt"})
	if err != nil {
		t.Fatalf("ReadFile notes.txt: %v", err)
	}
	if txtRes.Folded {
		t.Errorf("txt prose file must NOT be folded")
	}
}

func TestUnterminatedBlockKeepsCommentLinesVisible(t *testing.T) {
	t.Parallel()
	root, eng, edits, _ := setupTestEngine(t)

	for _, name := range []string{"partial.js", "partial.ts"} {
		path := writeTestFile(t, root, name, strings.Repeat("let n = 1;\n", 93)+"/*\n"+strings.Repeat("// still in the block\n", 6))
		res, err := eng.ReadFile(t.Context(), ReadRequest{Path: name})
		if err != nil {
			t.Fatalf("%s: ReadFile: %v", name, err)
		}
		if res.Folded {
			t.Fatalf("%s: expected unterminated block file NOT to be folded, got Folded=true:\n%s", name, res.Output)
		}
		if !strings.Contains(res.Output, "100:// still in the block") {
			t.Fatalf("%s: expected visible line 100 (\"100:// still in the block\") in unfolded output:\n%s", name, res.Output)
		}
		snap, ok := edits.ByHash(path, res.Tag)
		if !ok {
			t.Fatalf("%s: expected snapshot in EditStore for %s#%s", name, path, res.Tag)
		}
		for ln := 95; ln <= 100; ln++ {
			if _, seen := snap.SeenLines[ln]; snap.SeenLines != nil && !seen {
				t.Errorf("%s: visible line %d was not marked seen", name, ln)
			}
		}
	}
}

func TestReadFileFoldingGoJSAndPythonAndNoProseFold(t *testing.T) {
	t.Parallel()
	root, eng, edits, _ := setupTestEngine(t)

	checkFoldedGo(t, root, eng, edits)

	checkFoldedJS(t, root, eng, edits)

	checkFoldedPython(t, root, eng, edits)

	checkProseNotFolded(t, root, eng)
}

func TestReadFileUniqueSuffixRecovery(t *testing.T) {
	t.Parallel()
	root, eng, _, _ := setupTestEngine(t)
	ctx := context.Background()

	writeTestFile(t, root, ".gitignore", "ignored_dir/\n")
	writeTestFile(t, root, "pkg/alpha/unique_target.go", "package alpha\n")
	writeTestFile(t, root, "ignored_dir/unique_target.go", "package ignored\n")
	writeTestFile(t, root, "pkg/one/dup.go", "package one\n")
	writeTestFile(t, root, "pkg/two/dup.go", "package two\n")

	// Exact 1 non-ignored match -> auto-recover with notice.
	res, err := eng.ReadFile(ctx, ReadRequest{Path: "unique_target.go"})
	if err != nil {
		t.Fatalf("expected unique suffix recovery to succeed, got: %v", err)
	}
	if res.RecoveredFrom != "unique_target.go" || res.RelPath != "pkg/alpha/unique_target.go" {
		t.Errorf("Recovered = (%q -> %q), want (unique_target.go -> pkg/alpha/unique_target.go)", res.RecoveredFrom, res.RelPath)
	}
	if !strings.Contains(res.Output, "[Recovered unique suffix match: pkg/alpha/unique_target.go]") {
		t.Errorf("missing recovery notice in output:\n%s", res.Output)
	}

	// Ambiguous (>1 matches) -> fail cleanly listing candidates.
	_, err = eng.ReadFile(ctx, ReadRequest{Path: "dup.go"})
	if err == nil {
		t.Fatalf("expected ambiguous suffix recovery to fail")
	}
	if !strings.Contains(err.Error(), "pkg/one/dup.go") || !strings.Contains(err.Error(), "pkg/two/dup.go") {
		t.Errorf("expected candidate list in ambiguous error, got: %v", err)
	}

	// Zero matches -> fail cleanly with os.ErrNotExist.
	_, err = eng.ReadFile(ctx, ReadRequest{Path: "nonexistent_xyz.go"})
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected os.ErrNotExist for missing file, got: %v", err)
	}
}

func checkBinaryDirRejected(t *testing.T, eng *Engine) {
	t.Helper()
	ctx := context.Background()

	// Binary NUL rejection.
	if _, err := eng.ReadFile(ctx, ReadRequest{Path: "bin.dat"}); !errors.Is(err, ErrBinaryFile) {
		t.Errorf("binary read error = %v, want ErrBinaryFile", err)
	}

	// Directory rejection.
	if _, err := eng.ReadFile(ctx, ReadRequest{Path: "."}); !errors.Is(err, ErrIsDirectory) {
		t.Errorf("directory read error = %v, want ErrIsDirectory", err)
	}
}

func primeReadCache(t *testing.T, eng *Engine) ReadResult {
	t.Helper()
	ctx := context.Background()

	// First read misses cache.
	r1, err := eng.ReadFile(ctx, ReadRequest{Path: "hello.go"})
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if r1.FromCache {
		t.Errorf("first read must not be FromCache")
	}

	// Identical second read hits cache and returns concise stub with ZERO em-dashes.
	r2, err := eng.ReadFile(ctx, ReadRequest{Path: "hello.go"})
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	if !r2.FromCache {
		t.Fatalf("second identical read should hit duplicate-read cache")
	}
	if strings.Contains(r2.Output, "\u2014") {
		t.Errorf("duplicate-read notice must contain zero em-dashes: %q", r2.Output)
	}
	if strings.Contains(r2.Output, "func main()") {
		t.Errorf("cache hit must not re-emit file bytes: %q", r2.Output)
	}
	if !strings.Contains(r2.Output, "force=true") {
		t.Errorf("cache hit stub should mention force=true: %q", r2.Output)
	}
	return r1
}

func checkForcedRead(t *testing.T, eng *Engine) {
	t.Helper()
	ctx := context.Background()

	// Force=true bypasses cache and re-emits file bytes.
	r3, err := eng.ReadFile(ctx, ReadRequest{Path: "hello.go", Force: true})
	if err != nil {
		t.Fatalf("forced read: %v", err)
	}
	if r3.FromCache || !strings.Contains(r3.Output, "2:func main() {}") {
		t.Errorf("forced read should bypass cache and re-emit bytes, got FromCache=%v out=%q", r3.FromCache, r3.Output)
	}
}

func checkModifiedRead(t *testing.T, root string, eng *Engine, firstTag string) {
	t.Helper()
	ctx := context.Background()

	// Modifying file content on disk must miss duplicate-read cache and return new tag.
	writeTestFile(t, root, "hello.go", "package main\nfunc main() { println(\"updated\") }\n")
	r4, err := eng.ReadFile(ctx, ReadRequest{Path: "hello.go"})
	if err != nil {
		t.Fatalf("post-modify read: %v", err)
	}
	if r4.FromCache {
		t.Errorf("modified file must miss duplicate-read cache")
	}
	if r4.Tag == firstTag {
		t.Errorf("expected updated tag after file change, still got %q", r4.Tag)
	}
	if !strings.Contains(r4.Output, "updated") {
		t.Errorf("expected updated content in output:\n%s", r4.Output)
	}
}

func checkArtifactRange(t *testing.T, eng *Engine, artStore *artifact.Store) {
	t.Helper()
	ctx := context.Background()

	// Artifact URI read with range selector.
	ref, err := artStore.Spill("sess1", []byte("alpha\nbeta\ngamma\ndelta\nepsilon\n"))
	if err != nil {
		t.Fatalf("Spill: %v", err)
	}
	artRes, err := eng.ReadFile(ctx, ReadRequest{Path: fmt.Sprintf("%s:raw:2-4", ref.URI)})
	if err != nil {
		t.Fatalf("ReadFile artifact: %v", err)
	}
	if !strings.Contains(artRes.Output, "2:beta") || !strings.Contains(artRes.Output, "4:delta") {
		t.Errorf("artifact read missing expected lines:\n%s", artRes.Output)
	}
	if strings.Contains(artRes.Output, "1:alpha") || strings.Contains(artRes.Output, "5:epsilon") {
		t.Errorf("artifact :raw read included out-of-range lines:\n%s", artRes.Output)
	}
}

func TestReadFileDuplicateCacheAndBinaryAndArtifact(t *testing.T) {
	t.Parallel()
	root, eng, _, artStore := setupTestEngine(t)

	writeTestFile(t, root, "hello.go", "package main\nfunc main() {}\n")
	writeTestFile(t, root, "bin.dat", "ELF\x00\x01\x02binary")

	checkBinaryDirRejected(t, eng)

	r1 := primeReadCache(t, eng)

	checkForcedRead(t, eng)

	checkModifiedRead(t, root, eng, r1.Tag)

	checkArtifactRange(t, eng, artStore)
}

// Property: For any positive MaxBytes <= headerBytes + 1 across raw, bare, single-range,
// multi-range, folded, and artifact reads, ReadFile MUST mark Truncated=true, omit body
// lines instead of dumping the full file, emit the truncation marker, and keep file lines
// unseen in EditStore.
// Seam: Engine.ReadFile.
// Fault: budgetBytes := maxBytes - headerBytes - 1 becoming <= 0 disables budget checks
// and emits the entire file with Truncated=false.
func TestReadFileTightByteBudgetNeverDumpsWholeFile(t *testing.T) {
	root, eng, edits, artStore := setupTestEngine(t)
	ctx := context.Background()

	// Create a >600-byte plain file.
	var plain strings.Builder
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&plain, "plain-line-%02d-%s\n", i, strings.Repeat("Z", 20))
	}
	plainAbs := writeTestFile(t, root, "file.txt", plain.String())

	// Create a 130-line Go file that triggers folding on bare read.
	var goBuf strings.Builder
	goBuf.WriteString("package tight\n\n")
	for fn := 1; fn <= 4; fn++ {
		fmt.Fprintf(&goBuf, "func fn%d(x int) int {\n", fn)
		for j := 1; j <= 28; j++ {
			fmt.Fprintf(&goBuf, "\tx += %d\n", j)
		}
		goBuf.WriteString("\treturn x\n}\n\n")
	}
	writeTestFile(t, root, "folded.go", goBuf.String())

	artRef, err := artStore.Spill("tight-sess", []byte(plain.String()))
	if err != nil {
		t.Fatalf("Spill: %v", err)
	}

	// Exact header length for "[file.txt#XXXX]" is 15 bytes; headerBytes+1 == 16.
	// Test both negative budget (MaxBytes=10) and zero budget (MaxBytes=16).
	cases := []struct {
		name     string
		path     string
		maxBytes int
		forbid   string
	}{
		{name: "raw_bare_negative_budget", path: "file.txt:raw", maxBytes: 10, forbid: "1:plain-line-01"},
		{name: "raw_bare_zero_budget", path: "file.txt:raw", maxBytes: 16, forbid: "1:plain-line-01"},
		{name: "nonraw_bare_negative_budget", path: "file.txt", maxBytes: 10, forbid: "1:plain-line-01"},
		{name: "single_range_negative_budget", path: "file.txt:2-5", maxBytes: 10, forbid: "2:plain-line-02"},
		{name: "multi_range_negative_budget", path: "file.txt:1,3", maxBytes: 10, forbid: "1:plain-line-01"},
		{name: "folded_go_negative_budget", path: "folded.go", maxBytes: 10, forbid: "package tight"},
		{name: "artifact_raw_negative_budget", path: artRef.URI + ":raw", maxBytes: 10, forbid: "1:plain-line-01"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := eng.ReadFile(ctx, ReadRequest{
				Path:     tc.path,
				Force:    true,
				MaxBytes: tc.maxBytes,
			})
			if err != nil {
				t.Fatalf("ReadFile(%s, MaxBytes=%d): %v", tc.path, tc.maxBytes, err)
			}
			if !res.Truncated {
				t.Errorf("expected Truncated=true for %s with MaxBytes=%d, got false (len=%d):\n%s",
					tc.path, tc.maxBytes, len(res.Output), res.Output)
			}
			if strings.Contains(res.Output, tc.forbid) {
				t.Errorf("tight budget leaked body text %q for %s:\n%s", tc.forbid, tc.path, res.Output)
			}
			if !strings.Contains(res.Output, "[...output truncated by byte budget") {
				t.Errorf("missing truncation marker for %s:\n%s", tc.path, res.Output)
			}
		})
	}

	// Verify EditStore did NOT mark lines seen on the tight-budget read of file.txt.
	rawRes, err := eng.ReadFile(ctx, ReadRequest{Path: "file.txt:raw", Force: true, MaxBytes: 10})
	if err != nil {
		t.Fatalf("ReadFile file.txt:raw: %v", err)
	}
	snap, ok := edits.ByHash(plainAbs, rawRes.Tag)
	if !ok {
		t.Fatalf("expected snapshot in EditStore for %s#%s", plainAbs, rawRes.Tag)
	}
	if snap.SeenLines == nil {
		t.Fatalf("expected restricted SeenLines after tight-budget truncation, got nil (unrestricted)")
	}
	if _, seen1 := snap.SeenLines[1]; seen1 {
		t.Errorf("line 1 must remain unseen after tight-budget truncation")
	}
}

func TestReadFileRawModeEnforcesLayer1ColumnCap(t *testing.T) {
	t.Parallel()
	root, eng, _, _ := setupTestEngine(t)

	// 560 Hangul runes = 1680 bytes on a single line (> 768B Layer-1 column cap).
	longHangul := strings.Repeat("가", 560)
	writeTestFile(t, root, "long_hangul.txt", longHangul+"\n")

	res, err := eng.ReadFile(context.Background(), ReadRequest{Path: "long_hangul.txt:raw"})
	if err != nil {
		t.Fatalf("ReadFile long_hangul.txt:raw: %v", err)
	}
	if !utf8.ValidString(res.Output) {
		t.Fatalf("output is not valid UTF-8")
	}
	if strings.ContainsRune(res.Output, utf8.RuneError) {
		t.Fatalf("output contains UTF-8 replacement rune")
	}
	if len(res.Output) >= len(longHangul) {
		t.Fatalf("expected :raw mode to enforce 768B column cap (got len=%d >= raw len=%d)", len(res.Output), len(longHangul))
	}
	lines := strings.Split(res.Output, "\n")
	if len(lines) < 2 {
		t.Fatalf("expected header + line 1, got: %q", res.Output)
	}
	bodyLine := strings.TrimPrefix(lines[1], "1:")
	if len(bodyLine) > budget.DefaultMaxLineBytes {
		t.Fatalf("line body exceeds DefaultMaxLineBytes (%d > %d)", len(bodyLine), budget.DefaultMaxLineBytes)
	}
}
