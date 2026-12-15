package loopguard

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestCheckLoopCanonicalAndConsecutive(t *testing.T) {
	t.Parallel()

	g := NewGuard()

	// First call: no warning, count == 1.
	args1 := map[string]any{
		"b":       2,
		"a":       1,
		"nested":  map[string]any{"y": true, "x": "hello", "reason": "first try"},
		"intent":  "probe 1",
		"call_id": "c-1",
	}
	warn, count := g.CheckLoop("exec_command", args1, "exit status 1: build failed")
	if warn != "" || count != 1 {
		t.Fatalf("call 1: got (%q, %d), want (\"\", 1)", warn, count)
	}

	// Second call: different key order and volatile fields, same semantic args + output -> 2x warning.
	args2 := json.RawMessage(`{"a":1,"b":2,"intent":"probe 2","call_id":"c-2","nested":{"x":"hello","y":true,"intent":"nested"}}`)
	warn, count = g.CheckLoop("exec_command", args2, "exit status 1: build failed")
	want2 := "[LOOP WARNING: identical call repeated 2x with unchanged output; stop repeating and change approach]"
	if count != 2 || warn != want2 {
		t.Fatalf("call 2: got (%q, %d), want (%q, 2)", warn, count, want2)
	}
	if strings.Contains(warn, "\u2014") {
		t.Fatalf("loop warning must not contain em-dash: %q", warn)
	}

	// Third call: 3x warning.
	warn, count = g.CheckLoop("exec_command", args1, "exit status 1: build failed")
	want3 := "[LOOP WARNING: identical call repeated 3x with unchanged output; stop repeating and change approach]"
	if count != 3 || warn != want3 {
		t.Fatalf("call 3: got (%q, %d), want (%q, 3)", warn, count, want3)
	}

	// Fourth call: progressing output resets consecutive repeat count to 1.
	warn, count = g.CheckLoop("exec_command", args1, "exit status 1: different error line")
	if warn != "" || count != 1 {
		t.Fatalf("progressing output: got (%q, %d), want (\"\", 1)", warn, count)
	}

	// Different tool with same args/output: count == 1.
	warn, count = g.CheckLoop("write_stdin", args1, "exit status 1: different error line")
	if warn != "" || count != 1 {
		t.Fatalf("different tool: got (%q, %d), want (\"\", 1)", warn, count)
	}
}

func TestRecordCallOscillationDetectedAndOnlySuccessfulMutationResets(t *testing.T) {
	t.Parallel()

	g := NewGuard()
	badEditArgs := map[string]any{"input": "[a.go#1111]\nPUT 1:\n+x\n"}
	readArgs := map[string]any{"path": "a.go"}

	oscillationSteps(t, g, badEditArgs, readArgs)
	failedExecKeepsHistory(t, g, badEditArgs)
	successfulEditResets(t, g)
	identicalSuccessWarns(t)
}

func oscillationSteps(t *testing.T, g *Guard, bad, read map[string]any) {
	t.Helper()

	if warn, cnt := g.RecordCall("read_file", read, "1:old", false, true); warn != "" || cnt != 1 {
		t.Fatalf("step 1: got (%q, %d), want (\"\", 1)", warn, cnt)
	}
	if warn, cnt := g.RecordCall("edit", bad, "tag mismatch", true, false); warn != "" || cnt != 1 {
		t.Fatalf("step 2: got (%q, %d), want (\"\", 1)", warn, cnt)
	}
	if warn, cnt := g.RecordCall("read_file", read, "[Unchanged stub]", false, true); warn != "" || cnt != 1 {
		t.Fatalf("step 3: got (%q, %d), want (\"\", 1)", warn, cnt)
	}
	warn, cnt := g.RecordCall("edit", bad, "tag mismatch", true, false)
	if cnt != 2 || warn == "" {
		t.Fatalf("step 4 oscillation must warn: got (%q, %d)", warn, cnt)
	}
}

func failedExecKeepsHistory(t *testing.T, g *Guard, bad map[string]any) {
	t.Helper()

	if w, c := g.RecordCall("exec_command", map[string]any{"cmd": "go test"}, "FAIL", true, false); w != "" || c != 1 {
		t.Fatalf("step 5: got (%q, %d)", w, c)
	}
	if w, c := g.RecordCall("edit", bad, "tag mismatch", true, false); c != 3 || w == "" {
		t.Fatalf("step 6 after failed exec must still count 3: got (%q, %d)", w, c)
	}
}

func successfulEditResets(t *testing.T, g *Guard) {
	t.Helper()

	goodEditArgs := map[string]any{"input": "[a.go#2222]\nPUT 1:\n+fixed\n"}
	if w, c := g.RecordCall("edit", goodEditArgs, "[a.go#3333]\n1:fixed", true, true); w != "" || c != 1 {
		t.Fatalf("step 7 successful edit: got (%q, %d)", w, c)
	}
	if w, c := g.RecordCall("exec_command", map[string]any{"cmd": "go test"}, "FAIL", true, false); w != "" || c != 1 {
		t.Fatalf("step 8 after successful edit should reset to 1: got (%q, %d)", w, c)
	}
	if w, c := g.RecordCall("exec_command", map[string]any{"cmd": "go test"}, "FAIL", true, false); c != 2 || w == "" {
		t.Fatalf("step 9 repeat should warn: got (%q, %d)", w, c)
	}
}

func identicalSuccessWarns(t *testing.T) {
	t.Helper()

	g2 := NewGuard()
	if w, c := g2.RecordCall("exec_command", map[string]any{"cmd": "echo ok"}, "ok", true, true); w != "" || c != 1 {
		t.Fatalf("g2 step 1: got (%q, %d)", w, c)
	}
	if w, c := g2.RecordCall("exec_command", map[string]any{"cmd": "echo ok"}, "ok", true, true); c != 2 || w == "" {
		t.Fatalf("g2 step 2 identical successful exec must warn: got (%q, %d)", w, c)
	}
}

func TestCheckLoopRingWrap(t *testing.T) {
	t.Parallel()

	g := NewGuard()

	// Fill past 32-entry capacity with distinct calls to exercise wrap-around.
	for i := range LoopRingSize + 15 {
		warn, count := g.CheckLoop("read_file", map[string]any{"path": fmt.Sprintf("f%d.go", i)}, "ok")
		if warn != "" || count != 1 {
			t.Fatalf("distinct call %d: got (%q, %d), want (\"\", 1)", i, warn, count)
		}
	}

	// Now push LoopRingSize+5 identical calls; consecutive count saturates at LoopRingSize.
	for i := 1; i <= LoopRingSize+5; i++ {
		warn, count := g.CheckLoop("grep", map[string]any{"pattern": "needle"}, "no matches")
		wantCount := min(i, LoopRingSize)
		if count != wantCount {
			t.Fatalf("repeat %d: got count %d, want %d", i, count, wantCount)
		}
		if i == 1 && warn != "" {
			t.Fatalf("repeat 1: unexpected warning %q", warn)
		}
		if i >= 2 && warn == "" {
			t.Fatalf("repeat %d: expected non-empty warning", i)
		}
		if strings.Contains(warn, "\u2014") {
			t.Fatalf("warning contains em-dash: %q", warn)
		}
	}
}

func TestReadCacheLifecycle(t *testing.T) {
	t.Parallel()

	g := NewGuard()
	k1 := ReadCacheKey{
		CanonicalPath:      "/repo/main.go",
		NormalizedSelector: "1-50",
		MtimeUnixNano:      1000,
		SizeBytes:          2048,
		ContentSHA256:      "abc123",
	}

	if tag, hit := g.CheckReadCache(k1); hit || tag != "" {
		t.Fatalf("empty cache hit: got (%q, %v)", tag, hit)
	}

	g.RecordReadCache(k1, "80BA")
	tag, hit := g.CheckReadCache(k1)
	if !hit || tag != "80BA" {
		t.Fatalf("cache lookup after record: got (%q, %v), want (\"80BA\", true)", tag, hit)
	}

	// Recording updated fingerprint for same path+selector replaces stale fingerprint.
	k2 := k1
	k2.MtimeUnixNano = 2000
	k2.ContentSHA256 = "def456"
	g.RecordReadCache(k2, "5BF9")

	if _, staleHit := g.CheckReadCache(k1); staleHit {
		t.Fatalf("stale fingerprint should have been pruned")
	}
	if tag, hit = g.CheckReadCache(k2); !hit || tag != "5BF9" {
		t.Fatalf("new fingerprint lookup: got (%q, %v), want (\"5BF9\", true)", tag, hit)
	}

	// Other selector on same path coexists until InvalidatePath.
	k3 := k2
	k3.NormalizedSelector = "51-100"
	g.RecordReadCache(k3, "5BF9")

	// Another path stays intact when /repo/main.go is invalidated.
	kOther := k2
	kOther.CanonicalPath = "/repo/other.go"
	g.RecordReadCache(kOther, "5D05")

	g.InvalidatePath("/repo/main.go")
	if _, hit = g.CheckReadCache(k2); hit {
		t.Fatalf("k2 should be invalidated")
	}
	if _, hit = g.CheckReadCache(k3); hit {
		t.Fatalf("k3 should be invalidated")
	}
	if tag, hit = g.CheckReadCache(kOther); !hit || tag != "5D05" {
		t.Fatalf("other path should remain cached: got (%q, %v)", tag, hit)
	}

	notice := DuplicateReadNotice("main.go", "80BA")
	wantNotice := "[Unchanged since earlier read [main.go#80BA]; pass force=true to re-emit]"
	if notice != wantNotice {
		t.Fatalf("DuplicateReadNotice: got %q, want %q", notice, wantNotice)
	}
	if strings.Contains(notice, "\u2014") {
		t.Fatalf("notice must not contain em-dash: %q", notice)
	}
}

func TestPlanReminderThresholdsAndReset(t *testing.T) {
	t.Parallel()

	g := NewGuard()

	silentROTools(t, g)
	thresholdReminders(t, g)
	planResetSilent(t, g)
}

func silentROTools(t *testing.T, g *Guard) {
	t.Helper()

	for _, ro := range []string{"read_file", "grep", "glob", "git_status", "recall"} {
		if rem := g.RecordMutation(ro, true); rem != "" {
			t.Fatalf("non-mutating tool %q emitted reminder %q", ro, rem)
		}
	}
	if g.MutationCount() != 0 {
		t.Fatalf("MutationCount after read-only tools: got %d, want 0", g.MutationCount())
	}
}

func thresholdReminders(t *testing.T, g *Guard) {
	t.Helper()

	tools := []string{"edit", "write_file", "exec_command", "git_commit", "write_stdin", "git_push", "lsp"}
	for i := 1; i <= 100; i++ {
		rem := g.RecordMutation(tools[i%len(tools)], true)
		planReminderAt(t, i, rem)
	}
	if g.MutationCount() != 100 {
		t.Fatalf("MutationCount: got %d, want 100", g.MutationCount())
	}
}

func planReminderAt(t *testing.T, i int, rem string) {
	t.Helper()

	switch i {
	case 12, 24, 48, 96:
		planThresholdReminder(t, i, rem)
	default:
		if rem != "" {
			t.Fatalf("mutation %d: unexpected reminder %q", i, rem)
		}
	}
}

func planThresholdReminder(t *testing.T, i int, rem string) {
	t.Helper()

	want := fmt.Sprintf("[Plan reminder: %d mutating calls since last update_plan]", i)
	if rem != want {
		t.Fatalf("mutation %d: got %q, want %q", i, rem, want)
	}
	if strings.Contains(rem, "\u2014") {
		t.Fatalf("plan reminder contains em-dash: %q", rem)
	}
}

func planResetSilent(t *testing.T, g *Guard) {
	t.Helper()

	g.ResetPlanCounter()
	if g.MutationCount() != 0 {
		t.Fatalf("MutationCount after reset: got %d, want 0", g.MutationCount())
	}
	for i := 1; i <= 24; i++ {
		if rem := g.RecordMutation("edit", false); rem != "" {
			t.Fatalf("mutation %d with no incomplete plan: unexpected reminder %q", i, rem)
		}
	}
	if g.MutationCount() != 24 {
		t.Fatalf("MutationCount: got %d, want 24", g.MutationCount())
	}
}

func TestFileOpsTrackingAndPrefixFoldedFormat(t *testing.T) {
	t.Parallel()

	g := NewGuard()
	g.RecordFileRead("./README.md")
	g.RecordFileWrite("internal/deep/nested/file.go")
	g.RecordFileRead("internal/loopguard/loopguard.go")
	g.RecordFileWrite("internal/loopguard/loopguard.go")
	g.RecordFileRead("internal/loopguard/loopguard_test.go")

	ops := g.FileOpsSummary()
	wantOps := []FileOp{
		{Path: "README.md", Mode: "Read"},
		{Path: "internal/deep/nested/file.go", Mode: "Write"},
		{Path: "internal/loopguard/loopguard.go", Mode: "RW"},
		{Path: "internal/loopguard/loopguard_test.go", Mode: "Read"},
	}
	if len(ops) != len(wantOps) {
		t.Fatalf("FileOpsSummary len: got %d, want %d (%v)", len(ops), len(wantOps), ops)
	}
	for i := range wantOps {
		if ops[i] != wantOps[i] {
			t.Fatalf("ops[%d]: got %+v, want %+v", i, ops[i], wantOps[i])
		}
	}

	formatted := FormatFileOps(ops, 20)
	if !strings.HasPrefix(formatted, "<files>\n") || !strings.HasSuffix(formatted, "\n</files>") {
		t.Fatalf("missing <files> wrapper: %q", formatted)
	}
	if strings.Contains(formatted, "\u2014") {
		t.Fatalf("formatted file ops contains em-dash: %q", formatted)
	}
	for _, mustContain := range []string{
		"README.md (Read)",
		"# internal/",
		"## deep/nested/",
		"file.go (Write)",
		"## loopguard/",
		"loopguard.go (RW)",
		"loopguard_test.go (Read)",
	} {
		if !strings.Contains(formatted, mustContain) {
			t.Fatalf("FormatFileOps missing %q in:\n%s", mustContain, formatted)
		}
	}

	// Verify capping and elision notice.
	many := make([]FileOp, 25)
	for i := range many {
		many[i] = FileOp{Path: fmt.Sprintf("pkg/f%02d.go", i), Mode: "Read"}
	}
	capped := FormatFileOps(many, 0) // defaults to 20
	if !strings.Contains(capped, "[...5 files elided...]") {
		t.Fatalf("expected elision notice in:\n%s", capped)
	}

	g.ResetFileOps()
	if got := g.FileOpsSummary(); len(got) != 0 {
		t.Fatalf("expected empty summary after ResetFileOps, got %v", got)
	}
}

func TestGuardConcurrentRace(t *testing.T) {
	t.Parallel()

	g := NewGuard()
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 40 {
				w, _ := g.CheckLoop("exec_command", map[string]any{"worker": id, "step": i % 3}, "same")
				if strings.Contains(w, "\u2014") {
					t.Errorf("em-dash in loop warning: %q", w)
				}
				key := ReadCacheKey{
					CanonicalPath:      fmt.Sprintf("/repo/w%d.go", id),
					NormalizedSelector: "1-10",
					MtimeUnixNano:      int64(i),
					SizeBytes:          100,
					ContentSHA256:      "hash",
				}
				g.RecordReadCache(key, "1234")
				_, _ = g.CheckReadCache(key)
				if i%10 == 0 {
					g.InvalidatePath(key.CanonicalPath)
				}
				rem := g.RecordMutation("edit", true)
				if strings.Contains(rem, "\u2014") {
					t.Errorf("em-dash in plan reminder: %q", rem)
				}
				g.RecordFileRead(fmt.Sprintf("dir/f%d.go", id))
				g.RecordFileWrite(fmt.Sprintf("dir/f%d.go", id))
				_ = g.FileOpsSummary()
			}
		}(worker)
	}
	wg.Wait()
}
