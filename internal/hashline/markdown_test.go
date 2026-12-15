package hashline

import (
	"slices"
	"testing"
)

func TestResolveBlockSkipsFencedHeadingsAndRejectsTheirAnchors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		file   string
		lines  []string
		end    int
		hidden []int
	}{
		{
			file: "guide.md",
			lines: []string{
				"# Guide", "## Install", "   ````sh title=setup", "# comment",
				"```", "## short", "~~~~", "# wrong marker", "```` extra", "# trailing text",
				"    ````", "# indented", "`` ``", "# interrupted", " ````` \t",
				"### Details", "body", "\t", "", "## Next", "keep",
			},
			end:    17,
			hidden: []int{4, 6, 8, 10, 12, 14},
		},
		{
			file: "page.mdx",
			lines: []string{
				"# Guide", "## Install", "~~~jsx title=`example`", "# sample", "   ~~~\t", "## Next", "<Keep />",
			},
			end:    5,
			hidden: []int{4},
		},
		{
			file:   "unfinished.md",
			lines:  []string{"# Guide", "## Install", "~~~", "# code", "```", "## still code", ""},
			end:    7,
			hidden: []int{4, 6},
		},
	} {
		t.Run(tc.file, func(t *testing.T) {
			t.Parallel()
			if end, err := ResolveBlock(tc.file, tc.lines, 2); err != nil || end != tc.end {
				t.Errorf("section ends at %d, err = %v, want line %d", end, err, tc.end)
			}
			for _, line := range tc.hidden {
				if end, err := ResolveBlock(tc.file, tc.lines, line); err == nil || end != 0 {
					t.Errorf("fenced line %d resolved to %d, err = %v, want no block", line, end, err)
				}
			}
		})
	}
}

func TestEnclosingConstructsKeepsRealHeadingsAcrossMarkdownFences(t *testing.T) {
	t.Parallel()

	lines := []string{
		"# Guide", "  ## Install \t", "~~~js", "# sample", "~~~", "body",
		"```sh", "### example", "```", "    ~~~", "`` `", "```bad`info",
		"## Next", "~~~", "# unclosed",
	}
	want := []ConstructFrame{{Kind: "h1", Opener: "# Guide"}, {Kind: "h2", Opener: "## Install"}}
	for _, line := range []int{4, 6, 8, 9} {
		if got := EnclosingConstructs("page.mdx", lines, line); !slices.Equal(got, want) {
			t.Errorf("line %d enclosed by %v, want %v", line, got, want)
		}
	}
	want[1].Opener = "## Next"
	if got := EnclosingConstructs("page.mdx", lines, 15); !slices.Equal(got, want) {
		t.Errorf("unclosed example enclosed by %v, want %v", got, want)
	}
	if end, err := ResolveBlock("page.mdx", lines, 13); err != nil || end != 15 {
		t.Errorf("real heading after fences resolved to %d, err = %v, want line 15", end, err)
	}
}

func TestPutMarkdownBlockRemovesWholeExampleAndKeepsNextSection(t *testing.T) {
	t.Parallel()

	const original = "# Guide\n## Install\n```sh\n# set up\nrun\n```\n\n## Keep\ntext\n"
	fs := newMemFileIO(map[string]string{"guide.md": original})
	patch := "[guide.md#" + FileHash(original) + "]\nPUT 2*:\n+## Updated\n"
	if _, err := NewEditStore().Apply(t.Context(), patch, fs); err != nil {
		t.Fatal(err)
	}
	const want = "# Guide\n## Updated\n\n## Keep\ntext\n"
	if got, ok := fs.get("guide.md"); !ok || got != want {
		t.Errorf("after PUT 2*: got %q, want %q", got, want)
	}
}
