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
	"testing"
	"testing/synctest"
	"time"
)

func configurationPeer(t *testing.T) (*client, net.Conn) {
	t.Helper()
	local, peer := net.Pipe()
	c := &client{exitCh: make(chan struct{})}
	c.conn = newRPCConn(local, local, nil, c.handleServerRequest)
	t.Cleanup(func() {
		_ = peer.Close()
		_ = c.conn.Close()
	})
	if err := peer.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return c, peer
}

func holdConfigurationReply(t *testing.T, peer net.Conn) *bufio.Reader {
	t.Helper()
	request := []byte(`{"jsonrpc":"2.0","id":"cfg","method":"workspace/configuration","params":{"items":[{},{}]}}`)
	if err := writeFrame(peer, request); err != nil {
		t.Fatal(err)
	}
	first := make([]byte, 1)
	if _, err := io.ReadFull(peer, first); err != nil {
		t.Fatalf("configuration reply never started: %v", err)
	}
	return bufio.NewReader(io.MultiReader(bytes.NewReader(first), peer))
}

func TestStalledConfigurationReplyAllowsIncomingResults(t *testing.T) {
	t.Parallel()
	c, peer := configurationPeer(t)
	var answer string
	pending := make(chan error, 1)
	go func() { pending <- c.conn.Call(t.Context(), "workspace/symbol", nil, &answer) }()
	request, err := readFrame(bufio.NewReader(peer))
	if err != nil {
		t.Fatal(err)
	}
	var query rpcMessage
	if err := json.Unmarshal(request, &query); err != nil || query.Method != "workspace/symbol" {
		t.Fatalf("unexpected query: %s, %v", request, err)
	}
	reply := holdConfigurationReply(t, peer)
	if err := writeFrame(peer, fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,"result":"found"}`, query.ID)); err != nil {
		t.Fatal(err)
	}
	if err := rpcOutcome(t, pending, time.Second); err != nil || answer != "found" {
		t.Fatalf("query blocked behind outgoing configuration: %q, %v", answer, err)
	}
	frame, err := readFrame(reply)
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		ID     string    `json:"id"`
		Result []*string `json:"result"`
	}
	if err := json.Unmarshal(frame, &response); err != nil || response.ID != "cfg" || len(response.Result) != 2 || response.Result[0] != nil || response.Result[1] != nil {
		t.Fatalf("lost configuration reply: %s, %v", frame, err)
	}
}

func TestStalledConfigurationReplyCannotDelayQueriesOrClose(t *testing.T) {
	t.Parallel()
	c, peer := configurationPeer(t)
	holdConfigurationReply(t, peer)
	pool := NewPool(WithRequestTimeout(100 * time.Millisecond))
	pending := make(chan error, 1)
	go func() {
		_, err := pool.query(t.Context(), c, "workspace/symbol", nil)
		pending <- err
	}()
	if err := rpcOutcome(t, pending, time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("query waiting for a stalled reply: %v", err)
	}
	go func() { pending <- c.Close() }()
	if err := rpcOutcome(t, pending, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("configuration stream survived shutdown: %v", err)
	}
}

func TestClientCloseSendsExitWhenShutdownResponseStalls(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, peer := configurationPeer(t)
		closed := make(chan error, 1)
		go func() { closed <- c.Close() }()
		reader := bufio.NewReader(peer)
		for _, want := range []string{"shutdown", "exit"} {
			frame, err := readFrame(reader)
			if err != nil {
				t.Fatalf("reading %s frame: %v", want, err)
			}
			var msg rpcMessage
			if err := json.Unmarshal(frame, &msg); err != nil || msg.Method != want {
				t.Fatalf("unexpected frame, want %s: %s, %v", want, frame, err)
			}
		}
		if err := rpcOutcome(t, closed, time.Second); err != nil {
			t.Fatal(err)
		}
	})
}
