package memory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/loopguard"
)

var projectDirPattern = regexp.MustCompile(`^[a-z0-9-]{1,32}-[0-9a-f]{12}$`)

func TestExternalPathIsolationAndSlugDerivation(t *testing.T) {
	t.Parallel()

	// Property: MemoryPath is strictly under configDir/projects/<slug>-<sha256_12>/memory.json,
	// never inside workspaceRoot; distinct workspaces with identical basenames map to
	// distinct directories; slugs satisfy [a-z0-9-]{1,32} with "project" fallback.
	// Fault detected: writing memory.json inside the project repo, hash collisions on
	// same-basename workspaces, or unescaped/overlong directory slugs.
	configDir := t.TempDir()
	store := NewStore(configDir)

	wsA := filepath.Join(t.TempDir(), "alpha", "My_Service.App")
	wsB := filepath.Join(t.TempDir(), "beta", "My_Service.App")
	wsFallback := filepath.Join(t.TempDir(), "___")
	wsLong := filepath.Join(t.TempDir(), "very-long-workspace-name-exceeding-thirty-two-characters-total")

	pathA := store.MemoryPath(wsA)
	pathB := store.MemoryPath(wsB)
	pathFallback := store.MemoryPath(wsFallback)
	pathLong := store.MemoryPath(wsLong)

	for name, tc := range map[string]struct {
		ws       string
		memPath  string
		wantSlug string
	}{
		"serviceA": {ws: wsA, memPath: pathA, wantSlug: "my-service-app"},
		"serviceB": {ws: wsB, memPath: pathB, wantSlug: "my-service-app"},
		"fallback": {ws: wsFallback, memPath: pathFallback, wantSlug: "project"},
		"long":     {ws: wsLong, memPath: pathLong},
	} {
		checkMemoryPathCase(t, pathCase{name: name, configDir: configDir, ws: tc.ws, memPath: tc.memPath, wantSlug: tc.wantSlug})
	}

	if pathA == pathB {
		t.Fatalf("distinct workspaces with same basename collided at %q", pathA)
	}

	checkWorkspaceUntouched(t, store, wsA, pathA)
}

type pathCase struct{ name, configDir, ws, memPath, wantSlug string }

func checkMemoryPathCase(t *testing.T, tc pathCase) {
	t.Helper()
	name, configDir, ws, memPath, wantSlug := tc.name, tc.configDir, tc.ws, tc.memPath, tc.wantSlug
	relToConfig, err := filepath.Rel(configDir, memPath)
	if err != nil || strings.HasPrefix(relToConfig, "..") {
		t.Fatalf("%s: MemoryPath %q is not inside configDir %q", name, memPath, configDir)
	}
	relToWS, err := filepath.Rel(ws, memPath)
	if err == nil && !strings.HasPrefix(relToWS, "..") {
		t.Fatalf("%s: MemoryPath %q leaked inside workspace %q", name, memPath, ws)
	}
	if filepath.Base(memPath) != "memory.json" {
		t.Fatalf("%s: expected basename memory.json, got %q", name, filepath.Base(memPath))
	}
	projDir := filepath.Base(filepath.Dir(memPath))
	if !projectDirPattern.MatchString(projDir) {
		t.Fatalf("%s: project dir %q does not match <slug>-<sha256_12>", name, projDir)
	}
	if filepath.Base(filepath.Dir(filepath.Dir(memPath))) != "projects" {
		t.Fatalf("%s: expected parent dir 'projects', got %q", name, memPath)
	}
	if wantSlug != "" && !strings.HasPrefix(projDir, wantSlug+"-") {
		t.Fatalf("%s: expected slug prefix %q, got %q", name, wantSlug+"-", projDir)
	}
}

func checkWorkspaceUntouched(t *testing.T, store *Store, ws, memPath string) {
	t.Helper()
	// Saving a note in ws must not create any file inside ws.
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := store.Remember(ws, "arch", "pure-go"); err != nil {
		t.Fatalf("Remember failed: %v", err)
	}
	entries, err := os.ReadDir(ws)
	if err != nil {
		t.Fatalf("readdir ws: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected workspace root to stay untouched, found %d entries", len(entries))
	}
	if _, err := os.Stat(memPath); err != nil {
		t.Fatalf("expected memory.json at %q: %v", memPath, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(memPath)
		if err != nil {
			t.Fatalf("stat memory.json: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected memory.json mode 0600, got %#o", perm)
		}
		dirInfo, err := os.Stat(filepath.Dir(memPath))
		if err != nil {
			t.Fatalf("stat project dir: %v", err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("expected project dir mode 0700, got %#o", perm)
		}
	}
}

func TestNotesCRUDAndBudgetBoundaries(t *testing.T) {
	t.Parallel()

	// Property: Remember/UpdateNote/ForgetNote enforce existence preconditions,
	// non-empty inputs, and the exact 16 KiB total notes byte cap without corrupting
	// prior state on rejection.
	// Fault detected: off-by-one budget check, overwriting existing notes on Remember,
	// silently creating missing notes on UpdateNote, or mutating state on failed writes.
	configDir := t.TempDir()
	ws := t.TempDir()
	store := NewStore(configDir)

	checkInitialLoad(t, store, ws)

	checkEmptyNotes(t, store, ws)

	checkMissingNotes(t, store, ws)

	seedZetaNote(t, store, ws)

	seedRecallNotes(t, store, ws)
	checkRecallSorted(t, store, ws)

	checkForgetNotes(t, store, ws)

	checkNotesBudget(t, store, ws)
	checkUTF8Budget(t, store, ws)
}

func checkInitialLoad(t *testing.T, store *Store, ws string) {
	t.Helper()
	// Load on fresh workspace returns initialized empty state.
	initial, err := store.Load(ws)
	if err != nil {
		t.Fatalf("Load fresh workspace: %v", err)
	}
	if initial.Notes == nil {
		t.Fatalf("expected initialized non-nil Notes map on fresh Load")
	}
	if len(initial.Notes) != 0 || len(initial.Plan) != 0 {
		t.Fatalf("expected empty initial state, got notes=%d plan=%d", len(initial.Notes), len(initial.Plan))
	}
}

func checkEmptyNotes(t *testing.T, store *Store, ws string) {
	t.Helper()
	// Empty key/value rejections.
	for _, tc := range []struct {
		name string
		fn   func() error
	}{
		{"remember empty key", func() error { return store.Remember(ws, "   ", "val") }},
		{"remember empty val", func() error { return store.Remember(ws, "key", "\t\n ") }},
		{"update empty key", func() error { return store.UpdateNote(ws, "", "val") }},
		{"update empty val", func() error { return store.UpdateNote(ws, "key", "") }},
		{"forget empty key", func() error { return store.ForgetNote(ws, " ") }},
	} {
		if err := tc.fn(); !errors.Is(err, ErrInvalidNote) {
			t.Fatalf("%s: expected ErrInvalidNote, got %v", tc.name, err)
		}
	}
}

func checkMissingNotes(t *testing.T, store *Store, ws string) {
	t.Helper()
	// Update and Forget on absent key must fail with ErrNoteNotFound.
	if err := store.UpdateNote(ws, "missing", "v"); !errors.Is(err, ErrNoteNotFound) {
		t.Fatalf("UpdateNote missing key: expected ErrNoteNotFound, got %v", err)
	}
	if err := store.ForgetNote(ws, "missing"); !errors.Is(err, ErrNoteNotFound) {
		t.Fatalf("ForgetNote missing key: expected ErrNoteNotFound, got %v", err)
	}
}

func seedZetaNote(t *testing.T, store *Store, ws string) {
	t.Helper()
	// Remember creates note; duplicate key rejected without mutating stored value.
	if err := store.Remember(ws, "zeta", "first"); err != nil {
		t.Fatalf("Remember zeta: %v", err)
	}
	if err := store.Remember(ws, "zeta", "second"); !errors.Is(err, ErrNoteExists) {
		t.Fatalf("Remember duplicate: expected ErrNoteExists, got %v", err)
	}
	data, err := store.Load(ws)
	if err != nil {
		t.Fatalf("Load after duplicate: %v", err)
	}
	if data.Notes["zeta"] != "first" {
		t.Fatalf("duplicate Remember mutated note: got %q, want %q", data.Notes["zeta"], "first")
	}
}

func seedRecallNotes(t *testing.T, store *Store, ws string) {
	t.Helper()
	// UpdateNote replaces existing value.
	if err := store.UpdateNote(ws, "zeta", "updated"); err != nil {
		t.Fatalf("UpdateNote zeta: %v", err)
	}
	if err := store.Remember(ws, "alpha", "value-a"); err != nil {
		t.Fatalf("Remember alpha: %v", err)
	}
}

func checkRecallSorted(t *testing.T, store *Store, ws string) {
	t.Helper()
	// Recall renders notes sorted alphabetically and includes handover disclaimer.
	rendered, recalled, err := store.Recall(ws)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if recalled.Notes["zeta"] != "updated" || recalled.Notes["alpha"] != "value-a" {
		t.Fatalf("unexpected recalled notes: %+v", recalled.Notes)
	}
	idxAlpha := strings.Index(rendered, "- alpha: value-a")
	idxZeta := strings.Index(rendered, "- zeta: updated")
	if idxAlpha < 0 || idxZeta < 0 || idxAlpha >= idxZeta {
		t.Fatalf("Recall notes not sorted alphabetically:\n%s", rendered)
	}
	if !strings.Contains(strings.ToLower(rendered), "verify load-bearing claims") {
		t.Fatalf("Recall missing handover verification disclaimer:\n%s", rendered)
	}
	if strings.Contains(rendered, "\u2014") {
		t.Fatalf("Recall contains forbidden em-dash:\n%s", rendered)
	}
}

func checkForgetNotes(t *testing.T, store *Store, ws string) {
	t.Helper()
	// ForgetNote removes existing key; second Forget fails with ErrNoteNotFound.
	if err := store.ForgetNote(ws, "alpha"); err != nil {
		t.Fatalf("ForgetNote alpha: %v", err)
	}
	if err := store.ForgetNote(ws, "alpha"); !errors.Is(err, ErrNoteNotFound) {
		t.Fatalf("second ForgetNote: expected ErrNoteNotFound, got %v", err)
	}
	if err := store.ForgetNote(ws, "zeta"); err != nil {
		t.Fatalf("ForgetNote zeta: %v", err)
	}
}

func checkNotesBudget(t *testing.T, store *Store, ws string) {
	t.Helper()
	// Exact 16 KiB boundary test: 16384 bytes succeeds, 16385 bytes fails.
	key := "k"
	exactVal := strings.Repeat("x", MaxNotesBytes-len(key))
	if err := store.Remember(ws, key, exactVal); err != nil {
		t.Fatalf("Remember at exact 16 KiB boundary failed: %v", err)
	}
	// Adding even 1 more byte via Remember must fail with ErrNotesBudgetExceeded and show byte counts.
	err := store.Remember(ws, "a", "b")
	if !errors.Is(err, ErrNotesBudgetExceeded) {
		t.Fatalf("Remember over 16 KiB: expected ErrNotesBudgetExceeded, got %v", err)
	}
	if !strings.Contains(err.Error(), "16384") {
		t.Fatalf("budget error must report max bytes (16384), got: %v", err)
	}

	// Expanding existing note by 1 byte via UpdateNote must fail and preserve original value.
	err = store.UpdateNote(ws, key, exactVal+"y")
	if !errors.Is(err, ErrNotesBudgetExceeded) {
		t.Fatalf("UpdateNote over 16 KiB: expected ErrNotesBudgetExceeded, got %v", err)
	}
	afterReject, err := store.Load(ws)
	if err != nil {
		t.Fatalf("Load after budget rejection: %v", err)
	}
	if len(afterReject.Notes) != 1 || len(afterReject.Notes[key]) != len(exactVal) {
		t.Fatalf("budget rejection corrupted stored notes")
	}

	// Shrinking an existing note via UpdateNote at full budget must succeed.
	if err := store.UpdateNote(ws, key, "small"); err != nil {
		t.Fatalf("UpdateNote shrinking at full budget failed: %v", err)
	}
}

func checkUTF8Budget(t *testing.T, store *Store, ws string) {
	t.Helper()
	// Multi-byte UTF-8 runes are counted by UTF-8 byte length, not rune count.
	// Each Hangul syllable is 3 UTF-8 bytes; 5460 * 3 = 16380 bytes.
	key := "k"
	if err := store.ForgetNote(ws, key); err != nil {
		t.Fatalf("ForgetNote key: %v", err)
	}
	utf8Key := "ko"                       // 2 bytes
	utf8Over := strings.Repeat("가", 5461) // 16383 bytes -> total 16385 > 16384
	if err := store.Remember(ws, utf8Key, utf8Over); !errors.Is(err, ErrNotesBudgetExceeded) {
		t.Fatalf("UTF-8 over-budget note: expected ErrNotesBudgetExceeded, got %v", err)
	}
}

func TestUpdatePlanInvariantsAndHasIncompletePlan(t *testing.T) {
	t.Parallel()

	// Property: UpdatePlan enforces non-empty steps, valid status enum, and at most one
	// in_progress step; rejects violations without clobbering existing plan or notes;
	// HasIncompletePlan reflects pending/in_progress presence accurately.
	// Fault detected: allowing two in_progress steps, wiping notes on plan update,
	// or HasIncompletePlan staying true after all steps complete.
	configDir := t.TempDir()
	ws := t.TempDir()
	store := NewStore(configDir)

	if store.HasIncompletePlan(ws) {
		t.Fatalf("fresh workspace must not report incomplete plan")
	}
	if err := store.Remember(ws, "keep", "note-preserved"); err != nil {
		t.Fatalf("Remember: %v", err)
	}

	validSteps := []PlanStep{
		{Step: "Audit spec", Status: StatusCompleted},
		{Step: "Implement store", Status: StatusInProgress},
		{Step: "Write race tests", Status: StatusPending},
	}
	rendered, err := store.UpdatePlan(ws, "Core milestone progress", validSteps)
	if err != nil {
		t.Fatalf("UpdatePlan valid: %v", err)
	}
	checkRenderedPlan(t, rendered)
	if !store.HasIncompletePlan(ws) {
		t.Fatalf("HasIncompletePlan must be true with pending/in_progress steps")
	}

	checkRejectedPlans(t, store, ws)

	checkAllDonePlan(t, store, ws)
}

func checkRenderedPlan(t *testing.T, rendered string) {
	t.Helper()
	for _, want := range []string{
		"Core milestone progress",
		"[x] Audit spec",
		"[~] Implement store",
		"[ ] Write race tests",
		"1/3 steps completed",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered plan missing %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "\u2014") {
		t.Fatalf("rendered plan contains em-dash:\n%s", rendered)
	}
}

func checkRejectedPlans(t *testing.T, store *Store, ws string) {
	t.Helper()
	// Rejections must leave previous valid plan and notes intact.
	invalidCases := []struct {
		name    string
		steps   []PlanStep
		wantErr error
	}{
		{
			name: "empty step text",
			steps: []PlanStep{
				{Step: "   ", Status: StatusPending},
			},
			wantErr: ErrInvalidPlanStep,
		},
		{
			name: "invalid status",
			steps: []PlanStep{
				{Step: "Task", Status: "done"},
			},
			wantErr: ErrInvalidPlanStep,
		},
		{
			name: "two in_progress steps",
			steps: []PlanStep{
				{Step: "First active", Status: StatusInProgress},
				{Step: "Second active", Status: StatusInProgress},
			},
			wantErr: ErrMultipleInProgress,
		},
	}
	for _, tc := range invalidCases {
		if _, err := store.UpdatePlan(ws, "bad", tc.steps); !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s: expected %v, got %v", tc.name, tc.wantErr, err)
		}
	}

	data, err := store.Load(ws)
	if err != nil {
		t.Fatalf("Load after rejected UpdatePlan: %v", err)
	}
	if len(data.Plan) != 3 || data.Plan[1].Step != "Implement store" {
		t.Fatalf("rejected UpdatePlan mutated stored plan: %+v", data.Plan)
	}
	if data.Notes["keep"] != "note-preserved" {
		t.Fatalf("UpdatePlan clobbered saved notes: %+v", data.Notes)
	}
}

func checkAllDonePlan(t *testing.T, store *Store, ws string) {
	t.Helper()
	// Completing all steps transitions HasIncompletePlan to false.
	allDone := []PlanStep{
		{Step: "Audit spec", Status: StatusCompleted},
		{Step: "Implement store", Status: StatusCompleted},
		{Step: "Write race tests", Status: StatusCompleted},
	}
	renderedDone, err := store.UpdatePlan(ws, "", allDone)
	if err != nil {
		t.Fatalf("UpdatePlan all completed: %v", err)
	}
	if !strings.Contains(renderedDone, "3/3 steps completed") {
		t.Fatalf("expected 3/3 steps completed:\n%s", renderedDone)
	}
	if store.HasIncompletePlan(ws) {
		t.Fatalf("HasIncompletePlan must be false when all steps are completed")
	}

	// RenderSavedState returns empty string for completely empty MemoryData.
	if got := RenderSavedState(MemoryData{}); got != "" {
		t.Fatalf("expected empty RenderSavedState for empty data, got %q", got)
	}
}

func TestBuildSessionHandoffSixSectionsAndAtomicPersistence(t *testing.T) {
	t.Parallel()

	// Property: BuildSessionHandoff emits all 6 required sections in order, populates
	// Done/In Progress/Pending from saved plan, embeds prefix-folded <files> with
	// (Read)/(Write)/(RW), git diff --stat, sorted notes, failed commands, artifact://
	// index, saves atomically with 0600 mode without same-second collision, and emits
	// zero em-dashes.
	// Fault detected: missing sections, unsorted notes, omitted file op modes,
	// clobbering same-second handoff files, or stray em-dashes.
	configDir := t.TempDir()
	ws := t.TempDir()
	store := NewStore(configDir)

	if err := store.Remember(ws, "db", "sqlite-wal"); err != nil {
		t.Fatalf("Remember db: %v", err)
	}
	if err := store.Remember(ws, "auth", "pkce-s256"); err != nil {
		t.Fatalf("Remember auth: %v", err)
	}
	_, err := store.UpdatePlan(ws, "Finish M3 memory engine", []PlanStep{
		{Step: "Design storage schema", Status: StatusCompleted},
		{Step: "Wire handoff generator", Status: StatusInProgress},
		{Step: "Run cross-platform build", Status: StatusPending},
	})
	if err != nil {
		t.Fatalf("UpdatePlan: %v", err)
	}

	fixedTime := time.Date(2026, 11, 27, 14, 30, 5, 0, time.UTC)
	req := HandoffRequest{
		WorkspaceRoot: ws,
		Goal:          "Implement internal/memory store and session handoff",
		Constraints:   "Pure Go CGO_ENABLED=0; zero em-dashes",
		KeyDecisions:  "Store memory.json outside workspace under configDir/projects",
		NextSteps:     "Connect internal/memory into M5 MCP tool handlers",
		FileOps: []loopguard.FileOp{
			{Path: "internal/memory/store.go", Mode: "RW"},
			{Path: "internal/memory/handoff.go", Mode: "Write"},
			{Path: "internal/loopguard/loopguard.go", Mode: "Read"},
		},
		GitDiffStat: " internal/memory/store.go | 120 ++++++++++++\n 1 file changed, 120 insertions(+)",
		FailedCommands: []FailedCommandRecord{
			{
				Command:     "go test ./internal/memory/...",
				ExitCode:    1,
				Summary:     "FAIL TestBudgetBoundary: expected ErrNotesBudgetExceeded",
				ArtifactURI: "artifact://3",
			},
		},
		Artifacts: []artifact.ArtifactMeta{
			{
				ID:          3,
				URI:         "artifact://3",
				Lines:       420,
				TotalBytes:  18432,
				StoredBytes: 18432,
				Truncated:   false,
			},
		},
		Now: func() time.Time { return fixedTime },
	}

	res1, err := store.BuildSessionHandoff(req)
	if err != nil {
		t.Fatalf("BuildSessionHandoff #1: %v", err)
	}

	if res1.RelPath != ".webjjonku/handoffs/20261127-143005.md" {
		t.Fatalf("unexpected RelPath: %q", res1.RelPath)
	}
	wantAbs := filepath.Join(ws, ".webjjonku", "handoffs", "20261127-143005.md")
	if res1.FilePath != wantAbs {
		t.Fatalf("unexpected FilePath: got %q, want %q", res1.FilePath, wantAbs)
	}

	checkHandoffSections(t, res1)

	checkHandoffMarkdown(t, res1)

	checkHandoffFile(t, res1)

	checkSecondHandoff(t, store, req, res1)
}

func checkHandoffSections(t *testing.T, res HandoffResult) {
	t.Helper()
	// Verify exact 6 top-level section headings appear in strict order.
	sections := []string{
		"## Goal",
		"## Constraints & Preferences",
		"## Progress",
		"## Key Decisions",
		"## Critical Context",
		"## Next Steps",
	}
	lastIdx := -1
	for _, sec := range sections {
		idx := strings.Index(res.Markdown, sec)
		if idx <= lastIdx {
			t.Fatalf("section %q missing or out of order in markdown:\n%s", sec, res.Markdown)
		}
		lastIdx = idx
	}
}

func checkHandoffMarkdown(t *testing.T, res HandoffResult) {
	t.Helper()
	// Verify Progress subheadings and plan items.
	for _, want := range []string{
		"### Done",
		"- [x] Design storage schema",
		"### In Progress",
		"- [~] Wire handoff generator",
		"### Pending",
		"- [ ] Run cross-platform build",
		"<files>",
		"store.go (RW)",
		"handoff.go (Write)",
		"loopguard.go (Read)",
		"</files>",
		"internal/memory/store.go | 120 ++++++++++++",
		"- auth: pkce-s256",
		"- db: sqlite-wal",
		"go test ./internal/memory/...",
		"exit 1",
		"artifact://3",
		"420 lines",
		"18432 bytes",
		"Connect internal/memory into M5 MCP tool handlers",
	} {
		if !strings.Contains(res.Markdown, want) {
			t.Fatalf("handoff markdown missing %q:\n%s", want, res.Markdown)
		}
	}

	// Saved notes inside handoff must be alphabetically sorted.
	if strings.Index(res.Markdown, "- auth: pkce-s256") >= strings.Index(res.Markdown, "- db: sqlite-wal") {
		t.Fatalf("notes inside handoff not sorted alphabetically:\n%s", res.Markdown)
	}

	// Strictly zero em-dashes in Markdown and ResumePrompt.
	if strings.Contains(res.Markdown, "\u2014") {
		t.Fatalf("handoff Markdown contains em-dash")
	}
	if strings.Contains(res.ResumePrompt, "\u2014") {
		t.Fatalf("handoff ResumePrompt contains em-dash")
	}
	if !strings.Contains(res.ResumePrompt, res.RelPath) {
		t.Fatalf("ResumePrompt must reference %q, got:\n%s", res.RelPath, res.ResumePrompt)
	}
}

func checkHandoffFile(t *testing.T, res HandoffResult) {
	t.Helper()
	// Verify disk content and permissions.
	onDisk, err := os.ReadFile(res.FilePath)
	if err != nil {
		t.Fatalf("read saved handoff: %v", err)
	}
	if string(onDisk) != res.Markdown {
		t.Fatalf("saved file contents differ from returned Markdown")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(res.FilePath)
		if err != nil {
			t.Fatalf("stat handoff file: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected handoff file mode 0600, got %#o", perm)
		}
		dirInfo, err := os.Stat(filepath.Dir(res.FilePath))
		if err != nil {
			t.Fatalf("stat handoffs dir: %v", err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("expected handoffs dir mode 0700, got %#o", perm)
		}
	}
}

func checkSecondHandoff(t *testing.T, store *Store, req HandoffRequest, res1 HandoffResult) {
	t.Helper()
	// Second handoff at the exact same timestamp must pick a unique suffix without overwriting #1.
	req2 := req
	req2.Goal = "Second handoff in same second"
	res2, err := store.BuildSessionHandoff(req2)
	if err != nil {
		t.Fatalf("BuildSessionHandoff #2: %v", err)
	}
	if res2.FilePath == res1.FilePath {
		t.Fatalf("same-second handoff overwrote existing file %q", res1.FilePath)
	}
	if !strings.HasPrefix(res2.RelPath, ".webjjonku/handoffs/20261127-143005-") || !strings.HasSuffix(res2.RelPath, ".md") {
		t.Fatalf("unexpected suffixed RelPath: %q", res2.RelPath)
	}
	stillFirst, err := os.ReadFile(res1.FilePath)
	if err != nil {
		t.Fatalf("re-read first handoff: %v", err)
	}
	if !strings.Contains(string(stillFirst), "Implement internal/memory store") {
		t.Fatalf("first handoff file was overwritten by second call")
	}
}

func TestConcurrentRememberUpdatePlanAndRecall(t *testing.T) {
	t.Parallel()

	// Property: Concurrent Remember, UpdatePlan, Recall, and HasIncompletePlan operations
	// on the same workspace serialize cleanly via in-process mutex + flock with zero lost
	// updates, zero JSON corruption, and zero data races under -race.
	// Fault detected: race condition on lock map, torn writes, or lost note updates
	// during read-modify-write cycles.
	configDir := t.TempDir()
	ws := t.TempDir()
	store := NewStore(configDir)

	const workers = 12
	var wg sync.WaitGroup
	errCh := make(chan error, workers*3)

	for i := range workers {
		wg.Go(func() {
			key := fmt.Sprintf("worker-%02d", i)
			val := fmt.Sprintf("value-%02d", i)
			if err := store.Remember(ws, key, val); err != nil {
				errCh <- fmt.Errorf("Remember(%s): %w", key, err)
				return
			}
			if _, _, err := store.Recall(ws); err != nil {
				errCh <- fmt.Errorf("Recall(%s): %w", key, err)
				return
			}
		})
	}

	for i := range 6 {
		wg.Go(func() {
			steps := []PlanStep{
				{Step: fmt.Sprintf("Done %d", i), Status: StatusCompleted},
				{Step: fmt.Sprintf("Active %d", i), Status: StatusInProgress},
			}
			if _, err := store.UpdatePlan(ws, fmt.Sprintf("round %d", i), steps); err != nil {
				errCh <- fmt.Errorf("UpdatePlan(%d): %w", i, err)
			}
			_ = store.HasIncompletePlan(ws)
		})
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent operation failed: %v", err)
	}

	finalData, err := store.Load(ws)
	if err != nil {
		t.Fatalf("final Load: %v", err)
	}
	if len(finalData.Notes) != workers {
		t.Fatalf("lost updates detected: got %d notes, want %d", len(finalData.Notes), workers)
	}
	for i := range workers {
		key := fmt.Sprintf("worker-%02d", i)
		want := fmt.Sprintf("value-%02d", i)
		if got := finalData.Notes[key]; got != want {
			t.Fatalf("note %q: got %q, want %q", key, got, want)
		}
	}
	if len(finalData.Plan) != 2 {
		t.Fatalf("expected valid 2-step plan after concurrent updates, got %+v", finalData.Plan)
	}

	// Ensure no leftover temporary files remain in project memory dir.
	entries, err := os.ReadDir(filepath.Dir(store.MemoryPath(ws)))
	if err != nil {
		t.Fatalf("readdir project memory dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") || strings.Contains(entry.Name(), ".tmp-") {
			t.Fatalf("leftover temp file found: %q", entry.Name())
		}
	}
}

func TestEdgeCasesErrorGuardsCorruptJSONAndMinimalHandoff(t *testing.T) {
	t.Parallel()

	// Property: Invalid store/workspace inputs fail closed; corrupt memory.json surfaces
	// a parse error rather than silently overwriting data; minimal handoffs still emit
	// all 6 sections with zero em-dashes.
	// Fault detected: nil pointer dereference, silent clobber of corrupt JSON, or
	// missing sections when optional handoff fields are empty.
	checkNilStore(t)

	configDir := t.TempDir()
	ws := t.TempDir()
	store := NewStore(configDir)

	checkGuardInputs(t, store, ws)

	checkMinimalHandoff(t, store, ws)

	checkCorruptJSON(t, store, ws)
}

func checkNilStore(t *testing.T) {
	t.Helper()
	var nilStore *Store
	if got := nilStore.MemoryPath("/tmp/ws"); got != "" {
		t.Fatalf("nil Store.MemoryPath expected empty, got %q", got)
	}
	if _, err := nilStore.Load("/tmp/ws"); !errors.Is(err, ErrEmptyConfigDir) {
		t.Fatalf("nil Store.Load expected ErrEmptyConfigDir, got %v", err)
	}
	if _, err := nilStore.BuildSessionHandoff(HandoffRequest{WorkspaceRoot: "/tmp/ws"}); !errors.Is(err, ErrEmptyConfigDir) {
		t.Fatalf("nil Store.BuildSessionHandoff expected ErrEmptyConfigDir, got %v", err)
	}

	emptyStore := NewStore("   ")
	if _, err := emptyStore.Load("/tmp/ws"); !errors.Is(err, ErrEmptyConfigDir) {
		t.Fatalf("empty configDir Load expected ErrEmptyConfigDir, got %v", err)
	}
}

func checkGuardInputs(t *testing.T, store *Store, ws string) {
	t.Helper()
	if _, err := store.Load("   "); !errors.Is(err, ErrEmptyWorkspace) {
		t.Fatalf("empty workspace Load expected ErrEmptyWorkspace, got %v", err)
	}
	if _, err := store.BuildSessionHandoff(HandoffRequest{WorkspaceRoot: ""}); !errors.Is(err, ErrEmptyWorkspace) {
		t.Fatalf("empty workspace BuildSessionHandoff expected ErrEmptyWorkspace, got %v", err)
	}

	// Empty Recall returns helpful message without handover claim disclaimer and without em-dash.
	emptyRecall, _, err := store.Recall(ws)
	if err != nil {
		t.Fatalf("empty Recall: %v", err)
	}
	if emptyRecall == "" || strings.Contains(emptyRecall, "\u2014") {
		t.Fatalf("unexpected empty Recall output: %q", emptyRecall)
	}
}

func checkMinimalHandoff(t *testing.T, store *Store, ws string) {
	t.Helper()
	// Minimal BuildSessionHandoff with no plan, no notes, and no optional context still emits all 6 sections.
	minRes, err := store.BuildSessionHandoff(HandoffRequest{
		WorkspaceRoot: ws,
		Now:           func() time.Time { return time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("minimal BuildSessionHandoff: %v", err)
	}
	for _, heading := range []string{
		"## Goal",
		"## Constraints & Preferences",
		"## Progress",
		"### Done",
		"### In Progress",
		"### Pending",
		"## Key Decisions",
		"## Critical Context",
		"## Next Steps",
	} {
		if !strings.Contains(minRes.Markdown, heading) {
			t.Fatalf("minimal handoff missing %q:\n%s", heading, minRes.Markdown)
		}
	}
	if strings.Contains(minRes.Markdown, "\u2014") || strings.Contains(minRes.ResumePrompt, "\u2014") {
		t.Fatalf("minimal handoff contains forbidden em-dash")
	}
}

func checkCorruptJSON(t *testing.T, store *Store, ws string) {
	t.Helper()
	// Corrupt memory.json must return an error on Load and Remember rather than wiping the file.
	memPath := store.MemoryPath(ws)
	if err := os.MkdirAll(filepath.Dir(memPath), 0o700); err != nil {
		t.Fatalf("mkdir memory dir: %v", err)
	}
	const corruptPayload = "{not-valid-json"
	if err := os.WriteFile(memPath, []byte(corruptPayload), 0o600); err != nil {
		t.Fatalf("write corrupt memory.json: %v", err)
	}
	if _, err := store.Load(ws); err == nil {
		t.Fatalf("Load on corrupt JSON must fail")
	}
	if err := store.Remember(ws, "k", "v"); err == nil {
		t.Fatalf("Remember on corrupt JSON must fail")
	}
	stillCorrupt, err := os.ReadFile(memPath)
	if err != nil {
		t.Fatalf("read corrupt memory.json: %v", err)
	}
	if string(stillCorrupt) != corruptPayload {
		t.Fatalf("corrupt memory.json was overwritten on failed Remember")
	}
}

func TestCrossStoreFlockAndConcurrentSameSecondHandoffs(t *testing.T) {
	t.Parallel()

	// Property: Separate Store instances targeting the same configDir serialize through
	// OS flock without losing writes, and concurrent same-second BuildSessionHandoff calls
	// allocate distinct handoff files without clobbering.
	// Fault detected: relying solely on in-process mutex without OS flock, or race
	// window in unique handoff filename selection.
	configDir := t.TempDir()
	ws := t.TempDir()

	const writers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, writers*2)
	fixedTime := time.Date(2026, 11, 27, 16, 45, 0, 0, time.UTC)
	handoffPaths := make(chan string, writers)

	for i := range writers {
		wg.Go(func() {
			// Separate Store instance per goroutine exercises OS flock directly.
			s := NewStore(configDir)
			key := fmt.Sprintf("proc-%02d", i)
			val := fmt.Sprintf("val-%02d", i)
			if err := s.Remember(ws, key, val); err != nil {
				errCh <- fmt.Errorf("Remember(%s): %w", key, err)
				return
			}
			res, err := s.BuildSessionHandoff(HandoffRequest{
				WorkspaceRoot: ws,
				Goal:          fmt.Sprintf("handoff-%02d", i),
				Now:           func() time.Time { return fixedTime },
			})
			if err != nil {
				errCh <- fmt.Errorf("BuildSessionHandoff(%d): %w", i, err)
				return
			}
			handoffPaths <- res.FilePath
		})
	}

	wg.Wait()
	close(errCh)
	close(handoffPaths)

	for err := range errCh {
		t.Fatalf("cross-store concurrent op failed: %v", err)
	}

	verifier := NewStore(configDir)
	data, err := verifier.Load(ws)
	if err != nil {
		t.Fatalf("Load after cross-store writes: %v", err)
	}
	if len(data.Notes) != writers {
		t.Fatalf("expected %d notes after cross-store flock writes, got %d", writers, len(data.Notes))
	}

	seenPaths := make(map[string]struct{}, writers)
	for p := range handoffPaths {
		if _, dup := seenPaths[p]; dup {
			t.Fatalf("duplicate handoff file path allocated: %q", p)
		}
		seenPaths[p] = struct{}{}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("handoff file %q missing on disk: %v", p, err)
		}
	}
	if len(seenPaths) != writers {
		t.Fatalf("expected %d distinct handoff files, got %d", writers, len(seenPaths))
	}
}
