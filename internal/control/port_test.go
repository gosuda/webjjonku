package control

import (
	"net"
	"testing"
	"time"
)

// heldPort returns a port that the test holds.
func heldPort(t *testing.T) (int, net.Listener) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().(*net.TCPAddr).Port, ln
}

// Another program that starts the same profile tests the port too, and more than once. Here
// it holds the port now and again 50 ms later.
func TestAPortThatIsBusyForAMomentIsFree(t *testing.T) {
	t.Parallel()
	port, ln := heldPort(t)
	answer := make(chan bool)
	go func() { answer <- portFree(port) }()
	time.Sleep(20 * time.Millisecond)
	addr := ln.Addr().String()
	_ = ln.Close()
	time.Sleep(20 * time.Millisecond)
	if again, err := net.Listen("tcp", addr); err == nil {
		time.Sleep(30 * time.Millisecond)
		_ = again.Close()
	}
	if !<-answer {
		t.Fatalf("port %d is free, but the test says that it is busy", port)
	}
}

func TestAPortInUseIsNotFree(t *testing.T) {
	t.Parallel()
	if port, _ := heldPort(t); portFree(port) {
		t.Fatalf("port %d is in use, but the test says that it is free", port)
	}
}
