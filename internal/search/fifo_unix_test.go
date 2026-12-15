//go:build unix

package search

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSpecialFileGuardRejectsNamedPipeWithoutBlocking(t *testing.T) {
	t.Parallel()
	root, eng, _, _, _ := setupTestEngine(t)

	fifoPath := filepath.Join(root, "blocked.pipe")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	writeTestFile(t, root, "normal.txt", "needle here\n")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// ReadFile must reject the FIFO immediately without blocking on open().
	done := make(chan error, 1)
	go func() {
		_, err := eng.ReadFile(ctx, ReadRequest{Path: "blocked.pipe"})
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, ErrSpecialFile) {
			t.Fatalf("ReadFile(FIFO) error = %v, want ErrSpecialFile", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("ReadFile blocked on named pipe FIFO instead of rejecting immediately")
	}

	// Grep on an explicit FIFO target must also reject immediately.
	if _, err := eng.Grep(ctx, GrepRequest{Pattern: "needle", Path: "blocked.pipe"}); !errors.Is(err, ErrSpecialFile) {
		t.Fatalf("Grep(explicit FIFO) error = %v, want ErrSpecialFile", err)
	}

	// Grep walking a directory containing a FIFO must skip it without hanging and still find normal.txt.
	goEng := NewEngine(eng.workspace, eng.edits, eng.artifacts, eng.guard, WithForceGoGrep(true))
	res, err := goEng.Grep(ctx, GrepRequest{Pattern: "needle"})
	if err != nil {
		t.Fatalf("Grep dir with FIFO: %v", err)
	}
	if res.MatchCount != 1 {
		t.Errorf("MatchCount = %d, want 1", res.MatchCount)
	}
}

// Property: formatAndSeedGrepFor checks Lstat and Stat before os.ReadFile, so a FIFO
// or symlink-to-FIFO returns immediately without blocking, remains untagged, and
// records no snapshot in EditStore.
// Seam: Engine.formatAndSeedGrepFor.
// Fault: Calling os.ReadFile directly on a FIFO blocks indefinitely.
func TestFormatAndSeedGrepSkipsFIFOAndSymlinkFIFO(t *testing.T) {
	t.Parallel()
	root, eng, edits, _, _ := setupTestEngine(t)

	fifoPath := filepath.Join(root, "seed.pipe")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	symPath := filepath.Join(root, "sym_seed.pipe")
	if err := syscall.Symlink(fifoPath, symPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	hits := []*grepFileHits{
		{
			displayPath: "seed.pipe",
			rootAbs:     root,
			absPath:     fifoPath,
			lines:       []grepLine{{lineNum: 1, text: "line", isMatch: true}},
		},
		{
			displayPath: "sym_seed.pipe",
			rootAbs:     root,
			absPath:     symPath,
			lines:       []grepLine{{lineNum: 1, text: "line", isMatch: true}},
		},
	}

	done := make(chan GrepResult, 1)
	go func() {
		done <- eng.formatAndSeedGrepFor(context.Background(), hits, DefaultGrepMaxBytes, GrepResult{MatchCount: 2, UsedRipgrep: true})
	}()

	select {
	case res := <-done:
		if strings.Contains(res.Output, "# seed.pipe#") || strings.Contains(res.Output, "# sym_seed.pipe#") {
			t.Errorf("FIFO entries must remain untagged, got:\n%s", res.Output)
		}
		if _, ok := edits.Latest(fifoPath); ok {
			t.Errorf("FIFO must not be snapshotted in EditStore")
		}
		if _, ok := edits.Latest(symPath); ok {
			t.Errorf("symlink-to-FIFO must not be snapshotted in EditStore")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("formatAndSeedGrepFor blocked on FIFO instead of skipping via Lstat/Stat")
	}
}

// Property: For any FIFO placed as root .gitignore, nested sub/.gitignore, or
// symlinked sub/.gitignore -> in-workspace FIFO, Engine.Grep MUST skip the FIFO
// without blocking, complete well under a 2s timeout, keep UsedRipgrep=true on
// the default engine, and produce 100% identical file sets between ripgrep and
// Pure Go RE2.
// Seam: Engine.Grep (WithForceGoGrep(false) vs WithForceGoGrep(true)).
// Independent oracle: expected workspace files derived from directory layout
// (ignoring invalid FIFO .gitignore entries) and strict wall-clock completion
// bound (<2s context timeout).
// Fault detected: Invoking rg without --no-ignore causes rg to open FIFO
// .gitignore files directly and hang indefinitely until context deadline.
func TestGrepFIFOGitignoreNoHangAndParity(t *testing.T) {
	t.Parallel()

	hasRG := false
	if _, err := exec.LookPath("rg"); err == nil {
		hasRG = true
	}

	const token = "FIFO_GITIGNORE_ORACLE_TOKEN"

	cases := []struct {
		name  string
		path  string
		setup func(t *testing.T, root string)
		want  []string
	}{
		{
			name: "root_fifo_gitignore",
			path: ".",
			setup: func(t *testing.T, root string) {
				t.Helper()
				if err := syscall.Mkfifo(filepath.Join(root, ".gitignore"), 0o600); err != nil {
					t.Fatalf("Mkfifo(.gitignore): %v", err)
				}
			},
			want: []string{"app.go", "sub/deep.go"},
		},
		{
			name: "nested_fifo_gitignore_from_root",
			path: ".",
			setup: func(t *testing.T, root string) {
				t.Helper()
				if err := syscall.Mkfifo(filepath.Join(root, "sub", ".gitignore"), 0o600); err != nil {
					t.Fatalf("Mkfifo(sub/.gitignore): %v", err)
				}
			},
			want: []string{"app.go", "sub/deep.go"},
		},
		{
			name: "nested_fifo_gitignore_direct_sub",
			path: "sub",
			setup: func(t *testing.T, root string) {
				t.Helper()
				if err := syscall.Mkfifo(filepath.Join(root, "sub", ".gitignore"), 0o600); err != nil {
					t.Fatalf("Mkfifo(sub/.gitignore): %v", err)
				}
			},
			want: []string{"sub/deep.go"},
		},
		{
			name: "nested_symlink_to_fifo_gitignore",
			path: "sub",
			setup: func(t *testing.T, root string) {
				t.Helper()
				fifoPath := filepath.Join(root, "myfifo")
				if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
					t.Fatalf("Mkfifo(myfifo): %v", err)
				}
				if err := os.Symlink(fifoPath, filepath.Join(root, "sub", ".gitignore")); err != nil {
					t.Fatalf("Symlink(sub/.gitignore -> myfifo): %v", err)
				}
			},
			want: []string{"sub/deep.go"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, rgEng, _, _, _ := setupTestEngine(t, WithForceGoGrep(false))
			goEng := NewEngine(rgEng.workspace, rgEng.edits, rgEng.artifacts, rgEng.guard, WithForceGoGrep(true))

			writeTestFile(t, root, "app.go", token+" root\n")
			writeTestFile(t, root, "sub/deep.go", token+" sub\n")
			tc.setup(t, root)

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			req := GrepRequest{
				Pattern:   token,
				Path:      tc.path,
				FilesOnly: true,
			}

			goRes, err := goEng.Grep(ctx, req)
			if err != nil {
				t.Fatalf("go Grep(%q): %v", tc.path, err)
			}
			assertExactFileSet(t, "pure_go_re2", extractFilesFromGroupedOutput(goRes.Output), tc.want)

			if !hasRG {
				return
			}

			start := time.Now()
			rgRes, err := rgEng.Grep(ctx, req)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("rg Grep(%q) failed after %v: %v", tc.path, elapsed, err)
			}
			if !rgRes.UsedRipgrep {
				t.Fatalf("expected UsedRipgrep=true for %q", tc.path)
			}
			if elapsed > 1*time.Second {
				t.Errorf("rg Grep(%q) took %v, expected immediate completion without FIFO stall", tc.path, elapsed)
			}
			assertExactFileSet(t, "rg", extractFilesFromGroupedOutput(rgRes.Output), tc.want)
			if rgRes.Output != goRes.Output {
				t.Errorf("rg vs pure Go diverged:\n--- rg ---\n%s\n--- go ---\n%s", rgRes.Output, goRes.Output)
			}
		})
	}
}
