package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/hub"
)

func TestFormatRelativePathInnerAndSibling(t *testing.T) {
	t.Parallel()

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	repoA := filepath.Join(root, "webjjonku")
	repoB := filepath.Join(root, "website")
	if err := os.MkdirAll(filepath.Join(repoA, "internal", "auth"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoB, "root", "packages"), 0o755); err != nil {
		t.Fatal(err)
	}

	innerFile := filepath.Join(repoA, "internal", "auth", "oauth.go")
	siblingFile := filepath.Join(repoB, "root", "packages", "webjjonku.md")

	if got := formatRelativePath(repoA, innerFile); got != "internal/auth/oauth.go" {
		t.Errorf("inner path = %q, want internal/auth/oauth.go", got)
	}
	if got := formatRelativePath(repoA, siblingFile); got != "../website/root/packages/webjjonku.md" {
		t.Errorf("sibling path = %q, want ../website/root/packages/webjjonku.md", got)
	}
	if got := formatRelativePath(repoA, repoA); got != "." {
		t.Errorf("same dir = %q, want .", got)
	}
}

func TestLiveRendererZerologAndOhMyPiDiff(t *testing.T) {
	t.Setenv("NO_COLOR", "")

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	repoA := filepath.Join(root, "webjjonku")
	repoB := filepath.Join(root, "website")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatal(err)
	}

	noColor := false
	var buf bytes.Buffer
	r := newLiveRenderer(&buf, repoA, false, &noColor)

	// 1. VerboseOnly HTTP 200 tool call is suppressed when verbose=false.
	r.Render(hub.Event{
		Time:        time.Now(),
		Level:       "info",
		Kind:        "http",
		VerboseOnly: true,
		Method:      "POST",
		Path:        "/m/[REDACTED]/mcp",
		StatusCode:  200,
		DurationMs:  8,
		RPCMethod:   "tools/call",
	})
	if buf.Len() != 0 {
		t.Fatalf("expected VerboseOnly event suppressed when verbose=false, got:\n%s", buf.String())
	}

	// 2. OAuth 400 error is always rendered with zerolog WRN and err field.
	r.Render(hub.Event{
		Time:       time.Now(),
		Level:      "warn",
		Kind:       "http",
		Method:     "POST",
		Path:       "/oauth/authorize",
		StatusCode: 400,
		DurationMs: 2,
		Error:      "expired or invalid consent session",
	})
	if !strings.Contains(buf.String(), "WRN") || !strings.Contains(buf.String(), "expired or invalid consent session") {
		t.Fatalf("missing WRN HTTP log:\n%s", buf.String())
	}

	// 3. Tool edit event renders relative paths (inner + sibling ../) and oh-my-pi diff card.
	buf.Reset()
	siblingFile := filepath.Join(repoB, "root", "packages", "webjjonku.md")
	fd := hashline.FileDiff{
		AbsPath: siblingFile,
		OldTag:  "4A12",
		NewTag:  "9E03",
		Added:   2,
		Deleted: 1,
		Hunks: []hashline.DiffHunk{
			{
				StartLine: 10,
				Context:   "## Architecture",
				Lines: []hashline.DiffLine{
					{Kind: hashline.DiffEqual, OldLine: 9, NewLine: 9, Text: "line nine"},
					{Kind: hashline.DiffDelete, OldLine: 10, Text: "old line \x1b[31minjected\x1b[0m"},
					{Kind: hashline.DiffInsert, NewLine: 10, Text: "new line one"},
					{Kind: hashline.DiffInsert, NewLine: 11, Text: "new line two"},
				},
			},
		},
		Truncated: 3,
	}
	r.Render(hub.Event{
		Time:        time.Now(),
		Level:       "info",
		Kind:        "tool",
		Tool:        "edit",
		ToolStatus:  "ok",
		DurationMs:  14,
		TargetPath:  siblingFile,
		Diffs:       []hashline.FileDiff{fd},
		Diagnostics: []string{"webjjonku.md:10:1: warning: sample check"},
	})

	out := buf.String()
	for _, want := range []string{
		"INF",
		"name=edit",
		"target=../website/root/packages/webjjonku.md",
		`delta="+2 -1"`,
		"╭─ ../website/root/packages/webjjonku.md [#4A12 -> #9E03] (+2 -1)",
		"@@ 10 · ## Architecture",
		"10 - old line injected",
		"10 + new line one",
		"11 + new line two",
		"(+3 more lines)",
		"lsp: 1 diagnostic(s)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b[") {
		t.Errorf("ANSI escape leaked into plain output:\n%q", out)
	}
	if strings.Contains(out, "\u2014") {
		t.Errorf("forbidden em-dash found in rendered output:\n%s", out)
	}

	// 4. Verbose mode shows VerboseOnly events and ANSI color mode emits color codes.
	checkVerboseHTTPColor(t, repoA)
}

func checkVerboseHTTPColor(t *testing.T, repoA string) {
	t.Helper()
	yesColor := true
	var verboseBuf bytes.Buffer
	rv := newLiveRenderer(&verboseBuf, repoA, true, &yesColor)
	verboseEvent := hub.Event{
		Time:        time.Now(),
		Level:       "info",
		Kind:        "http",
		VerboseOnly: true,
		Method:      "POST",
		Path:        "/m/[REDACTED]/mcp",
		StatusCode:  200,
		DurationMs:  5,
		RPCMethod:   "tools/call",
	}
	rv.Render(verboseEvent)
	rawVerbose := verboseBuf.String()
	plainVerbose := ansiEscapeRE.ReplaceAllString(rawVerbose, "")
	if !strings.Contains(rawVerbose, "\x1b[") {
		t.Fatalf("color mode expected ANSI escape codes, got:\n%q", rawVerbose)
	}
	if !strings.Contains(plainVerbose, "/m/[REDACTED]/mcp") || !strings.Contains(plainVerbose, "rpc=tools/call") {
		t.Fatalf("verbose renderer did not emit VerboseOnly HTTP event:\n%s", plainVerbose)
	}

	t.Setenv("NO_COLOR", "1")
	verboseBuf.Reset()
	newLiveRenderer(&verboseBuf, repoA, true, &yesColor).Render(verboseEvent)
	if plain := verboseBuf.String(); strings.Contains(plain, "\x1b[") || !strings.Contains(plain, "rpc=tools/call") {
		t.Fatalf("NO_COLOR must keep verbose HTTP logs readable without ANSI:\n%q", plain)
	}
}

func TestLiveRendererRichToolsTreeAndBodyModes(t *testing.T) {
	t.Parallel()

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	repoA := filepath.Join(root, "webjjonku")
	if err := os.MkdirAll(filepath.Join(repoA, "internal", "hub"), 0o755); err != nil {
		t.Fatal(err)
	}

	noColor := false

	// 1. read_file body truncates at 40 lines in default mode, shows full body in -v mode.
	var bodyLines []string
	for i := 1; i <= 55; i++ {
		bodyLines = append(bodyLines, strings.Repeat(" ", 0)+string(rune('A'+(i%26)))+" line content")
	}
	readEv := hub.Event{
		Time:       time.Now(),
		Level:      "info",
		Kind:       "tool",
		Tool:       "read_file",
		ToolStatus: "ok",
		DurationMs: 3,
		TargetPath: filepath.Join(repoA, "internal", "hub", "hub.go"),
		Meta:       []hub.LiveKV{{Key: "lines", Value: "55"}},
		Body: &hub.LiveBody{
			TitlePath:  filepath.Join(repoA, "internal", "hub", "hub.go"),
			TitleExtra: ":1-55 [#A9C4] (55 lines · 1.2 KiB)",
			Kind:       "code",
			Lines:      bodyLines,
			TotalLines: 55,
		},
	}

	var defaultBuf bytes.Buffer
	newLiveRenderer(&defaultBuf, repoA, false, &noColor).Render(readEv)
	defaultOut := defaultBuf.String()
	if !strings.Contains(defaultOut, "╭─ internal/hub/hub.go:1-55 [#A9C4]") {
		t.Errorf("read_file card missing relative path header:\n%s", defaultOut)
	}
	if !strings.Contains(defaultOut, "... (+15 more lines; pass -v for full output)") {
		t.Errorf("default mode should cap read_file body at 40 lines:\n%s", defaultOut)
	}

	var verboseBuf bytes.Buffer
	newLiveRenderer(&verboseBuf, repoA, true, &noColor).Render(readEv)
	verboseOut := verboseBuf.String()
	if strings.Contains(verboseOut, "pass -v for full output") {
		t.Errorf("verbose mode should render full body without default 40-line cap:\n%s", verboseOut)
	}
	if strings.Count(verboseOut, "line content") != 55 {
		t.Errorf("verbose mode expected 55 body lines, got %d", strings.Count(verboseOut, "line content"))
	}

	// 2. batch_read renders all items, snippets, and full nested child file lists.
	var batchBuf bytes.Buffer
	newLiveRenderer(&batchBuf, repoA, false, &noColor).Render(hub.Event{
		Time:       time.Now(),
		Level:      "info",
		Kind:       "tool",
		Tool:       "batch_read",
		ToolStatus: "ok",
		DurationMs: 12,
		Count:      3,
		Meta:       []hub.LiveKV{{Key: "items", Value: "3"}},
		Entries: []hub.LiveEntry{
			{
				Badge:   "[1/3] read",
				Tone:    "cyan",
				Path:    filepath.Join(repoA, "internal", "hub", "hub.go"),
				Label:   ":1-20",
				Detail:  "[#A9C4] (20 lines)",
				Snippet: []string{"1: package hub", "2: import ("},
			},
			{
				Badge:  "[2/3] grep",
				Tone:   "magenta",
				Label:  `"NewRuntime" in`,
				Path:   filepath.Join(repoA, "internal"),
				Detail: "[glob=*.go] (3 matches · 2 files)",
				Children: []hub.LiveEntry{
					{Path: filepath.Join(repoA, "internal", "hub", "hub.go"), Detail: "(2)"},
					{Path: filepath.Join(repoA, "internal", "hub", "protocol.go"), Detail: "(1)"},
				},
			},
			{
				Badge:  "[3/3] glob",
				Tone:   "cyan",
				Label:  `"**/*.go" in`,
				Path:   filepath.Join(repoA, "internal", "hub"),
				Detail: "(2 files)",
				Children: []hub.LiveEntry{
					{Path: filepath.Join(repoA, "internal", "hub", "hub.go")},
					{Path: filepath.Join(repoA, "internal", "hub", "protocol.go")},
				},
			},
		},
	})
	batchOut := batchBuf.String()
	for _, want := range []string{
		"name=batch_read",
		"items=3",
		"[1/3] read  internal/hub/hub.go:1-20 [#A9C4] (20 lines)",
		"1: package hub",
		`[2/3] grep  "NewRuntime" in internal [glob=*.go] (3 matches · 2 files)`,
		"internal/hub/hub.go (2)",
		"internal/hub/protocol.go (1)",
		`[3/3] glob  "**/*.go" in internal/hub (2 files)`,
	} {
		if !strings.Contains(batchOut, want) {
			t.Errorf("batch_read output missing %q:\n%s", want, batchOut)
		}
	}

	// 3. exec_command renders exit badge and output body; update_plan renders checklist tree.
	var miscBuf bytes.Buffer
	r := newLiveRenderer(&miscBuf, repoA, false, &noColor)
	r.Render(hub.Event{
		Time:       time.Now(),
		Level:      "info",
		Kind:       "tool",
		Tool:       "exec_command",
		ToolStatus: "ok",
		DurationMs: 125,
		Command:    "go test ./internal/cli",
		TargetPath: repoA,
		Meta:       []hub.LiveKV{{Key: "exit", Value: "0"}},
		Body: &hub.LiveBody{
			Title:     "$ go test ./internal/cli",
			Badge:     "exit 0 · 125ms",
			BadgeTone: "green",
			Kind:      "exec",
			Lines:     []string{"ok  gosuda.org/webjjonku/internal/cli 0.12s"},
		},
	})
	r.Render(hub.Event{
		Time:       time.Now(),
		Level:      "info",
		Kind:       "tool",
		Tool:       "update_plan",
		ToolStatus: "ok",
		DurationMs: 1,
		Meta:       []hub.LiveKV{{Key: "done", Value: "1"}, {Key: "in_progress", Value: "1"}},
		Entries: []hub.LiveEntry{
			{Badge: "[x]", Tone: "green", Label: "Design live events"},
			{Badge: "[>]", Tone: "yellow", Label: "Render tools"},
		},
	})
	miscOut := miscBuf.String()
	for _, want := range []string{
		"name=exec_command",
		"exit=0",
		"╭─ $ go test ./internal/cli [exit 0 · 125ms]",
		"ok  gosuda.org/webjjonku/internal/cli 0.12s",
		"name=update_plan",
		"[x]  Design live events",
		"[>]  Render tools",
	} {
		if !strings.Contains(miscOut, want) {
			t.Errorf("misc tool output missing %q:\n%s", want, miscOut)
		}
	}
	if strings.Contains(miscOut, "\u2014") || strings.Contains(batchOut, "\u2014") || strings.Contains(defaultOut, "\u2014") {
		t.Fatal("prohibited em-dash found in live renderer output")
	}
}

func TestLiveRendererErrorCardLongExecAndNestedSnippets(t *testing.T) {
	t.Parallel()

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	repoA := filepath.Join(root, "webjjonku")
	if err := os.MkdirAll(filepath.Join(repoA, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}

	errEvent := hub.Event{
		Time:       time.Now(),
		Level:      "warn",
		Kind:       "tool",
		Tool:       "edit",
		ToolStatus: "error",
		DurationMs: 4,
		TargetPath: filepath.Join(repoA, "main.go"),
		Error:      "tag mismatch for main.go (expected #DEAD, actual #A4D1)",
		Body: &hub.LiveBody{
			Title:     "edit error",
			TitlePath: filepath.Join(repoA, "main.go"),
			Badge:     "error",
			BadgeTone: "red",
			Kind:      "error",
			Lines: []string{
				"tag mismatch for main.go (expected #DEAD, actual #A4D1)",
				"Hint: retry directly with [main.go#A4D1] using the refreshed lines.",
				"...",
			},
			TotalLines: 3,
		},
	}

	longExecEvent := hub.Event{
		Time:       time.Now(),
		Level:      "info",
		Kind:       "tool",
		Tool:       "exec_command",
		ToolStatus: "ok",
		DurationMs: 22,
		Command:    "go vet ./... && go test ./...",
		TargetPath: repoA,
		Body: &hub.LiveBody{
			Title:     "$ go vet ./... && go test ./...",
			Badge:     "exit 0 · 22ms",
			BadgeTone: "green",
			Kind:      "exec",
			Lines: []string{
				"$ go vet ./...",
				"$ go test ./...",
				"---",
				"ok  gosuda.org/webjjonku/internal/cli 0.05s",
			},
			TotalLines: 4,
		},
	}

	grepSnippetEvent := hub.Event{
		Time:       time.Now(),
		Level:      "info",
		Kind:       "tool",
		Tool:       "batch_read",
		ToolStatus: "ok",
		DurationMs: 6,
		Meta:       []hub.LiveKV{{Key: "items", Value: "1"}},
		Entries: []hub.LiveEntry{
			{
				Badge:  "[1/1] grep",
				Tone:   "magenta",
				Label:  `"NewRuntime"`,
				Detail: "(1 matches · 1 files)",
				Children: []hub.LiveEntry{
					{
						Path:    filepath.Join(repoA, "internal", "runtime.go"),
						Detail:  "(1)",
						Snippet: []string{"42: func NewRuntime(ctx context.Context) (*Runtime, error) {"},
					},
				},
			},
		},
	}

	// Plain mode: verify structure, zero ANSI leaks, zero em-dashes.
	noColor := false
	var plainBuf bytes.Buffer
	rp := newLiveRenderer(&plainBuf, repoA, false, &noColor)
	rp.Render(errEvent)
	rp.Render(longExecEvent)
	rp.Render(grepSnippetEvent)
	plainOut := plainBuf.String()
	for _, want := range []string{
		"╭─ edit error main.go [error]",
		"tag mismatch for main.go (expected #DEAD, actual #A4D1)",
		"Hint: retry directly with [main.go#A4D1]",
		"$ go vet ./...",
		"---",
		"ok  gosuda.org/webjjonku/internal/cli 0.05s",
		"internal/runtime.go (1)",
		"42: func NewRuntime(ctx context.Context) (*Runtime, error) {",
	} {
		if !strings.Contains(plainOut, want) {
			t.Errorf("plain rendered output missing %q:\n%s", want, plainOut)
		}
	}
	if strings.Contains(plainOut, "\x1b[") {
		t.Errorf("ANSI escape leaked into plain output:\n%q", plainOut)
	}
	if strings.Contains(plainOut, "\u2014") {
		t.Errorf("forbidden em-dash found in plain output:\n%s", plainOut)
	}

	// Color mode: verify error card and exec header apply ANSI styling.
	yesColor := true
	var colorBuf bytes.Buffer
	rc := newLiveRenderer(&colorBuf, repoA, false, &yesColor)
	rc.Render(errEvent)
	rc.Render(longExecEvent)
	colorOut := colorBuf.String()
	if !strings.Contains(colorOut, ansiRed+"tag mismatch for main.go") {
		t.Errorf("color mode expected red tag mismatch line:\n%q", colorOut)
	}
	if !strings.Contains(colorOut, ansiYellow+"Hint: retry directly with [main.go#A4D1]") {
		t.Errorf("color mode expected yellow Hint line:\n%q", colorOut)
	}
	if !strings.Contains(colorOut, ansiBold+ansiCyan+"$ go vet ./...") {
		t.Errorf("color mode expected bold cyan $ command line:\n%q", colorOut)
	}
}

func TestLiveRendererIncludesChatIDWhenPresent(t *testing.T) {
	t.Parallel()

	noColor := false
	var buf bytes.Buffer
	r := newLiveRenderer(&buf, t.TempDir(), true, &noColor)

	r.Render(hub.Event{
		Time:       time.Now(),
		Level:      "info",
		Kind:       "http",
		Method:     "POST",
		Path:       "/mcp",
		StatusCode: 200,
		DurationMs: 5,
		RPCMethod:  "tools/call",
		ChatID:     "c_http123456",
	})
	r.Render(hub.Event{
		Time:       time.Now(),
		Level:      "info",
		Kind:       "tool",
		Tool:       "read_file",
		ToolStatus: "ok",
		DurationMs: 3,
		ChatID:     "c_tool123456",
	})
	r.Render(hub.Event{
		Time:    time.Now(),
		Level:   "info",
		Kind:    "custom",
		Summary: "hello",
		ChatID:  "c_misc123456",
	})

	out := buf.String()
	for _, want := range []string{"chat=c_http123456", "chat=c_tool123456", "chat=c_misc123456"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in rendered output:\n%s", want, out)
		}
	}
}
