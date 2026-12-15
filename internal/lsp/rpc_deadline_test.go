package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func rpcPipe(t *testing.T) (*rpcConn, net.Conn) {
	t.Helper()
	local, peer := net.Pipe()
	conn := newRPCConn(local, local, nil, nil)
	t.Cleanup(func() {
		_ = peer.Close()
		_ = conn.Close()
	})
	if err := peer.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn, peer
}

func rpcOutcome(t *testing.T, result <-chan error, limit time.Duration) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(limit):
		t.Fatalf("RPC still blocked after %v", limit)
		return nil
	}
}

func TestRPCWriteDeadlineReleasesPendingCalls(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		conn, peer := rpcPipe(t)
		pending := make(chan error, 1)
		go func() { pending <- conn.Call(t.Context(), "pending", nil, nil) }()
		if _, err := readFrame(bufio.NewReader(peer)); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		blocked := make(chan error, 1)
		go func() { blocked <- conn.Call(ctx, "blocked", nil, nil) }()
		if err := rpcOutcome(t, blocked, 2*time.Second); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blocked write: got %v, want deadline exceeded", err)
		}
		if err := rpcOutcome(t, pending, time.Second); err == nil {
			t.Fatal("pending call succeeded without a response")
		}
	})
}

func TestRPCNotificationTimeoutClosesStream(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		conn, peer := rpcPipe(t)
		result := make(chan error, 1)
		go func() { result <- conn.Notify("textDocument/didOpen", nil) }()
		if err := rpcOutcome(t, result, defaultRequestTimeout+time.Second); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blocked notification: got %v, want deadline exceeded", err)
		}
		if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil && !errors.Is(err, io.ErrClosedPipe) {
			t.Fatal(err)
		}
		if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("server read after notification timeout: got %v, want EOF", err)
		}
	})
}

func TestPoolDocumentSyncHonorsCallerDeadline(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		conn, peer := rpcPipe(t)
		spec := ServerSpec{Name: "busy", Extensions: []string{".mock"}, DefaultLangID: "mock"}
		pool := NewPool(WithServerSpecs(spec))
		pool.clients[serverKey{name: spec.Name, root: root}] = &client{
			conn: conn, spec: spec, rootDir: root,
			docs: make(map[string]*openDoc), diags: make(map[string]*diagState),
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := pool.PostEditDiagnostics(ctx, root, filepath.Join(root, "file.mock"), "text")
			result <- err
		}()
		if _, err := peer.Read(make([]byte, 1)); err != nil {
			t.Fatalf("didOpen never started: %v", err)
		}
		if err := rpcOutcome(t, result, 2*time.Second); err != nil {
			t.Fatalf("post-edit diagnostics did not degrade cleanly: %v", err)
		}
		if pool.ActiveServers()[0].Running {
			t.Fatal("server still marked running after interrupted didOpen")
		}
	})
}

func partialRPC(t *testing.T, conn *rpcConn, peer net.Conn, out *string) (<-chan error, *bufio.Reader) {
	t.Helper()
	result := make(chan error, 1)
	go func() { result <- conn.Call(t.Context(), "active", nil, out) }()
	prefix := make([]byte, 1)
	if _, err := io.ReadFull(peer, prefix); err != nil {
		t.Fatal(err)
	}
	return result, bufio.NewReader(io.MultiReader(bytes.NewReader(prefix), peer))
}

func TestRPCQueuedCallDeadlinePreservesActiveFrame(t *testing.T) {
	t.Parallel()
	conn, peer := rpcPipe(t)
	var got string
	active, reader := partialRPC(t, conn, peer, &got)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	queued := make(chan error, 1)
	go func() { queued <- conn.Call(ctx, "queued", nil, nil) }()
	if err := rpcOutcome(t, queued, time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued call: got %v, want deadline exceeded", err)
	}

	frame, err := readFrame(reader)
	if err != nil {
		t.Fatal(err)
	}
	var msg rpcMessage
	if err := json.Unmarshal(frame, &msg); err != nil || msg.Method != "active" {
		t.Fatalf("active request corrupted: %s (%v)", frame, err)
	}
	reply := fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,"result":"accepted"}`, msg.ID)
	if err := writeFrame(peer, reply); err != nil {
		t.Fatal(err)
	}
	if err := rpcOutcome(t, active, time.Second); err != nil || got != "accepted" {
		t.Fatalf("active call: got (%q, %v), want accepted", got, err)
	}
}

func TestClientCloseInterruptsBlockedCall(t *testing.T) {
	t.Parallel()
	conn, peer := rpcPipe(t)
	c := &client{conn: conn, exitCh: make(chan struct{})}
	active, _ := partialRPC(t, conn, peer, nil)
	closed := make(chan error, 2)
	for range 2 {
		go func() { closed <- c.Close() }()
	}
	for range 2 {
		if err := rpcOutcome(t, closed, 2*time.Second); err != nil {
			t.Fatalf("close: %v", err)
		}
	}
	if err := rpcOutcome(t, active, time.Second); err == nil {
		t.Fatal("interrupted call succeeded without a response")
	}
}
