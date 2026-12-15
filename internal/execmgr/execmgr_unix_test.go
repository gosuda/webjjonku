//go:build unix

package execmgr

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestWriteStdinCancellationUnblocksQueuedAndPendingWrites(t *testing.T) {
	t.Parallel()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	var calls sync.WaitGroup
	defer func() {
		_ = r.Close()
		_ = w.Close()
		calls.Wait()
	}()

	deadline := time.Now().Add(3 * time.Second)
	if err := r.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()

	sess := &session{
		id:          1,
		ownerChatID: normalizeOwnerChatID(""),
		stdinW:      w,
		buf:         NewDefaultPendingBuffer(),
		exitedCh:    make(chan struct{}),
	}
	mgr := &Manager{sessions: map[int]*session{sess.id: sess}}
	write := func(ctx context.Context, chars string) <-chan error {
		done := make(chan error, 1)
		calls.Go(func() {
			_, err := mgr.WriteStdin(ctx, WriteStdinRequest{SessionID: sess.id, Chars: chars})
			done <- err
		})
		return done
	}
	await := func(done <-chan error, want error) {
		t.Helper()
		select {
		case err := <-done:
			if !errors.Is(err, want) {
				t.Fatalf("WriteStdin returned %v, want %v", err, want)
			}
		case <-ctx.Done():
			t.Fatal("WriteStdin did not return before the test deadline")
		}
	}

	pendingCtx, cancelPending := context.WithCancel(ctx)
	defer cancelPending()
	const size = 2 << 20
	pending := write(pendingCtx, strings.Repeat("x", size))
	var first [1]byte
	if _, err := r.Read(first[:]); err != nil || first[0] != 'x' {
		t.Fatalf("waiting for pending write: first byte %q, err %v", first, err)
	}

	queuedCtx, cancelQueued := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelQueued()
	await(write(queuedCtx, "queued\n"), context.DeadlineExceeded)
	select {
	case err := <-pending:
		t.Fatalf("queued cancellation interrupted the pending write: %v", err)
	default:
	}
	cancelPending()
	await(pending, context.Canceled)

	const marker = "next\n"
	next := write(ctx, marker)
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil || strings.TrimLeft(line, "x") != marker || len(line) >= size-1+len(marker) {
		t.Fatalf("expected a partial write followed by %q, read %d bytes, err %v", marker, len(line), err)
	}
	await(next, nil)
}

func TestCtrlCKillsBackgroundGrandchildInProcessGroup(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	mgr := New(WithDefaultWorkdir(tmp))
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()
	pidFile := filepath.Join(tmp, "grandchild.pid")
	startRes, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         fmt.Sprintf(`sh -c 'sleep 30 & echo $! > %q; wait'`, pidFile),
		Shell:       "sh",
		YieldTimeMS: 300,
	})
	if err != nil {
		t.Fatalf("ExecCommand failed: %v", err)
	}
	if startRes.Exited || startRes.SessionID <= 0 {
		t.Fatalf("expected live session_id, got %+v", startRes)
	}

	var grandchildPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, readErr := os.ReadFile(pidFile)
		if readErr == nil && strings.TrimSpace(string(raw)) != "" {
			pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if convErr == nil && pid > 1 {
				grandchildPID = pid
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if grandchildPID <= 1 {
		t.Fatalf("grandchild.pid was not written within timeout")
	}

	intRes, err := mgr.WriteStdin(ctx, WriteStdinRequest{
		SessionID:   startRes.SessionID,
		Chars:       "\u0003",
		YieldTimeMS: 3000,
	})
	if err != nil {
		t.Fatalf("WriteStdin Ctrl-C failed: %v", err)
	}
	if !intRes.Exited {
		t.Fatalf("expected session to exit after Ctrl-C, got %+v", intRes)
	}

	killDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(killDeadline) {
		if errors.Is(syscall.Kill(grandchildPID, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("background grandchild pid %d survived Ctrl-C process-group interrupt", grandchildPID)
}
