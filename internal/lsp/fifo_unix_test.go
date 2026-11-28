//go:build unix

package lsp

import (
	"context"
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestExecuteRejectsFIFO(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	fifoPath := filepath.Join(root, "pipe.go")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	pool := NewPool()
	defer func() { _ = pool.Close() }()

	start := time.Now()
	_, err := pool.Execute(context.Background(), root, Request{
		Action: "diagnostics",
		Path:   "pipe.go",
	})
	elapsed := time.Since(start)
	if !errors.Is(err, ErrSpecialFile) {
		t.Fatalf("Execute on FIFO error = %v, want ErrSpecialFile", err)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("FIFO rejection took %v, expected immediate return", elapsed)
	}
}
