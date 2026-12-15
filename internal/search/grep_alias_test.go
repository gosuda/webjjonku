package search

import (
	"path/filepath"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/workspace"
)

func TestGrepPathsRemainUsableWhenAMountAliasIsShadowed(t *testing.T) {
	t.Parallel()
	runGrepBackends(t, func(t *testing.T, backend grepBackend) {
		ws, err := workspace.NewManager(nil, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ws.Close() })
		mount := func(name string) string {
			t.Helper()
			m, err := ws.AttachMount(workspace.Mount{Alias: name, Root: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			return m.Root
		}
		alpha, beta := mount("alpha"), mount("beta")
		a := writeTestFile(t, alpha, "src/a.go", "hit alpha\n")
		b := writeTestFile(t, beta, "src/a.go", "hit beta\n")
		local := writeTestFile(t, alpha, "beta/src/a.go", "hit local\n")
		edits := hashline.NewEditStore()
		eng := NewEngine(ws, edits, nil, nil, WithForceGoGrep(!backend.wantRG))
		req := GrepRequest{Pattern: "hit", Path: "alpha/src;" + filepath.Join(beta, "src")}
		res := backend.grep(t, eng, req)
		checkShadowedGrep(t, ws, edits, res, map[string]string{a: "hit alpha", b: "hit beta"})
		req.FilesOnly = true
		files := backend.grep(t, eng, req)
		assertExactFileSet(t, "addressable paths", extractFilesFromGroupedOutput(files.Output), []string{"alpha/src/a.go", filepath.ToSlash(b)})
		direct := backend.grep(t, eng, GrepRequest{Pattern: "hit", Path: "beta/src"})
		if len(direct.Files) != 1 || direct.Files[0].AbsPath != local || !strings.Contains(direct.Output, "hit local") {
			t.Errorf("shadowing child no longer wins: %+v", direct)
		}
	})
}

func checkShadowedGrep(t *testing.T, ws *workspace.Manager, edits *hashline.EditStore, res GrepResult, want map[string]string) {
	t.Helper()
	for _, file := range res.Files {
		line, ok := want[file.AbsPath]
		if !ok {
			t.Fatalf("unexpected or repeated file: %+v", file)
		}
		delete(want, file.AbsPath)
		resolved, err := ws.ResolvePath(file.DisplayPath)
		if err != nil || resolved.AbsPath != file.AbsPath {
			t.Errorf("%q resolves to %q, want %q: %v", file.DisplayPath, resolved.AbsPath, file.AbsPath, err)
		}
		tag := hashline.FileHash(line + "\n")
		header := "# " + filepath.ToSlash(filepath.Dir(file.DisplayPath)) + "/\n## a.go#" + tag + "\n1:" + line
		if !strings.Contains(res.Output, header) {
			t.Errorf("path, tag and match separated for %s: %s", file.DisplayPath, res.Output)
		}
		snap, ok := edits.ByHash(file.AbsPath, tag)
		if _, seen := snap.SeenLines[1]; !ok || !seen {
			t.Errorf("no editable hit in %s", file.AbsPath)
		}
	}
	if len(want) != 0 {
		t.Errorf("lost files: %v", want)
	}
}
