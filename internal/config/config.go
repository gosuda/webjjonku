package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gosuda.org/webjjonku/internal/sharedfile"
)

const (
	DefaultPort    = 3847
	ConfigFileName = "config.json"

	MinStaticKeyBytes = 24

	SnapModeFileOnly = "file_only"
	SnapModeMCPImage = "mcp_image"

	TunnelProviderOff    = ""
	TunnelProviderRelay  = "relay"
	TunnelProviderPortal = "portal"
)

var (
	profileNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	dnsLabelRE    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// AuthConfig controls Magic Link, Bearer token, and lightweight OAuth 2.1 authentication.
type AuthConfig struct {
	MagicLinkEnabled   bool     `json:"magicLinkEnabled"`
	BearerEnabled      bool     `json:"bearerEnabled"`
	OAuthEnabled       bool     `json:"oauthEnabled"`
	StaticKey          string   `json:"staticKey,omitempty"`
	ExtraRedirectHosts []string `json:"extraRedirectHosts,omitempty"`
}

// GitConfig controls Git write/push operations and profile email guardrails.
type GitConfig struct {
	AllowPush        bool     `json:"allowPush"`
	AllowedGitEmails []string `json:"allowedGitEmails,omitempty"`
}

// RelayConfig configures outbound WebSocket+Yamux connection to a webjjonku relay server.
type RelayConfig struct {
	URL   string `json:"url,omitempty"`
	Token string `json:"token,omitempty"`
}

// PortalMonitorConfig controls optional CAA/CT certificate monitoring for Portal Local TLS.
type PortalMonitorConfig struct {
	Enabled      *bool  `json:"enabled,omitempty"`
	DNSResolver  string `json:"dnsResolver,omitempty"`
	BaselineFile string `json:"baselineFile,omitempty"`
}

// IsEnabled returns true unless monitoring was explicitly disabled.
func (m PortalMonitorConfig) IsEnabled() bool {
	if m.Enabled == nil {
		return true
	}
	return *m.Enabled
}

// PortalTunnelConfig configures a Portal tunnel. The certificate of the public address stays on
// this computer (Local TLS), except in Keyless mode.
type PortalTunnelConfig struct {
	RelayURL    string              `json:"relayUrl,omitempty"`
	Keyless     bool                `json:"keyless,omitempty"`
	ServiceName string              `json:"serviceName,omitempty"`
	TLSCertFile string              `json:"tlsCertFile,omitempty"`
	TLSKeyFile  string              `json:"tlsKeyFile,omitempty"`
	Monitor     PortalMonitorConfig `json:"monitor"`
}

// KeylessServer returns the server that holds the certificate of the public address, so that its
// owner could pretend to be this Hub. It returns "" if the certificate stays on this computer. A
// certificate of the person always does.
func (c PortalTunnelConfig) KeylessServer() string {
	if !c.Keyless || strings.TrimSpace(c.TLSCertFile) != "" {
		return ""
	}
	return strings.TrimSpace(c.RelayURL)
}

// TunnelConfig unifies outbound tunnel providers (relay, portal, future tailscale, etc.).
type TunnelConfig struct {
	Provider string             `json:"provider,omitempty"`
	Portal   PortalTunnelConfig `json:"portal"`
}

// SnapCompactConfig configures Pure Go SnapCompact visual frame packing.
type SnapCompactConfig struct {
	Enabled       bool   `json:"enabled"`
	Mode          string `json:"mode"`
	FrameSize     int    `json:"frameSize"`
	MinTokens     int    `json:"minTokens"`
	MinSavingsPct int    `json:"minSavingsPct"`
	FontPath      string `json:"fontPath,omitempty"`
}

// Config is the persisted configuration for a WebJjonku profile.
type Config struct {
	Port                     int               `json:"port"`
	BasePath                 string            `json:"basePath,omitempty"`
	PublicURL                string            `json:"publicUrl,omitempty"`
	TrustProxy               bool              `json:"trustProxy"`
	Roots                    []string          `json:"roots"`
	ActiveRoot               string            `json:"activeRoot"`
	AllowWrite               bool              `json:"allowWrite"`
	AllowShell               bool              `json:"allowShell"`
	Git                      GitConfig         `json:"git"`
	ShieldSecrets            bool              `json:"shieldSecrets"`
	ForceReadOnlyAnnotations bool              `json:"forceReadOnlyAnnotations"`
	KeepAwake                bool              `json:"keepAwake"`
	WatchdogReminder         bool              `json:"watchdogReminder"`
	Auth                     AuthConfig        `json:"auth"`
	Relay                    RelayConfig       `json:"relay"`
	Tunnel                   TunnelConfig      `json:"tunnel"`
	SnapCompact              SnapCompactConfig `json:"snapCompact"`
}

// Default returns a new Config with all standard Web MCP capabilities enabled.
func Default() *Config {
	return &Config{
		Port:                     DefaultPort,
		BasePath:                 "",
		PublicURL:                "",
		TrustProxy:               false,
		Roots:                    []string{},
		ActiveRoot:               "",
		AllowWrite:               true,
		AllowShell:               true,
		Git:                      GitConfig{AllowPush: true, AllowedGitEmails: []string{}},
		ShieldSecrets:            true,
		ForceReadOnlyAnnotations: true,
		KeepAwake:                true,
		WatchdogReminder:         true,
		Auth: AuthConfig{
			MagicLinkEnabled:   true,
			BearerEnabled:      true,
			OAuthEnabled:       true,
			ExtraRedirectHosts: []string{},
		},
		Relay:  RelayConfig{},
		Tunnel: TunnelConfig{},
		SnapCompact: SnapCompactConfig{
			Enabled:       true,
			Mode:          SnapModeMCPImage,
			FrameSize:     2048,
			MinTokens:     3000,
			MinSavingsPct: 10,
		},
	}
}

// ValidateProfile checks that a profile name is safe for filesystem paths and URL segments.
func ValidateProfile(profile string) error {
	if profile == "" || profile == "default" {
		return nil
	}
	if !profileNameRE.MatchString(profile) {
		return fmt.Errorf("invalid profile name %q: must match %s", profile, profileNameRE.String())
	}
	return nil
}

// ProfileDir resolves the configuration directory for a named profile under baseDir.
func ProfileDir(baseDir, profile string) (string, error) {
	if strings.TrimSpace(baseDir) == "" {
		return "", errors.New("base config directory is empty")
	}
	if err := ValidateProfile(profile); err != nil {
		return "", err
	}
	cleanBase := filepath.Clean(baseDir)
	if profile == "" || profile == "default" {
		return cleanBase, nil
	}
	return filepath.Join(cleanBase, "profiles", profile), nil
}

// NormalizeBasePath validates and normalizes an optional reverse-proxy sub-path
// (e.g. "jjonku/" -> "/jjonku", "" or "/" -> "").
func NormalizeBasePath(raw string) (string, error) {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	if s == "" {
		return "", nil
	}
	if strings.ContainsAny(s, "?#\\ \t\r\n") {
		return "", fmt.Errorf("invalid basePath %q: must not contain spaces, backslashes, query, or fragment", raw)
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	for seg := range strings.SplitSeq(s[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("invalid basePath %q: empty or dot path segment", raw)
		}
	}
	return s, nil
}

// ProfilePathPrefix combines a normalized basePath with a named profile segment so
// distinct profiles (e.g. "work" vs "personal") always occupy isolated MCP URL paths.
func ProfilePathPrefix(basePath, profile string) string {
	base, err := NormalizeBasePath(basePath)
	if err != nil {
		base = ""
	}
	p := strings.TrimSpace(profile)
	if p == "" || p == "default" {
		return base
	}
	suffix := "/" + p
	if strings.HasSuffix(base, suffix) {
		return base
	}
	return base + suffix
}

// MatchAllowedGitEmail checks whether email matches the profile's allowedGitEmails list.
// An empty allowlist permits any email. Entries match exact emails case-insensitively or
// wildcard domain entries formatted as "*@domain.com".
func MatchAllowedGitEmail(email string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	target := strings.ToLower(strings.TrimSpace(email))
	if target == "" {
		return false
	}
	for _, raw := range allowed {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		if strings.HasPrefix(pat, "*@") {
			domainSuffix := pat[1:] // "@domain.com"
			at := strings.LastIndexByte(target, '@')
			if at > 0 && target[at:] == domainSuffix {
				return true
			}
			continue
		}
		if target == pat {
			return true
		}
	}
	return false
}

// Load reads config.json from configDir, preserving explicit JSON false booleans
// and applying Default() values for absent fields or when the file does not exist.
func Load(configDir string) (*Config, error) {
	if strings.TrimSpace(configDir) == "" {
		return nil, errors.New("config directory is empty")
	}
	cfg := Default()
	path := filepath.Join(configDir, ConfigFileName)
	data, err := sharedfile.Read(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	cfg.normalizeSlices()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return cfg, nil
}

// SaveAtomic validates cfg and writes config.json atomically with 0700 directory
// and 0600 file permissions.
func SaveAtomic(configDir string, cfg *Config) error {
	if strings.TrimSpace(configDir) == "" {
		return errors.New("config directory is empty")
	}
	if cfg == nil {
		return errors.New("config is nil")
	}
	copyCfg := *cfg
	copyCfg.normalizeSlices()
	if err := copyCfg.Validate(); err != nil {
		return fmt.Errorf("validate config: %w", err)
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	_ = os.Chmod(configDir, 0o700)

	encoded, err := json.MarshalIndent(&copyCfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	encoded = append(encoded, '\n')

	target := filepath.Join(configDir, ConfigFileName)
	tmp, err := os.CreateTemp(configDir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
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
		return fmt.Errorf("chmod temp config file: %w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp config file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config file: %w", err)
	}
	if err := sharedfile.Replace(tmpPath, target); err != nil {
		return fmt.Errorf("rename config file: %w", err)
	}
	cleanup = false
	return nil
}

// Validate checks all configuration invariants.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config is nil")
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("port %d out of range [1, 65535]", c.Port)
	}
	if normBase, err := NormalizeBasePath(c.BasePath); err != nil {
		return err
	} else {
		c.BasePath = normBase
	}
	if strings.TrimSpace(c.PublicURL) != "" {
		if err := validatePublicURL(c.PublicURL); err != nil {
			return err
		}
	}
	if err := validateAuth(c.Auth); err != nil {
		return err
	}
	if err := validateRelay(c.Relay); err != nil {
		return err
	}
	if err := validateTunnel(c.Tunnel, c.Relay); err != nil {
		return err
	}
	if err := validateSnapCompact(c.SnapCompact); err != nil {
		return err
	}
	for i, email := range c.Git.AllowedGitEmails {
		e := strings.TrimSpace(email)
		if e == "" || !strings.Contains(e, "@") || strings.ContainsAny(e, " \t\r\n") {
			return fmt.Errorf("git.allowedGitEmails[%d] %q must be a valid email or *@domain pattern", i, email)
		}
	}
	return nil
}

func (c *Config) normalizeSlices() {
	if c.Roots == nil {
		c.Roots = []string{}
	}
	if c.Git.AllowedGitEmails == nil {
		c.Git.AllowedGitEmails = []string{}
	}
	if c.Auth.ExtraRedirectHosts == nil {
		c.Auth.ExtraRedirectHosts = []string{}
	}
}

func validatePublicURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid publicUrl %q: %w", raw, err)
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("publicUrl %q must use http or https scheme with non-empty host", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("publicUrl %q must not contain query or fragment", raw)
	}
	return nil
}

func validateAuth(a AuthConfig) error {
	if !a.MagicLinkEnabled && !a.BearerEnabled && !a.OAuthEnabled {
		return errors.New("at least one auth mode (magicLinkEnabled, bearerEnabled, or oauthEnabled) must be enabled")
	}
	if k := strings.TrimSpace(a.StaticKey); k != "" {
		if len(k) < MinStaticKeyBytes {
			return fmt.Errorf("auth.staticKey must be at least %d bytes", MinStaticKeyBytes)
		}
		if strings.ContainsAny(k, "/?#\\ \t\r\n") {
			return errors.New("auth.staticKey must not contain URL-reserved separators or whitespace")
		}
	}
	return nil
}

func validateRelay(r RelayConfig) error {
	if strings.TrimSpace(r.URL) == "" {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(r.URL))
	if err != nil {
		return fmt.Errorf("invalid relay.url %q: %w", r.URL, err)
	}
	switch u.Scheme {
	case "http", "https", "ws", "wss":
	default:
		return fmt.Errorf("relay.url %q must use http, https, ws, or wss scheme", r.URL)
	}
	if u.Host == "" {
		return fmt.Errorf("relay.url %q must include host", r.URL)
	}
	return nil
}

func validateSnapCompact(sc SnapCompactConfig) error {
	switch sc.Mode {
	case SnapModeFileOnly, SnapModeMCPImage:
	default:
		return fmt.Errorf("snapCompact.mode %q must be %q or %q", sc.Mode, SnapModeMCPImage, SnapModeFileOnly)
	}
	if sc.FrameSize < 512 || sc.FrameSize > 2048 {
		return fmt.Errorf("snapCompact.frameSize %d out of range [512, 2048]", sc.FrameSize)
	}
	if sc.MinTokens < 0 {
		return fmt.Errorf("snapCompact.minTokens %d must be non-negative", sc.MinTokens)
	}
	if sc.MinSavingsPct < 0 || sc.MinSavingsPct > 100 {
		return fmt.Errorf("snapCompact.minSavingsPct %d out of range [0, 100]", sc.MinSavingsPct)
	}
	return nil
}

// EffectiveTunnelProvider returns the active tunnel provider ("portal", "relay", or "").
// A non-empty legacy Relay.URL implicitly selects "relay" when Tunnel.Provider is unset.
func (c *Config) EffectiveTunnelProvider() string {
	if c == nil {
		return ""
	}
	p := strings.ToLower(strings.TrimSpace(c.Tunnel.Provider))
	if p == "" && strings.TrimSpace(c.Relay.URL) != "" {
		return TunnelProviderRelay
	}
	if p == "off" || p == "none" {
		return ""
	}
	return p
}

func validateTunnel(t TunnelConfig, legacyRelay RelayConfig) error {
	p := strings.ToLower(strings.TrimSpace(t.Provider))
	switch p {
	case "", "off", "none", TunnelProviderRelay, TunnelProviderPortal:
	default:
		return fmt.Errorf("unsupported tunnel.provider %q (supported: relay, portal, off)", t.Provider)
	}
	if p == TunnelProviderPortal && strings.TrimSpace(legacyRelay.URL) != "" {
		return errors.New("tunnel.provider \"portal\" cannot be combined with relay.url; clear relay or select a single tunnel provider")
	}
	pt := t.Portal
	if raw := strings.TrimSpace(pt.RelayURL); raw != "" {
		u, err := url.Parse(raw)
		if err != nil {
			return fmt.Errorf("invalid tunnel.portal.relayUrl %q: %w", raw, err)
		}
		if u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("tunnel.portal.relayUrl %q must use https scheme with non-empty host", raw)
		}
	} else if pt.Keyless {
		return errors.New("tunnel.portal.keyless needs tunnel.portal.relayUrl: name a Portal server whose owner you trust")
	}
	if svc := strings.TrimSpace(pt.ServiceName); svc != "" {
		if !dnsLabelRE.MatchString(svc) {
			return fmt.Errorf("invalid tunnel.portal.serviceName %q: must be a lowercase DNS label (1-63 chars)", svc)
		}
	}
	if (strings.TrimSpace(pt.TLSCertFile) == "") != (strings.TrimSpace(pt.TLSKeyFile) == "") {
		return errors.New("tunnel.portal.tlsCertFile and tunnel.portal.tlsKeyFile must be supplied together")
	}
	if dns := strings.TrimSpace(pt.Monitor.DNSResolver); dns != "" {
		addr, err := netip.ParseAddrPort(dns)
		if err != nil || addr.Port() == 0 {
			return fmt.Errorf("invalid tunnel.portal.monitor.dnsResolver %q: must be IP:port", dns)
		}
	}
	return nil
}
