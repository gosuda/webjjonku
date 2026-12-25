package lock_test

import (
	"errors"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/lock"
)

// readAlways reads the live metadata without a pause until the returned function runs.
// Status queries do the same at any moment, also while the owner changes instance.lock.
func readAlways(dir string) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			default:
				_, _, _ = lock.ReadLive(dir)
			}
		}
	}()
	return func() {
		close(quit)
		<-done
	}
}

// acquire waits for the lock, which a reader takes for a moment.
func acquire(t *testing.T, dir string) *lock.Handle {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		h, err := lock.Acquire(dir, lock.InstanceInfo{Port: 3847})
		if err == nil {
			return h
		}
		if !errors.Is(err, lock.ErrAlreadyRunning) {
			t.Fatal(err)
		}
	}
	t.Fatal("no lock in time")
	return nil
}

func TestUpdateWhileAnotherProcessReads(t *testing.T) {
	dir := t.TempDir()
	h := acquire(t, dir)
	defer func() { _ = h.Release() }()
	defer readAlways(dir)()
	for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); {
		if err := h.Update(lock.InstanceInfo{Port: 3848}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReleaseWhileAnotherProcessReads(t *testing.T) {
	dir := t.TempDir()
	defer readAlways(dir)()
	for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); {
		if err := acquire(t, dir).Release(); err != nil {
			t.Fatal(err)
		}
	}
}
