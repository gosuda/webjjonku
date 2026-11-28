package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
)

func execCLI(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := NewRootCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return stdout.String(), stderr.String(), err
}

func TestRootHelpAndRemovedCommands(t *testing.T) {
	out, _, err := execCLI(t, "--help")
	if err != nil {
		t.Fatalf("--help failed: %v", err)
	}
	for _, want := range []string{"up", "serve", "status", "down", "rotate-link", "revoke", "config", "doctor", "relay"} {
		if !strings.Contains(out, want) {
			t.Errorf("help missing v2 command %q:\n%s", want, out)
		}
	}
	for _, removed := range []string{"gui", "stdio", "connect", "service", "credentials"} {
		if _, _, err := execCLI(t, removed); err == nil {
			t.Errorf("removed v1 command %q unexpectedly succeeded", removed)
		}
	}
}

func TestDoctorHealthyAndDegraded(t *testing.T) {
	tmpDir := t.TempDir()
	out, _, err := execCLI(t, "doctor", "--json", "--config-dir", tmpDir)
	if err != nil {
		t.Fatalf("doctor --json failed: %v", err)
	}
	var report map[string]any
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("invalid doctor JSON: %v\n%s", err, out)
	}
	if report["status"] != "healthy" {
		t.Fatalf("expected healthy status, got %v", report["status"])
	}

	// Corrupt config.json must flip doctor status to degraded (never hardcoded healthy).
	if err := os.WriteFile(filepath.Join(tmpDir, config.ConfigFileName), []byte("{invalid json"), 0o600); err != nil {
		t.Fatalf("write corrupt config: %v", err)
	}
	outBad, _, err := execCLI(t, "doctor", "--json", "--config-dir", tmpDir)
	if err != nil {
		t.Fatalf("doctor --json (corrupt) failed: %v", err)
	}
	var badReport map[string]any
	if err := json.Unmarshal([]byte(outBad), &badReport); err != nil {
		t.Fatalf("invalid doctor JSON (corrupt): %v", err)
	}
	if badReport["status"] != "degraded" || badReport["config_valid"] != false {
		t.Fatalf("expected degraded status on invalid config, got %+v", badReport)
	}
}

func TestConfigAndAuthOfflineCommands(t *testing.T) {
	tmpDir := t.TempDir()

	run := func(args ...string) string {
		t.Helper()
		full := append([]string{"--config-dir", tmpDir, "--profile", "work"}, args...)
		out, _, err := execCLI(t, full...)
		if err != nil {
			t.Fatalf("command %v failed: %v", args, err)
		}
		return out
	}

	run("config", "set-base-path", "/jjonku")
	run("config", "set-public-url", "https://example.com/jjonku/work")
	run("config", "allowed-emails", "alice@company.com,*@corp.example")
	run("config", "read-only", "true")
	run("config", "shell", "false")
	run("config", "trust-proxy", "true")
	run("config", "snap-mode", "file_only")
	run("config", "relay", "https://relay.example.com", "secret-relay-tok")

	rawCfg := run("config", "show")
	var cfg config.Config
	if err := json.Unmarshal([]byte(rawCfg), &cfg); err != nil {
		t.Fatalf("parse config show: %v\n%s", err, rawCfg)
	}
	if cfg.BasePath != "/jjonku" || cfg.AllowWrite || cfg.AllowShell || !cfg.TrustProxy || cfg.SnapCompact.Mode != config.SnapModeFileOnly {
		t.Fatalf("unexpected config state: %+v", cfg)
	}
	if len(cfg.Git.AllowedGitEmails) != 2 || cfg.Git.AllowedGitEmails[0] != "alice@company.com" {
		t.Fatalf("unexpected allowedGitEmails: %+v", cfg.Git.AllowedGitEmails)
	}
	if cfg.Relay.URL != "https://relay.example.com" || cfg.Relay.Token != "secret-relay-tok" {
		t.Fatalf("unexpected relay config: %+v", cfg.Relay)
	}

	// Offline status and rotate-link work cleanly.
	statusOut := run("status", "--json")
	if !strings.Contains(statusOut, `"running": false`) || !strings.Contains(statusOut, "/m/wjm_") {
		t.Fatalf("unexpected offline status output:\n%s", statusOut)
	}
	rotOut := run("rotate-link", "--json")
	if !strings.Contains(rotOut, `"ok": true`) {
		t.Fatalf("unexpected rotate-link output:\n%s", rotOut)
	}

	// Pinning static key blocks rotate-link cleanly.
	staticKey := "my-pinned-static-key-at-least-24-bytes"
	run("config", "set-key", staticKey)
	if _, _, err := execCLI(t, "--config-dir", tmpDir, "--profile", "work", "rotate-link"); err == nil {
		t.Fatalf("expected rotate-link to fail while staticKey is pinned")
	}

	// Revoke works offline.
	revOut := run("revoke", "--json")
	var revResp struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal([]byte(revOut), &revResp); err != nil || !revResp.OK {
		t.Fatalf("unexpected revoke output:\n%s", revOut)
	}
}

func TestLiveHubStatusRotateConfigAndDown(t *testing.T) {
	base := t.TempDir()
	cfgDir, err := hub.ResolveConfigDir(base, "personal")
	if err != nil {
		t.Fatalf("ResolveConfigDir: %v", err)
	}
	cfg := config.Default()
	cfg.Port = 0
	cfg.KeepAwake = false

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h, err := hub.Start(ctx, hub.Options{
		ConfigDir: cfgDir,
		Profile:   "personal",
		Config:    cfg,
		KeepHub:   true,
	})
	if err != nil {
		t.Fatalf("hub.Start: %v", err)
	}
	defer func() { _ = h.Close() }()

	done := make(chan error, 1)
	go func() { done <- h.Wait() }()

	// Live status via CLI.
	out, _, err := execCLI(t, "--config-dir", base, "--profile", "personal", "status", "--json")
	if err != nil {
		t.Fatalf("status --json failed: %v", err)
	}
	if !strings.Contains(out, `"running": true`) || !strings.Contains(out, "/personal/m/") {
		t.Fatalf("unexpected live status output:\n%s", out)
	}

	// Live config patch via CLI.
	patchOut, _, err := execCLI(t, "--config-dir", base, "--profile", "personal", "config", "allowed-emails", "me@personal.dev", "--json")
	if err != nil {
		t.Fatalf("live config allowed-emails failed: %v", err)
	}
	if !strings.Contains(patchOut, `"mode": "live"`) || !strings.Contains(patchOut, "me@personal.dev") {
		t.Fatalf("unexpected live config patch output:\n%s", patchOut)
	}

	// Live down via CLI shuts down Hub cleanly.
	downOut, _, err := execCLI(t, "--config-dir", base, "--profile", "personal", "down", "--json")
	if err != nil {
		t.Fatalf("down --json failed: %v", err)
	}
	var downResp struct {
		OK      bool `json:"ok"`
		Stopped bool `json:"stopped"`
	}
	if err := json.Unmarshal([]byte(downOut), &downResp); err != nil || !downResp.OK || !downResp.Stopped {
		t.Fatalf("unexpected down output:\n%s", downOut)
	}
	select {
	case waitErr := <-done:
		if waitErr != nil {
			t.Fatalf("hub.Wait returned error: %v", waitErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("hub did not exit after `webjjonku down`")
	}
}
