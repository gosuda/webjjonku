package tunnel

import (
	"encoding/json"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/config"
)

func TestParseAndApplySpec(t *testing.T) {
	cfg := config.Default()
	if err := ApplySpec(cfg, "portal=https://s-h.day"); err != nil {
		t.Fatalf("ApplySpec portal: %v", err)
	}
	if cfg.EffectiveTunnelProvider() != config.TunnelProviderPortal {
		t.Fatalf("provider = %q, want portal", cfg.EffectiveTunnelProvider())
	}
	if cfg.Tunnel.Portal.RelayURL != "https://s-h.day" {
		t.Fatalf("relayUrl = %q, want https://s-h.day", cfg.Tunnel.Portal.RelayURL)
	}

	if err := ApplySpec(cfg, "portal"); err != nil {
		t.Fatalf("ApplySpec bare portal: %v", err)
	}
	if cfg.EffectiveTunnelProvider() != config.TunnelProviderPortal {
		t.Fatalf("provider = %q, want portal", cfg.EffectiveTunnelProvider())
	}

	if err := ApplySpec(cfg, "off"); err != nil {
		t.Fatalf("ApplySpec off: %v", err)
	}
	if cfg.EffectiveTunnelProvider() != "" {
		t.Fatalf("provider = %q, want empty", cfg.EffectiveTunnelProvider())
	}

	if err := ApplySpec(cfg, "unknown=foo"); err == nil {
		t.Fatal("expected error for unknown provider")
	}
}

func TestApplyOptPortalPrefix(t *testing.T) {
	cfg := config.Default()
	opts := []string{
		"portal.service=amber-otter",
		"portal.tls-cert=/tmp/cert.pem",
		"portal.tls-key=/tmp/key.pem",
		"portal.monitor=false",
		"portal.monitor-dns=9.9.9.9:53",
		"portal.monitor-baseline=/tmp/base.json",
	}
	for _, opt := range opts {
		if err := ApplyOpt(cfg, opt); err != nil {
			t.Fatalf("ApplyOpt(%q): %v", opt, err)
		}
	}
	if cfg.Tunnel.Portal.ServiceName != "amber-otter" {
		t.Fatalf("service = %q", cfg.Tunnel.Portal.ServiceName)
	}
	if cfg.Tunnel.Portal.Monitor.IsEnabled() {
		t.Fatal("expected monitor disabled")
	}
	if cfg.Tunnel.Portal.Monitor.DNSResolver != "9.9.9.9:53" {
		t.Fatalf("dns = %q", cfg.Tunnel.Portal.Monitor.DNSResolver)
	}
	for text, want := range map[string]bool{"true": true, "no": false} {
		if err := ApplyOpt(cfg, "portal.keyless="+text); err != nil {
			t.Fatalf("ApplyOpt keyless: %v", err)
		}
		if saved, _ := json.Marshal(cfg.Tunnel.Portal); strings.Contains(string(saved), `"keyless":true`) != want {
			t.Fatalf("portal.keyless=%s saves %s", text, saved)
		}
	}
	if err := ApplyOpt(cfg, "portal.keyless=maybe"); err == nil {
		t.Fatal("expected error for a value that is not true or false")
	}
	// Unprefixed option must be rejected.
	if err := ApplyOpt(cfg, "service=foo"); err == nil {
		t.Fatal("expected error for unprefixed option")
	}
}
