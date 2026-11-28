package lsp

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestApplyFileEditsWriteValidatorAndRootContainment(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	root := filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside.txt")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	target := filepath.Join(root, "main.go")
	if err := os.WriteFile(target, []byte("package main\nvar oldName = 1\n"), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}

	edit := TextEdit{
		Range: Range{
			Start: Position{Line: 1, Character: 4},
			End:   Position{Line: 1, Character: 11},
		},
		NewText: "newName",
	}

	// 1. writeValidator denial prevents modification.
	denyErr := errors.New("policy denied")
	denyPool := NewPool(WithWriteValidator(func(absPath string) error {
		return denyErr
	}))
	defer func() { _ = denyPool.Close() }()

	if _, err := denyPool.applyFileEdits(root, nil, map[string][]TextEdit{target: {edit}}); !errors.Is(err, denyErr) {
		t.Fatalf("expected writeValidator error, got %v", err)
	}
	raw, _ := os.ReadFile(target)
	if string(raw) != "package main\nvar oldName = 1\n" {
		t.Fatalf("target was modified despite writeValidator rejection: %q", string(raw))
	}

	// 2. Outside-root target is rejected before touching disk.
	allowPool := NewPool()
	defer func() { _ = allowPool.Close() }()

	if _, err := allowPool.applyFileEdits(root, nil, map[string][]TextEdit{outside: {edit}}); err == nil {
		t.Fatalf("expected outside-root edit to fail")
	}

	// 3. Valid in-root edit applies atomically via *os.Root.
	applied, err := allowPool.applyFileEdits(root, nil, map[string][]TextEdit{target: {edit}})
	if err != nil {
		t.Fatalf("applyFileEdits valid target: %v", err)
	}
	if len(applied) != 1 {
		t.Fatalf("applied = %v, want 1 file", applied)
	}
	updated, _ := os.ReadFile(target)
	if string(updated) != "package main\nvar newName = 1\n" {
		t.Fatalf("unexpected updated file: %q", string(updated))
	}
}
