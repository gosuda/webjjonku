//go:build unix

package hashline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type rollbackFile struct {
	text string
	perm os.FileMode
}

func (want rollbackFile) seed(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(want.text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, want.perm); err != nil {
		t.Fatal(err)
	}
}

func (want rollbackFile) check(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want.text {
		t.Errorf("%s: read %q, %v; want %q", path, data, err, want.text)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want.perm {
		t.Errorf("%s: permissions %04o, want %04o", path, got, want.perm)
	}
}

func TestApplyRollbackRestoresPermissions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	files := map[string]rollbackFile{
		"removed": {"", 0o400},
		"source":  {"source\r\n", 0o751},
		"target":  {"old\x00target", 0o660},
		"first":   {"same\n", 0o711},
		"second":  {"same\n", 0o440},
		"last":    {"last\n", 0o600},
	}
	for name, file := range files {
		file.seed(t, filepath.Join(dir, name))
	}
	patch := "[removed#" + FileHash("") + "]\nREM\n" +
		"[source#" + FileHash("source\r\n") + "]\nPUT 1:\n+changed\nMV target\n" +
		"[first#" + FileHash("same\n") + "]\nMV second\n" +
		"[second#" + FileHash("same\n") + "]\nMV first\n" +
		"[last#" + FileHash("last\n") + "]\nMV new-path\n"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fs := &OSFileIO{BaseDir: dir}
	newPath := filepath.Join(dir, "new-path")
	hook := renameHookIO{fs, func(from, to string) error {
		if err := fs.RenameFile(from, to); err != nil {
			return err
		}
		if to == newPath {
			cancel()
		}
		return nil
	}}
	if _, err := NewEditStore().Apply(ctx, patch, hook); !errors.Is(err, context.Canceled) {
		t.Fatalf("Apply: got %v, want cancellation after final move", err)
	}
	for name, file := range files {
		file.check(t, filepath.Join(dir, name))
	}
	if _, err := os.Stat(newPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("new destination survived rollback: %v", err)
	}
}

func TestApplyRollbackPreservesLaterChmod(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "target")
	original := rollbackFile{"moved\n", 0o750}
	original.seed(t, src)
	rollbackFile{"replaced\n", 0o600}.seed(t, dst)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fs := &OSFileIO{BaseDir: dir}
	hook := renameHookIO{fs, func(from, to string) error {
		if err := fs.RenameFile(from, to); err != nil {
			return err
		}
		if err := os.Chmod(to, 0o400); err != nil {
			t.Fatal(err)
		}
		cancel()
		return nil
	}}
	patch := "[source#" + FileHash(original.text) + "]\nMV target\n"
	_, err := NewEditStore().Apply(ctx, patch, hook)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), dst) {
		t.Errorf("Apply: want cancellation and a conflict at %s, got %v", dst, err)
	}
	original.check(t, src)
	rollbackFile{original.text, 0o400}.check(t, dst)
}
