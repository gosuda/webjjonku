package lock_test

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"gosuda.org/webjjonku/internal/lock"
)

func TestAcquireUpdateReleaseLifecycle(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	h, err := lock.Acquire(dir, lock.InstanceInfo{
		Profile:    "work",
		Port:       3847,
		BasePath:   "/work",
		IPCNetwork: "unix",
		IPCAddress: filepath.Join(dir, "hub.sock"),
	})
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	defer func() { _ = h.Release() }()

	info := h.Info()
	checkInitialInfo(t, info)

	checkLockFilePerm(t, dir)

	checkDuplicateAcquire(t, dir)

	checkLiveMatches(t, dir, info)

	checkLifecycleUpdate(t, h, dir, info)

	h2 := checkReleaseAndReacquire(t, dir, h, info)
	defer func() { _ = h2.Release() }()
}

func checkInitialInfo(t *testing.T, info lock.InstanceInfo) {
	t.Helper()
	if info.PID != os.Getpid() {
		t.Fatalf("expected PID %d, got %d", os.Getpid(), info.PID)
	}
	if len(info.IPCToken) != 64 {
		t.Fatalf("expected 64-char hex ipcToken, got len=%d (%q)", len(info.IPCToken), info.IPCToken)
	}
	if _, err := hex.DecodeString(info.IPCToken); err != nil {
		t.Fatalf("ipcToken is not valid hex: %v", err)
	}
	if info.InstanceID == "" || info.StartedAt == "" {
		t.Fatalf("expected non-empty instanceId and startedAt, got %+v", info)
	}
	if info.LocalBaseURL != "http://127.0.0.1:3847" {
		t.Fatalf("unexpected default localBaseUrl: %+v", info)
	}
}

func checkLockFilePerm(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	st, err := os.Stat(filepath.Join(dir, lock.LockFileName))
	if err != nil {
		t.Fatalf("stat instance.lock: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected instance.lock mode 0600, got %04o", perm)
	}
}

func checkDuplicateAcquire(t *testing.T, dir string) {
	t.Helper()
	// Duplicate acquire must fail with ErrAlreadyRunning.
	if _, err := lock.Acquire(dir, lock.InstanceInfo{Port: 3847}); !errors.Is(err, lock.ErrAlreadyRunning) {
		t.Fatalf("expected ErrAlreadyRunning on duplicate Acquire, got %v", err)
	}
}

func checkLiveMatches(t *testing.T, dir string, info lock.InstanceInfo) {
	t.Helper()
	// ReadLive must report live with matching info.
	live, ok, err := lock.ReadLive(dir)
	if err != nil || !ok || live == nil {
		t.Fatalf("ReadLive while held: live=%+v ok=%v err=%v", live, ok, err)
	}
	if live.IPCToken != info.IPCToken || live.InstanceID != info.InstanceID || live.Profile != "work" {
		t.Fatalf("ReadLive mismatch: got=%+v want=%+v", live, info)
	}
}

func checkLifecycleUpdate(t *testing.T, h *lock.Handle, dir string, info lock.InstanceInfo) {
	t.Helper()
	// Update preserves immutable identity & IPC fields while updating public & relay URLs.
	if err := h.Update(lock.InstanceInfo{
		PublicBaseURL: "https://relay.example.com/work",
		RelayURL:      "wss://relay.example.com",
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	live2, ok, err := lock.ReadLive(dir)
	if err != nil || !ok || live2 == nil {
		t.Fatalf("ReadLive after Update: live=%+v ok=%v err=%v", live2, ok, err)
	}
	checkUpdateFields(t, live2, info)
}

func checkUpdateFields(t *testing.T, live2 *lock.InstanceInfo, info lock.InstanceInfo) {
	t.Helper()
	if live2.PublicBaseURL != "https://relay.example.com/work" || live2.RelayURL != "wss://relay.example.com" {
		t.Fatalf("Update not reflected: %+v", live2)
	}
	if live2.IPCToken != info.IPCToken || live2.IPCNetwork != "unix" || live2.Port != 3847 {
		t.Fatalf("Update clobbered preserved fields: got=%+v", live2)
	}
}

func checkReleaseAndReacquire(t *testing.T, dir string, h *lock.Handle, info lock.InstanceInfo) *lock.Handle {
	t.Helper()
	// Release is idempotent and frees lock.
	if err := h.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	if err := h.Release(); err != nil {
		t.Fatalf("second Release failed: %v", err)
	}

	if _, ok, err := lock.ReadLive(dir); err != nil || ok {
		t.Fatalf("expected ReadLive=false after Release, got ok=%v err=%v", ok, err)
	}

	// Re-acquire succeeds with a fresh unique ipcToken.
	h2, err := lock.Acquire(dir, lock.InstanceInfo{Port: 3847})
	if err != nil {
		t.Fatalf("re-Acquire after Release failed: %v", err)
	}
	if h2.Info().IPCToken == info.IPCToken {
		t.Fatalf("expected fresh unique ipcToken on re-Acquire")
	}
	return h2
}

func TestReadLiveIgnoresStaleLockfile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	staleJSON := `{"pid":999999,"instanceId":"stale","port":3847,"ipcToken":"deadbeef"}`
	if err := os.WriteFile(filepath.Join(dir, lock.LockFileName), []byte(staleJSON), 0o600); err != nil {
		t.Fatalf("write stale lockfile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, lock.FlockFileName), nil, 0o600); err != nil {
		t.Fatalf("write unlocked flock file: %v", err)
	}

	info, live, err := lock.ReadLive(dir)
	if err != nil {
		t.Fatalf("ReadLive returned error on stale lockfile: %v", err)
	}
	if live || info != nil {
		t.Fatalf("ReadLive mistook stale lockfile for live daemon: live=%v info=%+v", live, info)
	}
}

func TestAcquireConcurrencyExclusive(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	const workers = 12

	var winners atomic.Int32
	var already atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	handles := make(chan *lock.Handle, workers)

	for range workers {
		wg.Go(func() {
			<-start
			h, err := lock.Acquire(dir, lock.InstanceInfo{Port: 3847})
			if err == nil {
				winners.Add(1)
				handles <- h
				return
			}
			if errors.Is(err, lock.ErrAlreadyRunning) {
				already.Add(1)
				return
			}
			t.Errorf("unexpected Acquire error: %v", err)
		})
	}

	close(start)
	wg.Wait()
	close(handles)

	for h := range handles {
		_ = h.Release()
	}

	if winners.Load() != 1 {
		t.Fatalf("expected exactly 1 lock winner, got %d", winners.Load())
	}
	if already.Load() != workers-1 {
		t.Fatalf("expected %d ErrAlreadyRunning, got %d", workers-1, already.Load())
	}
}
