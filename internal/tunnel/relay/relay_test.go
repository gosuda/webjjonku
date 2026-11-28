package relay

import (
	"net"
	"testing"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/tunnel"
)

func TestRelayProviderConstructionAndOrigin(t *testing.T) {
	noopServe := func(net.Listener) error { return nil }

	if _, err := New(tunnel.Options{}); err == nil {
		t.Fatal("expected error for nil config")
	}

	cfg := config.Default()
	if _, err := New(tunnel.Options{Config: cfg, ServeListener: noopServe}); err == nil {
		t.Fatal("expected error when relay URL/token are missing")
	}

	cfg.Relay.URL = "https://relay.example.com/jjonku"
	cfg.Relay.Token = "secret-relay-token"
	p, err := tunnel.New(config.TunnelProviderRelay, tunnel.Options{
		Profile:       "work",
		Config:        cfg,
		ServeListener: noopServe,
	})
	if err != nil {
		t.Fatalf("tunnel.New(relay): %v", err)
	}
	if p.Name() != config.TunnelProviderRelay {
		t.Fatalf("Name() = %q, want %q", p.Name(), config.TunnelProviderRelay)
	}
	if p.DedicatedOrigin() {
		t.Fatal("relay provider must report DedicatedOrigin() == false")
	}
}
