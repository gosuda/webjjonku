package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/hub"
)

func TestDiffCardKeepsSignificantDirectorySpaces(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("trailing directory spaces are not distinct on Windows")
	}
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"api", "api "} {
		if err := os.Mkdir(filepath.Join(parent, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ base, target, want string }{
		{parent, filepath.Join(parent, "api "), "api "},
		{filepath.Join(parent, "api "), filepath.Join(parent, "api", "file.go"), "../api/file.go"},
	} {
		var out bytes.Buffer
		r := newLiveRenderer(&out, tc.base, false, new(false))
		r.Render(hub.Event{
			Kind: "tool", Tool: "show_diff", TargetPath: tc.target,
			Body: &hub.LiveBody{Title: "diff", TitlePath: tc.target, TitleExtra: " (since=git_head)", Kind: "diff"},
		})
		if !strings.Contains(out.String(), tc.want+" (since=git_head)") {
			t.Errorf("missing diff target %q in %q", tc.want, out.String())
		}
	}
}
