package config_test

import (
	"testing"

	"gosuda.org/webjjonku/internal/config"
)

func TestNormalizeBasePathTrimsOnlyTrailingSlashes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ raw, want string }{
		{"", ""},
		{"/", ""},
		{"//", ""},
		{"///", ""},
		{" \t////\r\n", ""},
		{" proxy/v1/// ", "/proxy/v1"},
	} {
		if got, err := config.NormalizeBasePath(tc.raw); err != nil || got != tc.want {
			t.Errorf("NormalizeBasePath(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
		cfg := config.Default()
		cfg.BasePath = tc.raw
		if err := cfg.Validate(); err != nil || cfg.BasePath != tc.want {
			t.Errorf("Validate(%q): BasePath = %q, err = %v, want %q and no error", tc.raw, cfg.BasePath, err, tc.want)
		}
	}

	for _, raw := range []string{
		"//proxy", "/proxy//v1", "/proxy/./v1", "/proxy/../v1",
		"/proxy?v=1", "/proxy#frag", `/proxy\v1`, "/ /",
	} {
		if got, err := config.NormalizeBasePath(raw); err == nil {
			t.Errorf("NormalizeBasePath(%q) accepted malformed path as %q", raw, got)
		}
		cfg := config.Default()
		cfg.BasePath = raw
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate accepted malformed base path %q", raw)
		}
	}
}

func TestProfilePathPrefixTreatsSlashRunsAsRoot(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{"/", "//", "///", " \t////\n"} {
		if got := config.ProfilePathPrefix(raw, "default"); got != "" {
			t.Errorf("default profile at %q has prefix %q, want empty prefix", raw, got)
		}
		if got := config.ProfilePathPrefix(raw, "work"); got != "/work" {
			t.Errorf("work profile at %q has prefix %q, want /work", raw, got)
		}
	}
	if got := config.ProfilePathPrefix("proxy/v1///", "work"); got != "/proxy/v1/work" {
		t.Errorf("work profile under proxy/v1 has prefix %q, want /proxy/v1/work", got)
	}
}
