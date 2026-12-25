package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	maxOAuthBodyBytes = 64 * 1024
	dcrLimitPerWindow = 20
	dcrWindowDuration = 5 * time.Minute
)

var allowedHTTPSRedirectHosts = map[string]struct{}{
	// Google / Gemini Web
	"oauth-redirect.googleusercontent.com":         {},
	"oauth-redirect-sandbox.googleusercontent.com": {},
	"oauth-redirect-test.googleusercontent.com":    {},
	"vertexaisearch.cloud.google.com":              {},
	"gemini.google.com":                            {},
	"aistudio.google.com":                          {},
	// OpenAI / ChatGPT Web
	"chatgpt.com":         {},
	"chat.openai.com":     {},
	"platform.openai.com": {},
}

// ServeProtectedResource implements RFC 9728 OAuth 2.0 Protected Resource Metadata.
func (e *Engine) ServeProtectedResource(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		writeOAuthJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
		return
	}
	base := e.effectiveBase(r)
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"resource":                 base + "/mcp",
		"authorization_servers":    []string{base},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         []string{"mcp:tools", "offline_access"},
	})
}

// ServeAuthServerMetadata implements RFC 8414 OAuth 2.0 Authorization Server Metadata.
func (e *Engine) ServeAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		writeOAuthJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
		return
	}
	base := e.effectiveBase(r)
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"issuer":                                base,
		"authorization_endpoint":                base + "/oauth/authorize",
		"token_endpoint":                        base + "/oauth/token",
		"registration_endpoint":                 base + "/oauth/register",
		"revocation_endpoint":                   base + "/oauth/revoke",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
		"scopes_supported":                      []string{"mcp:tools", "offline_access"},
	})
}

// ServeRegister implements RFC 7591 Dynamic Client Registration (public or confidential).
func (e *Engine) ServeRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		writeOAuthJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
		return
	}

	e.mu.Lock()
	now := e.now().UTC()
	if !e.allowDCRLocked(e.clientKey(r), now) {
		e.mu.Unlock()
		writeOAuthJSON(w, http.StatusTooManyRequests, map[string]string{
			"error":             "too_many_requests",
			"error_description": "dynamic client registration rate limit exceeded",
		})
		return
	}
	e.mu.Unlock()

	body, err := io.ReadAll(io.LimitReader(r.Body, maxOAuthBodyBytes+1))
	if err != nil || int64(len(body)) > maxOAuthBodyBytes {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
		return
	}
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 16 {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{
			"error":             "invalid_redirect_uri",
			"error_description": "between 1 and 16 redirect_uris are required",
		})
		return
	}

	authMethod := strings.TrimSpace(req.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = "none"
	}
	switch authMethod {
	case "none", "client_secret_post", "client_secret_basic":
	default:
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
		return
	}

	e.registerClient(w, &ClientRecord{
		ClientName:              strings.TrimSpace(req.ClientName),
		RedirectURIs:            req.RedirectURIs,
		TokenEndpointAuthMethod: authMethod,
		CreatedAt:               now,
		LastUsedAt:              now,
	})
}

func (e *Engine) registerClient(w http.ResponseWriter, rec *ClientRecord) {
	e.mu.Lock()
	defer e.mu.Unlock()

	for _, uri := range rec.RedirectURIs {
		if err := e.validateRedirectURILocked(uri); err != nil {
			writeOAuthJSON(w, http.StatusBadRequest, map[string]string{
				"error":             "invalid_redirect_uri",
				"error_description": err.Error(),
			})
			return
		}
	}

	if len(e.state.Clients) >= maxClients {
		if !e.evictIdleClientLocked(rec.CreatedAt) {
			writeOAuthJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":             "server_error",
				"error_description": "maximum active client registrations reached",
			})
			return
		}
	}

	clientID, err := randomPrefixedToken("wjc_", 16)
	if err != nil {
		writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	var clientSecret string
	if rec.TokenEndpointAuthMethod != "none" {
		clientSecret, err = randomPrefixedToken(PrefixClientSecret, 24)
		if err != nil {
			writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
			return
		}
		rec.ClientSecretHash = sha256Hex(clientSecret)
	}

	rec.ClientID = clientID
	e.state.Clients[clientID] = rec
	if err := e.saveLocked(); err != nil {
		delete(e.state.Clients, clientID)
		writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}

	resp := map[string]any{
		"client_id":                  rec.ClientID,
		"client_name":                rec.ClientName,
		"redirect_uris":              rec.RedirectURIs,
		"token_endpoint_auth_method": rec.TokenEndpointAuthMethod,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	}
	if clientSecret != "" {
		resp["client_secret"] = clientSecret
		resp["client_secret_expires_at"] = 0
	}
	writeOAuthJSON(w, http.StatusCreated, resp)
}

// ServeAuthorize handles GET consent page rendering and POST approval key submission.
func (e *Engine) ServeAuthorize(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		e.handleAuthorizeGET(w, r)
	case http.MethodPost:
		e.handleAuthorizePOST(w, r)
	default:
		w.Header().Set("Allow", "GET, POST, OPTIONS")
		writeOAuthJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
	}
}

func (e *Engine) handleAuthorizeGET(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID := strings.TrimSpace(q.Get("client_id"))
	requestedURI := strings.TrimSpace(q.Get("redirect_uri"))
	responseType := strings.TrimSpace(q.Get("response_type"))
	codeChallenge := strings.TrimSpace(q.Get("code_challenge"))
	challengeMethod := strings.TrimSpace(q.Get("code_challenge_method"))
	state := q.Get("state")
	resource := strings.TrimSpace(q.Get("resource"))
	scopeRaw := strings.TrimSpace(q.Get("scope"))

	if len(state) > maxStateBytes {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "error_description": "state exceeds 16 KiB limit"})
		return
	}

	e.mu.Lock()
	client := e.state.Clients[clientID]
	redirectURI, registered := client.registeredRedirect(requestedURI)
	if !registered {
		e.mu.Unlock()
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client", "error_description": "unknown client_id or unregistered redirect_uri"})
		return
	}
	if responseType != "code" {
		e.mu.Unlock()
		redirectOAuthError(w, r, redirectURI, "unsupported_response_type", "only response_type=code is supported", state)
		return
	}
	if challengeMethod != "S256" || !isValidPKCEChallenge(codeChallenge) {
		e.mu.Unlock()
		redirectOAuthError(w, r, redirectURI, "invalid_request", "PKCE S256 code_challenge is required", state)
		return
	}
	scopes, err := parseScopes(scopeRaw)
	if err != nil {
		e.mu.Unlock()
		redirectOAuthError(w, r, redirectURI, "invalid_scope", err.Error(), state)
		return
	}

	now := e.now().UTC()
	e.pruneConsentsLocked(now)
	csrfToken, err := randomPrefixedToken("wjf_", 24)
	if err != nil {
		e.mu.Unlock()
		writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	e.consents[csrfToken] = &consentChallenge{
		ClientID:      clientID,
		RedirectURI:   redirectURI,
		CodeChallenge: codeChallenge,
		State:         state,
		Resource:      resource,
		Scopes:        scopes,
		ExpiresAt:     now.Add(consentTTL),
	}
	clientLabel := client.ClientName
	if clientLabel == "" {
		clientLabel = client.ClientID
	}
	profile := e.profile
	e.mu.Unlock()

	renderConsentHTML(w, profile, clientLabel, consentFormActionPath(r), csrfToken, "")
}

func (e *Engine) handleAuthorizePOST(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxOAuthBodyBytes)
	if err := r.ParseForm(); err != nil {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	csrfToken := strings.TrimSpace(r.FormValue("csrf_token"))
	action := strings.TrimSpace(r.FormValue("action"))
	keyInput := strings.TrimSpace(r.FormValue("approval_key"))

	e.mu.Lock()
	now := e.now().UTC()
	ch, ok := e.consents[csrfToken]
	if !ok || !now.Before(ch.ExpiresAt) {
		delete(e.consents, csrfToken)
		e.mu.Unlock()
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "error_description": "expired or invalid consent session"})
		return
	}

	if action == "deny" {
		delete(e.consents, csrfToken)
		e.mu.Unlock()
		redirectOAuthError(w, r, ch.RedirectURI, "access_denied", "user denied authorization", ch.State)
		return
	}

	expectedKey := e.state.ApproveKey
	if e.cfg.StaticKey != "" {
		expectedKey = e.cfg.StaticKey
	}
	if !constantTimeHashEqual(keyInput, expectedKey) {
		profile := e.profile
		clientLabel := ch.ClientID
		if cl, exists := e.state.Clients[ch.ClientID]; exists && cl.ClientName != "" {
			clientLabel = cl.ClientName
		}
		e.mu.Unlock()
		renderConsentHTML(w, profile, clientLabel, consentFormActionPath(r), csrfToken, "Invalid approval key.")
		return
	}

	delete(e.consents, csrfToken)
	code, err := randomPrefixedToken("wjcode_", 24)
	if err != nil {
		e.mu.Unlock()
		writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	e.authCodes[sha256Hex(code)] = &authCodeRecord{
		ClientID:      ch.ClientID,
		RedirectURI:   ch.RedirectURI,
		CodeChallenge: ch.CodeChallenge,
		Resource:      ch.Resource,
		Scopes:        append([]string(nil), ch.Scopes...),
		ExpiresAt:     now.Add(authCodeTTL),
	}
	e.mu.Unlock()

	u, err := url.Parse(ch.RedirectURI)
	if err != nil {
		writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	q := u.Query()
	q.Set("code", code)
	if ch.State != "" {
		q.Set("state", ch.State)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// ServeToken implements RFC 6749 + RFC 7636 PKCE S256 token issuance and refresh rotation.
func (e *Engine) ServeToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		writeOAuthJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOAuthBodyBytes)
	if err := r.ParseForm(); err != nil {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}

	grantType := strings.TrimSpace(r.FormValue("grant_type"))
	switch grantType {
	case "authorization_code":
		e.handleAuthCodeGrant(w, r)
	case "refresh_token":
		e.handleRefreshGrant(w, r)
	default:
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
	}
}

func (e *Engine) handleAuthCodeGrant(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.FormValue("code"))
	redirectURI := strings.TrimSpace(r.FormValue("redirect_uri"))
	verifier := strings.TrimSpace(r.FormValue("code_verifier"))
	resource := strings.TrimSpace(r.FormValue("resource"))

	e.mu.Lock()
	defer e.mu.Unlock()

	client, errCode := e.authenticateClientLocked(r)
	if errCode != "" {
		writeOAuthJSON(w, http.StatusUnauthorized, map[string]string{"error": errCode})
		return
	}

	codeHash := sha256Hex(code)
	rec, ok := e.authCodes[codeHash]
	delete(e.authCodes, codeHash) // single-use regardless of downstream validation
	now := e.now().UTC()
	if !ok || !now.Before(rec.ExpiresAt) || rec.ClientID != client.ClientID || rec.RedirectURI != redirectURI {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	if !verifyPKCES256(verifier, rec.CodeChallenge) {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "PKCE verification failed"})
		return
	}
	if resource == "" {
		resource = rec.Resource
	}
	if rec.Resource != "" && normalizeResourceURL(resource) != normalizeResourceURL(rec.Resource) {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_target"})
		return
	}

	e.issueTokenPairLocked(w, client, rec.Scopes, resource, "", now)
}

func (e *Engine) handleRefreshGrant(w http.ResponseWriter, r *http.Request) {
	refreshTok := strings.TrimSpace(r.FormValue("refresh_token"))
	if refreshTok == "" {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	client, errCode := e.authenticateClientLocked(r)
	if errCode != "" {
		writeOAuthJSON(w, http.StatusUnauthorized, map[string]string{"error": errCode})
		return
	}

	now := e.now().UTC()
	rHash := sha256Hex(refreshTok)
	rec, ok := e.state.RefreshTokens[rHash]
	if !ok || rec.ClientID != client.ClientID || !now.Before(rec.ExpiresAt) {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	if rec.Rotated || rec.Revoked {
		// Refresh token reuse detected: revoke entire family.
		e.revokeFamilyLocked(rec.FamilyID, now)
		_ = e.saveLocked()
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "refresh token reuse detected"})
		return
	}
	if _, famRevoked := e.state.RevokedFamilies[rec.FamilyID]; famRevoked {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}

	rec.Rotated = true
	var pairedPrev bool
	var pairedRec *TokenRecord
	if rec.PairedAccessH != "" {
		if p, exists := e.state.AccessTokens[rec.PairedAccessH]; exists {
			pairedRec = p
			pairedPrev = p.Revoked
			p.Revoked = true
		}
	}

	if !e.issueTokenPairLocked(w, client, rec.Scopes, rec.Resource, rec.FamilyID, now) {
		rec.Rotated = false
		if pairedRec != nil {
			pairedRec.Revoked = pairedPrev
		}
	}
}

func (e *Engine) issueTokenPairLocked(w http.ResponseWriter, client *ClientRecord, scopes []string, resource, familyID string, now time.Time) bool {
	if familyID == "" {
		fid, err := randomPrefixedToken("fam_", 12)
		if err != nil {
			writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
			return false
		}
		familyID = fid
	}
	accessTok, err := randomPrefixedToken(PrefixAccessToken, 32)
	if err != nil {
		writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return false
	}
	refreshTok, err := randomPrefixedToken(PrefixRefreshToken, 32)
	if err != nil {
		writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return false
	}

	aHash := sha256Hex(accessTok)
	rHash := sha256Hex(refreshTok)
	e.state.AccessTokens[aHash] = &TokenRecord{
		ClientID:  client.ClientID,
		Scopes:    append([]string(nil), scopes...),
		Resource:  resource,
		FamilyID:  familyID,
		IssuedAt:  now,
		ExpiresAt: now.Add(defaultAccessTTL),
	}
	e.state.RefreshTokens[rHash] = &RefreshRecord{
		ClientID:      client.ClientID,
		Scopes:        append([]string(nil), scopes...),
		Resource:      resource,
		FamilyID:      familyID,
		PairedAccessH: aHash,
		IssuedAt:      now,
		ExpiresAt:     now.Add(defaultRefreshTTL),
	}
	client.LastUsedAt = now

	if err := e.saveLocked(); err != nil {
		delete(e.state.AccessTokens, aHash)
		delete(e.state.RefreshTokens, rHash)
		writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return false
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"access_token":  accessTok,
		"token_type":    "Bearer",
		"expires_in":    int(defaultAccessTTL.Seconds()),
		"refresh_token": refreshTok,
		"scope":         strings.Join(scopes, " "),
	})
	return true
}

// ServeRevoke implements RFC 7009 client-authenticated token revocation.
func (e *Engine) ServeRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		writeOAuthJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOAuthBodyBytes)
	if err := r.ParseForm(); err != nil {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	tok := strings.TrimSpace(r.FormValue("token"))
	if tok == "" {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	client, errCode := e.authenticateClientLocked(r)
	if errCode != "" {
		writeOAuthJSON(w, http.StatusUnauthorized, map[string]string{"error": errCode})
		return
	}

	h := sha256Hex(tok)
	now := e.now().UTC()
	changed := false
	if aRec, ok := e.state.AccessTokens[h]; ok && aRec.ClientID == client.ClientID {
		e.revokeFamilyLocked(aRec.FamilyID, now)
		aRec.Revoked = true
		changed = true
	}
	if rRec, ok := e.state.RefreshTokens[h]; ok && rRec.ClientID == client.ClientID {
		e.revokeFamilyLocked(rRec.FamilyID, now)
		rRec.Revoked = true
		changed = true
	}
	if changed {
		if err := e.saveLocked(); err != nil {
			writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (e *Engine) authenticateClientLocked(r *http.Request) (*ClientRecord, string) {
	basicID, basicSecret, hasBasic := r.BasicAuth()
	formID := strings.TrimSpace(r.FormValue("client_id"))
	formSecret := strings.TrimSpace(r.FormValue("client_secret"))

	clientID := formID
	if hasBasic {
		if formID != "" && formID != basicID {
			return nil, "invalid_client"
		}
		clientID = basicID
	}
	if clientID == "" {
		return nil, "invalid_client"
	}
	client, ok := e.state.Clients[clientID]
	if !ok || !client.acceptsCredentials(basicSecret, formSecret, hasBasic) {
		return nil, "invalid_client"
	}
	return client, ""
}

func (c *ClientRecord) acceptsCredentials(basicSecret, formSecret string, hasBasic bool) bool {
	switch c.TokenEndpointAuthMethod {
	case "none":
		return !hasBasic && formSecret == ""
	case "client_secret_basic":
		return hasBasic && formSecret == "" && constantTimeHashEqual(sha256Hex(basicSecret), c.ClientSecretHash)
	case "client_secret_post":
		return !hasBasic && formSecret != "" && constantTimeHashEqual(sha256Hex(formSecret), c.ClientSecretHash)
	default:
		return false
	}
}

func (e *Engine) revokeFamilyLocked(familyID string, now time.Time) {
	if familyID == "" {
		return
	}
	e.state.RevokedFamilies[familyID] = now
	for _, a := range e.state.AccessTokens {
		if a.FamilyID == familyID {
			a.Revoked = true
		}
	}
	for _, r := range e.state.RefreshTokens {
		if r.FamilyID == familyID {
			r.Revoked = true
		}
	}
}

func (e *Engine) validateRedirectURILocked(raw string) error {
	if len(raw) == 0 || len(raw) > 2048 {
		return fmt.Errorf("redirect_uri length invalid")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Fragment != "" {
		return fmt.Errorf("malformed redirect_uri %q", raw)
	}
	host := strings.ToLower(u.Hostname())
	switch strings.ToLower(u.Scheme) {
	case "http":
		if host == "127.0.0.1" || host == "localhost" || host == "::1" {
			return nil
		}
		return fmt.Errorf("http redirect_uri must target loopback, got %q", host)
	case "https":
		if _, ok := allowedHTTPSRedirectHosts[host]; ok {
			return nil
		}
		if _, ok := e.extraRedirectHosts[host]; ok {
			return nil
		}
		return fmt.Errorf("https redirect_uri host %q is not in allowlist", host)
	default:
		return fmt.Errorf("unsupported redirect_uri scheme %q", u.Scheme)
	}
}

// signedInLocked returns the clients that have a token which works.
func (e *Engine) signedInLocked(now time.Time) map[string]struct{} {
	activeClients := make(map[string]struct{})
	for _, a := range e.state.AccessTokens {
		if !a.Revoked && now.Before(a.ExpiresAt) {
			activeClients[a.ClientID] = struct{}{}
		}
	}
	for _, r := range e.state.RefreshTokens {
		if !r.Revoked && !r.Rotated && now.Before(r.ExpiresAt) {
			activeClients[r.ClientID] = struct{}{}
		}
	}
	return activeClients
}

func (e *Engine) evictIdleClientLocked(now time.Time) bool {
	activeClients := e.signedInLocked(now)
	var victimID string
	var oldest time.Time
	for id, cl := range e.state.Clients {
		if _, active := activeClients[id]; active {
			continue
		}
		if victimID == "" || cl.LastUsedAt.Before(oldest) {
			victimID = id
			oldest = cl.LastUsedAt
		}
	}
	if victimID == "" {
		return false
	}
	delete(e.state.Clients, victimID)
	return true
}

func (e *Engine) allowDCRLocked(key string, now time.Time) bool {
	cutoff := now.Add(-dcrWindowDuration)
	prev := e.dcrWindow[key]
	kept := prev[:0]
	for _, ts := range prev {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= dcrLimitPerWindow {
		e.dcrWindow[key] = kept
		return false
	}
	e.dcrWindow[key] = append(kept, now)
	return true
}

func (e *Engine) clientKey(r *http.Request) string {
	if e.trustProxy {
		if v := strings.TrimSpace(r.Header.Get("Cf-Connecting-Ip")); v != "" {
			return "cf:" + v
		}
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			first, _, _ := strings.Cut(xff, ",")
			if ip := strings.TrimSpace(first); ip != "" {
				return "xff:" + ip
			}
		}
		if v := strings.TrimSpace(r.Header.Get("X-Real-Ip")); v != "" {
			return "xri:" + v
		}
	}
	if r.RemoteAddr != "" {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
			return "ip:" + host
		}
		return "ip:" + r.RemoteAddr
	}
	return "global"
}

func (e *Engine) pruneConsentsLocked(now time.Time) {
	for k, ch := range e.consents {
		if !now.Before(ch.ExpiresAt) {
			delete(e.consents, k)
		}
	}
	for len(e.consents) >= maxConsentTokens {
		var oldestKey string
		var oldestExp time.Time
		for k, ch := range e.consents {
			if oldestKey == "" || ch.ExpiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = ch.ExpiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(e.consents, oldestKey)
	}
}

func (e *Engine) effectiveBase(r *http.Request) string {
	if b := e.PublicBaseURL(); b != "" {
		return b
	}
	if r == nil || r.Host == "" {
		return ""
	}
	scheme := "http"
	if r.TLS != nil || (e.trustProxy && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")) {
		scheme = "https"
	}
	return normalizeBaseURL(scheme + "://" + r.Host)
}

func verifyPKCES256(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	for i := 0; i < len(verifier); i++ {
		c := verifier[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~') {
			return false
		}
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return constantTimeHashEqual(computed, challenge)
}

func isValidPKCEChallenge(s string) bool {
	if len(s) < 43 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func parseScopes(raw string) ([]string, error) {
	if raw == "" {
		return []string{"mcp:tools"}, nil
	}
	if len(raw) > 256 {
		return nil, fmt.Errorf("scope string too long")
	}
	fields := strings.Fields(raw)
	if len(fields) > 8 {
		return nil, fmt.Errorf("too many scope tokens")
	}
	allowed := map[string]bool{"mcp:tools": true, "offline_access": true}
	out := make([]string, 0, len(fields))
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		if !allowed[f] {
			return nil, fmt.Errorf("unsupported scope %q", f)
		}
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out, nil
}

func (c *ClientRecord) registeredRedirect(requested string) (string, bool) {
	if c == nil {
		return "", false
	}
	i := slices.Index(c.RedirectURIs, requested)
	if i < 0 {
		return "", false
	}
	return c.RedirectURIs[i], true
}

func redirectOAuthError(w http.ResponseWriter, r *http.Request, redirectURI, code, desc, state string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": code, "error_description": desc})
		return
	}
	q := u.Query()
	q.Set("error", code)
	if desc != "" {
		q.Set("error_description", desc)
	}
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func consentFormActionPath(r *http.Request) string {
	if r != nil && r.URL != nil {
		p := r.URL.Path
		if strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//") && !strings.ContainsAny(p, "\r\n\\") {
			return p
		}
	}
	return "/oauth/authorize"
}

func renderConsentHTML(w http.ResponseWriter, profile, clientLabel, actionPath, csrfToken, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	// Omit form-action intentionally: browsers apply CSP3 form-action across
	// post-submit 302 redirect chains, which blocks external OAuth callbacks
	// (e.g. oauth-redirect.googleusercontent.com -> gemini.google.com, chatgpt.com).
	// Form submission target is pinned via explicit relative action + base-uri 'none',
	// and redirect targets are strictly allowlisted server-side.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")

	errBlock := ""
	if errMsg != "" {
		w.WriteHeader(http.StatusForbidden)
		errBlock = `<p class="err" role="alert">` + html.EscapeString(errMsg) + ` Check the profile and try again.</p>`
	} else {
		w.WriteHeader(http.StatusOK)
	}
	_, _ = fmt.Fprintf(w, consentPageHTML,
		html.EscapeString(clientLabel),
		html.EscapeString(profile),
		html.EscapeString(actionPath),
		html.EscapeString(csrfToken),
		errBlock,
		errMsg != "",
	)
}

const consentPageHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Authorize WebJjonku</title>
<style>
:root{--ink:#111;--paper:#fff;--rule:#ddd;--error:#b00020;--space:.5rem;--radius:.5rem}
*{box-sizing:border-box}
body{margin:0;padding:clamp(1rem,8vh,4rem) 1rem;font:1rem/1.5 "Segoe UI",Helvetica,Arial,sans-serif;color:var(--ink);background:var(--paper)}
main{max-width:28rem;margin:auto;overflow-wrap:anywhere}
h1{font-size:1.75rem;line-height:1.15;letter-spacing:-.025em;margin:var(--space) 0 1rem}
p,dl,dd{margin:0}
.brand{font-weight:700;font-size:.875rem}
dl{display:grid;grid-template-columns:auto 1fr;gap:var(--space) 1rem;padding:1rem 0;border-block:1px solid var(--rule);margin:1.5rem 0}
dd{font-weight:600;min-width:0}
label{display:block;font-weight:600}
#key-help{margin:var(--space) 0;font-size:.9375rem}
.err{margin-top:var(--space);color:var(--error);font-weight:600}
code{white-space:nowrap;font-size:.875em}
input,button{min-height:2.75rem;border:1px solid var(--ink);border-radius:var(--radius);padding:.75rem;font:inherit;background:var(--paper);color:var(--ink)}
input{width:100%%;min-width:0}
input[aria-invalid=true]{border:2px solid var(--error)}
.row{display:flex;flex-wrap:wrap;gap:.75rem;margin-top:1.5rem}
button{flex:1 1 6rem;cursor:pointer;font-weight:600}
.approve{background:var(--ink);color:var(--paper)}
:focus-visible{outline:3px solid var(--ink);outline-offset:3px}
@media (hover:hover){button:hover{text-decoration:underline;text-underline-offset:.2em}}
</style>
</head>
<body>
<main>
<p class="brand">WebJjonku &middot; MCP</p>
<h1>Allow workspace access?</h1>
<p>This client will be able to use the tools enabled for this profile. If you don&rsquo;t recognize it, choose Deny.</p>
<dl>
<dt>Client</dt><dd>%s</dd>
<dt>Profile</dt><dd>%s</dd>
</dl>
<form method="POST" action="%s">
<input type="hidden" name="csrf_token" value="%s">
<label for="key">Approval key</label>
<div id="key-help">
<p>Copy the OAuth key from the terminal running <code>webjjonku up</code> for this profile.</p>
%s
</div>
<input id="key" name="approval_key" type="password" autocomplete="off" required aria-describedby="key-help" aria-invalid="%t">
<div class="row">
<button class="approve" type="submit" name="action" value="approve">Approve</button>
<button type="submit" name="action" value="deny" formnovalidate>Deny</button>
</div>
</form>
</main>
</body>
</html>`

func writeOAuthJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"server_error"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
