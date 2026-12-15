package lsp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func editRecoverySession(t *testing.T) (*os.Root, *Pool, *client) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	if err := root.WriteFile("a.mock", []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := mockServerSpec("edit-recovery", []string{".mock"}, nil, "MOCK_LSP_PULL=1")
	pool := NewPool(WithServerSpecs(spec), WithRequestTimeout(2*time.Second))
	t.Cleanup(func() { _ = pool.Close() })
	c, _ := pool.syncForRequest(t.Context(), dir, filepath.Join(dir, "a.mock"), "old\n")
	if c == nil {
		t.Fatal("could not open a.mock in the mock language server")
	}
	return root, pool, c
}

func rollbackMockEdit(t *testing.T, current string) ([]string, string, Response) {
	t.Helper()
	root, pool, c := editRecoverySession(t)
	path := filepath.Join(root.Name(), "a.mock")
	const before = "// DIAG_ERR: restored\n"
	if err := root.WriteFile("a.mock", []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile("b.mock", []byte("untouched\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	attempted, err := pool.stageFileEdits(root, map[string][]TextEdit{
		path:                                 {{Range: Range{End: Position{Line: 1}}, NewText: "new\n"}},
		filepath.Join(root.Name(), "b.mock"): {{Range: Range{End: Position{Line: 1}}, NewText: "unused\n"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile("a.mock", []byte(current), 0o600); err != nil {
		t.Fatal(err)
	}
	writeErr := errors.New("write b.mock failed")
	applied, err := finishFileEdits(root, c, attempted, writeErr)
	if !errors.Is(err, writeErr) {
		t.Fatalf("lost write error: %v", err)
	}
	disk, err := root.ReadFile("a.mock")
	if err != nil {
		t.Fatal(err)
	}
	symbols, err := pool.Execute(t.Context(), root.Name(), Request{Action: "symbols", Query: "old"})
	if err != nil {
		t.Fatal(err)
	}
	if !symbols.Degraded {
		diags, ok := c.tryPullDiagnostics(t.Context(), path, PathToURI(path), 2*time.Second)
		if !ok || len(diags) != 1 || diags[0].Message != "restored" {
			t.Fatalf("server did not receive restored text: diagnostics = %+v, ok = %t", diags, ok)
		}
	}
	return applied, string(disk), symbols
}

func TestEditRecoveryExcludesStaleServerAfterConflict(t *testing.T) {
	t.Parallel()
	applied, disk, symbols := rollbackMockEdit(t, "external\n")
	if !slices.Equal(applied, []string{"a.mock"}) || disk != "external\n" {
		t.Fatalf("conflicting rollback: applied = %v, disk = %q", applied, disk)
	}
	if !symbols.Degraded || len(symbols.Symbols) != 0 {
		t.Fatalf("workspace search reused stale server: %+v", symbols)
	}
}

func TestEditRecoveryKeepsServerAfterFullRollback(t *testing.T) {
	t.Parallel()
	applied, disk, symbols := rollbackMockEdit(t, "new\n")
	if len(applied) != 0 || disk != "// DIAG_ERR: restored\n" {
		t.Fatalf("full rollback: applied = %v, disk = %q", applied, disk)
	}
	if symbols.Degraded || len(symbols.Symbols) == 0 {
		t.Fatalf("workspace search lost the restored server: %+v", symbols)
	}
}

func TestEditRecoverySyncsCommittedText(t *testing.T) {
	t.Parallel()
	root, pool, c := editRecoverySession(t)
	path := filepath.Join(root.Name(), "a.mock")
	const text = "// DIAG_ERR: committed\n"
	applied, err := pool.applyFileEdits(root.Name(), c, map[string][]TextEdit{
		path: {{Range: Range{End: Position{Line: 1}}, NewText: text}},
	})
	if err != nil || !slices.Equal(applied, []string{"a.mock"}) {
		t.Fatalf("commit: applied = %v, err = %v", applied, err)
	}
	if disk, err := root.ReadFile("a.mock"); err != nil || string(disk) != text {
		t.Fatalf("committed text = %q, err = %v", disk, err)
	}
	diags, ok := c.tryPullDiagnostics(t.Context(), path, PathToURI(path), 2*time.Second)
	if !ok || len(diags) != 1 || diags[0].Message != "committed" {
		t.Fatalf("server did not receive committed text: diagnostics = %+v, ok = %t", diags, ok)
	}
}

func TestEditRecoveryExcludesServerAfterFailedTargetChanges(t *testing.T) {
	t.Parallel()
	root, pool, c := editRecoverySession(t)
	a := filepath.Join(root.Name(), "a.mock")
	b := filepath.Join(root.Name(), "b.mock")
	if err := root.WriteFile("b.mock", []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	WithWriteValidator(func(path string) error {
		if path == b {
			return root.WriteFile("a.mock", []byte("external\n"), 0o600)
		}
		return nil
	})(pool)
	replace := []TextEdit{{Range: Range{End: Position{Line: 1}}, NewText: "new\n"}}
	applied, err := pool.applyFileEdits(root.Name(), c, map[string][]TextEdit{a: replace, b: replace})
	if err == nil || len(applied) != 0 {
		t.Fatalf("failed target changes: applied = %v, err = %v", applied, err)
	}
	disk, err := root.ReadFile("a.mock")
	if err != nil {
		t.Fatal(err)
	}
	if string(disk) != "external\n" {
		t.Fatalf("a.mock = %q, want %q", disk, "external\n")
	}
	symbols, err := pool.Execute(t.Context(), root.Name(), Request{Action: "symbols", Query: "old"})
	if err != nil {
		t.Fatal(err)
	}
	if !symbols.Degraded || len(symbols.Symbols) != 0 {
		t.Fatalf("workspace search reused stale server: %+v", symbols)
	}
}

func TestEditSyncFailureReportsCommittedFilesAndExcludesServer(t *testing.T) {
	t.Parallel()
	root, pool, c := editRecoverySession(t)
	a := filepath.Join(root.Name(), "a.mock")
	b := filepath.Join(root.Name(), "b.mock")
	if err := root.WriteFile("b.mock", []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.reqTimeout = 50 * time.Millisecond
	c.syncing <- struct{}{}
	defer func() { <-c.syncing }()
	replace := []TextEdit{{Range: Range{End: Position{Line: 1}}, NewText: "committed\n"}}
	applied, err := pool.applyFileEdits(root.Name(), c, map[string][]TextEdit{a: replace, b: replace})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("sync error = %v, applied = %v", err, applied)
	}
	if !slices.Equal(applied, []string{"a.mock", "b.mock"}) {
		t.Fatalf("committed files = %v, err = %v", applied, err)
	}
	for _, name := range []string{"a.mock", "b.mock"} {
		disk, err := root.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if string(disk) != "committed\n" {
			t.Fatalf("%s = %q, want %q", name, disk, "committed\n")
		}
	}
	symbols, err := pool.Execute(t.Context(), root.Name(), Request{Action: "symbols", Query: "old"})
	if err != nil {
		t.Fatal(err)
	}
	if !symbols.Degraded || len(symbols.Symbols) != 0 {
		t.Fatalf("workspace search reused stale server after sync failure: %+v", symbols)
	}
}
