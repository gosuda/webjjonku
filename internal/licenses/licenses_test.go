package licenses

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedBundleCompletenessAndNoticeSync(t *testing.T) {
	t.Parallel()

	bundle, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if bundle.GoVersion == "" {
		t.Fatal("bundle.GoVersion is empty")
	}
	if len(bundle.Entries) == 0 {
		t.Fatal("bundle.Entries is empty")
	}

	have := indexBundleEntries(t, bundle)
	checkRequiredEntries(t, have)
	checkStdLicenseFile(t, have)
	checkGoModCoverage(t, have)
	checkNoticeSync(t, bundle)
}

func indexBundleEntries(t *testing.T, bundle Bundle) map[string]Entry {
	t.Helper()

	have := make(map[string]Entry, len(bundle.Entries))
	for _, e := range bundle.Entries {
		if e.Module == "" {
			t.Fatal("entry has empty module name")
		}
		if len(e.Files) == 0 {
			t.Fatalf("entry %q has no license files", e.Module)
		}
		for _, f := range e.Files {
			if strings.TrimSpace(f.Content) == "" {
				t.Fatalf("entry %q file %q has empty content", e.Module, f.Path)
			}
		}
		have[e.Module] = e
	}
	return have
}

func checkRequiredEntries(t *testing.T, have map[string]Entry) {
	t.Helper()

	for _, required := range []string{
		"gosuda.org/webjjonku",
		"std",
		"std/vendor/golang.org/x/crypto",
		"std/vendor/golang.org/x/net",
		"std/vendor/golang.org/x/sys",
		"std/vendor/golang.org/x/text",
	} {
		if _, ok := have[required]; !ok {
			t.Errorf("embedded license bundle missing required component %q", required)
		}
	}
}

func checkStdLicenseFile(t *testing.T, have map[string]Entry) {
	t.Helper()

	stdEntry := have["std"]
	hasStdLicense := false
	for _, f := range stdEntry.Files {
		if f.Path == "LICENSE" {
			hasStdLicense = true
		}
	}
	if !hasStdLicense {
		t.Errorf("std entry missing LICENSE file: %+v", stdEntry.Files)
	}
}

func checkGoModCoverage(t *testing.T, have map[string]Entry) {
	t.Helper()

	repoRoot := filepath.Join("..", "..")
	goModBytes, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	for line := range strings.SplitSeq(string(goModBytes), "\n") {
		line = strings.TrimSpace(line)
		if skipGoModLine(line) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.HasPrefix(fields[1], "v") {
			continue
		}
		modPath := fields[0]
		if _, ok := have[modPath]; !ok {
			t.Errorf("go.mod dependency %q is missing from embedded license bundle; run `go generate ./internal/licenses`", modPath)
		}
	}
}

func skipGoModLine(line string) bool {
	return line == "" || strings.HasPrefix(line, "//") ||
		strings.HasPrefix(line, "module ") || strings.HasPrefix(line, "go ") ||
		strings.HasPrefix(line, "require") || line == ")"
}

func checkNoticeSync(t *testing.T, bundle Bundle) {
	t.Helper()

	repoRoot := filepath.Join("..", "..")
	noticeBytes, err := os.ReadFile(filepath.Join(repoRoot, "THIRD_PARTY_LICENSES.txt"))
	if err != nil {
		t.Fatalf("read THIRD_PARTY_LICENSES.txt: %v", err)
	}
	wantText := RenderText(bundle.GoVersion, bundle.Entries)
	if string(noticeBytes) != wantText {
		t.Fatal("THIRD_PARTY_LICENSES.txt is out of sync with internal/licenses/bundle.json; run `go generate ./internal/licenses`")
	}
}

func TestBundleFilter(t *testing.T) {
	t.Parallel()

	bundle, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	if got := bundle.Filter("std"); len(got) != 1 || got[0].Module != "std" {
		t.Fatalf("Filter(std) = %d entries (first=%v), want exact match [std]", len(got), got)
	}
	if got := bundle.Filter("cobra"); len(got) != 1 || got[0].Module != "github.com/spf13/cobra" {
		t.Fatalf("Filter(cobra) = %+v, want cobra", Summaries(got))
	}
	if got := bundle.Filter("stdlib-vendor"); len(got) < 4 {
		t.Fatalf("Filter(stdlib-vendor) = %d entries, want >= 4", len(got))
	}
	if got := bundle.Filter("nonexistent-module-xyz"); len(got) != 0 {
		t.Fatalf("Filter(nonexistent) = %d entries, want 0", len(got))
	}
}
