package config_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/config"
)

func TestDefaultValuesAndCapabilities(t *testing.T) {
	t.Parallel()
	cfg := config.Default()

	if cfg.Port != 3847 {
		t.Fatalf("unexpected default port: %d", cfg.Port)
	}
	checkCoreCaps(t, cfg)
	checkDefaultAuth(t, cfg)
	checkDefaultSnap(t, cfg)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Default().Validate() failed: %v", err)
	}
}

func checkCoreCaps(t *testing.T, cfg *config.Config) {
	t.Helper()
	if !cfg.AllowWrite || !cfg.AllowShell || !cfg.Git.AllowPush || !cfg.ShieldSecrets || !cfg.ForceReadOnlyAnnotations || !cfg.KeepAwake || !cfg.WatchdogReminder {
		t.Fatalf("expected all core capabilities enabled by default: %+v", cfg)
	}
	if cfg.TrustProxy {
		t.Fatalf("expected trustProxy=false by default")
	}
}

func checkDefaultAuth(t *testing.T, cfg *config.Config) {
	t.Helper()
	if !cfg.Auth.MagicLinkEnabled || !cfg.Auth.BearerEnabled || !cfg.Auth.OAuthEnabled {
		t.Fatalf("expected all 3 auth modes enabled by default: %+v", cfg.Auth)
	}
}

func checkDefaultSnap(t *testing.T, cfg *config.Config) {
	t.Helper()
	if !cfg.SnapCompact.Enabled || cfg.SnapCompact.Mode != config.SnapModeMCPImage ||
		cfg.SnapCompact.FrameSize != 2048 || cfg.SnapCompact.MinTokens != 3000 || cfg.SnapCompact.MinSavingsPct != 10 {
		t.Fatalf("unexpected default SnapCompact config: %+v", cfg.SnapCompact)
	}
}

func TestLoadMissingAndExplicitFalseBooleans(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	loaded := loadConfigOrFail(t, dir, "Load missing file failed")
	if !loaded.AllowWrite || !loaded.Auth.MagicLinkEnabled {
		t.Fatalf("expected defaults when file missing")
	}

	raw := `{
		"allowWrite": false,
		"allowShell": false,
		"git": {"allowPush": false, "allowedGitEmails": ["alice@corp.com"]},
		"shieldSecrets": false,
		"forceReadOnlyAnnotations": false,
		"watchdogReminder": false,
		"auth": {"magicLinkEnabled": true, "bearerEnabled": false, "oauthEnabled": false},
		"snapCompact": {"enabled": false}
	}`
	writeConfigOrFail(t, dir, raw)

	cfg := loadConfigOrFail(t, dir, "Load explicit false failed")
	checkExplicitFalse(t, cfg)
	checkExplicitAuth(t, cfg)
	checkRetainedDefaults(t, cfg)
	// Legacy config.json omitting watchdogReminder and forceReadOnlyAnnotations must retain default true.
	legacyRaw := `{"allowWrite": true}`
	writeConfigOrFail(t, dir, legacyRaw)
	legacyCfg := loadConfigOrFail(t, dir, "Load legacy config failed")
	if !legacyCfg.WatchdogReminder || !legacyCfg.ForceReadOnlyAnnotations {
		t.Fatalf("expected legacy config without watchdogReminder/forceReadOnlyAnnotations to default true")
	}
}

func loadConfigOrFail(t *testing.T, dir string, msg string) *config.Config {
	t.Helper()
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("%s: %v", msg, err)
	}
	return cfg
}

func writeConfigOrFail(t *testing.T, dir string, raw string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, config.ConfigFileName), []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func checkExplicitFalse(t *testing.T, cfg *config.Config) {
	t.Helper()
	if cfg.AllowWrite || cfg.AllowShell || cfg.Git.AllowPush || cfg.ShieldSecrets || cfg.ForceReadOnlyAnnotations || cfg.WatchdogReminder || cfg.SnapCompact.Enabled {
		t.Fatalf("explicit false booleans were overwritten: %+v", cfg)
	}
}

func checkExplicitAuth(t *testing.T, cfg *config.Config) {
	t.Helper()
	if cfg.Auth.BearerEnabled || cfg.Auth.OAuthEnabled || !cfg.Auth.MagicLinkEnabled {
		t.Fatalf("unexpected auth toggles: %+v", cfg.Auth)
	}
}

func checkRetainedDefaults(t *testing.T, cfg *config.Config) {
	t.Helper()
	if cfg.Port != 3847 || cfg.SnapCompact.FrameSize != 2048 {
		t.Fatalf("omitted fields did not retain defaults: %+v", cfg)
	}
}

func TestSaveAtomicRoundTripAndPermissions(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "nested-config")

	want := config.Default()
	want.Port = 4100
	want.BasePath = "/jjonku/"
	want.PublicURL = "https://mcp.example.com/jjonku"
	want.TrustProxy = true
	want.Roots = []string{"/tmp/proj-a"}
	want.ActiveRoot = "/tmp/proj-a"
	want.Git.AllowedGitEmails = []string{"dev@company.com", "*@corp.example"}
	want.Auth.StaticKey = "wjm_0123456789abcdef0123456789abcdef"
	want.Relay = config.RelayConfig{URL: "wss://relay.example.com/jjonku", Token: "relay-secret-token"}
	want.SnapCompact.Mode = config.SnapModeFileOnly

	if err := config.SaveAtomic(dir, want); err != nil {
		t.Fatalf("SaveAtomic failed: %v", err)
	}

	path := filepath.Join(dir, config.ConfigFileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat config.json: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", info.Mode().Perm())
	}

	got, err := config.Load(dir)
	if err != nil {
		t.Fatalf("Load after SaveAtomic failed: %v", err)
	}
	if got.BasePath != "/jjonku" {
		t.Fatalf("expected normalized BasePath /jjonku, got %q", got.BasePath)
	}
	want.BasePath = "/jjonku"
	wantBytes, _ := json.Marshal(want)
	gotBytes, _ := json.Marshal(got)
	if string(wantBytes) != string(gotBytes) {
		t.Fatalf("round-trip mismatch:\nwant: %s\ngot:  %s", wantBytes, gotBytes)
	}
}

func TestProfileValidationBasePathAndAllowedGitEmails(t *testing.T) {
	t.Parallel()

	for _, okName := range []string{"", "default", "work", "personal_1", "corp-prod"} {
		if err := config.ValidateProfile(okName); err != nil {
			t.Errorf("ValidateProfile(%q) failed: %v", okName, err)
		}
	}
	for _, bad := range []string{"../evil", "-bad", "a/b", "space name", strings.Repeat("a", 65)} {
		if err := config.ValidateProfile(bad); err == nil {
			t.Errorf("ValidateProfile(%q) succeeded, want error", bad)
		}
	}

	if got := config.ProfilePathPrefix("/jjonku", "default"); got != "/jjonku" {
		t.Fatalf("ProfilePathPrefix default = %q, want /jjonku", got)
	}
	if got := config.ProfilePathPrefix("/jjonku", "work"); got != "/jjonku/work" {
		t.Fatalf("ProfilePathPrefix work = %q, want /jjonku/work", got)
	}
	if got := config.ProfilePathPrefix("/jjonku/work", "work"); got != "/jjonku/work" {
		t.Fatalf("ProfilePathPrefix already-suffixed = %q, want /jjonku/work", got)
	}
	if got := config.ProfilePathPrefix("", "personal"); got != "/personal" {
		t.Fatalf("ProfilePathPrefix empty base = %q, want /personal", got)
	}

	allowed := []string{"Alice@Company.com", "12345+alice@users.noreply.github.com", "*@subsidiary.io"}
	if !config.MatchAllowedGitEmail("alice@company.com", allowed) {
		t.Error("expected exact case-insensitive match")
	}
	if !config.MatchAllowedGitEmail("12345+alice@users.noreply.github.com", allowed) {
		t.Error("expected GitHub noreply exact match")
	}
	if !config.MatchAllowedGitEmail("dev@subsidiary.io", allowed) {
		t.Error("expected wildcard domain match")
	}
	if config.MatchAllowedGitEmail("personal@gmail.com", allowed) {
		t.Error("personal gmail should be rejected by work allowlist")
	}
	if config.MatchAllowedGitEmail("@subsidiary.io", allowed) {
		t.Error("empty local part should not match wildcard")
	}
	if !config.MatchAllowedGitEmail("anyone@anywhere.org", nil) {
		t.Error("empty allowlist should permit any email")
	}
}

func TestValidateRejectsInvalidConfigs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"port zero", func(c *config.Config) { c.Port = 0 }},
		{"port overflow", func(c *config.Config) { c.Port = 70000 }},
		{"bad basePath traversal", func(c *config.Config) { c.BasePath = "/a/../b" }},
		{"bad basePath query", func(c *config.Config) { c.BasePath = "/a?x=1" }},
		{"bad publicUrl scheme", func(c *config.Config) { c.PublicURL = "ftp://example.com" }},
		{"bad publicUrl query", func(c *config.Config) { c.PublicURL = "https://example.com?a=1" }},
		{"all auth modes disabled", func(c *config.Config) {
			c.Auth.MagicLinkEnabled = false
			c.Auth.BearerEnabled = false
			c.Auth.OAuthEnabled = false
		}},
		{"short static key", func(c *config.Config) { c.Auth.StaticKey = "too-short" }},
		{"static key slash", func(c *config.Config) { c.Auth.StaticKey = "0123456789/abcdef0123456789" }},
		{"bad relay scheme", func(c *config.Config) { c.Relay.URL = "ftp://relay.example.com" }},
		{"bad allowed git email", func(c *config.Config) { c.Git.AllowedGitEmails = []string{"not-an-email"} }},
		{"bad snap mode", func(c *config.Config) { c.SnapCompact.Mode = "studio_only" }},
		{"snap frame too small", func(c *config.Config) { c.SnapCompact.FrameSize = 256 }},
		{"keyless without a named server", func(c *config.Config) {
			_ = json.Unmarshal([]byte(`{"tunnel":{"provider":"portal","portal":{"keyless":true}}}`), c)
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			tc.mutate(cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}
