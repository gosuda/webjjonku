package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/failure"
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
	for _, want := range []string{"up", "serve", "status", "down", "rotate-link", "revoke", "config", "doctor", "relay", "webjjonku up", "webjjonku status", "webjjonku doctor", "Ctrl+C", "private"} {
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

func TestCLIUsageHints(t *testing.T) {
	for _, tc := range []struct {
		args []string
		path string
	}{
		{[]string{"--unknown"}, "webjjonku"},
		{[]string{"up", "one", "two"}, "webjjonku up"},
		{[]string{"status", "--json", "extra"}, "webjjonku status"},
		{[]string{"rotate", "extra"}, "webjjonku rotate-link"},
		{[]string{"config", "shell"}, "webjjonku config shell"},
		{[]string{"config", "get", "--unknown"}, "webjjonku config show"},
		{[]string{"config", "relay", "one", "two", "three"}, "webjjonku config relay"},
		{[]string{"licenses", "one", "two"}, "webjjonku license"},
	} {
		out, stderr, err := execCLI(t, append([]string{"--profile", "bad/name"}, tc.args...)...)
		hint := "Run '" + tc.path + " --help' for usage."
		if err == nil || strings.Count(err.Error(), hint) != 1 || out != "" || stderr != "" {
			t.Errorf("%v: want one returned usage hint %q, got err=%v stdout=%q stderr=%q", tc.args, hint, err, out, stderr)
		}
	}

	missing := filepath.Join(t.TempDir(), "unknown flag")
	out, stderr, err := execCLI(t, "up", missing)
	if err == nil || !strings.Contains(err.Error(), strconv.Quote(missing)) || strings.Contains(err.Error(), "--help") || out != "" || stderr != "" {
		t.Fatalf("runtime error should only report the missing directory: err=%v stdout=%q stderr=%q", err, out, stderr)
	}
}

func TestCLIStartupPortValidation(t *testing.T) {
	for _, name := range []string{"up", "serve", "_hub"} {
		out, _, err := execCLI(t, name, "--help")
		if err != nil || !strings.Contains(out, "saved profile") || !strings.Contains(out, strconv.Itoa(config.DefaultPort)) || strings.Contains(out, "default -1") {
			t.Errorf("%s --help: expected saved and initial port, got %v\n%s", name, err, out)
		}
		for _, port := range []string{"-1", "65536", "invalid"} {
			out, stderr, err := execCLI(t, name, "--profile", "bad/name", "--port", port)
			if err == nil || !strings.Contains(err.Error(), "--port") || !strings.Contains(err.Error(), "webjjonku "+name+" --help") || out != "" || stderr != "" {
				t.Errorf("%s --port %s: expected port error before profile resolution, got err=%v stdout=%q stderr=%q", name, port, err, out, stderr)
			}
		}
	}
}

func TestCLIStartupPortOverrides(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want int
	}{
		{nil, 4567},
		{[]string{"--port", "0"}, 0},
		{[]string{"--port", strconv.Itoa(config.DefaultPort)}, config.DefaultPort},
		{[]string{"--port", "65535"}, 65535},
	} {
		cfg := config.Default()
		cfg.Port = 4567
		var f hubStartFlags
		cmd := &cobra.Command{Use: "up", RunE: func(c *cobra.Command, _ []string) error {
			return applyHubStartOverrides(cfg, c, &f)
		}}
		bindHubStartFlags(cmd, &f)
		cmd.SetArgs(append([]string{"--key=", "--relay-token="}, tc.args...))
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		args, _ := buildSpawnHubArgs(cmd, &f)
		if cfg.Port != tc.want || !slices.Equal(args, tc.args) {
			t.Errorf("%v: got foreground port %d, detached args %v; want port %d and args %v", tc.args, cfg.Port, args, tc.want, tc.args)
		}
	}
}

func TestWorkspaceBannerWarnings(t *testing.T) {
	cfg := config.Default()
	st := hub.Status{Config: cfg, MagicURL: "https://example.invalid/work/m/example/mcp"}
	var out bytes.Buffer
	printServeBanner(&out, "work", "flag", st)
	if !strings.Contains(out.String(), "private") || strings.Count(out.String(), st.MagicURL) != 1 {
		t.Fatalf("expected a privacy notice and one endpoint: %s", out.String())
	}
	for _, tc := range []struct {
		email   string
		allowed []string
		blocked bool
	}{
		{"", nil, false},
		{"", []string{"*@example.org"}, true},
		{"me@other.org", []string{"*@example.org"}, true},
		{"me@example.org", []string{"*@example.org"}, false},
	} {
		cfg.Git.AllowedGitEmails = tc.allowed
		out.Reset()
		printUpBanner(&out, upBanner{
			profile:  "work",
			source:   "flag",
			sess:     &hub.AttachSession{Status: st},
			gitEmail: tc.email,
		})
		text := out.String()
		if strings.Contains(text, "blocked") != tc.blocked || (tc.blocked && !strings.Contains(text, "git config user.email")) {
			t.Errorf("email %q with %v: unexpected commit guidance:\n%s", tc.email, tc.allowed, text)
		}
		if !strings.Contains(text, "private") || !strings.Contains(text, "captured for this workspace") {
			t.Errorf("missing privacy or workspace environment notice:\n%s", text)
		}
	}
}

func TestDoctorHealthyAndDegraded(t *testing.T) {
	t.Setenv(hub.ProfileEnvVar, hub.DefaultProfile)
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
	text, _, err := execCLI(t, "doctor", "--config-dir", tmpDir)
	if err != nil || report["hub_running"] != false || !strings.Contains(text, "healthy") ||
		!strings.Contains(text, "offline") || !strings.Contains(text, "webjjonku up") {
		t.Fatalf("a valid offline profile needs a start command, got %v: %s", err, text)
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

func recordRuntimeFailure(t *testing.T, dir string) failure.Record {
	t.Helper()
	store, err := failure.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	record := store.Record(failure.Input{
		Class:     failure.ClassRuntime,
		Component: "workspace",
		Tool:      "read_file",
		Error:     strings.Repeat("界", 110) + " end of diagnostic",
	})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return record
}

func TestFailuresListOpensTheDisplayedRecord(t *testing.T) {
	dir := t.TempDir()
	record := recordRuntimeFailure(t, dir)
	args := []string{"--config-dir", dir, "--profile", "default", "failures"}
	list, _, err := execCLI(t, args...)
	if err != nil || !utf8.ValidString(list) || !strings.HasPrefix(list, record.ID) {
		t.Fatalf("expected the complete record ID and valid UTF-8, got %v: %s", err, list)
	}
	header, body, _ := strings.Cut(list, "\n")
	if len(header) > 80 || !strings.Contains(header, record.Time.Local().Format(time.RFC3339Nano)) {
		t.Fatalf("the ID and timestamp must fit on the first line: %q", header)
	}
	preview, _, _ := strings.Cut(body, "\n")
	assertFailurePreview(t, preview, record)
	detail, _, err := execCLI(t, append(args, strings.Fields(list)[0])...)
	if err != nil || !strings.Contains(detail, record.ID) || !strings.Contains(detail, "end of diagnostic") {
		t.Fatalf("the listed ID must open the complete record, got %v: %s", err, detail)
	}
}

func assertFailurePreview(t *testing.T, preview string, record failure.Record) {
	t.Helper()
	start := strings.Index(preview, "界")
	if !strings.HasPrefix(preview, " ") || start < 0 || start > 60 {
		t.Fatalf("expected an indented diagnostic visible at 80 columns: %q", preview)
	}
	for _, field := range []string{string(record.Class), record.Tool, record.Fingerprint[:12]} {
		if !strings.Contains(preview, field) {
			t.Errorf("missing failure metadata %q in %q", field, preview)
		}
	}
	if !strings.HasSuffix(preview, "...") || strings.Contains(preview, "end of diagnostic") {
		t.Errorf("long diagnostics must be abbreviated in the list: %q", preview)
	}
}

func TestFailuresPropagatesOutputErrors(t *testing.T) {
	dir := t.TempDir()
	record := recordRuntimeFailure(t, dir)
	reader, writer := io.Pipe()
	_ = reader.Close()
	defer writer.Close()

	for _, args := range [][]string{nil, {"--class", "panic"}, {record.ID}, {"--json"}, {record.ID, "--json"}} {
		cmd := NewRootCmd()
		cmd.SetOut(writer)
		cmd.SetArgs(append([]string{"--config-dir", dir, "--profile", "default", "failures"}, args...))
		if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("failures %v: expected closed pipe error, got %v", args, err)
		}
	}
}

func TestOfflineCommandsReturnClosedPipeErrors(t *testing.T) {
	dir := t.TempDir()
	reader, writer := io.Pipe()
	_ = reader.Close()
	defer writer.Close()

	for _, command := range [][]string{{"config", "show"}, {"status"}, {"down"}, {"doctor"}, {"license", "--list"}, {"license", "webjjonku"}} {
		for _, jsonMode := range []bool{false, true} {
			args := []string{"--config-dir", dir, "--profile", "default"}
			if jsonMode {
				args = append(args, "--json")
			}
			args = append(args, command...)
			cmd := NewRootCmd()
			cmd.SetOut(writer)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(args)
			if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, io.ErrClosedPipe) {
				t.Errorf("%v: expected closed pipe error, got %v", args, err)
			}
		}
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
	assertOfflineCfg(t, rawCfg)

	// Offline status and rotate-link work cleanly.
	assertOfflineStatusRotate(t, run)

	// Pinning static key blocks rotate-link cleanly.
	staticKey := "my-pinned-static-key-at-least-24-bytes"
	run("config", "set-key", staticKey)
	if _, _, err := execCLI(t, "--config-dir", tmpDir, "--profile", "work", "rotate-link"); err == nil {
		t.Fatalf("expected rotate-link to fail while staticKey is pinned")
	}

	// Revoke works offline.
	assertOfflineRevoke(t, run)
}

func assertOfflineCfg(t *testing.T, rawCfg string) {
	t.Helper()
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
}

func assertOfflineStatusRotate(t *testing.T, run func(args ...string) string) {
	t.Helper()
	statusOut := run("status", "--json")
	if !strings.Contains(statusOut, `"running": false`) || !strings.Contains(statusOut, "/m/wjm_") {
		t.Fatalf("unexpected offline status output:\n%s", statusOut)
	}
	rotOut := run("rotate-link", "--json")
	if !strings.Contains(rotOut, `"ok": true`) {
		t.Fatalf("unexpected rotate-link output:\n%s", rotOut)
	}
}

func assertOfflineRevoke(t *testing.T, run func(args ...string) string) {
	t.Helper()
	revOut := run("revoke", "--json")
	var revResp struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal([]byte(revOut), &revResp); err != nil || !revResp.OK {
		t.Fatalf("unexpected revoke output:\n%s", revOut)
	}
}

func TestOfflineUpdatePreservesInvalidConfig(t *testing.T) {
	for _, original := range []string{`{"port":`, `{"port":70000,"basePath":"/existing"}`} {
		dir := t.TempDir()
		path := filepath.Join(dir, config.ConfigFileName)
		if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		out, _, err := execCLI(t, "--config-dir", dir, "--profile", "default", "config", "shell", "false")
		got, readErr := os.ReadFile(path)
		if err == nil || out != "" || readErr != nil || string(got) != original {
			t.Errorf("invalid profile must be left intact: command error=%v, read error=%v, contents=%q", err, readErr, got)
		}
	}
}

func assertRunningDoctor(t *testing.T, base, profile string, port int) {
	t.Helper()
	diagnosis, _, err := execCLI(t, "--config-dir", base, "--profile", profile, "doctor")
	if err != nil || !strings.Contains(diagnosis, "Hub: running") ||
		!strings.Contains(diagnosis, "port "+strconv.Itoa(port)) || strings.Contains(diagnosis, "webjjonku up") {
		t.Fatalf("doctor must report the live port without telling users to start a second Hub: %v: %s", err, diagnosis)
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

	ctx, cancel := context.WithCancel(t.Context())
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
	assertLiveStatus(t, base)

	assertRunningDoctor(t, base, "personal", h.Status().Port)

	// Live config patch via CLI.
	assertLivePatches(t, base)

	assertLiveTunnelRelay(t, base)

	// Live down via CLI shuts down Hub cleanly.
	assertLiveDown(t, base, done)
}

func assertLiveStatus(t *testing.T, base string) {
	t.Helper()
	out, _, err := execCLI(t, "--config-dir", base, "--profile", "personal", "status", "--json")
	if err != nil {
		t.Fatalf("status --json failed: %v", err)
	}
	if !strings.Contains(out, `"running": true`) || !strings.Contains(out, "/personal/m/") {
		t.Fatalf("unexpected live status output:\n%s", out)
	}
}

func assertLivePatches(t *testing.T, base string) {
	t.Helper()
	patchOut, _, err := execCLI(t, "--config-dir", base, "--profile", "personal", "config", "allowed-emails", "me@personal.dev", "--json")
	if err != nil {
		t.Fatalf("live config allowed-emails failed: %v", err)
	}
	if !strings.Contains(patchOut, `"mode": "live"`) || !strings.Contains(patchOut, "me@personal.dev") {
		t.Fatalf("unexpected live config patch output:\n%s", patchOut)
	}

	// Live secret-shield patch must update ShieldSecrets.
	shieldOut, _, err := execCLI(t, "--config-dir", base, "--profile", "personal", "config", "secret-shield", "false", "--json")
	if err != nil {
		t.Fatalf("live config secret-shield failed: %v", err)
	}
	if !strings.Contains(shieldOut, `"shieldSecrets": false`) {
		t.Fatalf("expected shieldSecrets=false in live config output:\n%s", shieldOut)
	}
}

func assertLiveTunnelRelay(t *testing.T, base string) {
	t.Helper()
	// Live config tunnel preserves existing portal options across consecutive calls.
	if _, _, err := execCLI(t, "--config-dir", base, "--profile", "personal", "config", "tunnel", "portal", "--tunnel-opt", "portal.service=my-box"); err != nil {
		t.Fatalf("live config tunnel portal service failed: %v", err)
	}
	tunnelOut, _, err := execCLI(t, "--config-dir", base, "--profile", "personal", "config", "tunnel", "portal", "--tunnel-opt", "portal.monitor=false", "--json")
	if err != nil {
		t.Fatalf("live config tunnel portal monitor failed: %v", err)
	}
	if !strings.Contains(tunnelOut, `"serviceName": "my-box"`) || !strings.Contains(tunnelOut, `"restartRequired": true`) {
		t.Fatalf("expected preserved portal.service and restartRequired=true:\n%s", tunnelOut)
	}

	// Switching from portal to relay on a live hub must succeed and hint restart.
	relayOut, _, err := execCLI(t, "--config-dir", base, "--profile", "personal", "config", "relay", "https://relay.example.com", "tok123")
	if err != nil {
		t.Fatalf("live config relay switch from portal failed: %v", err)
	}
	if !strings.Contains(relayOut, "Restart the hub") {
		t.Fatalf("expected restart hint in live config relay output:\n%s", relayOut)
	}
}

func assertLiveDown(t *testing.T, base string, done <-chan error) {
	t.Helper()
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

// In Keyless mode the owner of the server gets a lot of trust, so the person must name the server.
func TestKeylessNeedsANamedServer(t *testing.T) {
	dir := t.TempDir()
	saved := func() config.PortalTunnelConfig {
		t.Helper()
		cfg, err := config.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Tunnel.Portal
	}
	_, _, err := execCLI(t, "--config-dir", dir, "config", "tunnel", "portal", "--tunnel-opt", "portal.keyless=true")
	if err == nil || !strings.Contains(err.Error(), "name a Portal server") || saved().Keyless {
		t.Errorf("without a server: %v, saved %+v", err, saved())
	}
	if _, _, err = execCLI(t, "--config-dir", dir, "config", "tunnel", "portal", "https://portal.example.com", "--tunnel-opt", "portal.keyless=true"); err != nil {
		t.Fatal(err)
	}
	if got := saved().KeylessServer(); got != "https://portal.example.com" {
		t.Errorf("the certificate is at %q", got)
	}
	if _, _, err = execCLI(t, "--config-dir", dir, "config", "tunnel", "portal", "--tunnel-opt", "portal.keyless=false"); err != nil || saved().Keyless {
		t.Errorf("off: %v, saved %+v", err, saved())
	}
}

func TestOfflinePortalStatusAndRelayMutualExclusivity(t *testing.T) {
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

	run("config", "tunnel", "portal", "--tunnel-opt", "portal.service=quiet-cedar", "--tunnel-opt", "portal.monitor=false")

	// Offline status in portal mode disables Magic Link and mounts at root /mcp (no /work prefix).
	statusJSON := run("status", "--json")
	var st struct {
		Running        bool   `json:"running"`
		TunnelProvider string `json:"tunnelProvider"`
		MagicURL       string `json:"magicUrl"`
		MCPURL         string `json:"mcpUrl"`
	}
	if err := json.Unmarshal([]byte(statusJSON), &st); err != nil {
		t.Fatalf("parse offline portal status: %v\n%s", err, statusJSON)
	}
	if st.Running || st.TunnelProvider != config.TunnelProviderPortal || st.MagicURL != "" || !strings.HasSuffix(st.MCPURL, ":3847/mcp") {
		t.Fatalf("unexpected offline portal status: %+v", st)
	}

	// Switching from portal to relay offline via `config relay` must succeed.
	run("config", "relay", "https://relay.example.com", "relay-tok")
	rawCfg := run("config", "show")
	var cfg config.Config
	if err := json.Unmarshal([]byte(rawCfg), &cfg); err != nil {
		t.Fatalf("parse config show: %v", err)
	}
	if cfg.Tunnel.Provider != config.TunnelProviderRelay || cfg.Relay.URL != "https://relay.example.com" {
		t.Fatalf("unexpected config after switching portal->relay: provider=%q url=%q", cfg.Tunnel.Provider, cfg.Relay.URL)
	}

	// Clearing relay URL clears tunnel.provider when it was relay.
	run("config", "relay", "")
	rawCfg = run("config", "show")
	var clearedCfg config.Config
	if err := json.Unmarshal([]byte(rawCfg), &clearedCfg); err != nil {
		t.Fatalf("parse config show after clear: %v", err)
	}
	if clearedCfg.Tunnel.Provider != "" || clearedCfg.Relay.URL != "" || clearedCfg.Relay.Token != "" {
		t.Fatalf("expected cleared relay config, got provider=%q relay=%+v", clearedCfg.Tunnel.Provider, clearedCfg.Relay)
	}
}
