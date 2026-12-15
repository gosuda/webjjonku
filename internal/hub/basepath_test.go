package hub_test

import (
	"testing"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
)

func TestRootBasePathInheritsRelayPrefix(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ base, profile, want string }{
		{"", "work", "/gateway/work"},
		{"/", "default", "/gateway"},
		{"///", "work", "/gateway/work"},
	} {
		t.Run(tc.base+tc.profile, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Port = 0
			cfg.KeepAwake = false
			cfg.BasePath = tc.base
			cfg.Relay.URL = "https://relay.example.invalid/gateway"
			h, err := hub.Start(t.Context(), hub.Options{ConfigDir: t.TempDir(), Profile: tc.profile, Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			st := h.Status()
			if st.BasePath != tc.want || st.PublicBaseURL != "https://relay.example.invalid"+tc.want {
				t.Errorf("mounted %q, advertised %q, want prefix %q", st.BasePath, st.PublicBaseURL, tc.want)
			}
			if st.Port == 0 || cfg.Port != 0 || cfg.BasePath != tc.base {
				t.Errorf("bound port %d, caller port %d, caller base path %q", st.Port, cfg.Port, cfg.BasePath)
			}
		})
	}
}

func TestSlashOnlyPublicURLAdvertisesTheMountedRoute(t *testing.T) {
	t.Parallel()
	const origin = "https://example.invalid"
	for _, tc := range []struct{ suffix, want string }{
		{"", "/gateway/work"},
		{"/", "/gateway/work"},
		{"///", "/gateway/work"},
		{"/external/", "/external"},
	} {
		t.Run(tc.suffix, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Port = 0
			cfg.KeepAwake = false
			cfg.BasePath = "/gateway"
			cfg.PublicURL = origin + tc.suffix
			h, err := hub.Start(t.Context(), hub.Options{ConfigDir: t.TempDir(), Profile: "work", Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			st := h.Status()
			if st.BasePath != "/gateway/work" || st.PublicBaseURL != origin+tc.want {
				t.Errorf("for input %q: mounted %q, advertised %q, want base path %q and advertised %q", origin+tc.suffix, st.BasePath, st.PublicBaseURL, "/gateway/work", origin+tc.want)
			}
		})
	}
}
