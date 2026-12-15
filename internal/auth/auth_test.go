package auth_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/auth"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/secretshield"
)

var csrfInputRE = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)

func TestMagicLinkBearerStaticKeyPersistenceAndMasking(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	eng1 := newTestEngine(t, "NewEngine 1", cfgDir, "work", "https://my.domain/jjonku/work", config.Default().Auth)
	mk1, bk1 := checkGeneratedKeys(t, eng1)
	_ = eng1.Close()
	checkPersistRotate(t, cfgDir, mk1, bk1)
	checkStaticKeyBinding(t)
}

func newTestEngine(t *testing.T, label, cfgDir, profile, baseURL string, cfg config.AuthConfig) *auth.Engine {
	t.Helper()
	eng, err := auth.NewEngine(auth.Options{
		ConfigDir:     cfgDir,
		Profile:       profile,
		PublicBaseURL: baseURL,
		AuthConfig:    cfg,
	})
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	return eng
}

func checkGeneratedKeys(t *testing.T, eng *auth.Engine) (string, string) {
	t.Helper()
	mk1 := eng.MagicKey()
	bk1 := eng.BearerKey()
	if !strings.HasPrefix(mk1, auth.PrefixMagicKey) || !strings.HasPrefix(bk1, auth.PrefixBearerKey) {
		t.Fatalf("unexpected key prefixes: magic=%q bearer=%q", mk1, bk1)
	}
	if got := eng.MagicURL(); got != "https://my.domain/jjonku/work/m/"+mk1+"/mcp" {
		t.Fatalf("MagicURL = %q", got)
	}
	if !eng.VerifyMagicKey(mk1) || eng.VerifyMagicKey("wrong") {
		t.Fatalf("VerifyMagicKey failed")
	}
	if p, err := eng.VerifyBearerToken("Bearer "+bk1, "https://my.domain/jjonku/work"); err != nil || p.Kind != "static_bearer" {
		t.Fatalf("VerifyBearerToken static bearer failed: p=%+v err=%v", p, err)
	}
	return mk1, bk1
}

func checkPersistRotate(t *testing.T, cfgDir, mk1, bk1 string) {
	t.Helper()
	// Persistence across restarts: same keys survive reload.
	eng2 := newTestEngine(t, "NewEngine 2", cfgDir, "work", "https://my.domain/jjonku/work", config.Default().Auth)
	defer func() { _ = eng2.Close() }()
	if eng2.MagicKey() != mk1 || eng2.BearerKey() != bk1 {
		t.Fatalf("keys did not persist across restart")
	}

	// Rotate keys changes both and invalidates old.
	mk2, bk2, _, err := eng2.RotateKeys()
	if err != nil {
		t.Fatalf("RotateKeys: %v", err)
	}
	if mk2 == mk1 || bk2 == bk1 || eng2.VerifyMagicKey(mk1) || !eng2.VerifyMagicKey(mk2) {
		t.Fatalf("RotateKeys did not invalidate old keys")
	}
}

func checkStaticKeyBinding(t *testing.T) {
	t.Helper()
	// Static key pinning: works for Magic Link + Bearer + dynamically masked by secretshield.
	staticKey := "my-fixed-super-secret-key-2026-abcdef"
	staticCfg := config.Default().Auth
	staticCfg.StaticKey = staticKey
	engStatic := newTestEngine(t, "NewEngine static", t.TempDir(), "personal", "https://my.domain/jjonku/personal", staticCfg)
	defer func() { _ = engStatic.Close() }()

	if !engStatic.VerifyMagicKey(staticKey) {
		t.Fatalf("VerifyMagicKey failed for static key")
	}
	if _, err := engStatic.VerifyBearerToken("Bearer "+staticKey, ""); err != nil {
		t.Fatalf("VerifyBearerToken failed for static key: %v", err)
	}
	if _, _, _, err := engStatic.RotateKeys(); err != auth.ErrStaticKeyBound {
		t.Fatalf("expected ErrStaticKeyBound on RotateKeys, got %v", err)
	}
	masked, count := secretshield.MaskString("leaked=" + staticKey)
	if count == 0 || strings.Contains(masked, staticKey) {
		t.Fatalf("dynamic staticKey was not masked by secretshield: %q", masked)
	}
}

func checkConsentRetry(t *testing.T, initial, retry string) {
	t.Helper()
	if strings.Contains(initial, `aria-invalid="true"`) {
		t.Fatal("the approval key was marked invalid before any attempt")
	}
	if !strings.Contains(retry, `aria-invalid="true"`) || !strings.Contains(retry, `role="alert"`) ||
		!strings.Contains(retry, "Invalid approval key.") || !strings.Contains(retry, "webjjonku up") {
		t.Fatal("the rejected key needs an accessible error and a way to find the correct key")
	}
}

func TestLightweightOAuthFlowGeminiAndChatGPTNoScrypt(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	eng := newTestEngine(t, "NewEngine", cfgDir, "work", "https://my.domain/jjonku/work", config.Default().Auth)
	defer func() { _ = eng.Close() }()
	checkProtectedMeta(t, eng)
	clientID := registerTestClient(t, eng)
	verifier := strings.Repeat("a", 48)
	csrf, consent := getConsentCSRF(t, eng, clientID, verifier)
	code := approveForCode(t, eng, csrf, consent)
	access, refresh := exchangeAuthCode(t, eng, clientID, code, verifier)
	checkOAuthBearer(t, eng, access)
	checkRefreshReplay(t, eng, clientID, refresh)
}

func checkProtectedMeta(t *testing.T, eng *auth.Engine) {
	t.Helper()
	// 1. Metadata includes subpath.
	recMeta := httptest.NewRecorder()
	eng.ServeProtectedResource(recMeta, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil))
	if recMeta.Code != http.StatusOK || !strings.Contains(recMeta.Body.String(), "https://my.domain/jjonku/work/mcp") {
		t.Fatalf("unexpected protected resource metadata: %d %s", recMeta.Code, recMeta.Body.String())
	}
}

func registerTestClient(t *testing.T, eng *auth.Engine) string {
	t.Helper()
	// 2. DCR succeeds for both ChatGPT and Gemini redirect URIs, rejects untrusted hosts.
	regBody := `{"client_name":"ChatGPT Web","redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect","https://oauth-redirect.googleusercontent.com/r/abc"],"token_endpoint_auth_method":"none"}`
	recReg := httptest.NewRecorder()
	eng.ServeRegister(recReg, httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(regBody)))
	if recReg.Code != http.StatusCreated {
		t.Fatalf("DCR failed: %d %s", recReg.Code, recReg.Body.String())
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(recReg.Body.Bytes(), &regResp)

	badReg := httptest.NewRecorder()
	eng.ServeRegister(badReg, httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"redirect_uris":["https://evil.example/cb"]}`)))
	if badReg.Code != http.StatusBadRequest {
		t.Fatalf("expected untrusted redirect host to fail, got %d", badReg.Code)
	}
	return regResp.ClientID
}

func checkConsentCSP(t *testing.T, csp string) {
	t.Helper()
	if strings.Contains(csp, "form-action") {
		t.Fatalf("consent CSP must omit form-action so browsers follow external OAuth 302 redirects: %q", csp)
	}
	for _, wantDirective := range []string{"default-src 'none'", "base-uri 'none'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, wantDirective) {
			t.Fatalf("consent CSP %q missing %q", csp, wantDirective)
		}
	}
}

func getConsentCSRF(t *testing.T, eng *auth.Engine, clientID, verifier string) (string, string) {
	t.Helper()
	// 3. Authorize GET -> POST with approval key -> auth code.
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authParams := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {"https://chatgpt.com/connector_platform_oauth_redirect"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"st-123"},
		"resource":              {"https://my.domain/jjonku/work/mcp"},
		"scope":                 {"mcp:tools offline_access"},
	}
	recGet := httptest.NewRecorder()
	eng.ServeAuthorize(recGet, httptest.NewRequest(http.MethodGet, "/jjonku/work/oauth/authorize?"+authParams.Encode(), nil))
	if recGet.Code != http.StatusOK {
		t.Fatalf("authorize GET failed: %d %s", recGet.Code, recGet.Body.String())
	}
	checkConsentCSP(t, recGet.Header().Get("Content-Security-Policy"))
	if !strings.Contains(recGet.Body.String(), `<form method="POST" action="/jjonku/work/oauth/authorize">`) {
		t.Fatalf("consent form missing explicit relative action path: %s", recGet.Body.String())
	}
	m := csrfInputRE.FindStringSubmatch(recGet.Body.String())
	if len(m) < 2 {
		t.Fatalf("missing csrf_token in consent HTML")
	}
	return m[1], recGet.Body.String()
}

func approveForCode(t *testing.T, eng *auth.Engine, csrf, consent string) string {
	t.Helper()
	// Wrong key -> 403
	badForm := url.Values{"csrf_token": {csrf}, "action": {"approve"}, "approval_key": {"wrong"}}
	recBadPost := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodPost, "/jjonku/work/oauth/authorize", strings.NewReader(badForm.Encode()))
	reqBad.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	eng.ServeAuthorize(recBadPost, reqBad)
	if recBadPost.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on wrong approval key, got %d", recBadPost.Code)
	}
	if badCSP := recBadPost.Header().Get("Content-Security-Policy"); strings.Contains(badCSP, "form-action") {
		t.Fatalf("403 consent CSP must omit form-action: %q", badCSP)
	}

	checkConsentRetry(t, consent, recBadPost.Body.String())

	// Correct approval key -> 302 with code
	okForm := url.Values{"csrf_token": {csrf}, "action": {"approve"}, "approval_key": {eng.ApproveKey()}}
	recOK := httptest.NewRecorder()
	reqOK := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(okForm.Encode()))
	reqOK.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	eng.ServeAuthorize(recOK, reqOK)
	if recOK.Code != http.StatusFound {
		t.Fatalf("expected 302 redirect, got %d %s", recOK.Code, recOK.Body.String())
	}
	loc, _ := url.Parse(recOK.Header().Get("Location"))
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("state") != "st-123" {
		t.Fatalf("unexpected redirect location: %s", loc.String())
	}
	return code
}

func exchangeAuthCode(t *testing.T, eng *auth.Engine, clientID, code, verifier string) (string, string) {
	t.Helper()
	// 4. Token exchange with PKCE S256
	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientID},
		"redirect_uri":  {"https://chatgpt.com/connector_platform_oauth_redirect"},
		"code_verifier": {verifier},
	}
	recTok := httptest.NewRecorder()
	reqTok := httptest.NewRequest(http.MethodPost, "/oauth/token", bytes.NewBufferString(tokForm.Encode()))
	reqTok.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	eng.ServeToken(recTok, reqTok)
	if recTok.Code != http.StatusOK {
		t.Fatalf("token exchange failed: %d %s", recTok.Code, recTok.Body.String())
	}
	var tokResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(recTok.Body.Bytes(), &tokResp)
	if !strings.HasPrefix(tokResp.AccessToken, auth.PrefixAccessToken) || !strings.HasPrefix(tokResp.RefreshToken, auth.PrefixRefreshToken) {
		t.Fatalf("unexpected token response: %+v", tokResp)
	}
	return tokResp.AccessToken, tokResp.RefreshToken
}

func checkOAuthBearer(t *testing.T, eng *auth.Engine, access string) {
	t.Helper()
	// 5. VerifyBearerToken succeeds for matching resource, fails for wrong resource.
	if p, err := eng.VerifyBearerToken("Bearer "+access, "https://my.domain/jjonku/work"); err != nil || p.Kind != "oauth" {
		t.Fatalf("VerifyBearerToken oauth failed: %+v %v", p, err)
	}
	if _, err := eng.VerifyBearerToken("Bearer "+access, "https://my.domain/jjonku/personal"); err == nil {
		t.Fatalf("expected audience/resource mismatch between work and personal profiles")
	}
}

func checkRefreshReplay(t *testing.T, eng *auth.Engine, clientID, refresh string) {
	t.Helper()
	// 6. Refresh token rotation & replay detection revokes family.
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
		"client_id":     {clientID},
	}
	recRef1 := httptest.NewRecorder()
	reqRef1 := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refForm.Encode()))
	reqRef1.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	eng.ServeToken(recRef1, reqRef1)
	if recRef1.Code != http.StatusOK {
		t.Fatalf("refresh 1 failed: %d %s", recRef1.Code, recRef1.Body.String())
	}
	var refResp struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(recRef1.Body.Bytes(), &refResp)

	// Replaying old refresh token revokes the new access token too!
	recReplay := httptest.NewRecorder()
	reqReplay := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refForm.Encode()))
	reqReplay.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	eng.ServeToken(recReplay, reqReplay)
	if recReplay.Code != http.StatusBadRequest {
		t.Fatalf("expected replay rejection, got %d", recReplay.Code)
	}
	if _, err := eng.VerifyBearerToken("Bearer "+refResp.AccessToken, "https://my.domain/jjonku/work"); err == nil {
		t.Fatalf("expected rotated access token to be revoked after refresh replay")
	}
}
