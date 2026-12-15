package failure_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/failure"
)

func TestStoreRecordMaskBoundsFingerprintAndReload(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	st, err := failure.NewStore(dir,
		failure.WithVersion("0.2.0"),
		failure.WithMaxFileBytes(1024),
		failure.WithMaxArchives(2),
		failure.WithNow(func() time.Time {
			now = now.Add(time.Second)
			return now
		}),
	)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	secretTok := "ghp_1234567890abcdefghijklmnopqrstuvwxyz1234"
	rec1 := st.Record(failure.Input{
		Class:     failure.ClassPanic,
		Component: "mcpserver",
		Tool:      "edit",
		CallID:    "call-1",
		Error:     "panic with leaked token " + secretTok + " " + strings.Repeat("x", 5000),
		Args:      map[string]any{"api_key": secretTok, "path": "main.go"},
		Stack: []failure.Frame{
			{Function: "gosuda.org/webjjonku/internal/tools.apply", File: "/Users/alice/src/webjjonku/internal/tools/fs.go", Line: 42},
		},
	})

	requireMaskedRecord(t, rec1, secretTok)

	// Same class/component/tool/stack at a different line number must yield identical fingerprint.
	rec2 := st.Record(failure.Input{
		Class:     failure.ClassPanic,
		Component: "mcpserver",
		Tool:      "edit",
		Error:     "different message",
		Stack: []failure.Frame{
			{Function: "gosuda.org/webjjonku/internal/tools.apply", File: "/home/bob/webjjonku/internal/tools/fs.go", Line: 99},
		},
	})
	if rec1.Fingerprint != rec2.Fingerprint {
		t.Fatalf("fingerprints should match across line/user path differences: %s vs %s", rec1.Fingerprint, rec2.Fingerprint)
	}

	// Distinct class must yield a different fingerprint.
	rec3 := st.Record(failure.Input{
		Class:     failure.ClassRelay,
		Component: "relay",
		Error:     "dial timeout",
	})
	if rec3.Fingerprint == rec1.Fingerprint {
		t.Fatalf("distinct classes must not share fingerprint")
	}

	// Verify disk reload newest-first ordering, class filter, and ID lookup.
	requireReloadedRecords(t, dir, rec3)
}

func requireMaskedRecord(t *testing.T, rec failure.Record, secretTok string) {
	t.Helper()

	if rec.SchemaVersion != failure.SchemaVersion {
		t.Fatalf("schemaVersion = %d, want %d", rec.SchemaVersion, failure.SchemaVersion)
	}
	if len(rec.ID) != 32 {
		t.Fatalf("id length = %d, want 32", len(rec.ID))
	}
	if strings.Contains(rec.Error, secretTok) || strings.Contains(rec.Args, secretTok) {
		t.Fatalf("failure record leaked plaintext secret: err=%q args=%q", rec.Error, rec.Args)
	}
	if len(rec.Error) > failure.MaxErrorBytes || !strings.HasSuffix(rec.Error, "[truncated]") {
		t.Fatalf("error was not bounded to %d bytes: len=%d", failure.MaxErrorBytes, len(rec.Error))
	}
	if len(rec.Stack) != 1 || rec.Stack[0].File != "internal/tools/fs.go" {
		t.Fatalf("frame file path leaked local prefix: %+v", rec.Stack)
	}
}

func requireReloadedRecords(t *testing.T, dir string, rec3 failure.Record) {
	t.Helper()

	loaded, err := failure.LoadRecords(dir, 10, "")
	if err != nil {
		t.Fatalf("LoadRecords failed: %v", err)
	}
	if len(loaded) < 2 || loaded[0].ID != rec3.ID {
		t.Fatalf("expected newest record %s first, got %+v", rec3.ID, loaded)
	}

	relayOnly, err := failure.LoadRecords(dir, 10, failure.ClassRelay)
	if err != nil {
		t.Fatalf("LoadRecords relay filter failed: %v", err)
	}
	if len(relayOnly) != 1 || relayOnly[0].ID != rec3.ID {
		t.Fatalf("expected 1 relay record, got %+v", relayOnly)
	}

	requireRecordByID(t, dir, rec3)
}

func requireRecordByID(t *testing.T, dir string, rec3 failure.Record) {
	t.Helper()

	byID, err := failure.LoadByID(dir, rec3.ID)
	if err != nil || byID.ID != rec3.ID {
		t.Fatalf("LoadByID(%s) failed: rec=%+v err=%v", rec3.ID, byID, err)
	}

	if _, err := failure.LoadByID(dir, "not-a-valid-hex-id"); !errors.Is(err, failure.ErrInvalidID) {
		t.Fatalf("expected ErrInvalidID, got %v", err)
	}
	if _, err := failure.LoadByID(dir, strings.Repeat("a", 32)); !errors.Is(err, failure.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestCaptureStackStripsRuntimeAndFailureFrames(t *testing.T) {
	t.Parallel()

	frames := failure.CaptureStack(0)
	if len(frames) == 0 {
		t.Fatalf("expected non-empty captured stack")
	}
	for _, f := range frames {
		if strings.HasPrefix(f.Function, "runtime.") || strings.HasPrefix(f.Function, "gosuda.org/webjjonku/internal/failure.") {
			t.Fatalf("unexpected internal frame in stack: %+v", f)
		}
		if strings.Contains(f.File, "/Users/") || strings.Contains(f.File, "/home/") {
			t.Fatalf("frame file leaked home directory: %+v", f)
		}
	}
}
