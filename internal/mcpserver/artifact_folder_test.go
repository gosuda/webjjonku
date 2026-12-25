package mcpserver

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/workspace"
)

func filesIn(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
		files = append(files, path)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// The Hub keeps long outputs of all projects in its first folder. After that one closes,
// the outputs of other projects do not belong there any more.
func TestLongOutputsLeaveAFolderThatCloses(t *testing.T) {
	for name, tc := range map[string]struct {
		open   string // besides the first and the second folder
		closed []string
		stays  bool // the first folder still gets the long outputs
	}{
		"the first folder closes":            {"third", []string{"base/first"}, false},
		"the first folder and another close": {"third", []string{"base/first", "third"}, false},
		"the first folder is in an open one": {"base", []string{"base/first"}, true},
		"another folder closes":              {"third", []string{"third"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			top, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			first, second := filepath.Join(top, "base", "first"), filepath.Join(top, "second")
			roots := []string{first, second, filepath.Join(top, tc.open)}
			for _, root := range roots {
				if err := os.MkdirAll(root, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(second, "long.txt"), []byte(strings.Repeat("0123456789 0123456789\n", 2000)), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := config.Default()
			cfg.Roots, cfg.AllowShell = roots, true
			configDir := t.TempDir()
			rt, err := NewRuntime(t.Context(), RuntimeOptions{ConfigDir: configDir, Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
			defer cleanup()
			const chat = "c_000000000081"
			callMCPTool(t, t.Context(), cs, "set_project_root", map[string]any{"chat_id": chat, "path": second})
			show := "cat long.txt"
			if runtime.GOOS == "windows" {
				show = "type long.txt"
			}
			long := func() (uri string) {
				text := firstTextContent(t, callMCPTool(t, t.Context(), cs, "exec_command", map[string]any{"chat_id": chat, "cmd": show, "raw": true}))
				uri = regexp.MustCompile(`artifact://\d+`).FindString(text)
				if uri == "" {
					t.Fatalf("the long output is nowhere: %s", text)
				}
				return uri
			}
			readable := func(uri string) {
				if text := firstTextContent(t, callMCPTool(t, t.Context(), cs, "read_file", map[string]any{"chat_id": chat, "path": uri + ":1999-2000"})); !strings.Contains(text, "0123456789") {
					t.Errorf("%s = %s", uri, text)
				}
			}
			before := long()
			stored := filesIn(t, first)
			if len(stored) < 2 {
				t.Fatal("the first folder does not hold the long output")
			}
			for _, folder := range tc.closed {
				root := filepath.Join(top, filepath.FromSlash(folder))
				i := slices.IndexFunc(rt.Workspace().Mounts(), func(m workspace.Mount) bool { return m.Root == root })
				if err := rt.DetachMount(t.Context(), rt.Workspace().Mounts()[i].ID); err != nil {
					t.Fatal(err)
				}
			}
			after := long()
			readable(before)
			readable(after)
			if after == before {
				t.Error("two outputs have one name")
			}
			if now := filesIn(t, first); (len(now) > len(stored)) != tc.stays {
				t.Errorf("the first folder has %d files, before %d", len(now), len(stored))
			}
			if !tc.stays {
				if err := os.RemoveAll(first); err != nil {
					t.Fatal(err)
				}
				readable(long())
				if _, err := os.Stat(first); err == nil {
					t.Error("the closed folder is there again")
				}
			}
		})
	}
}
