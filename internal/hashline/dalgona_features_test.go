package hashline

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestMixedLineEndingsPreservedPerLine(t *testing.T) {
	t.Parallel()

	// Mixed LF/CRLF file where line 1 is CRLF, line 2 is LF, line 3 is CRLF, line 4 is LF.
	orig := "line1\r\nline2\nline3\r\nline4\n"
	fs := newMemFileIO(map[string]string{
		"mixed.txt": orig,
	})
	store := NewEditStore()
	tag := store.RecordSnapshot("/mixed.txt", orig, nil)

	patch := "[mixed.txt#" + tag + "]\nPUT 2:\n+line2_updated\n"
	if _, err := store.Apply(context.Background(), patch, fs); err != nil {
		t.Fatalf("Apply failed: %v", err)
	}

	got, _ := fs.get("mixed.txt")
	want := "line1\r\nline2_updated\nline3\r\nline4\n"
	if got != want {
		t.Fatalf("mixed EOL corrupted:\ngot:  %q\nwant: %q", got, want)
	}
}

func TestMixedLineEndingsSingleCRLFInLFFileDoesNotConvertWholeFile(t *testing.T) {
	t.Parallel()

	// Previously, a single \r\n anywhere in the file rewrote every line to CRLF.
	orig := "a\nb\nc\r\nd\ne\n"
	fs := newMemFileIO(map[string]string{
		"mostly_lf.txt": orig,
	})
	store := NewEditStore()
	tag := store.RecordSnapshot("/mostly_lf.txt", orig, nil)

	patch := "[mostly_lf.txt#" + tag + "]\nPUT 5:\n+e_new\nPUT >$:\n+f_new\n"
	if _, err := store.Apply(context.Background(), patch, fs); err != nil {
		t.Fatalf("Apply failed: %v", err)
	}

	got, _ := fs.get("mostly_lf.txt")
	want := "a\nb\nc\r\nd\ne_new\nf_new\n"
	if got != want {
		t.Fatalf("single CRLF converted LF file:\ngot:  %q\nwant: %q", got, want)
	}
}

func TestMixedLineEndingsNoTrailingNewlineAndAppend(t *testing.T) {
	t.Parallel()

	orig := "first\r\nsecond\nthird"
	fs := newMemFileIO(map[string]string{
		"notrail.txt": orig,
	})
	store := NewEditStore()
	tag := store.RecordSnapshot("/notrail.txt", orig, nil)

	patch := "[notrail.txt#" + tag + "]\nPUT 2:\n+SECOND\n"
	if _, err := store.Apply(context.Background(), patch, fs); err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	got, _ := fs.get("notrail.txt")
	want := "first\r\nSECOND\nthird"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Appending at EOF on an unterminated file separates the old last line cleanly.
	tag2 := FileHash(got)
	patch2 := "[notrail.txt#" + tag2 + "]\nPUT >$:\n+fourth\n"
	if _, err := store.Apply(context.Background(), patch2, fs); err != nil {
		t.Fatalf("Apply append failed: %v", err)
	}
	got2, _ := fs.get("notrail.txt")
	want2 := "first\r\nSECOND\nthird\nfourth"
	if got2 != want2 {
		t.Fatalf("got2 %q, want %q", got2, want2)
	}
}

func TestNULBytesRejectedInPatchAndTargetFile(t *testing.T) {
	t.Parallel()

	// 1. NUL byte in patch input fails at parse time.
	if _, err := ParsePatch("[a.txt#5BF9]\nPUT 1:\n+bad\x00line\n"); err == nil || !strings.Contains(err.Error(), "NUL_BYTE") {
		t.Fatalf("expected NUL_BYTE parse error, got %v", err)
	}

	// 2. NUL byte in target file fails with ErrBinaryFile without modifying disk.
	binContent := "hello\x00world\n"
	fs := newMemFileIO(map[string]string{
		"bin.dat": binContent,
	})
	store := NewEditStore()
	tag := FileHash(binContent)

	_, err := store.Apply(context.Background(), "[bin.dat#"+tag+"]\nPUT 1:\n+text\n", fs)
	if !errors.Is(err, ErrBinaryFile) {
		t.Fatalf("expected ErrBinaryFile, got %v", err)
	}
	after, _ := fs.get("bin.dat")
	if after != binContent {
		t.Fatalf("binary file was unexpectedly modified")
	}
}

func TestNewFileTransactionWithExistingEditAndCutPaste(t *testing.T) {
	t.Parallel()

	orig := "package app\n\nfunc Main() {}\n\nfunc Helper() int {\n\treturn 42\n}\n"
	fs := newMemFileIO(map[string]string{
		"main.go": orig,
	})
	store := NewEditStore()
	tag := store.RecordSnapshot("/main.go", orig, nil)

	// Single atomic edit call: cut Helper from main.go and create helper.go with #NEW.
	patch := "[main.go#" + tag + "]\n" +
		"CUT 5* @helper\n" +
		"\n" +
		"[sub/helper.go#NEW]\n" +
		"PUT >$:\n" +
		"+package app\n" +
		"+\n" +
		"PUT >$ @helper\n"

	res, err := store.Apply(context.Background(), patch, fs)
	if err != nil {
		t.Fatalf("Apply with #NEW failed: %v", err)
	}

	gotHelper, ok := fs.get("sub/helper.go")
	if !ok {
		t.Fatalf("expected sub/helper.go to be created")
	}
	wantHelper := "package app\n\nfunc Helper() int {\n\treturn 42\n}\n"
	if gotHelper != wantHelper {
		t.Fatalf("sub/helper.go = %q, want %q", gotHelper, wantHelper)
	}

	// FileChange must mark the new file as Created=true for live diff rendering.
	foundCreated := false
	for _, ch := range res.Changes {
		if ch.DisplayPath == "sub/helper.go" && ch.Created {
			foundCreated = true
		}
	}
	if !foundCreated {
		t.Fatalf("expected FileChange with Created=true for sub/helper.go, got %+v", res.Changes)
	}

	// Newly created file should be immediately editable without a separate read_file call.
	newTag := res.SectionTags["/sub/helper.go"]
	if newTag == "" {
		t.Fatalf("missing SectionTags entry for /sub/helper.go")
	}
	followUp := "[sub/helper.go#" + newTag + "]\nPUT 4:\n+\treturn 99\n"
	if _, err := store.Apply(context.Background(), followUp, fs); err != nil {
		t.Fatalf("follow-up edit on #NEW file failed: %v", err)
	}
	gotHelper2, _ := fs.get("sub/helper.go")
	if !strings.Contains(gotHelper2, "return 99") {
		t.Fatalf("follow-up edit not applied: %q", gotHelper2)
	}
}

func TestNewFileRejectsExistingFileAndInvalidOps(t *testing.T) {
	t.Parallel()

	// Rejects invalid ops under #NEW.
	for _, bad := range []string{
		"[fresh.go#NEW]\nPUT 1:\n+x\n",
		"[fresh.go#NEW]\nREM\n",
		"[fresh.go#NEW]\nMV other.go\n",
		"[fresh.go#NEW]\nCUT 1\n",
	} {
		if _, err := ParsePatch(bad); err == nil || !strings.Contains(err.Error(), "NEW_FILE_INVALID_OP") {
			t.Fatalf("expected NEW_FILE_INVALID_OP for %q, got %v", bad, err)
		}
	}

	// Rejects creating a file that already exists on disk.
	fs := newMemFileIO(map[string]string{
		"exists.txt": "original\n",
	})
	store := NewEditStore()
	_, err := store.Apply(context.Background(), "[exists.txt#NEW]\nPUT >$:\n+overwrite\n", fs)
	if !errors.Is(err, ErrFileExists) {
		t.Fatalf("expected ErrFileExists, got %v", err)
	}
	after, _ := fs.get("exists.txt")
	if after != "original\n" {
		t.Fatalf("existing file was overwritten: %q", after)
	}

	// Allows REM + #NEW recreate in the same transaction.
	tag := store.RecordSnapshot("/exists.txt", "original\n", nil)
	recreate := "[exists.txt#" + tag + "]\nREM\n\n[exists.txt#NEW]\nPUT >$:\n+recreated\n"
	if _, err := store.Apply(context.Background(), recreate, fs); err != nil {
		t.Fatalf("REM + #NEW recreate failed: %v", err)
	}
	after2, _ := fs.get("exists.txt")
	if after2 != "recreated\n" {
		t.Fatalf("recreated content = %q, want %q", after2, "recreated\n")
	}
}

func TestReplacedBoundarySummaryBalanceWarningAndStructBlock(t *testing.T) {
	t.Parallel()

	src := strings.Join([]string{
		"package demo",
		"",
		"import (",
		"\t\"fmt\"",
		"\t\"os\"",
		")",
		"",
		"type Config struct {",
		"\tHost string",
		"\tPort int",
		"}",
		"",
		"func Run() { fmt.Println(os.Args) }",
		"",
	}, "\n")

	fs := newMemFileIO(map[string]string{"app.go": src})
	store := NewEditStore()
	tag := store.RecordSnapshot("/app.go", src, nil)

	// 1. Inclusive end-line off-by-one: dropping line 6 ')' emits both - replaced summary and BOUNDARY WARNING.
	badPatch := "[app.go#" + tag + "]\nPUT 4.=6:\n+\t\"fmt\"\n+\t\"strings\"\n"
	res, err := store.Apply(context.Background(), badPatch, fs)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if !strings.Contains(res.Output, `- replaced 4..6 (4: "\"fmt\"" .. 6: ")")`) {
		t.Fatalf("missing replaced boundary summary in output:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "[BOUNDARY WARNING:") {
		t.Fatalf("missing BOUNDARY WARNING when dropping closing ')':\n%s", res.Output)
	}

	// 2. PUT N*: replaces entire Go struct TypeSpec/GenDecl cleanly without off-by-one.
	fs2 := newMemFileIO(map[string]string{"app.go": src})
	store2 := NewEditStore()
	tag2 := store2.RecordSnapshot("/app.go", src, nil)
	blockPatch := "[app.go#" + tag2 + "]\nPUT 8*:\n+type Config struct {\n+\tHost string\n+\tPort int\n+\tTLS  bool\n+}\n"
	res2, err := store2.Apply(context.Background(), blockPatch, fs2)
	if err != nil {
		t.Fatalf("PUT 8*: failed: %v", err)
	}
	if strings.Contains(res2.Output, "[BOUNDARY WARNING:") {
		t.Fatalf("clean struct replacement should not emit BOUNDARY WARNING:\n%s", res2.Output)
	}
	got2, _ := fs2.get("app.go")
	if !strings.Contains(got2, "TLS  bool") || !strings.Contains(got2, "func Run()") {
		t.Fatalf("struct block edit corrupted file:\n%s", got2)
	}
}

func TestUnseenRevealIncludesShiftHintAfterEarlierEdit(t *testing.T) {
	t.Parallel()

	orig := "line1\nline2\nline3\nline4\nline5\nline6\n"
	fs := newMemFileIO(map[string]string{"shift.txt": orig})
	store := NewEditStore()
	tag := store.RecordSnapshot("/shift.txt", orig, nil)

	// Edit line 1 inserting 2 extra lines -> lines 2..6 shift down by +2 and become unseen.
	res1, err := store.Apply(context.Background(), "[shift.txt#"+tag+"]\nPUT 1:\n+new1a\n+new1b\n+new1c\n", fs)
	if err != nil {
		t.Fatalf("first edit failed: %v", err)
	}
	tag2 := res1.SectionTags["/shift.txt"]

	// Editing shifted line 8 triggers UnseenLinesError with +2 shift hint and inline reveal.
	_, err = store.Apply(context.Background(), "[shift.txt#"+tag2+"]\nPUT 8:\n+edited\n", fs)
	if !errors.Is(err, ErrUnseenLines) {
		t.Fatalf("expected ErrUnseenLines, got %v", err)
	}
	if !strings.Contains(err.Error(), "shifted by +2") {
		t.Fatalf("expected uniform shift hint (+2) in unseen error:\n%s", err.Error())
	}
}

func TestResolveGoBlockFromDocComment(t *testing.T) {
	t.Parallel()

	src := strings.Join([]string{
		"package demo",
		"",
		"// Greet returns a greeting.",
		"// Second doc line.",
		"func Greet(name string) string {",
		"\treturn \"hi \" + name",
		"}",
		"",
		"func Keep() {}",
		"",
	}, "\n")

	fs := newMemFileIO(map[string]string{"greet.go": src})
	store := NewEditStore()
	tag := store.RecordSnapshot("/greet.go", src, nil)

	// Anchoring PUT 3*: on the leading doc comment line must replace doc comment + FuncDecl cleanly.
	patch := "[greet.go#" + tag + "]\nPUT 3*:\n+// Greet formats a friendly greeting.\n+func Greet(name string) string {\n+\treturn \"hello \" + name\n+}\n"
	res, err := store.Apply(context.Background(), patch, fs)
	if err != nil {
		t.Fatalf("PUT 3*: from doc comment failed: %v", err)
	}
	if strings.Contains(res.Output, "[BOUNDARY WARNING:") {
		t.Fatalf("unexpected boundary warning:\n%s", res.Output)
	}
	got, _ := fs.get("greet.go")
	if strings.Contains(got, "Second doc line") || !strings.Contains(got, "hello ") || !strings.Contains(got, "func Keep() {}") {
		t.Fatalf("unexpected file after doc-comment block replace:\n%s", got)
	}
}

func TestBoundaryWarningBlockHintAndDroppedLineSummaries(t *testing.T) {
	t.Parallel()

	goodA := "package demo\n\nfunc A() int {\n\treturn 1\n}\n"
	goodB := strings.Join([]string{
		"package demo",
		"",
		"type Cfg struct { Shield bool; Tunnel string }",
		"",
		"func Patch(c *Cfg, shield *bool, tun *string) {",
		"\tif tun != nil {",
		"\t\tc.Tunnel = *tun",
		"\t}",
		"\tif shield != nil {",
		"\t\tc.Shield = *shield",
		"\t}",
		"}",
		"",
	}, "\n")

	// 1. Syntax-breaking range edit writes normally (non-blocking omp/dalgona style)
	//    and surfaces concrete parser detail + PUT 6*: enclosing block hint in [BOUNDARY WARNING].
	fs := newMemFileIO(map[string]string{
		"a.go": goodA,
		"b.go": goodB,
	})
	store := NewEditStore()
	tagA := store.RecordSnapshot("/a.go", goodA, nil)
	tagB := store.RecordSnapshot("/b.go", goodB, nil)

	brokenBatch := "[a.go#" + tagA + "]\nPUT 4:\n+\treturn 2\n\n" +
		"[b.go#" + tagB + "]\nPUT 6.=8:\n+\tif tun != nil {\n+\t\tc.Tunnel = *tun\n" // dropped closing '}' on line 8
	warnRes, err := store.Apply(context.Background(), brokenBatch, fs)
	if err != nil {
		t.Fatalf("syntax-breaking edit should write with warning instead of blocking, got err: %v", err)
	}
	if !strings.Contains(warnRes.Output, "[BOUNDARY WARNING:") || !strings.Contains(warnRes.Output, "PUT 6*:") {
		t.Fatalf("expected [BOUNDARY WARNING] with PUT 6*: hint in output:\n%s", warnRes.Output)
	}
	afterA, _ := fs.get("a.go")
	afterB, _ := fs.get("b.go")
	if !strings.Contains(afterA, "return 2") || afterB == goodB {
		t.Fatalf("expected both files to be written in non-blocking mode:\na.go=%q\nb.go=%q", afterA, afterB)
	}

	// 2. Silent semantic deletion (dropping c.Shield = *shield while keeping valid syntax)
	//    MUST surface "- dropped 10 (boundary): ..." in the edit output.
	fs2 := newMemFileIO(map[string]string{"b.go": goodB})
	store2 := NewEditStore()
	tagB2 := store2.RecordSnapshot("/b.go", goodB, nil)
	silentDrop := "[b.go#" + tagB2 + "]\nPUT 8.=10:\n+\t}\n+\tif shield != nil {\n"
	res, err := store2.Apply(context.Background(), silentDrop, fs2)
	if err != nil {
		t.Fatalf("syntactically valid edit unexpectedly failed: %v", err)
	}
	if !strings.Contains(res.Output, `- dropped 10 (boundary): "c.Shield = *shield"`) {
		t.Fatalf("missing silent-deletion dropped-line summary in output:\n%s", res.Output)
	}
}
