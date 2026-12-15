package search

import (
	"slices"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/workspace"
)

type grepMountFile struct {
	alias   string
	text    string
	matches []GrepMatchPreview
}

func TestGrepMountIdentityAndPagination(t *testing.T) {
	t.Parallel()
	runGrepBackends(t, func(t *testing.T, backend grepBackend) {
		ws, err := workspace.NewManager(nil, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ws.Close() })
		edits := hashline.NewEditStore()
		art := artifact.NewStore(t.TempDir())
		eng := NewEngine(ws, edits, art, nil, WithForceGoGrep(!backend.wantRG))
		roots := []grepMountFile{
			{"alpha", "hit alpha\nblank\nhit last\n", []GrepMatchPreview{{1, "hit alpha"}, {3, "hit last"}}},
			{"beta", "hit beta\nhit middle\nblank\n", []GrepMatchPreview{{1, "hit beta"}, {2, "hit middle"}}},
		}
		for _, r := range roots {
			mount, err := ws.AttachMount(workspace.Mount{Alias: r.alias, Root: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, mount.Root, "a.go", r.text)
		}
		const paths = "beta/a.go;alpha/a.go;a.go;beta"
		res := backend.grep(t, eng, GrepRequest{Path: paths, Pattern: "hit"})
		if res.FileCount != 2 || len(res.Files) != 2 || res.MatchCount != 4 {
			t.Fatalf("distinct mounts or repeated targets merged incorrectly: %+v", res)
		}
		for i, r := range roots {
			f := res.Files[i]
			resolved, err := ws.ResolvePath(f.DisplayPath)
			if err != nil || resolved.AbsPath != f.AbsPath {
				t.Fatalf("%q resolves to %q, want %q: %v", f.DisplayPath, resolved.AbsPath, f.AbsPath, err)
			}
			r.checkTag(t, edits, res.Output, f)
		}
		backend.checkMountPages(t, eng, paths)
		backend.checkMountArtifacts(t, eng, art, paths)
	})
}

func (r grepMountFile) checkTag(t *testing.T, edits *hashline.EditStore, out string, f GrepFileSummary) {
	t.Helper()
	if f.DisplayPath != r.alias+"/a.go" || f.MatchCount != 2 || !slices.Equal(f.Matches, r.matches) {
		t.Errorf("%s summary = %+v", r.alias, f)
	}
	tag := hashline.FileHash(r.text)
	if !strings.Contains(out, r.alias+"/") || !strings.Contains(out, "a.go#"+tag) {
		t.Errorf("missing mount or tag for %s: %s", f.DisplayPath, out)
	}
	snap, ok := edits.ByHash(f.AbsPath, tag)
	if !ok || len(snap.SeenLines) != 2 {
		t.Fatalf("%s: snapshot present=%v, seen=%v", f.DisplayPath, ok, snap.SeenLines)
	}
	for _, m := range r.matches {
		if _, seen := snap.SeenLines[m.Line]; !seen || !strings.Contains(out, m.Text) {
			t.Errorf("missing row %v for %s in output or snapshot", m, f.DisplayPath)
		}
	}
}

func (backend grepBackend) checkMountPages(t *testing.T, eng *Engine, paths string) {
	t.Helper()
	for _, page := range []struct {
		filesOnly bool
		more      bool
	}{{more: true}, {filesOnly: true}} {
		res := backend.grep(t, eng, GrepRequest{Pattern: "hit", Path: paths, FilesOnly: page.filesOnly, Skip: 1, MaxResults: 1})
		if len(res.Files) != 1 || res.Files[0].DisplayPath != "beta/a.go" || res.MatchCount != 1 || res.Truncated != page.more {
			t.Errorf("second page files_only=%t: %+v", page.filesOnly, res)
		}
	}
	single := backend.grep(t, eng, GrepRequest{Pattern: "hit", Path: "beta;beta/a.go", FilesOnly: true})
	if single.Output != "a.go" || len(single.Files) != 1 || single.Files[0].DisplayPath != "a.go" {
		t.Errorf("single-root names changed: %+v", single)
	}
}

func (backend grepBackend) checkMountArtifacts(t *testing.T, eng *Engine, art *artifact.Store, paths string) {
	t.Helper()
	first, err := art.Spill("grep", []byte("hit one\n"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := art.Spill("grep", []byte("hit two\n"))
	if err != nil {
		t.Fatal(err)
	}
	paths += ";" + first.URI + ";" + second.URI + ";" + first.URI
	res := backend.grep(t, eng, GrepRequest{Pattern: "hit", Path: paths, FilesOnly: true})
	assertExactFileSet(t, "mixed roots", extractFilesFromGroupedOutput(res.Output), []string{first.URI, second.URI, "alpha/a.go", "beta/a.go"})
	if res.FileCount != 4 || res.MatchCount != 4 || len(res.Files) != 4 {
		t.Errorf("mixed identities: %+v", res)
	}
	for skip, want := range []string{"alpha/a.go", first.URI, second.URI, "beta/a.go"} {
		page := backend.grep(t, eng, GrepRequest{Pattern: "hit", Path: paths, FilesOnly: true, Skip: skip, MaxResults: 1})
		if len(page.Files) != 1 || page.Files[0].DisplayPath != want || page.MatchCount != 1 || page.Truncated != (skip < 3) {
			t.Errorf("mixed page %d: got %+v, want only %s", skip, page, want)
		}
	}
}
