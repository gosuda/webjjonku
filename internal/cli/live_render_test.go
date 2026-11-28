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
	t.Parallel()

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
	yesColor := true
	var verboseBuf bytes.Buffer
	rv := newLiveRenderer(&verboseBuf, repoA, true, &yesColor)
	rv.Render(hub.Event{
		Time:        time.Now(),
		Level:       "info",
		Kind:        "http",
		VerboseOnly: true,
		Method:      "POST",
		Path:        "/m/[REDACTED]/mcp",
		StatusCode:  200,
		DurationMs:  5,
		RPCMethod:   "tools/call",
	})
	rawVerbose := verboseBuf.String()
	plainVerbose := ansiEscapeRE.ReplaceAllString(rawVerbose, "")
	if !strings.Contains(rawVerbose, "\x1b[") {
		t.Fatalf("color mode expected ANSI escape codes, got:\n%q", rawVerbose)
	}
	if !strings.Contains(plainVerbose, "/m/[REDACTED]/mcp") || !strings.Contains(plainVerbose, "rpc=tools/call") {
		t.Fatalf("verbose renderer did not emit VerboseOnly HTTP event:\n%s", plainVerbose)
	}
}
