package audit

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAuditRejectsSymlinkAndInsecurePerms(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	linkPath := filepath.Join(dir, DefaultFileName)
	if err := os.Symlink(target, linkPath); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}

	if _, err := NewLogger(dir); err == nil {
		t.Fatalf("expected NewLogger to reject symlink audit.jsonl")
	}

	if runtime.GOOS != "windows" {
		permDir := t.TempDir()
		badFile := filepath.Join(permDir, DefaultFileName)
		if err := os.WriteFile(badFile, nil, 0o644); err != nil {
			t.Fatalf("write insecure file: %v", err)
		}
		if err := os.Chmod(badFile, 0o644); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		if _, err := NewLogger(permDir); err == nil {
			t.Fatalf("expected NewLogger to reject 0644 audit.jsonl")
		}
	}

	okDir := t.TempDir()
	logger, err := NewLogger(okDir)
	if err != nil {
		t.Fatalf("NewLogger valid dir: %v", err)
	}
	defer func() { _ = logger.Close() }()

	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(filepath.Join(okDir, DefaultFileName))
		if statErr != nil {
			t.Fatalf("stat audit.jsonl: %v", statErr)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("audit.jsonl mode: got %04o, want 0600", perm)
		}
	}
}

func TestAuditSecretShieldRedaction(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logger, err := NewLogger(dir)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	defer func() { _ = logger.Close() }()

	ch, unsub := logger.Subscribe()
	defer unsub()

	rawToken := "wja_0123456789abcdef0123456789abcdef"
	rawAPIKey := "sk-proj-abcdefghijklmnopqrstuvwxyz0123456789"
	rawPass := "super-secret-password-999"

	logger.Record(Event{
		CallID:   "call-1",
		Category: "tool",
		Tool:     "exec_command",
		Status:   "error",
		Summary:  "used token " + rawToken,
		Error:    "upstream rejected " + rawAPIKey,
		Metadata: map[string]any{
			"password": rawPass,
			"nested": map[string]any{
				"bearer": "Bearer " + rawToken,
			},
			"safe": "hello",
		},
	})

	// Verify SSE event redacted.
	select {
	case ev := <-ch:
		assertNoRawSecrets(t, ev, rawToken, rawAPIKey, rawPass)
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SSE event")
	}

	// Verify Recent() redacted.
	recent := logger.Recent(10)
	if len(recent) != 1 {
		t.Fatalf("Recent len: got %d, want 1", len(recent))
	}
	assertNoRawSecrets(t, recent[0], rawToken, rawAPIKey, rawPass)

	// Verify disk JSONL redacted.
	data, err := os.ReadFile(filepath.Join(dir, DefaultFileName))
	if err != nil {
		t.Fatalf("read audit.jsonl: %v", err)
	}
	rawDisk := string(data)
	for _, secret := range []string{rawToken, rawAPIKey, rawPass} {
		if strings.Contains(rawDisk, secret) {
			t.Fatalf("raw secret %q leaked to disk JSONL: %s", secret, rawDisk)
		}
	}
	if !strings.Contains(rawDisk, "[REDACTED:") {
		t.Fatalf("expected redaction marker on disk: %s", rawDisk)
	}
}

func assertNoRawSecrets(t *testing.T, ev Event, secrets ...string) {
	t.Helper()
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	s := string(b)
	for _, secret := range secrets {
		if strings.Contains(s, secret) {
			t.Fatalf("raw secret %q found in event: %s", secret, s)
		}
	}
	if !strings.Contains(s, "[REDACTED:") {
		t.Fatalf("expected redaction markers in event: %s", s)
	}
}

func TestAuditRotation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logger, err := NewLogger(
		dir,
		WithMaxFileBytes(220),
		WithMaxArchives(2),
	)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	defer func() { _ = logger.Close() }()

	for i := range 20 {
		logger.Record(Event{
			CallID:   fmt.Sprintf("rot-%02d", i),
			Category: "tool",
			Tool:     "read_file",
			Status:   "ok",
			Summary:  strings.Repeat("x", 60),
		})
	}

	activePath := filepath.Join(dir, DefaultFileName)
	arch1 := activePath + ".1"
	arch2 := activePath + ".2"
	arch3 := activePath + ".3"

	for _, p := range []string{activePath, arch1, arch2} {
		info, statErr := os.Stat(p)
		if statErr != nil {
			t.Fatalf("expected rotated file %q to exist: %v", p, statErr)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("file %q perm: got %04o, want 0600", p, info.Mode().Perm())
		}
		// Verify every line in each file is valid JSON.
		f, openErr := os.Open(p)
		if openErr != nil {
			t.Fatalf("open %q: %v", p, openErr)
		}
		sc := bufio.NewScanner(f)
		lineCount := 0
		for sc.Scan() {
			var ev Event
			if jerr := json.Unmarshal(sc.Bytes(), &ev); jerr != nil {
				_ = f.Close()
				t.Fatalf("invalid JSON line in %q: %v", p, jerr)
			}
			lineCount++
		}
		if err := sc.Err(); err != nil {
			_ = f.Close()
			t.Fatalf("scan %q: %v", p, err)
		}
		_ = f.Close()
		if lineCount == 0 {
			t.Fatalf("expected non-empty JSONL file %q", p)
		}
	}

	if _, statErr := os.Stat(arch3); !os.IsNotExist(statErr) {
		t.Fatalf("expected %q not to exist (maxArchives=2), got err=%v", arch3, statErr)
	}
}

func TestAuditRingBufferWrap(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logger, err := NewLogger(dir, WithRingSize(5))
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	defer func() { _ = logger.Close() }()

	for i := 1; i <= 12; i++ {
		logger.Record(Event{CallID: fmt.Sprintf("ev-%d", i)})
	}

	all := logger.Recent(0)
	if len(all) != 5 {
		t.Fatalf("Recent(0) len: got %d, want 5", len(all))
	}
	for i, wantID := range []string{"ev-8", "ev-9", "ev-10", "ev-11", "ev-12"} {
		if all[i].CallID != wantID {
			t.Fatalf("Recent(0)[%d]: got %q, want %q", i, all[i].CallID, wantID)
		}
	}

	last3 := logger.Recent(3)
	if len(last3) != 3 {
		t.Fatalf("Recent(3) len: got %d, want 3", len(last3))
	}
	for i, wantID := range []string{"ev-10", "ev-11", "ev-12"} {
		if last3[i].CallID != wantID {
			t.Fatalf("Recent(3)[%d]: got %q, want %q", i, last3[i].CallID, wantID)
		}
	}
}

func TestAuditNonBlockingSSESlowConsumerDropOldest(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logger, err := NewLogger(dir, WithSubBuffer(2))
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	defer func() { _ = logger.Close() }()

	ch, unsub := logger.Subscribe()

	// Push 5 events into a capacity-2 subscriber channel without reading:
	// Record must never block and must retain the newest 2 events (ev-4, ev-5).
	for i := 1; i <= 5; i++ {
		logger.Record(Event{CallID: fmt.Sprintf("ev-%d", i)})
	}

	var got []string
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for len(got) < 2 {
		select {
		case ev := <-ch:
			got = append(got, ev.CallID)
			if !timer.Stop() {
				<-timer.C
			}
			timer.Reset(time.Second)
		case <-timer.C:
			t.Fatalf("timed out reading buffered SSE events; got %v", got)
		}
	}
	if got[0] != "ev-4" || got[1] != "ev-5" {
		t.Fatalf("drop-oldest behavior: got %v, want [ev-4 ev-5]", got)
	}

	// Unsubscribe must be idempotent and close the channel.
	unsub()
	unsub()
	unsub()
	if _, open := <-ch; open {
		t.Fatalf("expected subscriber channel to be closed after unsub")
	}
}

func TestAuditDiskFailureNeverPanics(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logger, err := NewLogger(dir, WithMaxFileBytes(50), WithMaxArchives(1))
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	defer func() { _ = logger.Close() }()

	ch, unsub := logger.Subscribe()
	defer unsub()

	// Sabotage rotation by replacing archive target with a non-empty directory.
	archDir := filepath.Join(dir, DefaultFileName+".1")
	if mkErr := os.MkdirAll(filepath.Join(archDir, "blocker"), 0o700); mkErr != nil {
		t.Fatalf("mkdir blocker: %v", mkErr)
	}

	// First write succeeds; second write triggers rotation failure, must NOT panic.
	logger.Record(Event{CallID: "first", Summary: strings.Repeat("a", 40)})
	logger.Record(Event{CallID: "second", Summary: strings.Repeat("b", 40)})

	if logger.LastError() == nil {
		t.Fatalf("expected non-nil LastError after sabotaged rotation")
	}

	// Ring buffer and SSE still received both events despite disk failure.
	recent := logger.Recent(10)
	if len(recent) != 2 || recent[1].CallID != "second" {
		t.Fatalf("Recent after disk failure: got %+v", recent)
	}
	ev1 := <-ch
	ev2 := <-ch
	if ev1.CallID != "first" || ev2.CallID != "second" {
		t.Fatalf("SSE after disk failure: got %q, %q", ev1.CallID, ev2.CallID)
	}
}

func TestAuditConcurrentRace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logger, err := NewLogger(
		dir,
		WithMaxFileBytes(1024),
		WithMaxArchives(3),
		WithRingSize(32),
		WithSubBuffer(8),
	)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}

	var wg sync.WaitGroup
	// Concurrent writers.
	for w := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 40 {
				logger.Record(Event{
					CallID:   fmt.Sprintf("w%d-%d", id, i),
					Category: "tool",
					Tool:     "edit",
					Status:   "ok",
					Summary:  fmt.Sprintf("edit step %d token wja_0123456789abcdef01234567", i),
					Metadata: map[string]any{"iter": i},
				})
			}
		}(w)
	}

	// Concurrent subscribers + readers.
	for range 4 {
		wg.Go(func() {
			ch, unsub := logger.Subscribe()
			defer unsub()
			for range 20 {
				_ = logger.Recent(10)
				select {
				case _, ok := <-ch:
					if !ok {
						return
					}
				default:
				}
			}
		})
	}

	wg.Wait()
	if err := logger.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Second Close is idempotent.
	if err := logger.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
