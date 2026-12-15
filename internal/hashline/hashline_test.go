package hashline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type memFile struct {
	data []byte
	perm os.FileMode
}

// memFileIO is an in-memory FileIO with optional write-error injection for tests.
type memFileIO struct {
	mu          sync.Mutex
	files       map[string]memFile
	failWriteOn map[string]error
}

func newMemFileIO(initial map[string]string) *memFileIO {
	m := &memFileIO{
		files:       make(map[string]memFile, len(initial)),
		failWriteOn: make(map[string]error),
	}
	for k, v := range initial {
		m.files[filepath.Clean("/"+k)] = memFile{data: []byte(v), perm: 0o644}
	}
	return m
}

func (m *memFileIO) ResolveCanonical(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("empty path")
	}
	if strings.HasPrefix(path, "/") {
		return filepath.Clean(path), nil
	}
	return filepath.Clean("/" + path), nil
}

func (m *memFileIO) ReadFile(canonical string) ([]byte, os.FileMode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	file, ok := m.files[canonical]
	if !ok {
		return nil, 0, os.ErrNotExist
	}
	return slices.Clone(file.data), file.perm, nil
}

func (m *memFileIO) WriteFileAtomic(canonical string, data []byte, perm *os.FileMode) (os.FileMode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err, ok := m.failWriteOn[canonical]; ok {
		return 0, err
	}
	file, ok := m.files[canonical]
	if perm != nil {
		file.perm = perm.Perm()
	} else if !ok {
		file.perm = 0o644
	}
	file.data = slices.Clone(data)
	m.files[canonical] = file
	return file.perm, nil
}

func (m *memFileIO) RemoveFile(canonical string) (os.FileMode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	file, ok := m.files[canonical]
	if !ok {
		return 0, os.ErrNotExist
	}
	delete(m.files, canonical)
	return file.perm, nil
}

func (m *memFileIO) RenameFile(oldCanonical, newCanonical string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.files[oldCanonical]
	if !ok {
		return os.ErrNotExist
	}
	delete(m.files, oldCanonical)
	m.files[newCanonical] = data
	return nil
}

func (m *memFileIO) get(rel string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[filepath.Clean("/"+rel)]
	return string(b.data), ok
}

func (m *memFileIO) set(rel, content string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	path := filepath.Clean("/" + rel)
	file, ok := m.files[path]
	if !ok {
		file.perm = 0o644
	}
	file.data = []byte(content)
	m.files[path] = file
}

func TestFileHashGoldenVectorsAndNormalization(t *testing.T) {
	t.Parallel()

	// Property: FileHash matches exact golden vectors and is invariant under
	// UTF-8 BOM, CRLF vs LF, and trailing space/tab/CR whitespace per line.
	tests := []struct {
		name string
		text string
		want string
	}{
		{name: "golden_mixed_whitespace", text: "a \n b\t\r\nc", want: "80BA"},
		{name: "golden_hello_nl", text: "hello\n", want: "5BF9"},
		{name: "golden_empty", text: "", want: "5D05"},
		{name: "bom_stripped", text: "\xef\xbb\xbfhello\n", want: "5BF9"},
		{name: "crlf_normalized", text: "hello\r\n", want: "5BF9"},
		{name: "trailing_spaces_and_tabs_stripped", text: "hello   \t\r\n", want: "5BF9"},
		{name: "bom_only_equals_empty", text: "\xef\xbb\xbf", want: "5D05"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := FileHash(tc.text)
			if got != tc.want {
				t.Fatalf("FileHash(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

func TestPayloadHashXXH64Vectors(t *testing.T) {
	t.Parallel()

	// Independent oracle: official xxHash64 reference digests with seed=0.
	if got := PayloadHash(""); got != 0xEF46DB3751D8E999 {
		t.Fatalf("PayloadHash(\"\") = %#x, want 0xef46db3751d8e999", got)
	}
	if got := PayloadHash("hello"); got != 0x26C7827D889F6DA3 {
		t.Fatalf("PayloadHash(\"hello\") = %#x, want 0x26c7827d889f6da3", got)
	}
	// Multi-stripe input (>= 32 bytes) verifying 4-accumulator loop and merge rounds.
	longInput := strings.Repeat("0123456789abcdef", 4)
	if PayloadHash(longInput) == 0 || PayloadHash(longInput) == PayloadHash(longInput+"x") {
		t.Fatalf("PayloadHash failed basic sensitivity on >=32B input")
	}
}

func TestFileHashWithCutoff(t *testing.T) {
	t.Parallel()

	// <= 4 MiB: tag + canSnapshot=true
	small := []byte("hello\n")
	tag, canSnap := FileHashWithCutoff(small)
	if tag != "5BF9" || !canSnap {
		t.Fatalf("small file cutoff: got (%q, %v), want (\"5BF9\", true)", tag, canSnap)
	}

	// > 4 MiB and <= 64 MiB: tag-only, canSnapshot=false
	medium := make([]byte, MaxSnapshotFileBytes+1)
	for i := range medium {
		medium[i] = 'a'
	}
	tag, canSnap = FileHashWithCutoff(medium)
	if len(tag) != 4 || canSnap {
		t.Fatalf("medium file cutoff (>4MiB): got (%q, %v), want (4-hex, false)", tag, canSnap)
	}

	// > 64 MiB: no tag at all
	huge := make([]byte, MaxTaggedFileBytes+1)
	tag, canSnap = FileHashWithCutoff(huge)
	if tag != "" || canSnap {
		t.Fatalf("huge file cutoff (>64MiB): got (%q, %v), want (\"\", false)", tag, canSnap)
	}

	// EditStore.RecordSnapshot respects 4 MiB tag-only cutoff (returns tag, does not retain snapshot).
	store := NewEditStore()
	gotTag := store.RecordSnapshot("/medium.txt", string(medium), []int{1})
	if len(gotTag) != 4 {
		t.Fatalf("RecordSnapshot(>4MiB) returned tag %q, want 4-hex", gotTag)
	}
	if _, ok := store.ByHash("/medium.txt", gotTag); ok {
		t.Fatalf("RecordSnapshot(>4MiB) unexpectedly retained snapshot text")
	}
}

func TestParsePatchEnvelopesHeadersAndOps(t *testing.T) {
	t.Parallel()

	// Balanced brackets and '#' inside path, lowercase hex uppercased, envelopes.
	input := strings.Join([]string{
		"*** Begin Patch",
		"[app/[slug]/page#1.tsx#5bf9]",
		"PUT 1.=2:",
		"+line one",
		"+",
		"+- bullet",
		"++ plus",
		"PUT 4-5:",
		"+lenient dash",
		"PUT 7..8:",
		"+lenient dotdot",
		"PUT 10\u202611:",
		"+lenient ellipsis",
		"PUT <1:",
		"+bof",
		"PUT >$:",
		"+eof",
		"CUT 12.=13 @saved:",
		"PUT >14 @saved",
		"PUT 15.=16 @saved",
		"MV \"app/[slug]/moved page.tsx\"",
		"*** End Patch",
		"TRAILING GARBAGE THAT MUST BE IGNORED",
	}, "\n")

	p, err := ParsePatch(input)
	if err != nil {
		t.Fatalf("ParsePatch failed: %v", err)
	}
	if p.Aborted {
		t.Fatalf("expected Aborted=false")
	}
	if len(p.Sections) != 1 {
		t.Fatalf("got %d sections, want 1", len(p.Sections))
	}
	checkEnvelopeOps(t, p)
	checkAbortParse(t)
}

func checkEnvelopeOps(t *testing.T, p *Patch) {
	t.Helper()

	sec := p.Sections[0]
	if sec.Path != "app/[slug]/page#1.tsx" || sec.Tag != "5BF9" {
		t.Fatalf("header parsed as (%q, %q), want (app/[slug]/page#1.tsx, 5BF9)", sec.Path, sec.Tag)
	}
	wantFirstLines := []string{"line one", "", "- bullet", "+ plus"}
	if !slices.Equal(sec.Ops[0].Lines, wantFirstLines) {
		t.Fatalf("op 0 lines = %#v, want %#v", sec.Ops[0].Lines, wantFirstLines)
	}
	// Trailing ':' on CUT must warn and be ignored.
	foundCutWarn := false
	for _, w := range p.Warnings {
		if strings.Contains(w, "CUT") {
			foundCutWarn = true
		}
	}
	if !foundCutWarn {
		t.Fatalf("expected warning for trailing ':' on CUT, got warnings: %v", p.Warnings)
	}
	lastOp := sec.Ops[len(sec.Ops)-1]
	if lastOp.Kind != OpMove || lastOp.MoveDest != "app/[slug]/moved page.tsx" {
		t.Fatalf("MV op = %+v, want quoted destination", lastOp)
	}
}

func checkAbortParse(t *testing.T) {
	t.Helper()

	// *** Abort terminates cleanly with no error and no warnings.
	aborted, err := ParsePatch("[a.go#5BF9]\nPUT 1:\n+x\n*** Abort\n")
	if err != nil {
		t.Fatalf("Abort parse error: %v", err)
	}
	if !aborted.Aborted || len(aborted.Sections) != 0 || len(aborted.Warnings) != 0 {
		t.Fatalf("Abort result = %+v, want Aborted=true and empty sections/warnings", aborted)
	}
}

func TestParsePatchLenientAndDefensiveRules(t *testing.T) {
	t.Parallel()

	t.Run("orphan_bracket_rejected", func(t *testing.T) {
		t.Parallel()
		_, err := ParsePatch("[app/bad]path.go#5BF9]\nPUT 1:\n+x\n")
		if err == nil {
			t.Fatalf("expected error for orphan ']' in section path")
		}
	})

	t.Run("invalid_range_end_lt_start", func(t *testing.T) {
		t.Parallel()
		_, err := ParsePatch("[a.go#5BF9]\nPUT 5.=3:\n+x\n")
		if err == nil || !strings.Contains(err.Error(), "InvalidAbsoluteRange") {
			t.Fatalf("expected InvalidAbsoluteRange error, got %v", err)
		}
	})

	t.Run("range_too_large_rejected", func(t *testing.T) {
		t.Parallel()
		_, err := ParsePatch("[a.go#5BF9]\nPUT 1.=100001:\n+x\n")
		if err == nil {
			t.Fatalf("expected error for span > MaxExpandedRangeLines")
		}
	})

	t.Run("bare_minus_non_bullet_rejected", func(t *testing.T) {
		t.Parallel()
		_, err := ParsePatch("[a.go#5BF9]\nPUT 1:\n-oldCode()\n")
		if err == nil || !strings.Contains(err.Error(), "MINUS_ROW_REJECTED") {
			t.Fatalf("expected MINUS_ROW_REJECTED, got %v", err)
		}
	})

	t.Run("bare_minus_markdown_bullets_autopiped", func(t *testing.T) {
		t.Parallel()
		p, err := ParsePatch("[a.md#5BF9]\nPUT 1:\n- item one\n- item two\n")
		if err != nil {
			t.Fatalf("expected markdown bullets to auto-pipe, got %v", err)
		}
		want := []string{"- item one", "- item two"}
		if !slices.Equal(p.Sections[0].Ops[0].Lines, want) || len(p.Warnings) == 0 {
			t.Fatalf("got lines=%v warnings=%v, want %v with warning", p.Sections[0].Ops[0].Lines, p.Warnings, want)
		}
	})

	t.Run("unified_diff_minus_dropped_when_plus_exists", func(t *testing.T) {
		t.Parallel()
		p, err := ParsePatch("[a.go#5BF9]\nPUT 1:\n-oldLine\n+newLine\n")
		if err != nil {
			t.Fatalf("expected unified-diff '-' dropped with warning, got %v", err)
		}
		if !slices.Equal(p.Sections[0].Ops[0].Lines, []string{"newLine"}) || len(p.Warnings) == 0 {
			t.Fatalf("got lines=%v warnings=%v", p.Sections[0].Ops[0].Lines, p.Warnings)
		}
	})

	t.Run("bare_body_autopiped_but_header_shaped_hard_fails", func(t *testing.T) {
		t.Parallel()
		p, err := ParsePatch("[a.go#5BF9]\nPUT 1:\nfmt.Println(\"hi\")\n")
		if err != nil {
			t.Fatalf("expected bare non-header body line to auto-pipe, got %v", err)
		}
		if !slices.Equal(p.Sections[0].Ops[0].Lines, []string{"fmt.Println(\"hi\")"}) || len(p.Warnings) == 0 {
			t.Fatalf("got lines=%v warnings=%v", p.Sections[0].Ops[0].Lines, p.Warnings)
		}

		_, err = ParsePatch("[a.go#5BF9]\nPUT 1:\n+ok\n[broken.go#12]\n")
		if err == nil {
			t.Fatalf("expected header-shaped line inside body to hard-fail")
		}
		_, err = ParsePatch("[a.go#5BF9]\nPUT 1:\n+ok\nPUT invalid_target\n")
		if err == nil {
			t.Fatalf("expected mistyped PUT header inside body to hard-fail")
		}
	})

	t.Run("exact_duplicate_range_coalesces_partial_overlap_fails", func(t *testing.T) {
		t.Parallel()
		p, err := ParsePatch("[a.go#5BF9]\nPUT 2.=4:\n+first\nPUT 2.=4:\n+second\n")
		if err != nil {
			t.Fatalf("expected exact duplicate range to coalesce, got %v", err)
		}
		if len(p.Sections[0].Ops) != 1 || !slices.Equal(p.Sections[0].Ops[0].Lines, []string{"second"}) {
			t.Fatalf("expected last hunk 'second', got %+v", p.Sections[0].Ops)
		}
		if len(p.Warnings) == 0 {
			t.Fatalf("expected coalescing warning")
		}

		_, err = ParsePatch("[a.go#5BF9]\nPUT 2.=5:\n+first\nPUT 4.=7:\n+second\n")
		if err == nil || !strings.Contains(err.Error(), "OVERLAPPING_RANGE") {
			t.Fatalf("expected OVERLAPPING_RANGE error, got %v", err)
		}
	})

	t.Run("empty_put_range_deletes_empty_insert_fails", func(t *testing.T) {
		t.Parallel()
		p, err := ParsePatch("[a.go#5BF9]\nPUT 2.=3:\nPUT 5:\n+ok\n")
		if err != nil {
			t.Fatalf("expected empty PUT range to convert to delete, got %v", err)
		}
		if len(p.Sections[0].Ops[0].Lines) != 0 || len(p.Warnings) == 0 {
			t.Fatalf("expected empty lines with warning, got ops=%+v warns=%v", p.Sections[0].Ops, p.Warnings)
		}

		for _, ins := range []string{"PUT >1:\n", "PUT <1:\n", "PUT >$:\n"} {
			if _, err := ParsePatch("[a.go#5BF9]\n" + ins); err == nil {
				t.Fatalf("expected empty insert %q to hard-fail", ins)
			}
		}
	})

	t.Run("rem_only_allows_bodyless_cuts", func(t *testing.T) {
		t.Parallel()
		if _, err := ParsePatch("[a.go#5BF9]\nCUT 1.=2 @saved\nREM\n"); err != nil {
			t.Fatalf("expected CUT + REM to parse, got %v", err)
		}
		if _, err := ParsePatch("[a.go#5BF9]\nPUT 1:\n+x\nREM\n"); err == nil {
			t.Fatalf("expected PUT + REM to fail")
		}
	})

	t.Run("range_paste_requires_named_register", func(t *testing.T) {
		t.Parallel()
		if _, err := ParsePatch("[a.go#5BF9]\nPUT 1.=2\n"); err == nil {
			t.Fatalf("expected PUT 1.=2 without colon or @register to fail")
		}
	})
}

func TestApplyAllOperationsAndBlockResolution(t *testing.T) {
	t.Parallel()

	goSrc := strings.Join([]string{
		"package demo",
		"",
		"func alpha() int {",
		"\treturn 1",
		"}",
		"",
		"func beta() int {",
		"\treturn 2",
		"}",
		"",
	}, "\n")

	fs := newMemFileIO(map[string]string{
		"demo.go":  goSrc,
		"notes.md": "# Title\nintro\n## Sub\ndetail\n# Next\nend\n",
		"app.py":   "def greet():\n    x = 1\n    return x\n\nprint('done')\n",
		"kill.txt": "keep me\ndrop me\n",
	})

	store := NewEditStore()
	goTag := store.RecordSnapshot("/demo.go", goSrc, nil)
	mdTag := store.RecordSnapshot("/notes.md", "Title", nil)
	_ = mdTag
	mdRaw, _ := fs.get("notes.md")
	mdTag = store.RecordSnapshot("/notes.md", mdRaw, nil)
	pyRaw, _ := fs.get("app.py")
	pyTag := store.RecordSnapshot("/app.py", pyRaw, nil)
	killRaw, _ := fs.get("kill.txt")
	killTag := store.RecordSnapshot("/kill.txt", killRaw, nil)

	// 1. Go AST block replace (PUT 3*:), insert after block (PUT >7*:), CUT + REM + paste in another file, MV.
	patch := fmt.Sprintf(`[kill.txt#%s]
CUT 1 @saved
REM

[demo.go#%s]
PUT 3*:
+func alpha() int {
+	return 10
+}
PUT >7*:
+
+func gamma() int {
+	return 3
+}
PUT >$ @saved
MV moved/demo.go

[notes.md#%s]
PUT 1*:
+# New Title
+body

[app.py#%s]
PUT 1*:
+def greet():
+    return 42
`, killTag, goTag, mdTag, pyTag)

	res, err := store.Apply(context.Background(), patch, fs)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if _, exists := fs.get("kill.txt"); exists {
		t.Fatalf("kill.txt should have been removed by REM")
	}
	if _, exists := fs.get("demo.go"); exists {
		t.Fatalf("demo.go should have been moved to moved/demo.go")
	}
	movedGo, ok := fs.get("moved/demo.go")
	if !ok {
		t.Fatalf("moved/demo.go missing after MV")
	}
	if !strings.Contains(movedGo, "return 10") || !strings.Contains(movedGo, "func gamma()") || !strings.Contains(movedGo, "keep me") {
		t.Fatalf("unexpected moved/demo.go content:\n%s", movedGo)
	}
	if !strings.Contains(res.Output, "Moved to moved/demo.go") {
		t.Fatalf("expected 'Moved to moved/demo.go' in preview:\n%s", res.Output)
	}

	gotMD, _ := fs.get("notes.md")
	if gotMD != "# New Title\nbody\n# Next\nend\n" {
		t.Fatalf("markdown block replace produced:\n%q", gotMD)
	}

	gotPy, _ := fs.get("app.py")
	if gotPy != "def greet():\n    return 42\n\nprint('done')\n" {
		t.Fatalf("python indent block replace produced:\n%q", gotPy)
	}

	// Verify MV to same canonical path is rejected.
	movedTag := FileHash(movedGo)
	_, err = store.Apply(context.Background(), fmt.Sprintf("[moved/demo.go#%s]\nMV moved/./demo.go\n", movedTag), fs)
	if err == nil {
		t.Fatalf("expected MV to same canonical path to fail")
	}

	// Verify unresolvable block fails closed with concrete PUT N.=M: suggestion.
	_, err = store.Apply(context.Background(), fmt.Sprintf("[moved/demo.go#%s]\nPUT 1*:\n+x\n", movedTag), fs)
	if err == nil || !strings.Contains(err.Error(), "PUT N.=M:") {
		t.Fatalf("expected fail-closed block error suggesting PUT N.=M:, got %v", err)
	}
}

func TestInlineReveal40LineCapAndImmediateRetry(t *testing.T) {
	t.Parallel()

	var lines []string
	for i := 1; i <= 60; i++ {
		lines = append(lines, fmt.Sprintf("line_%02d = %d", i, i))
	}
	src := strings.Join(lines, "\n") + "\n"
	fs := newMemFileIO(map[string]string{"a.txt": src, "b.txt": src})

	store := NewEditStore()
	tagA := store.RecordSnapshot("/a.txt", src, []int{1})
	tagB := store.RecordSnapshot("/b.txt", src, []int{1})

	// Multi-section batch referencing unseen lines in BOTH a.txt and b.txt (<= 40 lines each).
	patch := fmt.Sprintf("[a.txt#%s]\nPUT 10.=12:\n+updated_a\n\n[b.txt#%s]\nPUT 20.=21:\n+updated_b\n", tagA, tagB)

	_, err := store.Apply(context.Background(), patch, fs)
	var unseenErr *UnseenLinesError
	if !errors.As(err, &unseenErr) {
		t.Fatalf("expected UnseenLinesError, got %v", err)
	}
	if !strings.Contains(unseenErr.Error(), "a.txt") || !strings.Contains(unseenErr.Error(), "b.txt") {
		t.Fatalf("expected multi-section unseen reveal for both files, got:\n%s", unseenErr.Error())
	}
	// Disk must be untouched on unseen rejection.
	if gotA, _ := fs.get("a.txt"); gotA != src {
		t.Fatalf("a.txt should not have been modified on unseen rejection")
	}

	// Identical retry MUST succeed immediately without any read_file turn!
	if _, err := store.Apply(context.Background(), patch, fs); err != nil {
		t.Fatalf("identical retry after <=40 inline reveal should succeed, got %v", err)
	}
	gotA, _ := fs.get("a.txt")
	gotB, _ := fs.get("b.txt")
	if !strings.Contains(gotA, "updated_a") || !strings.Contains(gotB, "updated_b") {
		t.Fatalf("expected both files updated on retry")
	}

	// > 40 unseen lines: truncated reveal MUST NOT auto-mark as seen (retry still fails).
	store2 := NewEditStore()
	tag2 := store2.RecordSnapshot("/a.txt", src, []int{1})
	fs2 := newMemFileIO(map[string]string{"a.txt": src})
	bigPatch := fmt.Sprintf("[a.txt#%s]\nPUT 5.=50:\n+replaced_all\n", tag2)
	_, err = store2.Apply(context.Background(), bigPatch, fs2)
	if !errors.As(err, &unseenErr) || len(unseenErr.Revealed) != 0 {
		t.Fatalf("expected truncated UnseenLinesError with no auto-recorded reveals, got %v", err)
	}
	if _, err := store2.Apply(context.Background(), bigPatch, fs2); !errors.Is(err, ErrUnseenLines) {
		t.Fatalf("expected retry of >40 truncated unseen edit to still reject, got %v", err)
	}
}

func TestWideLine512ColRejection(t *testing.T) {
	t.Parallel()

	wideLine := strings.Repeat("x", SeenLineRevealMaxColumns+1)
	src := "short line\n" + wideLine + "\nend\n"
	fs := newMemFileIO(map[string]string{"wide.txt": src})
	store := NewEditStore()
	tag := store.RecordSnapshot("/wide.txt", src, []int{1})

	patch := fmt.Sprintf("[wide.txt#%s]\nPUT 2:\n+fixed\n", tag)
	_, err := store.Apply(context.Background(), patch, fs)
	var unseenErr *UnseenLinesError
	if !errors.As(err, &unseenErr) || !unseenErr.Wide {
		t.Fatalf("expected wide-line UnseenLinesError, got %v", err)
	}
	if strings.Contains(unseenErr.Error(), wideLine) {
		t.Fatalf("wide line content must NOT be revealed inline")
	}
	// Retry must still fail because wide lines are never auto-marked seen.
	if _, err := store.Apply(context.Background(), patch, fs); !errors.Is(err, ErrUnseenLines) {
		t.Fatalf("expected wide-line retry to still fail, got %v", err)
	}
}

func TestEditRetryRequiresCompleteUnicodeReveal(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		lines, width, recorded int
		wide                   bool
	}{{39, 511, 39, false}, {40, 512, 40, false}, {41, 512, 0, false}, {1, 513, 0, true}} {
		t.Run(fmt.Sprintf("%d-lines-%d-runes", tc.lines, tc.width), func(t *testing.T) {
			t.Parallel()

			line := strings.Repeat("界", tc.width)
			src := "start\n" + strings.Repeat(line+"\n", tc.lines) + "end\n"
			fs := newMemFileIO(map[string]string{"limits.txt": src})
			store := NewEditStore()
			canonical := filepath.FromSlash("/limits.txt")
			tag := store.RecordSnapshot(canonical, src, []int{1})
			patch := fmt.Sprintf("[limits.txt#%s]\nPUT 2.=%d:\n+changed\n", tag, tc.lines+1)

			_, err := store.Apply(t.Context(), patch, fs)
			unseen, ok := errors.AsType[*UnseenLinesError](err)
			if !ok {
				t.Fatalf("input tc=%+v patch=%q: expected UnseenLinesError, got err=%v unseen=%+v", tc, patch, err, unseen)
			}
			if unseen.Wide != tc.wide || len(unseen.Revealed[canonical]) != tc.recorded || strings.Contains(unseen.Details, line) == tc.wide {
				t.Fatalf("wide=%t, recorded=%d, shown=%t; want %t, %d, %t", unseen.Wide, len(unseen.Revealed[canonical]), strings.Contains(unseen.Details, line), tc.wide, tc.recorded, !tc.wide)
			}
			if got, ok := fs.get("limits.txt"); !ok || got != src {
				t.Fatalf("rejected edit changed the file: exists=%t bytes=%d, want %d", ok, len(got), len(src))
			}

			_, err = store.Apply(t.Context(), patch, fs)
			if tc.recorded == 0 {
				if !errors.Is(err, ErrUnseenLines) {
					t.Fatalf("input tc=%+v patch=%q: retry err=%v, want ErrUnseenLines", tc, patch, err)
				}
				if got, ok := fs.get("limits.txt"); !ok || got != src {
					t.Fatalf("rejected edit changed the file: exists=%t bytes=%d, want %d", ok, len(got), len(src))
				}
				return
			}
			if err != nil {
				t.Fatalf("input tc=%+v patch=%q: retry err=%v, want nil", tc, patch, err)
			}
			if got, ok := fs.get("limits.txt"); !ok || got != "start\nchanged\nend\n" {
				t.Fatalf("input tc=%+v patch=%q: after retry got=%q exists=%v, want %q", tc, patch, got, ok, "start\nchanged\nend\n")
			}
		})
	}
}

func TestShiftedAnchorRescue(t *testing.T) {
	t.Parallel()

	v1 := strings.Join([]string{
		"package svc",
		"func computeUniqueRevenue(a int) int {",
		"\treturn a * 2",
		"} // end computeUniqueRevenue",
		"",
	}, "\n")
	v2 := strings.Join([]string{
		"package svc",
		"// added header line 1",
		"// added header line 2",
		"func computeUniqueRevenue(a int) int {",
		"\treturn a * 2",
		"} // end computeUniqueRevenue",
		"",
	}, "\n")

	store := NewEditStore()
	// v1 lines 1..4 were seen.
	store.RecordSnapshot("/svc.go", v1, []int{1, 2, 3, 4})
	// v2 recorded via RecordEdit with only line 1 seen (lines 4..6 shifted so CarriedSeenLines does not carry them!).
	tagV2 := store.RecordEdit("/svc.go", v2, []int{1})

	fs := newMemFileIO(map[string]string{"svc.go": v2})

	// Replacement body carries unique token-bounded current content (>=8 trimmed chars, unique)
	// of both endpoints (line 4 and line 6) in order -> MUST be rescued without unseen error!
	patch := fmt.Sprintf(`[svc.go#%s]
PUT 4.=6:
+func computeUniqueRevenue(a int) int {
+	return a * 3
+} // end computeUniqueRevenue
`, tagV2)

	if _, err := store.Apply(context.Background(), patch, fs); err != nil {
		t.Fatalf("expected shifted-anchor rescue to succeed, got %v", err)
	}
	got, _ := fs.get("svc.go")
	if !strings.Contains(got, "return a * 3") {
		t.Fatalf("expected rescued edit applied, got:\n%s", got)
	}

	// Negative test: replacement body omits unique endpoint content -> MUST NOT rescue.
	store2 := NewEditStore()
	store2.RecordSnapshot("/svc.go", v1, []int{1, 2, 3, 4})
	tagV2b := store2.RecordEdit("/svc.go", v2, []int{1})
	fs2 := newMemFileIO(map[string]string{"svc.go": v2})
	badPatch := fmt.Sprintf("[svc.go#%s]\nPUT 4.=6:\n+completely different unrelated text\n", tagV2b)
	if _, err := store2.Apply(context.Background(), badPatch, fs2); !errors.Is(err, ErrUnseenLines) {
		t.Fatalf("expected non-matching body NOT to rescue unseen lines, got %v", err)
	}
}

func TestNoopHardLimitStop(t *testing.T) {
	t.Parallel()

	src := "alpha\nbeta\ngamma\n"
	fs := newMemFileIO(map[string]string{"a.txt": src})
	store := NewEditStore()
	tag := store.RecordSnapshot("/a.txt", src, nil)

	noopPatch := fmt.Sprintf("[a.txt#%s]\nPUT 2:\n+beta\n", tag)

	for attempt := 1; attempt <= 2; attempt++ {
		res, err := store.Apply(context.Background(), noopPatch, fs)
		if err != nil {
			t.Fatalf("noop attempt %d returned unexpected error: %v", attempt, err)
		}
		if res.Stopped || res.NoopCount != attempt {
			t.Fatalf("noop attempt %d: got Stopped=%v NoopCount=%d", attempt, res.Stopped, res.NoopCount)
		}
	}

	// 3rd consecutive identical no-op MUST return Stopped=true and ErrNoopStop.
	res, err := store.Apply(context.Background(), noopPatch, fs)
	if !errors.Is(err, ErrNoopStop) || !res.Stopped || res.NoopCount != NoopHardLimit {
		t.Fatalf("3rd noop: got res=%+v err=%v, want Stopped=true and ErrNoopStop", res, err)
	}

	// A real edit resets the no-op counter.
	realPatch := fmt.Sprintf("[a.txt#%s]\nPUT 2:\n+BETA\n", tag)
	if _, err := store.Apply(context.Background(), realPatch, fs); err != nil {
		t.Fatalf("real edit after stop failed: %v", err)
	}
	newTag := FileHash("alpha\nBETA\ngamma\n")
	noopAfterReset := fmt.Sprintf("[a.txt#%s]\nPUT 2:\n+BETA\n", newTag)
	res, err = store.Apply(context.Background(), noopAfterReset, fs)
	if err != nil || res.Stopped || res.NoopCount != 1 {
		t.Fatalf("noop after reset: got res=%+v err=%v, want NoopCount=1", res, err)
	}
}

func TestLRUEvictionAndRetiredProvenanceRestoration(t *testing.T) {
	t.Parallel()

	// Limit to 2 paths so recording path 3 evicts path 1 and retires its seen_lines.
	store := NewEditStoreWithLimits(2, 2, 1<<20)
	contentA := "line1\nline2\nline3\nline4\nline5\nline6\n"
	tagA := store.RecordSnapshot("/a.txt", contentA, []int{2, 3, 4, 6})
	store.RecordSnapshot("/b.txt", "b1\n", []int{1})
	store.RecordSnapshot("/c.txt", "c1\n", []int{1})

	// /a.txt must have been evicted from active histories.
	if _, ok := store.ByHash("/a.txt", tagA); ok {
		t.Fatalf("/a.txt should have been evicted by maxPaths=2 LRU")
	}

	// Re-recording /a.txt with exact same content and empty restricted seen=[]int{}
	// MUST restore retired intervals [2..4] and [6..6]!
	store.RecordSnapshot("/a.txt", contentA, []int{})
	snap, ok := store.ByHash("/a.txt", tagA)
	if !ok {
		t.Fatalf("/a.txt should be present after re-recording")
	}
	for _, wantSeen := range []int{2, 3, 4, 6} {
		if _, seen := snap.SeenLines[wantSeen]; !seen {
			t.Fatalf("expected retired line %d restored into SeenLines, got %v", wantSeen, snap.SeenLines)
		}
	}
	if _, seen := snap.SeenLines[5]; seen {
		t.Fatalf("line 5 was never seen and must not be restored")
	}
}

func TestClipboardAmbiguityAndTransactionalRollback(t *testing.T) {
	t.Parallel()

	src := "line1\nline2\nline3\nline4\n"
	fs := newMemFileIO(map[string]string{"a.txt": src, "b.txt": src})
	store := NewEditStore()
	tagA := store.RecordSnapshot("/a.txt", src, nil)
	tagB := store.RecordSnapshot("/b.txt", src, nil)

	// Two unconsumed anonymous cuts before an anonymous paste MUST fail as ambiguous.
	ambigPatch := fmt.Sprintf("[a.txt#%s]\nCUT 1\nCUT 2\nPUT >$\n", tagA)
	if _, err := store.Apply(context.Background(), ambigPatch, fs); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous anonymous paste error, got %v", err)
	}

	// Transactional rollback on write error: capture into @saved in a.txt, fail write on b.txt.
	// @saved MUST NOT be committed to store's persistent clipboard!
	fs.failWriteOn["/b.txt"] = errors.New("simulated disk full")
	txPatch := fmt.Sprintf("[a.txt#%s]\nCUT 1 @saved\n\n[b.txt#%s]\nPUT >$ @saved\n", tagA, tagB)
	if _, err := store.Apply(context.Background(), txPatch, fs); err == nil {
		t.Fatalf("expected write error to fail Apply")
	}
	delete(fs.failWriteOn, "/b.txt")
	if got, ok := fs.get("a.txt"); !ok || got != src {
		t.Errorf("failed paste left source %q, exists=%t; want %q", got, ok, src)
	}

	// Subsequent call attempting to paste @saved MUST fail because rollback left @saved uncommitted.
	pastePatch := fmt.Sprintf("[b.txt#%s]\nPUT >$ @saved\n", tagB)
	if _, err := store.Apply(context.Background(), pastePatch, fs); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("expected @saved to be empty after transactional rollback, got %v", err)
	}
}

type renameHookIO struct {
	FileIO
	rename func(string, string) error
}

func (f renameHookIO) RenameFile(from, to string) error {
	return f.rename(from, to)
}

func TestApplyRestoresFilesOnFailedOrCanceledMove(t *testing.T) {
	t.Parallel()

	for _, stop := range []string{"failure", "cancellation"} {
		t.Run(stop, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fs := &OSFileIO{BaseDir: dir}
			original := map[string]string{
				"stale.txt": "\ufeffchanged  \r\nlast\t",
				"empty.txt": "",
				"src.txt":   "original\r\n",
				"dst.txt":   "binary\x00destination",
			}
			for name, raw := range original {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(raw), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			store := NewEditStore()
			stalePath := filepath.Join(dir, "stale.txt")
			staleTag := store.RecordSnapshot(stalePath, "old\n", nil)
			patch := fmt.Sprintf(`[stale.txt#%s]
PUT >$:
+appended
[empty.txt#%s]
REM
[src.txt#%s]
PUT 1:
+moved
MV dst.txt
[src.txt#NEW]
PUT >$:
+recreated
[dst.txt#%s]
PUT 1:
+changed
MV final.txt
`, staleTag, FileHash(""), FileHash(original["src.txt"]), FileHash("moved\r\n"))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			final := filepath.Join(dir, "final.txt")
			wantErr := errors.New("rename failed")
			if stop == "cancellation" {
				wantErr = context.Canceled
			}
			io := renameHookIO{fs, func(from, to string) error {
				if to != final {
					return fs.RenameFile(from, to)
				}
				if stop == "failure" {
					return wantErr
				}
				if err := fs.RenameFile(from, to); err != nil {
					return err
				}
				cancel()
				return nil
			}}
			if _, err := store.Apply(ctx, patch, io); !errors.Is(err, wantErr) {
				t.Fatalf("Apply returned %v, want %v", err, wantErr)
			}
			for name, want := range original {
				got, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil || string(got) != want {
					t.Errorf("%s after rollback: %q, %v; want %q", name, got, err, want)
				}
			}
			if _, err := os.Stat(final); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("new destination survived rollback: %v", err)
			}
			if snap, ok := store.Latest(stalePath); !ok || snap.Tag != staleTag {
				t.Errorf("failed patch replaced the retained snapshot: %+v", snap)
			}
		})
	}
}

func TestApplyRollbackPreservesLaterEditsAndReportsFailures(t *testing.T) {
	t.Parallel()

	fs := newMemFileIO(map[string]string{"a": "initial\n", "b": "initial\n", "c": "initial\n"})
	moveErr := errors.New("move failed")
	restoreErr := errors.New("restore failed")
	io := renameHookIO{fs, func(_, _ string) error {
		fs.set("a", "middle\n")
		fs.failWriteOn["/b"] = restoreErr
		return moveErr
	}}
	tag := FileHash("initial\n")
	patch := "[created#NEW]\nPUT >$:\n+temporary\n" +
		"[a#" + tag + "]\nPUT 1:\n+middle\n" +
		"[a#" + FileHash("middle\n") + "]\nPUT 1:\n+last\n" +
		"[b#" + tag + "]\nPUT 1:\n+new\n" +
		"[c#" + tag + "]\nMV moved\n"
	_, err := NewEditStore().Apply(t.Context(), patch, io)
	if !errors.Is(err, moveErr) || !errors.Is(err, restoreErr) || !strings.Contains(err.Error(), "/a") {
		t.Fatalf("expected move failure, failed restore and conflict on /a, got %v", err)
	}
	if got, ok := fs.get("a"); !ok || got != "middle\n" {
		t.Errorf("rollback overwrote a later edit: %q, exists=%t", got, ok)
	}
	if _, ok := fs.get("created"); ok {
		t.Error("rollback stopped before removing the newly created file")
	}
}

func TestApplyRollbackKeepsMovedCopyOnSourceFailure(t *testing.T) {
	t.Parallel()

	const original = "original\n"
	for _, tc := range []struct {
		name    string
		initial map[string]string
		prefix  string
	}{
		{name: "overwritten", initial: map[string]string{"to": "replaced\n"}},
		{name: "absent"},
		{name: "earlier creation with identical bytes", prefix: "[to#NEW]\nPUT >$:\n+original\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fs := newMemFileIO(tc.initial)
			fs.set("from", original)
			writeErr := errors.New("sibling write failed")
			restoreErr := errors.New("source restore failed")
			fs.failWriteOn["/sibling"] = writeErr
			io := renameHookIO{fs, func(from, to string) error {
				fs.failWriteOn[from] = restoreErr
				return fs.RenameFile(from, to)
			}}
			patch := tc.prefix + "[from#" + FileHash(original) + "]\nMV to\n[sibling#NEW]\nPUT >$:\n+new\n"
			_, err := NewEditStore().Apply(t.Context(), patch, io)
			if !errors.Is(err, writeErr) || !errors.Is(err, restoreErr) || !strings.Contains(err.Error(), "/to") {
				t.Fatalf("expected write and rollback failures with recovery path /to, got %v", err)
			}
			if _, ok := fs.get("from"); ok {
				t.Error("source unexpectedly restored despite failed write")
			}
			if got, ok := fs.get("to"); !ok || got != original {
				t.Errorf("lost moved copy: %q, exists=%t", got, ok)
			}
		})
	}
}

func TestApplyRollbackPreservesExternalMoveEdits(t *testing.T) {
	t.Parallel()

	const original = "original\n"
	for _, changed := range []string{"from", "to"} {
		fs := newMemFileIO(map[string]string{"from": original, "to": "replaced\n"})
		writeErr := errors.New("sibling write failed")
		fs.failWriteOn["/sibling"] = writeErr
		io := renameHookIO{fs, func(from, to string) error {
			if err := fs.RenameFile(from, to); err != nil {
				return err
			}
			fs.set(changed, "external\n")
			return nil
		}}
		patch := "[from#" + FileHash(original) + "]\nMV to\n[sibling#NEW]\nPUT >$:\n+new\n"
		_, err := NewEditStore().Apply(t.Context(), patch, io)
		if !errors.Is(err, writeErr) || !strings.Contains(err.Error(), "/"+changed) {
			t.Fatalf("expected sibling failure and conflict on %s, got %v", changed, err)
		}
		want := map[string]string{"from": original, "to": original}
		want[changed] = "external\n"
		for path, content := range want {
			if got, _ := fs.get(path); got != content {
				t.Errorf("after external edit to %s, %s contains %q, want %q", changed, path, got, content)
			}
		}
	}
}

func TestApplyRejectsInteriorInsertionsButKeepsRangeBoundaries(t *testing.T) {
	t.Parallel()

	const original = "a\nb\nc\nd\ne\n"
	header := "[file.txt#" + FileHash(original) + "]\n"
	for _, ops := range []string{
		"PUT <3:\n+inside\nPUT 2.=4:\n+replacement\n",
		"CUT 2.=4 @cut\nPUT <4 @cut\n",
	} {
		fs := newMemFileIO(map[string]string{"file.txt": original})
		_, err := NewEditStore().Apply(t.Context(), header+ops, fs)
		if parseErr, ok := errors.AsType[*ParseError](err); !ok || parseErr.Code != "OVERLAPPING_RANGE" {
			t.Errorf("%q: expected an overlap error, got %v", ops, err)
		}
		if got, ok := fs.get("file.txt"); !ok || got != original {
			t.Errorf("%q changed the file: %q, exists=%t", ops, got, ok)
		}
	}

	fs := newMemFileIO(map[string]string{"file.txt": original})
	patch := header + "PUT <2:\n+before\nPUT 2.=4:\n+replacement\nPUT <5:\n+after\n"
	if _, err := NewEditStore().Apply(t.Context(), patch, fs); err != nil {
		t.Fatal(err)
	}
	if got, _ := fs.get("file.txt"); got != "a\nbefore\nreplacement\nafter\ne\n" {
		t.Errorf("boundary inserts misplaced: %q", got)
	}
}

func TestApplyChecksResolvedBlocksWithoutReorderingPastes(t *testing.T) {
	t.Parallel()

	const original = "# First\nbody\n# Second\ntail\n"
	header := "[notes.md#" + FileHash(original) + "]\n"
	fs := newMemFileIO(map[string]string{"notes.md": original})
	for _, ops := range []string{
		"PUT 2:\n+inner\nPUT 1*:\n+outer\n",
		"PUT 1*:\n+outer\nPUT <1:\n+before\nPUT <2:\n+inside\n",
	} {
		if _, err := NewEditStore().Apply(t.Context(), header+ops, fs); err == nil {
			t.Errorf("accepted conflicting block operations: %q", ops)
		}
		if got, _ := fs.get("notes.md"); got != original {
			t.Fatalf("conflicting operations changed the file: %q", got)
		}
	}

	patch := header + "CUT 3* @tail\nPUT 1*:\n+replacement\nPUT <1 @tail\nPUT <1:\n+before\nPUT <3:\n+after\n"
	if _, err := NewEditStore().Apply(t.Context(), patch, fs); err != nil {
		t.Fatal(err)
	}
	if got, _ := fs.get("notes.md"); got != "# Second\ntail\nbefore\nreplacement\nafter\n" {
		t.Errorf("misplaced block boundary or reordered paste: %q", got)
	}
}

func TestCompactPreviewAndSeenLinesFromBody(t *testing.T) {
	t.Parallel()

	// Verify long added run (> 41 lines) collapses to 20 head + "..." + 20 tail and omits removed '-' lines.
	before := []string{"header", "old_removed_1", "old_removed_2", "footer"}
	after := make([]string, 0, 52)
	after = append(after, "header")
	for i := 1; i <= 50; i++ {
		after = append(after, fmt.Sprintf("added_line_%02d", i))
	}
	after = append(after, "footer")

	preview := BuildCompactDiffPreview("big.go", "ABCD", "", before, after)
	if !strings.HasPrefix(preview, "[big.go#ABCD]\n") {
		t.Fatalf("preview missing header: %q", preview)
	}
	if strings.Contains(preview, "old_removed_1") || strings.Contains(preview, "-old_removed") {
		t.Fatalf("compact preview must omit removed '-' lines:\n%s", preview)
	}
	if !strings.Contains(preview, "added_line_20") || !strings.Contains(preview, "added_line_31") || !strings.Contains(preview, "\n...\n") {
		t.Fatalf("expected 20-head / ... / 20-tail collapse in preview:\n%s", preview)
	}
	if strings.Contains(preview, "added_line_25") {
		t.Fatalf("middle of >41-line added run should be collapsed:\n%s", preview)
	}

	// Verify SeenLinesFromBody parses both N: and folded N-M: (recording only boundary lines N and M).
	body := "[file.go#1234]\n1:package main\n*5:func a() {}\n 6:var x = 1\n42-68:func big() { ... }\n...\n90:return\n"
	got := SeenLinesFromBody(body)
	want := []int{1, 5, 6, 42, 68, 90}
	if !slices.Equal(got, want) {
		t.Fatalf("SeenLinesFromBody = %v, want %v", got, want)
	}
}

func TestEditStoreConcurrencyRaceSafety(t *testing.T) {
	t.Parallel()

	store := NewEditStore()
	fs := newMemFileIO(map[string]string{
		"shared.txt": "line1\nline2\nline3\n",
	})
	tag := store.RecordSnapshot("/shared.txt", "line1\nline2\nline3\n", []int{1, 2, 3})

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(id int) {
			defer wg.Done()
			path := fmt.Sprintf("/file_%d.txt", id)
			content := fmt.Sprintf("alpha_%d\nbeta_%d\n", id, id)
			for iter := range 20 {
				tTag := store.RecordSnapshot(path, content, []int{1})
				store.RecordSeenLines(path, tTag, []int{2})
				_, _ = store.ByHash(path, tTag)
				_, _ = store.Latest(path)
				if iter%5 == 0 {
					store.RecordEdit(path, content+"gamma\n", []int{1, 3})
				}
				if iter%7 == 0 {
					noop := fmt.Sprintf("[shared.txt#%s]\nPUT 1:\n+line1\n", tag)
					_, _ = store.Apply(context.Background(), noop, fs)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestOSFileIORoundTrip(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	io := &OSFileIO{BaseDir: dir}
	origPath := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(origPath, []byte("one\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	store := NewEditStore()
	canon, err := io.ResolveCanonical("sample.txt")
	if err != nil {
		t.Fatal(err)
	}
	tag := store.RecordSnapshot(canon, "one\ntwo\nthree\n", nil)

	patch := fmt.Sprintf("[sample.txt#%s]\nPUT 2:\n+TWO\nMV sub/renamed.txt\n", tag)
	res, err := store.Apply(context.Background(), patch, io)
	if err != nil {
		t.Fatalf("OSFileIO Apply failed: %v", err)
	}
	if len(res.Moved) != 1 {
		t.Fatalf("expected 1 moved file, got %v", res.Moved)
	}
	data, err := os.ReadFile(filepath.Join(dir, "sub", "renamed.txt"))
	if err != nil {
		t.Fatalf("reading moved file: %v", err)
	}
	if string(data) != "one\nTWO\nthree\n" {
		t.Fatalf("moved file content = %q", string(data))
	}
}

func TestLRUEvictedRetiredProvenanceEnforcedOnApply(t *testing.T) {
	t.Parallel()

	// Property: When a path with restricted SeenLines is evicted from active LRU
	// histories into retiredIndex, Apply on exact tag match MUST enforce its
	// retired seen_lines provenance, returning ErrUnseenLines without mutating disk,
	// auto-recording revealed lines when <= 40, and refusing auto-record when > 40.
	t.Run("evicted_unseen_line_rejected_then_retry_succeeds", func(t *testing.T) {
		t.Parallel()
		store := NewEditStoreWithLimits(2, 4, 64<<20)
		victim := "line1\nline2\nline3\nline4\nline5\n"
		tag := store.RecordSnapshot("/victim.txt", victim, []int{1})
		store.RecordSnapshot("/other1.txt", "a\n", []int{1})
		store.RecordSnapshot("/other2.txt", "b\n", []int{1})

		if _, ok := store.ByHash("/victim.txt", tag); ok {
			t.Fatalf("/victim.txt should be evicted from active histories")
		}

		fs := newMemFileIO(map[string]string{"victim.txt": victim})
		patch := fmt.Sprintf("[victim.txt#%s]\nPUT 4.=4:\n+HACKED_UNSEEN_LINE_4\n", tag)

		_, err := store.Apply(context.Background(), patch, fs)
		var unseenErr *UnseenLinesError
		if !errors.As(err, &unseenErr) || !errors.Is(err, ErrUnseenLines) {
			t.Fatalf("expected ErrUnseenLines for evicted restricted file, got %v", err)
		}
		got, _ := fs.get("victim.txt")
		if got != victim {
			t.Fatalf("victim.txt must NOT be mutated on unseen rejection, got:\n%s", got)
		}
		if !slices.Equal(unseenErr.Revealed["/victim.txt"], []int{4}) {
			t.Fatalf("expected Revealed[/victim.txt]=[4], got %v", unseenErr.Revealed)
		}

		// Still-unseen line 5 must remain rejected even after line 4 was revealed.
		patch5 := fmt.Sprintf("[victim.txt#%s]\nPUT 5.=5:\n+HACKED_UNSEEN_LINE_5\n", tag)
		if _, err := store.Apply(context.Background(), patch5, fs); !errors.Is(err, ErrUnseenLines) {
			t.Fatalf("expected still-unseen line 5 to fail with ErrUnseenLines, got %v", err)
		}

		// Identical retry of line 4 MUST succeed because <= 40 reveal recorded line 4.
		if _, err := store.Apply(context.Background(), patch, fs); err != nil {
			t.Fatalf("expected retry after <=40 inline reveal to succeed, got %v", err)
		}
		got, _ = fs.get("victim.txt")
		if !strings.Contains(got, "HACKED_UNSEEN_LINE_4") {
			t.Fatalf("expected line 4 updated on retry, got:\n%s", got)
		}
	})

	t.Run("evicted_seen_line_allowed", func(t *testing.T) {
		t.Parallel()
		store := NewEditStoreWithLimits(2, 4, 64<<20)
		victim := "line1\nline2\nline3\nline4\nline5\n"
		tag := store.RecordSnapshot("/victim.txt", victim, []int{1})
		store.RecordSnapshot("/other1.txt", "a\n", []int{1})
		store.RecordSnapshot("/other2.txt", "b\n", []int{1})

		fs := newMemFileIO(map[string]string{"victim.txt": victim})
		patch := fmt.Sprintf("[victim.txt#%s]\nPUT 1.=1:\n+UPDATED_LINE_1\n", tag)
		if _, err := store.Apply(context.Background(), patch, fs); err != nil {
			t.Fatalf("expected edit on retired seen line 1 to succeed, got %v", err)
		}
		got, _ := fs.get("victim.txt")
		if !strings.HasPrefix(got, "UPDATED_LINE_1\n") {
			t.Fatalf("expected line 1 updated, got:\n%s", got)
		}
	})

	t.Run("evicted_truncated_over_40_not_recorded", func(t *testing.T) {
		t.Parallel()
		var lines []string
		for i := 1; i <= 55; i++ {
			lines = append(lines, fmt.Sprintf("row_%02d", i))
		}
		big := strings.Join(lines, "\n") + "\n"

		store := NewEditStoreWithLimits(2, 4, 64<<20)
		tag := store.RecordSnapshot("/big.txt", big, []int{1})
		store.RecordSnapshot("/other1.txt", "a\n", []int{1})
		store.RecordSnapshot("/other2.txt", "b\n", []int{1})

		fs := newMemFileIO(map[string]string{"big.txt": big})
		patch := fmt.Sprintf("[big.txt#%s]\nPUT 5.=50:\n+replaced\n", tag)

		_, err := store.Apply(context.Background(), patch, fs)
		var unseenErr *UnseenLinesError
		if !errors.As(err, &unseenErr) || len(unseenErr.Revealed) != 0 {
			t.Fatalf("expected truncated UnseenLinesError with empty Revealed, got %v", err)
		}
		// Retry MUST still fail because truncated reveal did not record lines.
		if _, err := store.Apply(context.Background(), patch, fs); !errors.Is(err, ErrUnseenLines) {
			t.Fatalf("expected retry of >40 truncated evicted edit to still fail, got %v", err)
		}
	})
}

func TestParsePatchIndentedHeaderShapedBodyRejected(t *testing.T) {
	t.Parallel()

	// Property: Inside an active body op, any bare line with leading space or tab
	// whose trimmed content is header-shaped MUST hard-fail with HEADER_SHAPED_BODY
	// rather than being parsed as a directive.
	rejectCases := []struct {
		name  string
		input string
	}{
		{
			name:  "indented_spaces_same_put",
			input: "[f.go#ABCD]\nPUT 1.=2:\n+line1\n  PUT 1.=2:\n",
		},
		{
			name:  "indented_spaces_other_put",
			input: "[f.go#ABCD]\nPUT 1.=2:\n+line1\n  PUT 3.=4:\n",
		},
		{
			name:  "indented_tab_put",
			input: "[f.go#ABCD]\nPUT 1.=2:\n+line1\n\tPUT 3.=4:\n",
		},
		{
			name:  "indented_section_header",
			input: "[f.go#ABCD]\nPUT 1.=2:\n+line1\n  [other.go#1234]\n",
		},
		{
			name:  "indented_cut_directive",
			input: "[f.go#ABCD]\nPUT 1.=2:\n+line1\n  CUT 3.=4 @reg\n",
		},
		{
			name:  "indented_rem_directive",
			input: "[f.go#ABCD]\nPUT 1.=2:\n+line1\n  REM\n",
		},
		{
			name:  "indented_mv_directive",
			input: "[f.go#ABCD]\nPUT 1.=2:\n+line1\n  MV moved.go\n",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParsePatch(tc.input)
			var pErr *ParseError
			if !errors.As(err, &pErr) || pErr.Code != "HEADER_SHAPED_BODY" {
				t.Fatalf("expected ParseError HEADER_SHAPED_BODY for %q, got %v", tc.input, err)
			}
		})
	}

	t.Run("plus_prefixed_indented_header_allowed_verbatim", func(t *testing.T) {
		t.Parallel()
		p, err := ParsePatch("[f.go#ABCD]\nPUT 1.=2:\n+  PUT 3.=4:\n+  [other.go#1234]\n")
		if err != nil {
			t.Fatalf("expected '+'-prefixed indented header-like lines to parse verbatim, got %v", err)
		}
		want := []string{"  PUT 3.=4:", "  [other.go#1234]"}
		if !slices.Equal(p.Sections[0].Ops[0].Lines, want) {
			t.Fatalf("got lines %#v, want %#v", p.Sections[0].Ops[0].Lines, want)
		}
	})

	t.Run("indented_normal_bare_body_still_autopiped", func(t *testing.T) {
		t.Parallel()
		p, err := ParsePatch("[f.go#ABCD]\nPUT 1.=2:\n  return x + 1\n")
		if err != nil {
			t.Fatalf("expected normal indented bare body line to auto-pipe, got %v", err)
		}
		if !slices.Equal(p.Sections[0].Ops[0].Lines, []string{"  return x + 1"}) || len(p.Warnings) == 0 {
			t.Fatalf("got lines=%#v warns=%v", p.Sections[0].Ops[0].Lines, p.Warnings)
		}
	})
}
