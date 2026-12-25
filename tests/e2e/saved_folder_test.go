//go:build e2e

package e2e_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// One saved folder that is gone stops the Hub of a profile, also for every other folder.
// `up` must name it, because the person cannot see what the background Hub says.
func TestUpNamesASavedFolderThatIsGone(t *testing.T) {
	t.Parallel()
	dir, work := evalTempDir(t), evalTempDir(t)
	gone := filepath.Join(evalTempDir(t), "old-project")
	cfg, err := json.Marshal(map[string]any{"port": allocPort(t), "roots": []string{gone}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runCLI(t, work, nil, "up", "--config-dir", dir)
	if err == nil || !strings.Contains(stderr, filepath.Base(gone)) {
		t.Fatalf("up: %v\n%s", err, stderr)
	}
	left, err := filepath.Glob(filepath.Join(dir, ".hub-start-*"))
	if err != nil || len(left) != 0 {
		t.Fatalf("left behind: %v %v", left, err)
	}
}
