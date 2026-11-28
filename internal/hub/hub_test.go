package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/hub"
)

func TestResolveProfilePriority(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "team", "service")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, hub.ProfileFileName), []byte("# profile\nwork\n"), 0o644); err != nil {
		t.Fatalf("write .webjjonku-profile: %v", err)
	}

	// 1. Ancestor .webjjonku-profile auto-detected when flag and env are unset.
	t.Setenv(hub.ProfileEnvVar, "")
	p, src, err := hub.ResolveProfile(nested, "")
	if err != nil || p != "work" || !strings.HasSuffix(src, hub.ProfileFileName) {
		t.Fatalf("ResolveProfile(file) = (%q, %q, %v), want work", p, src, err)
	}

	// 2. WEBJJONKU_PROFILE env overrides file.
	t.Setenv(hub.ProfileEnvVar, "personal")
	p, src, err = hub.ResolveProfile(nested, "")
	if err != nil || p != "personal" || !strings.HasPrefix(src, "env:") {
		t.Fatalf("ResolveProfile(env) = (%q, %q, %v), want personal", p, src, err)
	}

	// 3. Explicit --profile flag overrides env and file.
	p, src, err = hub.ResolveProfile(nested, "staging")
	if err != nil || p != "staging" || src != "flag" {
		t.Fatalf("ResolveProfile(flag) = (%q, %q, %v), want staging", p, src, err)
	}

	// 4. Default when none set.
	t.Setenv(hub.ProfileEnvVar, "")
	emptyDir := t.TempDir()
	p, src, err = hub.ResolveProfile(emptyDir, "")
	if err != nil || p != hub.DefaultProfile || src != "default" {
		t.Fatalf("ResolveProfile(default) = (%q, %q, %v), want default", p, src, err)
	}
}

func TestHubMultiAttachDetachEnvIsolationAndIdleAutoExit(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	cfgDir := filepath.Join(base, "cfg-work")
	dirA := filepath.Join(base, "backend")
	dirB := filepath.Join(base, "frontend")
	for _, d := range []string{cfgDir, dirA, dirB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	cfg := config.Default()
	cfg.Port = 0 // ephemeral port for parallel tests
	cfg.KeepAwake = false

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h, err := hub.Start(ctx, hub.Options{
		ConfigDir:   cfgDir,
		Profile:     "work",
		Config:      cfg,
		KeepHub:     false,
		IdleTimeout: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("hub.Start: %v", err)
	}
	defer func() { _ = h.Close() }()

	doneWait := make(chan error, 1)
	go func() {
		doneWait <- h.Wait()
	}()

	// Attach two concurrent directories with distinct shell envs.
	sessA, err := hub.Attach(ctx, cfgDir, hub.AttachRequest{
		Alias:    "backend",
		Root:     dirA,
		Env:      []string{"GH_CONFIG_DIR=/tmp/gh-backend"},
		GitName:  "Alice",
		GitEmail: "alice@company.com",
	})
	if err != nil {
		t.Fatalf("Attach A: %v", err)
	}
	sessB, err := hub.Attach(ctx, cfgDir, hub.AttachRequest{
		Alias:    "frontend",
		Root:     dirB,
		Env:      []string{"GH_CONFIG_DIR=/tmp/gh-frontend"},
		GitName:  "Alice",
		GitEmail: "alice@company.com",
	})
	if err != nil {
		t.Fatalf("Attach B: %v", err)
	}

	// Verify profile URL isolation (/work/m/<key>/mcp) and both mounts registered.
	if !strings.Contains(sessA.Status.MagicURL, "/work/m/") || !strings.HasSuffix(sessA.Status.MagicURL, "/mcp") {
		t.Fatalf("unexpected MagicURL: %q", sessA.Status.MagicURL)
	}
	st, err := hub.QueryStatus(ctx, cfgDir)
	if err != nil {
		t.Fatalf("QueryStatus: %v", err)
	}
	if len(st.Mounts) != 2 {
		t.Fatalf("len(Mounts) = %d, want 2", len(st.Mounts))
	}

	// Per-directory env is isolated on the Hub's workspace manager.
	envA := strings.Join(h.Runtime().Workspace().EnvForPath(dirA), "\n")
	envB := strings.Join(h.Runtime().Workspace().EnvForPath(dirB), "\n")
	if !strings.Contains(envA, "gh-backend") || strings.Contains(envA, "gh-frontend") {
		t.Fatalf("envA isolation broken: %s", envA)
	}
	if !strings.Contains(envB, "gh-frontend") || strings.Contains(envB, "gh-backend") {
		t.Fatalf("envB isolation broken: %s", envB)
	}

	// Closing session A detaches only dirA while Hub stays alive for session B.
	_ = sessA.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st, err = hub.QueryStatus(ctx, cfgDir)
		if err == nil && len(st.Mounts) == 1 && st.Mounts[0].Alias == "frontend" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(st.Mounts) != 1 || st.Mounts[0].Alias != "frontend" {
		t.Fatalf("after detaching A, mounts = %+v, want only frontend", st.Mounts)
	}

	// Closing session B drops active attachers to 0 -> Hub auto-exits after idleTimeout!
	_ = sessB.Close()
	select {
	case err := <-doneWait:
		if err != nil {
			t.Fatalf("hub.Wait returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Hub did not auto-exit after all attachers disconnected")
	}
}

func TestHubBroadcastsHTTPLogsAndLiveEditDiffs(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	cfgDir := filepath.Join(base, "cfg")
	repoDir := filepath.Join(base, "app")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(repoDir, "main.go")
	orig := "package main\n\nfunc Hello() string {\n\treturn \"old\"\n}\n"
	if err := os.WriteFile(filePath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Port = 0
	cfg.KeepAwake = false

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h, err := hub.Start(ctx, hub.Options{
		ConfigDir: cfgDir,
		Profile:   "default",
		Config:    cfg,
		KeepHub:   true,
	})
	if err != nil {
		t.Fatalf("hub.Start: %v", err)
	}
	defer func() { _ = h.Close() }()

	sess, err := hub.Attach(ctx, cfgDir, hub.AttachRequest{
		Alias: "app",
		Root:  repoDir,
	})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer func() { _ = sess.Close() }()

	callMCP := func(name string, args map[string]any) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": args,
			},
		})
		req, _ := http.NewRequest(http.MethodPost, sess.Status.MagicURL, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", name, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s status = %d, want 200", name, resp.StatusCode)
		}
	}

	callMCP("read_file", map[string]any{"path": "main.go"})
	tag := hashline.FileHash(orig)
	callMCP("edit", map[string]any{
		"input": "[main.go#" + tag + "]\nPUT 4:\n+\treturn \"new\"\n",
	})

	var sawEditTool, sawRedactedHTTP bool
	deadline := time.After(3 * time.Second)
	for !(sawEditTool && sawRedactedHTTP) {
		select {
		case ev := <-sess.Events:
			if ev.Kind == "http" && ev.Path == "/m/[REDACTED]/mcp" && ev.RPCMethod == "tools/call" && ev.VerboseOnly {
				sawRedactedHTTP = true
			}
			if ev.Kind == "tool" && ev.Tool == "edit" && len(ev.Diffs) == 1 {
				fd := ev.Diffs[0]
				if fd.AbsPath == filePath && fd.Added == 1 && fd.Deleted == 1 && len(fd.Hunks) == 1 {
					sawEditTool = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for live events: sawEditTool=%v sawRedactedHTTP=%v", sawEditTool, sawRedactedHTTP)
		}
	}
}

func TestHubConfigPatchPreservesShieldSecretsAndPortalOptions(t *testing.T) {
	t.Parallel()

	cfgDir := t.TempDir()
	cfg := config.Default()
	cfg.Port = 0
	cfg.KeepAwake = false
	cfg.ShieldSecrets = true
	cfg.Tunnel.Portal.ServiceName = "steady-otter"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h, err := hub.Start(ctx, hub.Options{
		ConfigDir: cfgDir,
		Profile:   "default",
		Config:    cfg,
		KeepHub:   true,
	})
	if err != nil {
		t.Fatalf("hub.Start: %v", err)
	}
	defer func() { _ = h.Close() }()

	// 1. ShieldSecrets patch must take effect on a live Hub.
	disableShield := false
	st, err := hub.SendConfigPatch(ctx, cfgDir, hub.ConfigPatch{
		ShieldSecrets: &disableShield,
	})
	if err != nil {
		t.Fatalf("SendConfigPatch(ShieldSecrets=false): %v", err)
	}
	if st.Config == nil || st.Config.ShieldSecrets {
		t.Fatalf("ShieldSecrets = %v, want false", st.Config)
	}

	// 2. TunnelSpec + TunnelOpts patch must preserve previously set Portal options.
	spec := "portal"
	st, err = hub.SendConfigPatch(ctx, cfgDir, hub.ConfigPatch{
		TunnelSpec: &spec,
		TunnelOpts: []string{"portal.monitor=false"},
	})
	if err != nil {
		t.Fatalf("SendConfigPatch(TunnelSpec=portal): %v", err)
	}
	if st.Config.Tunnel.Provider != config.TunnelProviderPortal {
		t.Fatalf("Tunnel.Provider = %q, want portal", st.Config.Tunnel.Provider)
	}
	if st.Config.Tunnel.Portal.ServiceName != "steady-otter" {
		t.Fatalf("Portal.ServiceName clobbered: got %q, want steady-otter", st.Config.Tunnel.Portal.ServiceName)
	}
	if st.Config.Tunnel.Portal.Monitor.IsEnabled() {
		t.Fatal("Portal.Monitor should be disabled after TunnelOpts patch")
	}

	// 3. Patching RelayURL while provider is portal must switch provider to relay cleanly.
	relayURL := "https://relay.example.com"
	relayTok := "tok-123"
	st, err = hub.SendConfigPatch(ctx, cfgDir, hub.ConfigPatch{
		RelayURL:   &relayURL,
		RelayToken: &relayTok,
	})
	if err != nil {
		t.Fatalf("SendConfigPatch(RelayURL): %v", err)
	}
	if st.Config.Tunnel.Provider != config.TunnelProviderRelay || st.Config.Relay.URL != relayURL {
		t.Fatalf("unexpected relay switch state: provider=%q url=%q", st.Config.Tunnel.Provider, st.Config.Relay.URL)
	}

	// 4. Clearing RelayURL must also clear Tunnel.Provider when it was relay.
	empty := ""
	st, err = hub.SendConfigPatch(ctx, cfgDir, hub.ConfigPatch{
		RelayURL:   &empty,
		RelayToken: &empty,
	})
	if err != nil {
		t.Fatalf("SendConfigPatch(clear RelayURL): %v", err)
	}
	if st.Config.Tunnel.Provider != "" || st.Config.Relay.URL != "" {
		t.Fatalf("expected cleared relay provider, got provider=%q url=%q", st.Config.Tunnel.Provider, st.Config.Relay.URL)
	}
}
