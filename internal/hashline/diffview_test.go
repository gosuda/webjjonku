package hashline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildFileDiffMyersHunksContextAndTruncation(t *testing.T) {
	t.Parallel()

	before := []string{
		"package demo",
		"",
		"func Greet(name string) string {",
		"\tprefix := \"hello\"",
		"\tmsg := prefix + \", \" + name",
		"\treturn msg",
		"}",
	}
	after := []string{
		"package demo",
		"",
		"func Greet(name string) string {",
		"\tprefix := \"hi\"",
		"\tif name == \"\" {",
		"\t\tname = \"world\"",
		"\t}",
		"\tmsg := prefix + \", \" + name",
		"\treturn msg",
		"}",
	}

	change := FileChange{CanonicalPath: "/work/demo/greet.go", DisplayPath: "greet.go", OldTag: "11AA", NewTag: "22BB", BeforeLines: before, AfterLines: after}
	assertMyersDiff(t, change)
	assertCappedDiff(t, change)
	assertCreatedDiff(t)
	assertRemovedDiff(t, before)
}

func assertMyersDiff(t *testing.T, change FileChange) {
	t.Helper()
	fd := BuildFileDiff(change, 40)
	if fd.Added != 4 || fd.Deleted != 1 {
		t.Fatalf("delta = (+%d -%d), want (+4 -1)", fd.Added, fd.Deleted)
	}
	if len(fd.Hunks) != 1 {
		t.Fatalf("len(Hunks) = %d, want 1", len(fd.Hunks))
	}
	if !strings.Contains(fd.Hunks[0].Context, "func Greet") {
		t.Errorf("expected Go AST enclosing context 'func Greet', got %q", fd.Hunks[0].Context)
	}
}

func assertCappedDiff(t *testing.T, change FileChange) {
	t.Helper()
	// Verify maxLines truncation counts omitted lines accurately.
	capped := BuildFileDiff(change, 3)
	if len(capped.Hunks) != 1 || len(capped.Hunks[0].Lines) != 3 || capped.Truncated <= 0 {
		t.Fatalf("unexpected capped diff: hunks=%+v truncated=%d", capped.Hunks, capped.Truncated)
	}
}

func assertCreatedDiff(t *testing.T) {
	t.Helper()
	// Verify created preview caps at DefaultCreatedPreviewLines.
	many := make([]string, 35)
	for i := range many {
		many[i] = "line"
	}
	created := BuildFileDiff(FileChange{CanonicalPath: "/work/demo/new.txt", DisplayPath: "new.txt", NewTag: "AAAA", AfterLines: many, Created: true}, 40)
	if !created.Created || created.Added != 35 || len(created.Hunks) != 1 || len(created.Hunks[0].Lines) != DefaultCreatedPreviewLines || created.Truncated != 15 {
		t.Fatalf("unexpected created diff: %+v", created)
	}
}

func assertRemovedDiff(t *testing.T, before []string) {
	t.Helper()
	// Verify removed file diff reports deleted line count.
	removed := BuildFileDiff(FileChange{CanonicalPath: "/work/demo/old.txt", DisplayPath: "old.txt", OldTag: "AAAA", BeforeLines: before, Removed: true}, 40)
	if !removed.Removed || removed.Deleted != len(before) || len(removed.Hunks) != 0 {
		t.Fatalf("unexpected removed diff: %+v", removed)
	}
}

func TestEditStoreApplyRecordsChanges(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "sample.go")
	orig := "package sample\n\nfunc One() int {\n\treturn 1\n}\n"
	if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
		t.Fatalf("write sample.go: %v", err)
	}

	store := NewEditStore()
	oldTag := store.RecordSnapshot(path, orig, nil)
	patch := "[sample.go#" + oldTag + "]\nPUT 4:\n+\treturn 2\n"

	res, err := store.Apply(context.Background(), patch, &OSFileIO{BaseDir: dir})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(res.Changes) != 1 {
		t.Fatalf("len(Changes) = %d, want 1", len(res.Changes))
	}
	ch := res.Changes[0]
	if ch.OldTag != oldTag || ch.NewTag == "" || ch.NewTag == oldTag {
		t.Fatalf("unexpected tags: old=%q new=%q", ch.OldTag, ch.NewTag)
	}
	if ch.CanonicalPath != path {
		t.Fatalf("CanonicalPath = %q, want %q", ch.CanonicalPath, path)
	}
	if len(ch.BeforeLines) != 5 || len(ch.AfterLines) != 5 || ch.AfterLines[3] != "\treturn 2" {
		t.Fatalf("unexpected lines: before=%v after=%v", ch.BeforeLines, ch.AfterLines)
	}
}
