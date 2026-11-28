package hashline

import (
	"strings"
	"testing"
)

func FuzzParsePatch(f *testing.F) {
	seeds := []string{
		"",
		"*** Begin Patch\n[a.go#5BF9]\nPUT 1.=2:\n+hello\n+world\n*** End Patch\n",
		"[app/[slug]/page.tsx#abcd]\nPUT 1*:\n+export default function() {}\n",
		"[a.go#80BA]\nCUT 1.=3 @buf\nPUT >$ @buf\nMV b.go\n",
		"[a.go#5D05]\nPUT <1:\n+header\nPUT >1*:\n+after\n",
		"[a.md#5BF9]\nPUT 1:\n- bullet 1\n- bullet 2\n",
		"[a.go#5BF9]\nPUT 2.=4:\n-old\n+new\nPUT 2.=4:\n+coalesced\n",
		"[a.go#5BF9]\nCUT 1 @saved\nREM\n",
		"[a.go#5BF9]\n*** Abort\n",
		"[bad]path#5BF9]\nPUT 5.=1:\n+invalid\n",
		"[a.go#5BF9]\nPUT 1-2:\n+\n+- dash\n++ plus\n",
		"[a.go#5BF9]\nPUT 1..2:\nbare line\n",
		"[a.go#5BF9]\nPUT 1\u20262:\n+ellipsis\n",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, input string) {
		patch, err := ParsePatch(input)
		if err != nil {
			return
		}
		if patch == nil {
			t.Fatalf("ParsePatch returned nil patch with nil error")
		}
		for _, sec := range patch.Sections {
			if sec.Path == "" {
				t.Fatalf("parsed section has empty path")
			}
			if len(sec.Tag) != 4 || sec.Tag != strings.ToUpper(sec.Tag) {
				t.Fatalf("parsed section has invalid tag %q", sec.Tag)
			}
			for _, op := range sec.Ops {
				if op.Kind == 0 {
					t.Fatalf("parsed op has zero OpKind")
				}
				if op.Kind == OpPutRange || op.Kind == OpCutRange || op.Kind == OpPasteRange {
					if op.Start < 1 || op.End < op.Start || op.End-op.Start+1 > MaxExpandedRangeLines {
						t.Fatalf("parsed range op violated bounds: %d..%d", op.Start, op.End)
					}
				}
			}
		}
	})
}
