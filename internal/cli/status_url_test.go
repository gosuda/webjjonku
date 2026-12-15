package cli

import (
	"encoding/json/v2"
	"fmt"
	"testing"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
)

func TestOfflineStatusPreservesTheMountedMCPPath(t *testing.T) {
	t.Parallel()
	const origin = "https://public.example.invalid"
	for _, tc := range []struct{ profile, base, suffix, want string }{
		{"work", "/gateway", "", "/gateway/work/mcp"},
		{"work", "/gateway", "/", "/gateway/work/mcp"},
		{"work", "/gateway", "///", "/gateway/work/mcp"},
		{"work", "/gateway/work", "//", "/gateway/work/mcp"},
		{"default", "/gateway", "/", "/gateway/mcp"},
		{"default", "///", "///", "/mcp"},
		{"work", "/gateway", "/external/", "/external/mcp"},
	} {
		t.Run(tc.profile+tc.base+"/public"+tc.suffix, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			dir, err := config.ProfileDir(base, tc.profile)
			if err != nil {
				t.Fatal(err)
			}
			cfg := config.Default()
			cfg.BasePath, cfg.PublicURL, cfg.KeepAwake = tc.base, origin+tc.suffix, false
			if err := config.SaveAtomic(dir, cfg); err != nil {
				t.Fatal(err)
			}
			out, _, err := execCLI(t, "--config-dir", base, "--profile", tc.profile, "status", "--json")
			if err != nil {
				t.Fatal(err)
			}
			var offline struct {
				Running bool   `json:"running"`
				MCPURL  string `json:"mcpUrl"`
			}
			if err := json.Unmarshal([]byte(out), &offline); err != nil {
				t.Fatal(err)
			}
			cfg.Port = 0
			live, err := hub.Start(t.Context(), hub.Options{ConfigDir: dir, Config: cfg, Profile: tc.profile})
			if err != nil {
				t.Fatal(err)
			}
			defer live.Close()
			want := origin + tc.want
			if got := live.Status().MCPURL; offline.Running || offline.MCPURL != want || got != want {
				t.Errorf("offline running=%t URL=%q, live URL=%q, want %q", offline.Running, offline.MCPURL, got, want)
			}
		})
	}
}

func TestDisabledRelayCannotSupplyTheMCPAddress(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{"off", "none"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			dir, err := config.ProfileDir(base, "work")
			if err != nil {
				t.Fatal(err)
			}
			cfg := config.Default()
			cfg.Tunnel.Provider = provider
			cfg.Relay.URL = "https://relay.example.invalid/old"
			cfg.BasePath = "/current"
			cfg.KeepAwake = false
			if err := config.SaveAtomic(dir, cfg); err != nil {
				t.Fatal(err)
			}
			out, _, err := execCLI(t, "--config-dir", base, "--profile", "work", "status", "--json")
			if err != nil {
				t.Fatal(err)
			}
			var saved struct {
				MCPURL string `json:"mcpUrl"`
			}
			if err := json.Unmarshal([]byte(out), &saved); err != nil {
				t.Fatal(err)
			}
			if saved.MCPURL != fmt.Sprintf("http://127.0.0.1:%d/current/work/mcp", cfg.Port) {
				t.Errorf("provider %q MCPURL %q, want %q", provider, saved.MCPURL, fmt.Sprintf("http://127.0.0.1:%d/current/work/mcp", cfg.Port))
			}
			cfg.Port = 0
			live, err := hub.Start(t.Context(), hub.Options{ConfigDir: dir, Config: cfg, Profile: "work"})
			if err != nil {
				t.Fatal(err)
			}
			defer live.Close()
			st := live.Status()
			if st.TunnelProvider != "" || st.RelayURL != "" || st.BasePath != "/current/work" || st.MCPURL != fmt.Sprintf("http://127.0.0.1:%d/current/work/mcp", st.Port) {
				t.Errorf("provider %q base %q MCPURL %q relay URL %q", st.TunnelProvider, st.BasePath, st.MCPURL, st.RelayURL)
			}
		})
	}
}
