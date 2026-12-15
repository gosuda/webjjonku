//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestE2E_AuthModesSubPathAndLightweightOAuth(t *testing.T) {
	cfgBase := evalTempDir(t)
	repoDir := evalTempDir(t)
	if err := os.WriteFile(filepath.Join(repoDir, "hello.txt"), []byte("hello from v2\n"), 0o644); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}

	port := allocPort(t)
	srvProc := startBG(t, repoDir, nil,
		"--config-dir", cfgBase,
		"--profile", "work",
		"serve",
		"--port", strconv.Itoa(port),
		"--base-path", "/jjonku",
		"--root", repoDir,
	)
	_ = srvProc
	st := waitHubRunning(t, cfgBase, "work")

	if st.Status.BasePath != "/jjonku/work" {
		t.Fatalf("BasePath = %q, want /jjonku/work", st.Status.BasePath)
	}
	if !strings.Contains(st.Status.MagicURL, "/jjonku/work/m/wjm_") {
		t.Fatalf("MagicURL = %q, expected /jjonku/work/m/wjm_...", st.Status.MagicURL)
	}

	// 1. Magic Link POST works; GET returns 404 with Referrer-Policy: no-referrer; invalid key returns 404.
	status, _, raw := postMCP(t, st.Status.MagicURL, "", "initialize", map[string]any{
		"protocolVersion": defaultMCPProtoVer,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "e2e-magic", "version": "1.0"},
	})
	if status != http.StatusOK || !strings.Contains(raw, "webjjonku") {
		t.Fatalf("Magic Link initialize failed: HTTP %d body=%s", status, raw)
	}

	getResp, err := mcpClient.Get(st.Status.MagicURL)
	if err != nil {
		t.Fatalf("GET MagicURL: %v", err)
	}
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusNotFound || getResp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("GET MagicURL status=%d referrer=%q, want 404 + no-referrer", getResp.StatusCode, getResp.Header.Get("Referrer-Policy"))
	}

	badMagic := st.Status.LocalBaseURL + "/jjonku/work/m/wjm_wrong_key_1234567890/mcp"
	badSt, _, _ := postMCP(t, badMagic, "", "tools/list", nil)
	if badSt != http.StatusNotFound {
		t.Fatalf("invalid Magic Link status = %d, want 404", badSt)
	}

	// 2. Static Bearer token works on /mcp.
	readRes := callTool(t, st.Status.MCPURL, st.Status.BearerKey, "read_file", map[string]any{"path": "hello.txt"})
	if readRes.IsError || !strings.Contains(readRes.Text(), "hello from v2") {
		t.Fatalf("Bearer read_file failed: isErr=%v text=%s", readRes.IsError, readRes.Text())
	}

	// 3. Lightweight scrypt-free OAuth 2.1 flow (RFC 9728 -> RFC 8414 -> DCR -> Authorize -> PKCE Token -> Revoke).
	prmURL := st.Status.LocalBaseURL + "/.well-known/oauth-protected-resource/jjonku/work/mcp"
	prmResp, err := mcpClient.Get(prmURL)
	if err != nil {
		t.Fatalf("GET PRM: %v", err)
	}
	defer prmResp.Body.Close()
	if prmResp.StatusCode != http.StatusOK {
		t.Fatalf("PRM status = %d, want 200", prmResp.StatusCode)
	}

	// Dynamic Client Registration with ChatGPT/Gemini redirect URI.
	dcrBody := `{"client_name":"ChatGPT Web","redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"],"token_endpoint_auth_method":"none"}`
	dcrResp, err := mcpClient.Post(st.Status.PublicBaseURL+"/oauth/register", "application/json", strings.NewReader(dcrBody))
	if err != nil {
		t.Fatalf("POST /oauth/register: %v", err)
	}
	defer dcrResp.Body.Close()
	if dcrResp.StatusCode != http.StatusCreated {
		rawDCR, _ := io.ReadAll(dcrResp.Body)
		t.Fatalf("DCR status=%d body=%s", dcrResp.StatusCode, string(rawDCR))
	}
	var clientRec struct {
		ClientID string `json:"client_id"`
	}
	if err := json.NewDecoder(dcrResp.Body).Decode(&clientRec); err != nil || clientRec.ClientID == "" {
		t.Fatalf("decode DCR response: %v %+v", err, clientRec)
	}

	verifier, challenge := pkcePair(t)
	authURL := st.Status.PublicBaseURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {clientRec.ClientID},
		"redirect_uri":          {"https://chatgpt.com/connector_platform_oauth_redirect"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"st-e2e-1"},
		"resource":              {st.Status.MCPURL},
	}.Encode()

	consentResp, err := mcpClient.Get(authURL)
	if err != nil {
		t.Fatalf("GET /oauth/authorize: %v", err)
	}
	consentHTMLBytes, _ := io.ReadAll(consentResp.Body)
	_ = consentResp.Body.Close()
	if consentResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /oauth/authorize status=%d body=%s", consentResp.StatusCode, string(consentHTMLBytes))
	}

	reConsentTok := regexp.MustCompile(`name="csrf_token"\s+value="([^"]+)"`)
	m := reConsentTok.FindSubmatch(consentHTMLBytes)
	if len(m) < 2 {
		t.Fatalf("csrf_token not found in authorize HTML:\n%s", string(consentHTMLBytes))
	}
	csrfToken := string(m[1])

	noRedirect := &http.Client{
		Timeout:       mcpClient.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	form := url.Values{
		"csrf_token":   {csrfToken},
		"approval_key": {st.Status.ApproveKey},
		"action":       {"approve"},
	}
	postAuthResp, err := noRedirect.PostForm(st.Status.PublicBaseURL+"/oauth/authorize", form)
	if err != nil {
		t.Fatalf("POST /oauth/authorize: %v", err)
	}
	_ = postAuthResp.Body.Close()
	if postAuthResp.StatusCode != http.StatusFound {
		t.Fatalf("POST /oauth/authorize status=%d, want 302", postAuthResp.StatusCode)
	}
	loc, err := url.Parse(postAuthResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect Location: %v", err)
	}
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("state") != "st-e2e-1" {
		t.Fatalf("unexpected authorize redirect: %s", loc.String())
	}

	tokResp, err := mcpClient.PostForm(st.Status.PublicBaseURL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientRec.ClientID},
		"code":          {code},
		"redirect_uri":  {"https://chatgpt.com/connector_platform_oauth_redirect"},
		"code_verifier": {verifier},
		"resource":      {st.Status.MCPURL},
	})
	if err != nil {
		t.Fatalf("POST /token: %v", err)
	}
	defer tokResp.Body.Close()
	var tokPayload struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(tokResp.Body).Decode(&tokPayload); err != nil || tokPayload.AccessToken == "" {
		t.Fatalf("decode token response: err=%v tok=%+v", err, tokPayload)
	}

	// OAuth Bearer access token calls /mcp cleanly.
	oauthRead := callTool(t, st.Status.MCPURL, tokPayload.AccessToken, "read_file", map[string]any{"path": "hello.txt", "force": true})
	if oauthRead.IsError || !strings.Contains(oauthRead.Text(), "hello from v2") {
		t.Fatalf("OAuth read_file failed: isErr=%v text=%s", oauthRead.IsError, oauthRead.Text())
	}

	// CLI `webjjonku revoke` invalidates the live OAuth token immediately.
	if _, stderr, err := runCLI(t, "", nil, "--config-dir", cfgBase, "--profile", "work", "revoke"); err != nil {
		t.Fatalf("cli revoke failed: %v\n%s", err, stderr)
	}
	afterRevokeSt, _, _ := postMCP(t, st.Status.MCPURL, tokPayload.AccessToken, "tools/list", nil)
	if afterRevokeSt != http.StatusUnauthorized {
		t.Fatalf("OAuth token still accepted after revoke: HTTP %d", afterRevokeSt)
	}

	// CLI `webjjonku down` stops the Hub cleanly.
	if _, stderr, err := runCLI(t, "", nil, "--config-dir", cfgBase, "--profile", "work", "down"); err != nil {
		t.Fatalf("cli down failed: %v\n%s", err, stderr)
	}
}

func TestE2E_MultiAttachEnvIsolationAllowedGitEmailsAndProfileSeparation(t *testing.T) {
	cfgBase := evalTempDir(t)
	rootBase := evalTempDir(t)
	workRoot := filepath.Join(rootBase, "work-space")
	backendDir := filepath.Join(workRoot, "backend")
	frontendDir := filepath.Join(workRoot, "frontend")
	personalDir := filepath.Join(rootBase, "personal-app")
	for _, d := range []string{backendDir, frontendDir, personalDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// Auto-detect profile via .webjjonku-profile file in parent work-space directory!
	if err := os.WriteFile(filepath.Join(workRoot, ".webjjonku-profile"), []byte("work\n"), 0o644); err != nil {
		t.Fatalf("write .webjjonku-profile: %v", err)
	}
	initGitRepo(t, backendDir, "Alice Work", "alice@company.com")
	initGitRepo(t, frontendDir, "Alice Wrong", "alice@gmail.com")
	initGitRepo(t, personalDir, "Alice Personal", "alice@gmail.com")
	if err := os.WriteFile(filepath.Join(backendDir, "api.go"), []byte("package backend\n"), 0o644); err != nil {
		t.Fatalf("write api.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(frontendDir, "app.ts"), []byte("export const v = 2;\n"), 0o644); err != nil {
		t.Fatalf("write app.ts: %v", err)
	}

	// Configure work profile: strict allowedGitEmails + pinned static key.
	staticKey := "e2e-pinned-work-static-key-2026-secure"
	if _, stderr, err := runCLI(t, "", nil, "--config-dir", cfgBase, "--profile", "work", "config", "allowed-emails", "alice@company.com"); err != nil {
		t.Fatalf("config allowed-emails: %v\n%s", err, stderr)
	}
	if _, stderr, err := runCLI(t, "", nil, "--config-dir", cfgBase, "--profile", "work", "config", "set-key", staticKey); err != nil {
		t.Fatalf("config set-key: %v\n%s", err, stderr)
	}

	workPort := allocPort(t)
	personalPort := allocPort(t)

	t.Cleanup(func() {
		_, _, _ = runCLI(t, "", nil, "--config-dir", cfgBase, "--profile", "work", "down")
		_, _, _ = runCLI(t, "", nil, "--config-dir", cfgBase, "--profile", "personal", "down")
	})

	// Terminal 1: `webjjonku up` in backendDir (auto-detects profile "work" from parent .webjjonku-profile).
	upBackend := startBG(t, backendDir, []string{
		"GH_CONFIG_DIR=/tmp/gh-backend-e2e",
		"CUSTOM_DIR_MARKER=backend-shell-env",
	}, "--config-dir", cfgBase, "up", "--port", strconv.Itoa(workPort))

	st1 := waitHubRunning(t, cfgBase, "work")
	if !strings.Contains(st1.Status.MagicURL, "/work/m/"+staticKey+"/mcp") {
		t.Fatalf("work MagicURL missing staticKey: %q", st1.Status.MagicURL)
	}

	// Terminal 2: `webjjonku up` in frontendDir attaches to the SAME work Hub!
	upFrontend := startBG(t, frontendDir, []string{
		"GH_CONFIG_DIR=/tmp/gh-frontend-e2e",
		"CUSTOM_DIR_MARKER=frontend-shell-env",
	}, "--config-dir", cfgBase, "up")

	// Wait until both mounts are visible on the work Hub.
	deadline := time.Now().Add(readyTimeout)
	for time.Now().Before(deadline) {
		st := waitHubRunning(t, cfgBase, "work")
		if len(st.Status.Mounts) == 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Simultaneously launch isolated personal profile Hub in personalDir.
	upPersonal := startBG(t, personalDir, []string{
		"CUSTOM_DIR_MARKER=personal-shell-env",
	}, "--config-dir", cfgBase, "--profile", "personal", "up", "--port", strconv.Itoa(personalPort))
	_ = upPersonal
	stPersonal := waitHubRunning(t, cfgBase, "personal")
	if stPersonal.Status.MagicURL == st1.Status.MagicURL || !strings.Contains(stPersonal.Status.MagicURL, "/personal/m/") {
		t.Fatalf("personal profile not isolated from work: work=%q personal=%q", st1.Status.MagicURL, stPersonal.Status.MagicURL)
	}

	// Verify alias-prefix routing works across both attached directories on ONE Magic Link URL!
	readFE := callTool(t, st1.Status.MagicURL, "", "read_file", map[string]any{"path": "frontend/app.ts"})
	if readFE.IsError || !strings.Contains(readFE.Text(), "export const v = 2;") {
		t.Fatalf("alias-prefix read_file(frontend/app.ts) failed: isErr=%v text=%s", readFE.IsError, readFE.Text())
	}

	// Verify per-directory shell env isolation in exec_command.
	cmd := `printf '%s|%s' "$CUSTOM_DIR_MARKER" "$GH_CONFIG_DIR"`
	if runtime.GOOS == "windows" {
		cmd = `echo %CUSTOM_DIR_MARKER%|%GH_CONFIG_DIR%`
	}
	execBE := callTool(t, st1.Status.MagicURL, "", "exec_command", map[string]any{"workspace": "backend", "cmd": cmd})
	if execBE.IsError || !strings.Contains(execBE.Text(), "backend-shell-env") || !strings.Contains(execBE.Text(), "gh-backend-e2e") {
		t.Fatalf("backend env isolation failed: isErr=%v text=%s", execBE.IsError, execBE.Text())
	}
	execFE := callTool(t, st1.Status.MagicURL, "", "exec_command", map[string]any{"workspace": "frontend", "cmd": cmd})
	if execFE.IsError || !strings.Contains(execFE.Text(), "frontend-shell-env") || !strings.Contains(execFE.Text(), "gh-frontend-e2e") {
		t.Fatalf("frontend env isolation failed: isErr=%v text=%s", execFE.IsError, execFE.Text())
	}

	// Verify git_commit enforces allowedGitEmails: frontend (alice@gmail.com) BLOCKED, backend (alice@company.com) ALLOWED.
	commitFE := callTool(t, st1.Status.MagicURL, "", "git_commit", map[string]any{
		"workspace": "frontend",
		"message":   "should block gmail on work profile",
		"stage_all": true,
	})
	if !commitFE.IsError || !strings.Contains(commitFE.Text(), "allowedGitEmails") {
		t.Fatalf("expected allowedGitEmails block on frontend, got isErr=%v text=%s", commitFE.IsError, commitFE.Text())
	}
	commitBE := callTool(t, st1.Status.MagicURL, "", "git_commit", map[string]any{
		"workspace": "backend",
		"message":   "add api.go",
		"stage_all": true,
	})
	if commitBE.IsError {
		t.Fatalf("expected backend work commit to succeed, got: %s", commitBE.Text())
	}

	// Stop Terminal 1 (`upBackend`): backend detaches while frontend stays live on the same Hub!
	upBackend.stop()
	deadline = time.Now().Add(readyTimeout)
	for {
		mounts := waitHubRunning(t, cfgBase, "work").Status.Mounts
		if len(mounts) == 1 && mounts[0].Alias == "frontend" {
			break
		}
		if !time.Now().Before(deadline) {
			aliases := make([]string, len(mounts))
			for i, mount := range mounts {
				aliases[i] = mount.Alias
			}
			t.Fatalf("after detaching backend, want only frontend; got %d mounts: %q", len(aliases), aliases)
		}
		time.Sleep(50 * time.Millisecond)
	}
	stillAlive := callTool(t, st1.Status.MagicURL, "", "read_file", map[string]any{"path": "app.ts", "force": true})
	if stillAlive.IsError || !strings.Contains(stillAlive.Text(), "export const v = 2;") {
		t.Fatalf("frontend became unreachable after detaching backend: isErr=%v text=%s", stillAlive.IsError, stillAlive.Text())
	}

	// Stop Terminal 2 (`upFrontend`) and clean up personal hub.
	upFrontend.stop()
	_, _, _ = runCLI(t, "", nil, "--config-dir", cfgBase, "--profile", "work", "down")
	_, _, _ = runCLI(t, "", nil, "--config-dir", cfgBase, "--profile", "personal", "down")
}

func TestE2E_EmbeddedRelayServerAndHub(t *testing.T) {
	cfgBase := evalTempDir(t)
	repoDir := evalTempDir(t)
	if err := os.WriteFile(filepath.Join(repoDir, "relayed.txt"), []byte("served through yamux relay\n"), 0o644); err != nil {
		t.Fatalf("write relayed.txt: %v", err)
	}

	relayPort := allocPort(t)
	hubPort := allocPort(t)
	relayToken := "e2e-relay-shared-token-987654"
	relayAddr := "127.0.0.1:" + strconv.Itoa(relayPort)
	relayBaseURL := "http://" + relayAddr + "/jjonku"

	// 1. Start real `webjjonku relay` server.
	relayProc := startBG(t, "", []string{"WEBJJONKU_RELAY_TOKEN=" + relayToken},
		"relay", "--listen", relayAddr, "--base-path", "/jjonku",
	)
	_ = relayProc
	waitHTTP200(t, relayBaseURL+"/healthz")

	// 2. Offline profile returns 503 hub_offline.
	offSt, _, offBody := postMCP(t, relayBaseURL+"/work/mcp", "any", "tools/list", nil)
	if offSt != http.StatusServiceUnavailable || !strings.Contains(offBody, "hub_offline") {
		t.Fatalf("offline relay profile got HTTP %d body=%s, want 503 hub_offline", offSt, offBody)
	}

	// 3. Start real `webjjonku serve` Hub connected to the relay.
	hubProc := startBG(t, repoDir, []string{"WEBJJONKU_RELAY_TOKEN=" + relayToken},
		"--config-dir", cfgBase,
		"--profile", "work",
		"serve",
		"--port", strconv.Itoa(hubPort),
		"--relay", relayBaseURL,
		"--root", repoDir,
	)
	_ = hubProc
	st := waitHubRunning(t, cfgBase, "work")

	// Wait until relay reports "work" connected in /healthz.
	waitRelayProfile(t, relayBaseURL, "work")

	if !strings.HasPrefix(st.Status.MagicURL, relayBaseURL+"/work/m/") {
		t.Fatalf("unexpected relayed MagicURL: %q", st.Status.MagicURL)
	}

	// 4. Execute MCP read_file end-to-end through the relay's public Magic Link URL!
	res := callTool(t, st.Status.MagicURL, "", "read_file", map[string]any{"path": "relayed.txt"})
	if res.IsError || !strings.Contains(res.Text(), "served through yamux relay") {
		t.Fatalf("relayed read_file failed: isErr=%v text=%s", res.IsError, res.Text())
	}

	_, _, _ = runCLI(t, "", nil, "--config-dir", cfgBase, "--profile", "work", "down")
}

func waitRelayProfile(t *testing.T, relayBaseURL, profile string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), readyTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, relayBaseURL+"/healthz", nil)
	if err != nil {
		t.Fatal("could not create relay health request")
	}
	for {
		resp, err := readyClient.Do(req)
		if err == nil {
			var health struct {
				ConnectedProfiles []string `json:"connectedProfiles"`
			}
			decodeErr := json.NewDecoder(resp.Body).Decode(&health)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && decodeErr == nil && slices.Contains(health.ConnectedProfiles, profile) {
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for relay /healthz to report profile %q", profile)
		case <-time.After(50 * time.Millisecond):
		}
	}
}
