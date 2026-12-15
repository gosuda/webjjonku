//go:build unix

package tools

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/hashline"
)

func TestEditRollbackRestoresPermissions(t *testing.T) {
	t.Parallel()
	h := newTestHarness(t, false)
	files := map[string]struct {
		text string
		perm os.FileMode
	}{
		"removed": {"gone\n", 0o400},
		"from":    {"same\n", 0o771},
		"to":      {"same\n", 0o600},
		"source":  {"before\n", 0o750},
		"target":  {"overwritten\n", 0o460},
		"other":   {"move\n", 0o640},
		"last":    {"last\n", 0o660},
	}
	for name, file := range files {
		path := filepath.Join(h.repo, name)
		if err := os.WriteFile(path, []byte(file.text), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, file.perm); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(h.repo, "blocked"), 0o700); err != nil {
		t.Fatal(err)
	}
	patch := "[removed#" + hashline.FileHash("gone\n") + "]\nREM\n" +
		"[from#" + hashline.FileHash("same\n") + "]\nMV to\n" +
		"[to#" + hashline.FileHash("same\n") + "]\nMV from\n" +
		"[source#" + hashline.FileHash("before\n") + "]\nPUT 1:\n+changed\nMV target\n" +
		"[other#" + hashline.FileHash("move\n") + "]\nMV new-path\n" +
		"[last#" + hashline.FileHash("last\n") + "]\nPUT 1:\n+changed\nMV blocked\n"
	out := h.call("edit", map[string]any{"input": patch})
	if !out.IsError || !strings.Contains(out.Text, "blocked") {
		t.Fatalf("expected the last move to fail on the directory, got %+v", out)
	}
	for name, file := range files {
		assertRollbackFile(t, filepath.Join(h.repo, name), file.text, file.perm)
	}
	if _, err := os.Stat(filepath.Join(h.repo, "new-path")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("new destination survived rollback: %v", err)
	}
}

func assertRollbackFile(t *testing.T, path, text string, perm os.FileMode) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != text {
		t.Errorf("%s: read %q, %v; want %q", path, data, err, text)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != perm {
		t.Errorf("%s: permissions %04o, want %04o", path, got, perm)
	}
}
