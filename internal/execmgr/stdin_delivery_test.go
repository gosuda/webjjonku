package execmgr

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type nativeWriteResult struct {
	n   int
	err error
}

type controlledStdin struct {
	writes      chan string
	results     chan nativeWriteResult
	closed      chan struct{}
	finishClose <-chan struct{}
}

func (*controlledStdin) SetWriteDeadline(time.Time) error { return os.ErrNoDeadline }

func (w *controlledStdin) Write(p []byte) (int, error) {
	select {
	case w.writes <- string(p):
	case <-w.closed:
		return 0, io.ErrClosedPipe
	}
	select {
	case result := <-w.results:
		return result.n, result.err
	case <-w.closed:
		return 0, io.ErrClosedPipe
	}
}

func (w *controlledStdin) Close() error {
	close(w.closed)
	if w.finishClose != nil {
		<-w.finishClose
	}
	return nil
}

func (w *controlledStdin) expectWrite(t *testing.T, want string) {
	t.Helper()
	synctest.Wait()
	select {
	case got := <-w.writes:
		if got != want {
			t.Fatalf("native write = %q, want %q", got, want)
		}
	default:
		t.Fatalf("native writer did not receive %q", want)
	}
}

func newStdinSession(t *testing.T) (*Manager, *controlledStdin, func()) {
	t.Helper()
	w := &controlledStdin{
		writes:  make(chan string, 1),
		results: make(chan nativeWriteResult, 1),
		closed:  make(chan struct{}),
	}
	_, cancel := context.WithCancel(t.Context())
	s := &session{
		id: 1, ownerChatID: normalizeOwnerChatID(""), stdinW: w,
		buf: NewDefaultPendingBuffer(), sessCancel: cancel,
		exitedCh: make(chan struct{}), eofCh: make(chan struct{}), escCancel: make(chan struct{}),
	}
	close(s.eofCh)
	m := New()
	m.commitSession(s)
	exit := sync.OnceFunc(func() {
		s.mu.Lock()
		s.exited = true
		s.mu.Unlock()
		close(s.exitedCh)
	})
	t.Cleanup(func() {
		exit()
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	return m, w, exit
}

func pendingStdinWrite(ctx context.Context, m *Manager) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := m.WriteStdin(ctx, WriteStdinRequest{SessionID: 1, Chars: "pending"})
		done <- err
	}()
	return done
}

func awaitStdinWrite(t *testing.T, done <-chan error, want error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, want) {
			t.Fatalf("WriteStdin returned %v, want %v", err, want)
		}
	case <-time.After(time.Second):
		t.Fatal("WriteStdin did not return")
	}
}

func TestWriteStdinNoDeadlineReportsNativeResult(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, w, _ := newStdinSession(t)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		for _, tc := range []struct {
			text   string
			result nativeWriteResult
			want   error
		}{
			{"reject", nativeWriteResult{0, os.ErrPermission}, os.ErrPermission},
			{"short", nativeWriteResult{2, nil}, io.ErrShortWrite},
			{"retry", nativeWriteResult{5, nil}, nil},
		} {
			w.results <- tc.result
			res, err := m.WriteStdin(ctx, WriteStdinRequest{SessionID: 1, Chars: tc.text})
			if !errors.Is(err, tc.want) || res.Exited {
				t.Fatalf("WriteStdin(%q) = %+v, %v; want live session and %v", tc.text, res, err, tc.want)
			}
			w.expectWrite(t, tc.text)
		}
	})
}

func TestWriteStdinNoDeadlineQueuedCancellationPreservesDelivery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, w, _ := newStdinSession(t)
		pending := pendingStdinWrite(t.Context(), m)
		w.expectWrite(t, "pending")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := m.WriteStdin(ctx, WriteStdinRequest{SessionID: 1, Chars: "queued"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued write returned %v, want deadline exceeded", err)
		}
		select {
		case err := <-pending:
			t.Fatalf("WriteStdin returned before native delivery: %v", err)
		case got := <-w.writes:
			t.Fatalf("concurrent native write: %q", got)
		case <-w.closed:
			t.Fatal("queued cancellation closed pending input")
		default:
		}
		w.results <- nativeWriteResult{len("pending"), nil}
		awaitStdinWrite(t, pending, nil)
	})
}

func TestWriteStdinNoDeadlineCancellationInterruptsBlockedInput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, w, _ := newStdinSession(t)
		release := make(chan struct{})
		defer close(release)
		w.finishClose = release
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pending := pendingStdinWrite(ctx, m)
		w.expectWrite(t, "pending")
		cancel()
		awaitStdinWrite(t, pending, context.Canceled)
		synctest.Wait()
		select {
		case <-w.closed:
		default:
			t.Fatal("canceled write still pending at native pipe")
		}
		later, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		_, err := m.WriteStdin(later, WriteStdinRequest{SessionID: 1, Chars: "later"})
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("write after interruption returned %v, want closed pipe", err)
		}
		res, err := m.WriteStdin(later, WriteStdinRequest{SessionID: 1, YieldTimeMS: DefaultWriteYieldMS})
		if err != nil || res.Exited || res.SessionID != 1 {
			t.Fatalf("poll after interruption = %+v, %v; want live session", res, err)
		}
	})
}

func TestWriteStdinNoDeadlineExitReleasesBlockedInput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, w, exit := newStdinSession(t)
		pending := pendingStdinWrite(t.Context(), m)
		w.expectWrite(t, "pending")
		exit()
		awaitStdinWrite(t, pending, nil)
		if m.ActiveCount() != 0 {
			t.Fatal("exited session was not finalized")
		}
		select {
		case <-w.closed:
		default:
			t.Fatal("native input still open after finalization")
		}
	})
}
