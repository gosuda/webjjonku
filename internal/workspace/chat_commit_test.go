package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestWorktreeSwitchRejectsDetachedSource(t *testing.T) {
	t.Parallel()
	const chat = "c_000000000104"
	checkout := t.TempDir()
	owned := filepath.Join(checkout, "existing")
	if err := os.WriteFile(owned, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	var ws *Manager
	creator := func(_ context.Context, _ string) (string, error) {
		return checkout, ws.DetachMount("source")
	}
	ws, err := NewManager([]string{t.TempDir()}, "", WithWorktreeCreator(creator))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	before := ws.Roots()
	mt, err := ws.AttachMount(Mount{ID: "source", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.SetActiveRootFor(t.Context(), chat, mt.Root, true); !errors.Is(err, ErrOutsideWorkspace) {
		t.Errorf("switch after detach: got %v, want ErrOutsideWorkspace", err)
	}
	if got := ws.Roots(); !slices.Equal(got, before) || ws.ActiveRootFor(chat) != before[0] || ws.WorkspaceChangedFor(chat) {
		t.Errorf("published checkout from detached source: roots %v, active %q", got, ws.ActiveRootFor(chat))
	}
	if data, err := os.ReadFile(owned); err != nil || string(data) != "unchanged" {
		t.Errorf("modified unowned checkout: %q, %v", data, err)
	}
}

func TestWorktreeSwitchReportsAbortFailure(t *testing.T) {
	t.Parallel()
	const chat = "c_000000000105"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	abortErr := errors.New("checkout retained")
	checkout := t.TempDir()
	prepare := func(_ context.Context, _ string) (string, func() error, error) {
		cancel()
		return checkout, func() error { return abortErr }, nil
	}
	ws, err := NewManager([]string{t.TempDir()}, "", WithWorktreePreparer(prepare))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	before := ws.Roots()
	_, err = ws.SetActiveRootFor(ctx, chat, before[0], true)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, abortErr) {
		t.Errorf("switch error = %v, want cancellation and cleanup failure", err)
	}
	if got := ws.Roots(); !slices.Equal(got, before) || ws.ActiveRootFor(chat) != before[0] {
		t.Errorf("published canceled checkout: roots %v, active %q", got, ws.ActiveRootFor(chat))
	}
}
