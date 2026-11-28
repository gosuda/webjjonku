package search

import (
	"errors"
	"strings"
	"testing"
)

func TestParseSelectorValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		input          string
		wantPath       string
		wantArtifact   bool
		wantArtifactID int
		wantRaw        bool
		wantNorm       string
		totalLines     int
		wantResolved   []ResolvedRange
	}{
		{
			name:       "bare path",
			input:      "internal/search/read.go",
			wantPath:   "internal/search/read.go",
			wantNorm:   "",
			totalLines: 100,
		},
		{
			name:         "single line",
			input:        "main.go:50",
			wantPath:     "main.go",
			wantNorm:     "50",
			totalLines:   100,
			wantResolved: []ResolvedRange{{Start: 50, End: 50}},
		},
		{
			name:         "inclusive dash range",
			input:        "main.go:50-120",
			wantPath:     "main.go",
			wantNorm:     "50-120",
			totalLines:   200,
			wantResolved: []ResolvedRange{{Start: 50, End: 120}},
		},
		{
			name:         "inclusive dotdot range",
			input:        "main.go:50..120",
			wantPath:     "main.go",
			wantNorm:     "50-120",
			totalLines:   200,
			wantResolved: []ResolvedRange{{Start: 50, End: 120}},
		},
		{
			name:         "open-ended range",
			input:        "main.go:50-",
			wantPath:     "main.go",
			wantNorm:     "50-",
			totalLines:   80,
			wantResolved: []ResolvedRange{{Start: 50, End: 80}},
		},
		{
			name:         "count range",
			input:        "main.go:50+40",
			wantPath:     "main.go",
			wantNorm:     "50-89",
			totalLines:   200,
			wantResolved: []ResolvedRange{{Start: 50, End: 89}},
		},
		{
			name:         "tail range",
			input:        "main.go:-80",
			wantPath:     "main.go",
			wantNorm:     "-80",
			totalLines:   100,
			wantResolved: []ResolvedRange{{Start: 21, End: 100}},
		},
		{
			name:         "tail range clamped when file shorter",
			input:        "main.go:-80",
			wantPath:     "main.go",
			wantNorm:     "-80",
			totalLines:   25,
			wantResolved: []ResolvedRange{{Start: 1, End: 25}},
		},
		{
			name:         "multi-range sorted and merged",
			input:        "main.go:120-160,5-16,17-20",
			wantPath:     "main.go",
			wantNorm:     "5-20,120-160",
			totalLines:   200,
			wantResolved: []ResolvedRange{{Start: 5, End: 20}, {Start: 120, End: 160}},
		},
		{
			name:       "bare raw mode",
			input:      "main.go:raw",
			wantPath:   "main.go",
			wantRaw:    true,
			wantNorm:   "raw",
			totalLines: 50,
		},
		{
			name:         "compound raw prefix",
			input:        "main.go:raw:1-5",
			wantPath:     "main.go",
			wantRaw:      true,
			wantNorm:     "raw:1-5",
			totalLines:   50,
			wantResolved: []ResolvedRange{{Start: 1, End: 5}},
		},
		{
			name:         "compound raw suffix",
			input:        "main.go:1-5:raw",
			wantPath:     "main.go",
			wantRaw:      true,
			wantNorm:     "raw:1-5",
			totalLines:   50,
			wantResolved: []ResolvedRange{{Start: 1, End: 5}},
		},
		{
			name:           "artifact bare URI",
			input:          "artifact://7",
			wantPath:       "artifact://7",
			wantArtifact:   true,
			wantArtifactID: 7,
			wantNorm:       "",
			totalLines:     20,
		},
		{
			name:           "artifact with line range",
			input:          "artifact://1:1-10",
			wantPath:       "artifact://1",
			wantArtifact:   true,
			wantArtifactID: 1,
			wantNorm:       "1-10",
			totalLines:     20,
			wantResolved:   []ResolvedRange{{Start: 1, End: 10}},
		},
		{
			name:           "artifact with raw and range",
			input:          "artifact://12:raw:3+4",
			wantPath:       "artifact://12",
			wantArtifact:   true,
			wantArtifactID: 12,
			wantRaw:        true,
			wantNorm:       "raw:3-6",
			totalLines:     20,
			wantResolved:   []ResolvedRange{{Start: 3, End: 6}},
		},
		{
			name:       "windows drive bare path",
			input:      `C:\a\b.go`,
			wantPath:   `C:\a\b.go`,
			wantNorm:   "",
			totalLines: 50,
		},
		{
			name:         "windows drive path with range",
			input:        `C:\a\b.go:1-5`,
			wantPath:     `C:\a\b.go`,
			wantNorm:     "1-5",
			totalLines:   50,
			wantResolved: []ResolvedRange{{Start: 1, End: 5}},
		},
		{
			name:         "windows drive path with raw range",
			input:        `D:\work\app.go:10..20:raw`,
			wantPath:     `D:\work\app.go`,
			wantRaw:      true,
			wantNorm:     "raw:10-20",
			totalLines:   50,
			wantResolved: []ResolvedRange{{Start: 10, End: 20}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseSelector(tc.input)
			if err != nil {
				t.Fatalf("ParseSelector(%q) unexpected error: %v", tc.input, err)
			}
			if got.Path != tc.wantPath {
				t.Errorf("Path = %q, want %q", got.Path, tc.wantPath)
			}
			if got.IsArtifact != tc.wantArtifact || got.ArtifactID != tc.wantArtifactID {
				t.Errorf("Artifact = (%v, %d), want (%v, %d)", got.IsArtifact, got.ArtifactID, tc.wantArtifact, tc.wantArtifactID)
			}
			if got.Raw != tc.wantRaw {
				t.Errorf("Raw = %v, want %v", got.Raw, tc.wantRaw)
			}
			if got.NormalizedSelector() != tc.wantNorm {
				t.Errorf("NormalizedSelector() = %q, want %q", got.NormalizedSelector(), tc.wantNorm)
			}
			if tc.wantResolved != nil {
				resolved := got.ResolveRanges(tc.totalLines)
				if len(resolved) != len(tc.wantResolved) {
					t.Fatalf("ResolveRanges(%d) = %+v, want %+v", tc.totalLines, resolved, tc.wantResolved)
				}
				for i := range resolved {
					if resolved[i] != tc.wantResolved[i] {
						t.Errorf("ResolveRanges[%d] = %+v, want %+v", i, resolved[i], tc.wantResolved[i])
					}
				}
			}
		})
	}
}

func TestParseSelectorInvalidRejected(t *testing.T) {
	t.Parallel()

	invalid := []string{
		"",
		"   ",
		"main.go:0",
		"main.go:10-5",
		"main.go:10..5",
		"main.go:5+0",
		"main.go:-0",
		"main.go:foo",
		"main.go:raw:raw",
		"main.go:1-5:6-10",
		"main.go:raw:1-5:extra",
		"main.go:",
		"main.go:1-5:",
		"main.go:1-5,",
		"main.go:,1-5",
		"main.go:1..",
		"artifact://",
		"artifact://0",
		"artifact://abc",
		"artifact://1:0",
		":1-5",
	}

	for _, input := range invalid {
		t.Run(input, func(t *testing.T) {
			t.Parallel()
			_, err := ParseSelector(input)
			if err == nil {
				t.Fatalf("ParseSelector(%q) succeeded, expected ErrInvalidSelector", input)
			}
			if !errors.Is(err, ErrInvalidSelector) {
				t.Errorf("ParseSelector(%q) error = %v, want errors.Is(_, ErrInvalidSelector)", input, err)
			}
		})
	}
}

func TestPathTreePrefixFolding(t *testing.T) {
	t.Parallel()

	// Property: direct files are emitted before subdirs in first-seen order,
	// single-child directory chains collapse into "# a/b/c/", and URL-like paths
	// stay at the tree root.
	paths := []string{
		"a/b/c/deep.go",
		"README.md",
		"artifact://3",
		"a/b/c/other.go",
		"cmd/app/main.go",
		"cmd/top.go",
	}

	got := FormatGroupedPaths(paths)
	want := strings.Join([]string{
		"README.md",
		"artifact://3",
		"# a/b/c/",
		"deep.go",
		"other.go",
		"# cmd/",
		"top.go",
		"## app/",
		"main.go",
	}, "\n")

	if got != want {
		t.Fatalf("FormatGroupedPaths mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
	}

	labeled := FormatLabeledPaths([]LabeledPath{
		{Path: "internal/search/read.go", Label: "RW"},
		{Path: "internal/search/grep.go", Label: "Read"},
		{Path: "go.mod", Label: ""},
	})
	wantLabeled := strings.Join([]string{
		"go.mod",
		"# internal/search/",
		"read.go (RW)",
		"grep.go (Read)",
	}, "\n")
	if labeled != wantLabeled {
		t.Fatalf("FormatLabeledPaths mismatch:\ngot:\n%s\n\nwant:\n%s", labeled, wantLabeled)
	}
}

func FuzzParseSelector(f *testing.F) {
	seeds := []string{
		"a.go",
		"a.go:10",
		"a.go:10-20",
		"a.go:10..20",
		"a.go:10-",
		"a.go:10+5",
		"a.go:-25",
		"a.go:5-16,120-160",
		"a.go:raw",
		"a.go:raw:1-5",
		"a.go:1-5:raw",
		"artifact://1:1-10",
		`C:\dir\file.go:1-5`,
		"a.go:0",
		"a.go:99999999999999999999999+1",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		sel, err := ParseSelector(input)
		if err != nil {
			return
		}
		_ = sel.NormalizedSelector()
		resolved := sel.ResolveRanges(100)
		for i := 1; i < len(resolved); i++ {
			if resolved[i].Start <= resolved[i-1].End+1 {
				t.Fatalf("unmerged ranges for %q: %+v", input, resolved)
			}
		}
	})
}
