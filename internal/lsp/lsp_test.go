package lsp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func mockServerSpec(name string, exts, markers []string, extraEnv ...string) ServerSpec {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	env := append([]string{"GO_WANT_MOCK_LSP=1"}, extraEnv...)
	return ServerSpec{
		Name:          name,
		Command:       exe,
		Args:          []string{"-test.run=^TestHelperProcessDoNotRun$"},
		Extensions:    exts,
		RootMarkers:   markers,
		DefaultLangID: "mock",
		Env:           env,
	}
}

func TestResolveSymbolUTF16(t *testing.T) {
	t.Parallel()

	// Property: UTF-16 offset counts BMP runes (incl. Korean) as 1 unit and
	// supplementary plane runes (emoji U+1F680) as 2 surrogate units.
	// Fault detected: returning UTF-8 byte offsets or Go rune counts instead of UTF-16 units.
	cases := []struct {
		name       string
		line       string
		symbolSpec string
		wantCol    int
		wantErr    bool
	}{
		{
			name: "korean and surrogate emoji before second occurrence",
			// "const msg = \"한글 🚀\"; target := target + 1"
			// Manually count UTF-16 code units before 2nd "target":
			// `const msg = "` = 13
			// `한` (1) + `글` (1) + ` ` (1) + `🚀` (2) = 5 -> 18
			// `"; ` = 3 -> 21 (1st target starts at 21)
			// `target := ` = 10 -> 31 (2nd target starts at 31)
			line:       `const msg = "한글 🚀"; target := target + 1`,
			symbolSpec: "target#2",
			wantCol:    31,
		},
		{
			name:       "korean and emoji before first occurrence",
			line:       `// 한글 🚀 foo(bar)`,
			symbolSpec: "foo",
			// `// ` (3) + `한` (1) + `글` (1) + ` ` (1) + `🚀` (2) + ` ` (1) = 9
			wantCol: 9,
		},
		{
			name:       "greedy hash prefix #priv#2",
			line:       `this.#priv = other.#priv`,
			symbolSpec: "#priv#2",
			// `this.#priv = other.` = 19
			wantCol: 19,
		},
		{
			name:       "occurrence zero rejected",
			line:       `foo bar`,
			symbolSpec: "foo#0",
			wantErr:    true,
		},
		{
			name:       "identifier boundary skips superstrings",
			line:       `foobar _foo barfoo $foo foo_1 foo`,
			symbolSpec: "foo",
			// `foobar _foo barfoo $foo foo_1 ` = 30
			wantCol: 30,
		},
		{
			name:       "non-identifier symbol matches without identifier boundaries",
			line:       `a->b->c`,
			symbolSpec: "->#2",
			wantCol:    4,
		},
		{
			name:       "exact case preferred over case-insensitive",
			line:       `Foo foo FOO`,
			symbolSpec: "foo",
			wantCol:    4,
		},
		{
			name:       "case-insensitive fallback when exact absent",
			line:       `🚀 MyHandler(ctx)`,
			symbolSpec: "myhandler",
			// `🚀` (2) + ` ` (1) = 3
			wantCol: 3,
		},
		{
			name:       "empty symbol returns first non-whitespace UTF-16 column",
			line:       "\t  \u3000func main()",
			symbolSpec: "",
			// `\t` (1) + `  ` (2) + `\u3000` (1) = 4
			wantCol: 4,
		},
		{
			name:       "empty symbol on blank line returns 0",
			line:       "   \t  ",
			symbolSpec: "",
			wantCol:    0,
		},
		{
			name:       "missing occurrence returns error",
			line:       "alpha beta",
			symbolSpec: "alpha#2",
			wantErr:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveSymbolUTF16(tc.line, tc.symbolSpec)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for (%q, %q), got col=%d", tc.line, tc.symbolSpec, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantCol {
				t.Fatalf("ResolveSymbolUTF16(%q, %q) = %d, want %d", tc.line, tc.symbolSpec, got, tc.wantCol)
			}
		})
	}
}

func TestFindSymbolInFile(t *testing.T) {
	t.Parallel()

	content := strings.Join([]string{
		"package demo",
		"// 한글 🚀 target one",
		"func run() {",
		"\t🚀 target := 42",
		"}",
	}, "\n")

	line1, col, err := FindSymbolInFile(content, "target#2")
	if err != nil {
		t.Fatalf("FindSymbolInFile failed: %v", err)
	}
	// Line 4: `\t` (1) + `🚀` (2) + ` ` (1) = 4
	if line1 != 4 || col != 4 {
		t.Fatalf("FindSymbolInFile(target#2) = (%d, %d), want (4, 4)", line1, col)
	}

	// Case-insensitive fallback across file.
	line1, col, err = FindSymbolInFile(content, "RUN")
	if err != nil {
		t.Fatalf("FindSymbolInFile case-insensitive failed: %v", err)
	}
	if line1 != 3 || col != 5 {
		t.Fatalf("FindSymbolInFile(RUN) = (%d, %d), want (3, 5)", line1, col)
	}
}

func TestDiagnosticsLedgerInvariants(t *testing.T) {
	t.Parallel()

	ledger := NewDiagnosticsLedger()
	abs := filepath.Join(t.TempDir(), "main.go")
	rel := "main.go"

	// Format check with and without source/code.
	dFull := Diagnostic{FilePath: abs, RelPath: rel, Line: 10, Column: 5, Severity: SeverityError, Source: "gopls", Code: "UndeclaredName", Message: "undefined: x"}
	if got := FormatDiagnostic(dFull, rel); got != "main.go:10:5 [error] [gopls] undefined: x (UndeclaredName)" {
		t.Fatalf("unexpected full format: %q", got)
	}
	dMinimal := Diagnostic{FilePath: abs, RelPath: rel, Line: 3, Column: 1, Severity: SeverityWarning, Message: "unused value"}
	if got := FormatDiagnostic(dMinimal, rel); got != "main.go:3:1 [warning] unused value" {
		t.Fatalf("unexpected minimal format: %q", got)
	}

	// 1. First pass emits fresh diagnostic.
	fresh1 := ledger.Filter(abs, rel, []Diagnostic{dFull})
	if len(fresh1) != 1 {
		t.Fatalf("first filter returned %d diagnostics, want 1", len(fresh1))
	}

	// 2. Identical error shifted to line 25 MUST NOT re-emit (location prefix stripped).
	dShifted := dFull
	dShifted.Line = 25
	dShifted.Column = 9
	fresh2 := ledger.Filter(abs, rel, []Diagnostic{dShifted})
	if len(fresh2) != 0 {
		t.Fatalf("shifted known diagnostic should be suppressed, got %d", len(fresh2))
	}

	// 3. Clearing all errors removes file state so re-introducing the same error reports it again!
	fresh3 := ledger.Filter(abs, rel, nil)
	if len(fresh3) != 0 {
		t.Fatalf("empty pass returned %d, want 0", len(fresh3))
	}
	fresh4 := ledger.Filter(abs, rel, []Diagnostic{dFull})
	if len(fresh4) != 1 {
		t.Fatalf("reintroduced diagnostic after clear was not reported, got %d", len(fresh4))
	}

	// 4. Sort order (severity asc, line asc, col asc, message asc) and MaxInlineDiagnostics (20) cap.
	ledger.Clear()
	bulk := make([]Diagnostic, 0, 30)
	// Insert warnings first, then errors in reverse line order to verify sorting before capping.
	for i := range 10 {
		bulk = append(bulk, Diagnostic{
			FilePath: abs, RelPath: rel, Line: i + 1, Column: 1,
			Severity: SeverityWarning, Source: "mock", Message: fmt.Sprintf("warn %02d", i),
		})
	}
	for i := 19; i >= 0; i-- {
		bulk = append(bulk, Diagnostic{
			FilePath: abs, RelPath: rel, Line: i + 1, Column: 1,
			Severity: SeverityError, Source: "mock", Message: fmt.Sprintf("err %02d", i),
		})
	}
	capped := ledger.Filter(abs, rel, bulk)
	if len(capped) != MaxInlineDiagnostics {
		t.Fatalf("capped len = %d, want %d", len(capped), MaxInlineDiagnostics)
	}
	for i, d := range capped {
		if d.Severity != SeverityError {
			t.Fatalf("capped[%d] severity = %v, want error", i, d.Severity)
		}
		if d.Line != i+1 {
			t.Fatalf("capped[%d] line = %d, want %d", i, d.Line, i+1)
		}
	}
}

func TestGoParserZeroMSFallbackWithoutGopls(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	goFile := filepath.Join(root, "broken.go")
	brokenSrc := "package main\n\nfunc main() {\n\tfmt.Println(\"unterminated\n}\n"
	if err := os.WriteFile(goFile, []byte(brokenSrc), 0o600); err != nil {
		t.Fatalf("write go file: %v", err)
	}

	// Force LookPath to fail for all binaries so gopls is guaranteed unavailable.
	pool := NewPool(WithLookPath(func(string) (string, error) {
		return "", exec.ErrNotFound
	}))
	defer func() { _ = pool.Close() }()

	start := time.Now()
	diags, err := pool.PostEditDiagnostics(context.Background(), root, goFile, brokenSrc)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("PostEditDiagnostics returned error: %v", err)
	}
	if len(diags) == 0 {
		t.Fatalf("expected go/parser syntax diagnostics without gopls, got none")
	}
	if diags[0].Source != "go/parser" || diags[0].Severity != SeverityError {
		t.Fatalf("unexpected diagnostic metadata: %+v", diags[0])
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("go/parser fallback took %v, expected near-0ms", elapsed)
	}

	// Second identical edit is deduplicated by DiagnosticsLedger.
	diags2, err := pool.PostEditDiagnostics(context.Background(), root, goFile, brokenSrc)
	if err != nil {
		t.Fatalf("second PostEditDiagnostics error: %v", err)
	}
	if len(diags2) != 0 {
		t.Fatalf("expected 0 fresh diagnostics on unchanged broken file, got %d", len(diags2))
	}

	// Execute(diagnostics) still reports current syntax errors even without gopls.
	resp, err := pool.Execute(context.Background(), root, Request{
		Action: "diagnostics",
		Path:   "broken.go",
	})
	if err != nil {
		t.Fatalf("Execute diagnostics error: %v", err)
	}
	if len(resp.Diagnostics) == 0 {
		t.Fatalf("expected diagnostics from Execute without gopls")
	}
	if strings.Contains(resp.Text, "\u2014") {
		t.Fatalf("em-dash found in output: %q", resp.Text)
	}
}

func TestServerSpecsAndRootDetector(t *testing.T) {
	t.Parallel()

	specs := DefaultServerSpecs()
	checkServerSpecs(t, specs)

	checkLangIDs(t)

	checkProjectRoot(t)

	checkPyrightFallback(t, specs)
}

func checkServerSpecs(t *testing.T, specs []ServerSpec) {
	t.Helper()
	wantNames := map[string]bool{
		"gopls":                      false,
		"typescript-language-server": false,
		"rust-analyzer":              false,
		"pyright-langserver":         false,
		"clangd":                     false,
	}
	for _, s := range specs {
		if _, ok := wantNames[s.Name]; ok {
			wantNames[s.Name] = true
		}
		if s.Name == "pyright-langserver" && s.FallbackCommand != "basedpyright-langserver" {
			t.Fatalf("pyright fallback = %q, want basedpyright-langserver", s.FallbackCommand)
		}
	}
	for name, seen := range wantNames {
		if !seen {
			t.Fatalf("missing built-in server spec %q", name)
		}
	}
}

func checkLangIDs(t *testing.T) {
	t.Helper()
	pool := NewPool()
	defer func() { _ = pool.Close() }()
	langCases := map[string]string{
		"a.go":  "go",
		"a.ts":  "typescript",
		"a.tsx": "typescriptreact",
		"a.js":  "javascript",
		"a.jsx": "javascriptreact",
		"a.rs":  "rust",
		"a.py":  "python",
		"a.c":   "c",
		"a.cpp": "cpp",
		"a.hpp": "cpp",
	}
	for file, wantLang := range langCases {
		_, lang, ok := pool.MatchSpec(file)
		if !ok || lang != wantLang {
			t.Fatalf("MatchSpec(%q) = (%q, %v), want (%q, true)", file, lang, ok, wantLang)
		}
	}
}

func checkProjectRoot(t *testing.T) {
	t.Helper()
	ws := t.TempDir()
	nestedMod := filepath.Join(ws, "services", "api")
	deepDir := filepath.Join(nestedMod, "internal", "handler")
	if err := os.MkdirAll(deepDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nestedMod, "go.mod"), []byte("module api\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	gotRoot := FindProjectRoot(filepath.Join(deepDir, "main.go"), ws, []string{"go.mod"})
	if gotRoot != nestedMod {
		t.Fatalf("FindProjectRoot = %q, want %q", gotRoot, nestedMod)
	}
	otherDir := filepath.Join(ws, "orphan", "sub")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	gotDefault := FindProjectRoot(filepath.Join(otherDir, "main.go"), ws, []string{"go.mod"})
	if gotDefault != ws {
		t.Fatalf("FindProjectRoot fallback = %q, want %q", gotDefault, ws)
	}
}

func checkPyrightFallback(t *testing.T, specs []ServerSpec) {
	t.Helper()
	var pySpec ServerSpec
	for _, s := range specs {
		if s.Name == "pyright-langserver" {
			pySpec = s
		}
	}
	bin, args, ok := resolveSpecBinary(pySpec, func(name string) (string, error) {
		if name == "basedpyright-langserver" {
			return "/usr/local/bin/basedpyright-langserver", nil
		}
		return "", exec.ErrNotFound
	})
	if !ok || bin != "/usr/local/bin/basedpyright-langserver" || len(args) != 1 || args[0] != "--stdio" {
		t.Fatalf("pyright fallback resolve = (%q, %v, %v)", bin, args, ok)
	}
}

func TestURIConversion(t *testing.T) {
	t.Parallel()

	unixPath := "/tmp/my workspace/한글 file.go"
	unixURI := PathToURI(unixPath)
	if !strings.HasPrefix(unixURI, "file:///tmp/my%20workspace/") {
		t.Fatalf("unexpected unix URI: %q", unixURI)
	}
	roundTrip, err := URIToPath(unixURI)
	if err != nil || roundTrip != unixPath {
		t.Fatalf("URIToPath(%q) = (%q, %v), want (%q, nil)", unixURI, roundTrip, err, unixPath)
	}

	winURI := PathToURI(`c:\Users\dev name\main.go`)
	if winURI != "file:///C:/Users/dev%20name/main.go" {
		t.Fatalf("PathToURI(windows) = %q, want %q", winURI, "file:///C:/Users/dev%20name/main.go")
	}
	winDecoded, err := URIToPath("file:///c%3A/Users/dev%20name/main.go")
	if err != nil || winDecoded != "C:/Users/dev name/main.go" {
		t.Fatalf("URIToPath(windows) = (%q, %v), want (%q, nil)", winDecoded, err, "C:/Users/dev name/main.go")
	}

	if _, err := URIToPath("https://example.com/file.go"); err == nil {
		t.Fatalf("expected error for non-file URI scheme")
	}
}

func TestJSONRPCFraming(t *testing.T) {
	t.Parallel()

	// Multi-byte UTF-8 payload (Korean + emoji) with case-insensitive header and extra Content-Type.
	payload := []byte(`{"jsonrpc":"2.0","method":"test","params":{"text":"한글 🚀"}}`)
	raw := fmt.Sprintf("Content-Type: application/vscode-jsonrpc; charset=utf-8\r\ncontent-length: %d\r\n\r\n%s", len(payload), payload)
	got, err := readFrame(bufio.NewReader(strings.NewReader(raw)))
	if err != nil {
		t.Fatalf("readFrame failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("readFrame = %q, want %q", got, payload)
	}

	huge := fmt.Sprintf("Content-Length: %d\r\n\r\n{}", maxFrameSize+1)
	if _, err := readFrame(bufio.NewReader(strings.NewReader(huge))); err == nil {
		t.Fatalf("expected oversized frame to be rejected")
	}

	missing := "Content-Type: application/json\r\n\r\n{}"
	if _, err := readFrame(bufio.NewReader(strings.NewReader(missing))); err == nil {
		t.Fatalf("expected missing Content-Length to be rejected")
	}
}

func checkMockDiagFresh(t *testing.T, ctx context.Context, pool *Pool, root, filePath, initial string) {
	t.Helper()
	diags1, err := pool.PostEditDiagnostics(ctx, root, filePath, initial)
	if err != nil {
		t.Fatalf("PostEditDiagnostics #1 error: %v", err)
	}
	if len(diags1) != 1 || diags1[0].Message != "first error" || diags1[0].Code != "E100" {
		t.Fatalf("unexpected diagnostics #1: %+v", diags1)
	}
	active := pool.ActiveServers()
	if len(active) != 1 || !active[0].Running || active[0].Name != "mock-lsp" || active[0].PID <= 0 {
		t.Fatalf("unexpected ActiveServers: %+v", active)
	}
}

func checkMockDiagLedger(t *testing.T, ctx context.Context, pool *Pool, root, filePath, initial string) {
	t.Helper()
	diags2, err := pool.PostEditDiagnostics(ctx, root, filePath, initial)
	if err != nil {
		t.Fatalf("PostEditDiagnostics #2 error: %v", err)
	}
	if len(diags2) != 0 {
		t.Fatalf("expected 0 fresh diagnostics on repeat, got %+v", diags2)
	}
	clean := strings.ReplaceAll(initial, "// DIAG_ERR:first error", "")
	diags3, err := pool.PostEditDiagnostics(ctx, root, filePath, clean)
	if err != nil || len(diags3) != 0 {
		t.Fatalf("expected 0 diagnostics after fix, got (%+v, %v)", diags3, err)
	}
	diags4, err := pool.PostEditDiagnostics(ctx, root, filePath, initial)
	if err != nil || len(diags4) != 1 {
		t.Fatalf("expected reintroduced error to report again, got (%+v, %v)", diags4, err)
	}
}

func checkMockBulkDiagnostics(t *testing.T, ctx context.Context, pool *Pool, root, filePath, initial string) {
	t.Helper()
	diagsBulk, err := pool.PostEditDiagnostics(ctx, root, filePath, "// DIAG_BULK:30\n")
	if err != nil {
		t.Fatalf("PostEditDiagnostics bulk error: %v", err)
	}
	if len(diagsBulk) != MaxInlineDiagnostics {
		t.Fatalf("bulk diagnostics len = %d, want %d", len(diagsBulk), MaxInlineDiagnostics)
	}
	if err := os.WriteFile(filePath, []byte(initial), 0o600); err != nil {
		t.Fatalf("restore sample: %v", err)
	}
}

func checkMockDiagnosticsAction(t *testing.T, ctx context.Context, pool *Pool, root string) Response {
	t.Helper()
	resp, err := pool.Execute(ctx, root, Request{Action: "diagnostics", Path: "sample.mock"})
	if err != nil || len(resp.Diagnostics) != 1 {
		t.Fatalf("Execute diagnostics = (%+v, %v)", resp, err)
	}
	return resp
}

func checkMockDefinition(t *testing.T, ctx context.Context, pool *Pool, root string) Response {
	t.Helper()
	resp, err := pool.Execute(ctx, root, Request{Action: "definition", Path: "sample.mock", Line: 2, Symbol: "alpha#2"})
	if err != nil || len(resp.Locations) != 1 || resp.Locations[0].Line != 2 || resp.Locations[0].Column != 6 {
		t.Fatalf("Execute definition = (%+v, %v)", resp, err)
	}
	return resp
}

func checkMockTypeDefinition(t *testing.T, ctx context.Context, pool *Pool, root string) Response {
	t.Helper()
	resp, err := pool.Execute(ctx, root, Request{Action: "type_definition", Path: "sample.mock", Line: 2, Symbol: "alpha"})
	if err != nil || len(resp.Locations) != 1 || resp.Locations[0].Line != 3 {
		t.Fatalf("Execute type_definition = (%+v, %v)", resp, err)
	}
	return resp
}

func checkMockImplementation(t *testing.T, ctx context.Context, pool *Pool, root string) Response {
	t.Helper()
	resp, err := pool.Execute(ctx, root, Request{Action: "implementation", Path: "sample.mock", Line: 2, Symbol: "alpha"})
	if err != nil || len(resp.Locations) != 1 || resp.Locations[0].Line != 4 {
		t.Fatalf("Execute implementation = (%+v, %v)", resp, err)
	}
	return resp
}

func checkMockReferences(t *testing.T, ctx context.Context, pool *Pool, root string) Response {
	t.Helper()
	// Line 2: `const label = "한글 🚀"; alpha := alpha + 1`
	// `const label = "` (15) + `한`(1)+`글`(1)+` `(1)+`🚀`(2) = 20 + `"; `(3) = 23 (1st alpha) + `alpha := `(9) = 32 (2nd alpha)
	resp, err := pool.Execute(ctx, root, Request{Action: "references", Path: "sample.mock", Line: 2, Symbol: "alpha#2"})
	if err != nil || len(resp.Locations) != 2 {
		t.Fatalf("Execute references = (%+v, %v)", resp, err)
	}
	// Column is 1-based in FileLocation, so 0-based UTF-16 col 32 -> 1-based col 33.
	if resp.Locations[0].Line != 2 || resp.Locations[0].Column != 33 {
		t.Fatalf("references echoed pos = (%d, %d), want (2, 33)", resp.Locations[0].Line, resp.Locations[0].Column)
	}
	return resp
}

func checkMockHover(t *testing.T, ctx context.Context, pool *Pool, root string) Response {
	t.Helper()
	resp, err := pool.Execute(ctx, root, Request{Action: "hover", Path: "sample.mock", Line: 2, Symbol: "alpha#2"})
	if err != nil {
		t.Fatalf("Execute hover error: %v", err)
	}
	if !strings.Contains(resp.Hover, "한글 hover 🚀 at line=1 col=32") {
		t.Fatalf("unexpected hover text: %q", resp.Hover)
	}
	return resp
}

func checkMockSymbols(t *testing.T, ctx context.Context, pool *Pool, root string) (Response, Response) {
	t.Helper()
	docResp, err := pool.Execute(ctx, root, Request{Action: "symbols", Path: "sample.mock"})
	if err != nil || len(docResp.Symbols) != 2 || docResp.Symbols[1].ContainerName != "Greeter" {
		t.Fatalf("Execute document symbols = (%+v, %v)", docResp, err)
	}
	wsResp, err := pool.Execute(ctx, root, Request{Action: "symbols", Query: "Alpha"})
	if err != nil || len(wsResp.Symbols) != 1 || wsResp.Symbols[0].Name != "Workspace_Alpha" {
		t.Fatalf("Execute workspace symbols = (%+v, %v)", wsResp, err)
	}
	return docResp, wsResp
}

func checkMockRename(t *testing.T, ctx context.Context, pool *Pool, root, filePath string) Response {
	t.Helper()
	preview, err := pool.Execute(ctx, root, Request{Action: "rename", Path: "sample.mock", Line: 2, Symbol: "alpha#2", NewName: "beta", Apply: false})
	if err != nil || len(preview.Applied) != 0 {
		t.Fatalf("Execute rename preview = (%+v, %v)", preview, err)
	}
	applied, err := pool.Execute(ctx, root, Request{Action: "rename", Path: "sample.mock", Line: 2, Symbol: "alpha#2", NewName: "beta", Apply: true})
	if err != nil || len(applied.Applied) != 1 {
		t.Fatalf("Execute rename apply = (%+v, %v)", applied, err)
	}
	after, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("read renamed file: %v", err)
	}
	if !strings.Contains(string(after), `const label = "한글 🚀"; alpha := beta + 1`) {
		t.Fatalf("rename did not replace exact UTF-16 span on multi-byte line:\n%s", string(after))
	}
	docChanges, err := pool.Execute(ctx, root, Request{Action: "rename", Path: "sample.mock", Line: 2, Symbol: "beta", NewName: "doc_gamma", Apply: true})
	if err != nil || len(docChanges.Applied) != 1 {
		t.Fatalf("Execute rename documentChanges = (%+v, %v)", docChanges, err)
	}
	afterDoc, _ := os.ReadFile(filePath)
	if !strings.Contains(string(afterDoc), `alpha := doc_gamma + 1`) {
		t.Fatalf("documentChanges rename failed:\n%s", string(afterDoc))
	}
	return applied
}

func checkMockCodeActions(t *testing.T, ctx context.Context, pool *Pool, root, filePath string) Response {
	t.Helper()
	resp, err := pool.Execute(ctx, root, Request{Action: "code_actions", Path: "sample.mock", Line: 1, Apply: true})
	if err != nil || len(resp.CodeActions) != 1 || len(resp.Applied) != 1 {
		t.Fatalf("Execute code_actions = (%+v, %v)", resp, err)
	}
	after, _ := os.ReadFile(filePath)
	if !strings.HasPrefix(string(after), "// FIXED_BY_CODE_ACTION\n") {
		t.Fatalf("code_action edit not applied:\n%s", string(after))
	}
	return resp
}

func TestPoolMockLSPAllActionsAndDiagnostics(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "mock.root"), []byte("ok\n"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	filePath := filepath.Join(root, "sample.mock")
	initial := strings.Join([]string{
		`// 한글 🚀 header`,
		`const label = "한글 🚀"; alpha := alpha + 1 // DIAG_ERR:first error`,
		`func demo() {`,
		`    call(alpha)`,
		`}`,
	}, "\n")
	if err := os.WriteFile(filePath, []byte(initial), 0o600); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	spec := mockServerSpec("mock-lsp", []string{".mock"}, []string{"mock.root"}, "MOCK_LSP_SERVER_REQUESTS=1")
	pool := NewPool(
		WithServerSpecs(spec),
		WithDiagnosticTimeout(1500*time.Millisecond),
		WithDiagnosticSettle(80*time.Millisecond),
	)
	defer func() { _ = pool.Close() }()

	ctx := context.Background()

	checkMockDiagFresh(t, ctx, pool, root, filePath, initial)

	checkMockDiagLedger(t, ctx, pool, root, filePath, initial)

	checkMockBulkDiagnostics(t, ctx, pool, root, filePath, initial)

	// 5. Execute all 9 actions.
	diagResp := checkMockDiagnosticsAction(t, ctx, pool, root)

	defResp := checkMockDefinition(t, ctx, pool, root)

	tdefResp := checkMockTypeDefinition(t, ctx, pool, root)

	implResp := checkMockImplementation(t, ctx, pool, root)

	refResp := checkMockReferences(t, ctx, pool, root)

	hoverResp := checkMockHover(t, ctx, pool, root)

	docSymResp, wsSymResp := checkMockSymbols(t, ctx, pool, root)

	renApply := checkMockRename(t, ctx, pool, root, filePath)

	caResp := checkMockCodeActions(t, ctx, pool, root, filePath)

	// Verify zero em-dashes across all response texts.
	for _, r := range []Response{diagResp, defResp, tdefResp, implResp, refResp, hoverResp, docSymResp, wsSymResp, renApply, caResp} {
		if strings.Contains(r.Text, "\u2014") {
			t.Fatalf("em-dash found in %s response: %q", r.Action, r.Text)
		}
	}

	// Verify Close cleanly terminates subprocess.
	if err := pool.Close(); err != nil {
		t.Fatalf("Pool.Close error: %v", err)
	}
	if len(pool.ActiveServers()) != 0 {
		t.Fatalf("expected 0 active servers after Close, got %d", len(pool.ActiveServers()))
	}
}

func TestPoolDiagnosticsDebouncePullAndTimeout(t *testing.T) {
	t.Parallel()

	t.Run("settle debounce waits for wave 2", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		filePath := filepath.Join(root, "deb.mock")
		src := "// DIAG_ERR:final wave 2\n"

		pool := NewPool(
			WithServerSpecs(mockServerSpec("mock-deb", []string{".mock"}, nil, "MOCK_LSP_DEBOUNCE=1")),
			WithDiagnosticTimeout(1500*time.Millisecond),
			WithDiagnosticSettle(120*time.Millisecond),
		)
		defer func() { _ = pool.Close() }()

		diags, err := pool.PostEditDiagnostics(context.Background(), root, filePath, src)
		if err != nil {
			t.Fatalf("PostEditDiagnostics error: %v", err)
		}
		if len(diags) != 1 || diags[0].Message != "final wave 2" {
			t.Fatalf("expected wave 2 after settle debounce, got %+v", diags)
		}
	})

	t.Run("pull diagnostics via textDocument/diagnostic", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		filePath := filepath.Join(root, "pull.mock")
		src := "// DIAG_ERR:pulled error\n"

		pool := NewPool(
			WithServerSpecs(mockServerSpec("mock-pull", []string{".mock"}, nil, "MOCK_LSP_PULL=1")),
			WithDiagnosticTimeout(1000*time.Millisecond),
		)
		defer func() { _ = pool.Close() }()

		diags, err := pool.PostEditDiagnostics(context.Background(), root, filePath, src)
		if err != nil {
			t.Fatalf("PostEditDiagnostics pull error: %v", err)
		}
		if len(diags) != 1 || diags[0].Message != "pulled error" {
			t.Fatalf("expected pulled diagnostic, got %+v", diags)
		}
	})

	t.Run("timeout bounds slow diagnostics cleanly", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		filePath := filepath.Join(root, "slow.mock")
		src := "// DIAG_ERR:too late\n"

		pool := NewPool(
			WithServerSpecs(mockServerSpec("mock-slow", []string{".mock"}, nil, "MOCK_LSP_SLOW_DIAG_MS=800")),
			WithDiagnosticTimeout(150*time.Millisecond),
			WithDiagnosticSettle(50*time.Millisecond),
		)
		defer func() { _ = pool.Close() }()

		start := time.Now()
		diags, err := pool.PostEditDiagnostics(context.Background(), root, filePath, src)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("unexpected error on diagnostic timeout: %v", err)
		}
		if len(diags) != 0 {
			t.Fatalf("expected 0 diagnostics before slow push, got %+v", diags)
		}
		if elapsed > 600*time.Millisecond {
			t.Fatalf("timeout took %v, expected <= 600ms", elapsed)
		}
	})
}

func TestPoolGracefulDegradationAndValidation(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	tsFile := filepath.Join(root, "app.ts")
	if err := os.WriteFile(tsFile, []byte("const x = 1;\n"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	pool := NewPool(WithLookPath(func(string) (string, error) {
		return "", exec.ErrNotFound
	}))
	defer func() { _ = pool.Close() }()

	// Missing binary degrades silently without error.
	diags, err := pool.PostEditDiagnostics(context.Background(), root, tsFile, "const x = 1;\n")
	if err != nil || len(diags) != 0 {
		t.Fatalf("expected silent degradation, got (%+v, %v)", diags, err)
	}

	resp, err := pool.Execute(context.Background(), root, Request{
		Action: "hover",
		Path:   "app.ts",
		Line:   1,
		Symbol: "x",
	})
	if err != nil {
		t.Fatalf("expected degraded response without error, got %v", err)
	}
	if !resp.Degraded {
		t.Fatalf("expected Degraded=true when server binary missing")
	}

	if _, err := pool.Execute(context.Background(), root, Request{Action: "bogus"}); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("expected ErrUnknownAction, got %v", err)
	}
	// Missing new_name on rename rejected.
	if _, err := pool.Execute(context.Background(), root, Request{Action: "rename", Path: "app.ts", Line: 1, Symbol: "x"}); err == nil {
		t.Fatalf("expected error for missing new_name")
	}
	if _, err := pool.Execute(context.Background(), root, Request{Action: "hover", Path: "../outside.ts", Line: 1}); err == nil {
		t.Fatalf("expected error for path escaping root")
	}
}

func TestPoolConcurrentAccess(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	filePath := filepath.Join(root, "conc.mock")
	src := "const 🚀 = 1; alpha := alpha + 1\n"
	if err := os.WriteFile(filePath, []byte(src), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	pool := NewPool(
		WithServerSpecs(mockServerSpec("mock-conc", []string{".mock"}, nil, "MOCK_LSP_SERVER_REQUESTS=1")),
		WithDiagnosticTimeout(500*time.Millisecond),
		WithDiagnosticSettle(50*time.Millisecond),
	)
	defer func() { _ = pool.Close() }()

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers*3)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx := context.Background()
			if _, err := pool.PostEditDiagnostics(ctx, root, filePath, src); err != nil {
				errCh <- fmt.Errorf("worker %d PostEditDiagnostics: %w", idx, err)
				return
			}
			resp, err := pool.Execute(ctx, root, Request{
				Action: "hover",
				Path:   "conc.mock",
				Line:   1,
				Symbol: "alpha#2",
			})
			if err != nil {
				errCh <- fmt.Errorf("worker %d hover: %w", idx, err)
				return
			}
			if resp.Hover == "" {
				errCh <- fmt.Errorf("worker %d empty hover", idx)
				return
			}
			_ = pool.ActiveServers()
			if _, err := pool.ResolveSymbolUTF16(src, "alpha#2"); err != nil {
				errCh <- fmt.Errorf("worker %d resolve: %w", idx, err)
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	// Singleflight guarantees only one server instance was started for (mock-conc, root).
	active := pool.ActiveServers()
	if len(active) != 1 {
		t.Fatalf("expected exactly 1 active server after concurrent start, got %d", len(active))
	}
}

func TestClientStdoutPipeDrainOnFastExit(t *testing.T) {
	t.Parallel()

	// Property: when an LSP subprocess writes a final JSON-RPC response and exits
	// immediately, readLoop drains the buffered stdout frame cleanly without racing
	// against cmd.Wait() closing the read pipe.
	// Fault detected: cmd.StdoutPipe() closed by concurrent cmd.Wait() drops buffered
	// final frames or causes spurious read errors on fast subprocess exit.
	root := t.TempDir()
	filePath := filepath.Join(root, "fast.mock")
	src := "const alpha = 1\n"
	if err := os.WriteFile(filePath, []byte(src), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	const iterations = 8
	for i := range iterations {
		pool := NewPool(
			WithServerSpecs(mockServerSpec("mock-fast-exit", []string{".mock"}, nil, "MOCK_LSP_EXIT_AFTER_HOVER=1")),
			WithRequestTimeout(3*time.Second),
		)

		resp, err := pool.Execute(context.Background(), root, Request{
			Action: "hover",
			Path:   "fast.mock",
			Line:   1,
			Symbol: "alpha",
		})
		closeErr := pool.Close()

		if err != nil {
			t.Fatalf("iteration %d: hover failed on fast-exiting server (stdout pipe race): %v", i, err)
		}
		if !strings.Contains(resp.Hover, "한글 hover 🚀 at line=0 col=6") {
			t.Fatalf("iteration %d: unexpected hover response: %q", i, resp.Hover)
		}
		if closeErr != nil {
			t.Fatalf("iteration %d: Close returned error: %v", i, closeErr)
		}
	}
}

func TestConcurrentSyncDocumentWireOrder(t *testing.T) {
	t.Parallel()

	// Property: concurrent PostEditDiagnostics / syncDocument calls targeting the
	// same brand-new document must serialize wire notifications so textDocument/didOpen(v1)
	// strictly precedes any textDocument/didChange(v2, v3, ...) with strictly monotonic
	// versions, without blocking handleNotification on readLoop.
	// Fault detected: unlocking client.mu before conn.Notify allows goroutine B to write
	// didChange(v2) over stdin before goroutine A writes didOpen(v1).
	root := t.TempDir()
	warmupPath := filepath.Join(root, "warmup.mock")
	warmupSrc := "const warm = 1\n"
	if err := os.WriteFile(warmupPath, []byte(warmupSrc), 0o600); err != nil {
		t.Fatalf("write warmup: %v", err)
	}

	pool := NewPool(
		WithServerSpecs(mockServerSpec("mock-strict-sync", []string{".mock"}, nil, "MOCK_LSP_STRICT_SYNC=1")),
		WithDiagnosticTimeout(400*time.Millisecond),
		WithDiagnosticSettle(20*time.Millisecond),
	)
	defer func() { _ = pool.Close() }()

	ctx := context.Background()
	// Warm up the server first so concurrent workers race directly on syncDocument,
	// not on singleflight process startup.
	if _, err := pool.PostEditDiagnostics(ctx, root, warmupPath, warmupSrc); err != nil {
		t.Fatalf("warmup PostEditDiagnostics: %v", err)
	}

	const rounds = 12
	const workers = 16
	for round := range rounds {
		targetPath := filepath.Join(root, fmt.Sprintf("race_%02d.mock", round))
		initial := fmt.Sprintf("const v = %d\n", round)
		if err := os.WriteFile(targetPath, []byte(initial), 0o600); err != nil {
			t.Fatalf("write round %d file: %v", round, err)
		}

		startCh := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for w := range workers {
			wg.Add(1)
			go func(workerID int) {
				defer wg.Done()
				<-startCh
				content := fmt.Sprintf("const v = %d // worker %d DIAG_WARN:w%d\n", round, workerID, workerID)
				if _, err := pool.PostEditDiagnostics(ctx, root, targetPath, content); err != nil {
					errCh <- fmt.Errorf("round %d worker %d: %w", round, workerID, err)
				}
			}(w)
		}
		close(startCh)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	}

	// Ask the mock server for hover; in MOCK_LSP_STRICT_SYNC=1 mode, hover fails with
	// an RPC error listing every recorded wire ordering violation.
	resp, err := pool.Execute(ctx, root, Request{
		Action: "hover",
		Path:   "warmup.mock",
		Line:   1,
		Symbol: "warm",
	})
	if err != nil {
		t.Fatalf("strict sync verification failed: %v", err)
	}
	if !strings.Contains(resp.Hover, "한글 hover 🚀") {
		t.Fatalf("unexpected hover response: %q", resp.Hover)
	}
}

func TestApplyFileEditsInvalidLaterRangeLeavesFilesUnchanged(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	first := filepath.Join(root, "a.go")
	last := filepath.Join(root, "b.go")
	const original = "package old\n"
	for _, path := range []string{first, last} {
		if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	valid := TextEdit{Range: Range{Start: Position{Character: 8}, End: Position{Character: 11}}, NewText: "renamed"}
	invalid := valid
	invalid.Range.Start, invalid.Range.End = valid.Range.End, valid.Range.Start
	applied, err := NewPool().applyFileEdits(root, nil, map[string][]TextEdit{
		first: {valid},
		last:  {invalid},
	})
	if err == nil || !strings.Contains(err.Error(), "b.go") || len(applied) != 0 {
		t.Errorf("applied = %v, err = %v, want failure at b.go with no edits", applied, err)
	}
	for _, path := range []string{first, last} {
		if got, err := os.ReadFile(path); err != nil || string(got) != original {
			t.Errorf("%s after invalid edit = %q, %v, want %q", path, got, err, original)
		}
	}
}

func TestApplyFileEditsRollsBackOnConcurrentChange(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	first := filepath.Join(root, "a.go")
	second := filepath.Join(root, "b.go")
	last := filepath.Join(root, "c.go")
	const original = "package old\n"
	const concurrent = "package user\n"
	edit := TextEdit{Range: Range{Start: Position{Character: 8}, End: Position{Character: 11}}, NewText: "renamed"}
	edits := make(map[string][]TextEdit)
	for _, path := range []string{first, second, last} {
		if err := os.WriteFile(path, []byte(original), 0o700); err != nil {
			t.Fatal(err)
		}
		edits[path] = []TextEdit{edit}
	}
	pool := NewPool(WithWriteValidator(func(path string) error {
		if path == last {
			return os.WriteFile(second, []byte(concurrent), 0o600)
		}
		return nil
	}))

	applied, err := pool.applyFileEdits(root, nil, edits)
	if err == nil || !strings.Contains(err.Error(), "b.go") || len(applied) != 0 {
		t.Errorf("applied = %v, err = %v, want conflict at b.go with no edits left", applied, err)
	}
	for path, want := range map[string]string{first: original, second: concurrent, last: original} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s after conflict = %q, %v, want %q", path, got, err, want)
		}
	}
}

func TestRestoreFileEditsReportsOnlyUnrestoredPaths(t *testing.T) {
	t.Parallel()

	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	const original = "package old\n"
	const applied = "package renamed\n"
	const concurrent = "package user\n"
	var written []stagedEdit
	for _, file := range []struct{ path, content string }{{"a.go", concurrent}, {"b.go", applied}} {
		if err := root.WriteFile(file.path, []byte(file.content), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := root.Stat(file.path)
		if err != nil {
			t.Fatal(err)
		}
		written = append(written, stagedEdit{
			rel: file.path, display: file.path, before: original, after: applied, perm: info.Mode().Perm(),
		})
	}
	writeErr := errors.New("write c.go failed")
	remaining, err := restoreFileEdits(root, written, writeErr)
	if !errors.Is(err, writeErr) || !strings.Contains(err.Error(), "a.go") {
		t.Errorf("rollback error = %v, want write failure and conflicting path", err)
	}
	if len(remaining) != 1 || remaining[0] != "a.go" {
		t.Errorf("remaining = %v, want only a.go", remaining)
	}
	for path, want := range map[string]string{"a.go": concurrent, "b.go": original} {
		if got, err := root.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s after rollback = %q, %v, want %q", path, got, err, want)
		}
	}
}

func TestWorkspaceSymbolsPreferLiveRootThenProjectAndServer(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	keys := []serverKey{
		{name: "root-a", root: root},
		{name: "root-b", root: root},
		{name: "z", root: filepath.Join(root, "a")},
		{name: "a", root: filepath.Join(root, "b")},
	}
	pool := NewPool()
	for _, key := range keys {
		pool.clients[key] = &client{spec: ServerSpec{Name: key.name}, rootDir: key.root, conn: &rpcConn{}}
	}
	for _, want := range keys {
		got := pool.getOrStartForWorkspace(t.Context(), root)
		if got != pool.clients[want] {
			t.Fatalf("workspace symbols did not select %+v", want)
		}
		got.closing.Store(true)
	}
}

func TestSymlinkEscapeBlocked(t *testing.T) {
	t.Parallel()

	// Property: workspace root confinement resolves symlinks (including directory
	// symlinks, dangling symlinks, and symlink loops) and rejects any path escaping
	// root across Pool.Execute and applyFileEdits (rename/code_actions with Apply=true),
	// never reading or modifying outside files, while allowing valid in-root symlinks.
	// Fault detected: lexical-only filepath.Rel containment lets symlinks inside root
	// read or overwrite arbitrary files outside the workspace root.
	root := t.TempDir()
	outsideDir := t.TempDir()

	secretPath := filepath.Join(outsideDir, "secret.go")
	secretOriginal := "package secret\n\nfunc broken( {\n\t// OUTSIDE_SECRET_SENTINEL\n}\n"
	if err := os.WriteFile(secretPath, []byte(secretOriginal), 0o600); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}

	escapeLink := filepath.Join(root, "escape.go")
	if err := os.Symlink(secretPath, escapeLink); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable on windows: %v", err)
		}
		t.Fatalf("create escape symlink: %v", err)
	}

	dirLink := filepath.Join(root, "dirlink")
	if err := os.Symlink(outsideDir, dirLink); err != nil {
		t.Fatalf("create dir symlink: %v", err)
	}

	missingOutside := filepath.Join(outsideDir, "missing_secret.go")
	danglingLink := filepath.Join(root, "dangling.go")
	if err := os.Symlink(missingOutside, danglingLink); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}

	loopA := filepath.Join(root, "loop_a.go")
	loopB := filepath.Join(root, "loop_b.go")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatalf("create loop_a symlink: %v", err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatalf("create loop_b symlink: %v", err)
	}

	realInRoot := filepath.Join(root, "real.go")
	if err := os.WriteFile(realInRoot, []byte("package main\n\nfunc ok() {}\n"), 0o600); err != nil {
		t.Fatalf("write real.go: %v", err)
	}
	inRootLink := filepath.Join(root, "in_root_link.go")
	if err := os.Symlink(realInRoot, inRootLink); err != nil {
		t.Fatalf("create in-root symlink: %v", err)
	}

	t.Run("Pool.Execute diagnostics rejects escaping and dangling symlinks", func(t *testing.T) {
		t.Parallel()
		pool := NewPool(WithLookPath(func(string) (string, error) {
			return "", exec.ErrNotFound
		}))
		defer func() { _ = pool.Close() }()

		for _, relPath := range []string{"escape.go", filepath.Join("dirlink", "secret.go"), "dangling.go", "loop_a.go"} {
			resp, err := pool.Execute(context.Background(), root, Request{
				Action: "diagnostics",
				Path:   relPath,
			})
			if err == nil {
				t.Fatalf("Execute(diagnostics, %q) succeeded (diags=%+v), want workspace escape error", relPath, resp.Diagnostics)
			}
			if len(resp.Diagnostics) != 0 {
				t.Fatalf("Execute(diagnostics, %q) leaked diagnostics: %+v", relPath, resp.Diagnostics)
			}
		}

		// Valid in-root symlink remains allowed.
		resp, err := pool.Execute(context.Background(), root, Request{
			Action: "diagnostics",
			Path:   "in_root_link.go",
		})
		if err != nil {
			t.Fatalf("Execute(diagnostics, in_root_link.go) failed: %v", err)
		}
		if len(resp.Diagnostics) != 0 {
			t.Fatalf("expected 0 diagnostics for valid in-root symlink, got %+v", resp.Diagnostics)
		}
	})

	t.Run("applyFileEdits rejects rename and code_actions targeting escaping symlink", func(t *testing.T) {
		t.Parallel()
		validMock := filepath.Join(root, "valid.mock")
		if err := os.WriteFile(validMock, []byte("const alpha = 1\n"), 0o600); err != nil {
			t.Fatalf("write valid.mock: %v", err)
		}

		spec := mockServerSpec(
			"mock-escape-edit",
			[]string{".mock"},
			nil,
			"MOCK_LSP_EDIT_TARGET_URI="+PathToURI(escapeLink),
		)
		pool := NewPool(WithServerSpecs(spec), WithRequestTimeout(3*time.Second))
		defer func() { _ = pool.Close() }()

		ctx := context.Background()
		if _, err := pool.Execute(ctx, root, Request{
			Action:  "rename",
			Path:    "valid.mock",
			Line:    1,
			Symbol:  "alpha",
			NewName: "hacked",
			Apply:   true,
		}); err == nil {
			t.Fatalf("Execute(rename, Apply=true) targeting escaping symlink succeeded, want error")
		}

		if _, err := pool.Execute(ctx, root, Request{
			Action: "code_actions",
			Path:   "valid.mock",
			Line:   1,
			Apply:  true,
		}); err == nil {
			t.Fatalf("Execute(code_actions, Apply=true) targeting escaping symlink succeeded, want error")
		}

		gotSecret, err := os.ReadFile(secretPath)
		if err != nil {
			t.Fatalf("read outside secret: %v", err)
		}
		if string(gotSecret) != secretOriginal {
			t.Fatalf("outside secret.go was modified!\ngot:\n%s\nwant:\n%s", string(gotSecret), secretOriginal)
		}
	})

	t.Run("applyFileEdits rejects rename targeting dangling escaping symlink", func(t *testing.T) {
		t.Parallel()
		validMock := filepath.Join(root, "valid_dangling.mock")
		if err := os.WriteFile(validMock, []byte("const alpha = 1\n"), 0o600); err != nil {
			t.Fatalf("write valid_dangling.mock: %v", err)
		}

		spec := mockServerSpec(
			"mock-dangling-edit",
			[]string{".mock"},
			nil,
			"MOCK_LSP_EDIT_TARGET_URI="+PathToURI(danglingLink),
		)
		pool := NewPool(WithServerSpecs(spec), WithRequestTimeout(3*time.Second))
		defer func() { _ = pool.Close() }()

		_, err := pool.Execute(context.Background(), root, Request{
			Action:  "rename",
			Path:    "valid_dangling.mock",
			Line:    1,
			Symbol:  "alpha",
			NewName: "hacked",
			Apply:   true,
		})
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("Execute(rename, Apply=true) targeting dangling escaping symlink err=%v, want escapes workspace root", err)
		}

		if _, err := os.Lstat(missingOutside); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("outside dangling target should not exist, stat err=%v", err)
		}
	})

	t.Run("isPathWithinRoot canonical symlink matrix", func(t *testing.T) {
		t.Parallel()
		if isPathWithinRoot(root, escapeLink) {
			t.Fatalf("isPathWithinRoot allowed escaping file symlink %q", escapeLink)
		}
		if isPathWithinRoot(root, filepath.Join(dirLink, "secret.go")) {
			t.Fatalf("isPathWithinRoot allowed escaping dir symlink child")
		}
		if isPathWithinRoot(root, filepath.Join(dirLink, "nonexistent", "deep.go")) {
			t.Fatalf("isPathWithinRoot allowed non-existent child under escaping dir symlink")
		}
		if isPathWithinRoot(root, danglingLink) {
			t.Fatalf("isPathWithinRoot allowed dangling escaping symlink %q", danglingLink)
		}
		if isPathWithinRoot(root, loopA) {
			t.Fatalf("isPathWithinRoot allowed symlink loop %q", loopA)
		}
		if !isPathWithinRoot(root, inRootLink) {
			t.Fatalf("isPathWithinRoot rejected valid in-root symlink %q", inRootLink)
		}
		if !isPathWithinRoot(root, filepath.Join(root, "newdir", "nested", "newfile.go")) {
			t.Fatalf("isPathWithinRoot rejected non-existent in-root path")
		}
	})
}
