package auth

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/secretshield"
)

const (
	StateFileName = "auth.json"

	PrefixMagicKey     = "wjm_"
	PrefixBearerKey    = "wjb_"
	PrefixApproveKey   = "wjk_"
	PrefixAccessToken  = "wja_"
	PrefixRefreshToken = "wjr_"
	PrefixClientSecret = "wjsec_"

	defaultAccessTTL  = time.Hour
	defaultRefreshTTL = 30 * 24 * time.Hour
	authCodeTTL       = 5 * time.Minute
	consentTTL        = 10 * time.Minute
	maxClients        = 64
	maxConsentTokens  = 64
	maxStateBytes     = 16 * 1024
)

var (
	ErrMissingToken   = errors.New("missing bearer token")
	ErrInvalidToken   = errors.New("invalid or expired bearer token")
	ErrStaticKeyBound = errors.New("cannot rotate keys while auth.staticKey is configured")
)

// Principal identifies an authenticated caller on /mcp or /m/<key>/mcp.
type Principal struct {
	Kind     string
	ClientID string
	Scopes   []string
}

// Options configures an auth Engine.
type Options struct {
	ConfigDir     string
	Profile       string
	PublicBaseURL string
	AuthConfig    config.AuthConfig
	TrustProxy    bool
	Now           func() time.Time
}

// Status summarizes non-secret auth state for status/CLI display.
type Status struct {
	Profile          string `json:"profile"`
	MagicLinkEnabled bool   `json:"magicLinkEnabled"`
	BearerEnabled    bool   `json:"bearerEnabled"`
	OAuthEnabled     bool   `json:"oauthEnabled"`
	UsingStaticKey   bool   `json:"usingStaticKey"`
	ActiveClients    int    `json:"activeClients"`   // registered, also after a sign-out
	SignedInClients  int    `json:"signedInClients"` // with a token that works
	ActiveTokens     int    `json:"activeTokens"`
	MagicURL         string `json:"magicUrl,omitempty"`
	MCPURL           string `json:"mcpUrl,omitempty"`
}

// ClientRecord stores a dynamically registered OAuth 2.1 client.
type ClientRecord struct {
	ClientID                string    `json:"clientId"`
	ClientName              string    `json:"clientName,omitempty"`
	ClientSecretHash        string    `json:"clientSecretHash,omitempty"`
	RedirectURIs            []string  `json:"redirectUris"`
	TokenEndpointAuthMethod string    `json:"tokenEndpointAuthMethod"`
	CreatedAt               time.Time `json:"createdAt"`
	LastUsedAt              time.Time `json:"lastUsedAt"`
}

// TokenRecord stores an issued OAuth access token by SHA-256 hash.
type TokenRecord struct {
	ClientID  string    `json:"clientId"`
	Scopes    []string  `json:"scopes"`
	Resource  string    `json:"resource,omitempty"`
	FamilyID  string    `json:"familyId,omitempty"`
	IssuedAt  time.Time `json:"issuedAt"`
	ExpiresAt time.Time `json:"expiresAt"`
	Revoked   bool      `json:"revoked,omitempty"`
}

// RefreshRecord stores a rotating OAuth refresh token by SHA-256 hash.
type RefreshRecord struct {
	ClientID      string    `json:"clientId"`
	Scopes        []string  `json:"scopes"`
	Resource      string    `json:"resource,omitempty"`
	FamilyID      string    `json:"familyId"`
	PairedAccessH string    `json:"pairedAccessHash,omitempty"`
	IssuedAt      time.Time `json:"issuedAt"`
	ExpiresAt     time.Time `json:"expiresAt"`
	Rotated       bool      `json:"rotated,omitempty"`
	Revoked       bool      `json:"revoked,omitempty"`
}

type authCodeRecord struct {
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	Resource      string
	Scopes        []string
	ExpiresAt     time.Time
}

type consentChallenge struct {
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	State         string
	Resource      string
	Scopes        []string
	ExpiresAt     time.Time
}

type persistedState struct {
	Version         int                       `json:"version"`
	MagicKey        string                    `json:"magicKey"`
	BearerKey       string                    `json:"bearerKey"`
	ApproveKey      string                    `json:"approveKey"`
	Clients         map[string]*ClientRecord  `json:"clients,omitempty"`
	AccessTokens    map[string]*TokenRecord   `json:"accessTokens,omitempty"`
	RefreshTokens   map[string]*RefreshRecord `json:"refreshTokens,omitempty"`
	RevokedFamilies map[string]time.Time      `json:"revokedFamilies,omitempty"`
}

func (s *persistedState) initCollections() {
	if s.Clients == nil {
		s.Clients = make(map[string]*ClientRecord)
	}
	if s.AccessTokens == nil {
		s.AccessTokens = make(map[string]*TokenRecord)
	}
	if s.RefreshTokens == nil {
		s.RefreshTokens = make(map[string]*RefreshRecord)
	}
	if s.RevokedFamilies == nil {
		s.RevokedFamilies = make(map[string]time.Time)
	}
}

// Engine manages persistent Magic Link keys, Bearer tokens, and lightweight
// scrypt-free OAuth 2.1 for a single profile.
type Engine struct {
	mu                 sync.Mutex
	configDir          string
	profile            string
	publicBaseURL      string
	cfg                config.AuthConfig
	trustProxy         bool
	extraRedirectHosts map[string]struct{}
	now                func() time.Time

	state         persistedState
	authCodes     map[string]*authCodeRecord
	consents      map[string]*consentChallenge
	registeredDyn []string
	dcrWindow     map[string][]time.Time
}

// NewEngine loads or initializes auth.json under opts.ConfigDir and registers
// active secrets with secretshield so keys can never leak in outputs or logs.
func NewEngine(opts Options) (*Engine, error) {
	if strings.TrimSpace(opts.ConfigDir) == "" {
		return nil, errors.New("auth configDir is required")
	}
	cfg := opts.AuthConfig
	if !cfg.MagicLinkEnabled && !cfg.BearerEnabled && !cfg.OAuthEnabled {
		cfg.MagicLinkEnabled = true
	}
	cfg.StaticKey = strings.TrimSpace(cfg.StaticKey)
	if cfg.StaticKey != "" {
		if len(cfg.StaticKey) < config.MinStaticKeyBytes {
			return nil, fmt.Errorf("auth.staticKey must be at least %d bytes", config.MinStaticKeyBytes)
		}
		if strings.ContainsAny(cfg.StaticKey, "/?#\\ \t\r\n") {
			return nil, errors.New("auth.staticKey must not contain URL-reserved separators or whitespace")
		}
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	profile := strings.TrimSpace(opts.Profile)
	if profile == "" {
		profile = "default"
	}

	extraHosts := make(map[string]struct{}, len(cfg.ExtraRedirectHosts))
	for _, h := range cfg.ExtraRedirectHosts {
		hl := strings.ToLower(strings.TrimSpace(h))
		if hl != "" {
			extraHosts[hl] = struct{}{}
		}
	}

	e := &Engine{
		configDir:          opts.ConfigDir,
		profile:            profile,
		publicBaseURL:      normalizeBaseURL(opts.PublicBaseURL),
		cfg:                cfg,
		trustProxy:         opts.TrustProxy,
		extraRedirectHosts: extraHosts,
		now:                nowFn,
		authCodes:          make(map[string]*authCodeRecord),
		consents:           make(map[string]*consentChallenge),
		dcrWindow:          make(map[string][]time.Time),
	}

	if err := e.loadOrInitLocked(); err != nil {
		return nil, err
	}
	e.syncDynamicSecretsLocked()
	return e, nil
}

// Close unregisters dynamically registered secrets from secretshield.
func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range e.registeredDyn {
		secretshield.UnregisterDynamicSecret(s)
	}
	e.registeredDyn = nil
	return nil
}

// Config returns a copy of the active AuthConfig.
func (e *Engine) Config() config.AuthConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg
}

// PublicBaseURL returns the normalized external base URL (including basePath and profile prefix).
func (e *Engine) PublicBaseURL() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.publicBaseURL
}

// SetPublicBaseURL updates the normalized external base URL.
func (e *Engine) SetPublicBaseURL(baseURL string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.publicBaseURL = normalizeBaseURL(baseURL)
}

// MagicKey returns the active Magic Link key (StaticKey if configured, else persisted MagicKey).
func (e *Engine) MagicKey() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cfg.StaticKey != "" {
		return e.cfg.StaticKey
	}
	return e.state.MagicKey
}

// BearerKey returns the active static Bearer key (StaticKey if configured, else persisted BearerKey).
func (e *Engine) BearerKey() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cfg.StaticKey != "" {
		return e.cfg.StaticKey
	}
	return e.state.BearerKey
}

// ApproveKey returns the active OAuth consent approval key (StaticKey if configured, else persisted ApproveKey).
func (e *Engine) ApproveKey() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cfg.StaticKey != "" {
		return e.cfg.StaticKey
	}
	return e.state.ApproveKey
}

// MagicURL returns the full Magic Link MCP URL if Magic Link auth is enabled and PublicBaseURL is set.
func (e *Engine) MagicURL() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.cfg.MagicLinkEnabled || e.publicBaseURL == "" {
		return ""
	}
	key := e.state.MagicKey
	if e.cfg.StaticKey != "" {
		key = e.cfg.StaticKey
	}
	if key == "" {
		return ""
	}
	return e.publicBaseURL + "/m/" + key + "/mcp"
}

// MCPURL returns the standard /mcp URL for Bearer and OAuth clients.
func (e *Engine) MCPURL() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.publicBaseURL == "" {
		return ""
	}
	return e.publicBaseURL + "/mcp"
}

// Status returns an inspectable snapshot of current auth configuration and active counts.
func (e *Engine) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now().UTC()
	activeToks := 0
	for _, tok := range e.state.AccessTokens {
		if !tok.Revoked && now.Before(tok.ExpiresAt) {
			activeToks++
		}
	}
	st := Status{
		Profile:          e.profile,
		MagicLinkEnabled: e.cfg.MagicLinkEnabled,
		BearerEnabled:    e.cfg.BearerEnabled,
		OAuthEnabled:     e.cfg.OAuthEnabled,
		UsingStaticKey:   e.cfg.StaticKey != "",
		ActiveClients:    len(e.state.Clients),
		ActiveTokens:     activeToks,
	}
	if e.cfg.OAuthEnabled {
		st.SignedInClients = len(e.signedInLocked(now))
	}
	if e.publicBaseURL != "" {
		st.MCPURL = e.publicBaseURL + "/mcp"
		if e.cfg.MagicLinkEnabled {
			key := e.state.MagicKey
			if e.cfg.StaticKey != "" {
				key = e.cfg.StaticKey
			}
			if key != "" {
				st.MagicURL = e.publicBaseURL + "/m/" + key + "/mcp"
			}
		}
	}
	return st
}

// VerifyMagicKey checks candidate against the active Magic Link key in constant time.
func (e *Engine) VerifyMagicKey(candidate string) bool {
	if candidate == "" {
		return false
	}
	e.mu.Lock()
	enabled := e.cfg.MagicLinkEnabled
	expected := e.state.MagicKey
	if e.cfg.StaticKey != "" {
		expected = e.cfg.StaticKey
	}
	e.mu.Unlock()
	if !enabled || expected == "" {
		return false
	}
	return constantTimeHashEqual(candidate, expected)
}

// VerifyBearerToken validates an Authorization: Bearer header against either the
// static Bearer key (when BearerEnabled) or an issued OAuth access token (when OAuthEnabled).
func (e *Engine) VerifyBearerToken(authHeader, resourceBaseURL string) (*Principal, error) {
	token, ok := parseBearerHeader(authHeader)
	if !ok {
		return nil, ErrMissingToken
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.cfg.BearerEnabled {
		expected := e.state.BearerKey
		if e.cfg.StaticKey != "" {
			expected = e.cfg.StaticKey
		}
		if expected != "" && constantTimeHashEqual(token, expected) {
			return &Principal{Kind: "static_bearer", Scopes: []string{"mcp:tools"}}, nil
		}
	}

	if e.cfg.OAuthEnabled {
		h := sha256Hex(token)
		rec, exists := e.state.AccessTokens[h]
		if exists {
			now := e.now().UTC()
			if rec.Revoked || !now.Before(rec.ExpiresAt) {
				return nil, ErrInvalidToken
			}
			if rec.Resource != "" && resourceBaseURL != "" {
				expectedRes := normalizeBaseURL(resourceBaseURL) + "/mcp"
				if normalizeResourceURL(rec.Resource) != normalizeResourceURL(expectedRes) {
					return nil, ErrInvalidToken
				}
			}
			return &Principal{
				Kind:     "oauth",
				ClientID: rec.ClientID,
				Scopes:   append([]string(nil), rec.Scopes...),
			}, nil
		}
	}

	return nil, ErrInvalidToken
}

// RotateKeys generates fresh persistent Magic Link, Bearer, and OAuth approval keys.
// Returns ErrStaticKeyBound if auth.staticKey is configured.
func (e *Engine) RotateKeys() (magicKey, bearerKey, approveKey string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cfg.StaticKey != "" {
		return "", "", "", ErrStaticKeyBound
	}
	mk, err := randomPrefixedToken(PrefixMagicKey, 32)
	if err != nil {
		return "", "", "", err
	}
	bk, err := randomPrefixedToken(PrefixBearerKey, 32)
	if err != nil {
		return "", "", "", err
	}
	ak, err := randomPrefixedToken(PrefixApproveKey, 24)
	if err != nil {
		return "", "", "", err
	}

	prev := e.state
	e.state.MagicKey = mk
	e.state.BearerKey = bk
	e.state.ApproveKey = ak
	if err := e.saveLocked(); err != nil {
		e.state = prev
		return "", "", "", err
	}
	e.syncDynamicSecretsLocked()
	return mk, bk, ak, nil
}

// RevokeAll revokes all issued OAuth access/refresh tokens and clears pending auth codes.
func (e *Engine) RevokeAll() error {
	e.mu.Lock()
	defer e.mu.Unlock()

	prevAccess := e.state.AccessTokens
	prevRefresh := e.state.RefreshTokens
	prevFamilies := e.state.RevokedFamilies
	e.state.AccessTokens = make(map[string]*TokenRecord)
	e.state.RefreshTokens = make(map[string]*RefreshRecord)
	e.state.RevokedFamilies = make(map[string]time.Time)
	if err := e.saveLocked(); err != nil {
		e.state.AccessTokens = prevAccess
		e.state.RefreshTokens = prevRefresh
		e.state.RevokedFamilies = prevFamilies
		return err
	}
	e.authCodes = make(map[string]*authCodeRecord)
	e.consents = make(map[string]*consentChallenge)
	return nil
}

func (e *Engine) loadOrInitLocked() error {
	path := filepath.Join(e.configDir, StateFileName)
	data, err := os.ReadFile(path)
	switch {
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("read auth state %s: %w", path, err)
	case len(bytes.TrimSpace(data)) > 0:
		if err := json.Unmarshal(data, &e.state); err != nil {
			return fmt.Errorf("parse auth state %s: %w", path, err)
		}
	}

	e.state.initCollections()

	dirty := e.state.Version == 0
	if dirty {
		e.state.Version = 2
	}
	for _, key := range []struct {
		value  *string
		prefix string
		size   int
	}{
		{&e.state.MagicKey, PrefixMagicKey, 32},
		{&e.state.BearerKey, PrefixBearerKey, 32},
		{&e.state.ApproveKey, PrefixApproveKey, 24},
	} {
		if *key.value != "" {
			continue
		}
		token, err := randomPrefixedToken(key.prefix, key.size)
		if err != nil {
			return err
		}
		*key.value = token
		dirty = true
	}
	if dirty {
		return e.saveLocked()
	}
	return nil
}

func (e *Engine) saveLocked() error {
	if err := os.MkdirAll(e.configDir, 0o700); err != nil {
		return fmt.Errorf("create auth config dir: %w", err)
	}
	_ = os.Chmod(e.configDir, 0o700)

	target := filepath.Join(e.configDir, StateFileName)
	tmp, err := os.CreateTemp(e.configDir, ".auth-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp auth state: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	enc := jsontext.NewEncoder(tmp, jsontext.WithIndent("  "))
	if err := jsonv2.MarshalEncode(enc, &e.state, json.DefaultOptionsV1()); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write auth state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (e *Engine) syncDynamicSecretsLocked() {
	for _, old := range e.registeredDyn {
		secretshield.UnregisterDynamicSecret(old)
	}
	e.registeredDyn = nil
	candidates := []string{e.cfg.StaticKey, e.state.MagicKey, e.state.BearerKey, e.state.ApproveKey}
	for _, s := range candidates {
		if len(strings.TrimSpace(s)) >= 16 {
			secretshield.RegisterDynamicSecret(s)
			e.registeredDyn = append(e.registeredDyn, s)
		}
	}
}

func randomPrefixedToken(prefix string, rawBytes int) (string, error) {
	buf := make([]byte, rawBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random token: %w", err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func constantTimeHashEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func parseBearerHeader(header string) (string, bool) {
	h := strings.TrimSpace(header)
	if len(h) < 7 {
		return "", false
	}
	if !strings.EqualFold(h[:6], "Bearer") || (h[6] != ' ' && h[6] != '\t') {
		return "", false
	}
	tok := strings.TrimSpace(h[7:])
	if tok == "" || strings.ContainsAny(tok, " \t\r\n") {
		return "", false
	}
	return tok, true
}

func normalizeBaseURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func normalizeResourceURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}
