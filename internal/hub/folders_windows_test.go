package hub_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
)

// shortFolder returns a new folder by the short name that Windows also gives to it, such as
// LONGNA~1. Windows can have this turned off for a disk.
func shortFolder(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(realDir(t), "a folder with a long name")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	if _, err := windows.GetShortPathName(name, &buf[0], uint32(len(buf))); err != nil {
		t.Fatal(err)
	}
	short := windows.UTF16ToString(buf)
	if !strings.Contains(filepath.Base(short), "~") {
		t.Skip("this disk has no short names")
	}
	return short
}

// junctionFolder returns a junction by a path that goes through another junction.
func junctionFolder(t *testing.T) string {
	t.Helper()
	outer := filepath.Join(realDir(t), "outer")
	for _, j := range [][2]string{{outer, realDir(t)}, {filepath.Join(outer, "shop"), realDir(t)}} {
		if out, err := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", j[0], j[1]).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	return filepath.Join(outer, "shop")
}

// A folder can have a path that is not its last one. The Hub closes it, and does not open it
// a second time.
func TestAFolderWithAnotherPathIsOneFolder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		folder func(*testing.T) string
		saved  bool // before the start, and not only from the start command
	}{
		{"saved with a short name", shortFolder, true},
		{"started with a short name", shortFolder, false},
		{"saved with a junction", junctionFolder, true},
		{"started with a junction", junctionFolder, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			folder, dir, cfg := tc.folder(t), t.TempDir(), config.Default()
			if tc.saved {
				cfg.Roots = []string{folder}
			}
			if err := config.SaveAtomic(dir, cfg); err != nil {
				t.Fatal(err)
			}
			cfg.Port, cfg.KeepAwake, cfg.Roots = 0, false, []string{folder}
			h, err := hub.Start(t.Context(), hub.Options{ConfigDir: dir, Config: cfg, KeepHub: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = h.Close() })
			saveFolders(t, dir, "", folder)
			if open := openFolders(t, dir); len(open) != 1 {
				t.Fatalf("open: %q", open)
			}
			saveFolders(t, dir, "")
			want := 0
			if !tc.saved {
				want = 1 // the start command chose it
			}
			if open := openFolders(t, dir); len(open) != want {
				t.Fatalf("open after the entry left the list: %q", open)
			}
		})
	}
}
