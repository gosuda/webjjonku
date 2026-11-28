//go:build unix

package prompt

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Property: A FIFO (named pipe) at a higher-precedence project doc candidate (AGENTS.md)
// never blocks LoadProjectDoc and falls back cleanly to the next valid regular file (GEMINI.md).
// Fault detected: Blocking root.Open on FIFO before checking Mode().IsRegular().
func TestLoadProjectDocSkipsFIFOWithoutDeadlock(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	fifoPath := filepath.Join(ws, "AGENTS.md")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", fifoPath, err)
	}
	if err := os.WriteFile(filepath.Join(ws, "GEMINI.md"), []byte("fallback-gemini-rules"), 0o600); err != nil {
		t.Fatalf("write GEMINI.md: %v", err)
	}

	type outcome struct {
		doc ProjectDoc
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		doc, err := LoadProjectDoc(ws)
		done <- outcome{doc: doc, err: err}
	}()

	select {
	case out := <-done:
		if out.err != nil {
			t.Fatalf("LoadProjectDoc: %v", out.err)
		}
		if !out.doc.Found || out.doc.Filename != "GEMINI.md" || out.doc.Content != "fallback-gemini-rules" {
			t.Fatalf("LoadProjectDoc = %+v, want Found=true Filename=GEMINI.md Content=fallback-gemini-rules", out.doc)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("LoadProjectDoc deadlocked on FIFO AGENTS.md")
	}
}

// Property: A FIFO (named pipe) passed directly as workspaceRoot never blocks
// LoadProjectDoc; non-directory roots fail immediately before os.OpenRoot.
// Fault detected: Blocking os.OpenRoot(ws) on FIFO before verifying fi.IsDir().
func TestLoadProjectDocWorkspaceRootFIFODoesNotDeadlock(t *testing.T) {
	t.Parallel()

	wsFIFO := filepath.Join(t.TempDir(), "ws.fifo")
	if err := syscall.Mkfifo(wsFIFO, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", wsFIFO, err)
	}

	type outcome struct {
		doc ProjectDoc
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		doc, err := LoadProjectDoc(wsFIFO)
		done <- outcome{doc: doc, err: err}
	}()

	select {
	case out := <-done:
		if out.err == nil {
			t.Fatalf("LoadProjectDoc(FIFO) = (%+v, nil), want non-directory error", out.doc)
		}
		if out.doc.Found {
			t.Fatalf("LoadProjectDoc(FIFO) unexpectedly found doc: %+v", out.doc)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("LoadProjectDoc deadlocked on FIFO workspaceRoot")
	}
}
