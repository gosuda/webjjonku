package hashline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestStaleTagRecoveryPositiveAndBOFEOFDrift(t *testing.T) {
	t.Parallel()

	t.Run("positive_uniform_shift_recovery", func(t *testing.T) {
		t.Parallel()
		stale := strings.Join([]string{
			"package demo",
			"",
			"func target() int {",
			"\tx := 10",
			"\ty := 20",
			"\treturn x + y",
			"}",
			"",
		}, "\n")
		// External edit prepends 4 lines at top (uniform offset +4 for target).
		current := strings.Join([]string{
			"package demo",
			"",
			"// external comment 1",
			"// external comment 2",
			"func helper() {}",
			"",
			"func target() int {",
			"\tx := 10",
			"\ty := 20",
			"\treturn x + y",
			"}",
			"",
		}, "\n")

		store := NewEditStore()
		staleTag := store.RecordSnapshot("/demo.go", stale, nil)
		fs := newMemFileIO(map[string]string{"demo.go": current})

		patch := fmt.Sprintf("[demo.go#%s]\nPUT 5:\n+\ty := 99\n", staleTag)
		res, err := store.Apply(context.Background(), patch, fs)
		if err != nil {
			t.Fatalf("expected positive stale recovery to succeed, got %v", err)
		}
		got, _ := fs.get("demo.go")
		if !strings.Contains(got, "\ty := 99\n") || !strings.Contains(got, "func helper() {}") {
			t.Fatalf("unexpected recovered file:\n%s", got)
		}
		if len(res.Warnings) == 0 {
			t.Fatalf("expected recovery warning")
		}
	})

	t.Run("headtail_bof_eof_drift_warning", func(t *testing.T) {
		t.Parallel()
		stale := "line1\nline2\n"
		current := "changed1\nchanged2\nchanged3\n"
		store := NewEditStore()
		staleTag := store.RecordSnapshot("/log.txt", stale, nil)
		fs := newMemFileIO(map[string]string{"log.txt": current})

		patch := fmt.Sprintf("[log.txt#%s]\nPUT <1:\n+header\nPUT >$:\n+footer\n", staleTag)
		res, err := store.Apply(context.Background(), patch, fs)
		if err != nil {
			t.Fatalf("expected BOF/EOF-only edit to apply on stale tag, got %v", err)
		}
		got, _ := fs.get("log.txt")
		if got != "header\nchanged1\nchanged2\nchanged3\nfooter\n" {
			t.Fatalf("unexpected BOF/EOF drift result: %q", got)
		}
		foundWarn := false
		for _, w := range res.Warnings {
			if strings.Contains(w, "HEADTAIL_DRIFT_WARNING") {
				foundWarn = true
			}
		}
		if !foundWarn {
			t.Fatalf("expected HEADTAIL_DRIFT_WARNING, got %v", res.Warnings)
		}
	})

	t.Run("bare_mv_and_rem_always_reject_on_stale_tag", func(t *testing.T) {
		t.Parallel()
		stale := "a\nb\n"
		current := "a\nb\nc\n"
		store := NewEditStore()
		staleTag := store.RecordSnapshot("/a.txt", stale, nil)
		fs := newMemFileIO(map[string]string{"a.txt": current})

		if _, err := store.Apply(context.Background(), fmt.Sprintf("[a.txt#%s]\nMV b.txt\n", staleTag), fs); !errors.Is(err, ErrTagMismatch) {
			t.Fatalf("expected bare MV on stale tag to reject with ErrTagMismatch, got %v", err)
		}
		if _, err := store.Apply(context.Background(), fmt.Sprintf("[a.txt#%s]\nREM\n", staleTag), fs); !errors.Is(err, ErrTagMismatch) {
			t.Fatalf("expected REM on stale tag to reject with ErrTagMismatch, got %v", err)
		}
	})
}

func TestStaleTagGuard1AdjacentContext(t *testing.T) {
	t.Parallel()

	// Positive (unique anchor, 1 neighbor changed, 1 neighbor still maps at same offset).
	t.Run("positive_unique_anchor_one_neighbor_intact", func(t *testing.T) {
		t.Parallel()
		stale := "top\nneighbor_before\nunique_anchor_line\nneighbor_after\nbottom\n"
		current := "prefix\ntop\nCHANGED_BEFORE\nunique_anchor_line\nneighbor_after\nbottom\n"

		store := NewEditStore()
		staleTag := store.RecordSnapshot("/g1.txt", stale, nil)
		fs := newMemFileIO(map[string]string{"g1.txt": current})

		patch := fmt.Sprintf("[g1.txt#%s]\nPUT 3:\n+unique_anchor_updated\n", staleTag)
		if _, err := store.Apply(context.Background(), patch, fs); err != nil {
			t.Fatalf("expected Guard 1 to allow unique anchor with 1 intact neighbor, got %v", err)
		}
	})

	// Negative (unique anchor, BOTH immediate neighbors changed).
	t.Run("negative_unique_anchor_both_neighbors_changed", func(t *testing.T) {
		t.Parallel()
		stale := "top\nneighbor_before\nunique_anchor_line\nneighbor_after\nbottom\n"
		current := "prefix\ntop\nCHANGED_BEFORE\nunique_anchor_line\nCHANGED_AFTER\nbottom\n"

		store := NewEditStore()
		staleTag := store.RecordSnapshot("/g1.txt", stale, nil)
		fs := newMemFileIO(map[string]string{"g1.txt": current})

		patch := fmt.Sprintf("[g1.txt#%s]\nPUT 3:\n+unique_anchor_updated\n", staleTag)
		_, err := store.Apply(context.Background(), patch, fs)
		var mismatch *TagMismatchError
		if !errors.As(err, &mismatch) || !strings.Contains(mismatch.Reason, "guard 1") {
			t.Fatalf("expected Guard 1 TagMismatchError, got %v", err)
		}
	})

	// Negative (duplicate anchor line, only 1 neighbor matches; duplicate requires ALL existing neighbors).
	t.Run("negative_duplicate_anchor_one_neighbor_changed", func(t *testing.T) {
		t.Parallel()
		stale := "top\nbefore_1\ndup_anchor\nafter_1\nsep\nbefore_2\ndup_anchor\nafter_2\n"
		current := "added\ntop\nCHANGED_BEFORE_1\ndup_anchor\nafter_1\nsep\nbefore_2\ndup_anchor\nafter_2\n"

		store := NewEditStore()
		staleTag := store.RecordSnapshot("/g1dup.txt", stale, nil)
		fs := newMemFileIO(map[string]string{"g1dup.txt": current})

		patch := fmt.Sprintf("[g1dup.txt#%s]\nPUT 3:\n+edited_dup\n", staleTag)
		_, err := store.Apply(context.Background(), patch, fs)
		var mismatch *TagMismatchError
		if !errors.As(err, &mismatch) || !strings.Contains(mismatch.Reason, "guard 1") {
			t.Fatalf("expected Guard 1 rejection for duplicate anchor with changed neighbor, got %v", err)
		}
	})

	// Positive (duplicate anchor line, BOTH neighbors intact with same offset).
	t.Run("positive_duplicate_anchor_all_neighbors_intact", func(t *testing.T) {
		t.Parallel()
		stale := "top\nbefore_1\ndup_anchor\nafter_1\nsep\nbefore_2\ndup_anchor\nafter_2\n"
		current := "added\ntop\nbefore_1\ndup_anchor\nafter_1\nsep\nbefore_2\ndup_anchor\nafter_2\n"

		store := NewEditStore()
		staleTag := store.RecordSnapshot("/g1dup.txt", stale, nil)
		fs := newMemFileIO(map[string]string{"g1dup.txt": current})

		patch := fmt.Sprintf("[g1dup.txt#%s]\nPUT 3:\n+edited_dup\n", staleTag)
		if _, err := store.Apply(context.Background(), patch, fs); err != nil {
			t.Fatalf("expected Guard 1 pass when all neighbors of duplicate anchor match, got %v", err)
		}
	})
}

func TestStaleTagGuard2UniformOffset(t *testing.T) {
	t.Parallel()

	stale := "a1\nanchor_first\na3\nmid\nb1\nanchor_second\nb3\n"
	// Insert 1 line before first anchor (+1), and 2 more lines before second anchor (+3).
	current := "ins0\na1\nanchor_first\na3\nmid\nins1\nins2\nb1\nanchor_second\nb3\n"

	store := NewEditStore()
	staleTag := store.RecordSnapshot("/g2.txt", stale, nil)
	fs := newMemFileIO(map[string]string{"g2.txt": current})

	patch := fmt.Sprintf("[g2.txt#%s]\nPUT 2:\n+FIRST_NEW\nPUT 6:\n+SECOND_NEW\n", staleTag)
	_, err := store.Apply(context.Background(), patch, fs)
	var mismatch *TagMismatchError
	if !errors.As(err, &mismatch) || !strings.Contains(mismatch.Reason, "guard 2") {
		t.Fatalf("expected Guard 2 (non-uniform offset) rejection, got %v", err)
	}
}

func TestStaleTagGuard3SyntaxContextPreservation(t *testing.T) {
	t.Parallel()

	// Anchor lines inside func alpha() slide into func beta() (different opener).
	// Neighbors before and after inside the body are unchanged so Guards 1 & 2 pass!
	stale := strings.Join([]string{
		"package demo",
		"func alpha() int {",
		"\tpre := 1",
		"\tval := 42",
		"\tpost := 2",
		"\treturn pre + val + post",
		"}",
		"",
	}, "\n")
	current := strings.Join([]string{
		"package demo",
		"func beta() int {",
		"\tpre := 1",
		"\tval := 42",
		"\tpost := 2",
		"\treturn pre + val + post",
		"}",
		"",
	}, "\n")

	store := NewEditStore()
	staleTag := store.RecordSnapshot("/g3.go", stale, nil)
	fs := newMemFileIO(map[string]string{"g3.go": current})

	patch := fmt.Sprintf("[g3.go#%s]\nPUT 4:\n+\tval := 100\n", staleTag)
	_, err := store.Apply(context.Background(), patch, fs)
	var mismatch *TagMismatchError
	if !errors.As(err, &mismatch) || !strings.Contains(mismatch.Reason, "guard 3") {
		t.Fatalf("expected Guard 3 (syntax context changed) rejection, got %v", err)
	}
}

func TestStaleTagGuard4UnshiftedMislanding(t *testing.T) {
	t.Parallel()

	// Stale file has alphaWork at lines 2..5 and betaWork at lines 6..9.
	stale := strings.Join([]string{
		"package demo",
		"func alphaWork() int {",
		"\talphaCount := computeAlphaTotal(10)",
		"\treturn alphaCount + 1",
		"}",
		"func betaWork() int {",
		"\tbetaCount := computeBetaTotal(20)",
		"\treturn betaCount + 2",
		"}",
		"",
	}, "\n")
	// Current file prepends a 4-line zeroWork function (uniform shift +4 for both alphaWork and betaWork).
	current := strings.Join([]string{
		"package demo",
		"func zeroWork() int {",
		"\tzeroVal := computeZeroTotal(0)",
		"\treturn zeroVal",
		"}",
		"func alphaWork() int {",
		"\talphaCount := computeAlphaTotal(10)",
		"\treturn alphaCount + 1",
		"}",
		"func betaWork() int {",
		"\tbetaCount := computeBetaTotal(20)",
		"\treturn betaCount + 2",
		"}",
		"",
	}, "\n")

	store := NewEditStore()
	staleTag := store.RecordSnapshot("/g4.go", stale, nil)
	fs := newMemFileIO(map[string]string{"g4.go": current})

	// Model got current lines 6..9 (alphaWork) from grep, but paired them with staleTag!
	// In stale, lines 6..9 are betaWork, which maps cleanly to lines 10..13 with uniform offset +4
	// (Guards 1, 2, and 3 all pass!).
	// Guard 4 detects that replacement body keeps alphaWork lines from unshifted positions 6..9!
	patch := fmt.Sprintf(`[g4.go#%s]
PUT 6.=9:
+func alphaWork() int {
+	alphaCount := computeAlphaTotal(10)
+	return alphaCount + 999
+}
`, staleTag)

	_, err := store.Apply(context.Background(), patch, fs)
	var mismatch *TagMismatchError
	if !errors.As(err, &mismatch) || !strings.Contains(mismatch.Reason, "guard 4") {
		t.Fatalf("expected Guard 4 (unshifted mislanding) rejection, got %v", err)
	}
}

func TestStaleTagGuard5SyntaxRegressionAndClipboardIsolation(t *testing.T) {
	t.Parallel()

	stale := strings.Join([]string{
		"package demo",
		"",
		"func calc() int {",
		"\ta := 1",
		"\tb := 2",
		"\treturn a + b",
		"}",
		"",
	}, "\n")
	current := strings.Join([]string{
		"package demo",
		"// shift 1",
		"// shift 2",
		"",
		"func calc() int {",
		"\ta := 1",
		"\tb := 2",
		"\treturn a + b",
		"}",
		"",
	}, "\n")

	store := NewEditStore()
	staleTag := store.RecordSnapshot("/g5.go", stale, nil)
	fs := newMemFileIO(map[string]string{"g5.go": current})

	// Remapped edit cuts line 4 into @reg and replaces line 5 with broken Go syntax (unclosed brace).
	// Guards 1..4 pass, Guard 5 catches syntax regression AND must NOT commit @reg!
	patch := fmt.Sprintf("[g5.go#%s]\nCUT 4 @leaked\nPUT 5:\n+\tb := func() { broken(\n", staleTag)
	_, err := store.Apply(context.Background(), patch, fs)
	var mismatch *TagMismatchError
	if !errors.As(err, &mismatch) || !strings.Contains(mismatch.Reason, "guard 5") {
		t.Fatalf("expected Guard 5 (syntax regression) rejection, got %v", err)
	}

	// Verify mismatch reply contains actual [PATH#ACTUAL_TAG], *N:TEXT anchor, N:TEXT +/-2 context,
	// AND automatically recorded those displayed lines in EditStore under actualTag!
	actualTag := FileHash(current)
	if !strings.Contains(mismatch.ReplyBody, fmt.Sprintf("[g5.go#%s]", actualTag)) {
		t.Fatalf("mismatch reply missing actual tag header:\n%s", mismatch.ReplyBody)
	}
	if !strings.Contains(mismatch.ReplyBody, "*4:") && !strings.Contains(mismatch.ReplyBody, "*5:") {
		t.Fatalf("mismatch reply missing *N: anchor prefix:\n%s", mismatch.ReplyBody)
	}
	snap, ok := store.ByHash("/g5.go", actualTag)
	if !ok {
		t.Fatalf("mismatch reply should have recorded snapshot under actualTag %s", actualTag)
	}
	if _, seen := snap.SeenLines[5]; !seen {
		t.Fatalf("mismatch context lines should have been recorded into SeenLines, got %v", snap.SeenLines)
	}

	// Verify @leaked clipboard register was NOT committed after Guard 5 rejected recovery.
	pasteCheck := fmt.Sprintf("[g5.go#%s]\nPUT >$ @leaked\n", actualTag)
	if _, err := store.Apply(context.Background(), pasteCheck, fs); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("expected @leaked to remain uncommitted after Guard 5 rollback, got %v", err)
	}

	// Positive Guard 4 check: legitimately editing betaWork at stale lines 6..9 succeeds onto lines 10..13.
	t.Run("positive_guard4_legitimate_target_edit", func(t *testing.T) {
		t.Parallel()
		stale := strings.Join([]string{
			"package demo",
			"func alphaWork() int {",
			"\talphaCount := computeAlphaTotal(10)",
			"\treturn alphaCount + 1",
			"}",
			"func betaWork() int {",
			"\tbetaCount := computeBetaTotal(20)",
			"\treturn betaCount + 2",
			"}",
			"",
		}, "\n")
		current := strings.Join([]string{
			"package demo",
			"func zeroWork() int {",
			"\tzeroVal := computeZeroTotal(0)",
			"\treturn zeroVal",
			"}",
			"func alphaWork() int {",
			"\talphaCount := computeAlphaTotal(10)",
			"\treturn alphaCount + 1",
			"}",
			"func betaWork() int {",
			"\tbetaCount := computeBetaTotal(20)",
			"\treturn betaCount + 2",
			"}",
			"",
		}, "\n")
		st := NewEditStore()
		sTag := st.RecordSnapshot("/g4ok.go", stale, nil)
		mfs := newMemFileIO(map[string]string{"g4ok.go": current})
		okPatch := fmt.Sprintf(`[g4ok.go#%s]
PUT 6.=9:
+func betaWork() int {
+	betaCount := computeBetaTotal(20)
+	return betaCount + 999
+}
`, sTag)
		if _, err := st.Apply(context.Background(), okPatch, mfs); err != nil {
			t.Fatalf("expected legitimate remapped edit of betaWork to pass Guard 4, got %v", err)
		}
		got, _ := mfs.get("g4ok.go")
		if !strings.Contains(got, "return betaCount + 999") || !strings.Contains(got, "return alphaCount + 1") {
			t.Fatalf("unexpected file after positive Guard 4 recovery:\n%s", got)
		}
	})

	// Non-Go Guard 5 check: balanced delimiter syntax regression on .ts file.
	t.Run("negative_guard5_non_go_balanced_delimiters", func(t *testing.T) {
		t.Parallel()
		stale := "function run() {\n  const x = 1;\n  const y = 2;\n  return x + y;\n}\n"
		current := "// shifted\n// shifted 2\nfunction run() {\n  const x = 1;\n  const y = 2;\n  return x + y;\n}\n"
		st := NewEditStore()
		sTag := st.RecordSnapshot("/app.ts", stale, nil)
		mfs := newMemFileIO(map[string]string{"app.ts": current})

		badTS := fmt.Sprintf("[app.ts#%s]\nPUT 3:\n+  const y = (2 + 3;\n", sTag)
		_, err := st.Apply(context.Background(), badTS, mfs)
		var mm *TagMismatchError
		if !errors.As(err, &mm) || !strings.Contains(mm.Reason, "guard 5") {
			t.Fatalf("expected Guard 5 rejection on broken TS delimiters, got %v", err)
		}
	})
}

func TestStaleTagRecoverySeenLinesProvenance(t *testing.T) {
	t.Parallel()

	// Property: When a retained stale snapshot has restricted SeenLines, stale-tag
	// recovery MUST reject any patch targeting an unseen anchor line with ErrTagMismatch,
	// leave disk untouched, return #ACTUAL_TAG context, and record displayed lines.
	stale := strings.Join([]string{
		"package demo",
		"",
		"func work() int {",
		"\ta := 1",
		"\tb := 2",
		"\tc := 3",
		"\td := 4",
		"\treturn a + b + c + d",
		"}",
		"",
	}, "\n")
	current := "// external change\n" + stale
	actualTag := FileHash(current)

	t.Run("partial_read_unseen_anchor_rejected", func(t *testing.T) {
		t.Parallel()
		store := NewEditStore()
		staleTag := store.RecordSnapshot("/unseen_stale.go", stale, []int{1})
		fs := newMemFileIO(map[string]string{"unseen_stale.go": current})

		patch := fmt.Sprintf("[unseen_stale.go#%s]\nPUT 6.=6:\n+\tc := 999\n", staleTag)
		_, err := store.Apply(context.Background(), patch, fs)
		var mismatch *TagMismatchError
		if !errors.As(err, &mismatch) || !errors.Is(err, ErrTagMismatch) {
			t.Fatalf("expected ErrTagMismatch for stale edit on unseen line 6, got %v", err)
		}
		got, _ := fs.get("unseen_stale.go")
		if got != current {
			t.Fatalf("disk file must remain untouched on unseen stale rejection, got:\n%s", got)
		}
		if !strings.Contains(mismatch.ReplyBody, fmt.Sprintf("[unseen_stale.go#%s]", actualTag)) {
			t.Fatalf("mismatch reply missing actual tag #%s:\n%s", actualTag, mismatch.ReplyBody)
		}
		snap, ok := store.ByHash("/unseen_stale.go", actualTag)
		if !ok {
			t.Fatalf("expected mismatch reply to record snapshot under actualTag %s", actualTag)
		}
		if _, seen := snap.SeenLines[6]; !seen {
			t.Fatalf("expected mismatch context around anchor 6 recorded as seen, got %v", snap.SeenLines)
		}
	})

	t.Run("grep_header_only_seen_zero_rejected", func(t *testing.T) {
		t.Parallel()
		store := NewEditStore()
		staleTag := store.RecordSnapshot("/grep_only.go", stale, []int{0})
		fs := newMemFileIO(map[string]string{"grep_only.go": current})

		patch := fmt.Sprintf("[grep_only.go#%s]\nPUT 5.=5:\n+\tb := 222\n", staleTag)
		_, err := store.Apply(context.Background(), patch, fs)
		if !errors.Is(err, ErrTagMismatch) {
			t.Fatalf("expected ErrTagMismatch for grep header-only stale snapshot, got %v", err)
		}
		got, _ := fs.get("grep_only.go")
		if got != current {
			t.Fatalf("disk file must remain untouched for grep header-only stale rejection, got:\n%s", got)
		}
	})

	t.Run("partial_read_seen_anchor_still_recovers", func(t *testing.T) {
		t.Parallel()
		store := NewEditStore()
		staleTag := store.RecordSnapshot("/seen_stale.go", stale, []int{1, 6})
		fs := newMemFileIO(map[string]string{"seen_stale.go": current})

		patch := fmt.Sprintf("[seen_stale.go#%s]\nPUT 6.=6:\n+\tc := 999\n", staleTag)
		if _, err := store.Apply(context.Background(), patch, fs); err != nil {
			t.Fatalf("expected stale recovery to succeed when anchor line 6 was seen, got %v", err)
		}
		got, _ := fs.get("seen_stale.go")
		if !strings.Contains(got, "\tc := 999\n") {
			t.Fatalf("expected line 6 updated after shift, got:\n%s", got)
		}
	})
}

func TestStaleTagGuard5RustLifetimesAndCharLiterals(t *testing.T) {
	t.Parallel()

	t.Run("parses_cleanly_rust_lifetimes_and_char_literals", func(t *testing.T) {
		t.Parallel()
		validRust := strings.Join([]string{
			"pub fn borrow<'a>(s: &'a str, fallback: &'static str) -> &'a str {",
			"    let _any: &_ = s;",
			"    let _open = '{';",
			"    let _quote = '\\'';",
			"    let _slash = '\\\\';",
			"    let _nl = '\\n';",
			"    let _hex = '\\x7F';",
			"    let _uni = '\\u{1F600}';",
			"    let _hangul = '한';",
			"    'outer: loop {",
			"        if !s.is_empty() {",
			"            break 'outer s;",
			"        }",
			"        let _ = fallback;",
			"        break 'outer \"\";",
			"    }",
			"}",
			"",
		}, "\n")
		if !ParsesCleanly("lib.rs", validRust) {
			t.Fatalf("expected valid Rust with lifetimes, labels, and char literals to parse cleanly")
		}

		brokenRust := strings.Replace(validRust, "let _any: &_ = s;", "let b = { broken;", 1)
		if ParsesCleanly("lib.rs", brokenRust) {
			t.Fatalf("expected unbalanced Rust file to fail ParsesCleanly")
		}
	})

	t.Run("guard5_rejects_unbalanced_edit_in_rust_file_with_lifetimes", func(t *testing.T) {
		t.Parallel()
		stale := strings.Join([]string{
			"pub fn borrow<'a>(s: &'a str) -> &'a str {",
			"    let a = s.len();",
			"    let b = a + 1;",
			"    let _ = b;",
			"    s",
			"}",
			"",
		}, "\n")
		current := "// shifted 1\n// shifted 2\n" + stale

		store := NewEditStore()
		staleTag := store.RecordSnapshot("/lib.rs", stale, nil)
		fs := newMemFileIO(map[string]string{"lib.rs": current})

		badPatch := fmt.Sprintf("[lib.rs#%s]\nPUT 3:\n+    let b = { broken;\n", staleTag)
		_, err := store.Apply(context.Background(), badPatch, fs)
		var mismatch *TagMismatchError
		if !errors.As(err, &mismatch) || !errors.Is(err, ErrTagMismatch) || !strings.Contains(mismatch.Reason, "guard 5") {
			t.Fatalf("expected Guard 5 ErrTagMismatch on unbalanced Rust edit, got %v", err)
		}
		got, _ := fs.get("lib.rs")
		if got != current {
			t.Fatalf("lib.rs must NOT be corrupted when Guard 5 rejects, got:\n%s", got)
		}
	})

	t.Run("rust_valid_stale_edit_recovers", func(t *testing.T) {
		t.Parallel()
		stale := strings.Join([]string{
			"pub fn borrow<'a>(s: &'a str) -> &'a str {",
			"    let a = s.len();",
			"    let b = a + 1;",
			"    let _ = b;",
			"    s",
			"}",
			"",
		}, "\n")
		current := "// shifted 1\n// shifted 2\n" + stale

		store := NewEditStore()
		staleTag := store.RecordSnapshot("/lib.rs", stale, nil)
		fs := newMemFileIO(map[string]string{"lib.rs": current})

		goodPatch := fmt.Sprintf("[lib.rs#%s]\nPUT 3:\n+    let b = a + 2;\n", staleTag)
		if _, err := store.Apply(context.Background(), goodPatch, fs); err != nil {
			t.Fatalf("expected balanced Rust stale recovery to succeed, got %v", err)
		}
		got, _ := fs.get("lib.rs")
		if !strings.Contains(got, "    let b = a + 2;\n") {
			t.Fatalf("expected balanced Rust update applied, got:\n%s", got)
		}
	})
}
