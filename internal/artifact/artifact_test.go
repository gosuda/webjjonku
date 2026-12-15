package artifact

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestStoreSpillReadRangeListAndPreexistingScan(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	sessDir := filepath.Join(ws, ".webjjonku", "artifacts", "sess1")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatalf("mkdir sessDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "5.log"), []byte("preexisting\n"), 0o600); err != nil {
		t.Fatalf("write preexisting: %v", err)
	}

	store := NewStore(ws)

	assertBadSessionIDs(t, store)
	payload1, ref1 := spillFirstArtifact(t, store)
	checkReadRange(t, store, ref1, payload1)
	checkSecondSpill(t, store)
}

func assertBadSessionIDs(t *testing.T, store *Store) {
	t.Helper()

	// Invalid session IDs must be rejected (path traversal protection).
	for _, bad := range []string{"", ".", "..", "../escape", "a/b", `a\b`, "sess..1", "bad space"} {
		if _, err := store.Spill(bad, []byte("x")); !errors.Is(err, ErrInvalidSessionID) {
			t.Fatalf("Spill(%q): got err=%v, want ErrInvalidSessionID", bad, err)
		}
	}
}

func spillFirstArtifact(t *testing.T, store *Store) ([]byte, ArtifactRef) {
	t.Helper()

	// Next ID must start past max preexisting ID (5 -> 6).
	payload1 := []byte("line1\nline2\nline3\nline4\n")
	ref1, err := store.Spill("sess1", payload1)
	if err != nil {
		t.Fatalf("Spill 1: %v", err)
	}
	if ref1.ID != 6 || ref1.URI != "artifact://6" {
		t.Fatalf("ref1: got ID=%d URI=%q, want 6 / artifact://6", ref1.ID, ref1.URI)
	}
	if ref1.Lines != 4 || ref1.Truncated || ref1.DroppedBytes != 0 {
		t.Fatalf("ref1 meta unexpected: %+v", ref1)
	}
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(ref1.Path)
		if statErr != nil {
			t.Fatalf("stat ref1: %v", statErr)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("artifact perm: got %04o, want 0600", info.Mode().Perm())
		}
	}

	return payload1, ref1
}

func checkReadRange(t *testing.T, store *Store, ref ArtifactRef, want []byte) {
	t.Helper()

	// Verify Read and ReadRange (1-indexed inclusive).
	gotBytes, err := store.Read(ref.ID)
	if err != nil || !bytes.Equal(gotBytes, want) {
		t.Fatalf("Read(%d): got (%q, %v), want %q", ref.ID, gotBytes, err, want)
	}

	slice, total, err := store.ReadRange(ref.ID, 2, 3)
	if err != nil || total != 4 || slice != "line2\nline3" {
		t.Fatalf("ReadRange(2,3): got (%q, %d, %v), want (\"line2\\nline3\", 4, nil)", slice, total, err)
	}
}

func checkSecondSpill(t *testing.T, store *Store) {
	t.Helper()

	// Second spill increments ID and List returns sorted ascending.
	ref2, err := store.Spill("sess2", []byte("second"))
	if err != nil {
		t.Fatalf("Spill 2: %v", err)
	}
	if ref2.ID != 7 || ref2.URI != "artifact://7" {
		t.Fatalf("ref2: got ID=%d URI=%q, want 7 / artifact://7", ref2.ID, ref2.URI)
	}

	list := store.List()
	if len(list) != 2 || list[0].ID != 6 || list[1].ID != 7 {
		t.Fatalf("List: got %+v, want IDs [6, 7]", list)
	}

	if _, err := store.Read(999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Read(999): got %v, want ErrNotFound", err)
	}
}

func TestStoreExclusiveClaimRetryOnCollision(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	store := NewStore(ws)

	// Simulate an external writer creating 1.log after NewStore initialized.
	sessDir := filepath.Join(ws, ".webjjonku", "artifacts", "race-sess")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "1.log"), []byte("external"), 0o600); err != nil {
		t.Fatalf("write collision file: %v", err)
	}

	ref, err := store.Spill("race-sess", []byte("mine"))
	if err != nil {
		t.Fatalf("Spill with collision: %v", err)
	}
	if ref.ID != 2 {
		t.Fatalf("expected collision retry to claim ID 2, got %d", ref.ID)
	}

	// External file must remain untouched.
	ext, err := os.ReadFile(filepath.Join(sessDir, "1.log"))
	if err != nil || string(ext) != "external" {
		t.Fatalf("external 1.log was clobbered: %q, err=%v", ext, err)
	}
}

func TestStoreDiskCap16MiBNoticeEmissionAndSuppression(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	store := NewStore(ws)

	checkExactCap(t, store)
	checkOverCap(t, store)
}

func checkExactCap(t *testing.T, store *Store) {
	t.Helper()

	// 1. Payload exactly at MaxDiskBytes (16 MiB): droppedBytes == 0 -> NO notice.
	exact := bytes.Repeat([]byte("A"), MaxDiskBytes)
	refExact, err := store.Spill("cap", exact)
	if err != nil {
		t.Fatalf("Spill exact 16 MiB: %v", err)
	}
	if refExact.Truncated || refExact.DroppedBytes != 0 || refExact.StoredBytes != MaxDiskBytes {
		t.Fatalf("exact 16 MiB meta: %+v", refExact)
	}
	diskExact, err := store.Read(refExact.ID)
	if err != nil {
		t.Fatalf("Read exact: %v", err)
	}
	if bytes.Contains(diskExact, []byte("[ARTIFACT TRUNCATED:")) {
		t.Fatalf("truncation notice must be suppressed when droppedBytes == 0")
	}
	if len(diskExact) != MaxDiskBytes {
		t.Fatalf("exact disk size: got %d, want %d", len(diskExact), MaxDiskBytes)
	}
}

func checkOverCap(t *testing.T, store *Store) {
	t.Helper()

	// 2. Payload exceeding MaxDiskBytes by 64 KiB: head (3 MiB) + notice + tail (13 MiB).
	const extra = 64 * 1024
	over := make([]byte, MaxDiskBytes+extra)
	copy(over[:HeadDiskBytes], bytes.Repeat([]byte("H"), HeadDiskBytes))
	copy(over[HeadDiskBytes:HeadDiskBytes+extra], bytes.Repeat([]byte("M"), extra))
	copy(over[HeadDiskBytes+extra:], bytes.Repeat([]byte("T"), TailDiskBytes))

	refOver, err := store.Spill("cap", over)
	if err != nil {
		t.Fatalf("Spill over 16 MiB: %v", err)
	}
	if !refOver.Truncated || refOver.DroppedBytes != extra || refOver.TotalBytes != MaxDiskBytes+extra {
		t.Fatalf("over 16 MiB meta: %+v", refOver)
	}

	diskOver, err := store.Read(refOver.ID)
	if err != nil {
		t.Fatalf("Read over: %v", err)
	}
	wantNotice := formatTruncationNotice(HeadDiskBytes, TailDiskBytes, MaxDiskBytes+extra, extra)
	assertOverDisk(t, diskOver, wantNotice)
}

func assertOverDisk(t *testing.T, diskOver []byte, wantNotice string) {
	t.Helper()

	if strings.Contains(wantNotice, "\u2014") {
		t.Fatalf("truncation notice must not contain em-dash: %q", wantNotice)
	}
	if !bytes.HasPrefix(diskOver, bytes.Repeat([]byte("H"), 1024)) {
		t.Fatalf("head bytes not preserved")
	}
	if !bytes.HasSuffix(diskOver, bytes.Repeat([]byte("T"), 1024)) {
		t.Fatalf("tail bytes not preserved")
	}
	if !bytes.Contains(diskOver, []byte(wantNotice)) {
		t.Fatalf("expected truncation notice %q in stored artifact", wantNotice)
	}
	if bytes.Contains(diskOver, []byte("MMMM")) {
		t.Fatalf("elided middle bytes leaked into stored artifact")
	}
}

func TestOutputSinkMultiChunkUTF8ColumnCapAndRollingTail(t *testing.T) {
	t.Parallel()

	checkHangulCap(t)
	checkRollingTail(t)
}

func checkHangulCap(t *testing.T) {
	t.Helper()

	sink := NewOutputSink()

	// Build a single line of 400 Hangul syllables (1200 bytes > 768B cap),
	// followed by a normal second line, written in awkward 5-byte chunks so
	// 3-byte UTF-8 runes are split across chunk boundaries.
	longHangul := strings.Repeat("가", 400) + "\nsecond-line-ok\n"
	raw := []byte(longHangul)
	for i := 0; i < len(raw); i += 5 {
		end := min(i+5, len(raw))
		n, err := sink.Write(raw[i:end])
		if err != nil || n != end-i {
			t.Fatalf("Write chunk [%d:%d]: got (%d, %v)", i, end, n, err)
		}
	}

	assertHangulInline(t, sink.Finish())
}

func assertHangulInline(t *testing.T, res SinkResult) {
	t.Helper()

	if !res.ExceedsInline || !res.InlineTruncated {
		t.Fatalf("expected oversized line to set InlineTruncated/ExceedsInline: %+v", res)
	}
	if !utf8.ValidString(res.Inline) {
		t.Fatalf("inline output is not valid UTF-8")
	}

	lines := splitLinesPreserve(res.Inline)
	if len(lines) != 2 {
		t.Fatalf("inline lines: got %d, want 2 (%q)", len(lines), res.Inline)
	}
	if len(lines[0]) > MaxLineBytes {
		t.Fatalf("line 1 exceeded MaxLineBytes: got %d > %d", len(lines[0]), MaxLineBytes)
	}
	if !strings.HasSuffix(lines[0], utf8Ellipsis) {
		t.Fatalf("line 1 should end with ellipsis, got tail %q", lines[0][len(lines[0])-12:])
	}
	if lines[1] != "second-line-ok" {
		t.Fatalf("line 2: got %q, want \"second-line-ok\"", lines[1])
	}
}

func checkRollingTail(t *testing.T) {
	t.Helper()

	// Verify streaming > 20 MiB triggers lazy rolling tail trim and exact SpillTo.
	bigSink := NewOutputSink()
	chunk := bytes.Repeat([]byte("X"), 1024*1024)
	headChunk := bytes.Repeat([]byte("H"), 1024*1024)
	tailChunk := bytes.Repeat([]byte("Z"), 1024*1024)

	for range 3 {
		_, _ = bigSink.Write(headChunk)
	}
	for range 17 {
		_, _ = bigSink.Write(chunk)
	}
	_, _ = bigSink.Write(tailChunk) // total 21 MiB -> 5 MiB dropped

	bigRes := bigSink.Finish()
	const wantTotal = 21 * 1024 * 1024
	const wantDropped = 5 * 1024 * 1024
	if bigRes.TotalBytes != wantTotal || bigRes.DroppedBytes != wantDropped {
		t.Fatalf("bigSink counts: got total=%d dropped=%d, want %d / %d",
			bigRes.TotalBytes, bigRes.DroppedBytes, wantTotal, wantDropped)
	}

	assertSpillToDisk(t, bigSink, wantDropped)
}

func assertSpillToDisk(t *testing.T, bigSink *OutputSink, wantDropped int64) {
	t.Helper()

	ws := t.TempDir()
	store := NewStore(ws)
	ref, err := bigSink.SpillTo(store, "stream")
	if err != nil {
		t.Fatalf("SpillTo: %v", err)
	}
	if !ref.Truncated || ref.DroppedBytes != wantDropped {
		t.Fatalf("SpillTo ref: %+v", ref)
	}
	stored, err := store.Read(ref.ID)
	if err != nil {
		t.Fatalf("Read SpillTo: %v", err)
	}
	if !bytes.HasPrefix(stored, bytes.Repeat([]byte("H"), 1024)) ||
		!bytes.HasSuffix(stored, bytes.Repeat([]byte("Z"), 1024)) ||
		!bytes.Contains(stored, []byte("[ARTIFACT TRUNCATED:")) {
		t.Fatalf("SpillTo disk layout invalid (len=%d)", len(stored))
	}
}

func TestProcessCommandOutputSpillBeforeMinimizeSafetyInvariant(t *testing.T) {
	t.Parallel()

	goTestRaw := []byte(
		"ok  \tgosuda.org/webjjonku/internal/loopguard\t0.012s\n" +
			"ok  \tgosuda.org/webjjonku/internal/audit\t0.015s\n" +
			"?   \tgosuda.org/webjjonku/cmd/webjjonku\t[no test files]\n",
	)

	ws := t.TempDir()
	store := NewStore(ws)
	checkHealthyMinimize(t, store, goTestRaw)

	failingStore := setupFailingStore(t)

	for name, st := range map[string]*Store{"nil-store": nil, "failing-store": failingStore} {
		checkFailedSpill(t, name, ProcessCommandOutput(st, "s1", "go test ./...", 0, goTestRaw, false))
	}

	checkRawOnly(t, store)
}

func checkHealthyMinimize(t *testing.T, store *Store, raw []byte) {
	t.Helper()

	// 1. Healthy store + rawOnly=false: spills raw FIRST, returns minimized + [raw: artifact://1].
	out := ProcessCommandOutput(store, "s1", "go test ./...", 0, raw, false)
	if !out.Minimized || !out.Spilled || out.Artifact == nil {
		t.Fatalf("healthy spill+minimize: got %+v", out)
	}
	if !strings.Contains(out.Text, "go test: 2 packages ok, 1 no tests") {
		t.Fatalf("missing minimized summary: %q", out.Text)
	}
	if !strings.Contains(out.Text, "[raw: artifact://1]") {
		t.Fatalf("missing artifact URI trailer: %q", out.Text)
	}
	spilledBytes, err := store.Read(out.Artifact.ID)
	if err != nil || !bytes.Equal(spilledBytes, raw) {
		t.Fatalf("spilled raw bytes mismatch: err=%v", err)
	}
}

func setupFailingStore(t *testing.T) *Store {
	t.Helper()

	blockedWS := t.TempDir()
	// Place a regular file at .webjjonku so MkdirAll fails reliably even if running as root.
	if err := os.WriteFile(filepath.Join(blockedWS, ".webjjonku"), []byte("blocker"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	return NewStore(blockedWS)
}

func checkFailedSpill(t *testing.T, name string, out ProcessedOutput) {
	t.Helper()

	if out.Minimized {
		t.Fatalf("%s: SAFETY VIOLATION: Minimized=true despite spill failure!", name)
	}
	if out.Spilled || out.Artifact != nil {
		t.Fatalf("%s: expected Spilled=false and Artifact=nil, got %+v", name, out)
	}
	if out.SpillError == "" {
		t.Fatalf("%s: expected non-empty SpillError", name)
	}
	if strings.Contains(out.Text, "go test: 2 packages ok") {
		t.Fatalf("%s: SAFETY VIOLATION: lossy summary leaked when spill failed: %q", name, out.Text)
	}
	if !strings.Contains(out.Text, "gosuda.org/webjjonku/internal/loopguard") {
		t.Fatalf("%s: expected raw fallback lines preserved: %q", name, out.Text)
	}
	if !strings.Contains(out.Text, "[artifact spill failed:") {
		t.Fatalf("%s: missing spill failure notice: %q", name, out.Text)
	}
	if strings.Contains(out.Text, "\u2014") {
		t.Fatalf("%s: em-dash found in output: %q", name, out.Text)
	}
}

func checkRawOnly(t *testing.T, store *Store) {
	t.Helper()

	// 3. rawOnly=true on oversized output spills raw without applying minimizer.
	bigRaw := []byte(strings.Repeat("ok  \tpkg/a\t0.01s\n", 1500))
	rawOut := ProcessCommandOutput(store, "s1", "go test ./...", 0, bigRaw, true)
	if rawOut.Minimized || !rawOut.Spilled || rawOut.Artifact == nil {
		t.Fatalf("rawOnly oversized: got %+v", rawOut)
	}
	if !strings.Contains(rawOut.Text, "[raw: artifact://2]") {
		t.Fatalf("rawOnly missing artifact URI: %q", rawOut.Text)
	}
}

func TestStoreConcurrentRace(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	store := NewStore(ws)

	const workers = 8
	const perWorker = 10
	idsCh := make(chan ArtifactRef, workers*perWorker)

	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range perWorker {
				payload := []byte(fmt.Sprintf("worker=%d iter=%d\n", id, i))
				ref, err := store.Spill("concurrent", payload)
				if err != nil {
					t.Errorf("Spill failed: %v", err)
					return
				}
				got, err := store.Read(ref.ID)
				if err != nil || !bytes.Equal(got, payload) {
					t.Errorf("Read(%d) mismatch: got %q, want %q (err=%v)", ref.ID, got, payload, err)
				}
				_ = store.List()
				idsCh <- ref
			}
		}(w)
	}
	wg.Wait()
	close(idsCh)

	seen := make(map[int]bool)
	for ref := range idsCh {
		if seen[ref.ID] {
			t.Fatalf("duplicate artifact ID assigned concurrently: %d", ref.ID)
		}
		seen[ref.ID] = true
	}
	if len(seen) != workers*perWorker {
		t.Fatalf("expected %d unique artifacts, got %d", workers*perWorker, len(seen))
	}
}

func TestStoreConcurrentCrossSessionUniqueIDs(t *testing.T) {
	t.Parallel()

	// Property: Concurrent Store.Spill calls across distinct sessionIDs must assign
	// globally unique sequential IDs, never overwrite Store.entries, and preserve every payload.
	ws := t.TempDir()
	store := NewStore(ws)

	const sessions = 20
	type result struct {
		idx     int
		ref     ArtifactRef
		payload []byte
		err     error
	}

	start := make(chan struct{})
	results := make([]result, sessions)
	var wg sync.WaitGroup
	for i := range sessions {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload := []byte(fmt.Sprintf("session=sess-%02d unique-payload=%04d\n", idx, idx*137))
			<-start
			ref, err := store.Spill(fmt.Sprintf("sess-%02d", idx), payload)
			results[idx] = result{idx: idx, ref: ref, payload: payload, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	seenIDs := make(map[int]int, sessions)
	for _, r := range results {
		if r.err != nil {
			t.Fatalf("session %d Spill failed: %v", r.idx, r.err)
		}
		if prev, dup := seenIDs[r.ref.ID]; dup {
			t.Fatalf("cross-session ID collision: sessions %d and %d both claimed ID %d (%s)", prev, r.idx, r.ref.ID, r.ref.URI)
		}
		seenIDs[r.ref.ID] = r.idx
	}

	list := store.List()
	if len(list) != sessions {
		t.Fatalf("Store.List() len: got %d, want %d", len(list), sessions)
	}

	for _, r := range results {
		got, err := store.Read(r.ref.ID)
		if err != nil {
			t.Fatalf("Store.Read(%d) for session %d failed: %v", r.ref.ID, r.idx, err)
		}
		if !bytes.Equal(got, r.payload) {
			t.Fatalf("Store.Read(%d) payload mismatch for session %d: got %q, want %q", r.ref.ID, r.idx, got, r.payload)
		}
	}
}

func TestOutputSinkExactInlineMaxLinesBoundary(t *testing.T) {
	t.Parallel()

	// Property: Exactly InlineMaxLines (200) short lines (<= InlineMaxBytes) must NOT set
	// InlineTruncated or ExceedsInline; 201 lines must set both to true.
	t.Run("exact 200 newline-terminated lines", func(t *testing.T) {
		t.Parallel()
		sink := NewOutputSink()
		var want strings.Builder
		for i := 1; i <= InlineMaxLines; i++ {
			line := fmt.Sprintf("line-%03d\n", i)
			want.WriteString(line)
			if _, err := sink.Write([]byte(line)); err != nil {
				t.Fatalf("Write line %d: %v", i, err)
			}
		}
		res := sink.Finish()
		if res.TotalLines != InlineMaxLines {
			t.Fatalf("TotalLines: got %d, want %d", res.TotalLines, InlineMaxLines)
		}
		if res.InlineTruncated || res.ExceedsInline {
			t.Fatalf("exact %d lines must not be marked truncated/exceeds: %+v", InlineMaxLines, res)
		}
		if res.Inline != want.String() {
			t.Fatalf("inline content mismatch at exact %d lines (got len %d, want %d)", InlineMaxLines, len(res.Inline), want.Len())
		}
	})

	t.Run("exact 200 lines without final newline", func(t *testing.T) {
		t.Parallel()
		sink := NewOutputSink()
		var want strings.Builder
		for i := 1; i <= InlineMaxLines; i++ {
			line := fmt.Sprintf("line-%03d", i)
			if i < InlineMaxLines {
				line += "\n"
			}
			want.WriteString(line)
			_, _ = sink.Write([]byte(line))
		}
		res := sink.Finish()
		if res.TotalLines != InlineMaxLines {
			t.Fatalf("TotalLines: got %d, want %d", res.TotalLines, InlineMaxLines)
		}
		if res.InlineTruncated || res.ExceedsInline {
			t.Fatalf("exact %d lines (no trailing LF) must not be marked truncated/exceeds: %+v", InlineMaxLines, res)
		}
		if res.Inline != want.String() {
			t.Fatalf("inline content mismatch")
		}
	})

	t.Run("201 lines triggers truncation", func(t *testing.T) {
		t.Parallel()
		sink := NewOutputSink()
		for i := 1; i <= InlineMaxLines+1; i++ {
			_, _ = sink.Write([]byte(fmt.Sprintf("line-%03d\n", i)))
		}
		res := sink.Finish()
		if res.TotalLines != InlineMaxLines+1 {
			t.Fatalf("TotalLines: got %d, want %d", res.TotalLines, InlineMaxLines+1)
		}
		if !res.InlineTruncated || !res.ExceedsInline {
			t.Fatalf("%d lines must set InlineTruncated=true and ExceedsInline=true: %+v", InlineMaxLines+1, res)
		}
		if gotLines := countLinesBytes([]byte(res.Inline)); gotLines != InlineMaxLines {
			t.Fatalf("inline captured lines: got %d, want %d", gotLines, InlineMaxLines)
		}
	})
}

func TestOutputSinkInvalidAndIncompleteUTF8Safety(t *testing.T) {
	t.Parallel()

	// Property: SinkResult.Inline is always valid UTF-8 even when input ends mid-rune
	// or contains embedded invalid UTF-8 bytes, while preserving raw bytes on disk.
	t.Run("incomplete trailing 3-byte rune at EOF", func(t *testing.T) {
		t.Parallel()
		sink := NewOutputSink()
		_, _ = sink.Write([]byte("ok "))
		_, _ = sink.Write([]byte{0xEA, 0xB0}) // first 2 bytes of 3-byte '가'
		res := sink.Finish()
		if !utf8.ValidString(res.Inline) {
			t.Fatalf("Inline is not valid UTF-8: %x", []byte(res.Inline))
		}
		if res.Inline != "ok \uFFFD" {
			t.Fatalf("Inline: got %q (%x), want %q", res.Inline, []byte(res.Inline), "ok \uFFFD")
		}
	})

	t.Run("embedded invalid bytes mid-stream", func(t *testing.T) {
		t.Parallel()
		sink := NewOutputSink()
		_, _ = sink.Write([]byte("pre "))
		_, _ = sink.Write([]byte{0xFF, 0xEA, 0xB0})
		_, _ = sink.Write([]byte(" post\n"))
		res := sink.Finish()
		if !utf8.ValidString(res.Inline) {
			t.Fatalf("Inline is not valid UTF-8: %x", []byte(res.Inline))
		}
		if !strings.HasPrefix(res.Inline, "pre \uFFFD") || !strings.HasSuffix(res.Inline, " post\n") {
			t.Fatalf("unexpected sanitized inline output: %q", res.Inline)
		}
	})

	t.Run("incomplete trailing rune fits at exact MaxLineBytes", func(t *testing.T) {
		t.Parallel()
		sink := NewOutputSink()
		// 765 ASCII bytes + 2 incomplete UTF-8 bytes (replacement is 3 bytes -> 768 == MaxLineBytes).
		_, _ = sink.Write(bytes.Repeat([]byte("a"), MaxLineBytes-3))
		_, _ = sink.Write([]byte{0xEA, 0xB0})
		res := sink.Finish()
		if !utf8.ValidString(res.Inline) {
			t.Fatalf("Inline is not valid UTF-8 at exact MaxLineBytes: %x", []byte(res.Inline))
		}
		if len(res.Inline) != MaxLineBytes {
			t.Fatalf("Inline len: got %d, want %d", len(res.Inline), MaxLineBytes)
		}
		if res.InlineTruncated || res.ExceedsInline {
			t.Fatalf("line of exact %d bytes must not be truncated: %+v", MaxLineBytes, res)
		}
		if !strings.HasSuffix(res.Inline, utf8Replacement) {
			t.Fatalf("expected trailing replacement rune, got tail %q", res.Inline[len(res.Inline)-10:])
		}
	})

	t.Run("incomplete trailing rune overflows MaxLineBytes", func(t *testing.T) {
		t.Parallel()
		sink := NewOutputSink()
		// 766 ASCII bytes + 2 incomplete UTF-8 bytes (replacement is 3 bytes -> 769 > MaxLineBytes).
		_, _ = sink.Write(bytes.Repeat([]byte("a"), MaxLineBytes-2))
		_, _ = sink.Write([]byte{0xEA, 0xB0})
		res := sink.Finish()
		if !utf8.ValidString(res.Inline) {
			t.Fatalf("Inline is not valid UTF-8 at column cap: %x", []byte(res.Inline))
		}
		if len(res.Inline) != MaxLineBytes {
			t.Fatalf("Inline line len: got %d, want %d", len(res.Inline), MaxLineBytes)
		}
		if !res.InlineTruncated || !res.ExceedsInline || !strings.HasSuffix(res.Inline, utf8Ellipsis) {
			t.Fatalf("expected column truncation with ellipsis, got truncated=%v exceeds=%v tail=%q",
				res.InlineTruncated, res.ExceedsInline, res.Inline[len(res.Inline)-10:])
		}
		want := strings.Repeat("a", MaxLineBytes-len(utf8Ellipsis)) + utf8Ellipsis
		if res.Inline != want {
			t.Fatalf("truncated inline mismatch: got len %d, want len %d", len(res.Inline), len(want))
		}
	})
}

func writeChunked(t *testing.T, sink *OutputSink, data []byte, chunkSize int) {
	t.Helper()
	if chunkSize <= 0 || chunkSize >= len(data) {
		n, err := sink.Write(data)
		if err != nil || n != len(data) {
			t.Fatalf("Write(%d): got (%d, %v)", len(data), n, err)
		}
		return
	}
	for i := 0; i < len(data); i += chunkSize {
		end := min(i+chunkSize, len(data))
		n, err := sink.Write(data[i:end])
		if err != nil || n != end-i {
			t.Fatalf("Write chunk [%d:%d]: got (%d, %v)", i, end, n, err)
		}
	}
}

func TestOutputSinkExactMaxLineBytesBoundary(t *testing.T) {
	t.Parallel()

	chunkModes := []struct {
		name      string
		chunkSize int
	}{
		{name: "single-write", chunkSize: 0},
		{name: "1-byte-chunks", chunkSize: 1},
	}

	// Exact lengths 765, 766, 767, 768 MUST NOT truncate; 769 MUST truncate to 765 + ellipsis.
	for _, length := range []int{765, 766, 767, 768, 769} {
		for _, withLF := range []bool{false, true} {
			for _, mode := range chunkModes {
				length := length
				withLF := withLF
				mode := mode
				name := fmt.Sprintf("len=%d/lf=%v/%s", length, withLF, mode.name)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					line := strings.Repeat("a", length)
					raw := line
					if withLF {
						raw += "\n"
					}

					sink := NewOutputSink()
					writeChunked(t, sink, []byte(raw), mode.chunkSize)
					res := sink.Finish()

					if !utf8.ValidString(res.Inline) {
						t.Fatalf("Inline is not valid UTF-8")
					}
					if res.TotalBytes != int64(len(raw)) || res.TotalLines != 1 {
						t.Fatalf("counts: got bytes=%d lines=%d, want bytes=%d lines=1",
							res.TotalBytes, res.TotalLines, len(raw))
					}

					wantOversized := length > MaxLineBytes
					if got := hasOversizedLine([]byte(raw), MaxLineBytes); got != wantOversized {
						t.Fatalf("hasOversizedLine mismatch: got %v, want %v", got, wantOversized)
					}
					if res.InlineTruncated != wantOversized || res.ExceedsInline != wantOversized {
						t.Fatalf("flags: got InlineTruncated=%v ExceedsInline=%v, want %v",
							res.InlineTruncated, res.ExceedsInline, wantOversized)
					}

					if !wantOversized {
						if res.Inline != raw {
							t.Fatalf("expected verbatim inline for len=%d: got len=%d, want len=%d",
								length, len(res.Inline), len(raw))
						}
						return
					}

					wantInline := strings.Repeat("a", MaxLineBytes-len(utf8Ellipsis)) + utf8Ellipsis
					if withLF {
						wantInline += "\n"
					}
					if res.Inline != wantInline {
						t.Fatalf("truncated inline mismatch: got len=%d tail=%q, want len=%d",
							len(res.Inline), res.Inline[len(res.Inline)-12:], len(wantInline))
					}
				})
			}
		}
	}

	t.Run("multiline preserves 768B neighbors around 769B overflow", func(t *testing.T) {
		t.Parallel()
		line1 := strings.Repeat("1", 768)
		line2 := strings.Repeat("2", 769)
		line3 := strings.Repeat("3", 768)
		raw := line1 + "\n" + line2 + "\n" + line3 + "\n"

		for _, mode := range chunkModes {
			sink := NewOutputSink()
			writeChunked(t, sink, []byte(raw), mode.chunkSize)
			res := sink.Finish()

			if !res.InlineTruncated || !res.ExceedsInline {
				t.Fatalf("%s: expected truncation flags true, got %+v", mode.name, res)
			}
			lines := splitLinesPreserve(res.Inline)
			if len(lines) != 3 {
				t.Fatalf("%s: lines got %d, want 3", mode.name, len(lines))
			}
			if lines[0] != line1 {
				t.Fatalf("%s: line 1 modified (len %d)", mode.name, len(lines[0]))
			}
			wantLine2 := strings.Repeat("2", 765) + utf8Ellipsis
			if lines[1] != wantLine2 {
				t.Fatalf("%s: line 2 mismatch: len=%d, want len=%d", mode.name, len(lines[1]), len(wantLine2))
			}
			if lines[2] != line3 {
				t.Fatalf("%s: line 3 modified (len %d)", mode.name, len(lines[2]))
			}
		}
	})
}

func TestOutputSinkMultibyteCrossingMaxLineBoundary(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		line          string
		wantTruncated bool
		wantLine      string
	}{
		{
			name:          "hangul exact 765 bytes",
			line:          strings.Repeat("가", 255),
			wantTruncated: false,
			wantLine:      strings.Repeat("가", 255),
		},
		{
			name:          "hangul exact 766 bytes (1 ascii + 255 hangul)",
			line:          "a" + strings.Repeat("가", 255),
			wantTruncated: false,
			wantLine:      "a" + strings.Repeat("가", 255),
		},
		{
			name:          "hangul exact 767 bytes (2 ascii + 255 hangul)",
			line:          "aa" + strings.Repeat("가", 255),
			wantTruncated: false,
			wantLine:      "aa" + strings.Repeat("가", 255),
		},
		{
			name:          "hangul exact 768 bytes (256 hangul)",
			line:          strings.Repeat("가", 256),
			wantTruncated: false,
			wantLine:      strings.Repeat("가", 256),
		},
		{
			name:          "hangul 769 bytes rolls back partial 3-byte rune at 765",
			line:          "a" + strings.Repeat("가", 256),
			wantTruncated: true,
			wantLine:      "a" + strings.Repeat("가", 254) + utf8Ellipsis,
		},
		{
			name:          "hangul 770 bytes rolls back partial 3-byte rune at 765",
			line:          "aa" + strings.Repeat("가", 256),
			wantTruncated: true,
			wantLine:      "aa" + strings.Repeat("가", 254) + utf8Ellipsis,
		},
		{
			name:          "hangul 771 bytes trims cleanly at 765",
			line:          strings.Repeat("가", 257),
			wantTruncated: true,
			wantLine:      strings.Repeat("가", 255) + utf8Ellipsis,
		},
		{
			name:          "emoji exact 766 bytes (762 ascii + 4-byte emoji)",
			line:          strings.Repeat("a", 762) + "😀",
			wantTruncated: false,
			wantLine:      strings.Repeat("a", 762) + "😀",
		},
		{
			name:          "emoji exact 767 bytes (763 ascii + 4-byte emoji)",
			line:          strings.Repeat("a", 763) + "😀",
			wantTruncated: false,
			wantLine:      strings.Repeat("a", 763) + "😀",
		},
		{
			name:          "emoji exact 768 bytes (764 ascii + 4-byte emoji)",
			line:          strings.Repeat("a", 764) + "😀",
			wantTruncated: false,
			wantLine:      strings.Repeat("a", 764) + "😀",
		},
		{
			name:          "emoji ending at 768 + 1 ascii rolls back entire 4-byte emoji",
			line:          strings.Repeat("a", 764) + "😀" + "b",
			wantTruncated: true,
			wantLine:      strings.Repeat("a", 764) + utf8Ellipsis,
		},
		{
			name:          "emoji starting at 765 overflows 768 and appends ellipsis at 765",
			line:          strings.Repeat("a", 765) + "😀",
			wantTruncated: true,
			wantLine:      strings.Repeat("a", 765) + utf8Ellipsis,
		},
		{
			name:          "emoji starting at 766 overflows 768 and trims back to 765",
			line:          strings.Repeat("a", 766) + "😀",
			wantTruncated: true,
			wantLine:      strings.Repeat("a", 765) + utf8Ellipsis,
		},
		{
			name:          "emoji starting at 767 overflows 768 and trims back to 765",
			line:          strings.Repeat("a", 767) + "😀",
			wantTruncated: true,
			wantLine:      strings.Repeat("a", 765) + utf8Ellipsis,
		},
	}

	for _, tc := range cases {
		for _, chunkSize := range []int{0, 1} {
			mode := "single"
			if chunkSize == 1 {
				mode = "1byte"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				raw := tc.line + "\nnext\n"
				sink := NewOutputSink()
				writeChunked(t, sink, []byte(raw), chunkSize)
				res := sink.Finish()

				if !utf8.ValidString(res.Inline) {
					t.Fatalf("Inline is not valid UTF-8")
				}
				if res.InlineTruncated != tc.wantTruncated || res.ExceedsInline != tc.wantTruncated {
					t.Fatalf("flags: got truncated=%v exceeds=%v, want %v",
						res.InlineTruncated, res.ExceedsInline, tc.wantTruncated)
				}
				lines := splitLinesPreserve(res.Inline)
				if len(lines) != 2 {
					t.Fatalf("lines: got %d, want 2", len(lines))
				}
				if len(lines[0]) > MaxLineBytes {
					t.Fatalf("line 1 exceeded MaxLineBytes: %d > %d", len(lines[0]), MaxLineBytes)
				}
				if lines[0] != tc.wantLine {
					t.Fatalf("line 1 mismatch: got len=%d (expected len=%d), capLineUTF8 len=%d",
						len(lines[0]), len(tc.wantLine), len(capLineUTF8(tc.line, MaxLineBytes)))
				}
				if lines[0] != capLineUTF8(tc.line, MaxLineBytes) {
					t.Fatalf("OutputSink diverged from capLineUTF8: sink len=%d vs capLineUTF8 len=%d",
						len(lines[0]), len(capLineUTF8(tc.line, MaxLineBytes)))
				}
				if lines[1] != "next" {
					t.Fatalf("line 2: got %q, want \"next\"", lines[1])
				}
			})
		}
	}
}

func TestOutputSinkMaxLineBytesAndInlineMaxBytesInteraction(t *testing.T) {
	t.Parallel()

	t.Run("inlineMaxBytes hit before maxLineBytes does not corrupt buffer", func(t *testing.T) {
		t.Parallel()
		sink := &OutputSink{
			inlineMaxBytes: 767,
			inlineMaxLines: InlineMaxLines,
			maxLineBytes:   MaxLineBytes,
			headDiskBytes:  HeadDiskBytes,
			tailDiskBytes:  TailDiskBytes,
		}
		_, _ = sink.Write([]byte(strings.Repeat("a", 770) + "\n"))
		res := sink.Finish()

		if !utf8.ValidString(res.Inline) {
			t.Fatalf("Inline is not valid UTF-8")
		}
		if len(res.Inline) > sink.inlineMaxBytes {
			t.Fatalf("Inline exceeded inlineMaxBytes: %d > %d", len(res.Inline), sink.inlineMaxBytes)
		}
		if res.Inline != strings.Repeat("a", 767) {
			t.Fatalf("unexpected inline content: len=%d, want 767", len(res.Inline))
		}
		if !res.InlineTruncated || !res.ExceedsInline {
			t.Fatalf("expected truncated/exceeds flags true: %+v", res)
		}
	})

	t.Run("exact inlineMaxBytes fits rollback plus ellipsis", func(t *testing.T) {
		t.Parallel()
		sink := &OutputSink{
			inlineMaxBytes: 768,
			inlineMaxLines: InlineMaxLines,
			maxLineBytes:   MaxLineBytes,
			headDiskBytes:  HeadDiskBytes,
			tailDiskBytes:  TailDiskBytes,
		}
		_, _ = sink.Write([]byte(strings.Repeat("a", 769) + "\n"))
		res := sink.Finish()

		if !utf8.ValidString(res.Inline) {
			t.Fatalf("Inline is not valid UTF-8")
		}
		if len(res.Inline) != 768 {
			t.Fatalf("Inline len: got %d, want 768", len(res.Inline))
		}
		want := strings.Repeat("a", 765) + utf8Ellipsis
		if res.Inline != want {
			t.Fatalf("Inline mismatch: got tail %q", res.Inline[len(res.Inline)-10:])
		}
		if !res.InlineTruncated || !res.ExceedsInline {
			t.Fatalf("expected truncated/exceeds flags true: %+v", res)
		}
	})

	t.Run("overflow where ellipsis would exceed inlineMaxBytes preserves valid prefix", func(t *testing.T) {
		t.Parallel()
		sink := &OutputSink{
			inlineMaxBytes: 767,
			inlineMaxLines: InlineMaxLines,
			maxLineBytes:   MaxLineBytes,
			headDiskBytes:  HeadDiskBytes,
			tailDiskBytes:  TailDiskBytes,
		}
		// 765 ASCII + 4-byte emoji: overflows maxLineBytes (769 > 768),
		// and 765 + 3-byte ellipsis = 768 > inlineMaxBytes (767).
		_, _ = sink.Write([]byte(strings.Repeat("a", 765) + "😀\n"))
		res := sink.Finish()

		if !utf8.ValidString(res.Inline) {
			t.Fatalf("Inline is not valid UTF-8")
		}
		if len(res.Inline) > sink.inlineMaxBytes {
			t.Fatalf("Inline exceeded inlineMaxBytes: %d > %d", len(res.Inline), sink.inlineMaxBytes)
		}
		if res.Inline != strings.Repeat("a", 765) {
			t.Fatalf("expected 765-byte valid prefix preserved, got len=%d", len(res.Inline))
		}
		if !res.InlineTruncated || !res.ExceedsInline {
			t.Fatalf("expected truncated/exceeds flags true: %+v", res)
		}
	})

	t.Run("inlineMaxBytes remaining space near end of multi-line buffer", func(t *testing.T) {
		t.Parallel()
		// Previous line consumes 5 bytes ("prev\n").
		// With maxLineBytes=10 (contentCap=7), "가나다" (9B) overflows when "라" (3B)
		// arrives (9+3=12 > 10), rolling back on a UTF-8 rune boundary to "가나" (6B)
		// plus 3-byte ellipsis = 9B (total 14B before trailing LF, 15B with LF).
		for _, tc := range []struct {
			inlineCap int
			want      string
		}{
			{inlineCap: 15, want: "prev\n가나" + utf8Ellipsis + "\n"},
			{inlineCap: 14, want: "prev\n가나" + utf8Ellipsis},
		} {
			sink := &OutputSink{
				inlineMaxBytes: tc.inlineCap,
				inlineMaxLines: InlineMaxLines,
				maxLineBytes:   10,
				headDiskBytes:  HeadDiskBytes,
				tailDiskBytes:  TailDiskBytes,
			}
			_, _ = sink.Write([]byte("prev\n" + "가나다라마" + "\n"))
			res := sink.Finish()

			if !utf8.ValidString(res.Inline) {
				t.Fatalf("cap=%d: Inline is not valid UTF-8", tc.inlineCap)
			}
			if len(res.Inline) > sink.inlineMaxBytes {
				t.Fatalf("cap=%d: Inline exceeded inlineMaxBytes: %d > %d", tc.inlineCap, len(res.Inline), sink.inlineMaxBytes)
			}
			if res.Inline != tc.want {
				t.Fatalf("cap=%d: Inline: got %q, want %q", tc.inlineCap, res.Inline, tc.want)
			}
			if !res.InlineTruncated || !res.ExceedsInline {
				t.Fatalf("cap=%d: expected truncated/exceeds flags true: %+v", tc.inlineCap, res)
			}
		}
	})

	t.Run("maxLineBytes smaller than or equal to ellipsis length", func(t *testing.T) {
		t.Parallel()

		// maxLineBytes == 2 (< 3-byte ellipsis): keeps valid UTF-8 prefix <= 2 bytes.
		s2 := &OutputSink{
			inlineMaxBytes: 64,
			inlineMaxLines: 10,
			maxLineBytes:   2,
			headDiskBytes:  HeadDiskBytes,
			tailDiskBytes:  TailDiskBytes,
		}
		_, _ = s2.Write([]byte("abcdef\nxy\n"))
		r2 := s2.Finish()
		if !utf8.ValidString(r2.Inline) {
			t.Fatalf("maxLineBytes=2: invalid UTF-8")
		}
		if !r2.InlineTruncated || !r2.ExceedsInline {
			t.Fatalf("maxLineBytes=2: expected truncation flags true: %+v", r2)
		}
		if r2.Inline != "ab\nxy\n" {
			t.Fatalf("maxLineBytes=2: got %q, want %q", r2.Inline, "ab\nxy\n")
		}

		// maxLineBytes == 3 (== 3-byte ellipsis): trims line content to 0 and emits ellipsis.
		s3 := &OutputSink{
			inlineMaxBytes: 64,
			inlineMaxLines: 10,
			maxLineBytes:   3,
			headDiskBytes:  HeadDiskBytes,
			tailDiskBytes:  TailDiskBytes,
		}
		_, _ = s3.Write([]byte("abcd\nxyz\n"))
		r3 := s3.Finish()
		if !utf8.ValidString(r3.Inline) {
			t.Fatalf("maxLineBytes=3: invalid UTF-8")
		}
		if !r3.InlineTruncated || !r3.ExceedsInline {
			t.Fatalf("maxLineBytes=3: expected truncation flags true: %+v", r3)
		}
		if r3.Inline != utf8Ellipsis+"\nxyz\n" {
			t.Fatalf("maxLineBytes=3: got %q, want %q", r3.Inline, utf8Ellipsis+"\nxyz\n")
		}
	})
}
