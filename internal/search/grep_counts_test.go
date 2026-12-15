package search

import (
	"os/exec"
	"strings"
	"testing"
)

type grepBackend struct {
	name   string
	wantRG bool
}

func runGrepBackends(t *testing.T, test func(*testing.T, grepBackend)) {
	t.Helper()
	for _, backend := range []grepBackend{{name: "go"}, {name: "rg", wantRG: true}} {
		t.Run(backend.name, func(t *testing.T) {
			t.Parallel()
			backend.require(t)
			test(t, backend)
		})
	}
}

func (backend grepBackend) require(t *testing.T) {
	t.Helper()
	if !backend.wantRG {
		return
	}
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not available on PATH")
	}
}

func (backend grepBackend) grep(t *testing.T, eng *Engine, req GrepRequest) GrepResult {
	t.Helper()
	res, err := eng.Grep(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.UsedRipgrep != backend.wantRG {
		t.Fatalf("UsedRipgrep=%t, want %t", res.UsedRipgrep, backend.wantRG)
	}
	return res
}

func checkFilesOnlyCounts(t *testing.T, res GrepResult, paths ...string) {
	t.Helper()
	if res.FileCount != len(paths) || res.MatchCount != len(paths) || len(res.Files) != len(paths) {
		t.Fatalf("want one match per visible file %v: %+v", paths, res)
	}
	for i, abs := range paths {
		file := res.Files[i]
		if file.AbsPath != abs || file.MatchCount != 1 || len(file.Matches) != 0 {
			t.Errorf("%s: files-only summary = %+v", abs, file)
		}
	}
}

func TestGrepFilesOnlyReportsVisibleFilesOnce(t *testing.T) {
	t.Parallel()
	runGrepBackends(t, func(t *testing.T, backend grepBackend) {
		root, eng, edits, _ := setupTestEngine(t, WithForceGoGrep(!backend.wantRG))
		a := writeTestFile(t, root, "a.go", strings.Repeat("hit hit\n", 12))
		b := writeTestFile(t, root, "b.go", "before\nhit\nafter\n")
		writeTestFile(t, root, "other.go", "miss\n")
		req := GrepRequest{Pattern: "hit", Path: ".;a.go", FilesOnly: true, Context: 1}
		res := backend.grep(t, eng, req)
		checkFilesOnlyCounts(t, res, a, b)
		if res.Truncated {
			t.Fatalf("unbudgeted output truncated: %s", res.Output)
		}
		for _, abs := range []string{a, b} {
			if _, ok := edits.Latest(abs); ok {
				t.Errorf("files-only grep seeded %s", abs)
			}
		}
		req.MaxBytes = len("a.go\nb")
		limited := backend.grep(t, eng, req)
		checkFilesOnlyCounts(t, limited, a)
		if !limited.Truncated || !strings.Contains(limited.Output, "a.go") {
			t.Errorf("partial filename counted after byte truncation: %+v", limited)
		}
		req.FilesOnly = false
		req.MaxBytes = 0
		full := backend.grep(t, eng, req)
		if full.MatchCount != 13 || len(full.Files) != 2 || full.Files[0].MatchCount != 12 {
			t.Errorf("normal grep must still report each matching row: %+v", full)
		}
	})
}
