package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
)

// An outside connection that cannot even begin was "unknown" to every command.
func TestAnOutsideConnectionThatCannotBeginIsNamed(t *testing.T) {
	base := t.TempDir()
	dir, err := hub.ResolveConfigDir(base, "work")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Port, cfg.KeepAwake = 0, false
	cfg.Relay = config.RelayConfig{URL: "http://127.0.0.1:1/a//b", Token: "relay-shared-secret-token-12345"}
	printsOfAFailedConnection(t, base, dir, cfg, [][2]string{
		{"doctor", "Live tunnel: relay (state: failed, relay connected: false)\n"},
		{"doctor --json", `"tunnel_state": "failed"`},
		{"status --json", `"tunnelState": "failed"`},
	})
}

// Portal needs a folder for its identity. A file in its place stops it before it contacts a server.
func TestPortalThatCannotBeginIsNamed(t *testing.T) {
	base := t.TempDir()
	dir, err := hub.ResolveConfigDir(base, "work")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, "tunnels"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Port, cfg.KeepAwake, cfg.Tunnel.Provider = 0, false, config.TunnelProviderPortal
	printsOfAFailedConnection(t, base, dir, cfg, [][2]string{
		{"doctor", "(state: failed, relay connected: false)\n"},
		{"status", "  - Tunnel:      portal (failed, auto-selecting relay)\n"},
		{"doctor --json", `"recorded_failures": 1,`},
		{"doctor", "Recorded failures: 1 (limit "},
		{"failures", "  relay  "},
	})
}

func printsOfAFailedConnection(t *testing.T, base, dir string, cfg *config.Config, prints [][2]string) {
	t.Helper()
	h, err := hub.Start(t.Context(), hub.Options{ConfigDir: dir, Profile: "work", Config: cfg, KeepHub: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()
	for deadline := time.Now().Add(20 * time.Second); h.Runtime().Failures().Recent(1) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the connection began")
		}
	}

	for _, p := range prints {
		command, want := p[0], p[1]
		out, _, err := execCLI(t, append([]string{"--config-dir", base, "--profile", "work"}, strings.Fields(command)...)...)
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("%s: %v, no %q in\n%s", command, err, want, out)
		}
	}
}
