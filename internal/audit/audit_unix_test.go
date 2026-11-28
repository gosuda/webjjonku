//go:build unix

package audit

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestAuditRejectsFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()

	// Property: NewLogger must reject a named pipe (FIFO) at audit.jsonl promptly
	// without blocking in open(2), whether or not a reader is attached.
	t.Run("readerless FIFO fails immediately", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		fifoPath := filepath.Join(dir, DefaultFileName)
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			l, err := NewLogger(dir)
			if l != nil {
				_ = l.Close()
			}
			errCh <- err
		}()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatalf("expected NewLogger to reject readerless FIFO, got nil error")
			}
		case <-time.After(1 * time.Second):
			// Unblock the wedged open(2) goroutine so test cleanup does not leak.
			if r, openErr := os.OpenFile(fifoPath, os.O_RDONLY|syscall.O_NONBLOCK, 0); openErr == nil {
				_ = r.Close()
			}
			t.Fatalf("NewLogger hung for >1s on readerless FIFO at %s", fifoPath)
		}
	})

	t.Run("FIFO with attached reader is rejected as non-regular", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		fifoPath := filepath.Join(dir, DefaultFileName)
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		reader, err := os.OpenFile(fifoPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatalf("open FIFO reader: %v", err)
		}
		defer func() { _ = reader.Close() }()

		l, err := NewLogger(dir)
		if l != nil {
			_ = l.Close()
		}
		if err == nil {
			t.Fatalf("expected NewLogger to reject FIFO with active reader, got nil error")
		}
	})
}
