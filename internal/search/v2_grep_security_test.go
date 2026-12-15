package search

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/workspace"
)

func TestGrepFiltersSensitivePaths(t *testing.T) {
	t.Parallel()

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	sensitiveCfgDir := filepath.Join(root, "wj-config")
	if err := os.MkdirAll(sensitiveCfgDir, 0o700); err != nil {
		t.Fatalf("mkdir wj-config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sensitiveCfgDir, "auth.json"), []byte("NEEDLE_TOKEN_999=topsecret\n"), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "visible.txt"), []byte("NEEDLE_TOKEN_999=public\n"), 0o644); err != nil {
		t.Fatalf("write visible.txt: %v", err)
	}

	ws, err := workspace.NewManager([]string{root}, root, workspace.WithConfigDir(sensitiveCfgDir))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })

	for _, tc := range []struct {
		name string
		opts []Option
	}{
		{name: "default_rg"},
		{name: "pure_go_re2", opts: []Option{WithForceGoGrep(true)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := NewEngine(ws, hashline.NewEditStore(), artifact.NewStore(root), loopguard.NewGuard(), tc.opts...)
			res, err := eng.Grep(context.Background(), GrepRequest{Pattern: "NEEDLE_TOKEN_999"})
			if err != nil {
				t.Fatalf("Grep failed: %v", err)
			}
			if !strings.Contains(res.Output, "visible.txt") {
				t.Fatalf("expected visible.txt match, got:\n%s", res.Output)
			}
			if strings.Contains(res.Output, "auth.json") || strings.Contains(res.Output, "topsecret") {
				t.Fatalf("grep leaked sensitive path content:\n%s", res.Output)
			}
		})
	}
}
