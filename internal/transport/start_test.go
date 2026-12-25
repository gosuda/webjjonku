package transport_test

import (
	"context"
	"net"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/auth"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/transport"
)

// newServerOnHeldPort returns a server whose port another listener holds.
func newServerOnHeldPort(t *testing.T) (*transport.Server, net.Listener) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	engine, err := auth.NewEngine(auth.Options{ConfigDir: t.TempDir(), AuthConfig: config.Default().Auth})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	srv, err := transport.NewServer(transport.Config{Addr: ln.Addr().String(), Auth: engine})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.WithoutCancel(t.Context())) })
	return srv, ln
}

// The control panel opens a port for a moment to learn if it is free. The Hub that another
// program starts at that moment must not stop.
func TestStartWaitsForATestOfThePort(t *testing.T) {
	t.Parallel()
	srv, ln := newServerOnHeldPort(t)
	time.AfterFunc(20*time.Millisecond, func() { _ = ln.Close() })
	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestStartNamesAPortInUse(t *testing.T) {
	t.Parallel()
	srv, ln := newServerOnHeldPort(t)
	begin := time.Now()
	if err := srv.Start(t.Context()); err == nil {
		t.Fatalf("the server started on %s, which is in use", ln.Addr())
	}
	if took := time.Since(begin); took > 2*time.Second {
		t.Fatalf("the answer came after %s", took)
	}
}
