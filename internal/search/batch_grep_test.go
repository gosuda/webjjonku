package search

import (
	"maps"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/hashline"
)

func TestBatchGrepCommitsOnlyDeliveredRowsPerChat(t *testing.T) {
	t.Parallel()
	runGrepBackends(t, func(t *testing.T, backend grepBackend) {
		root, eng, edits, _ := setupTestEngine(t, WithForceGoGrep(!backend.wantRG))
		text := "context\nhit first\nhit " + strings.Repeat("界", 240) + "\nhit after\nhit dropped " + strings.Repeat("x", 140) + "\nmore context\nprior\n"
		a := writeTestFile(t, root, "a.txt", text)
		b := writeTestFile(t, root, "b.txt", "hit omitted file\n")
		writeTestFile(t, root, "other.txt", strings.Repeat("hit competing request\n", 80))
		tag := edits.RecordSnapshotFor("previous", a, text, []int{7})
		item := BatchItem{Kind: "grep", Grep: &GrepRequest{Pattern: "hit", Path: "a.txt;b.txt", Context: 1}}
		other := BatchItem{Kind: "grep", Grep: &GrepRequest{Pattern: "hit", Path: "other.txt"}}
		req := BatchReadRequest{MaxBytes: 1600, Requests: []BatchItem{item, other, item}}
		for _, chat := range []string{"previous", "fresh"} {
			t.Run(chat, func(t *testing.T) {
				t.Parallel()
				backend.repeatBatch(t, eng, req, chat)
				snap, ok := edits.ByHashFor(chat, a, tag)
				want := map[int]struct{}{1: {}, 2: {}, 4: {}}
				if chat == "previous" {
					want[7] = struct{}{}
				}
				if !ok || !maps.Equal(snap.SeenLines, want) {
					t.Errorf("%s: seen lines %v, want %v", chat, snap.SeenLines, want)
				}
				if _, ok := edits.Latest(b); ok {
					t.Error("batch seeded an entirely omitted file")
				}
				if _, ok := edits.ByHash(a, tag); ok {
					t.Error("explicit chat search leaked to default chat")
				}
			})
		}
	})
}

func (backend grepBackend) repeatBatch(t *testing.T, eng *Engine, req BatchReadRequest, chat string) {
	t.Helper()
	ctx := chatctx.WithID(t.Context(), chat)
	for range 2 {
		res, err := eng.BatchRead(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		checkDeliveredGrepRows(t, res, backend)
	}
}

func checkDeliveredGrepRows(t *testing.T, res BatchReadResult, backend grepBackend) {
	t.Helper()
	if len(res.Items) != 3 || res.Items[2].DuplicateOf != 1 || strings.Count(res.Output, "hit first") != 1 {
		t.Fatalf("unexpected deduplication: %s", res.Output)
	}
	item := res.Items[0]
	if !item.Truncated || !strings.Contains(item.Output, "4:hit after") || strings.Contains(item.Output, "dropped") || strings.Contains(item.Output, "b.txt") {
		t.Fatalf("expected the quota to cut after row four: %s", item.Output)
	}
	meta := item.GrepMeta
	if meta == nil || meta.UsedRipgrep != backend.wantRG {
		t.Fatalf("unexpected grep status: %+v", meta)
	}
	if !meta.Truncated {
		t.Error("grep metadata did not report the batch truncation")
	}
	checkGrepPreviews(t, meta, item.Output)
}

func checkGrepPreviews(t *testing.T, meta *GrepResult, output string) {
	t.Helper()
	if meta.FileCount != 1 || meta.MatchCount != 3 || len(meta.Files) != 1 {
		t.Errorf("metadata describes undelivered results: %+v", meta)
		return
	}
	file := meta.Files[0]
	if file.DisplayPath != "a.txt" || file.MatchCount != 3 || len(file.Matches) != 3 {
		t.Errorf("expected three matching rows in a.txt: %+v", file)
	}
	for i, preview := range file.Matches {
		if preview.Line != i+2 || !strings.Contains(output, preview.Text) {
			t.Errorf("preview not in delivered output: %+v", preview)
		}
	}
}

func TestBatchGrepRecordsOnlyCompleteHeaders(t *testing.T) {
	t.Parallel()
	runGrepBackends(t, func(t *testing.T, backend grepBackend) {
		root, eng, edits, _ := setupTestEngine(t, WithForceGoGrep(!backend.wantRG))
		text := "hit " + strings.Repeat("x", 110) + "\n"
		a := writeTestFile(t, root, "a.txt", text)
		writeTestFile(t, root, "b.txt", text)
		items := []BatchItem{
			{Kind: "grep", Grep: &GrepRequest{Pattern: "hit", Path: "a.txt"}},
			{Kind: "grep", Grep: &GrepRequest{Pattern: "hit", Path: "b.txt"}},
		}
		for _, budget := range []int{80, 200, 512} {
			res, err := eng.BatchRead(t.Context(), BatchReadRequest{Requests: items, MaxBytes: budget})
			if err != nil {
				t.Fatal(err)
			}
			item := res.Items[0]
			meta := item.GrepMeta
			if meta == nil || meta.UsedRipgrep != backend.wantRG || item.Error != "" {
				t.Fatalf("grep failed: %+v", item)
			}
			tag := hashline.FileHash(text)
			snap, recorded := edits.ByHash(a, tag)
			if recorded != (budget >= 200) {
				t.Errorf("budget %d: recorded=%t", budget, recorded)
			}
			checkGrepHeaderBudget(t, item, snap, budget)
		}
	})
}

func checkGrepHeaderBudget(t *testing.T, item BatchItemResult, snap hashline.Snapshot, budget int) {
	t.Helper()
	meta := item.GrepMeta
	if wantHeader := budget >= 200; strings.Contains(item.Output, "a.txt#"+snap.Tag) != wantHeader || (meta.FileCount == 1) != wantHeader {
		t.Errorf("budget %d: files=%d, output=%q", budget, meta.FileCount, item.Output)
	}
	if budget >= 200 && snap.SeenLines == nil {
		t.Errorf("budget %d: unrestricted snapshot", budget)
	}
	_, seen := snap.SeenLines[1]
	if wantLine := budget == 512; seen != wantLine || (meta.MatchCount == 1) != wantLine || strings.Contains(item.Output, "hit ") != wantLine {
		t.Errorf("budget %d: seen=%v, matches=%d, output=%q", budget, snap.SeenLines, meta.MatchCount, item.Output)
	}
}

func TestBatchFilesOnlyDoesNotCountClippedNames(t *testing.T) {
	t.Parallel()
	runGrepBackends(t, func(t *testing.T, backend grepBackend) {
		root, eng, edits, _ := setupTestEngine(t, WithForceGoGrep(!backend.wantRG))
		a := writeTestFile(t, root, "a.go", "hit\nhit\n")
		b := writeTestFile(t, root, "b"+strings.Repeat("界", 42)+".go", "hit\n")
		item := func(pattern string) BatchItem {
			return BatchItem{Kind: "grep", Grep: &GrepRequest{Pattern: pattern, Path: ".", FilesOnly: true}}
		}
		res, err := eng.BatchRead(t.Context(), BatchReadRequest{MaxBytes: 200, Requests: []BatchItem{item("hit"), item("hi")}})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Items) != 2 {
			t.Fatalf("expected two items, got %d: %s", len(res.Items), res.Output)
		}
		for i := range res.Items {
			item := &res.Items[i]
			if !item.Truncated {
				t.Errorf("item %d: expected truncation: %q", i, item.Output)
			}
			if item.GrepMeta == nil {
				t.Errorf("item %d: missing grep metadata: %+v", i, item)
				continue
			}
			if !item.GrepMeta.Truncated {
				t.Errorf("item %d: grep metadata did not report truncation: %+v", i, item.GrepMeta)
			}
			if item.GrepMeta.UsedRipgrep != backend.wantRG {
				t.Errorf("item %d: unexpected grep backend: %+v", i, item.GrepMeta)
			}
			if item.Output == "" || !strings.Contains(item.Output, "a.go") || strings.Contains(item.Output, "界") {
				t.Errorf("item %d: expected a.go without clipped name: %q", i, item.Output)
			}
			checkFilesOnlyCounts(t, *item.GrepMeta, a)
		}
		if _, ok := edits.Latest(a); ok {
			t.Error("batch seeded a.go from files-only grep")
		}
		if _, ok := edits.Latest(b); ok {
			t.Error("batch seeded clipped file from files-only grep")
		}
	})
}
